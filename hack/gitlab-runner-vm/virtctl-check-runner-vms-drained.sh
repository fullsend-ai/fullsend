#!/usr/bin/env bash
#
# virtctl-check-runner-vms-drained.sh — print a compact drain status for
# each fullsend GitLab Runner VM in an OpenShift namespace.
#
# Usage:
#   NAMESPACE=my-namespace ./virtctl-check-runner-vms-drained.sh
#
# Status per VM: "✓" drained, "x" busy or not confirmed drained, "? (...)" the
# check could not run. "? (host key changed ...)" means the VM's SSH host key no
# longer matches known_hosts; the line prints the ssh-keygen -R command to run
# if the VM was recreated.
#
set -euo pipefail

readonly PREFIX="fullsend-gitlab-runner"
NAMESPACE="${NAMESPACE:-}"
VM_USER="${VM_USER:-fedora}"
KNOWN_HOSTS_FILE="${XDG_CACHE_HOME:-${HOME}/.cache}/fullsend/virtctl-runner-vm/known_hosts"

usage() {
  awk 'NR == 1 { next } /^[^#]/ { exit } { sub(/^# ?/, ""); print }' "$0"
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

for command_name in oc virtctl; do
  command -v "${command_name}" >/dev/null 2>&1 || die "${command_name} is required"
done
mkdir -p -- "$(dirname "${KNOWN_HOSTS_FILE}")"

if ! vm_resources="$(oc -n "${NAMESPACE}" get vm -o name)"; then
  die "could not list VMs in namespace ${NAMESPACE}"
fi

vm_names=()
while IFS= read -r resource; do
  vm_name="${resource##*/}"
  if [[ "${vm_name}" =~ ^${PREFIX}-[0-9]+$ ]]; then
    vm_names+=("${vm_name}")
  fi
done <<< "${vm_resources}"
[[ "${#vm_names[@]}" -gt 0 ]] || die "no ${PREFIX}-NN VMs found in ${NAMESPACE}"

remote_check=$(cat <<'REMOTE'
set -uo pipefail

not_drained() {
  printf '__NOT_DRAINED__\n'
  exit 0
}

service_state="$(systemctl is-active gitlab-runner.service 2>&1)"
main_pid="$(systemctl show -p MainPID --value gitlab-runner.service 2>&1)"
runner_user="$(systemctl show -p User --value gitlab-runner.service 2>&1)"

if [[ ! "${runner_user}" =~ ^[a-zA-Z_][a-zA-Z0-9_-]*$ ]]; then
  not_drained
fi

if [[ "${main_pid}" == "0" ]]; then
  case "${service_state}" in
    inactive|failed) ;;
    *) not_drained ;;
  esac
elif [[ "${main_pid}" =~ ^[1-9][0-9]*$ && "${service_state}" == "active" ]]; then
  if pgrep -P "${main_pid}" >/dev/null 2>&1; then
    not_drained
  else
    pgrep_rc=$?
    [[ "${pgrep_rc}" -eq 1 ]] || not_drained
  fi
else
  not_drained
fi

containers="$(sudo -n -u "${runner_user}" podman ps --format '{{.Names}}|{{.Labels}}' 2>&1)"
[[ "$?" -eq 0 ]] || not_drained
while IFS= read -r container_line; do
  case "${container_line}" in
    runner-*|openshell-*|*openshell.managed=true*|*openshell.managed:true*) not_drained ;;
  esac
done <<< "${containers}"
printf '__DRAINED__\n'
REMOTE
)

ssh_stderr_file="$(mktemp)"
trap 'rm -f -- "${ssh_stderr_file}"' EXIT

for vm_name in "${vm_names[@]}"; do
  remote_output=""
  host_key_alias="vm.${vm_name}.${NAMESPACE}"
  if remote_output="$(virtctl -n "${NAMESPACE}" ssh "${VM_USER}@vm/${vm_name}" \
    -t "-o BatchMode=yes" \
    -t "-o StrictHostKeyChecking=accept-new" \
    -t "-o UserKnownHostsFile=${KNOWN_HOSTS_FILE}" \
    -t "-o HostKeyAlias=${host_key_alias}" \
    -t "-o ConnectTimeout=10" \
    -c "${remote_check}" 2>"${ssh_stderr_file}")"; then
    case "${remote_output}" in
      *__DRAINED__*) printf '%s ✓\n' "${vm_name}" ;;
      *__NOT_DRAINED__*) printf '%s x\n' "${vm_name}" ;;
      *) printf '%s ? (unexpected SSH response)\n' "${vm_name}" ;;
    esac
  elif grep -q 'REMOTE HOST IDENTIFICATION HAS CHANGED' "${ssh_stderr_file}" 2>/dev/null || \
    [[ "${remote_output}" == *"REMOTE HOST IDENTIFICATION HAS CHANGED"* ]]; then
    printf '%s ? (host key changed; if the VM was recreated, run: ssh-keygen -R "%s" -f "%s")\n' \
      "${vm_name}" "${host_key_alias}" "${KNOWN_HOSTS_FILE}"
  else
    printf '%s ? (SSH failed)\n' "${vm_name}"
  fi
done
