#!/usr/bin/env bash
#
# health-check.sh — Read-only health check for GitLab Runner VMs.
#
# For each runner VM (all fullsend-gitlab-runner-NN VMs, or the ones named),
# this script:
#   1. Checks the VM is running (oc).
#   2. Streams health-probe.sh to the VM over SSH and runs it with sudo. The
#      probe checks the runner user, gitlab-runner, the OS update and Podman
#      prune timers,
#      free disk, rootless Podman, the Podman secret store, the executor
#      paths, leftover job containers, abandoned image pulls in /var/tmp
#      and `gitlab-runner verify`.
#   3. When GL_TOKEN and GITLAB_URL are set, asks GitLab for each runner's
#      status and paused flag, and for jobs that failed with a runner system
#      failure in the last FULLSEND_HEALTH_JOB_WINDOW_MIN minutes, looking up
#      at most 20 of them in the project jobs API (a broken
#      secret store or executor shows up there first). Also counts the
#      runner's jobs outside the `agent` stage (polls, the dispatcher and
#      other control jobs) in the last FULLSEND_HEALTH_CONTROL_WINDOW_MIN
#      minutes, per project: those belong on general-purpose runners
#      (gitlab.control_runner_tags), not on the agent runners. GitLab lists
#      only jobs from projects GL_TOKEN's user can see.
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
# Required:
#   NAMESPACE    — OpenShift namespace of the runner VMs (uses oc and virtctl)
#
# Only OpenShift Virtualization runners are supported. GCE runners are not
# yet: connecting with `gcloud compute ssh` can add SSH keys to project or
# instance metadata, which a scheduled read-only check must not do, so the
# script refuses GCP_PROJECT instead.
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
#                  by its description (<namespace>/<vm>).
#   FULLSEND_HEALTH_JOB_WINDOW_MIN — minutes of failed jobs to look at (60)
#   FULLSEND_HEALTH_JOB_MAX_RUN_MIN — the longest a job can run, in minutes
#                  (360). Failed jobs are read page by page back to a job
#                  created this long, plus a day of queue wait, before the
#                  window. Known limitation: a job that starts long after
#                  it was created (held in created or waiting_for_resource,
#                  or a manual or delayed job) can be missed.
#   FULLSEND_HEALTH_CONTROL_WINDOW_MIN — minutes of jobs to scan for
#                  non-agent jobs (60)
#   FULLSEND_HEALTH_CONTROL_WARN — non-agent jobs in that window that warn
#                  (1; 0 never warns)
#   FULLSEND_HEALTH_SSH_TIMEOUT_SEC — seconds allowed per VM probe (180)
#   VM_USER      — OpenShift VM login user (default: fedora)
#   FULLSEND_HEALTH_DISK_WARN_GIB, FULLSEND_HEALTH_DISK_FAIL_GIB,
#   FULLSEND_HEALTH_HOLD_MAX_SEC, FULLSEND_HEALTH_PULL_TMP_WARN_GIB,
#   FULLSEND_HEALTH_LEFTOVER_MAX_SEC — non-negative integers passed to
#                  health-probe.sh (see its header for each default)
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
set -uo pipefail

NAMESPACE="${NAMESPACE:-}"
GITLAB_URL="${GITLAB_URL:-}"
RUNNER_IDS="${RUNNER_IDS:-}"
VM_USER="${VM_USER:-fedora}"
JOB_WINDOW_MIN="${FULLSEND_HEALTH_JOB_WINDOW_MIN:-60}"
JOB_MAX_RUN_MIN="${FULLSEND_HEALTH_JOB_MAX_RUN_MIN:-360}"
CONTROL_WINDOW_MIN="${FULLSEND_HEALTH_CONTROL_WINDOW_MIN:-60}"
CONTROL_WARN="${FULLSEND_HEALTH_CONTROL_WARN:-1}"
MAX_CONTROL_PAGES=20
SSH_TIMEOUT_SEC="${FULLSEND_HEALTH_SSH_TIMEOUT_SEC:-180}"
PREFIX="fullsend-gitlab-runner"
MAX_JOB_LOOKUPS=20
# Numeric probe thresholds this script validates and passes to the VM.
PROBE_SETTINGS="FULLSEND_HEALTH_DISK_WARN_GIB FULLSEND_HEALTH_DISK_FAIL_GIB FULLSEND_HEALTH_HOLD_MAX_SEC FULLSEND_HEALTH_PULL_TMP_WARN_GIB FULLSEND_HEALTH_LEFTOVER_MAX_SEC"
MAX_FAILED_PAGES=10
# GitLab fails a job left pending for a day as stuck, so no job waits longer.
PENDING_MAX_MIN=1440
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROBE="${SCRIPT_DIR}/health-probe.sh"

