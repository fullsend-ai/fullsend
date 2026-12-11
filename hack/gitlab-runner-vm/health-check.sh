#!/usr/bin/env bash
#
# health-check.sh — Read-only health check for GitLab Runner VMs.
#
# For each runner VM (all fullsend-gitlab-runner-NN VMs, or the ones named),
# this script:
#   1. Checks the VM is running (oc for OpenShift, gcloud for GCE).
#   2. Streams health-probe.sh to the VM over SSH and runs it with sudo. The
#      probe checks gitlab-runner, the OS update and Podman prune timers,
#      free disk, rootless Podman, the Podman secret store, the executor
#      paths, leftover job containers, abandoned image pulls in /var/tmp
#      and `gitlab-runner verify`.
#   3. When GL_TOKEN and GITLAB_URL are set, asks GitLab for each runner's
#      status and paused flag, and for jobs that failed with a runner system
#      failure in the last FULLSEND_HEALTH_JOB_WINDOW_MIN minutes, looking up
#      at most 20 of them in the project jobs API (a broken
#      secret store or executor shows up there first).
#
# It changes nothing on the VMs or in GitLab. Run it on a schedule and alert
# on a non-zero exit to find a broken runner before users do.
#
# Output: one tab-separated line per check on stdout:
#
#   <target>  <check>  <OK|WARN|FAIL|SKIP>  <detail>
#
# <target> is a VM name or runner/<id>. A summary goes to stderr.
#
# Exit status: 0 when no check failed (WARN and SKIP do not fail), 1 when
# any check failed, 2 on a usage or configuration error.
#
# Platform (set exactly one):
#   NAMESPACE    — OpenShift namespace (uses oc and virtctl)
#   GCP_PROJECT  — GCE project (uses gcloud); GCP_ZONE is then required
#
# Optional environment variables:
#   GL_TOKEN     — GitLab token with the manage_runner scope (GitLab requires
#                  it for GET /runners/:id; the api + manage_runner token the
#                  other scripts use works) and access to the runner's
#                  projects. With GITLAB_URL, enables the GitLab checks.
#   GITLAB_URL   — GitLab instance URL (https://...)
#   RUNNER_IDS   — space-separated runner IDs to check in GitLab. Set this
#                  for a shared (runner-hub) runner, whose one registration
#                  serves every VM. Without it, each VM's own runner is found
#                  by its description (<namespace>/<vm> or <project>/<vm>).
#   FULLSEND_HEALTH_JOB_WINDOW_MIN — minutes of failed jobs to look at (60)
#   FULLSEND_HEALTH_SSH_TIMEOUT_SEC — seconds allowed per VM probe (180)
#   VM_USER      — OpenShift VM login user (default: fedora)
#   GCP_ZONE     — GCE zone (required with GCP_PROJECT)
#   GCP_USE_IAP  — GCE: tunnel SSH through IAP (default: true)
#   FULLSEND_HEALTH_DISK_WARN_GIB, FULLSEND_HEALTH_DISK_FAIL_GIB,
#   FULLSEND_HEALTH_HOLD_MAX_SEC — passed to health-probe.sh (see its header)
#
# Arguments:
#   <vm-name>    — one or more VMs to check (default: every runner VM)
#
# Usage:
#   NAMESPACE=my-ns ./health-check.sh
#
#   GL_TOKEN=glpat-xxx GITLAB_URL=https://gitlab.example.com RUNNER_IDS=42 \
#     NAMESPACE=my-ns ./health-check.sh fullsend-gitlab-runner-01
#
#   GCP_PROJECT=my-project GCP_ZONE=us-central1-a ./health-check.sh
#
set -uo pipefail

NAMESPACE="${NAMESPACE:-}"
GCP_PROJECT="${GCP_PROJECT:-}"
GCP_ZONE="${GCP_ZONE:-}"
GCP_USE_IAP="${GCP_USE_IAP:-true}"
GITLAB_URL="${GITLAB_URL:-}"
RUNNER_IDS="${RUNNER_IDS:-}"
VM_USER="${VM_USER:-fedora}"
JOB_WINDOW_MIN="${FULLSEND_HEALTH_JOB_WINDOW_MIN:-60}"
SSH_TIMEOUT_SEC="${FULLSEND_HEALTH_SSH_TIMEOUT_SEC:-180}"
PREFIX="fullsend-gitlab-runner"
MAX_JOB_LOOKUPS=20
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROBE="${SCRIPT_DIR}/health-probe.sh"

