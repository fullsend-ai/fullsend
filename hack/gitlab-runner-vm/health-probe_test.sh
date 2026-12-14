#!/usr/bin/env bash
# health-probe_test.sh — Tests for health-probe.sh against stubbed systemctl,
# runuser, podman, df, pgrep, gitlab-runner and id, with the runner config,
# os-update state and Podman storage in a temporary directory.
#
# Run from the repo root:
#   bash hack/gitlab-runner-vm/health-probe_test.sh
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROBE="${SCRIPT_DIR}/health-probe.sh"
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
RUNNER_UID_STUB=$(id -u)
export RUNNER_UID_STUB

# --- stubs -------------------------------------------------------------------

cat >"${SHIM}/systemctl" <<'EOF'
#!/usr/bin/env bash
# Unit state lives in ${STUB}/units/<prefix><unit>.<active|failed|installed>;
# --user units use the prefix "user-".
prefix=""
args=()
for a in "$@"; do
  case "$a" in
    --user) prefix="user-" ;;
    --quiet) ;;
    *) args+=("$a") ;;
  esac
done
set -- "${args[@]}"
case "$1" in
  show)
    case "$3" in
      User) cat "${STUB}/user" 2>/dev/null ;;
      MainPID) cat "${STUB}/mainpid" 2>/dev/null || echo 0 ;;
      ActiveEnterTimestamp) echo "@$(cat "${STUB}/active-enter" 2>/dev/null || echo 0)" ;;
      LoadState)
        unit="${*: -1}"
        if [ -f "${STUB}/units/${prefix}${unit}.installed" ] || [ -f "${STUB}/units/${prefix}${unit}.active" ]; then
          echo loaded
        else
          echo not-found
        fi
        ;;
    esac
    ;;
  is-active)
    f="${STUB}/units/${prefix}$2.active"
    if [ -f "$f" ]; then cat "$f"; else echo inactive; fi
    [ "$(cat "$f" 2>/dev/null)" = "active" ]
    ;;
  is-failed) [ -f "${STUB}/units/${prefix}$2.failed" ] ;;
  cat) [ -f "${STUB}/units/${prefix}$2.installed" ] || [ -f "${STUB}/units/${prefix}$2.active" ] ;;
  *) exit 1 ;;
esac
EOF

cat >"${SHIM}/runuser" <<'EOF'
#!/usr/bin/env bash
while [ "$#" -gt 0 ] && [ "$1" != "--" ]; do shift; done
shift
exec "$@"
EOF

cat >"${SHIM}/timeout" <<'EOF'
#!/usr/bin/env bash
shift
exec "$@"
EOF

cat >"${SHIM}/id" <<'EOF'
#!/usr/bin/env bash
if [ "$#" -eq 1 ] && [ "$1" = "-u" ]; then
  if [ -f "${STUB}/nonroot" ]; then echo 1000; else echo 0; fi
  exit 0
fi
# The runner user's uid is the test user's own (RUNNER_UID_STUB), so the
# pull directories the tests create belong to the runner.
[ "$2" = "$(cat "${STUB}/user" 2>/dev/null)" ] && [ ! -f "${STUB}/no-such-user" ] && echo "${RUNNER_UID_STUB}"
EOF

cat >"${SHIM}/podman" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"${STUB}/podman.log"
[ -f "${STUB}/podman-broken" ] && { echo "Error: cannot set up namespace" >&2; exit 125; }
case "$1" in
  info)
    # GraphRoot|ImageCopyTmpDir on stdout; an optional warning on stderr.
    [ -f "${STUB}/podman-warn" ] && echo 'WARN[0000] some podman warning' >&2
    printf '%s|%s\n' "$(cat "${STUB}/graphroot")" "$(cat "${STUB}/copytmp" 2>/dev/null)"
    ;;
  ps)
    # Running containers only, unless asked for --all: then the stopped
    # ones in ps-stopped too, as podman does.
    cat "${STUB}/ps" 2>/dev/null
    case " $* " in *" --all "* | *" -a "*) cat "${STUB}/ps-stopped" 2>/dev/null || true ;; esac
    ;;
