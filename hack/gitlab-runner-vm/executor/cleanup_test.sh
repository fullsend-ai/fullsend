#!/usr/bin/env bash
# Fixture test for cleanup.sh's job container teardown (#10209).
#
# prepare.sh runs the job container with `sleep infinity` as PID 1, which
# ignores SIGTERM. Any podman stop/rm with a nonzero stop timeout therefore
# waits the whole timeout before killing it, and every job then finishes
# that much later. The podman stub below behaves the same way: stopping or
# force-removing a running container without a zero timeout sleeps
# STOP_DELAY seconds first. Cleanup of an
# idle job container must finish well under that and stay idempotent.
#
# Usage: hack/gitlab-runner-vm/executor/cleanup_test.sh
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CLEANUP="${SCRIPT_DIR}/cleanup.sh"

STOP_DELAY=10
MAX_SECONDS=3

SHIM_DIR=$(mktemp -d)
FAKE_HOME=$(mktemp -d)
trap 'rm -rf "${SHIM_DIR}" "${FAKE_HOME}"' EXIT

CONTAINERS="${SHIM_DIR}/containers"
PODMAN_LOG="${SHIM_DIR}/podman.log"
mkdir -p "${CONTAINERS}"

cat > "${SHIM_DIR}/podman" <<PODMAN
#!/usr/bin/env bash
echo "\$*" >> "${PODMAN_LOG}"
cmd="\$1"
shift
case "\${cmd}" in
  stop|rm)
    timeout_zero=0 names=()
    while [ "\$#" -gt 0 ]; do
      case "\$1" in
        -t|--time) [ "\$2" = "0" ] && timeout_zero=1; shift ;;
        -t=0|--time=0) timeout_zero=1 ;;
        --) ;;
        -*) ;;
        *) names+=("\$1") ;;
      esac
      shift
    done
    for name in "\${names[@]}"; do
      [ -e "${CONTAINERS}/\${name}" ] || continue
      # PID 1 ignores SIGTERM: stopping a running container with a nonzero
      # timeout always waits it out.
      if [ "\$(cat "${CONTAINERS}/\${name}")" = running ] \\
        && [ "\${timeout_zero}" != 1 ]; then
        sleep ${STOP_DELAY}
      fi
      echo stopped > "${CONTAINERS}/\${name}"
      [ "\${cmd}" = rm ] && rm -f "${CONTAINERS}/\${name}"
    done
    ;;
esac
exit 0
PODMAN
printf '#!/bin/sh\nexit 0\n' > "${SHIM_DIR}/systemctl"
printf '#!/bin/sh\necho "$*" >> "%s"\nexit 0\n' "${SHIM_DIR}/openshell.log" > "${SHIM_DIR}/openshell"
chmod +x "${SHIM_DIR}/podman" "${SHIM_DIR}/systemctl" "${SHIM_DIR}/openshell"

JOB_RESPONSE="${FAKE_HOME}/job-response.json"
printf '{"id": 42, "token": "x"}\n' > "${JOB_RESPONSE}"
STATE_DIR="${FAKE_HOME}/.local/state/gitlab-runner"
STATE_FILE="${STATE_DIR}/container-42"
mkdir -p "${STATE_DIR}"

# Stub podman-prune.sh, the script prune_unused_podman_storage runs. It
# records each invocation, with the image prune_unused_podman_storage passes
# to protect from the prune, so the job-class cases can tell whether cleanup
# pruned and which image it kept.
PRUNE_LOG="${SHIM_DIR}/prune.log"
OPENSHELL_LOG="${SHIM_DIR}/openshell.log"
mkdir -p "${FAKE_HOME}/.local/lib/fullsend"
printf '#!/bin/sh\necho "pruned keep=${FULLSEND_PODMAN_PRUNE_EXTRA_KEEP:-}" >> "%s"\nexit 0\n' "${PRUNE_LOG}" \
  > "${FAKE_HOME}/.local/lib/fullsend/podman-prune.sh"
chmod +x "${FAKE_HOME}/.local/lib/fullsend/podman-prune.sh"

failures=0
pass() { echo "ok       $*"; }
fail() {
  echo "FAIL     $*" >&2
  failures=$((failures + 1))
}

# run_cleanup: runs cleanup.sh against the stubs; sets RC and ELAPSED.
JOB_IMAGE="ghcr.io/fullsend-ai/fullsend-runner:dev"
run_cleanup() {
  local start=${SECONDS}
  (
    # JOB_CLASS_ENV unset means the job class variable is unset too.
    unset CUSTOM_ENV_FULLSEND_RUNNER_JOB_CLASS
    if [ -n "${JOB_CLASS_ENV+x}" ]; then
      export CUSTOM_ENV_FULLSEND_RUNNER_JOB_CLASS="${JOB_CLASS_ENV}"
    fi
    cd "${FAKE_HOME}" \
      && PATH="${SHIM_DIR}:${PATH}" \
        HOME="${FAKE_HOME}" \
        JOB_RESPONSE_FILE="${JOB_RESPONSE}" \
        CUSTOM_ENV_CI_JOB_IMAGE="${JOB_IMAGE}" \
        bash "${CLEANUP}"
  ) > "${SHIM_DIR}/cleanup.out" 2>&1
  RC=$?
  ELAPSED=$((SECONDS - start))
}

