#!/usr/bin/env bash
# Fixture test for prepare.sh's bind-mount path validation.
#
# CUSTOM_ENV_CI_BUILDS_DIR and CUSTOM_ENV_CI_CACHE_DIR are job-controlled, and
# their values are passed to `podman create -v`. A plain prefix test accepts
# "<root>-evil" and lets "<root>/.." escape, so these cases are asserted
# directly.
#
# Usage: hack/gitlab-runner-vm/executor/prepare_validation_test.sh
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PREPARE="${SCRIPT_DIR}/prepare.sh"

# prepare.sh's path checks need GNU realpath (-m). Provide a shim when only
# the BSD one is on PATH (macOS with coreutils installed as grealpath).
SHIM_DIR=$(mktemp -d)
trap 'rm -rf "${SHIM_DIR}"' EXIT
if ! realpath -m / >/dev/null 2>&1; then
  if command -v grealpath >/dev/null 2>&1; then
    printf '#!/bin/sh\nexec grealpath "$@"\n' > "${SHIM_DIR}/realpath"
    chmod +x "${SHIM_DIR}/realpath"
  else
    echo "SKIP: GNU realpath (or grealpath) is required to run this test" >&2
    exit 0
  fi
fi

# Stub podman / systemctl / openshell so the test exercises path validation
# only. prepare.sh now starts a per-job OpenShell gateway after the pull;
# those helpers must succeed against these no-op binaries. The job image
# probe (`podman run ... openshell --version`) reports the host's version so
# no install is attempted; an unreadable version is rejected. The image's
# revision label names a Fullsend commit that the curl stub reports as on
# main and as pinning that same version, and the image's digest equals the one
# the registry stub serves for that commit, so provenance verification passes.
REV="$(printf 'a%.0s' $(seq 1 40))"
DIGEST="sha256:$(printf 'd%.0s' $(seq 1 64))"
printf '#!/bin/sh\ncase "$1" in run) echo "openshell 0.1.1";; image) case "$*" in *RepoDigests*) echo "%s";; *) echo "%s";; esac;; esac\nexit 0\n' \
  "${DIGEST}" "${REV}" > "${SHIM_DIR}/podman"
printf '#!/bin/sh\nexit 0\n' > "${SHIM_DIR}/systemctl"
printf '#!/bin/sh\ncase "$1" in --version) echo "openshell 0.1.1";; gateway) echo "  * openshell";; esac\nexit 0\n' > "${SHIM_DIR}/openshell"
# GitHub requests (fullsend_github_get) write the body to -o and print the
# HTTP status (-w '%{http_code}').
cat > "${SHIM_DIR}/curl" <<CURL
#!/bin/sh
out=/dev/stdout; prev=
for a in "\$@"; do
  [ "\${prev}" != -o ] || out="\$a"
  prev="\$a"; url="\$a"
done
case "\${url}" in
  https://ghcr.io/token*) echo '{"token":"anonymous-pull-token"}' ;;
  https://ghcr.io/v2/fullsend-ai/fullsend-runner/manifests/*) printf 'HTTP/2 200\r\ndocker-content-digest: ${DIGEST}\r\n\r\n\n200' ;;
  https://api.github.com/repos/fullsend-ai/fullsend/compare/main...*)
    echo '{"status": "behind"}' > "\${out}"
    printf 200 ;;
  https://raw.githubusercontent.com/fullsend-ai/fullsend/*/.github/scripts/openshell-version.sh)
    printf 'OPENSHELL_VERSION=0.1.1\nOPENSHELL_SHA=%s\n' "$(printf 'b%.0s' $(seq 1 40))" > "\${out}"
    printf 200 ;;
  *) exit 22 ;;
esac
CURL
chmod +x "${SHIM_DIR}/podman" "${SHIM_DIR}/systemctl" "${SHIM_DIR}/openshell" "${SHIM_DIR}/curl"

FAKE_HOME=$(mktemp -d)
trap 'rm -rf "${SHIM_DIR}" "${FAKE_HOME}"' EXIT

# prepare.sh reads its job id from the runner-provided JOB_RESPONSE_FILE.
JOB_RESPONSE="${FAKE_HOME}/job-response.json"
printf '{"id": 1, "token": "x"}\n' > "${JOB_RESPONSE}"

