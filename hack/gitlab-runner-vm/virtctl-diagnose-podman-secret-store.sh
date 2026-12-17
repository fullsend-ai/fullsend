#!/usr/bin/env bash
#
# virtctl-diagnose-podman-secret-store.sh — collect Podman secret-store
# diagnostics from GitLab Runner VMs in an OpenShift namespace.
#
# The script does not stop services or copy secret payload files. On each
# drained VM whose gitlab-runner service is stopped, it creates and removes a
# throwaway Podman secret to confirm whether the store can be written.
#
# Usage:
#   NAMESPACE=my-namespace \
#   ./virtctl-diagnose-podman-secret-store.sh [vm-name ...]
#
# With no VM names, checks every fullsend-gitlab-runner-NN VM in NAMESPACE.
# Set OUTPUT_DIR to choose where the local diagnostic bundle is written.
# VM_USER defaults to fedora; set it for VMs provisioned with another login.
#
set -euo pipefail
umask 077

readonly PREFIX="fullsend-gitlab-runner"
NAMESPACE="${NAMESPACE:-}"
VM_USER="${VM_USER:-fedora}"
OUTPUT_DIR="${OUTPUT_DIR:-}"
KNOWN_HOSTS_FILE="${XDG_CACHE_HOME:-${HOME}/.cache}/fullsend/virtctl-runner-vm/known_hosts"

usage() {
  cat <<EOF
Usage: NAMESPACE=<namespace> $0 [vm-name ...]

Collect Podman secret-store diagnostics from runner VMs. If no VM names are
provided, every ${PREFIX}-NN VM in NAMESPACE is checked.

Environment:
  NAMESPACE   OpenShift namespace (required)
  VM_USER     VM SSH login user (default: fedora)
  OUTPUT_DIR  New local directory for the diagnostic bundle; defaults to /tmp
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

[[ -n "${NAMESPACE}" ]] || die "NAMESPACE is required"
[[ "${VM_USER}" =~ ^[a-z_][a-z0-9_-]*$ ]] || die "VM_USER must be a plain Unix user name"

for command_name in oc virtctl mktemp date awk; do
  command -v "${command_name}" >/dev/null 2>&1 || die "${command_name} is required"
done
mkdir -p -- "$(dirname "${KNOWN_HOSTS_FILE}")"

vm_names=()
if [[ "$#" -gt 0 ]]; then
  for vm_name in "$@"; do
    [[ "${vm_name}" =~ ^${PREFIX}-[0-9]+$ ]] || die "invalid VM name '${vm_name}'"
    vm_names+=("${vm_name}")
  done
else
  if ! vm_resources=$(oc -n "${NAMESPACE}" get vm -o name); then
    die "could not list VMs in namespace ${NAMESPACE}"
  fi
  while IFS= read -r resource; do
    vm_name="${resource##*/}"
    if [[ "${vm_name}" =~ ^${PREFIX}-[0-9]+$ ]]; then
      vm_names+=("${vm_name}")
    fi
  done <<< "${vm_resources}"
fi

[[ "${#vm_names[@]}" -gt 0 ]] || die "no ${PREFIX}-NN VMs found in ${NAMESPACE}"

if [[ -z "${OUTPUT_DIR}" ]]; then
  OUTPUT_DIR="$(mktemp -d "/tmp/fullsend-podman-secret-diagnostics-$(date +%Y%m%d%H%M%S).XXXXXX")"
else
  [[ ! -e "${OUTPUT_DIR}" ]] || die "OUTPUT_DIR already exists: ${OUTPUT_DIR}"
  mkdir -p -- "${OUTPUT_DIR}"
  chmod 700 -- "${OUTPUT_DIR}"
fi

cat > "${OUTPUT_DIR}/README.txt" <<'EOF'
Podman secret-store diagnostic bundle

At the bundle root:
  target.txt       current oc context and API server

Each VM directory contains:
  diagnostics.txt  command results, file metadata, JSON parse status, finding
  ssh.stderr       virtctl/SSH errors, if any

Findings:
  CORRUPT      a secret-store JSON file is empty/invalid, or Podman reports
               "unexpected end of JSON input" while listing/creating a secret
  HEALTHY      the drained, stopped VM listed, created, and removed a probe;
               both secret-store files were valid JSON
  DISK_FULL    the filesystem containing Podman storage, or its inodes, is
               full and no secret-store corruption finding was made
  NOT_DRAINED  the script could not confirm there were no executor processes
               and no runner-/openshell- containers; no probe was attempted
  REVIEW       evidence was incomplete, the probe was unsafe, or it failed
               for another reason
  SSH_FAILED   virtctl could not collect diagnostics from the VM

The bundle does not copy secrets.json or secretsdata.json contents. It records
only file metadata, JSON validity/error/shape summaries, Podman secret
names/list output, command errors, and disk state. Review diagnostics.txt
before sharing the bundle outside the team.
EOF

printf 'vm\tfinding\tdiagnostics\n' > "${OUTPUT_DIR}/summary.tsv"

{
  printf 'NAMESPACE=%s\n' "${NAMESPACE}"
  if current_context=$(oc config current-context 2>&1); then
    printf 'CURRENT_CONTEXT=%s\n' "${current_context}"
  else
    printf 'CURRENT_CONTEXT_ERROR=%s\n' "${current_context}"
  fi
  if api_server=$(oc whoami --show-server 2>&1); then
    printf 'API_SERVER=%s\n' "${api_server}"
  else
    printf 'API_SERVER_ERROR=%s\n' "${api_server}"
  fi
} > "${OUTPUT_DIR}/target.txt"

remote_script=$(cat <<'REMOTE'
set +e

work_dir="$(mktemp -d 2>/dev/null)"
if [[ -z "${work_dir}" || ! -d "${work_dir}" ]]; then
  echo "FINDING=REVIEW"
  echo "ERROR=Could not create a temporary diagnostics directory on the VM"
  exit 0
fi

probe_created=0
probe_name=""
runner_user=""
cleanup() {
  if [[ "${probe_created}" == "1" && -n "${runner_user}" && -n "${probe_name}" ]]; then
    sudo -n -u "${runner_user}" podman secret rm "${probe_name}" >/dev/null 2>&1 || true
  fi
  rm -rf -- "${work_dir}"
}
trap cleanup EXIT

service_state="$(systemctl is-active gitlab-runner.service 2>&1)"
main_pid="$(systemctl show -p MainPID --value gitlab-runner.service 2>&1)"
runner_user="$(systemctl show -p User --value gitlab-runner.service 2>&1)"

runner_user_valid=1
case "${runner_user}" in
  ""|*[!a-zA-Z0-9_-]*|[!a-zA-Z_]* ) runner_user_valid=0 ;;
esac

executor_state="unknown"
if [[ "${main_pid}" == "0" ]]; then
  case "${service_state}" in
    inactive|failed) executor_state="idle" ;;
  esac
