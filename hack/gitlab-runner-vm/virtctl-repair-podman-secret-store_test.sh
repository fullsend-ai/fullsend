#!/usr/bin/env bash
# virtctl-repair-podman-secret-store_test.sh — exercise repair decisions with
# stubbed oc, virtctl, sudo, systemctl, and Podman commands.
#
# Run from the repo root:
#   bash hack/gitlab-runner-vm/virtctl-repair-podman-secret-store_test.sh
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPAIR="${SCRIPT_DIR}/virtctl-repair-podman-secret-store.sh"
FAILURES=0

pass() { echo "ok       $*"; }
fail() {
  echo "FAIL     $*" >&2
  FAILURES=$((FAILURES + 1))
}

TEST_ROOT="$(mktemp -d)"
SHIM_DIR="${TEST_ROOT}/bin"
mkdir -p "${SHIM_DIR}"
trap 'rm -rf "${TEST_ROOT}"' EXIT

cat > "${SHIM_DIR}/oc" <<'STUB'
#!/usr/bin/env bash
[[ "$*" == *"get vm"* ]]
STUB

cat > "${SHIM_DIR}/virtctl" <<'STUB'
#!/usr/bin/env bash
remote_script=""
while (($#)); do
  if [[ "$1" == "-c" ]]; then
    remote_script="$2"
    shift 2
  else
    shift
  fi
done
[[ -n "${remote_script}" ]] || exit 2
exec bash -c "${remote_script}"
STUB

cat > "${SHIM_DIR}/sudo" <<'STUB'
#!/usr/bin/env bash
effective_user="${TEST_SSH_USER:-fedora}"
while (($#)); do
  case "$1" in
    -n) shift ;;
    -u) effective_user="$2"; shift 2 ;;
    *) break ;;
  esac
done
if [[ "$*" == *"${TEST_STATE}/graphroot"* && "${effective_user}" != "${TEST_RUNNER_USER:-runner}" ]]; then
  echo "permission denied: private GraphRoot belongs to ${TEST_RUNNER_USER:-runner}" >&2
  exit 1
fi
if [[ "${1:-}" == "python3" && "$*" == *"os.stat"* ]]; then
  printf '%s|path-state|%s\n' "${effective_user}" "${!#}" >> "${TEST_STATE}/sudo.log"
else
  printf '%s|%s\n' "${effective_user}" "$*" >> "${TEST_STATE}/sudo.log"
fi
export EFFECTIVE_USER="${effective_user}"
exec "$@"
STUB

cat > "${SHIM_DIR}/systemctl" <<'STUB'
#!/usr/bin/env bash
case "$*" in
  "show -p User --value gitlab-runner.service") echo runner ;;
  "show -p MainPID --value gitlab-runner.service")
    if [[ "$(cat "${TEST_STATE}/service-state")" == "active" ]]; then echo 123; else echo 0; fi
    ;;
  "is-active gitlab-runner.service") cat "${TEST_STATE}/service-state" ;;
  "stop gitlab-runner.service") echo inactive > "${TEST_STATE}/service-state" ;;
  "start gitlab-runner.service") echo active > "${TEST_STATE}/service-state" ;;
  *) exit 1 ;;
esac
STUB

cat > "${SHIM_DIR}/id" <<'STUB'
#!/usr/bin/env bash
[[ "${1:-}" == "runner" ]]
STUB

cat > "${SHIM_DIR}/pgrep" <<'STUB'
#!/usr/bin/env bash
exit 1
STUB

cat > "${SHIM_DIR}/df" <<'STUB'
#!/usr/bin/env bash
[[ "$#" -eq 2 ]] || exit 2
case "${1}" in -P|-Pi) ;; *) exit 2 ;; esac
if [[ "${2}" == "${TEST_STATE}/graphroot" && "${EFFECTIVE_USER:-}" != "${TEST_RUNNER_USER:-runner}" ]]; then
  echo "permission denied: private GraphRoot belongs to ${TEST_RUNNER_USER:-runner}" >&2
  exit 1
fi
printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\n'
printf '/dev/test 100 1 99 1%% %s\n' "${2}"
STUB

cat > "${SHIM_DIR}/podman" <<'STUB'
#!/usr/bin/env bash
command_name="${1:-}"
case "${command_name}" in
  ps) exit 0 ;;
  info) printf '%s\n' "${TEST_STATE}/graphroot" ;;
  secret)
    subcommand="${2:-}"
    case "${subcommand}" in
      ls)
        count=0
        [[ ! -f "${TEST_STATE}/secret-ls-count" ]] || count="$(cat "${TEST_STATE}/secret-ls-count")"
        count=$((count + 1))
        printf '%s\n' "${count}" > "${TEST_STATE}/secret-ls-count"
        if [[ "${count}" == "1" ]]; then
          case "${PODMAN_LS_MODE}" in
            invalid-character)
              echo "Error: invalid character 'x' looking for beginning of object key string" >&2
              exit 1
              ;;
            permission)
              echo "Error: permission denied while opening secret store" >&2
              exit 1
              ;;
            disk-full)
              echo "Error: No space left on device" >&2
              exit 1
              ;;
          esac
        fi
        exit 0
        ;;
      create)
        mkdir -p "${TEST_STATE}/graphroot/secrets/filedriver"
        printf '{"secrets":{}}\n' > "${TEST_STATE}/graphroot/secrets/secrets.json"
        printf '{"data":{}}\n' > "${TEST_STATE}/graphroot/secrets/filedriver/secretsdata.json"
        ;;
      rm) exit 0 ;;
      *) exit 1 ;;
    esac
    ;;
  *) exit 1 ;;