# A symlink under the allowed root that points outside it: realpath must
# follow it and the resolved target must be rejected.
mkdir -p "${FAKE_HOME}/builds"
ln -s /etc "${FAKE_HOME}/builds/escape"

failures=0

# run_case <expected: accept|reject> <var> <value>
# JOB_RESPONSE_OVERRIDE, when set, replaces the JOB_RESPONSE_FILE path.
run_case() {
  local expected="$1" var="$2" value="$3" rc=0 output
  output=$(
    cd "${FAKE_HOME}" && \
    PATH="${SHIM_DIR}:${PATH}" \
    HOME="${FAKE_HOME}" \
    JOB_RESPONSE_FILE="${JOB_RESPONSE_OVERRIDE-${JOB_RESPONSE}}" \
    CUSTOM_ENV_CI_JOB_IMAGE="registry.example.com/img:latest" \
    env "${var}=${value}" bash "${PREPARE}" 2>&1
  ) || rc=$?

  # Classify on the actual validation message so an unrelated early failure
  # in prepare.sh cannot masquerade as a rejection.
  local short="${var#CUSTOM_ENV_CI_}"   # BUILDS_DIR / CACHE_DIR
  local got
  if [ "${rc}" -eq 0 ]; then
    got="accept"
  elif printf '%s' "${output}" | grep -Eq "ERROR: ${short} must (be under|not contain)"; then
    got="reject"
  elif printf '%s' "${output}" | grep -q "ERROR: could not read job id from JOB_RESPONSE_FILE"; then
    got="reject-identity"
  else
    got="error(rc=${rc}): $(printf '%s' "${output}" | tail -1)"
  fi

  if [ "${got}" = "${expected}" ]; then
    printf 'ok       %-22s %s\n' "${expected}" "${value}"
  else
    printf 'FAIL     want=%-8s got=%-8s %s=%s\n' "${expected}" "${got}" "${var}" "${value}"
    failures=$((failures + 1))
  fi
}

echo "== BUILDS_DIR =="
run_case accept CUSTOM_ENV_CI_BUILDS_DIR "${FAKE_HOME}/builds"
run_case accept CUSTOM_ENV_CI_BUILDS_DIR "${FAKE_HOME}/builds/project/1"
run_case reject CUSTOM_ENV_CI_BUILDS_DIR "${FAKE_HOME}/builds-evil"
run_case reject CUSTOM_ENV_CI_BUILDS_DIR "${FAKE_HOME}/buildsX/y"
run_case reject CUSTOM_ENV_CI_BUILDS_DIR "${FAKE_HOME}/builds/../../../etc"
run_case reject CUSTOM_ENV_CI_BUILDS_DIR "${FAKE_HOME}/builds/../.config/openshell"
run_case reject CUSTOM_ENV_CI_BUILDS_DIR "/etc/pki"
run_case reject CUSTOM_ENV_CI_BUILDS_DIR "${FAKE_HOME}/builds/escape"
run_case reject CUSTOM_ENV_CI_BUILDS_DIR "${FAKE_HOME}/builds/escape/pki"
run_case accept CUSTOM_ENV_CI_BUILDS_DIR "builds/relative"
run_case reject CUSTOM_ENV_CI_BUILDS_DIR "builds/../etc"
run_case reject CUSTOM_ENV_CI_BUILDS_DIR "${FAKE_HOME}/builds/a:b"
run_case reject CUSTOM_ENV_CI_BUILDS_DIR "${FAKE_HOME}/builds/a"$'\n'"b"

echo "== CACHE_DIR =="
run_case accept CUSTOM_ENV_CI_CACHE_DIR "${FAKE_HOME}/cache"
run_case reject CUSTOM_ENV_CI_CACHE_DIR "${FAKE_HOME}/cache-evil"
run_case reject CUSTOM_ENV_CI_CACHE_DIR "${FAKE_HOME}/cache/../../etc"