echo "== cleanup removes an idle job container without waiting out a stop timeout =="
: > "${PODMAN_LOG}"
echo running > "${CONTAINERS}/runner-42"
echo "runner-42" > "${STATE_FILE}"
run_cleanup
if [ "${RC}" -eq 0 ]; then
  pass "cleanup.sh exits 0"
else
  fail "cleanup.sh exited ${RC}: $(cat "${SHIM_DIR}/cleanup.out")"
fi
if [ "${ELAPSED}" -lt "${MAX_SECONDS}" ]; then
  pass "cleanup.sh took ${ELAPSED}s (< ${MAX_SECONDS}s)"
else
  fail "cleanup.sh took ${ELAPSED}s; it waited out a stop timeout (podman calls: $(tr '\n' '|' < "${PODMAN_LOG}"))"
fi
if [ ! -e "${CONTAINERS}/runner-42" ]; then
  pass "job container is removed"
else
  fail "job container runner-42 still exists"
fi
if [ ! -e "${STATE_FILE}" ]; then
  pass "state file is removed"
else
  fail "state file ${STATE_FILE} still exists"
fi

echo "== re-running cleanup after the container is gone still succeeds =="
: > "${PODMAN_LOG}"
echo "runner-42" > "${STATE_FILE}"
run_cleanup
if [ "${RC}" -eq 0 ] && [ "${ELAPSED}" -lt "${MAX_SECONDS}" ]; then
  pass "cleanup.sh re-run exits 0 in ${ELAPSED}s"
else
  fail "cleanup.sh re-run exited ${RC} after ${ELAPSED}s: $(cat "${SHIM_DIR}/cleanup.out")"
fi
run_cleanup
if [ "${RC}" -eq 0 ]; then
  pass "cleanup.sh with no state file exits 0"
else
  fail "cleanup.sh with no state file exited ${RC}: $(cat "${SHIM_DIR}/cleanup.out")"
fi

# check_job_class <label> <prunes|skips> [value]: runs cleanup with a job
# container in place and an optional job class value (omit to leave it
# unset), then checks the prune ran or was skipped. The container removal and
# the gateway teardown (`openshell gateway remove`) must happen either way.
check_job_class() {
  local label=$1 expect=$2
  unset JOB_CLASS_ENV
  if [ "$#" -ge 3 ]; then
    JOB_CLASS_ENV=$3
  fi
  : > "${PRUNE_LOG}"
  : > "${OPENSHELL_LOG}"
  echo running > "${CONTAINERS}/runner-42"
  echo "runner-42" > "${STATE_FILE}"
  run_cleanup
  unset JOB_CLASS_ENV
  if [ "${RC}" -ne 0 ]; then
    fail "${label}: cleanup.sh exited ${RC}: $(cat "${SHIM_DIR}/cleanup.out")"
  fi
  if [ "${expect}" = skips ]; then
    if [ ! -s "${PRUNE_LOG}" ]; then
      pass "${label}: Podman storage prune is skipped"
    else
      fail "${label}: Podman storage prune ran"
    fi
  else
    if [ ! -s "${PRUNE_LOG}" ]; then
      fail "${label}: Podman storage prune was skipped"
    elif grep -qxF "pruned keep=${JOB_IMAGE}" "${PRUNE_LOG}"; then
      pass "${label}: Podman storage prune runs and keeps the job image"
    else
      fail "${label}: Podman storage prune did not protect the job image: $(cat "${PRUNE_LOG}")"
    fi
  fi
  if [ ! -e "${CONTAINERS}/runner-42" ] && [ ! -e "${STATE_FILE}" ]; then
    pass "${label}: job container is still removed"
  else
    fail "${label}: job container or state file was left behind"
  fi
  if grep -Fq 'gateway remove openshell' "${OPENSHELL_LOG}"; then
    pass "${label}: gateway teardown still runs"
  else
    fail "${label}: gateway teardown did not run"
  fi
}

echo "== job class decides whether cleanup prunes Podman storage (#10201, #10202) =="
check_job_class "control job" skips control
check_job_class "unset job class" prunes
check_job_class "empty job class" prunes ""
check_job_class "agent job" prunes agent
check_job_class "unknown job class" prunes garbage
check_job_class "Control (wrong case)" prunes Control
check_job_class "control with trailing space" prunes "control "

if [ "${failures}" -ne 0 ]; then
  echo "${failures} case(s) failed" >&2
  exit 1
fi
echo "all cases passed"
