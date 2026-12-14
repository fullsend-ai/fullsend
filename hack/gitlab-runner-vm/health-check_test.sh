#!/usr/bin/env bash
# health-check_test.sh — Tests for health-check.sh against stubbed oc,
# virtctl, curl (the GitLab API) and a gcloud that must never be called.
#
# Run from the repo root:
#   bash hack/gitlab-runner-vm/health-check_test.sh
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CHECK="${SCRIPT_DIR}/health-check.sh"
FAILURES=0

pass() { echo "ok       $*"; }
fail() {
  echo "FAIL     $*" >&2
  FAILURES=$((FAILURES + 1))
}

WORK=$(mktemp -d)
trap 'rm -rf "${WORK}"' EXIT
SHIM="${WORK}/bin"
STUB="${WORK}/stub"
mkdir -p "${SHIM}"
export STUB

# --- stubs -------------------------------------------------------------------

# oc get vm prints ${STUB}/vms ("<name> <status>" lines).
cat >"${SHIM}/oc" <<'EOF'
#!/usr/bin/env bash
[ -f "${STUB}/oc-broken" ] && { echo "error: You must be logged in to the server" >&2; exit 1; }
cat "${STUB}/vms"
EOF

# virtctl ssh records its arguments, checks the payload decodes to the probe,
# and prints ${STUB}/probe-<vm> (or fails when ${STUB}/ssh-fail-<vm> exists).
cat >"${SHIM}/virtctl" <<'EOF'
#!/usr/bin/env bash
echo "$*" >>"${STUB}/virtctl.log"
target="" cmd=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -c) cmd="$2"; shift ;;
    *@vm/*) target="${1#*@vm/}" ;;
  esac
  shift
done
printf '%s' "${cmd}" >"${STUB}/last-cmd"
[ -f "${STUB}/ssh-fail-${target}" ] && { echo "dial tcp: i/o timeout" >&2; exit 255; }
echo "Warning: Permanently added 'vm' to the list of known hosts."
cat "${STUB}/probe-${target}"
EOF

# GCE is not supported: the script must refuse GCP_PROJECT before any gcloud
# call, since `gcloud compute ssh` can add SSH keys to metadata.
cat >"${SHIM}/gcloud" <<'EOF'
#!/usr/bin/env bash
echo "$*" >>"${STUB}/gcloud.log"
exit 0
EOF

# curl (behind gl_curl) maps the request path to ${STUB}/api/<path with / as _>.
cat >"${SHIM}/curl" <<'EOF'
#!/usr/bin/env bash
url="${*: -1}"
path="${url#*/api/v4/}"
path="${path%%\?*}"
f="${STUB}/api/${path//\//_}"
# A paged request reads <file>.page<N> when that exists; a later page with
# no such file is empty, as GitLab returns past the last page.
if [[ "${url}" =~ [?\&]page=([0-9]+) ]]; then
  if [ -f "${f}.page${BASH_REMATCH[1]}" ]; then
    f="${f}.page${BASH_REMATCH[1]}"
  elif [ "${BASH_REMATCH[1]}" -gt 1 ] && [ -f "${f}" ]; then
    echo '[]'
    exit 0
  fi
fi
[ -f "${f}" ] || exit 22
cat "${f}"
EOF

cat >"${SHIM}/timeout" <<'EOF'
#!/usr/bin/env bash
shift
exec "$@"
EOF