echo "== job identity =="
# A spoofed CUSTOM_ENV_CI_JOB_ID must be ignored: identity comes from the
# runner-written JOB_RESPONSE_FILE, so this still accepts under the real id.
run_case accept CUSTOM_ENV_CI_JOB_ID "999999"
# Missing, unreadable, or malformed response files must fail before podman.
JOB_RESPONSE_OVERRIDE="${FAKE_HOME}/does-not-exist.json" \
  run_case reject-identity CUSTOM_ENV_CI_BUILDS_DIR "${FAKE_HOME}/builds"
printf '{"id": "not-an-int"}\n' > "${FAKE_HOME}/bad-id.json"
JOB_RESPONSE_OVERRIDE="${FAKE_HOME}/bad-id.json" \
  run_case reject-identity CUSTOM_ENV_CI_BUILDS_DIR "${FAKE_HOME}/builds"
printf 'not json' > "${FAKE_HOME}/bad-json.json"
JOB_RESPONSE_OVERRIDE="${FAKE_HOME}/bad-json.json" \
  run_case reject-identity CUSTOM_ENV_CI_BUILDS_DIR "${FAKE_HOME}/builds"
JOB_RESPONSE_OVERRIDE="" \
  run_case reject-identity CUSTOM_ENV_CI_BUILDS_DIR "${FAKE_HOME}/builds"

echo "== podman secret store =="
# An unreadable secret store makes OpenShell sandbox creation fail (#9675).
# prepare.sh must fail as a runner system failure before pulling the image or
# starting a gateway. The probe runs inside the prune-lock section, after the
# prune and before the pull (prune -> probe -> pull), so a failed probe must
# also release the lock via the EXIT trap. Emptying secrets/secrets.json
# breaks every `podman secret` command; emptying
# secrets/filedriver/secretsdata.json breaks only `secret create`, while
# `secret ls` still exits 0. The probe must catch both.
# The broken shims log every call and delegate everything else to the shims
# above; SECRET_FAULT selects which secret commands fail:
#   index  - ls and create fail (secrets.json emptied)
#   data   - ls passes, create fails (secretsdata.json emptied)
#   rm     - ls and create pass, rm fails
#   stale  - a healthy store that keeps state: create fails while the probe
#            secret exists (a leftover from an earlier attempt of the job),
#            rm deletes it
PROBE_STATE="${FAKE_HOME}/probe-secret-exists"
BROKEN_DIR="${FAKE_HOME}/broken-shims"
CALL_LOG="${FAKE_HOME}/calls.log"
LOCK_LOG="${FAKE_HOME}/lock.log"
# Image ID the broken shim reports for `podman image inspect --format {{.Id}}`.
IMAGE_ID="$(printf 'e%.0s' $(seq 1 64))"
REAL_FLOCK=$(command -v flock)
mkdir -p "${BROKEN_DIR}"
# prune_unused_podman_storage only runs an executable podman-prune.sh; install
# a stub that records its call so the prune -> probe -> pull order is visible.
mkdir -p "${FAKE_HOME}/.local/lib/fullsend"
printf '#!/bin/sh\necho "prune" >> "%s"\nexit 0\n' "${CALL_LOG}" \
  > "${FAKE_HOME}/.local/lib/fullsend/podman-prune.sh"
chmod +x "${FAKE_HOME}/.local/lib/fullsend/podman-prune.sh"
# Record flock calls (acquire -x, release -u) in a separate log so the
# last-call check on CALL_LOG is unaffected, then run the real flock on the
# inherited lock fd.
printf '#!/bin/sh\necho "flock $*" >> "%s"\nexec "%s" "$@"\n' \
  "${LOCK_LOG}" "${REAL_FLOCK}" > "${BROKEN_DIR}/flock"
cat > "${BROKEN_DIR}/podman" <<PODMAN
#!/bin/sh
echo "podman \$*" >> "${CALL_LOG}"
# PULL_SLEEP: a pull that stalls for that many seconds. exec so the timeout
# in prepare.sh kills the sleep itself rather than orphaning it.
if [ "\$1" = pull ] && [ -n "\${PULL_SLEEP:-}" ]; then
  exec sleep "\${PULL_SLEEP}"
fi
# IMAGE_MISSING: the job image is not in local storage before the pull.
if [ "\$1 \$2" = "image exists" ] && [ -n "\${IMAGE_MISSING:-}" ]; then
  exit 1