elif [[ "${main_pid}" =~ ^[1-9][0-9]*$ ]]; then
  if pgrep -P "${main_pid}" >/dev/null 2>&1; then
    executor_state="busy"
  else
    pgrep_rc=$?
    if [[ "${pgrep_rc}" -eq 1 ]]; then
      case "${service_state}" in
        active) executor_state="idle" ;;
      esac
    fi
  fi
fi

containers_output=""
containers_rc=1
containers_state="unknown"
if [[ "${runner_user_valid}" == "1" ]]; then
  containers_output="$(sudo -n -u "${runner_user}" podman ps --format '{{.Names}}|{{.Labels}}' 2>&1)"
  containers_rc=$?
  if [[ "${containers_rc}" -eq 0 ]]; then
    containers_state="clear"
    while IFS= read -r container_line; do
      case "${container_line}" in
        runner-*|openshell-*|*openshell.managed=true*|*openshell.managed:true*) containers_state="busy" ;;
      esac
    done <<< "${containers_output}"
  fi
fi

drained="unknown"
if [[ "${executor_state}" == "idle" && "${containers_state}" == "clear" ]]; then
  drained="yes"
elif [[ "${executor_state}" == "busy" || "${containers_state}" == "busy" ]]; then
  drained="no"
fi

root_df="$(df -h / 2>&1)"
root_df_rc=$?
root_inode_df="$(df -i / 2>&1)"
root_inode_df_rc=$?

graph_root=""
podman_info_output=""
podman_info_rc=1
secret_ls_output=""
secret_ls_rc=1
if [[ "${runner_user_valid}" == "1" ]]; then
  podman_info_output="$(sudo -n -u "${runner_user}" podman info --format '{{.Store.GraphRoot}}' 2>&1)"
  podman_info_rc=$?
  if [[ "${podman_info_rc}" -eq 0 ]]; then
    graph_root="${podman_info_output}"
  fi
fi