esac
EOF

cat >"${SHIM}/df" <<'EOF'
#!/usr/bin/env bash
echo "Filesystem 1024-blocks Used Available Capacity Mounted on"
echo "/dev/vda4 31457280 1000 $(cat "${STUB}/avail_kib") 50% /"
EOF

cat >"${SHIM}/pgrep" <<'EOF'
#!/usr/bin/env bash
[ -f "${STUB}/job-running" ]
EOF

cat >"${SHIM}/gitlab-runner" <<'EOF'
#!/usr/bin/env bash
cat "${STUB}/verify"
exit "$(cat "${STUB}/verify-rc")"
EOF

chmod +x "${SHIM}"/*

# --- fixture -----------------------------------------------------------------

# reset_fixture — a healthy VM: runner active, timers active, 20 GiB free,
# valid secret files, executor scripts present, no containers, verify valid.
reset_fixture() {
  rm -rf "${STUB}" "${WORK}/state" "${WORK}/graph" "${WORK}/exec" "${WORK}/vartmp"
  mkdir -p "${STUB}/units" "${WORK}/state" "${WORK}/graph/secrets/filedriver" "${WORK}/exec" "${WORK}/vartmp"
  echo fedora >"${STUB}/user"
  echo 4242 >"${STUB}/mainpid"
  echo active >"${STUB}/units/gitlab-runner.service.active"
  echo active >"${STUB}/units/fullsend-os-update.timer.active"
  echo active >"${STUB}/units/user-fullsend-podman-prune.timer.active"
  echo $((20 * 1048576)) >"${STUB}/avail_kib"
  echo "${WORK}/graph" >"${STUB}/graphroot"
  echo "${WORK}/vartmp" >"${STUB}/copytmp"
  : >"${STUB}/ps"
  echo '{"nameToID":{},"idToName":{},"secrets":{}}' >"${WORK}/graph/secrets/secrets.json"
  echo '{}' >"${WORK}/graph/secrets/filedriver/secretsdata.json"
  for s in prepare run cleanup; do
    printf '#!/bin/sh\n' >"${WORK}/exec/${s}.sh"
    chmod +x "${WORK}/exec/${s}.sh"
  done
  write_config
  echo "Verifying runner... is valid" >"${STUB}/verify"
  echo 0 >"${STUB}/verify-rc"
}

write_config() {
  cat >"${WORK}/config.toml" <<EOF
concurrent = 1

[[runners]]
  name = "fullsend-gitlab-runner-01"
  url = "https://gitlab.example.com"
  id = 42
  token = "glrt-DO-NOT-PRINT"
  executor = "custom"
  [runners.custom]
    prepare_exec = "${WORK}/exec/prepare.sh"
    run_exec = "${WORK}/exec/run.sh"
    cleanup_exec = "${WORK}/exec/cleanup.sh"
EOF
}

OUT=""
RC=0
run_probe() {
  RC=0
  OUT=$(PATH="${SHIM}:${PATH}" \
    FULLSEND_HEALTH_STATE_DIR="${WORK}/state" \
    FULLSEND_HEALTH_CONFIG="${WORK}/config.toml" \
    bash "${PROBE}" 2>&1) || RC=$?
}

# expect <check> <status> [detail-substring] <name>
expect() {
  local check="$1" want="$2" substr="" name got detail
  if [ "$#" -eq 4 ]; then substr="$3"; name="$4"; else name="$3"; fi
  got=$(printf '%s\n' "${OUT}" | awk -F'\t' -v c="${check}" '$1 == c {print $2; exit}')
  detail=$(printf '%s\n' "${OUT}" | awk -F'\t' -v c="${check}" '$1 == c {print $3; exit}')
  if [ "${got}" != "${want}" ]; then
    fail "${name}: ${check} is '${got}', want '${want}' (${detail})"
  elif [ -n "${substr}" ] && [[ "${detail}" != *"${substr}"* ]]; then
    fail "${name}: ${check} detail '${detail}' lacks '${substr}'"
  else
    pass "${name}"
  fi
}

# --- tests -------------------------------------------------------------------

reset_fixture
run_probe
if [ "${RC}" -eq 0 ]; then pass "healthy VM: exit 0"; else fail "healthy VM: exit ${RC}"; fi
if printf '%s\n' "${OUT}" | awk -F'\t' '$2 != "OK"' | grep -q .; then
  fail "healthy VM: non-OK lines: $(printf '%s\n' "${OUT}" | awk -F'\t' '$2 != "OK"')"
else
  pass "healthy VM: every check OK"
fi
n=$(printf '%s\n' "${OUT}" | grep -c $'\t')
if [ "${n}" -eq 11 ]; then pass "healthy VM: eleven checks reported"; else fail "healthy VM: ${n} checks reported, want 11"; fi
if grep -q 'DO-NOT-PRINT' <<<"${OUT}"; then
  fail "the runner token appears in the probe output"
else
  pass "the runner token never appears in the probe output"
fi

reset_fixture
: >"${WORK}/graph/secrets/filedriver/secretsdata.json"
run_probe
expect secret_store FAIL "secretsdata.json is empty" "empty secretsdata.json fails the secret store"

reset_fixture
printf '{"nameToID":' >"${WORK}/graph/secrets/secrets.json"
run_probe
expect secret_store FAIL "secrets.json is not valid JSON" "truncated secrets.json fails the secret store"

reset_fixture
rm -rf "${WORK}/graph/secrets"
run_probe
expect secret_store OK "absent secret files are healthy (Podman creates them)"

reset_fixture
echo $((8 * 1048576)) >"${STUB}/avail_kib"
run_probe
expect disk WARN "8 GiB" "8 GiB free warns"

reset_fixture
echo $((2 * 1048576)) >"${STUB}/avail_kib"
run_probe
expect disk FAIL "2 GiB" "2 GiB free fails"

reset_fixture
rm "${STUB}/units/gitlab-runner.service.active"
run_probe
expect gitlab_runner FAIL "no OS update holds it" "stopped runner without a hold fails"

reset_fixture
rm "${STUB}/units/gitlab-runner.service.active"
: >"${WORK}/state/os-update.hold"
echo active >"${STUB}/units/fullsend-os-update.service.active"
run_probe
expect gitlab_runner WARN "OS update in progress" "fresh hold with the update running warns"

reset_fixture
: >"${WORK}/state/os-update.hold"
echo active >"${STUB}/units/fullsend-os-update.service.active"
echo $(($(date +%s) - 3600)) >"${STUB}/active-enter"
run_probe
expect gitlab_runner WARN "waiting for the running job" "active runner that entered before the hold is draining"

reset_fixture
: >"${WORK}/state/os-update.hold"
python3 -c 'import os, sys, time; t = time.time() - 1800; os.utime(sys.argv[1], (t, t))' "${WORK}/state/os-update.hold"
echo active >"${STUB}/units/fullsend-os-update.service.active"
echo $(($(date +%s) - 600)) >"${STUB}/active-enter"
run_probe
expect gitlab_runner WARN "drain stalled: gitlab-runner restarted " "runner that restarted after the hold reports a stalled drain"

reset_fixture
rm "${STUB}/units/gitlab-runner.service.active"
: >"${WORK}/state/os-update.hold"
echo activating >"${STUB}/units/fullsend-os-update-resume.service.active"
run_probe
expect gitlab_runner WARN "hold while the resume unit runs warns"

reset_fixture
rm "${STUB}/units/gitlab-runner.service.active"
: >"${WORK}/state/os-update.hold"
run_probe
expect gitlab_runner FAIL "left drained" "hold with no update running fails"

reset_fixture
rm "${STUB}/units/gitlab-runner.service.active"
touch -t 202001010000 "${WORK}/state/os-update.hold"
echo active >"${STUB}/units/fullsend-os-update.service.active"
run_probe
expect gitlab_runner FAIL "longer than" "hold older than the cap fails even while the update runs"

reset_fixture
: >"${STUB}/units/fullsend-os-update.service.failed"
run_probe
expect os_update FAIL "fullsend-os-update.service failed" "failed update unit fails"

reset_fixture
rm "${STUB}/units/fullsend-os-update.timer.active"
run_probe
expect os_update WARN "not installed" "missing update timer warns"

reset_fixture
echo inactive >"${STUB}/units/fullsend-os-update.timer.active"
run_probe
expect os_update FAIL "timer is inactive" "installed but inactive update timer fails"

reset_fixture
rm "${STUB}/units/user-fullsend-podman-prune.timer.active"
run_probe
expect podman_prune WARN "re-run setup.sh" "inactive prune timer warns"

reset_fixture
: >"${STUB}/units/user-fullsend-podman-prune.service.failed"
run_probe
expect podman_prune WARN "last fullsend-podman-prune.service run failed" "failed prune run warns"

# podman ps lines are "<name> <created unix time>".
reset_fixture
printf 'runner-123-project-1 %s\nopenshell-gateway %s\nunrelated %s\n' "$(date +%s)" "$(date +%s)" "$(date +%s)" >"${STUB}/ps"
run_probe
expect leftovers WARN "2 job container(s) while no job runs" "job containers while idle warn"

reset_fixture
printf 'runner-123-project-1 %s\nopenshell-supervisor-x %s\n' "$(date +%s)" "$(date +%s)" >"${STUB}/ps"
: >"${STUB}/job-running"
run_probe
expect leftovers OK "a job is running" "young job containers during a job are OK"

reset_fixture
printf 'runner-123-project-1 %s\nrunner-99-project-1 %s\n' "$(date +%s)" "$(($(date +%s) - 90000))" >"${STUB}/ps"
: >"${STUB}/job-running"
run_probe
expect leftovers WARN "runner-99-project-1" "a day-old job container during another job warns"

reset_fixture
printf 'runner-77-project-1 %s\n' "$(date +%s)" >"${STUB}/ps-stopped"
run_probe
expect leftovers WARN "runner-77-project-1" "an exited job container on an idle runner warns"

# A creation time that does not render as epoch seconds is not passed as
# young: the age cannot be judged, so it warns.
reset_fixture
printf 'runner-123-project-1 %s\nrunner-88-project-1 <no value>\n' "$(date +%s)" >"${STUB}/ps"
: >"${STUB}/job-running"
run_probe
expect leftovers WARN "unreadable creation time" "an unreadable container creation time warns during a job"

# make_pull <name> <old|fresh-file> — a pull staging dir with one layer
# file; "old" backdates everything, "fresh-file" backdates the directories
# but leaves the layer just written, as during a long download.
make_pull() {
  local dir="${WORK}/vartmp/$1"
  mkdir -p "${dir}/blobs"
  printf 'layer' >"${dir}/blobs/sha256-abc"
  [ "$2" = "old" ] && touch -t 202001010000 "${dir}/blobs/sha256-abc"
  touch -t 202001010000 "${dir}/blobs" "${dir}"
}

reset_fixture
make_pull container_images_storage123 old
run_probe
expect pull_tmp OK "1 abandoned image pull dir(s)" "a small abandoned pull is counted but OK"

FULLSEND_HEALTH_PULL_TMP_WARN_GIB=0 run_probe
expect pull_tmp WARN "podman-prune.sh should have removed them" "abandoned pulls over the threshold warn"

reset_fixture
mkdir -p "${WORK}/vartmp/container_images_storage456"
printf 'layer' >"${WORK}/vartmp/container_images_storage456/blob"
run_probe
expect pull_tmp OK "no abandoned image pulls" "a pull in progress (fresh directory) is not counted"

reset_fixture
make_pull container_images_storage789 fresh-file
run_probe
expect pull_tmp OK "no abandoned image pulls" "an old directory whose layer is still being written is not counted"

reset_fixture
make_pull keep-target old
ln -s "${WORK}/vartmp/keep-target" "${WORK}/vartmp/container_images_storage321"
run_probe
expect pull_tmp OK "no abandoned image pulls" "a symlink named container_images* is not counted"

# chmod 000 denies nothing to root, so this case only means something when
# the suite runs as an ordinary user.
if [ "$(id -u)" -eq 0 ]; then
  pass "a pull directory the probe cannot fully read is not counted (skipped: running as root)"
else
reset_fixture
make_pull container_images_storage987 old
mkdir -p "${WORK}/vartmp/container_images_storage987/locked"
touch -t 202001010000 "${WORK}/vartmp/container_images_storage987/locked"
chmod 000 "${WORK}/vartmp/container_images_storage987/locked"
touch -t 202001010000 "${WORK}/vartmp/container_images_storage987"
run_probe
chmod 755 "${WORK}/vartmp/container_images_storage987/locked"
expect pull_tmp OK "no abandoned image pulls" "a pull directory the probe cannot fully read is not counted"
fi

reset_fixture
make_pull container_images_storage654 old
RUNNER_UID_STUB=99999 run_probe
expect pull_tmp OK "no abandoned image pulls" "another user's pull directory is not counted"

# Pin the leftovers template: real Podman renders {{.Created.Unix}} as epoch
# seconds (6.1.4 and the runner VMs' 5.8.9), while {{.Created}} is a
# formatted date the age check could not parse.
reset_fixture
run_probe
if grep -Fq -- "ps --all --format {{.Names}} {{.Created.Unix}}" "${STUB}/podman.log"; then
  pass "leftovers lists containers with the {{.Names}} {{.Created.Unix}} template"
else
  fail "unexpected podman ps call: $(grep '^ps' "${STUB}/podman.log" | tr '\n' '|')"
fi

# The pull directory comes from Podman's ImageCopyTmpDir, not a fixed path.
reset_fixture
mkdir -p "${WORK}/othertmp"
echo "${WORK}/othertmp" >"${STUB}/copytmp"
mkdir -p "${WORK}/othertmp/container_images_storage111/blobs"
printf 'layer' >"${WORK}/othertmp/container_images_storage111/blobs/b"
touch -t 202001010000 "${WORK}/othertmp/container_images_storage111/blobs/b" \
  "${WORK}/othertmp/container_images_storage111/blobs" "${WORK}/othertmp/container_images_storage111"
run_probe
expect pull_tmp OK "1 abandoned image pull dir(s)" "abandoned pulls are found in Podman's ImageCopyTmpDir, not only /var/tmp"

# A podman warning on stderr must not corrupt the storage path: a broken
# secret file is still found.
reset_fixture
: >"${STUB}/podman-warn"
: >"${WORK}/graph/secrets/filedriver/secretsdata.json"
run_probe
expect secret_store FAIL "secretsdata.json is empty" "a podman stderr warning does not hide a broken secret file"
expect podman OK "${WORK}/graph" "a podman stderr warning is not part of the storage path"

# Valid JSON that is not an object is still a store Podman cannot use.
reset_fixture
echo '[]' >"${WORK}/graph/secrets/filedriver/secretsdata.json"
run_probe
expect secret_store FAIL "is not a JSON object" "a secretsdata.json holding a JSON array fails"

# A file only root can read is unusable by rootless Podman.
if [ "$(id -u)" -eq 0 ]; then
  pass "a secret file the runner cannot read fails (skipped: running as root)"
else
  reset_fixture
  chmod 000 "${WORK}/graph/secrets/secrets.json"
  run_probe
  chmod 644 "${WORK}/graph/secrets/secrets.json"
  expect secret_store FAIL "is not readable by" "a secret file the runner cannot read fails"
fi

# A rewrite caught half-way recovers on a retry and is not reported. The
# python3 wrapper repairs the file right after the first failed read, as a
# Podman write finishing between two reads would.
reset_fixture
printf '{"nameToID":' >"${WORK}/graph/secrets/secrets.json"
: >"${STUB}/heal-once"
REAL_PY=$(command -v python3)
cat >"${SHIM}/python3" <<PY
#!/bin/sh
"${REAL_PY}" "\$@"; rc=\$?
if [ "\$rc" -ne 0 ] && [ -f "${STUB}/heal-once" ]; then
  rm -f "${STUB}/heal-once"
  echo '{"nameToID":{},"idToName":{},"secrets":{}}' >"${WORK}/graph/secrets/secrets.json"
fi
exit "\$rc"
PY
chmod +x "${SHIM}/python3"
run_probe
rm -f "${SHIM}/python3"
expect secret_store OK "a secret file fixed between retries is not reported"
if [ -f "${STUB}/heal-once" ]; then
  fail "the transient-write case never hit a failed read, so it did not test the retry"
else
  pass "the transient-write case exercised a failed first read"
fi

# A configured executor path that is a directory cannot be run.
reset_fixture
rm "${WORK}/exec/run.sh"
mkdir "${WORK}/exec/run.sh"
run_probe
expect executor_paths FAIL "run.sh" "an executor path that is a directory fails"

reset_fixture
rm "${WORK}/exec/run.sh"
run_probe
expect executor_paths FAIL "run.sh" "missing executor script fails"

reset_fixture
sed -i.bak 's/executor = "custom"/executor = "shell"/' "${WORK}/config.toml"
run_probe
expect executor_paths FAIL "expected custom" "non-custom executor fails"

reset_fixture
cat "${WORK}/config.toml" >>"${WORK}/config.toml.2"
sed -n '/\[\[runners\]\]/,$p' "${WORK}/config.toml" >>"${WORK}/config.toml.2"
mv "${WORK}/config.toml.2" "${WORK}/config.toml"
run_probe
expect executor_paths FAIL "found 2" "two runner entries fail"

reset_fixture
rm "${WORK}/config.toml"
run_probe
expect executor_paths FAIL "missing" "missing config fails executor_paths"
expect gitlab_verify SKIP "missing config skips verify"

reset_fixture
echo "ERROR: Verifying runner... is removed" >"${STUB}/verify"
echo 1 >"${STUB}/verify-rc"
run_probe
expect gitlab_verify FAIL "is removed" "failed verify fails"

reset_fixture
echo "Verifying runner... ok?" >"${STUB}/verify"
run_probe
expect gitlab_verify FAIL "did not confirm" "verify without 'is valid' fails"

reset_fixture
: >"${STUB}/podman-broken"
run_probe
expect podman FAIL "cannot set up namespace" "broken podman fails"
expect secret_store SKIP "broken podman skips the secret store"

reset_fixture
: >"${STUB}/user"
run_probe
expect runner_user FAIL "no User=" "unit without User= fails"
expect secret_store SKIP "no runner user skips the user checks"
expect disk OK "no runner user still checks the disk"

reset_fixture
: >"${STUB}/no-such-user"
run_probe
expect runner_user FAIL "does not exist" "unknown runner user fails"

reset_fixture
: >"${STUB}/nonroot"
run_probe
if [ "${RC}" -eq 2 ]; then pass "non-root run exits 2"; else fail "non-root run exits ${RC}, want 2"; fi

reset_fixture
RC=0
OUT=$(PATH="${SHIM}:${PATH}" FULLSEND_HEALTH_DISK_WARN_GIB=lots bash "${PROBE}" 2>&1) || RC=$?
if [ "${RC}" -eq 2 ]; then pass "non-numeric threshold exits 2"; else fail "non-numeric threshold exits ${RC}, want 2"; fi

echo ""
if [ "${FAILURES}" -gt 0 ]; then
  echo "${FAILURES} test(s) failed" >&2
  exit 1
fi
echo "all health-probe tests passed"
