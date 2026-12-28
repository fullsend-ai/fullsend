#!/usr/bin/env bash
# Fixture test for run.sh's build-script staging and exit-code handling.
#
# A fake podman logs every call and runs `podman exec` commands locally, with
# paths under the runner's script directory remapped into a fake container
# root, so the staged file's content and mode can be checked on disk.
#
# Usage: hack/gitlab-runner-vm/executor/run_test.sh
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
RUN="${SCRIPT_DIR}/run.sh"

if ! stat -c '%a' / >/dev/null 2>&1; then
  echo "SKIP: GNU stat is required to run this test" >&2
  exit 0
fi

WORK_DIR=$(mktemp -d)
trap 'rm -rf "${WORK_DIR}"' EXIT
SHIM_DIR="${WORK_DIR}/shim"
FAKE_HOME="${WORK_DIR}/home"
HOST_TMP="${WORK_DIR}/host-tmp"
FAKE_ROOT="${WORK_DIR}/container-root"
PODMAN_LOG="${WORK_DIR}/podman.log"
EXIT_CODE_FILE="${WORK_DIR}/build-exit-code"
mkdir -p "${SHIM_DIR}" "${FAKE_HOME}/.local/state/gitlab-runner" "${HOST_TMP}"
echo "runner-1" > "${FAKE_HOME}/.local/state/gitlab-runner/container-1"
JOB_RESPONSE="${WORK_DIR}/job-response.json"
printf '{"id": 1, "token": "x"}\n' > "${JOB_RESPONSE}"

cat > "${SHIM_DIR}/podman" <<'PODMAN'
#!/usr/bin/env bash
# One line per call: subcommand, a flag for stdin use, then the argv.
log="$1"
[ "$1" = exec ] && [ "$2" = -i ] && log="exec -i"
printf '%s\n' "${log}" >> "${PODMAN_LOG}"
case "$1" in
  exec)
    shift
    while [ $# -gt 0 ]; do
      case "$1" in
        -i) shift ;;
        --env) shift 2 ;;
        runner-*) shift; break ;;
        *) echo "fake podman: unexpected exec arg $1" >&2; exit 125 ;;
      esac
    done
    args=()
    for a in "$@"; do
      case "${a}" in
        "${HOST_TMP}"*) args+=("${FAKE_ROOT}${a}") ;;
        *) args+=("${a}") ;;
      esac
    done
    exec "${args[@]}"
    ;;
  inspect) echo true ;;
  *) echo "fake podman: unexpected subcommand $1" >&2; exit 125 ;;
esac
PODMAN
chmod +x "${SHIM_DIR}/podman"

failures=0
pass() { echo "ok       $*"; }
fail() {
  echo "FAIL     $*" >&2
  failures=$((failures + 1))
}

# run_stage <script-path>: run run.sh against the fixtures; sets RC and OUT.
run_stage() {
  : > "${PODMAN_LOG}"
  rm -f "${EXIT_CODE_FILE}"
  OUT=$(
    cd "${WORK_DIR}" && \
    PATH="${SHIM_DIR}:${PATH}" \
    HOME="${FAKE_HOME}" \
    PODMAN_LOG="${PODMAN_LOG}" HOST_TMP="${HOST_TMP}" FAKE_ROOT="${FAKE_ROOT}" \
    JOB_RESPONSE_FILE="${JOB_RESPONSE}" \
    BUILD_EXIT_CODE_FILE="${EXIT_CODE_FILE}" \
    SYSTEM_FAILURE_EXIT_CODE=97 BUILD_FAILURE_EXIT_CODE=98 \
    CUSTOM_ENV_GREETING="hello from job" \
    bash "${RUN}" "$1" 2>&1
  ) && RC=0 || RC=$?
}

# new_script <dir-name> <mode> <body>: write a host build script; prints path.
new_script() {
  local dir="${HOST_TMP}/$1"
  mkdir -p "${dir}"
  printf '%s\n' "$3" > "${dir}/script."
  chmod "$2" "${dir}/script."
  printf '%s' "${dir}/script."
}

echo "== staging =="
rm -rf "${FAKE_ROOT}"
SCRIPT=$(new_script "custom-executor1/script1" 750 'echo "stage says ${GREETING}"')
run_stage "${SCRIPT}"
if [ "${RC}" -eq 0 ] && printf '%s' "${OUT}" | grep -Fxq 'stage says hello from job'; then
  pass "successful stage exits 0 and keeps its output and job variables"
else
  fail "successful stage: rc=${RC} output=${OUT}"
fi
if [ "$(tr '\n' ' ' < "${PODMAN_LOG}")" = "exec -i exec " ]; then
  pass "stage uses two podman calls: one staging exec on stdin, one run exec"