fi
case "\$*" in
  "image inspect --format {{.Id}} -- "*) echo "${IMAGE_ID}"; exit 0 ;;
esac
if [ "\$1" = secret ]; then
  case "\${SECRET_FAULT}:\$2" in
    index:ls)
      echo "Error: unexpected end of JSON input" >&2; exit 125 ;;
    index:create)
      echo "Error: unexpected end of JSON input" >&2; exit 125 ;;
    data:create)
      echo "Error: creating secret \$3: unexpected end of JSON input" >&2; exit 125 ;;
    rm:rm)
      echo "Error: removing secret \$3: permission denied" >&2; exit 125 ;;
    stale:create)
      if [ -e "${PROBE_STATE}" ]; then
        echo "Error: creating secret \$3: secret name in use" >&2; exit 125
      fi
      : > "${PROBE_STATE}"; exit 0 ;;
    stale:rm)
      if [ ! -e "${PROBE_STATE}" ]; then
        echo "Error: no secret with name or id \$3: no such secret" >&2; exit 125
      fi
      rm -f "${PROBE_STATE}"; exit 0 ;;
  esac
fi
exec "${SHIM_DIR}/podman" "\$@"
PODMAN
cat > "${BROKEN_DIR}/openshell" <<OPENSHELL
#!/bin/sh
echo "openshell \$*" >> "${CALL_LOG}"
exec "${SHIM_DIR}/openshell" "\$@"
OPENSHELL
chmod +x "${BROKEN_DIR}/podman" "${BROKEN_DIR}/openshell" "${BROKEN_DIR}/flock"

# first_call_line <extended regex>: line number of the first matching call in
# CALL_LOG, or empty.
first_call_line() {
  grep -nE "$1" "${CALL_LOG}" | head -n 1 | cut -d: -f1
}

# run_secret_case <label> <fault> <expected rc> <expected message>
#   <last call prefix> [SYSTEM_FAILURE_EXIT_CODE value]
run_secret_case() {
  local label="$1" fault="$2" want_rc="$3" want_msg="$4" want_last="$5"
  local rc=0 output problem="" last
  local sys_env=(-u SYSTEM_FAILURE_EXIT_CODE)
  [ "$#" -ge 6 ] && sys_env=("SYSTEM_FAILURE_EXIT_CODE=$6")
  : > "${CALL_LOG}"
  : > "${LOCK_LOG}"
  output=$(
    cd "${FAKE_HOME}" && \
    PATH="${BROKEN_DIR}:${SHIM_DIR}:${PATH}" \
    HOME="${FAKE_HOME}" \
    JOB_RESPONSE_FILE="${JOB_RESPONSE}" \
    CUSTOM_ENV_CI_JOB_IMAGE="registry.example.com/img:latest" \
    SECRET_FAULT="${fault}" \
    env "${sys_env[@]}" bash "${PREPARE}" 2>&1
  ) || rc=$?
  last=$(tail -n 1 "${CALL_LOG}")

  if [ "${rc}" -ne "${want_rc}" ]; then
    problem="rc=${rc}, want ${want_rc}"
  elif ! printf '%s' "${output}" | grep -qF "ERROR: Podman secret store is unusable on this runner VM: ${want_msg}"; then
    problem="missing secret store error: $(printf '%s' "${output}" | tail -1)"
  elif grep -q '^podman pull' "${CALL_LOG}"; then
    problem="image was pulled"
  elif [ -z "$(first_call_line '^prune$')" ] ||
    [ "$(first_call_line '^prune$')" -ge "$(first_call_line '^podman secret create')" ]; then
    problem="probe did not run after the prune"
  elif tail -n +"$(first_call_line '^podman secret create')" "${CALL_LOG}" | grep -q '^openshell'; then
    # Leftover-gateway teardown runs before the lock; a gateway start would
    # come after the probe.
    problem="gateway was started after the failed probe"
  elif ! grep -q '^flock -x' "${LOCK_LOG}" ||
    [ "$(grep -c '^flock -u' "${LOCK_LOG}")" -lt 1 ]; then
    problem="prune lock was not acquired and released after the failed probe"
  elif [ "${last#"${want_last}"}" = "${last}" ]; then
    # Leftover reaping may run first; nothing (gateway start included)
    # may follow the failed probe call.
    problem="last call is '${last}', want '${want_last}'"
  fi

  if [ -z "${problem}" ]; then
    printf 'ok       %s\n' "${label}"
  else
    printf 'FAIL     %s: %s\n' "${label}" "${problem}"
    failures=$((failures + 1))
  fi
}