chmod +x "${SHIM}"/*

HEALTHY_PROBE=$'disk\tOK\t20 GiB free on /\nos_update\tOK\ttimer active\nrunner_user\tOK\tfedora (uid 1000)\ngitlab_runner\tOK\tactive\nsecret_store\tOK\tsecret files readable'

reset_fixture() {
  rm -rf "${STUB}"
  mkdir -p "${STUB}/api"
  printf 'fullsend-gitlab-runner-01 Running\nfullsend-gitlab-runner-02 Running\nsomething-else Running\n' >"${STUB}/vms"
  printf '%s\n' "${HEALTHY_PROBE}" >"${STUB}/probe-fullsend-gitlab-runner-01"
  printf '%s\n' "${HEALTHY_PROBE}" >"${STUB}/probe-fullsend-gitlab-runner-02"
  echo '{"id": 42, "status": "online", "paused": false, "contacted_at": "now"}' >"${STUB}/api/runners_42"
  echo '[]' >"${STUB}/api/runners_42_jobs"
}

OUT=""
ERR=""
RC=0
# run_check [VAR=value ...] [args...] — env assignments first, then arguments.
run_check() {
  local envs=() args=()
  for a in "$@"; do
    if [[ "${a}" =~ ^[A-Z_]+= ]] && [ "${#args[@]}" -eq 0 ]; then envs+=("${a}"); else args+=("${a}"); fi
  done
  RC=0
  OUT=$(env -u GL_TOKEN -u GITLAB_URL -u RUNNER_IDS -u GCP_PROJECT -u NAMESPACE \
    PATH="${SHIM}:${PATH}" "${envs[@]+"${envs[@]}"}" \
    bash "${CHECK}" "${args[@]+"${args[@]}"}" 2>"${WORK}/err") || RC=$?
  ERR=$(cat "${WORK}/err")
}

# expect <target> <check> <status> [detail-substring] <name>
expect() {
  local target="$1" check="$2" want="$3" substr="" name got detail
  if [ "$#" -eq 5 ]; then substr="$4"; name="$5"; else name="$4"; fi
  got=$(printf '%s\n' "${OUT}" | awk -F'\t' -v t="${target}" -v c="${check}" '$1 == t && $2 == c {print $3; exit}')
  detail=$(printf '%s\n' "${OUT}" | awk -F'\t' -v t="${target}" -v c="${check}" '$1 == t && $2 == c {print $4; exit}')
  if [ "${got}" != "${want}" ]; then
    fail "${name}: ${target} ${check} is '${got}', want '${want}' (${detail}) [stderr: ${ERR}]"
  elif [ -n "${substr}" ] && [[ "${detail}" != *"${substr}"* ]]; then
    fail "${name}: ${target} ${check} detail '${detail}' lacks '${substr}'"
  else
    pass "${name}"
  fi
}

expect_rc() {
  if [ "${RC}" -eq "$1" ]; then pass "$2"; else fail "$2: exit ${RC}, want $1 (stderr: ${ERR})"; fi
}

# --- tests -------------------------------------------------------------------

reset_fixture
run_check NAMESPACE=ns
expect_rc 0 "healthy fleet exits 0"
expect fullsend-gitlab-runner-01 vm OK "running VM reports OK"
expect fullsend-gitlab-runner-02 secret_store OK "probe lines are relayed per VM"
if grep -q 'something-else\|Permanently added' <<<"${OUT}"; then
  fail "non-runner VMs or SSH banners leak into the output"
else
  pass "non-runner VMs and SSH banners are dropped"
fi
if grep -q 'gitlab_status' <<<"${OUT}"; then
  fail "GitLab checks run without GL_TOKEN"
else
  pass "GitLab checks are skipped without GL_TOKEN"
fi
if grep -q '2 VM(s), 0 failed' <<<"${ERR}"; then pass "summary goes to stderr"; else fail "summary missing: ${ERR}"; fi

# The payload must be the probe itself, decoded on the VM and run with sudo.
payload=$(sed -n "s/^printf '%s' '\([A-Za-z0-9+\/=]*\)' | base64 -d | sudo env bash -s$/\1/p" "${STUB}/last-cmd")
if [ -n "${payload}" ] && [ "$(printf '%s' "${payload}" | base64 -d 2>/dev/null || printf '%s' "${payload}" | base64 -D)" = "$(cat "${SCRIPT_DIR}/health-probe.sh")" ]; then
  pass "the probe is streamed base64-encoded and run with sudo"
else
  fail "unexpected remote command: $(head -c 200 "${STUB}/last-cmd")"
fi
if grep -q 'fedora@vm/fullsend-gitlab-runner-01' "${STUB}/virtctl.log"; then pass "virtctl connects as VM_USER"; else fail "virtctl target: $(cat "${STUB}/virtctl.log")"; fi

reset_fixture
run_check NAMESPACE=ns FULLSEND_HEALTH_DISK_WARN_GIB=20 fullsend-gitlab-runner-01
if grep -q 'sudo env FULLSEND_HEALTH_DISK_WARN_GIB=20 bash -s$' "${STUB}/last-cmd"; then pass "probe thresholds are passed to the VM"; else fail "threshold not passed: $(tail -c 80 "${STUB}/last-cmd")"; fi
run_check NAMESPACE=ns FULLSEND_HEALTH_PULL_TMP_WARN_GIB=5 FULLSEND_HEALTH_LEFTOVER_MAX_SEC=600 fullsend-gitlab-runner-01
if grep -q 'sudo env FULLSEND_HEALTH_PULL_TMP_WARN_GIB=5 FULLSEND_HEALTH_LEFTOVER_MAX_SEC=600 bash -s$' "${STUB}/last-cmd"; then pass "the pull_tmp and leftovers thresholds are passed to the VM"; else fail "pull_tmp/leftovers thresholds not passed: $(tail -c 120 "${STUB}/last-cmd")"; fi
run_check NAMESPACE=ns FULLSEND_HEALTH_LEFTOVER_MAX_SEC=1h fullsend-gitlab-runner-01
expect_rc 2 "a non-numeric FULLSEND_HEALTH_LEFTOVER_MAX_SEC is a config error"
if grep -q 'fullsend-gitlab-runner-02' <<<"${OUT}"; then fail "unnamed VM was checked"; else pass "only the named VM is checked"; fi

reset_fixture
printf 'disk\tFAIL\t2 GiB free\n' >"${STUB}/probe-fullsend-gitlab-runner-02"
run_check NAMESPACE=ns
expect_rc 1 "a failing probe check exits 1"
expect fullsend-gitlab-runner-02 disk FAIL "2 GiB" "probe FAIL is relayed"

reset_fixture
printf 'disk\tWARN\t8 GiB free\n' >"${STUB}/probe-fullsend-gitlab-runner-01"
run_check NAMESPACE=ns
expect_rc 0 "warnings alone exit 0"

reset_fixture
printf 'fullsend-gitlab-runner-01 Running\nfullsend-gitlab-runner-02 Stopped\n' >"${STUB}/vms"
run_check NAMESPACE=ns
expect_rc 1 "a stopped VM exits 1"
expect fullsend-gitlab-runner-02 vm FAIL "Stopped" "stopped VM fails"
if grep -q $'^fullsend-gitlab-runner-02\tsecret_store' <<<"${OUT}"; then fail "stopped VM was probed"; else pass "stopped VM is not probed"; fi

reset_fixture
run_check NAMESPACE=ns fullsend-gitlab-runner-09
expect fullsend-gitlab-runner-09 vm FAIL "not found" "named VM that does not exist fails"

reset_fixture
: >"${STUB}/ssh-fail-fullsend-gitlab-runner-01"
run_check NAMESPACE=ns
expect fullsend-gitlab-runner-01 probe FAIL "i/o timeout" "SSH failure fails the probe"

reset_fixture
echo "garbage" >"${STUB}/probe-fullsend-gitlab-runner-01"
run_check NAMESPACE=ns
expect fullsend-gitlab-runner-01 probe FAIL "probe that prints no check lines fails"

reset_fixture
: >"${STUB}/vms"
run_check NAMESPACE=ns
expect_rc 1 "no runner VMs exits 1"
expect ns vms FAIL "no fullsend-gitlab-runner-NN VMs" "empty namespace fails"

reset_fixture
: >"${STUB}/oc-broken"
run_check NAMESPACE=ns
expect_rc 1 "oc failure exits 1"
if grep -q 'could not list VMs' <<<"${ERR}"; then pass "oc failure is explained"; else fail "oc failure message: ${ERR}"; fi

# --- GitLab checks ---

GL=(GL_TOKEN=glpat-test GITLAB_URL=https://gitlab.example.com)

# --- control_jobs: jobs outside the agent stage on the agent runners ---
reset_fixture
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=42
expect runner/42 control_jobs OK "0 non-agent job(s)" "no jobs on the runner is OK"

reset_fixture
python3 - >"${STUB}/api/runners_42_jobs" <<'PY'
import json
from datetime import datetime, timedelta, timezone
now = datetime.now(timezone.utc)
t = lambda m: (now - timedelta(minutes=m)).strftime("%Y-%m-%dT%H:%M:%S.000Z")
def job(i, stage, name, project, age):
    return {"id": i, "stage": stage, "name": name, "created_at": t(age), "project": {"id": i, "path_with_namespace": project}}
print(json.dumps([
    job(10, "poll", "fullsend event poll", "group/alpha", 5),
    job(9, "poll", "fullsend slash poll", "group/alpha", 10),
    job(8, "poll", "fullsend event poll", "group/alpha", 15),
    job(7, "dispatch", "fullsend-dispatcher", "group/beta", 20),
    job(6, "agent", "review", "group/alpha", 25),
    job(5, "agent", "fix", "group/gamma", 30),
    job(4, "poll", "fullsend event poll", "group/delta", 120),
]))
PY
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=42
expect_rc 0 "non-agent jobs warn but exit 0"
expect runner/42 control_jobs WARN "4 non-agent job(s) from 2 project(s)" "poll and dispatch jobs on the agent runner warn"
expect runner/42 control_jobs WARN "group/alpha 3 (poll:fullsend event poll 2, poll:fullsend slash poll 1)" "the busiest project is listed first with its job kinds"
if printf '%s\n' "${OUT}" | grep -q 'group/delta\|group/gamma'; then
  fail "a job outside the window or an agent job was counted: ${OUT}"
else
  pass "agent jobs and jobs before the window are not counted"
fi
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=42 FULLSEND_HEALTH_CONTROL_WARN=0
expect runner/42 control_jobs OK "group/beta 1" "FULLSEND_HEALTH_CONTROL_WARN=0 reports without warning"
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=42 FULLSEND_HEALTH_CONTROL_WARN=x
expect_rc 2 "a non-numeric FULLSEND_HEALTH_CONTROL_WARN is a config error"

# More than one page of jobs in the window: every page up to the first job
# before the window is read.
reset_fixture
python3 - "${STUB}/api/runners_42_jobs" <<'PY'
import json, sys
from datetime import datetime, timedelta, timezone
now = datetime.now(timezone.utc)
t = lambda m: (now - timedelta(minutes=m)).strftime("%Y-%m-%dT%H:%M:%S.000Z")
p1 = [{"id": 1000 - i, "stage": "poll", "name": "fullsend event poll", "created_at": t(1), "project": {"id": 1, "path_with_namespace": "group/busy"}} for i in range(100)]
p2 = [{"id": 800 - i, "stage": "poll", "name": "fullsend event poll", "created_at": t(2 if i < 5 else 500), "project": {"id": 1, "path_with_namespace": "group/busy"}} for i in range(100)]
open(sys.argv[1] + ".page1", "w").write(json.dumps(p1))
open(sys.argv[1] + ".page2", "w").write(json.dumps(p2, indent=1))
PY
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=42
expect runner/42 control_jobs WARN "105 non-agent job(s)" "jobs on later pages of the window are counted"

# The page cap reached before the window's start: the jobs not read may hold
# control jobs, so a count under the threshold warns instead of passing.
reset_fixture
python3 - "${STUB}/api/runners_42_jobs" <<'PY'
import json, sys
from datetime import datetime, timedelta, timezone
t = (datetime.now(timezone.utc) - timedelta(minutes=1)).strftime("%Y-%m-%dT%H:%M:%S.000Z")
for p in range(1, 21):
    jobs = [{"id": 100000 - p * 100 - i, "stage": "agent", "name": "review", "created_at": t, "project": {"id": 1, "path_with_namespace": "group/busy"}} for i in range(100)]
    open("%s.page%d" % (sys.argv[1], p), "w").write(json.dumps(jobs))
PY
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=42
expect runner/42 control_jobs WARN "only the newest 2000 jobs were read" "a capped scan under the threshold warns instead of passing"

# Terminal control characters in text from GitLab (a CI job name here) are
# not printed: they could clear or rewrite the operator's terminal.
reset_fixture
python3 - >"${STUB}/api/runners_42_jobs" <<'PY'
import json
from datetime import datetime, timedelta, timezone
t = (datetime.now(timezone.utc) - timedelta(minutes=1)).strftime("%Y-%m-%dT%H:%M:%S.000Z")
print(json.dumps([{"id": 1, "stage": "poll", "name": "evil\u001b[2J\u001b]0;pwned\u0007poll", "created_at": t, "project": {"id": 1, "path_with_namespace": "group/evil"}}]))
PY
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=42
expect runner/42 control_jobs WARN "group/evil 1" "a job with control characters in its name is still reported"
if printf '%s' "${OUT}" | LC_ALL=C grep -q $'[\x01-\x08\x0b-\x1f\x7f]'; then
  fail "terminal control characters from GitLab reached the output: $(printf '%s' "${OUT}" | od -c | head -3)"
else
  pass "terminal control characters from GitLab are not printed"
fi

# Tabs and newlines in text from GitLab must not break the TSV line format.
reset_fixture
printf '%s\n' '{"id": 42, "status": "online", "paused": false, "contacted_at": "x\ty\nINJECTED\tline"}' >"${STUB}/api/runners_42"
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=42
expect runner/42 gitlab_status OK "x y INJECTED line" "tabs and newlines from GitLab are flattened in the detail"
if printf '%s\n' "${OUT}" | grep -q '^INJECTED'; then
  fail "a newline from GitLab started a new output line: ${OUT}"
else
  pass "a newline from GitLab cannot start a new output line"
fi

reset_fixture
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=42
expect_rc 0 "online shared runner exits 0"
expect runner/42 gitlab_status OK "online" "online runner is OK"
expect runner/42 system_failures OK "no recent system failures is OK"

reset_fixture
echo '{"id": 42, "status": "offline", "paused": false, "contacted_at": "2026-01-01T00:00:00Z"}' >"${STUB}/api/runners_42"
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=42
expect_rc 1 "offline runner exits 1"
expect runner/42 gitlab_status FAIL "offline" "offline runner fails"

reset_fixture
echo '{"id": 42, "status": "online", "paused": true}' >"${STUB}/api/runners_42"
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=42
expect runner/42 gitlab_status WARN "paused" "paused runner warns"

reset_fixture
recent=$(python3 -c 'from datetime import datetime, timedelta, timezone; print((datetime.now(timezone.utc) - timedelta(minutes=5)).strftime("%Y-%m-%dT%H:%M:%S.000Z"))')
# The runner jobs list carries no failure_reason (as GitLab documents it);
# the reason comes from the project jobs API.
cat >"${STUB}/api/runners_42_jobs" <<EOF
[{"id": 9, "finished_at": "${recent}", "web_url": "https://gitlab.example.com/g/p/-/jobs/9", "project": {"id": 5}},
 {"id": 8, "finished_at": "${recent}", "project": {"id": 5}},
 {"id": 7, "finished_at": "2020-01-01T00:00:00Z", "project": {"id": 5}}]
EOF
echo '{"id": 9, "failure_reason": "runner_system_failure"}' >"${STUB}/api/projects_5_jobs_9"
echo '{"id": 8, "failure_reason": "script_failure"}' >"${STUB}/api/projects_5_jobs_8"
echo '{"id": 7, "failure_reason": "runner_system_failure"}' >"${STUB}/api/projects_5_jobs_7"
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=42
expect_rc 1 "recent system failure exits 1"
expect runner/42 system_failures FAIL "1 job(s)" "only recent runner system failures count"
expect runner/42 system_failures FAIL "jobs/9" "the latest failing job is linked"

rm "${STUB}/api/projects_5_jobs_9"
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=42
expect_rc 0 "an unreadable failure reason alone exits 0"
expect runner/42 system_failures WARN "1 of 2" "an unreadable failure reason warns instead of passing"

rm "${STUB}/api/projects_5_jobs_8"
cat >"${STUB}/api/runners_42_jobs" <<EOF
[{"id": 9, "failure_reason": "runner_system_failure", "finished_at": "${recent}", "project": {"id": 5}}]
EOF
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=42
expect runner/42 system_failures FAIL "job 9" "a failure_reason in the runner jobs list is used without a lookup"

echo '[{"id": 8, "finished_at": "'"${recent}"'", "project": {"id": 5}}]' >"${STUB}/api/runners_42_jobs"
echo '{"id": 8, "failure_reason": "script_failure"}' >"${STUB}/api/projects_5_jobs_8"
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=42
expect runner/42 system_failures OK "none a runner system failure" "script failures alone are OK"

# More failed jobs in the window than are looked up: a runner system failure
# among the unchecked ones must not let the window report OK.
reset_fixture
recent=$(python3 -c 'from datetime import datetime, timedelta, timezone; print((datetime.now(timezone.utc) - timedelta(minutes=5)).strftime("%Y-%m-%dT%H:%M:%S.000Z"))')
python3 - "${recent}" >"${STUB}/api/runners_42_jobs" <<'PY'
import json, sys
t = sys.argv[1]
jobs = [{"id": 100 + i, "finished_at": t, "failure_reason": "script_failure", "project": {"id": 5}} for i in range(25)]
jobs[22]["failure_reason"] = "runner_system_failure"
print(json.dumps(jobs))
PY
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=42
expect runner/42 system_failures WARN "checked 20 of 25" "a window with more failed jobs than the lookup budget is not reported as clear"

# A full page mixing in-window and older jobs: the list is sorted by job ID,
# so a long-running job that failed inside the window can be on page 2.
reset_fixture
python3 - "${recent}" "${STUB}/api/runners_42_jobs" <<'PY'
import json, sys
from datetime import datetime, timedelta, timezone
t, f = sys.argv[1], sys.argv[2]
ago = lambda m: (datetime.now(timezone.utc) - timedelta(minutes=m)).strftime("%Y-%m-%dT%H:%M:%S.000Z")
# Page 1: 5 failures in the window, then jobs created 8 hours ago, past the
# 6-hour run limit but within a day of queue wait.
p1 = [{"id": 300 - i, "created_at": t if i < 5 else ago(480), "finished_at": t if i < 5 else ago(400), "failure_reason": "script_failure", "project": {"id": 5}} for i in range(100)]
# Page 2: a job created 10 hours ago that waited, started late and failed
# with a runner system failure inside the window.
p2 = [{"id": 100, "created_at": ago(600), "started_at": ago(20), "finished_at": t, "failure_reason": "runner_system_failure", "project": {"id": 5}, "web_url": "https://gitlab.example.com/late"}]
open(f, "w").write(json.dumps(p1))
open(f + ".page1", "w").write(json.dumps(p1))
open(f + ".page2", "w").write(json.dumps(p2))
PY
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=42
expect runner/42 system_failures FAIL "late" "a job created long ago that failed in the window from a later page is found"

# A full page that reaches a job created long before the window (more than
# FULLSEND_HEALTH_JOB_MAX_RUN_MIN) is complete: later pages hold only older
# jobs, which cannot have finished inside the window.
reset_fixture
python3 - "${recent}" >"${STUB}/api/runners_42_jobs" <<'PY'
import json, sys
t = sys.argv[1]
jobs = [{"id": 300 - i, "created_at": t if i < 5 else "2000-01-01T00:00:00.000Z", "finished_at": t if i < 5 else "2000-01-01T00:00:00.000Z", "failure_reason": "script_failure", "project": {"id": 5}} for i in range(100)]
print(json.dumps(jobs))
PY
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=42
expect runner/42 system_failures OK "5 failed job(s)" "a full job page reaching long before the window is complete"

# Known limitation, pinned so a change to it is deliberate: a job created
# before the horizon (window + JOB_MAX_RUN_MIN + a day) that started late,
# held in created or waiting_for_resource or never played, and failed inside
# the window sits on a page that is not read.
reset_fixture
python3 - "${recent}" "${STUB}/api/runners_42_jobs" <<'PY'
import json, sys
from datetime import datetime, timedelta, timezone
t, f = sys.argv[1], sys.argv[2]
ago = lambda m: (datetime.now(timezone.utc) - timedelta(minutes=m)).strftime("%Y-%m-%dT%H:%M:%S.000Z")
p1 = [{"id": 300 - i, "created_at": t if i < 5 else ago(3000), "finished_at": t if i < 5 else ago(2990), "failure_reason": "script_failure", "project": {"id": 5}} for i in range(100)]
p2 = [{"id": 100, "created_at": ago(4000), "started_at": ago(20), "finished_at": t, "failure_reason": "runner_system_failure", "project": {"id": 5}}]
open(f, "w").write(json.dumps(p1))
open(f + ".page1", "w").write(json.dumps(p1))
open(f + ".page2", "w").write(json.dumps(p2))
PY
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=42
expect runner/42 system_failures OK "5 failed job(s)" "known limitation: a job created before the horizon that failed late is not read"

reset_fixture
rm "${STUB}/api/runners_42"
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=42
expect runner/42 gitlab_status FAIL "could not fetch" "unreachable GitLab fails"

reset_fixture
echo '[{"id": 7, "description": "ns/fullsend-gitlab-runner-01"}]' >"${STUB}/api/runners"
cp "${STUB}/api/runners_42" "${STUB}/api/runners_7"
echo '[]' >"${STUB}/api/runners_7_jobs"
run_check NAMESPACE=ns "${GL[@]}"
expect fullsend-gitlab-runner-01 gitlab_status OK "per-VM runner is found by description"
expect fullsend-gitlab-runner-02 gitlab_status SKIP "RUNNER_IDS" "VM without its own runner points at RUNNER_IDS"

# --- GCE is refused ---

reset_fixture
run_check GCP_PROJECT=proj GCP_ZONE=us-central1-a
expect_rc 2 "GCP_PROJECT is refused with a configuration error"
if [ -s "${STUB}/gcloud.log" ]; then
  fail "gcloud was called although GCE is not supported: $(cat "${STUB}/gcloud.log")"
elif ! grep -q 'GCE runners are not supported' <<<"${ERR}"; then
  fail "the GCE refusal does not say why: ${ERR}"
else
  pass "GCE is refused before any gcloud call, with the reason"
fi

# --- configuration errors ---

reset_fixture
run_check
expect_rc 2 "no NAMESPACE exits 2"
run_check NAMESPACE=ns GCP_PROJECT=proj
expect_rc 2 "NAMESPACE with GCP_PROJECT still exits 2"
run_check NAMESPACE=ns GL_TOKEN=glpat-test
expect_rc 2 "GL_TOKEN without GITLAB_URL exits 2"
run_check NAMESPACE=ns GL_TOKEN=glpat-test GITLAB_URL=http://gitlab.example.com
expect_rc 2 "plain-http GITLAB_URL exits 2"
run_check NAMESPACE=ns RUNNER_IDS=42
expect_rc 2 "RUNNER_IDS without GitLab credentials exits 2"
run_check NAMESPACE=ns "${GL[@]}" RUNNER_IDS=abc
expect_rc 2 "non-numeric RUNNER_IDS exits 2"
run_check NAMESPACE=ns not-a-runner
expect_rc 2 "invalid VM name exits 2"
run_check NAMESPACE=ns FULLSEND_HEALTH_DISK_FAIL_GIB='5; rm -rf /'
expect_rc 2 "non-numeric probe threshold exits 2 before anything is sent"
run_check NAMESPACE=ns --help
expect_rc 0 "--help exits 0"
if grep -q 'Read-only health check' <<<"${OUT}"; then pass "--help prints the header"; else fail "--help output: ${OUT}"; fi

echo ""
if [ "${FAILURES}" -gt 0 ]; then
  echo "${FAILURES} test(s) failed" >&2
  exit 1
fi
echo "all health-check tests passed"
