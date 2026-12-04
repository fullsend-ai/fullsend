#!/usr/bin/env bash
#
# virtctl-check-runner-vms-drained.sh — print a compact drain status for
# each fullsend GitLab Runner VM in an OpenShift namespace.
#
# Usage:
#   NAMESPACE=my-namespace ./virtctl-check-runner-vms-drained.sh
#
set -euo pipefail

readonly PREFIX="fullsend-gitlab-runner"
NAMESPACE="${NAMESPACE:-}"
VM_USER="${VM_USER:-fedora}"

die() {
  echo "ERROR: $*" >&2
  exit 1
}

[[ -n "${NAMESPACE}" ]] || die "NAMESPACE is required"
[[ "${VM_USER}" =~ ^[a-z_][a-z0-9_-]*$ ]] || die "VM_USER must be a plain Unix user name"

for command_name in oc virtctl; do
  command -v "${command_name}" >/dev/null 2>&1 || die "${command_name} is required"
done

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

service_state="$(systemctl is-active gitlab-runner.service 2>&1)"
main_pid="$(systemctl show -p MainPID --value gitlab-runner.service 2>&1)"
runner_user="$(systemctl show -p User --value gitlab-runner.service 2>&1)"

if [[ ! "${runner_user}" =~ ^[a-zA-Z_][a-zA-Z0-9_-]*$ ]]; then
  exit 1
fi

if [[ "${main_pid}" == "0" ]]; then
  case "${service_state}" in
    inactive|failed) ;;
    *) exit 1 ;;
  esac
elif [[ "${main_pid}" =~ ^[1-9][0-9]*$ && "${service_state}" == "active" ]]; then
  if pgrep -P "${main_pid}" >/dev/null 2>&1; then
    exit 1
  else
    pgrep_rc=$?
    [[ "${pgrep_rc}" -eq 1 ]] || exit 1
  fi
else
  exit 1
fi

containers="$(sudo -n -u "${runner_user}" podman ps --format '{{.Names}}|{{.Labels}}' 2>&1)"
[[ "$?" -eq 0 ]] || exit 1
while IFS= read -r container_line; do
  case "${container_line}" in
    runner-*|openshell-*|*openshell.managed=true*|*openshell.managed:true*) exit 1 ;;
  esac
done <<< "${containers}"
REMOTE
)

for vm_name in "${vm_names[@]}"; do
  if virtctl -n "${NAMESPACE}" ssh "${VM_USER}@vm/${vm_name}" \
    -t "-o BatchMode=yes" \
    -t "-o StrictHostKeyChecking=accept-new" \
    -t "-o ConnectTimeout=10" \
    -c "${remote_check}" >/dev/null 2>&1; then
    printf '%s ✓\n' "${vm_name}"
  else
    printf '%s x\n' "${vm_name}"
  fi
done