probe_state="skipped"
probe_create_rc="not-run"
probe_remove_rc="not-run"
probe_create_stdout=""
probe_create_stderr=""
probe_remove_output=""
store_inspection_state="skipped"
if [[ "${drained}" == "yes" && "${runner_user_valid}" == "1" ]]; then
  case "${service_state}" in
    inactive|failed)
      store_inspection_state="attempted"
      secret_ls_output="$(sudo -n -u "${runner_user}" podman secret ls 2>&1)"
      secret_ls_rc=$?
      probe_state="attempted"
      probe_name="fullsend-diagnostic-$(date +%s)-$$"
      printf x | sudo -n -u "${runner_user}" podman secret create "${probe_name}" - \
        > "${work_dir}/probe-create.stdout" 2> "${work_dir}/probe-create.stderr"
      probe_create_rc=$?
      probe_create_stdout="$(cat "${work_dir}/probe-create.stdout")"
      probe_create_stderr="$(cat "${work_dir}/probe-create.stderr")"
      if [[ "${probe_create_rc}" -eq 0 ]]; then
        probe_created=1
        probe_remove_output="$(sudo -n -u "${runner_user}" podman secret rm "${probe_name}" 2>&1)"
        probe_remove_rc=$?
        if [[ "${probe_remove_rc}" -eq 0 ]]; then
          probe_created=0
        fi
      fi
      ;;
  esac
fi

index_json_state="unknown"
data_json_state="unknown"
inspect_json_file() {
  label="$1"
  path="$2"
  printf '\n--- %s ---\n' "${label}"
  stat_output="$(sudo -n -u "${runner_user}" stat -c 'size=%s mode=%a owner=%U:%G mtime=%y' -- "${path}" 2>&1)"
  stat_rc=$?
  printf 'STAT_EXIT=%s\n%s\n' "${stat_rc}" "${stat_output}"
  if [[ "${stat_rc}" -ne 0 ]]; then
    case "${stat_output}" in
      *"No such file or directory"*) printf 'FILE_STATE=missing\n' ;;
      *) printf 'FILE_STATE=unknown (stat failed)\n' ;;
    esac
    return
  fi

  file_size="$(sudo -n -u "${runner_user}" stat -c '%s' -- "${path}" 2>/dev/null)"
  if [[ "$?" -ne 0 ]]; then
    printf 'JSON_STATE=unknown (could not read file size)\n'
    return
  fi
  if [[ "${file_size}" == "0" ]]; then
    printf 'JSON_STATE=empty\n'
    if [[ "${label}" == "secrets.json" ]]; then index_json_state="empty"; else data_json_state="empty"; fi
    return
  fi

  if sudo -n -u "${runner_user}" python3 -c '
import collections, json, sys
try:
    with open(sys.argv[1], encoding="utf-8") as stream:
        data = json.load(stream)
except ValueError as error:
    print(error, file=sys.stderr)
    sys.exit(3)
if isinstance(data, dict):
    values = list(data.values())
    root_kind = "object"
    root_count = len(data)
elif isinstance(data, list):
    values = data
    root_kind = "array"
    root_count = len(data)
else:
    values = []
    root_kind = type(data).__name__
    root_count = 1
counts = collections.Counter(type(value).__name__ for value in values)
child_types = ",".join("{}:{}".format(name, counts[name]) for name in sorted(counts))
print("JSON_ROOT_TYPE={}".format(root_kind))
print("JSON_ROOT_ITEMS={}".format(root_count))
print("JSON_CHILD_TYPES={}".format(child_types or "none"))
' "${path}" > "${work_dir}/${label}.json.shape" 2> "${work_dir}/${label}.json.stderr"; then
    printf 'JSON_STATE=valid\n'
    cat "${work_dir}/${label}.json.shape"
    if [[ "${label}" == "secrets.json" ]]; then index_json_state="valid"; else data_json_state="valid"; fi
  else
    # Exit 3 means the file was read but is not valid JSON. Any other
    # failure (sudo, missing python3, I/O error) leaves the state unknown.
    parse_rc=$?
    parse_error="$(tr '\n' ' ' < "${work_dir}/${label}.json.stderr")"
    if [[ "${parse_rc}" -eq 3 ]]; then
      printf 'JSON_STATE=invalid\nJSON_ERROR=%s\n' "${parse_error}"
      if [[ "${label}" == "secrets.json" ]]; then index_json_state="invalid"; else data_json_state="invalid"; fi
    else
      printf 'JSON_STATE=unknown (parser failed with exit %s)\nJSON_ERROR=%s\n' "${parse_rc}" "${parse_error}"
    fi
  fi
}