# shellcheck source=lib.sh
source "${SCRIPT_DIR}/lib.sh"

if [ "${1:-}" = "--help" ] || [ "${1:-}" = "-h" ]; then
  awk 'NR==1{next} /^[^#]/{exit} {sub(/^# ?/, ""); print}' "$0"
  exit 0
fi

config_error() {
  printf 'ERROR: %s\n' "$*" >&2
  exit 2
}

if [ -n "${GCP_PROJECT:-}" ]; then
  config_error "GCE runners are not supported by health-check.sh yet (gcloud compute ssh can add SSH keys to metadata); unset GCP_PROJECT"
fi
[ -n "${NAMESPACE}" ] || config_error "NAMESPACE is required (the OpenShift namespace of the runner VMs)"
owner="${NAMESPACE}"
if ! [[ "${VM_USER}" =~ ^[a-z_][a-z0-9_-]*$ ]]; then
  config_error "VM_USER must be a plain Unix user name (got: ${VM_USER})"
fi

for v in ${PROBE_SETTINGS}; do
  if [ -n "${!v:-}" ] && ! [[ "${!v}" =~ ^[0-9]+$ ]]; then
    config_error "${v} must be a non-negative integer (got: ${!v})"
  fi
done

for tool in timeout base64; do
  command -v "${tool}" >/dev/null 2>&1 || config_error "${tool} is required on this machine (GNU coreutils) but is not on PATH"
done

if ! [[ "${CONTROL_WARN}" =~ ^[0-9]+$ ]]; then
  config_error "FULLSEND_HEALTH_CONTROL_WARN must be a non-negative integer (got: ${CONTROL_WARN})"
fi
for v in JOB_WINDOW_MIN SSH_TIMEOUT_SEC CONTROL_WINDOW_MIN JOB_MAX_RUN_MIN; do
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

# report <target> <check> <status> <detail> — one TSV line. Tabs, newlines
# and carriage returns in the detail (text from GitLab or a VM) become
# spaces, as in health-probe.sh, so the line format holds.
report() {
  local target="${1//[[:cntrl:]]/ }" detail="${4//[[:cntrl:]]/ }"
  case "$3" in
    FAIL) failures=$((failures + 1)) ;;
    WARN) warnings=$((warnings + 1)) ;;
  esac
  printf '%s\t%s\t%s\t%s\n' "${target}" "$2" "$3" "${detail}"
}

# list_vms — print "<name> <status>" for every runner VM.
list_vms() {
  oc -n "${NAMESPACE}" get vm --no-headers \
    -o custom-columns=NAME:.metadata.name,STATUS:.status.printableStatus
}

# remote_exec <vm> <command> — run <command> on <vm> as VM_USER, who has
# passwordless sudo.
remote_exec() {
  virtctl -n "${NAMESPACE}" ssh "${VM_USER}@vm/$1" \
    -t "-o StrictHostKeyChecking=no" \
    -t "-o UserKnownHostsFile=/dev/null" \
    -t "-o ConnectTimeout=10" \
    -t "-o LogLevel=ERROR" \
    -c "$2"
}