# shellcheck source=lib.sh
source "${SCRIPT_DIR}/lib.sh"

if [ "${1:-}" = "--help" ] || [ "${1:-}" = "-h" ]; then
  awk 'NR==1{next} /^[^#]/{exit} {sub(/^# ?/, ""); print}' "$0"
  exit 0
fi

config_error() {
  echo "ERROR: $*" >&2
  exit 2
}

if [ -n "${NAMESPACE}" ] && [ -n "${GCP_PROJECT}" ]; then
  config_error "NAMESPACE and GCP_PROJECT are mutually exclusive — set one, not both"
elif [ -n "${NAMESPACE}" ]; then
  platform=openshift
  owner="${NAMESPACE}"
  if ! [[ "${VM_USER}" =~ ^[a-z_][a-z0-9_-]*$ ]]; then
    config_error "VM_USER must be a plain Unix user name (got: ${VM_USER})"
  fi
elif [ -n "${GCP_PROJECT}" ]; then
  platform=gcp
  owner="${GCP_PROJECT}"
  [ -n "${GCP_ZONE}" ] || config_error "GCP_ZONE is required with GCP_PROJECT"
  if [ "${GCP_USE_IAP}" != "true" ] && [ "${GCP_USE_IAP}" != "false" ]; then
    config_error "GCP_USE_IAP must be 'true' or 'false' (got: ${GCP_USE_IAP})"
  fi
else
  config_error "set NAMESPACE (OpenShift) or GCP_PROJECT and GCP_ZONE (GCE)"
fi

for v in FULLSEND_HEALTH_DISK_WARN_GIB FULLSEND_HEALTH_DISK_FAIL_GIB FULLSEND_HEALTH_HOLD_MAX_SEC; do
  if [ -n "${!v:-}" ] && ! [[ "${!v}" =~ ^[0-9]+$ ]]; then
    config_error "${v} must be a non-negative integer (got: ${!v})"
  fi
done

for tool in timeout base64; do
  command -v "${tool}" >/dev/null 2>&1 || config_error "${tool} is required on this machine (GNU coreutils) but is not on PATH"
done

for v in JOB_WINDOW_MIN SSH_TIMEOUT_SEC; do
  if ! [[ "${!v}" =~ ^[1-9][0-9]*$ ]]; then
    config_error "${v} must be a positive integer (got: ${!v})"
  fi
done

check_gitlab=false
if [ -n "${GL_TOKEN:-}" ] || [ -n "${GITLAB_URL}" ]; then
  [ -n "${GL_TOKEN:-}" ] || config_error "GL_TOKEN is required with GITLAB_URL"
  [ -n "${GITLAB_URL}" ] || config_error "GITLAB_URL is required with GL_TOKEN"
  if ! [[ "${GL_TOKEN}" =~ ^[A-Za-z0-9._-]+$ ]]; then
    config_error "GL_TOKEN contains invalid characters"
  fi
  if ! [[ "${GITLAB_URL}" =~ ^https://[a-zA-Z0-9._-]+(:[0-9]+)?$ ]]; then
    config_error "GITLAB_URL must be https://<host>[:port] (got: ${GITLAB_URL})"
  fi
  check_gitlab=true
fi
for id in ${RUNNER_IDS}; do
  [[ "${id}" =~ ^[0-9]+$ ]] || config_error "RUNNER_IDS must be numeric runner IDs (got: ${id})"
done
if [ -n "${RUNNER_IDS}" ] && [ "${check_gitlab}" != "true" ]; then
  config_error "RUNNER_IDS needs GL_TOKEN and GITLAB_URL"
fi

failures=0
warnings=0

# report <target> <check> <status> <detail>
report() {
  case "$3" in
    FAIL) failures=$((failures + 1)) ;;
    WARN) warnings=$((warnings + 1)) ;;
  esac
  printf '%s\t%s\t%s\t%s\n' "$1" "$2" "$3" "$4"
}