run_secret_case "secrets.json emptied -> SYSTEM_FAILURE_EXIT_CODE" \
  index 42 "Error: unexpected end of JSON input" "podman secret create" 42
run_secret_case "secrets.json emptied, SYSTEM_FAILURE_EXIT_CODE unset -> 1" \
  index 1 "Error: unexpected end of JSON input" "podman secret create"
# `secret ls` passes here; only the create probe catches the fault.
run_secret_case "secretsdata.json emptied (secret ls passes) -> SYSTEM_FAILURE_EXIT_CODE" \
  data 42 "Error: creating secret fullsend-secret-probe-1: unexpected end of JSON input" \
  "podman secret create" 42
run_secret_case "secret rm fails after create -> SYSTEM_FAILURE_EXIT_CODE" \
  rm 42 "Error: removing secret fullsend-secret-probe-1: permission denied" \
  "podman secret rm" 42

# A probe secret left by an earlier attempt of the same job (create succeeded,
# rm failed or prepare was killed in between) must not make a healthy store
# look broken: prepare.sh removes the leftover before creating the probe.
: > "${PROBE_STATE}"
: > "${CALL_LOG}"
stale_rc=0
stale_output=$(
  cd "${FAKE_HOME}" && \
  PATH="${BROKEN_DIR}:${SHIM_DIR}:${PATH}" \
  HOME="${FAKE_HOME}" \
  JOB_RESPONSE_FILE="${JOB_RESPONSE}" \
  CUSTOM_ENV_CI_JOB_IMAGE="registry.example.com/img:latest" \
  SECRET_FAULT=stale \
  bash "${PREPARE}" 2>&1
) || stale_rc=$?
if [ "${stale_rc}" -ne 0 ]; then
  printf 'FAIL     leftover probe secret, healthy store: rc=%s: %s\n' \
    "${stale_rc}" "$(printf '%s' "${stale_output}" | tail -1)"
  failures=$((failures + 1))
elif printf '%s' "${stale_output}" | grep -qF "Podman secret store is unusable"; then
  printf 'FAIL     leftover probe secret, healthy store: reported unusable\n'
  failures=$((failures + 1))
elif [ -e "${PROBE_STATE}" ]; then
  printf 'FAIL     leftover probe secret, healthy store: probe secret not removed\n'
  failures=$((failures + 1))
else
  printf 'ok       leftover probe secret, healthy store -> prepare passes\n'
fi

# On a healthy store the probe sits between the prune and the pull.
prune_line=$(first_call_line '^prune$')
probe_line=$(first_call_line '^podman secret create')
pull_line=$(first_call_line '^podman pull')
if [ -n "${prune_line}" ] && [ -n "${probe_line}" ] && [ -n "${pull_line}" ] &&
  [ "${prune_line}" -lt "${probe_line}" ] && [ "${probe_line}" -lt "${pull_line}" ]; then
  printf 'ok       call order is prune -> secret probe -> pull\n'
else
  printf 'FAIL     call order: prune=%s probe=%s pull=%s, want prune < probe < pull\n' \
    "${prune_line:-none}" "${probe_line:-none}" "${pull_line:-none}"
  failures=$((failures + 1))
fi

echo "== podman create mounts =="
# The builds and cache trees are labelled once by setup.sh (#10225): :z on
# these mounts would relabel the whole tree on every start. The container
# runs at level s0 so files it writes stay readable by the next job.
real_home=$(realpath -m -- "${FAKE_HOME}")
create_call=" $(grep '^podman create ' "${CALL_LOG}" | head -n 1) "
create_problem=""
for root in builds cache; do
  mount="-v ${real_home}/${root}:${real_home}/${root}"
  if [[ "${create_call}" != *" ${mount} "* ]]; then
    create_problem="${create_problem} no unlabelled ${root} mount;"
  fi
  if [[ "${create_call}" == *" ${mount}:"* ]]; then
    create_problem="${create_problem} ${root} mount has options;"
  fi