secret_dir=""
if [[ "${podman_info_rc}" -eq 0 && -n "${graph_root}" ]]; then
  secret_dir="${graph_root%/}/secrets"
fi

if [[ "${drained}" == "yes" && "${runner_user_valid}" == "1" && \
      ( "${service_state}" == "inactive" || "${service_state}" == "failed" ) && \
      -n "${secret_dir}" ]]; then
  inspect_json_file "secrets.json" "${secret_dir}/secrets.json"
  inspect_json_file "secretsdata.json" "${secret_dir}/filedriver/secretsdata.json"
fi

secret_error="${secret_ls_output} ${probe_create_stderr} ${probe_create_stdout}"
json_error=""
case "${secret_error}" in
  *"unexpected end of JSON input"*) json_error="yes" ;;
esac

# Report ok, full, or unknown for one df check. GraphRoot may sit under the
# runner user's private directory, so it is checked as that user. A failed
# check is "unknown", never "ok". Exhaustion comes from the available count
# (column 4), not the utilization percentage: GNU df rounds the percentage up,
# so a filesystem with free space left can display 100%. Btrfs allocates inodes
# dynamically and df -Pi reports "-" (or, on GNU df, "0 0 0 -") for its inode
# figures; that is "ok" only after stat confirms the filesystem type is btrfs.
disk_check_state() {
  local df_flags="$1" filesystem="$2" as_runner="$3" df_output df_rc total avail
  local fs_type fs_type_rc
  local -a as_user=()
  if [[ "${as_runner}" == "1" ]]; then
    if [[ "${runner_user_valid}" != "1" ]]; then
      echo "unknown"
      return
    fi
    as_user=(sudo -n -u "${runner_user}")
  fi
  df_output="$("${as_user[@]}" df "${df_flags}" "${filesystem}" 2>/dev/null)"
  df_rc=$?
  if [[ "${df_rc}" -ne 0 ]]; then
    echo "unknown"
    return
  fi
  read -r total avail < <(awk 'NR == 2 { print $2, $4 }' <<< "${df_output}")
  if [[ "${avail}" =~ ^[0-9]+$ && "${total}" =~ ^[0-9]+$ && "${total}" -gt 0 ]]; then
    if [[ "${avail}" -eq 0 ]]; then
      echo "full"
    else
      echo "ok"
    fi
  elif [[ "${df_flags}" == "-Pi" && \
          ( ( "${total}" == "-" && "${avail}" == "-" ) || \
            ( "${total}" == "0" && "${avail}" == "0" ) ) ]]; then
    fs_type="$("${as_user[@]}" stat -f -c '%T' -- "${filesystem}" 2>/dev/null)"
    fs_type_rc=$?
    if [[ "${fs_type_rc}" -eq 0 && "${fs_type}" == "btrfs" ]]; then
      echo "ok"
    else
      echo "unknown"
    fi
  else
    echo "unknown"
  fi
}

root_space_state="$(disk_check_state -P / 0)"
root_inode_state="$(disk_check_state -Pi / 0)"
graph_space_state="unknown"
graph_inode_state="unknown"
if [[ -n "${graph_root}" ]]; then
  graph_space_state="$(disk_check_state -P "${graph_root}" 1)"
  graph_inode_state="$(disk_check_state -Pi "${graph_root}" 1)"
fi
# Three states: "yes" if any check is full, "unknown" if no check is full but
# a required check could not complete, "no" only when every check succeeded.
disk_full="no"
for state in "${root_space_state}" "${root_inode_state}" \
             "${graph_space_state}" "${graph_inode_state}"; do
  if [[ "${state}" == "full" ]]; then
    disk_full="yes"
  elif [[ "${state}" != "ok" && "${disk_full}" == "no" ]]; then
    disk_full="unknown"
  fi
done
case "${secret_error}" in
  *"No space left on device"*|*"no space left on device"*) disk_full="yes" ;;
esac

finding="REVIEW"
if [[ "${index_json_state}" == "empty" || "${index_json_state}" == "invalid" || \
        "${data_json_state}" == "empty" || "${data_json_state}" == "invalid" || \
        "${json_error}" == "yes" ]]; then
  finding="CORRUPT"
elif [[ "${disk_full}" == "yes" ]]; then
  finding="DISK_FULL"
elif [[ "${drained}" != "yes" ]]; then
  finding="NOT_DRAINED"