# probe_command — the remote command. The probe travels base64-encoded, so
# nothing in it is parsed by the remote login shell; only the probe's numeric
# thresholds are passed through.
probe_command() {
  local b64 env_args="" v
  b64=$(base64 <"${PROBE}" | tr -d '\n')
  for v in ${PROBE_SETTINGS}; do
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
  # gl_curl's stderr could echo the request; a failure is reported below
  # without it, and the token never reaches the output.
  if ! runner_json=$(gl_curl "${GITLAB_URL}/api/v4/runners/${id}" 2>/dev/null); then
    report "${target}" gitlab_status FAIL "could not fetch runner ${id} from GitLab"
    return
  fi
  # A Python traceback on bad JSON is replaced by the FAIL verdict below.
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

  # The list is sorted by job ID, roughly creation order, not finish time,
  # so a job created earlier can fail inside the window from a later page.
  # Page on until a page reaches a job created before the horizon: no job
  # waits in the queue longer than a day (GitLab fails one left pending that
  # long as stuck) and then runs longer than JOB_MAX_RUN_MIN, so later pages
  # hold no failure inside the window. At most MAX_FAILED_PAGES pages are
  # read; if the last one still has not reached the horizon, the result is
  # reported as incomplete.
  #
  # Known limitation: the day of queue wait bounds only the pending state.
  # A job held in created (waiting on earlier stages or needs) or
  # waiting_for_resource, or a manual or delayed job not yet played, keeps
  # its original created_at with no bound on the wait, so one that starts
  # long after it was created can fail inside the window from a page beyond
  # the horizon and be missed. Paging to the end instead would hit the page cap
  # on any busy runner and warn on every run. A broken runner also fails
  # the jobs created since, which this check does see.
  local jobs_json="" page=1 page_json more
  while [ "${page}" -le "${MAX_FAILED_PAGES}" ]; do
    # As above: the failure is reported below, without gl_curl's stderr.
    if ! page_json=$(gl_curl "${GITLAB_URL}/api/v4/runners/${id}/jobs?status=failed&order_by=id&sort=desc&per_page=100&page=${page}" 2>/dev/null); then
      report "${target}" system_failures FAIL "could not fetch failed jobs for runner ${id}"
      return
    fi
    jobs_json+="${page_json}"$'\n'
    # A Python traceback on bad JSON counts as "stop"; the parse below
    # reports the unreadable list.
    more=$(printf '%s' "${page_json}" | python3 -c '
import json, sys
from datetime import datetime, timedelta, timezone
window, max_run, pending = int(sys.argv[1]), int(sys.argv[2]), int(sys.argv[3])
horizon = datetime.now(timezone.utc) - timedelta(minutes=window + max_run + pending)
jobs = json.load(sys.stdin)
created = [datetime.fromisoformat(j["created_at"].replace("Z", "+00:00")) for j in jobs if j.get("created_at")]
print("yes" if len(jobs) >= 100 and not (created and min(created) < horizon) else "no")
' "${JOB_WINDOW_MIN}" "${JOB_MAX_RUN_MIN}" "${PENDING_MAX_MIN}" 2>/dev/null) || more=no
    [ "${more}" = "yes" ] || break
    page=$((page + 1))
  done
  # GitLab does not document failure_reason in the runner jobs list, so
  # each failed job in the window is looked up in the project jobs API,
  # which does. Prints "<project_id> <job_id> <reason or -> <web_url or ->"
  # for at most MAX_JOB_LOOKUPS jobs, newest first, after a first line
  # "COVERAGE <failed jobs in the window> <1 if pages remain unread>", so a
  # window with more failures than were looked up is not reported as clear.
  # A Python traceback on bad JSON is replaced by the FAIL just below.
  if ! recent=$(printf '%s' "${jobs_json}" | python3 -c '
import json, sys
from datetime import datetime, timedelta, timezone
window, limit, incomplete = int(sys.argv[1]), int(sys.argv[2]), sys.argv[3] == "1"
cutoff = datetime.now(timezone.utc) - timedelta(minutes=window)
data, pos, jobs = sys.stdin.read(), 0, []
dec = json.JSONDecoder()
while True:
    while pos < len(data) and data[pos].isspace():
        pos += 1
    if pos >= len(data):
        break
    page, pos = dec.raw_decode(data, pos)
    jobs.extend(page)
in_window = []
for j in jobs:
    finished = j.get("finished_at") or j.get("created_at")
    if not finished:
        continue
    if datetime.fromisoformat(finished.replace("Z", "+00:00")) < cutoff:
        continue
    in_window.append(j)
print("COVERAGE", len(in_window), 1 if incomplete else 0)
for j in in_window[:limit]:
    pid = (j.get("project") or {}).get("id") or "-"
    print(pid, j["id"], j.get("failure_reason") or "-", j.get("web_url") or "-")
' "${JOB_WINDOW_MIN}" "${MAX_JOB_LOOKUPS}" "$([ "${page}" -gt "${MAX_FAILED_PAGES}" ] && echo 1 || echo 0)" 2>/dev/null); then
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
      # A lookup or parse that fails leaves reason empty, counted as unknown
      # (WARN) below, so the dropped stderr hides nothing.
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
  check_control_jobs "${target}" "${id}"
}

# check_control_jobs <target> <runner_id> — jobs on this runner outside the
# `agent` stage in the last CONTROL_WINDOW_MIN minutes, by project. Only
# agent jobs (triage, review, fix and the rest) need these runners; polls,
# the dispatcher and other control jobs take a job slot and the full sandbox
# setup here, and belong on general-purpose runners: set
# gitlab.control_runner_tags in repos.yaml and re-run `fullsend repos install`.
# Pages through the runner's jobs, newest first, until one was created
# before the window or MAX_CONTROL_PAGES pages of 100 are read.
check_control_jobs() {
  local target="$1" id="$2" page=1 page_json pages="" summary total more
  while [ "${page}" -le "${MAX_CONTROL_PAGES}" ]; do
    # A failed request is reported below without gl_curl's stderr, so
    # nothing about the request reaches the output.
    if ! page_json=$(gl_curl "${GITLAB_URL}/api/v4/runners/${id}/jobs?order_by=id&sort=desc&per_page=100&page=${page}" 2>/dev/null); then
      report "${target}" control_jobs FAIL "could not list runner ${id}'s jobs from GitLab"
      return
    fi
    pages+="${page_json}"$'\n'
    # Stop at a short page or at the first job created before the window.
    # A Python traceback on bad JSON counts as "stop"; the parse below
    # reports the unreadable list.
    more=$(printf '%s' "${page_json}" | python3 -c '
import json, sys
from datetime import datetime, timedelta, timezone
cutoff = datetime.now(timezone.utc) - timedelta(minutes=int(sys.argv[1]))
jobs = json.load(sys.stdin)
old = any(j.get("created_at") and datetime.fromisoformat(j["created_at"].replace("Z", "+00:00")) < cutoff for j in jobs)
print("yes" if len(jobs) >= 100 and not old else "no")
' "${CONTROL_WINDOW_MIN}" 2>/dev/null) || more=no
    [ "${more}" = "yes" ] || break
    page=$((page + 1))
  done
  # In: the pages' JSON, one after another; out: "TOTAL <n> <1 if the page cap was hit>",
  # then "<count>\t<project>\t<stage:name count, ...>" for each project,
  # busiest first. A Python traceback on bad JSON is replaced by the FAIL
  # just below.
  if ! summary=$(printf '%s' "${pages}" | python3 -c '
import json, sys
from collections import Counter, defaultdict
from datetime import datetime, timedelta, timezone
window, capped = int(sys.argv[1]), sys.argv[2] == "1"
cutoff = datetime.now(timezone.utc) - timedelta(minutes=window)
by_project, kinds = Counter(), defaultdict(Counter)
data, pos, pages = sys.stdin.read(), 0, []
dec = json.JSONDecoder()
while True:
    while pos < len(data) and data[pos].isspace():
        pos += 1
    if pos >= len(data):
        break
    page, pos = dec.raw_decode(data, pos)
    pages.append(page)
for page in pages:
    for j in page:
        created = j.get("created_at")
        if not created or datetime.fromisoformat(created.replace("Z", "+00:00")) < cutoff:
            continue
        if (j.get("stage") or "") == "agent":
            continue
        p = (j.get("project") or {}).get("path_with_namespace") or "project %s" % ((j.get("project") or {}).get("id") or "?")
        by_project[p] += 1
        kinds[p]["%s:%s" % (j.get("stage") or "?", j.get("name") or "?")] += 1
print("TOTAL", sum(by_project.values()), 1 if capped else 0)
for p, n in by_project.most_common():
    detail = ", ".join("%s %d" % (k, c) for k, c in kinds[p].most_common(3))
    print("%d\t%s\t%s" % (n, p, detail))
' "${CONTROL_WINDOW_MIN}" "$([ "${page}" -gt "${MAX_CONTROL_PAGES}" ] && echo 1 || echo 0)" 2>/dev/null); then
    report "${target}" control_jobs FAIL "GitLab returned an unreadable job list for runner ${id}"
    return
  fi
  local tag count capped projects="" n p kinds nproj=0
  read -r tag count capped <<<"$(printf '%s\n' "${summary}" | head -n 1)"
  if [ "${tag}" != "TOTAL" ] || ! [[ "${count}" =~ ^[0-9]+$ ]]; then
    report "${target}" control_jobs FAIL "GitLab returned an unreadable job list for runner ${id}"
    return
  fi
  while IFS=$'\t' read -r n p kinds; do
    [ -n "${p}" ] || continue
    nproj=$((nproj + 1))
    projects+="${projects:+; }${p} ${n} (${kinds})"
  done <<<"$(printf '%s\n' "${summary}" | tail -n +2)"
  total="${count}$([ "${capped}" = "1" ] && echo '+')"
  if [ "${CONTROL_WARN}" -gt 0 ] && [ "${count}" -ge "${CONTROL_WARN}" ]; then
    report "${target}" control_jobs WARN "${total} non-agent job(s) from ${nproj} project(s) in the last ${CONTROL_WINDOW_MIN}m; move them with gitlab.control_runner_tags: ${projects}"
  elif [ "${CONTROL_WARN}" -gt 0 ] && [ "${capped}" = "1" ]; then
    # The page cap stopped the scan inside the window, so older jobs in it
    # were not counted and the threshold may have been reached.
    report "${target}" control_jobs WARN "only the newest $((MAX_CONTROL_PAGES * 100)) jobs were read, which did not reach back ${CONTROL_WINDOW_MIN}m; ${total} non-agent job(s) among them${projects:+: ${projects}} (shorten FULLSEND_HEALTH_CONTROL_WINDOW_MIN to cover the window)"
  else
    report "${target}" control_jobs OK "${total} non-agent job(s) in the last ${CONTROL_WINDOW_MIN}m${projects:+: ${projects}}"
  fi
}

# ---------------------------------------------------------------------------

vm_names=()
for arg in "$@"; do
  [[ "${arg}" =~ ^${PREFIX}-[0-9]+$ ]] || config_error "invalid VM name '${arg}' — expected ${PREFIX}-NN"
  vm_names+=("${arg}")
done

if ! vm_list=$(list_vms 2>&1); then
  printf 'ERROR: could not list VMs: %s\n' "${vm_list}" >&2
  exit 1
fi
vm_list=$(printf '%s\n' "${vm_list}" | awk -v re="^${PREFIX}-[0-9]+$" '$1 ~ re {print $1, $2}')

# vm_state <name> — the VM's status, empty when it is not listed.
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

export -f remote_exec
export NAMESPACE VM_USER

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

printf 'health-check: %s VM(s), %s failed, %s warning(s)\n' "${#vm_names[@]}" "${failures}" "${warnings}" >&2
[ "${failures}" -eq 0 ]