done
if [[ "${create_call}" != *" --security-opt=label=level:s0 "* ]]; then
  create_problem="${create_problem} no --security-opt=label=level:s0;"
fi
if [ -z "${create_problem}" ]; then
  printf 'ok       builds/cache mounted without :z, container at level s0\n'
else
  printf 'FAIL     podman create:%s call: %s\n' "${create_problem}" "${create_call}"
  failures=$((failures + 1))
fi
# The credentials mount is not covered by the one-time labelling: it keeps :z.
# The test home has no openshell config, so check the source.
if grep -qF ':/root/.config/openshell:ro,z"' "${PREPARE}"; then
  printf 'ok       credentials mount keeps :ro,z\n'
else
  printf 'FAIL     credentials mount no longer ends in :ro,z in prepare.sh\n'
  failures=$((failures + 1))
fi

echo "== image pull timeout =="
# A stalled pull must not hold the VM's only job slot until the job times out
# (#10202): prepare.sh fails as a runner system failure with a retry message,
# before starting a gateway or creating the job container.
: > "${CALL_LOG}"
: > "${LOCK_LOG}"
pull_rc=0
pull_output=$(
  cd "${FAKE_HOME}" && \
  PATH="${BROKEN_DIR}:${SHIM_DIR}:${PATH}" \
  HOME="${FAKE_HOME}" \
  JOB_RESPONSE_FILE="${JOB_RESPONSE}" \
  CUSTOM_ENV_CI_JOB_IMAGE="registry.example.com/img:latest" \
  FULLSEND_PODMAN_PULL_TIMEOUT_SECONDS=1 \
  PULL_SLEEP=30 \
  SYSTEM_FAILURE_EXIT_CODE=42 \
  bash "${PREPARE}" 2>&1
) || pull_rc=$?
if [ "${pull_rc}" -ne 42 ]; then
  printf 'FAIL     stalled pull: rc=%s, want 42: %s\n' "${pull_rc}" \
    "$(printf '%s' "${pull_output}" | tail -1)"
  failures=$((failures + 1))
elif ! printf '%s' "${pull_output}" | grep -qF "ERROR: image pull did not finish in 1 seconds (FULLSEND_PODMAN_PULL_TIMEOUT_SECONDS); retry the job"; then
  printf 'FAIL     stalled pull: missing retry message: %s\n' \
    "$(printf '%s' "${pull_output}" | tail -1)"
  failures=$((failures + 1))
elif grep -q '^podman create' "${CALL_LOG}" ||
  tail -n +"$(first_call_line '^podman pull')" "${CALL_LOG}" | grep -q '^openshell'; then
  printf 'FAIL     stalled pull: prepare continued after the timeout\n'
  failures=$((failures + 1))
elif [ "$(grep -c '^flock -u' "${LOCK_LOG}")" -lt 1 ]; then
  printf 'FAIL     stalled pull: prune lock was not released\n'
  failures=$((failures + 1))
else
  printf 'ok       stalled pull -> SYSTEM_FAILURE_EXIT_CODE with a retry message\n'
fi
# The timed-out pull is the case the timings exist for (#10220): the job log
# still gets the prepare timing line, with the pull's duration and no later
# phases.
if printf '%s\n' "${pull_output}" | grep -Eq '^fullsend-executor-timing-prepare prune=[0-9]+\.[0-9] pull=[0-9]+\.[0-9] provenance=- gateway=- start=- image=registry\.example\.com/img:latest cached=yes$'; then
  printf 'ok       stalled pull -> job log has the pull duration\n'
else
  printf 'FAIL     stalled pull: no prepare timing line with the pull duration: %s\n' \
    "$(printf '%s\n' "${pull_output}" | grep fullsend-executor-timing || echo none)"
  failures=$((failures + 1))
fi

