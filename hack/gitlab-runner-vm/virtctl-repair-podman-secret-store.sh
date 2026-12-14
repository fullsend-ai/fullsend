#!/usr/bin/env bash
#
# virtctl-repair-podman-secret-store.sh — repair the rootless Podman secret
# store on one drained GitLab Runner VM in an OpenShift namespace.
#
# Usage:
#   NAMESPACE=my-namespace CONFIRM_RUNNER_PAUSED=yes \
#   ./virtctl-repair-podman-secret-store.sh fullsend-gitlab-runner-01
#
# The VM name may also be given in the VM_NAME environment variable; the
# positional argument takes precedence.
#
# The runner must already be paused in GitLab and drained. This script checks
# that the service is stopped and that no runner/OpenShell job containers are
# running. It only moves the secret-store files after confirming corruption.
#
set -euo pipefail
umask 077

readonly PREFIX="fullsend-gitlab-runner"
NAMESPACE="${NAMESPACE:-}"
VM_USER="${VM_USER:-fedora}"
KNOWN_HOSTS_FILE="${XDG_CACHE_HOME:-${HOME}/.cache}/fullsend/virtctl-runner-vm/known_hosts"
CONFIRM_RUNNER_PAUSED="${CONFIRM_RUNNER_PAUSED:-}"

usage() {
  cat <<EOF
Usage: NAMESPACE=<namespace> CONFIRM_RUNNER_PAUSED=yes $0 <vm-name>

Repair the Podman secret store on one drained OpenShift GitLab Runner VM.

Arguments:
  vm-name                One fullsend-gitlab-runner-NN VM name. If omitted,
                         the VM_NAME environment variable is used.

Required environment:
  NAMESPACE              OpenShift namespace
  CONFIRM_RUNNER_PAUSED  Set to 'yes' after pausing the runner in GitLab

Optional environment:
  VM_NAME                VM name, used when no argument is given
  VM_USER                VM SSH login user (default: fedora)
EOF
}

die() {
  echo "ERROR: $*" >&2
  exit 1
}

if [[ "${1:-}" == "--help" || "${1:-}" == "-h" ]]; then
  usage
  exit 0
fi

[[ "$#" -le 1 ]] || die "expected at most one VM name argument"
VM_NAME="${1:-${VM_NAME:-}}"

[[ -n "${NAMESPACE}" ]] || die "NAMESPACE is required"
[[ -n "${VM_NAME}" ]] || die "VM name is required (argument or VM_NAME)"
[[ "${VM_NAME}" =~ ^${PREFIX}-[0-9]+$ ]] || die "VM name must match ${PREFIX}-NN"
[[ "${VM_USER}" =~ ^[a-z_][a-z0-9_-]*$ ]] || die "VM_USER must be a plain Unix user name"
[[ "${CONFIRM_RUNNER_PAUSED}" == "yes" ]] || die "pause the runner in GitLab, then set CONFIRM_RUNNER_PAUSED=yes"

for command_name in oc virtctl; do
  command -v "${command_name}" >/dev/null 2>&1 || die "${command_name} is required"
done
mkdir -p -- "$(dirname "${KNOWN_HOSTS_FILE}")"

if ! oc -n "${NAMESPACE}" get vm "${VM_NAME}" -o name >/dev/null; then
  die "could not find ${VM_NAME} in namespace ${NAMESPACE}"
fi