else
  fail "unexpected podman calls: $(tr '\n' '|' < "${PODMAN_LOG}")"
fi
if cmp -s "${SCRIPT}" "${FAKE_ROOT}${SCRIPT}"; then
  pass "staged script lands at the same path with the same content"
else
  fail "staged script missing or differs at ${FAKE_ROOT}${SCRIPT}"
fi
if [ "$(stat -c '%a' "${FAKE_ROOT}${SCRIPT}")" = "750" ]; then
  pass "staged script keeps the host file's mode"
else
  fail "staged script mode is $(stat -c '%a' "${FAKE_ROOT}${SCRIPT}"), want 750"
fi

# Re-staging over an existing file (idempotent re-run) still applies the mode.
chmod 700 "${SCRIPT}"
chmod 644 "${FAKE_ROOT}${SCRIPT}"
run_stage "${SCRIPT}"
if [ "${RC}" -eq 0 ] && [ "$(stat -c '%a' "${FAKE_ROOT}${SCRIPT}")" = "700" ]; then
  pass "re-staging over an existing file applies the host mode"
else
  fail "re-staging: rc=${RC} mode=$(stat -c '%a' "${FAKE_ROOT}${SCRIPT}")"
fi

# Shell metacharacters in the path must not change the staging command.
ODD_DIR='odd dir; touch PWNED $(touch PWNED2)'
SCRIPT=$(new_script "${ODD_DIR}" 700 'echo odd-ok')
run_stage "${SCRIPT}"
if [ "${RC}" -eq 0 ] && cmp -s "${SCRIPT}" "${FAKE_ROOT}${SCRIPT}" \
  && ! find "${WORK_DIR}" -name 'PWNED*' | grep -q . \
  && printf '%s' "${OUT}" | grep -Fxq 'odd-ok'; then
  pass "path with shell metacharacters is staged literally"
else
  fail "odd path: rc=${RC} output=${OUT}"
fi

echo "== staging failures =="
rm -rf "${FAKE_ROOT}"
SCRIPT=$(new_script "custom-executor2/script1" 700 'echo should-not-run')
# A regular file where the directory should be makes mkdir -p fail.
mkdir -p "$(dirname "$(dirname "${FAKE_ROOT}${SCRIPT}")")"
touch "$(dirname "${FAKE_ROOT}${SCRIPT}")"
run_stage "${SCRIPT}"
if [ "${RC}" -eq 97 ] && printf '%s' "${OUT}" | grep -Fq 'ERROR: could not copy build script' \
  && ! printf '%s' "${OUT}" | grep -Fq should-not-run \
  && [ "$(wc -l < "${PODMAN_LOG}" | tr -d ' ')" = "1" ]; then
  pass "failed mkdir fails the stage with a system failure and a clear error"
else
  fail "failed mkdir: rc=${RC} output=${OUT} calls=$(tr '\n' '|' < "${PODMAN_LOG}")"
fi

rm -rf "${FAKE_ROOT}"
# A directory where the script should be makes the write fail.
mkdir -p "${FAKE_ROOT}${SCRIPT}"
run_stage "${SCRIPT}"
if [ "${RC}" -eq 97 ] && printf '%s' "${OUT}" | grep -Fq 'ERROR: could not copy build script' \
  && ! printf '%s' "${OUT}" | grep -Fq should-not-run \
  && [ "$(wc -l < "${PODMAN_LOG}" | tr -d ' ')" = "1" ]; then
  pass "failed write fails the stage with a system failure and a clear error"
else
  fail "failed write: rc=${RC} output=${OUT} calls=$(tr '\n' '|' < "${PODMAN_LOG}")"
fi

run_stage "${HOST_TMP}/missing/script."
if [ "${RC}" -eq 97 ] && printf '%s' "${OUT}" | grep -Fq 'ERROR: cannot read build script' \
  && [ ! -s "${PODMAN_LOG}" ]; then
  pass "missing host script fails the stage before any podman call"
else
  fail "missing host script: rc=${RC} output=${OUT}"
fi

echo "== exit codes =="
rm -rf "${FAKE_ROOT}"
SCRIPT=$(new_script "custom-executor3/script1" 700 'echo failing; exit 3')
run_stage "${SCRIPT}"
if [ "${RC}" -eq 98 ] && [ "$(cat "${EXIT_CODE_FILE}" 2>/dev/null)" = "3" ] \
  && printf '%s' "${OUT}" | grep -Fxq failing; then
  pass "failing script is a build failure and reports its exit code"
else
  fail "failing script: rc=${RC} exit-code-file=$(cat "${EXIT_CODE_FILE}" 2>/dev/null)"
fi

if [ "${failures}" -gt 0 ]; then
  echo "${failures} failure(s)" >&2
  exit 1
fi
echo "all run.sh tests passed"