elif [[ "${disk_full}" == "no" && \
        "${probe_state}" == "attempted" && "${probe_create_rc}" -eq 0 && \
        "${probe_remove_rc}" -eq 0 && "${secret_ls_rc}" -eq 0 && \
        "${index_json_state}" == "valid" && "${data_json_state}" == "valid" ]]; then
  finding="HEALTHY"
fi

printf 'SERVICE_STATE=%s\n' "${service_state}"
printf 'MAIN_PID=%s\nEXECUTOR_STATE=%s\n' "${main_pid}" "${executor_state}"
printf 'RUNNER_USER=%s\nRUNNER_USER_VALID=%s\n' "${runner_user}" "${runner_user_valid}"
printf 'CONTAINERS_EXIT=%s\nCONTAINER_STATE=%s\nCONTAINERS:\n%s\n' \
  "${containers_rc}" "${containers_state}" "${containers_output}"
printf 'DRAINED=%s\n' "${drained}"
printf '\n--- root filesystem ---\nEXIT=%s\n%s\n' "${root_df_rc}" "${root_df}"
printf '\n--- root inode usage ---\nEXIT=%s\n%s\n' "${root_inode_df_rc}" "${root_inode_df}"
printf '\n--- Podman GraphRoot ---\nEXIT=%s\n%s\n' "${podman_info_rc}" "${podman_info_output}"
printf '\n--- podman secret ls ---\nEXIT=%s\n%s\n' "${secret_ls_rc}" "${secret_ls_output}"
printf '\nPROBE_STATE=%s\nPROBE_CREATE_EXIT=%s\nPROBE_CREATE_STDOUT=%s\nPROBE_CREATE_STDERR=%s\n' \
  "${probe_state}" "${probe_create_rc}" "${probe_create_stdout}" "${probe_create_stderr}"
printf 'PROBE_REMOVE_EXIT=%s\nPROBE_REMOVE_OUTPUT=%s\n' "${probe_remove_rc}" "${probe_remove_output}"
printf 'STORE_INSPECTION=%s\n' "${store_inspection_state}"
printf 'SECRETS_JSON_STATE=%s\nSECRETSDATA_JSON_STATE=%s\n' \
  "${index_json_state}" "${data_json_state}"
printf 'ROOT_SPACE=%s\nROOT_INODES=%s\n' "${root_space_state}" "${root_inode_state}"
printf 'GRAPHROOT_SPACE=%s\nGRAPHROOT_INODES=%s\n' "${graph_space_state}" "${graph_inode_state}"
printf 'DISK_FULL=%s\nFINDING=%s\n' "${disk_full}" "${finding}"
REMOTE
)

for vm_name in "${vm_names[@]}"; do
  vm_dir="${OUTPUT_DIR}/${vm_name}"
  mkdir -m 700 -- "${vm_dir}"
  diagnostics_file="${vm_dir}/diagnostics.txt"
  ssh_stderr_file="${vm_dir}/ssh.stderr"

  {
    printf 'VM=%s\nNAMESPACE=%s\nVM_USER=%s\nCOLLECTED_AT=%s\n' \
      "${vm_name}" "${NAMESPACE}" "${VM_USER}" "$(date -Is)"
    printf '\n'
  } > "${diagnostics_file}"

  if virtctl -n "${NAMESPACE}" ssh "${VM_USER}@vm/${vm_name}" \
    -t "-o BatchMode=yes" \
    -t "-o StrictHostKeyChecking=accept-new" \
    -t "-o UserKnownHostsFile=${KNOWN_HOSTS_FILE}" \
    -t "-o HostKeyAlias=vm.${vm_name}.${NAMESPACE}" \
    -t "-o ConnectTimeout=10" \
    -c "${remote_script}" >> "${diagnostics_file}" 2> "${ssh_stderr_file}"; then
    finding="$(awk -F= '$1 == "FINDING" { value=$2 } END { print value }' "${diagnostics_file}")"
    if [[ -z "${finding}" ]]; then
      finding="REVIEW"
      printf 'FINDING=%s\n' "${finding}" >> "${diagnostics_file}"
    fi
  else
    finding="SSH_FAILED"
    printf 'FINDING=%s\n' "${finding}" >> "${diagnostics_file}"
  fi

  printf '%s\t%s\t%s\n' "${vm_name}" "${finding}" "${diagnostics_file}" >> "${OUTPUT_DIR}/summary.tsv"
  printf '%s %s\n' "${vm_name}" "${finding}"
done

printf 'Diagnostic bundle: %s\n' "${OUTPUT_DIR}"
