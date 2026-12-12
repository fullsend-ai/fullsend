#!/usr/bin/env bash
#
# health-probe.sh — Read-only health probe for one GitLab Runner VM.
#
# Runs on the VM as root (health-check.sh streams it over SSH and runs it
# with sudo). It changes nothing: it reads unit state, files and disk usage,
# and runs read-only podman and gitlab-runner commands as the runner user.
# It never creates a Podman secret: the secret store is checked by parsing
# its two files, so a probe can run while a job is using Podman.
#
# Output: one line per check on stdout, tab-separated:
#
#   <check>  <OK|WARN|FAIL|SKIP>  <detail>
#
# Exit status: 0 when the probe ran (whatever the checks found), 2 when it
# could not run at all (not root). health-check.sh turns FAIL lines into a
# non-zero exit.
#
# Checks:
#   runner_user     gitlab-runner.service has a User= the probe can resolve
#   gitlab_runner   gitlab-runner is active, or drained by an OS update that
#                   is still running and has not been held too long
#   os_update       fullsend-os-update.timer is active and neither update
#                   unit has failed
#   podman_prune    the runner user's fullsend-podman-prune.timer is active
#                   and its service has not failed
#   disk            free space on /
#   pull_tmp        the runner user's abandoned Podman image pulls in
#                   /var/tmp, which podman-prune.sh should have removed
#   podman          rootless podman works as the runner user
#   secret_store    Podman's secrets.json and filedriver/secretsdata.json are
#                   absent or non-empty valid JSON
#   executor_paths  config.toml has one custom-executor runner whose
#                   prepare/run/cleanup scripts the runner user can execute
#   leftovers       no runner-*, openshell-* or fs-* container while no job
#                   is running, and none older than a day while one is
#   gitlab_verify   gitlab-runner verify reports the runner valid with GitLab
#
# Optional environment variables (defaults suit a VM set up by setup.sh):
#   FULLSEND_HEALTH_DISK_WARN_GIB  — warn below this many GiB free on / (12)
#   FULLSEND_HEALTH_DISK_FAIL_GIB  — fail below this many GiB free on / (5)
#   FULLSEND_HEALTH_HOLD_MAX_SEC   — fail when the os-update hold file is
#                                    older than this, even while the update
#                                    unit runs (28800 = 8h: the 6h drain cap
#                                    plus the upgrade and reboot)
#   FULLSEND_HEALTH_STATE_DIR      — os-update state directory
#                                    (/var/lib/fullsend-gitlab-runner)
#   FULLSEND_HEALTH_CONFIG         — runner config
#                                    (/etc/gitlab-runner/config.toml)
#   FULLSEND_HEALTH_CMD_TIMEOUT    — seconds allowed per podman or
#                                    gitlab-runner command (60)
#   FULLSEND_HEALTH_LEFTOVER_MAX_SEC — while a job runs, warn about job
#                                    containers older than this (86400, the
#                                    os-update default for the longest job)
#   FULLSEND_HEALTH_PULL_TMP_DIR   — where Podman stages pulls (default: the
#                                    runner user's podman info ImageCopyTmpDir)
#   FULLSEND_HEALTH_PULL_TMP_MIN_AGE_SEC — a pull directory in which no file
#                                    changed for this long is abandoned
#                                    (3600, podman-prune.sh's default)
#   FULLSEND_HEALTH_PULL_TMP_WARN_GIB — warn when abandoned pulls use at
#                                    least this many GiB (2)
set -uo pipefail

DISK_WARN_GIB="${FULLSEND_HEALTH_DISK_WARN_GIB:-12}"
DISK_FAIL_GIB="${FULLSEND_HEALTH_DISK_FAIL_GIB:-5}"
HOLD_MAX_SEC="${FULLSEND_HEALTH_HOLD_MAX_SEC:-28800}"
STATE_DIR="${FULLSEND_HEALTH_STATE_DIR:-/var/lib/fullsend-gitlab-runner}"
CONFIG_TOML="${FULLSEND_HEALTH_CONFIG:-/etc/gitlab-runner/config.toml}"
CMD_TIMEOUT="${FULLSEND_HEALTH_CMD_TIMEOUT:-60}"
LEFTOVER_MAX_SEC="${FULLSEND_HEALTH_LEFTOVER_MAX_SEC:-86400}"
# Empty: use rootless Podman's ImageCopyTmpDir (check_podman reads it).
PULL_TMP_DIR="${FULLSEND_HEALTH_PULL_TMP_DIR:-}"
PULL_TMP_MIN_AGE_SEC="${FULLSEND_HEALTH_PULL_TMP_MIN_AGE_SEC:-3600}"
PULL_TMP_WARN_GIB="${FULLSEND_HEALTH_PULL_TMP_WARN_GIB:-2}"
HOLD_FILE="${STATE_DIR}/os-update.hold"

