#!/usr/bin/env bash
# virtctl-repair-podman-secret-store_test.sh — exercise repair decisions, the
# diagnose capacity checks, and check-drained host-key reporting with stubbed
# oc, virtctl, sudo, systemctl, and Podman commands.
#
# Run from the repo root:
#   bash hack/gitlab-runner-vm/virtctl-repair-podman-secret-store_test.sh
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPAIR="${SCRIPT_DIR}/virtctl-repair-podman-secret-store.sh"
DIAGNOSE="${SCRIPT_DIR}/virtctl-diagnose-podman-secret-store.sh"
CHECK_DRAINED="${SCRIPT_DIR}/virtctl-check-runner-vms-drained.sh"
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
[[ "$*" == *"get vm"* ]] || exit 1
echo "virtualmachine.kubevirt.io/fullsend-gitlab-runner-01"
STUB

cat > "${SHIM_DIR}/virtctl" <<'STUB'
#!/usr/bin/env bash
remote_script=""
[[ -z "${TEST_STATE:-}" ]] || printf '%s\n' "$*" >> "${TEST_STATE}/virtctl.log"
if [[ "${TEST_VIRTCTL_MODE:-}" == "host-key-changed" ]]; then
  echo "@    WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!     @" >&2
  exit 255
fi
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
if [[ -n "${TEST_SUDO_DF_FAIL:-}" && "${1:-}" == "df" ]]; then
  echo "sudo: a password is required" >&2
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

# TEST_DF_MODE selects the df output:
#   (unset)    plenty of space and inodes
#   pct100     100% displayed but blocks and inodes still available
#   exhausted  nothing available
#   dash-inodes  df -Pi reports "-" for every inode figure (Btrfs-style)
#   zero-inodes  GNU df -Pi on Btrfs: "0 0 0 -" for the inode figures
cat > "${SHIM_DIR}/df" <<'STUB'
#!/usr/bin/env bash
[[ "$#" -eq 2 ]] || exit 2
case "${1}" in -P|-Pi) ;; *) exit 2 ;; esac
if [[ "${2}" == "${TEST_STATE}/graphroot" && "${EFFECTIVE_USER:-}" != "${TEST_RUNNER_USER:-runner}" ]]; then
  echo "permission denied: private GraphRoot belongs to ${TEST_RUNNER_USER:-runner}" >&2
  exit 1
fi
if [[ "${1}" == "-Pi" ]]; then
  printf 'Filesystem Inodes IUsed IFree IUse%% Mounted on\n'
else
  printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\n'
fi
case "${TEST_DF_MODE:-}" in
  pct100) printf '/dev/test 100 99 1 100%% %s\n' "${2}" ;;
  exhausted) printf '/dev/test 100 100 0 100%% %s\n' "${2}" ;;
  dash-inodes)
    if [[ "${1}" == "-Pi" ]]; then
      printf '/dev/test - - - - %s\n' "${2}"
    else
      printf '/dev/test 100 1 99 1%% %s\n' "${2}"
    fi
    ;;
  zero-inodes)
    if [[ "${1}" == "-Pi" ]]; then
      printf '/dev/test 0 0 0 - %s\n' "${2}"
    else
      printf '/dev/test 100 1 99 1%% %s\n' "${2}"
    fi
    ;;
  *) printf '/dev/test 100 1 99 1%% %s\n' "${2}" ;;
esac
STUB

# stat -f reports TEST_FS_TYPE when set; every other call is the real stat.
TEST_REAL_STAT="$(command -v stat)"
export TEST_REAL_STAT
cat > "${SHIM_DIR}/stat" <<'STUB'
#!/usr/bin/env bash
if [[ "${1:-}" == "-f" && -n "${TEST_FS_TYPE:-}" ]]; then
  echo "${TEST_FS_TYPE}"
  exit 0
fi
exec "${TEST_REAL_STAT}" "$@"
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

run_repair_args() {
  # Usage: run_repair_args <VM_NAME env or "-"> [script args...]
  local env_vm_name="$1"
  shift
  RUN_RC=0
  RUN_OUT="$(unset VM_NAME; [[ "${env_vm_name}" == "-" ]] || export VM_NAME="${env_vm_name}"
    TEST_STATE="${CASE_STATE}" PODMAN_LS_MODE=none \
    TEST_SSH_USER=fedora TEST_RUNNER_USER=runner \
    HOME="${CASE_STATE}/home" XDG_CACHE_HOME="${CASE_STATE}/cache" \
    PATH="${SHIM_DIR}:${PATH}" NAMESPACE=test \
    CONFIRM_RUNNER_PAUSED=yes bash "${REPAIR}" "$@" 2>&1)" || RUN_RC=$?
}