# list_vms — print "<name> <status>" for every runner VM.
list_vms() {
  if [ "${platform}" = "openshift" ]; then
    oc -n "${NAMESPACE}" get vm --no-headers \
      -o custom-columns=NAME:.metadata.name,STATUS:.status.printableStatus
  else
    gcloud compute instances list --project="${GCP_PROJECT}" \
      --filter="name~'^${PREFIX}-' AND zone:${GCP_ZONE}" \
      --format="value(name,status)"
  fi
}

# remote_exec <vm> <command> — run <command> on <vm> as VM_USER (OpenShift)
# or the gcloud login user (GCE). Both have passwordless sudo.
remote_exec() {
  if [ "${platform}" = "openshift" ]; then
    virtctl -n "${NAMESPACE}" ssh "${VM_USER}@vm/$1" \
      -t "-o StrictHostKeyChecking=no" \
      -t "-o UserKnownHostsFile=/dev/null" \
      -t "-o ConnectTimeout=10" \
      -t "-o LogLevel=ERROR" \
      -c "$2"
  else
    local ssh_flags=(--ssh-flag="-o ConnectTimeout=10" --ssh-flag="-o LogLevel=ERROR")
    if [ "${GCP_USE_IAP}" = "true" ]; then
      ssh_flags+=(
        --tunnel-through-iap
        --ssh-flag="-o StrictHostKeyChecking=no"
        --ssh-flag="-o UserKnownHostsFile=/dev/null"
      )
    else
      ssh_flags+=(
        --ssh-flag="-o StrictHostKeyChecking=accept-new"
        --ssh-flag="-o UserKnownHostsFile=${GCP_KNOWN_HOSTS}"
      )
    fi
    gcloud compute ssh "$1" --project="${GCP_PROJECT}" --zone="${GCP_ZONE}" \
      "${ssh_flags[@]}" --command="$2"
  fi
}

# probe_command — the remote command. The probe travels base64-encoded, so
# nothing in it is parsed by the remote login shell; only the probe's numeric
# thresholds are passed through.
probe_command() {
  local b64 env_args="" v
  b64=$(base64 <"${PROBE}" | tr -d '\n')
  for v in FULLSEND_HEALTH_DISK_WARN_GIB FULLSEND_HEALTH_DISK_FAIL_GIB FULLSEND_HEALTH_HOLD_MAX_SEC; do
    # Validated as plain integers above, so safe to splice in.
    [ -n "${!v:-}" ] && env_args+=" ${v}=${!v}"
  done
  printf "printf '%%s' '%s' | base64 -d | sudo env%s bash -s" "${b64}" "${env_args}"
}

probe_vm() {
  local vm="$1" out rc=0 check status detail seen=0
  # remote_exec is a function, so timeout runs it through an exported bash
  # function (as drain_runner_vm in lib.sh does).
  out=$(timeout "${SSH_TIMEOUT_SEC}" bash -c 'remote_exec "$0" "$1"' "${vm}" "${PROBE_CMD}" 2>&1) || rc=$?
  # Keep only well-formed probe lines: SSH banners and warnings are dropped.
  while IFS=$'\t' read -r check status detail; do
    [[ "${check}" =~ ^[a-z_]+$ ]] || continue
    case "${status}" in
      OK | WARN | FAIL | SKIP) ;;
      *) continue ;;
    esac
    report "${vm}" "${check}" "${status}" "${detail}"
    seen=$((seen + 1))
  done <<<"${out}"
  if [ "${rc}" -ne 0 ] || [ "${seen}" -eq 0 ]; then
    report "${vm}" probe FAIL "probe failed or was cut short (exit ${rc}): $(printf '%s' "${out}" | grep -v $'\t' | tail -n 2 | tr '\n' ' ')"
  fi
}

