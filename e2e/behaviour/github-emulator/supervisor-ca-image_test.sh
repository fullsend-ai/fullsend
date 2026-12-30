#!/usr/bin/env bash
# supervisor-ca-image_test.sh — tests for the supervisor image pull retry in
# supervisor-ca-image.sh (#10825). podman, sleep and openssl are stubbed on
# PATH; nothing is pulled or built.
#
# Covers: a pull that succeeds at once does not sleep; a pull that fails
# twice (a DNS-style error) and then succeeds is retried with backoff and
# the image is built; a pull that always fails stops after the maximum
# attempts with a non-zero exit, a registry/DNS error message, and no build.
#
# Run from the repo root:
#   bash e2e/behaviour/github-emulator/supervisor-ca-image_test.sh
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="${SCRIPT_DIR}/supervisor-ca-image.sh"
FAILURES=0
STUB_SEQ=0

TMPDIR="$(mktemp -d)"
trap 'rm -rf "${TMPDIR}"' EXIT

pass() { printf 'PASS: %s\n' "$1"; }
fail() {
  printf 'FAIL: %s\n' "$1" >&2
  FAILURES=$((FAILURES + 1))
}

# setup_stubs <pull failures before success>
#
# Creates a fresh stub directory and exports STUB_DIR. podman pull fails
# the given number of times with a DNS-style error, then succeeds (a large
# number means it never succeeds). Every podman call goes to podman.log and
# every sleep to sleep.log.
setup_stubs() {
  STUB_DIR="${TMPDIR}/stubs.$((++STUB_SEQ))"
  export STUB_DIR
  mkdir -p "${STUB_DIR}/bin"
  printf '%s\n' "$1" > "${STUB_DIR}/pull-failures"
  : > "${STUB_DIR}/podman.log"
  : > "${STUB_DIR}/sleep.log"
  printf 'test CA\n' > "${STUB_DIR}/ca.pem"

  cat > "${STUB_DIR}/bin/podman" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "${STUB_DIR}/podman.log"
case "$1" in
  pull)
    n="$(grep -c '^pull ' "${STUB_DIR}/podman.log")"
    if (( n <= $(cat "${STUB_DIR}/pull-failures") )); then
      echo 'Error: pinging container registry ghcr.io: dial tcp: lookup ghcr.io on 127.0.0.2:53: i/o timeout' >&2
      exit 125
    fi
    ;;
  cp)
    echo 'bundled roots' > "$3"
    ;;
esac
exit 0
EOF
  cat > "${STUB_DIR}/bin/sleep" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "${STUB_DIR}/sleep.log"
EOF
  cat > "${STUB_DIR}/bin/openssl" <<'EOF'
#!/usr/bin/env bash
echo 'subject=CN = test CA'
EOF
  chmod +x "${STUB_DIR}/bin/"*
}

# run_script — runs supervisor-ca-image.sh against the stubs; sets RC and OUT.
run_script() {
  RC=0
  OUT="$(env -u RETRY_MAX_ATTEMPTS -u RETRY_INITIAL_DELAY -u RETRY_MAX_DELAY \
    PATH="${STUB_DIR}/bin:${PATH}" SUPERVISOR_CA_TAG=localhost/supervisor-ca-test \
    bash "${SCRIPT}" "${STUB_DIR}/ca.pem" 2>&1)" || RC=$?
}

count() { grep -c "$1" "$2" || true; }

# --- Pull succeeds at once: no backoff ---
setup_stubs 0
run_script
if [[ "${RC}" -eq 0 ]] && [[ "$(count '^pull ' "${STUB_DIR}/podman.log")" -eq 1 ]] \
  && [[ ! -s "${STUB_DIR}/sleep.log" ]] && [[ "$(count '^build ' "${STUB_DIR}/podman.log")" -eq 1 ]]; then
  pass "immediate pull success: one pull, no sleep, image built"
else
  fail "immediate pull success: rc=${RC}, podman: $(tr '\n' ';' < "${STUB_DIR}/podman.log"), sleeps: $(tr '\n' ' ' < "${STUB_DIR}/sleep.log"), output: ${OUT}"
fi

# --- Two DNS failures, then success: retried with backoff ---
setup_stubs 2
run_script
if [[ "${RC}" -eq 0 ]] && [[ "$(count '^pull ' "${STUB_DIR}/podman.log")" -eq 3 ]] \
  && [[ "$(tr '\n' ' ' < "${STUB_DIR}/sleep.log")" == "5 10 " ]] \
  && [[ "$(count '^build ' "${STUB_DIR}/podman.log")" -eq 1 ]] \
  && [[ "${OUT}" == *"attempt 1/5 failed"* ]]; then
  pass "transient pull failure: retried after 5s and 10s, image built"
else
  fail "transient pull failure: rc=${RC}, podman: $(tr '\n' ';' < "${STUB_DIR}/podman.log"), sleeps: $(tr '\n' ' ' < "${STUB_DIR}/sleep.log"), output: ${OUT}"
fi

# --- Pull always fails: gives up after the maximum attempts ---
setup_stubs 999
run_script
if [[ "${RC}" -ne 0 ]] && [[ "$(count '^pull ' "${STUB_DIR}/podman.log")" -eq 5 ]] \
  && [[ "$(tr '\n' ' ' < "${STUB_DIR}/sleep.log")" == "5 10 20 40 " ]] \
  && [[ "$(count '^build ' "${STUB_DIR}/podman.log")" -eq 0 ]] \
  && [[ "${OUT}" == *"::error::supervisor image ghcr.io/nvidia/openshell/supervisor:"*"pull (registry or DNS on the runner) failed after 5 attempts"* ]]; then
  pass "persistent pull failure: five attempts, registry/DNS error, no build"
else
  fail "persistent pull failure: rc=${RC}, podman: $(tr '\n' ';' < "${STUB_DIR}/podman.log"), sleeps: $(tr '\n' ' ' < "${STUB_DIR}/sleep.log"), output: ${OUT}"
fi

if [[ "${FAILURES}" -gt 0 ]]; then
  printf '\n%d test(s) failed\n' "${FAILURES}" >&2
  exit 1
fi
printf '\nAll tests passed\n'