esac
STUB

chmod +x "${SHIM_DIR}"/*

setup_case() {
  local json_state="$1"
  CASE_STATE="${TEST_ROOT}/${json_state}-$(date +%s%N)"
  mkdir -p "${CASE_STATE}/home" "${CASE_STATE}/graphroot/secrets/filedriver"
  chmod 700 "${CASE_STATE}/graphroot" "${CASE_STATE}/graphroot/secrets" \
    "${CASE_STATE}/graphroot/secrets/filedriver"
  echo active > "${CASE_STATE}/service-state"
  case "${json_state}" in
    malformed)
      printf '{"secrets":' > "${CASE_STATE}/graphroot/secrets/secrets.json"
      ;;
    valid)
      printf '{"secrets":{}}\n' > "${CASE_STATE}/graphroot/secrets/secrets.json"
      ;;
  esac
  printf '{"data":{}}\n' > "${CASE_STATE}/graphroot/secrets/filedriver/secretsdata.json"
  chmod 600 "${CASE_STATE}/graphroot/secrets/secrets.json" \
    "${CASE_STATE}/graphroot/secrets/filedriver/secretsdata.json"
}

run_repair() {
  local podman_mode="$1"
  RUN_RC=0
  RUN_OUT="$(TEST_STATE="${CASE_STATE}" PODMAN_LS_MODE="${podman_mode}" \
    TEST_SSH_USER=fedora TEST_RUNNER_USER=runner \
    HOME="${CASE_STATE}/home" XDG_CACHE_HOME="${CASE_STATE}/cache" \
    PATH="${SHIM_DIR}:${PATH}" NAMESPACE=test VM_NAME=fullsend-gitlab-runner-01 \
    CONFIRM_RUNNER_PAUSED=yes bash "${REPAIR}" 2>&1)" || RUN_RC=$?
}

has_backups() {
  local dir="${CASE_STATE}/graphroot/secrets"
  shopt -s nullglob
  local index_backups=("${dir}"/secrets.json.broken-*)
  local data_backups=("${dir}"/filedriver/secretsdata.json.broken-*)
  shopt -u nullglob
  [[ "${#index_backups[@]}" -eq 1 && "${#data_backups[@]}" -eq 1 ]]
}

has_runner_storage_checks() {
  grep -Fq -- "runner|df -P ${CASE_STATE}/graphroot" "${CASE_STATE}/sudo.log" \
    && grep -Fq -- "runner|df -Pi ${CASE_STATE}/graphroot" "${CASE_STATE}/sudo.log" \
    && grep -Fq -- "runner|path-state|${CASE_STATE}/graphroot/secrets/secrets.json" "${CASE_STATE}/sudo.log" \
    && grep -Fq -- "runner|path-state|${CASE_STATE}/graphroot/secrets/filedriver/secretsdata.json" "${CASE_STATE}/sudo.log"
}

setup_case malformed
run_repair invalid-character
if [[ "${RUN_RC}" -eq 0 ]] && grep -Fq 'RESULT=REPAIRED' <<< "${RUN_OUT}" \
  && has_backups \
  && has_runner_storage_checks \
  && python3 -c 'import json,sys; json.load(open(sys.argv[1]))' \
    "${CASE_STATE}/graphroot/secrets/secrets.json"; then
  pass "repairs malformed nonempty JSON when Podman reports an invalid character"
else
  fail "did not repair confirmed malformed JSON after Podman reported an invalid character (rc=${RUN_RC}): ${RUN_OUT}"
fi

setup_case valid
run_repair invalid-character
if [[ "${RUN_RC}" -ne 0 ]] && grep -Fq 'RESULT=ABORTED' <<< "${RUN_OUT}" \
  && [[ -f "${CASE_STATE}/graphroot/secrets/secrets.json" ]] \
  && ! has_backups \
  && [[ "$(cat "${CASE_STATE}/service-state")" == "active" ]]; then
  pass "does not treat a Podman JSON error alone as confirmed corruption"
else
  fail "accepted an invalid-character error without file-inspection evidence (rc=${RUN_RC}): ${RUN_OUT}"
fi

setup_case malformed
run_repair permission
if [[ "${RUN_RC}" -ne 0 ]] && grep -Fq 'RESULT=ABORTED' <<< "${RUN_OUT}" \
  && grep -Fq 'permission denied' <<< "${RUN_OUT}" \
  && [[ -f "${CASE_STATE}/graphroot/secrets/secrets.json" ]] \
  && ! has_backups \
  && [[ "$(cat "${CASE_STATE}/service-state")" == "active" ]]; then
  pass "does not move files after an unrelated Podman failure"
else
  fail "did not fail closed on an unrelated Podman failure (rc=${RUN_RC}): ${RUN_OUT}"
fi

setup_case malformed
run_repair disk-full
if [[ "${RUN_RC}" -ne 0 ]] && grep -Fq 'reports no space left on device' <<< "${RUN_OUT}" \
  && [[ -f "${CASE_STATE}/graphroot/secrets/secrets.json" ]] && ! has_backups; then
  pass "keeps the disk-full abort ahead of repair"
else
  fail "did not keep the disk-full abort (rc=${RUN_RC}): ${RUN_OUT}"
fi

if [[ "${FAILURES}" -gt 0 ]]; then
  echo "${FAILURES} test(s) failed" >&2
  exit 1
fi
echo "All repair script tests passed."