for v in DISK_WARN_GIB DISK_FAIL_GIB HOLD_MAX_SEC CMD_TIMEOUT LEFTOVER_MAX_SEC PULL_TMP_MIN_AGE_SEC PULL_TMP_WARN_GIB; do
  if ! [[ "${!v}" =~ ^[0-9]+$ ]]; then
    echo "ERROR: ${v} must be a non-negative integer (got: ${!v})" >&2
    exit 2
  fi
done

if [ "$(id -u)" -ne 0 ]; then
  echo "ERROR: health-probe.sh must run as root (it reads the runner user's files and system units)" >&2
  exit 2
fi

# report <check> <status> <detail> — tabs or newlines in the detail would
# break the line format, so they become spaces.
report() {
  local detail="${3//$'\t'/ }"
  detail="${detail//$'\n'/ }"
  printf '%s\t%s\t%s\n' "$1" "$2" "${detail}"
}

RUNNER_USER=""
RUNNER_UID=""

# as_runner <cmd...> — run a command as the runner user with its user bus,
# bounded by CMD_TIMEOUT so a hung podman cannot stall the probe.
as_runner() {
  timeout "${CMD_TIMEOUT}" runuser -u "${RUNNER_USER}" -- env \
    XDG_RUNTIME_DIR="/run/user/${RUNNER_UID}" \
    DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/${RUNNER_UID}/bus" \
    "$@"
}

# age_sec <file> — seconds since <file> was last modified.
age_sec() {
  python3 -c 'import os, sys, time; print(int(time.time() - os.path.getmtime(sys.argv[1])))' "$1"
}

check_runner_user() {
  # A missing unit leaves RUNNER_USER empty, reported as FAIL below.
  RUNNER_USER=$(systemctl show -p User --value gitlab-runner.service 2>/dev/null) || RUNNER_USER=""
  if [ -z "${RUNNER_USER}" ]; then
    report runner_user FAIL "gitlab-runner.service has no User= (is the unit installed? re-run setup.sh)"
    return 1
  fi
  # id's "no such user" message is replaced by the FAIL detail below.
  if ! RUNNER_UID=$(id -u "${RUNNER_USER}" 2>/dev/null); then
    report runner_user FAIL "gitlab-runner.service runs as '${RUNNER_USER}', which does not exist"
    RUNNER_USER=""
    return 1
  fi
  report runner_user OK "${RUNNER_USER} (uid ${RUNNER_UID})"
}