echo "== last use of the job image =="
# After a verified pull, prepare.sh records the job image's last use so
# podman-prune.sh keeps it for the next job (#10202). Only images in
# Fullsend's runner repository are recorded.
LAST_USED_DIR="${FAKE_HOME}/.local/state/fullsend-gitlab-runner/image-last-used"
run_marker_case() {
  local label="$1" image="$2" want="$3" rc=0 output got
  rm -rf "${LAST_USED_DIR:?}"
  output=$(
    cd "${FAKE_HOME}" && \
    PATH="${BROKEN_DIR}:${SHIM_DIR}:${PATH}" \
    HOME="${FAKE_HOME}" \
    JOB_RESPONSE_FILE="${JOB_RESPONSE}" \
    CUSTOM_ENV_CI_JOB_IMAGE="${image}" \
    bash "${PREPARE}" 2>&1
  ) || rc=$?
  got=absent
  [ -f "${LAST_USED_DIR}/${IMAGE_ID}" ] && got=present
  if [ "${rc}" -ne 0 ]; then
    printf 'FAIL     %s: rc=%s: %s\n' "${label}" "${rc}" "$(printf '%s' "${output}" | tail -1)"
    failures=$((failures + 1))
  elif [ "${got}" != "${want}" ]; then
    printf 'FAIL     %s: marker %s, want %s\n' "${label}" "${got}" "${want}"
    failures=$((failures + 1))
  else
    printf 'ok       %s\n' "${label}"
  fi
}
run_marker_case "official runner image -> last-use marker written" \
  "ghcr.io/fullsend-ai/fullsend-runner:dev" present
run_marker_case "other image -> no last-use marker" \
  "registry.example.com/img:latest" absent

echo "== executor version marker (#10211) =="
# prepare.sh logs the fullsend-version marker setup.sh writes beside it before
# any validation, so even a job rejected for a missing image shows it.
VERSION_DIR="${FAKE_HOME}/versioned-executor"
mkdir -p "${VERSION_DIR}"
cp "${PREPARE}" "${VERSION_DIR}/prepare.sh"
# check_version_log <label> <expected line>
check_version_log() {
  local output
  output=$(cd "${FAKE_HOME}" && env -u CUSTOM_ENV_CI_JOB_IMAGE bash "${VERSION_DIR}/prepare.sh" 2>&1)
  if [ "$(printf '%s\n' "${output}" | head -n 1)" = "$2" ]; then
    printf 'ok       %s\n' "$1"
  else
    printf 'FAIL     %s: got %s\n' "$1" "$(printf '%s' "${output}" | head -n 1)"
    failures=$((failures + 1))
  fi
}
check_version_log "missing marker logs unknown" "fullsend executor version: unknown"
printf '%s\n' "${REV}" > "${VERSION_DIR}/fullsend-version"
check_version_log "recorded commit is logged" "fullsend executor version: ${REV}"
printf 'not a commit; rm -rf /\n' > "${VERSION_DIR}/fullsend-version"
check_version_log "a malformed marker logs unknown" "fullsend executor version: unknown"

echo "== executor phase timings (#10220) =="
# prepare.sh saves per-phase durations in a per-job file and prints them to
# the job log; cleanup.sh prints one summary line with its own duration added,
# writes the same line to the journal through logger, and removes the file.
CLEANUP="${SCRIPT_DIR}/cleanup.sh"
TIMING_FILE="${FAKE_HOME}/.local/state/gitlab-runner/timing-1"
LOGGER_LOG="${FAKE_HOME}/logger.log"
# LOGGER_FAIL: the journal write fails.
cat > "${BROKEN_DIR}/logger" <<LOGGER
#!/bin/sh
[ -z "\${LOGGER_FAIL:-}" ] || exit 1
echo "\$*" >> "${LOGGER_LOG}"
LOGGER
chmod +x "${BROKEN_DIR}/logger"
N='[0-9]+\.[0-9]'