run_diagnose() {
  RUN_RC=0
  RUN_OUT="$(TEST_STATE="${CASE_STATE}" PODMAN_LS_MODE=none \
    TEST_SSH_USER=fedora TEST_RUNNER_USER=runner "$@" \
    HOME="${CASE_STATE}/home" XDG_CACHE_HOME="${CASE_STATE}/cache" \
    PATH="${SHIM_DIR}:${PATH}" NAMESPACE=test \
    OUTPUT_DIR="${CASE_STATE}/bundle" \
    bash "${DIAGNOSE}" fullsend-gitlab-runner-01 2>&1)" || RUN_RC=$?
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

# VM name argument / VM_NAME fallback.
setup_case malformed
run_repair_args - fullsend-gitlab-runner-01
if [[ "${RUN_RC}" -eq 0 ]] && grep -Fq 'RESULT=REPAIRED' <<< "${RUN_OUT}"; then
  pass "repair accepts the VM name as a positional argument"
else
  fail "repair rejected a positional VM name (rc=${RUN_RC}): ${RUN_OUT}"
fi

setup_case malformed
run_repair_args fullsend-gitlab-runner-01
if [[ "${RUN_RC}" -eq 0 ]] && grep -Fq 'RESULT=REPAIRED' <<< "${RUN_OUT}"; then
  pass "repair falls back to VM_NAME when no argument is given"
else
  fail "repair ignored the VM_NAME fallback (rc=${RUN_RC}): ${RUN_OUT}"
fi

setup_case malformed
run_repair_args fullsend-gitlab-runner-99 fullsend-gitlab-runner-01
if [[ "${RUN_RC}" -eq 0 ]] && grep -Fq 'Repair target: fullsend-gitlab-runner-01' <<< "${RUN_OUT}"; then
  pass "repair prefers the positional VM name over VM_NAME"
else
  fail "repair did not prefer the positional VM name (rc=${RUN_RC}): ${RUN_OUT}"
fi

setup_case malformed
run_repair_args -
if [[ "${RUN_RC}" -ne 0 ]] && grep -Fq 'VM name is required' <<< "${RUN_OUT}"; then
  pass "repair requires a VM name"
else
  fail "repair did not require a VM name (rc=${RUN_RC}): ${RUN_OUT}"
fi

# The host key is pinned per VM through HostKeyAlias.
setup_case valid
run_repair_args - fullsend-gitlab-runner-01
if grep -Fq -- 'HostKeyAlias=vm.fullsend-gitlab-runner-01.test' "${CASE_STATE}/virtctl.log"; then
  pass "repair pins the SSH host key with HostKeyAlias"
else
  fail "repair did not pass HostKeyAlias: $(cat "${CASE_STATE}/virtctl.log" 2>/dev/null)"
fi

# Diagnose: GraphRoot capacity checks run as the runner user.
setup_case valid
echo inactive > "${CASE_STATE}/service-state"
run_diagnose env
diag_file="${CASE_STATE}/bundle/fullsend-gitlab-runner-01/diagnostics.txt"
if [[ "${RUN_RC}" -eq 0 ]] \
  && grep -Fq -- "runner|df -P ${CASE_STATE}/graphroot" "${CASE_STATE}/sudo.log" \
  && grep -Fq -- "runner|df -Pi ${CASE_STATE}/graphroot" "${CASE_STATE}/sudo.log" \
  && grep -Fxq 'GRAPHROOT_SPACE=ok' "${diag_file}" \
  && grep -Fxq 'GRAPHROOT_INODES=ok' "${diag_file}" \
  && grep -Fxq 'DISK_FULL=no' "${diag_file}" \
  && grep -Fq -- 'HostKeyAlias=vm.fullsend-gitlab-runner-01.test' "${CASE_STATE}/virtctl.log"; then
  pass "diagnose checks GraphRoot capacity as the runner user"
else
  fail "diagnose did not check GraphRoot capacity as the runner user (rc=${RUN_RC}): ${RUN_OUT}; $(cat "${diag_file}" 2>/dev/null)"
fi

setup_case valid
echo inactive > "${CASE_STATE}/service-state"
run_diagnose env TEST_SUDO_DF_FAIL=1
diag_file="${CASE_STATE}/bundle/fullsend-gitlab-runner-01/diagnostics.txt"
if [[ "${RUN_RC}" -eq 0 ]] \
  && grep -Fxq 'GRAPHROOT_SPACE=unknown' "${diag_file}" \
  && grep -Fxq 'GRAPHROOT_INODES=unknown' "${diag_file}" \
  && grep -Fxq 'DISK_FULL=unknown' "${diag_file}" \
  && grep -Fxq 'FINDING=REVIEW' "${diag_file}" \
  && grep -Fq 'fullsend-gitlab-runner-01' <<< "${RUN_OUT}" \
  && ! grep -Fxq 'FINDING=SSH_FAILED' "${diag_file}"; then
  pass "diagnose reports GraphRoot capacity as unknown and needs review when sudo df fails"
else
  fail "diagnose mishandled a failed sudo df (rc=${RUN_RC}): ${RUN_OUT}; $(cat "${diag_file}" 2>/dev/null)"
fi

# Diagnose: a displayed 100% with blocks and inodes still available is not full.
setup_case valid
echo inactive > "${CASE_STATE}/service-state"
run_diagnose env TEST_DF_MODE=pct100
diag_file="${CASE_STATE}/bundle/fullsend-gitlab-runner-01/diagnostics.txt"
if [[ "${RUN_RC}" -eq 0 ]] \
  && grep -Fxq 'GRAPHROOT_SPACE=ok' "${diag_file}" \
  && grep -Fxq 'GRAPHROOT_INODES=ok' "${diag_file}" \
  && grep -Fxq 'DISK_FULL=no' "${diag_file}" \
  && ! grep -Fxq 'FINDING=DISK_FULL' "${diag_file}"; then
  pass "diagnose does not treat a rounded 100% with free space as full"
else
  fail "diagnose treated a rounded 100% as full (rc=${RUN_RC}): ${RUN_OUT}; $(cat "${diag_file}" 2>/dev/null)"
fi

# Diagnose: nothing available is full.
setup_case valid
echo inactive > "${CASE_STATE}/service-state"
run_diagnose env TEST_DF_MODE=exhausted
diag_file="${CASE_STATE}/bundle/fullsend-gitlab-runner-01/diagnostics.txt"
if [[ "${RUN_RC}" -eq 0 ]] \
  && grep -Fxq 'GRAPHROOT_SPACE=full' "${diag_file}" \
  && grep -Fxq 'DISK_FULL=yes' "${diag_file}" \
  && grep -Fxq 'FINDING=DISK_FULL' "${diag_file}"; then
  pass "diagnose reports DISK_FULL when no blocks are available"
else
  fail "diagnose missed an exhausted filesystem (rc=${RUN_RC}): ${RUN_OUT}; $(cat "${diag_file}" 2>/dev/null)"
fi

# Diagnose: Btrfs reports "-" inode figures, which is not a failed check.
setup_case valid
echo inactive > "${CASE_STATE}/service-state"
run_diagnose env TEST_DF_MODE=dash-inodes TEST_FS_TYPE=btrfs
diag_file="${CASE_STATE}/bundle/fullsend-gitlab-runner-01/diagnostics.txt"
if [[ "${RUN_RC}" -eq 0 ]] \
  && grep -Fxq 'ROOT_INODES=ok' "${diag_file}" \
  && grep -Fxq 'GRAPHROOT_INODES=ok' "${diag_file}" \
  && grep -Fxq 'DISK_FULL=no' "${diag_file}" \
  && grep -Fxq 'FINDING=HEALTHY' "${diag_file}"; then
  pass "diagnose treats Btrfs dynamic inode accounting as ok and can report HEALTHY"
else
  fail "diagnose mishandled Btrfs inode output (rc=${RUN_RC}): ${RUN_OUT}; $(cat "${diag_file}" 2>/dev/null)"
fi

# Diagnose: GNU df reports "0 0 0 -" inode figures on Btrfs.
setup_case valid
echo inactive > "${CASE_STATE}/service-state"
run_diagnose env TEST_DF_MODE=zero-inodes TEST_FS_TYPE=btrfs
diag_file="${CASE_STATE}/bundle/fullsend-gitlab-runner-01/diagnostics.txt"
if [[ "${RUN_RC}" -eq 0 ]] \
  && grep -Fxq 'ROOT_INODES=ok' "${diag_file}" \
  && grep -Fxq 'GRAPHROOT_INODES=ok' "${diag_file}" \
  && grep -Fxq 'DISK_FULL=no' "${diag_file}" \
  && grep -Fxq 'FINDING=HEALTHY' "${diag_file}"; then
  pass "diagnose treats zero-count Btrfs inode output as ok and can report HEALTHY"
else
  fail "diagnose mishandled zero-count Btrfs inode output (rc=${RUN_RC}): ${RUN_OUT}; $(cat "${diag_file}" 2>/dev/null)"
fi

# Diagnose: zero inode counts on a non-Btrfs filesystem stay unknown.
setup_case valid
echo inactive > "${CASE_STATE}/service-state"
run_diagnose env TEST_DF_MODE=zero-inodes TEST_FS_TYPE=ext2/ext3
diag_file="${CASE_STATE}/bundle/fullsend-gitlab-runner-01/diagnostics.txt"
if [[ "${RUN_RC}" -eq 0 ]] \
  && grep -Fxq 'GRAPHROOT_INODES=unknown' "${diag_file}" \
  && grep -Fxq 'FINDING=REVIEW' "${diag_file}"; then
  pass "diagnose keeps unknown for zero inode counts on a non-Btrfs filesystem"
else
  fail "diagnose accepted zero inode counts on a non-Btrfs filesystem (rc=${RUN_RC}): ${RUN_OUT}; $(cat "${diag_file}" 2>/dev/null)"
fi

# Diagnose: "-" inode figures on a non-Btrfs filesystem stay unknown.
setup_case valid
echo inactive > "${CASE_STATE}/service-state"
run_diagnose env TEST_DF_MODE=dash-inodes TEST_FS_TYPE=ext2/ext3
diag_file="${CASE_STATE}/bundle/fullsend-gitlab-runner-01/diagnostics.txt"
if [[ "${RUN_RC}" -eq 0 ]] \
  && grep -Fxq 'GRAPHROOT_INODES=unknown' "${diag_file}" \
  && grep -Fxq 'DISK_FULL=unknown' "${diag_file}" \
  && grep -Fxq 'FINDING=REVIEW' "${diag_file}"; then
  pass "diagnose keeps unknown for unsupported inode output on a non-Btrfs filesystem"
else
  fail "diagnose accepted '-' inodes on a non-Btrfs filesystem (rc=${RUN_RC}): ${RUN_OUT}; $(cat "${diag_file}" 2>/dev/null)"
fi

# Repair: a rounded 100% with free space does not block repair; nothing
# available does.
setup_case malformed
export TEST_DF_MODE=pct100
run_repair invalid-character
unset TEST_DF_MODE
if [[ "${RUN_RC}" -eq 0 ]] && grep -Fq 'RESULT=REPAIRED' <<< "${RUN_OUT}"; then
  pass "repair proceeds when df rounds up to 100% but space remains"
else
  fail "repair refused a rounded 100% filesystem (rc=${RUN_RC}): ${RUN_OUT}"
fi

setup_case malformed
export TEST_DF_MODE=exhausted
run_repair invalid-character
unset TEST_DF_MODE
if [[ "${RUN_RC}" -ne 0 ]] && grep -Fq 'is full' <<< "${RUN_OUT}" && ! has_backups; then
  pass "repair refuses a filesystem with no available blocks"
else
  fail "repair did not refuse an exhausted filesystem (rc=${RUN_RC}): ${RUN_OUT}"
fi

setup_case malformed
export TEST_DF_MODE=dash-inodes
run_repair invalid-character
unset TEST_DF_MODE
if [[ "${RUN_RC}" -eq 0 ]] && grep -Fq 'RESULT=REPAIRED' <<< "${RUN_OUT}"; then
  pass "repair proceeds when df reports no inode figures"
else
  fail "repair refused '-' inode figures (rc=${RUN_RC}): ${RUN_OUT}"
fi

# Check-drained: host-key mismatch gets a distinct status.
setup_case valid
RUN_RC=0
RUN_OUT="$(TEST_STATE="${CASE_STATE}" TEST_VIRTCTL_MODE=host-key-changed \
  HOME="${CASE_STATE}/home" XDG_CACHE_HOME="${CASE_STATE}/cache" \
  PATH="${SHIM_DIR}:${PATH}" NAMESPACE=test bash "${CHECK_DRAINED}" 2>&1)" || RUN_RC=$?
if [[ "${RUN_RC}" -eq 0 ]] && grep -Fq 'host key changed' <<< "${RUN_OUT}" \
  && grep -Fq 'ssh-keygen -R "vm.fullsend-gitlab-runner-01.test"' <<< "${RUN_OUT}" \
  && ! grep -Fq 'SSH failed' <<< "${RUN_OUT}"; then
  pass "check-drained reports a changed host key with the ssh-keygen -R command"
else
  fail "check-drained did not report the changed host key (rc=${RUN_RC}): ${RUN_OUT}"
fi

if [[ "${FAILURES}" -gt 0 ]]; then
  echo "${FAILURES} test(s) failed" >&2
  exit 1
fi
echo "All repair script tests passed."