remote_script=$(cat <<'REMOTE'
set -uo pipefail

abort() {
  printf 'RESULT=ABORTED\nREASON=%s\n' "$*"
  exit 20
}

runner_user="$(systemctl show -p User --value gitlab-runner.service 2>&1)"
if [[ ! "${runner_user}" =~ ^[a-zA-Z_][a-zA-Z0-9_-]*$ ]]; then
  abort "Could not determine a safe gitlab-runner service user: ${runner_user}"
fi
if ! id "${runner_user}" >/dev/null 2>&1; then
  abort "The gitlab-runner service user does not exist: ${runner_user}"
fi

service_state="$(systemctl is-active gitlab-runner.service 2>&1)"
main_pid="$(systemctl show -p MainPID --value gitlab-runner.service 2>&1)"
runner_was_active=0
if [[ "${service_state}" == "active" ]]; then
  runner_was_active=1
  if [[ ! "${main_pid}" =~ ^[1-9][0-9]*$ ]]; then
    abort "Could not confirm the active gitlab-runner MainPID: ${main_pid}"
  fi
  child_processes="$(pgrep -a -P "${main_pid}" 2>&1)"
  pgrep_rc=$?
  if [[ "${pgrep_rc}" -eq 0 ]]; then
    abort "The VM is not drained; executor process remains: ${child_processes}"
  elif [[ "${pgrep_rc}" -ne 1 ]]; then
    abort "Could not verify gitlab-runner child processes: ${child_processes}"
  fi
elif [[ "${service_state}" == "inactive" || "${service_state}" == "failed" ]]; then
  [[ "${main_pid}" == "0" ]] || abort "Stopped gitlab-runner has unexpected MainPID: ${main_pid}"
else
  abort "Could not confirm gitlab-runner is idle; service state is ${service_state}"
fi

containers="$(sudo -n -u "${runner_user}" podman ps --format '{{.Names}}|{{.Labels}}' 2>&1)"
containers_rc=$?
if [[ "${containers_rc}" -ne 0 ]]; then
  abort "Could not inspect running Podman containers: ${containers}"
fi
while IFS= read -r container_line; do
  container_name="${container_line%%|*}"
  case "${container_line}" in
    runner-*|openshell-*|*openshell.managed=true*|*openshell.managed:true*)
      abort "Job container is still running: ${container_name}"
      ;;
  esac
done <<< "${containers}"

work_dir=""
probe_created=0
probe_name=""
store_mutation_started=0
runner_restart_complete=0
keep_runner_stopped=0
cleanup() {
  if [[ "${probe_created}" == "1" && -n "${probe_name}" ]]; then
    sudo -n -u "${runner_user}" podman secret rm "${probe_name}" >/dev/null 2>&1 || true
  fi
  if [[ "${runner_was_active}" == "1" && "${runner_restart_complete}" == "0" && \
        "${store_mutation_started}" == "0" && "${keep_runner_stopped}" == "0" ]]; then
    printf 'Restarting gitlab-runner.service after the aborted pre-repair check.\n' >&2
    sudo -n systemctl start gitlab-runner.service >/dev/null 2>&1 || \
      printf 'WARNING: could not restore gitlab-runner.service; start it manually.\n' >&2
  fi
  if [[ -n "${work_dir}" ]]; then
    rm -rf -- "${work_dir}"
  fi
}
trap cleanup EXIT

printf 'Stopping gitlab-runner.service on the drained VM.\n'
if ! sudo -n systemctl stop gitlab-runner.service; then
  abort "Could not stop gitlab-runner.service"
fi
service_state="$(systemctl is-active gitlab-runner.service 2>&1)"
main_pid="$(systemctl show -p MainPID --value gitlab-runner.service 2>&1)"
if [[ "${service_state}" != "inactive" && "${service_state}" != "failed" ]]; then
  abort "gitlab-runner did not stop cleanly; service state is ${service_state}"
fi
if [[ "${main_pid}" != "0" ]]; then
  abort "gitlab-runner stopped with unexpected MainPID ${main_pid}"
fi

containers="$(sudo -n -u "${runner_user}" podman ps --format '{{.Names}}|{{.Labels}}' 2>&1)"
containers_rc=$?
if [[ "${containers_rc}" -ne 0 ]]; then
  keep_runner_stopped=1
  abort "Could not recheck Podman containers after stopping the runner: ${containers}"
fi
while IFS= read -r container_line; do
  container_name="${container_line%%|*}"
  case "${container_line}" in
    runner-*|openshell-*|*openshell.managed=true*|*openshell.managed:true*)
      keep_runner_stopped=1
      abort "A job container remains after stopping the runner: ${container_name}"
      ;;
  esac
done <<< "${containers}"