# timing_case <label> <IMAGE_MISSING value> <expected cached>
timing_case() {
  local label="$1" missing="$2" want_cached="$3" rc=0 prep_out clean_out problem=""
  local image="registry.example.com/img:latest" want
  : > "${LOGGER_LOG}"
  prep_out=$(
    cd "${FAKE_HOME}" && \
    PATH="${BROKEN_DIR}:${SHIM_DIR}:${PATH}" \
    HOME="${FAKE_HOME}" \
    JOB_RESPONSE_FILE="${JOB_RESPONSE}" \
    CUSTOM_ENV_CI_JOB_IMAGE="${image}" \
    IMAGE_MISSING="${missing}" \
    bash "${PREPARE}" 2>&1
  ) || rc=$?
  clean_out=$(
    cd "${FAKE_HOME}" && \
    PATH="${BROKEN_DIR}:${SHIM_DIR}:${PATH}" \
    HOME="${FAKE_HOME}" \
    JOB_RESPONSE_FILE="${JOB_RESPONSE}" \
    CUSTOM_ENV_CI_JOB_IMAGE="${image}" \
    bash "${CLEANUP}" 2>&1
  ) || rc=$((rc + $?))
  want="^fullsend-executor-timing job=1 prune=${N} pull=${N} provenance=${N} gateway=${N} start=${N} cleanup=${N} image=registry\.example\.com/img:latest cached=${want_cached}\$"
  if [ "${rc}" -ne 0 ]; then
    problem="prepare/cleanup failed: $(printf '%s' "${prep_out}${clean_out}" | tail -1)"
  elif [ "$(printf '%s\n' "${prep_out}" | grep -cE "^fullsend-executor-timing-prepare prune=${N} pull=${N} provenance=${N} gateway=${N} start=${N} image=registry\.example\.com/img:latest cached=${want_cached}\$")" -ne 1 ]; then
    problem="job log has no prepare timing line: $(printf '%s\n' "${prep_out}" | grep fullsend-executor-timing || echo none)"
  elif [ "$(printf '%s\n' "${clean_out}" | grep -c '^fullsend-executor-timing ')" -ne 1 ] ||
    ! printf '%s\n' "${clean_out}" | grep -Eq "${want}"; then
    problem="summary line: $(printf '%s\n' "${clean_out}" | grep fullsend-executor-timing || echo none)"
  elif [ "$(cat "${LOGGER_LOG}")" != "-t fullsend-executor-timing -- $(printf '%s\n' "${clean_out}" | grep '^fullsend-executor-timing ')" ]; then
    problem="logger got '$(cat "${LOGGER_LOG}")'"
  elif [ -e "${TIMING_FILE}" ]; then
    problem="timing file ${TIMING_FILE} was not removed"
  fi
  if [ -z "${problem}" ]; then
    printf 'ok       %s\n' "${label}"
  else
    printf 'FAIL     %s: %s\n' "${label}" "${problem}"
    failures=$((failures + 1))
  fi
}
timing_case "image in local storage -> one summary line, cached=yes" "" yes
timing_case "image not in local storage -> cached=no" 1 no

# Without saved prepare timings and with a failing journal write, cleanup
# still succeeds and prints the line, with `-` for the unknown phases. The
# job-controlled image reference cannot split the line.
rm -f "${TIMING_FILE}"
: > "${LOGGER_LOG}"
clean_rc=0
clean_out=$(
  cd "${FAKE_HOME}" && \
  PATH="${BROKEN_DIR}:${SHIM_DIR}:${PATH}" \
  HOME="${FAKE_HOME}" \
  JOB_RESPONSE_FILE="${JOB_RESPONSE}" \
  CUSTOM_ENV_CI_JOB_IMAGE='img:1 cached=yes$(x)' \
  LOGGER_FAIL=1 \
  bash "${CLEANUP}" 2>&1
) || clean_rc=$?
if [ "${clean_rc}" -ne 0 ]; then
  printf 'FAIL     no prepare timings, logger fails: cleanup exited %s\n' "${clean_rc}"
  failures=$((failures + 1))
elif ! printf '%s\n' "${clean_out}" | grep -Eq "^fullsend-executor-timing job=1 prune=- pull=- provenance=- gateway=- start=- cleanup=${N} image=img:1_cached_yes__x_ cached=-\$"; then
  printf 'FAIL     no prepare timings, logger fails: summary line: %s\n' \
    "$(printf '%s\n' "${clean_out}" | grep fullsend-executor-timing || echo none)"
  failures=$((failures + 1))
else
  printf 'ok       no prepare timings, logger fails -> cleanup exits 0 with the line\n'
fi

if [ "${failures}" -ne 0 ]; then
  echo "${failures} case(s) failed" >&2
  exit 1
fi
echo "all cases passed"