check_gitlab_runner() {
  local state update_state resume_state held age hold_mtime entered
  # is-active prints the state on stdout; an empty one is reported as unknown.
  state=$(systemctl is-active gitlab-runner.service 2>/dev/null) || true
  held=false
  [ -f "${HOLD_FILE}" ] && held=true
  if [ "${held}" = "false" ]; then
    if [ "${state}" = "active" ]; then
      report gitlab_runner OK "active"
    else
      report gitlab_runner FAIL "gitlab-runner is ${state:-unknown} and no OS update holds it — check journalctl -u gitlab-runner"
    fi
    return
  fi
  # The hold file can vanish as the update finishes; age 0 then reads as new.
  # The is-active and show calls below report state on stdout, and an empty
  # answer is handled as not running.
  age=$(age_sec "${HOLD_FILE}" 2>/dev/null) || age=0
  update_state=$(systemctl is-active fullsend-os-update.service 2>/dev/null) || true
  resume_state=$(systemctl is-active fullsend-os-update-resume.service 2>/dev/null) || true
  # When gitlab-runner last became active, as "@<unix time>"; later than the
  # hold file means it restarted after the drain began.
  entered=$(systemctl show -p ActiveEnterTimestamp --value --timestamp=unix gitlab-runner.service 2>/dev/null) || entered=""
  entered="${entered#@}"
  hold_mtime=$(($(date +%s) - age))
  if [ "${update_state}" != "active" ] && [ "${update_state}" != "activating" ] &&
    [ "${resume_state}" != "active" ] && [ "${resume_state}" != "activating" ]; then
    report gitlab_runner FAIL "left drained by os-update (hold file ${HOLD_FILE}, $((age / 60))m old, no update running) — see README 'Daily Fedora package updates' to release it"
  elif [ "${age}" -gt "${HOLD_MAX_SEC}" ]; then
    report gitlab_runner FAIL "os-update has held gitlab-runner for $((age / 60))m, longer than ${HOLD_MAX_SEC}s — check journalctl -u fullsend-os-update.service"
  elif [ "${state}" = "active" ] && [[ "${entered}" =~ ^[0-9]+$ ]] && [ "${entered}" -gt "${hold_mtime}" ]; then
    report gitlab_runner WARN "os-update drain stalled: gitlab-runner restarted $(((entered - hold_mtime) / 60))m after the drain began and is taking jobs again, so the update cannot finish — re-run setup.sh to install the current os-update.sh"
  elif [ "${state}" = "active" ]; then
    report gitlab_runner WARN "draining for an OS update, waiting for the running job ($((age / 60))m so far)"
  else
    report gitlab_runner WARN "drained for an OS update in progress ($((age / 60))m so far)"
  fi
}

check_os_update() {
  local problems=() unit timer_state
  # LoadState, not `systemctl cat`: cat's exit status is unreliable without a
  # terminal (it exits 141 with stdin redirected). An error leaves it empty,
  # which counts as not installed.
  if [ "$(systemctl show -p LoadState --value fullsend-os-update.timer 2>/dev/null)" != "loaded" ]; then
    report os_update WARN "fullsend-os-update.timer is not installed — re-run setup.sh to get daily package updates"
    return
  fi
  # An empty state is reported as unknown.
  timer_state=$(systemctl is-active fullsend-os-update.timer 2>/dev/null) || true
  if [ "${timer_state}" != "active" ]; then
    problems+=("fullsend-os-update.timer is ${timer_state:-unknown}")
  fi
  for unit in fullsend-os-update.service fullsend-os-update-resume.service; do
    # Only the exit status matters; a unit that never ran is not failed.
    if systemctl is-failed --quiet "${unit}" 2>/dev/null; then
      problems+=("${unit} failed")
    fi
  done
  if [ "${#problems[@]}" -eq 0 ]; then
    report os_update OK "timer active, no failed update units"
  else
    report os_update FAIL "$(IFS=';'; echo "${problems[*]}") — check journalctl -u fullsend-os-update.service -u fullsend-os-update-resume.service"
  fi
}

check_podman_prune() {
  local timer_state
  # An empty state (no user manager, say) is reported as unknown.
  timer_state=$(as_runner systemctl --user is-active fullsend-podman-prune.timer 2>/dev/null) || true
  if [ "${timer_state}" != "active" ]; then
    report podman_prune WARN "fullsend-podman-prune.timer is ${timer_state:-unknown} for ${RUNNER_USER} — re-run setup.sh"
    return
  fi
  # Only the exit status matters here.
  if as_runner systemctl --user is-failed --quiet fullsend-podman-prune.service 2>/dev/null; then
    report podman_prune WARN "the last fullsend-podman-prune.service run failed — check journalctl --user -u fullsend-podman-prune.service as ${RUNNER_USER}"
    return
  fi
  report podman_prune OK "timer active"
}

check_disk() {
  local avail_kib avail_gib
  # Any df failure ends in a non-number, reported as FAIL below.
  if ! avail_kib=$(df -Pk / 2>/dev/null | awk 'NR==2 {print $4}') || ! [[ "${avail_kib}" =~ ^[0-9]+$ ]]; then
    report disk FAIL "could not read free space on /"
    return
  fi
  avail_gib=$((avail_kib / 1048576))
  if [ "${avail_gib}" -lt "${DISK_FAIL_GIB}" ]; then
    report disk FAIL "${avail_gib} GiB free on / (below ${DISK_FAIL_GIB}) — see README 'Disk / image prune'"
  elif [ "${avail_gib}" -lt "${DISK_WARN_GIB}" ]; then
    report disk WARN "${avail_gib} GiB free on / (below ${DISK_WARN_GIB})"
  else
    report disk OK "${avail_gib} GiB free on /"
  fi
}