graph_root="$(sudo -n -u "${runner_user}" podman info --format '{{.Store.GraphRoot}}' 2>&1)"
graph_root_rc=$?
if [[ "${graph_root_rc}" -ne 0 || "${graph_root}" != /* ]]; then
  abort "Could not determine an absolute Podman GraphRoot: ${graph_root}"
fi

check_capacity() {
  local path="$1" label="$2" use_runner_user="${3:-false}"
  local output df_rc percent total avail inode_output inode_rc inode_percent inode_total inode_avail

  # Exhaustion is decided from the available count, not the utilization
  # percentage: GNU df rounds the percentage up, so a filesystem with free
  # space left can display 100%.
  if [[ "${use_runner_user}" == "true" ]]; then
    output="$(sudo -n -u "${runner_user}" df -P "${path}" 2>&1)"
    df_rc=$?
  else
    output="$(df -P "${path}" 2>&1)"
    df_rc=$?
  fi
  if [[ "${df_rc}" -ne 0 ]]; then
    abort "Could not inspect disk usage for ${label}: ${output}"
  fi
  read -r total avail percent < <(awk 'NR == 2 { gsub(/%/, "", $5); print $2, $4, $5 }' <<< "${output}")
  if [[ "${total}" =~ ^[0-9]+$ && "${total}" -gt 0 && "${avail}" =~ ^[0-9]+$ && "${avail}" -eq 0 ]]; then
    abort "The filesystem for ${label} is full (${percent}% used, no available blocks); free space before repair"
  fi

  if [[ "${use_runner_user}" == "true" ]]; then
    inode_output="$(sudo -n -u "${runner_user}" df -Pi "${path}" 2>&1)"
    inode_rc=$?
  else
    inode_output="$(df -Pi "${path}" 2>&1)"
    inode_rc=$?
  fi
  if [[ "${inode_rc}" -ne 0 ]]; then
    abort "Could not inspect inode usage for ${label}: ${inode_output}"
  fi
  read -r inode_total inode_avail inode_percent < <(awk 'NR == 2 { gsub(/%/, "", $5); print $2, $4, $5 }' <<< "${inode_output}")
  if [[ "${inode_total}" =~ ^[0-9]+$ && "${inode_total}" -gt 0 && "${inode_avail}" =~ ^[0-9]+$ && "${inode_avail}" -eq 0 ]]; then
    abort "The filesystem for ${label} has no free inodes (${inode_percent}% used); free inodes before repair"
  fi
  printf '%s_DISK_USAGE=%s\n%s_INODE_USAGE=%s\n' "${label}" "${percent:-unknown}" \
    "${label}" "${inode_percent:-unknown}"
}

check_capacity / ROOT
check_capacity "${graph_root}" PODMAN_STORAGE true

secret_dir="${graph_root%/}/secrets"
index_file="${secret_dir}/secrets.json"
data_file="${secret_dir}/filedriver/secretsdata.json"

work_dir="$(mktemp -d 2>/dev/null)"
if [[ -z "${work_dir}" || ! -d "${work_dir}" ]]; then
  abort "Could not create a temporary diagnostics directory"
fi

inspection_state="unknown"
inspect_json_file() {
  local label="$1" path="$2" stat_output stat_rc file_size parse_error parse_rc
  stat_output="$(sudo -n -u "${runner_user}" stat -c 'size=%s mode=%a owner=%U:%G' -- "${path}" 2>&1)"
  stat_rc=$?
  printf '%s_STAT_EXIT=%s\n%s_STAT=%s\n' "${label}" "${stat_rc}" "${label}" "${stat_output}"
  if [[ "${stat_rc}" -ne 0 ]]; then
    case "${stat_output}" in
      *"No such file or directory"*) inspection_state="missing" ;;
      *) inspection_state="unknown" ;;
    esac
    printf '%s_JSON_STATE=%s\n' "${label}" "${inspection_state}"
    return
  fi

  file_size="$(sudo -n -u "${runner_user}" stat -c '%s' -- "${path}" 2>&1)"
  if [[ "$?" -ne 0 ]]; then
    inspection_state="unknown"
    printf '%s_JSON_STATE=unknown\n%s_JSON_ERROR=%s\n' "${label}" "${label}" "${file_size}"
    return
  fi
  if [[ "${file_size}" == "0" ]]; then
    inspection_state="invalid"
    printf '%s_JSON_STATE=empty\n' "${label}"
    return
  fi

  # Exit 3 means the file was read but is not valid JSON. Any other failure
  # (sudo, missing python3, I/O error) leaves the state unknown.
  sudo -n -u "${runner_user}" python3 -c '
import json, sys
try:
    with open(sys.argv[1], encoding="utf-8") as stream:
        json.load(stream)
except ValueError as error:
    print(error, file=sys.stderr)
    sys.exit(3)
' "${path}" 2>"${work_dir}/${label}.json.stderr"
  parse_rc=$?
  parse_error="$(tr '\n' ' ' < "${work_dir}/${label}.json.stderr" 2>&1)"
  if [[ "${parse_rc}" -eq 0 ]]; then
    inspection_state="valid"
    printf '%s_JSON_STATE=valid\n' "${label}"
  elif [[ "${parse_rc}" -eq 3 ]]; then
    inspection_state="invalid"
    printf '%s_JSON_STATE=invalid\n%s_JSON_ERROR=%s\n' "${label}" "${label}" "${parse_error}"
  else
    inspection_state="unknown"
    printf '%s_JSON_STATE=unknown\n%s_JSON_ERROR=%s\n' "${label}" "${label}" "${parse_error}"
  fi
}

corruption_confirmed=0
inspect_json_file SECRETS_JSON "${index_file}"
index_state="${inspection_state}"
inspect_json_file SECRETSDATA_JSON "${data_file}"
data_state="${inspection_state}"
if [[ "${index_state}" == "invalid" || "${data_state}" == "invalid" ]]; then
  corruption_confirmed=1
fi
if [[ "${index_state}" == "unknown" || "${data_state}" == "unknown" ]]; then
  abort "Could not inspect both secret-store files; no files were moved"
fi

secret_ls="$(sudo -n -u "${runner_user}" podman secret ls 2>&1)"
secret_ls_rc=$?
printf 'SECRET_LS_EXIT=%s\n' "${secret_ls_rc}"
if [[ "${secret_ls_rc}" -ne 0 ]]; then
  case "${secret_ls}" in
    *"No space left on device"*|*"no space left on device"*)
      abort "Podman reports no space left on device; free space before repair"
      ;;
    *"unexpected end of JSON input"*)
      corruption_confirmed=1
      printf 'SECRET_LS_ERROR=%s\n' "${secret_ls}"
      ;;
    *"invalid character "*)
      if [[ "${corruption_confirmed}" -eq 1 ]]; then
        printf 'SECRET_LS_ERROR=%s\n' "${secret_ls}"
      else
        abort "Podman secret ls failed for a reason not confirmed as store corruption: ${secret_ls}"
      fi
      ;;
    *) abort "Podman secret ls failed for a reason not confirmed as store corruption: ${secret_ls}" ;;
  esac
fi

if [[ "${corruption_confirmed}" -eq 0 ]]; then
  probe_name="fullsend-repair-check-$(date +%s)-$$"
  printf x | sudo -n -u "${runner_user}" podman secret create "${probe_name}" - \
    >"${work_dir}/probe-create.out" 2>&1
  probe_create_rc=$?
  probe_create_output="$(cat "${work_dir}/probe-create.out")"
  if [[ "${probe_create_rc}" -eq 0 ]]; then
    probe_created=1
    sudo -n -u "${runner_user}" podman secret rm "${probe_name}" >"${work_dir}/probe-remove.out" 2>&1
    probe_remove_rc=$?
    if [[ "${probe_remove_rc}" -ne 0 ]]; then
      probe_remove_output="$(cat "${work_dir}/probe-remove.out")"
      abort "The secret create probe worked, but cleanup failed: ${probe_remove_output}"
    fi
    probe_created=0
    printf 'STORE_CHECK=healthy\n'
    printf 'Starting the stopped runner service after the successful check.\n'
    if ! sudo -n systemctl start gitlab-runner.service; then
      abort "Secret store is healthy, but gitlab-runner could not be started"
    fi
    service_state="$(systemctl is-active gitlab-runner.service 2>&1)"
    if [[ "${service_state}" != "active" ]]; then
      abort "Secret store is healthy, but runner service state is ${service_state}"
    fi
    runner_restart_complete=1
    printf 'SERVICE_STATE=%s\nRESULT=NO_REPAIR_NEEDED\n' "${service_state}"
    exit 0
  fi

  case "${probe_create_output}" in
    *"unexpected end of JSON input"*)
      corruption_confirmed=1
      printf 'PROBE_CREATE_ERROR=%s\n' "${probe_create_output}"
      ;;
    *"No space left on device"*|*"no space left on device"*)
      abort "Podman reports no space left on device; free space before repair"
      ;;
    *) abort "Podman secret create failed for a reason not confirmed as store corruption: ${probe_create_output}" ;;
  esac
fi

if [[ "${corruption_confirmed}" -ne 1 ]]; then
  abort "Secret-store corruption was not confirmed; no files were moved"
fi

stamp="$(date +%Y%m%d%H%M%S)-$$"
backup_file() {
  local path="$1" backup="${1}.broken-${stamp}" source_state backup_state

  if ! source_state="$(sudo -n -u "${runner_user}" python3 -c '
import os, sys
try:
    os.stat(sys.argv[1])
except FileNotFoundError:
    print("absent")
except OSError as error:
    print(error, file=sys.stderr)
    sys.exit(5)
else:
    print("present")
' "${path}" 2>&1)"; then
    abort "Could not inspect ${path} as ${runner_user}: ${source_state}"
  fi
  if [[ "${source_state}" != "present" && "${source_state}" != "absent" ]]; then
    abort "Could not inspect ${path} as ${runner_user}: unexpected result ${source_state}"
  fi

  if ! backup_state="$(sudo -n -u "${runner_user}" python3 -c '
import os, sys
try:
    os.stat(sys.argv[1])
except FileNotFoundError:
    print("absent")
except OSError as error:
    print(error, file=sys.stderr)
    sys.exit(5)
else:
    print("present")
' "${backup}" 2>&1)"; then
    abort "Could not inspect ${backup} as ${runner_user}: ${backup_state}"
  fi
  if [[ "${backup_state}" != "present" && "${backup_state}" != "absent" ]]; then
    abort "Could not inspect ${backup} as ${runner_user}: unexpected result ${backup_state}"
  fi

  if [[ "${backup_state}" == "present" ]]; then
    abort "Backup path already exists: ${backup}"
  fi
  if [[ "${source_state}" == "present" ]]; then
    if ! sudo -n -u "${runner_user}" mv -- "${path}" "${backup}"; then
      abort "Could not move ${path} to ${backup}; runner remains stopped"
    fi
    printf 'BACKUP=%s\n' "${backup}"
  else
    printf 'BACKUP=%s (source file was absent)\n' "${backup}"
  fi
}

store_mutation_started=1
backup_file "${index_file}"
backup_file "${data_file}"

secret_ls="$(sudo -n -u "${runner_user}" podman secret ls 2>&1)"
secret_ls_rc=$?
if [[ "${secret_ls_rc}" -ne 0 ]]; then
  abort "Podman secret ls failed after moving the broken files: ${secret_ls}"
fi

probe_name="fullsend-repair-verify-$(date +%s)-$$"
printf x | sudo -n -u "${runner_user}" podman secret create "${probe_name}" - \
  >"${work_dir}/verify-create.out" 2>&1
verify_create_rc=$?
verify_create_output="$(cat "${work_dir}/verify-create.out")"
if [[ "${verify_create_rc}" -ne 0 ]]; then
  abort "Podman secret create still fails after repair: ${verify_create_output}"
fi
probe_created=1
sudo -n -u "${runner_user}" podman secret rm "${probe_name}" >"${work_dir}/verify-remove.out" 2>&1
verify_remove_rc=$?
verify_remove_output="$(cat "${work_dir}/verify-remove.out")"
if [[ "${verify_remove_rc}" -ne 0 ]]; then
  abort "Podman secret remove failed after repair: ${verify_remove_output}"
fi
probe_created=0

inspect_json_file SECRETS_JSON "${index_file}"
[[ "${inspection_state}" == "valid" ]] || abort "Rebuilt secrets.json is not valid JSON; runner remains stopped"
inspect_json_file SECRETSDATA_JSON "${data_file}"
[[ "${inspection_state}" == "valid" ]] || abort "Rebuilt secretsdata.json is not valid JSON; runner remains stopped"

printf 'STORE_CHECK=repaired\n'
printf 'Starting gitlab-runner.service; GitLab must remain paused until you resume maintenance.\n'
if ! sudo -n systemctl start gitlab-runner.service; then
  abort "Secret store was repaired, but gitlab-runner could not be started"
fi
service_state="$(systemctl is-active gitlab-runner.service 2>&1)"
if [[ "${service_state}" != "active" ]]; then
  abort "Secret store was repaired, but runner service state is ${service_state}"
fi
runner_restart_complete=1
printf 'SERVICE_STATE=%s\nRESULT=REPAIRED\n' "${service_state}"
REMOTE
)

printf 'Repair target: %s in namespace %s\n' "${VM_NAME}" "${NAMESPACE}"
if ! virtctl -n "${NAMESPACE}" ssh "${VM_USER}@vm/${VM_NAME}" \
  -t "-o BatchMode=yes" \
  -t "-o StrictHostKeyChecking=accept-new" \
  -t "-o UserKnownHostsFile=${KNOWN_HOSTS_FILE}" \
  -t "-o HostKeyAlias=vm.${VM_NAME}.${NAMESPACE}" \
  -t "-o ConnectTimeout=10" \
  -c "${remote_script}"; then
  die "repair did not complete successfully; inspect the remote output above"
fi