# check_runner <target> <runner_id> — GitLab's view of one runner.
check_runner() {
  local target="$1" id="$2" runner_json jobs_json verdict recent
  if ! runner_json=$(gl_curl "${GITLAB_URL}/api/v4/runners/${id}" 2>/dev/null); then
    report "${target}" gitlab_status FAIL "could not fetch runner ${id} from GitLab"
    return
  fi
  verdict=$(printf '%s' "${runner_json}" | python3 -c '
import json, sys
r = json.load(sys.stdin)
status, paused = r.get("status"), r.get("paused")
if status in ("offline", "stale"):
    print("FAIL\trunner %s is %s (last contact %s)" % (r.get("id"), status, r.get("contacted_at")))
elif status == "never_contacted":
    print("WARN\trunner %s has never contacted GitLab" % r.get("id"))
elif status != "online":
    print("WARN\trunner %s status is %r" % (r.get("id"), status))
elif paused:
    print("WARN\trunner %s is online but paused" % r.get("id"))
else:
    print("OK\trunner %s online (last contact %s)" % (r.get("id"), r.get("contacted_at")))
' 2>/dev/null) || verdict=$'FAIL\tGitLab returned an unreadable runner record'
  report "${target}" gitlab_status "${verdict%%$'\t'*}" "${verdict#*$'\t'}"

  if ! jobs_json=$(gl_curl "${GITLAB_URL}/api/v4/runners/${id}/jobs?status=failed&order_by=id&sort=desc&per_page=100" 2>/dev/null); then
    report "${target}" system_failures FAIL "could not fetch failed jobs for runner ${id}"
    return
  fi
  # GitLab does not document failure_reason in the runner jobs list, so
  # each failed job in the window is looked up in the project jobs API,
  # which does. Prints "<project_id> <job_id> <reason or -> <web_url or ->"
  # for at most MAX_JOB_LOOKUPS jobs, newest first, after a first line
  # "COVERAGE <failed jobs in the window> <1 if the page was full>", so a
  # window with more failures than were looked up is not reported as clear.
  if ! recent=$(printf '%s' "${jobs_json}" | python3 -c '
import json, sys
from datetime import datetime, timedelta, timezone
window, limit = int(sys.argv[1]), int(sys.argv[2])
cutoff = datetime.now(timezone.utc) - timedelta(minutes=window)
jobs = json.load(sys.stdin)
in_window = []
for j in jobs:
    finished = j.get("finished_at") or j.get("created_at")
    if not finished:
        continue
    if datetime.fromisoformat(finished.replace("Z", "+00:00")) < cutoff:
        continue
    in_window.append(j)
# A full page whose every job is in the window may have more on the next.
page_full = len(jobs) >= 100 and len(in_window) == len(jobs)
print("COVERAGE", len(in_window), 1 if page_full else 0)
for j in in_window[:limit]:
    pid = (j.get("project") or {}).get("id") or "-"
    print(pid, j["id"], j.get("failure_reason") or "-", j.get("web_url") or "-")
' "${JOB_WINDOW_MIN}" "${MAX_JOB_LOOKUPS}" 2>/dev/null); then
    report "${target}" system_failures FAIL "GitLab returned an unreadable job list for runner ${id}"
    return
  fi
  local pid jid reason url job_json hits=0 unknown=0 total=0 latest="" in_window=0 page_full=0 cov
  read -r cov in_window page_full <<<"$(printf '%s\n' "${recent}" | head -n 1)"
  if [ "${cov}" != "COVERAGE" ] || ! [[ "${in_window}" =~ ^[0-9]+$ ]]; then
    report "${target}" system_failures FAIL "GitLab returned an unreadable job list for runner ${id}"
    return
  fi
  recent=$(printf '%s\n' "${recent}" | tail -n +2)
  while read -r pid jid reason url; do
    [ -n "${jid}" ] || continue
    total=$((total + 1))
    if [ "${reason}" = "-" ]; then
      reason=""
      if [ "${pid}" != "-" ] &&
        job_json=$(gl_curl "${GITLAB_URL}/api/v4/projects/${pid}/jobs/${jid}" 2>/dev/null); then
        reason=$(printf '%s' "${job_json}" | python3 -c 'import json, sys; print(json.load(sys.stdin).get("failure_reason") or "")' 2>/dev/null) || reason=""
      fi
    fi
    if [ -z "${reason}" ]; then
      unknown=$((unknown + 1))
    elif [ "${reason}" = "runner_system_failure" ]; then
      hits=$((hits + 1))
      [ -n "${latest}" ] || latest="${url/#-/job ${jid}}"
    fi
  done <<<"${recent}"
  if [ "${hits}" -gt 0 ]; then
    report "${target}" system_failures FAIL "${hits} job(s) failed with a runner system failure in the last ${JOB_WINDOW_MIN}m; latest: ${latest}"
  elif [ "${unknown}" -gt 0 ]; then
    report "${target}" system_failures WARN "could not read the failure reason of ${unknown} of ${total} failed job(s) in the last ${JOB_WINDOW_MIN}m (does GL_TOKEN have access to their projects?)"
  elif [ "${in_window}" -gt "${total}" ] || [ "${page_full}" = "1" ]; then
    report "${target}" system_failures WARN "checked ${total} of ${in_window}$([ "${page_full}" = "1" ] && echo '+') failed job(s) in the last ${JOB_WINDOW_MIN}m: none a runner system failure, the rest not checked (shorten FULLSEND_HEALTH_JOB_WINDOW_MIN to cover them)"
  else
    report "${target}" system_failures OK "${total} failed job(s) in the last ${JOB_WINDOW_MIN}m, none a runner system failure"
  fi
}

# ---------------------------------------------------------------------------

vm_names=()
for arg in "$@"; do
  [[ "${arg}" =~ ^${PREFIX}-[0-9]+$ ]] || config_error "invalid VM name '${arg}' — expected ${PREFIX}-NN"
  vm_names+=("${arg}")
done

if ! vm_list=$(list_vms 2>&1); then
  echo "ERROR: could not list VMs: ${vm_list}" >&2
  exit 1
fi
vm_list=$(printf '%s\n' "${vm_list}" | awk -v re="^${PREFIX}-[0-9]+$" '$1 ~ re {print $1, $2}')

# vm_state <name> — the VM's platform status, empty when it is not listed.
vm_state() {
  printf '%s\n' "${vm_list}" | awk -v n="$1" '$1 == n {print $2; exit}'
}

if [ "${#vm_names[@]}" -eq 0 ]; then
  while read -r name _; do
    [ -n "${name}" ] && vm_names+=("${name}")
  done <<<"$(printf '%s\n' "${vm_list}" | sort)"
  if [ "${#vm_names[@]}" -eq 0 ]; then
    report "${owner}" vms FAIL "no ${PREFIX}-NN VMs found"
  fi
fi

PROBE_CMD=$(probe_command)

# Direct (non-IAP) GCE connections trust a VM's host key on first use and
# reject a changed key for the rest of the run, in a known-hosts file of
# their own (as delete-gcp-vm.sh does).
GCP_KNOWN_HOSTS=""
if [ "${platform}" = "gcp" ] && [ "${GCP_USE_IAP}" = "false" ]; then
  GCP_KNOWN_HOSTS=$(mktemp)
  trap 'rm -f "${GCP_KNOWN_HOSTS}"' EXIT
fi

export -f remote_exec
export platform NAMESPACE VM_USER GCP_PROJECT GCP_ZONE GCP_USE_IAP GCP_KNOWN_HOSTS

for vm in "${vm_names[@]+"${vm_names[@]}"}"; do
  state=$(vm_state "${vm}")
  case "${state}" in
    Running | RUNNING) report "${vm}" vm OK "${state}" ;;
    "")
      report "${vm}" vm FAIL "not found"
      continue
      ;;
    *)
      report "${vm}" vm FAIL "VM is ${state}, not running"
      continue
      ;;
  esac
  probe_vm "${vm}"
  if [ "${check_gitlab}" = "true" ] && [ -z "${RUNNER_IDS}" ]; then
    if ! ids=$(find_runner_ids "${owner}/${vm}"); then
      report "${vm}" gitlab_status FAIL "GitLab runner lookup failed"
    elif [ -z "${ids}" ]; then
      report "${vm}" gitlab_status SKIP "no runner registered as ${owner}/${vm} (shared runner? set RUNNER_IDS)"
    else
      for id in ${ids}; do check_runner "${vm}" "${id}"; done
    fi
  fi
done

for id in ${RUNNER_IDS}; do
  check_runner "runner/${id}" "${id}"
done

echo "health-check: ${#vm_names[@]} VM(s), ${failures} failed, ${warnings} warning(s)" >&2
[ "${failures}" -eq 0 ]