GRAPH_ROOT=""

check_podman() {
  local out err_file rc=0 graph copy_tmp
  err_file=$(mktemp) || err_file=/dev/null
  # stdout only: a warning podman prints on stderr must not end up in the
  # paths the other checks read.
  out=$(as_runner podman info --format '{{.Store.GraphRoot}}|{{.Store.ImageCopyTmpDir}}' 2>"${err_file}") || rc=$?
  graph="${out%%|*}"
  copy_tmp="${out#*|}"
  if [ "${rc}" -ne 0 ] || [[ "${graph}" != /* ]] || [ "${out}" = "${graph}" ]; then
    # err_file may be /dev/null if mktemp failed; tail then prints nothing.
    report podman FAIL "podman info failed as ${RUNNER_USER}: $(tail -n 2 "${err_file}" 2>/dev/null | tr '\n' ' ')${out:+ (output: ${out})}"
    [ "${err_file}" = /dev/null ] || rm -f "${err_file}"
    return 1
  fi
  [ "${err_file}" = /dev/null ] || rm -f "${err_file}"
  GRAPH_ROOT="${graph}"
  if [ -z "${PULL_TMP_DIR}" ]; then
    case "${copy_tmp}" in
      /*) PULL_TMP_DIR="${copy_tmp}" ;;
      *) PULL_TMP_DIR="/var/tmp" ;; # Podman's default when it reports none
    esac
  fi
  report podman OK "storage at ${GRAPH_ROOT}"
}

# check_secret_store — a zero-byte or unparsable secrets.json breaks every
# `podman secret` command; the same in filedriver/secretsdata.json breaks
# only `podman secret create`, which every sandbox needs (#9675). Reading
# both files finds either without writing a probe secret. They are read as
# the runner user, as rootless Podman reads them, so a file only root can
# read is reported too, and each must be a JSON object, which is what
# Podman decodes them into. Podman rewrites them in place under its own
# lock, so a bad read is retried and reported only if it persists.
check_secret_store() {
  local dir f rc attempt bad=()
  local -a why=([2]="is not readable by ${RUNNER_USER}" [3]="is empty" [4]="is not valid JSON" [5]="is not a JSON object" [6]="is a symlink")
  dir="${GRAPH_ROOT}/secrets"
  for f in "${dir}/secrets.json" "${dir}/filedriver/secretsdata.json"; do
    for attempt in 1 2 3; do
      rc=0
      as_runner python3 -c '
import json, os, sys
p = sys.argv[1]
try:
    st = os.lstat(p)
except FileNotFoundError:
    sys.exit(0)  # not created yet: Podman creates it on first use
except PermissionError:
    sys.exit(2)
if os.path.islink(p):
    sys.exit(6)
if st.st_size == 0:
    sys.exit(3)
try:
    with open(p, "rb") as fh:
        data = json.load(fh)
except PermissionError:
    sys.exit(2)
except (ValueError, UnicodeDecodeError):
    sys.exit(4)
if not isinstance(data, dict):
    sys.exit(5)
' "${f}" >/dev/null 2>&1 || rc=$?
      case "${rc}" in
        0 | 2 | 6) break ;;
      esac
      [ "${attempt}" -lt 3 ] && sleep 1
    done
    if [ "${rc}" -ne 0 ]; then
      bad+=("${f} ${why[${rc}]:-could not be checked (exit ${rc})}")
    fi
  done
  if [ "${#bad[@]}" -eq 0 ]; then
    report secret_store OK "secret files readable"
  else
    report secret_store FAIL "$(IFS=';'; echo "${bad[*]}") — every sandbox job fails; see README 'Repairing the Podman secret store'"
  fi
}

# check_executor_paths — the paths config.toml points the custom executor
# at must exist for the runner user, or every job fails in prepare (see
# README 'Repairing stale executor paths'). Only the three *_exec keys are
# printed: the config also holds the runner token.
check_executor_paths() {
  local paths p missing=()
  if [ ! -f "${CONFIG_TOML}" ]; then
    report executor_paths FAIL "${CONFIG_TOML} is missing"
    return
  fi
  if ! paths=$(python3 -c '
import sys, tomllib
with open(sys.argv[1], "rb") as f:
    runners = tomllib.load(f).get("runners", [])
if len(runners) != 1:
    sys.exit("expected one [[runners]] entry, found %d" % len(runners))
r = runners[0]
if r.get("executor") != "custom":
    sys.exit("executor is %r, expected custom" % r.get("executor"))
custom = r.get("custom") or {}
for key in ("prepare_exec", "run_exec", "cleanup_exec"):
    v = custom.get(key)
    if not isinstance(v, str) or not v:
        sys.exit("custom.%s is not set" % key)
    print(v)
' "${CONFIG_TOML}" 2>&1); then
    report executor_paths FAIL "${CONFIG_TOML}: $(printf '%s' "${paths}" | tail -n 1)"
    return
  fi
  while IFS= read -r p; do
    [ -n "${p}" ] || continue
    # A regular, readable, executable file, as setup.sh's verify requires:
    # `test -x` alone also accepts a searchable directory.
    as_runner test -f "${p}" -a -r "${p}" -a -x "${p}" || missing+=("${p}")
  done <<<"${paths}"
  if [ "${#missing[@]}" -eq 0 ]; then
    report executor_paths OK "executor scripts present"
  else
    report executor_paths FAIL "not an executable file for ${RUNNER_USER}: ${missing[*]} — see README 'Repairing stale executor paths'"
  fi
}

# check_leftovers — job containers that outlive their job, running or not,
# hold disk and, for sandboxes, a Podman secret. A busy runner almost always
# has a job running, so while one runs, only containers older than
# LEFTOVER_MAX_SEC (longer than any job may run) count; with no job running,
# every job container does.
# Containers are listed before the executor check, so a job that starts in
# between is treated as running.
check_leftovers() {
  local listing main_pid busy=false now name created old=() all=() unknown=()
  # --all: an exited or never-started job container holds disk (and, for a
  # sandbox, a Podman secret) just like a running one. stderr is dropped
  # because a failure is reported as SKIP through the exit status.
  if ! listing=$(as_runner podman ps --all --format '{{.Names}} {{.Created.Unix}}' 2>/dev/null); then
    report leftovers SKIP "podman ps failed"
    return
  fi
  # No MainPID (unit stopped or missing) means no job is running: 0 below.
  main_pid=$(systemctl show -p MainPID --value gitlab-runner.service 2>/dev/null) || main_pid=0
  if [[ "${main_pid}" =~ ^[1-9][0-9]*$ ]] && pgrep -P "${main_pid}" >/dev/null 2>&1; then
    busy=true
  fi
  now=$(date +%s)
  while read -r name created; do
    [[ "${name}" =~ ^(runner-|openshell-|fs-) ]] || continue
    all+=("${name}")
    if ! [[ "${created}" =~ ^[0-9]+$ ]]; then
      # The age cannot be judged, so the container is not passed as young.
      unknown+=("${name}")
    elif [ $((now - created)) -gt "${LEFTOVER_MAX_SEC}" ]; then
      old+=("${name}")
    fi
  done <<<"${listing}"
  if [ "${busy}" = "false" ] && [ "${#all[@]}" -gt 0 ]; then
    report leftovers WARN "${#all[@]} job container(s) while no job runs: ${all[*]}"
  elif [ "${#old[@]}" -gt 0 ]; then
    report leftovers WARN "${#old[@]} job container(s) older than ${LEFTOVER_MAX_SEC}s: ${old[*]}"
  elif [ "${#unknown[@]}" -gt 0 ]; then
    report leftovers WARN "${#unknown[@]} job container(s) with an unreadable creation time (podman ps {{.Created.Unix}}): ${unknown[*]}"
  elif [ "${busy}" = "true" ]; then
    report leftovers OK "${#all[@]} job container(s), all younger than ${LEFTOVER_MAX_SEC}s (a job is running)"
  else
    report leftovers OK "no job containers while idle"
  fi
}

# check_pull_tmp — Podman stages each image pull in a container_images*
# directory under /var/tmp. A pull that is killed part-way (for example when
# a job is cancelled during prepare) leaves its directory behind, ~2 GiB for
# the runner image. Fedora's tmpfiles rule for it
# (R! /var/tmp/container_images*) runs only at boot, so podman-prune.sh
# removes them; finding one here means that has not happened. A directory counts as
# abandoned on the same test podman-prune.sh uses to remove it: owned by the
# runner user, a real directory (not a symlink), and no file in it changed
# for PULL_TMP_MIN_AGE_SEC. The newest file decides, not the directory's own
# mtime, so a long download of one layer is not counted.
check_pull_tmp() {
  local out count bytes oldest_days gib
  if ! out=$(python3 -c '
import glob, os, stat, sys, time
root, min_age, uid = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
now = time.time()
count = total = 0
oldest = now
for d in glob.glob(os.path.join(root, "container_images*")):
    try:
        st = os.lstat(d)
    except OSError:
        continue
    if not stat.S_ISDIR(st.st_mode) or st.st_uid != uid:
        continue
    newest, size, unreadable = st.st_mtime, 0, []
    # A part it cannot read may hold a recent file: like podman-prune.sh,
    # which keeps a directory its find cannot fully check, do not count it.
    for base, dirs, files in os.walk(d, onerror=unreadable.append):
        for name in dirs + files:
            try:
                s = os.lstat(os.path.join(base, name))
            except OSError:
                continue
            newest = max(newest, s.st_mtime)
            if not stat.S_ISDIR(s.st_mode):
                size += s.st_blocks * 512
    if unreadable or now - newest < min_age:
        continue
    count += 1
    total += size
    oldest = min(oldest, newest)
print(count, total, int((now - oldest) // 86400))
' "${PULL_TMP_DIR}" "${PULL_TMP_MIN_AGE_SEC}" "${RUNNER_UID}" 2>&1); then
    report pull_tmp SKIP "could not scan ${PULL_TMP_DIR}: $(printf '%s' "${out}" | tail -n 1)"
    return
  fi
  read -r count bytes oldest_days <<<"${out}"
  gib=$((bytes / 1073741824))
  if [ "${count}" -eq 0 ]; then
    report pull_tmp OK "no abandoned image pulls in ${PULL_TMP_DIR}"
  elif [ "${bytes}" -ge $((PULL_TMP_WARN_GIB * 1073741824)) ]; then
    report pull_tmp WARN "${count} abandoned image pull dir(s) in ${PULL_TMP_DIR} use ${gib} GiB (unchanged for ${oldest_days}d at most); podman-prune.sh should have removed them — re-run setup.sh if it predates that, see README 'Abandoned image pulls'"
  else
    report pull_tmp OK "${count} abandoned image pull dir(s), ${gib} GiB"
  fi
}

check_gitlab_verify() {
  local out
  if [ ! -f "${CONFIG_TOML}" ]; then
    report gitlab_verify SKIP "${CONFIG_TOML} is missing"
    return
  fi
  if ! out=$(as_runner gitlab-runner verify --config "${CONFIG_TOML}" 2>&1); then
    report gitlab_verify FAIL "gitlab-runner verify failed: $(printf '%s' "${out}" | tail -n 2)"
    return
  fi
  if grep -qi 'is valid' <<<"${out}"; then
    report gitlab_verify OK "GitLab reports the runner valid"
  else
    report gitlab_verify FAIL "GitLab did not confirm the runner is valid: $(printf '%s' "${out}" | tail -n 2)"
  fi
}

check_disk
check_os_update
if check_runner_user; then
  check_gitlab_runner
  check_podman_prune
  if check_podman; then
    check_pull_tmp
    check_secret_store
    check_leftovers
  else
    for c in pull_tmp secret_store leftovers; do
      report "${c}" SKIP "podman is not usable"
    done
  fi
  check_executor_paths
  check_gitlab_verify
else
  for c in pull_tmp gitlab_runner podman_prune podman secret_store executor_paths leftovers gitlab_verify; do
    report "${c}" SKIP "no runner user"
  done
fi
exit 0
