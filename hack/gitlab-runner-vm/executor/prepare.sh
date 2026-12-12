#!/usr/bin/env bash
# GitLab Runner custom executor — prepare stage.
# Pulls the job image and creates a container for the build.
# Idempotent: safe to re-run (reaps leftovers from a killed prior job)
# and must stay that way.
set -euo pipefail

# Log the fullsend commit setup.sh installed these executor scripts from, so
# a VM running stale scripts is visible in the job log (#10211). First, so
# even a job that fails validation below shows it.
EXECUTOR_VERSION=$(head -n 1 "$(dirname "${BASH_SOURCE[0]}")/fullsend-version" 2>/dev/null) \
  || EXECUTOR_VERSION=""
if ! [[ "${EXECUTOR_VERSION}" =~ ^([0-9a-f]{7,40}(-dirty)?|unknown)$ ]]; then
  EXECUTOR_VERSION="unknown"
fi
echo "fullsend executor version: ${EXECUTOR_VERSION}"

IMAGE="${CUSTOM_ENV_CI_JOB_IMAGE:-}"
if [ -z "${IMAGE}" ]; then
  echo "ERROR: CUSTOM_ENV_CI_JOB_IMAGE is not set — job must specify an image"
  exit 1
fi
if [[ "${IMAGE}" == -* ]]; then
  echo "ERROR: CUSTOM_ENV_CI_JOB_IMAGE must not start with a dash (got: ${IMAGE})"
  exit 1
fi

# shellcheck source=job_id.sh
source "$(dirname "${BASH_SOURCE[0]}")/job_id.sh"
JOB_ID=$(resolve_job_id) || {
  echo "ERROR: could not read job id from JOB_RESPONSE_FILE" >&2
  exit 1
}
CONTAINER_NAME="runner-${JOB_ID}"

# CUSTOM_ENV_* values come from the job's own CI/CD variables, so they are
# job-controlled and must be treated as untrusted. Resolve each path before
# comparing: a plain prefix test accepts "${HOME}/builds-evil" and lets
# "${HOME}/builds/../.config/openshell" escape the intended root, and the
# resolved path is what podman bind-mounts.
# Roots are derived from ${HOME} so the executor works on any cloud image
# whose default user is not "fedora".
BUILDS_ROOT="${HOME}/builds"
CACHE_ROOT="${HOME}/cache"

require_under_root() {
  local name="$1" root="$2" value="$3" resolved resolved_root
  # Resolve both sides: comparing a resolved value against an unresolved root
  # rejects legitimate paths whenever ${HOME} itself traverses a symlink.
  resolved_root=$(realpath -m -- "${root}") || {
    echo "ERROR: ${name} root could not be resolved (${root})" >&2
    exit 1
  }
  resolved=$(realpath -m -- "${value}") || {
    echo "ERROR: ${name} could not be resolved (got: ${value})" >&2
    exit 1
  }
  if [[ "${resolved}" != "${resolved_root}" && "${resolved}" != "${resolved_root}"/* ]]; then
    echo "ERROR: ${name} must be under ${resolved_root} (got: ${value} -> ${resolved})" >&2
    exit 1
  fi
  # ':' and ',' are field separators in podman's -v spec; a path containing
  # them would produce an opaque volume-parse error after the image pull.
  if [[ "${resolved}" == *[:,]* || "${resolved}" == *[[:cntrl:]]* ]]; then
    echo "ERROR: ${name} must not contain ':' ',' or control characters (got: ${resolved})" >&2
    exit 1
  fi
  printf '%s' "${resolved}"
}

BUILDS_DIR=$(require_under_root BUILDS_DIR "${BUILDS_ROOT}" \
  "${CUSTOM_ENV_CI_BUILDS_DIR:-${BUILDS_ROOT}}")
CACHE_DIR=$(require_under_root CACHE_DIR "${CACHE_ROOT}" \
  "${CUSTOM_ENV_CI_CACHE_DIR:-${CACHE_ROOT}}")
STATE_DIR="${HOME}/.local/state/gitlab-runner"
mkdir -p "${STATE_DIR}"
STATE_FILE="${STATE_DIR}/container-${JOB_ID}"
# Per-phase timings, read back by cleanup.sh for the job's summary line
# (#10220). Truncated so a re-run of this stage starts the record over.
TIMING_FILE="${STATE_DIR}/timing-${JOB_ID}"
: 2>/dev/null > "${TIMING_FILE}" || true

# Reap leftovers from a killed prior job before prune/pull: an OpenShell
# sandbox cannot pin image layers, and a leftover runner-* container stuck
# non-exited would otherwise pin podman-prune.sh's in-flight check forever
# (#7663). The job image pull below is still required before
# ensure_job_openshell_gateway, which reads the job's OpenShell pin from it.
# shellcheck source=gateway.sh
source "$(dirname "${BASH_SOURCE[0]}")/gateway.sh"
reap_orphaned_openshell
reap_orphaned_runner_containers "${CONTAINER_NAME}"

mkdir -p "${BUILDS_DIR}" "${CACHE_DIR}"

# Job ids are unique per runner, so a container of this name can only be a
# stopped leftover from an earlier failed stage. Use plain `podman rm` (no -f):
# it refuses a running container atomically, with no inspect/rm window.
# Drop it before prune so it cannot pin layers the upcoming pull needs space
# for, and so prune's in-flight check does not skip on this leftover.
if podman container exists "${CONTAINER_NAME}" 2>/dev/null; then
  if ! rm_err=$(podman rm "${CONTAINER_NAME}" 2>&1); then
    if podman inspect --format '{{.State.Running}}' "${CONTAINER_NAME}" 2>/dev/null | grep -q true; then
      echo "ERROR: container ${CONTAINER_NAME} exists and is running — refusing to reuse it" >&2
    else
      echo "ERROR: could not remove stale container ${CONTAINER_NAME}: ${rm_err}" >&2
    fi
    exit 1
  fi
fi

# Serialize against the hourly podman-prune.sh timer from here through the
# container actually starting: job_in_flight() in podman-prune.sh has
# nothing to match on during this window (the old leftovers were just
# reaped above and runner-${JOB_ID} does not exist until podman create
# below), so a concurrent timer tick could otherwise prune a layer this
# pull is still writing or rmi the job's own image right after it lands
# (review on #7669). acquire_podman_prune_lock's fd-backed lock is released
# by the kernel even if this script dies mid-window, so no separate
# cleanup.sh unlock is needed on failure paths.
acquire_podman_prune_lock

# GitLab prints cleanup.sh's output only to the runner's own log, so also put
# this stage's phase timings in the job log, on success and on failure alike
# (#10220). Never fails: it runs from the EXIT trap under set -e.
print_prepare_timing() {
  echo "${FULLSEND_TIMING_TAG}-prepare $(fullsend_timing_summary "${TIMING_FILE}" "${IMAGE}")" || true
}
trap 'release_podman_prune_lock; print_prepare_timing' EXIT

# Reclaim unused images so this pull has disk headroom (#7663). Protect this
# job's own image: the keep-file only lists the provision-time warm cache,
# and `podman images` lists newest-first, so a cached copy of ${IMAGE} could
# otherwise be the first rmi target right before the pull below needs it.
phase_start=$(fullsend_timing_now)
prune_unused_podman_storage "${IMAGE}"
fullsend_timing_record "${TIMING_FILE}" prune "${phase_start}"

# OpenShell creates a Podman secret for every sandbox. If Podman's secret
# store is unreadable — e.g. secrets/secrets.json or
# secrets/filedriver/secretsdata.json under the storage root truncated to
# zero bytes — every sandbox creation fails with "unexpected end of JSON
# input", while jobs that never create a sandbox still pass (#9675). A
# truncated secretsdata.json does not break `podman secret ls`, so probe with
# a throwaway secret create and rm, the same write OpenShell does per
# sandbox. Fail prepare as a runner system failure so GitLab reports a runner
# fault instead of a script failure (a job with `retry: when:
# runner_system_failure` can then land on another VM), and do it before the
# image pull. Run it inside the prune-lock section, after the prune and before
# the pull: the EXIT trap above releases the lock if the probe fails.
# The probe name is fixed per job, so a probe left by an earlier attempt of
# this job (create succeeded, rm failed or prepare was killed in between)
# would make this create fail on a healthy store. Remove any leftover first;
# a failure here is ignored because the create below reports a real fault.
# SYSTEM_FAILURE_EXIT_CODE is set by GitLab Runner; fall back to 1.
secret_probe="fullsend-secret-probe-${JOB_ID}"
timeout --kill-after=5 30 podman secret rm "${secret_probe}" >/dev/null 2>&1 || true
if ! secret_err=$(timeout --kill-after=5 30 podman secret create "${secret_probe}" - <<<x 2>&1 >/dev/null) ||
  ! secret_err=$(timeout --kill-after=5 30 podman secret rm "${secret_probe}" 2>&1 >/dev/null); then
  echo "ERROR: Podman secret store is unusable on this runner VM: ${secret_err:-podman secret create/rm probe failed}" >&2
  echo "ERROR: OpenShell cannot create sandboxes until it is repaired; see" \
    "\"Repairing the Podman secret store\" in hack/gitlab-runner-vm/README.md" >&2
  exit "${SYSTEM_FAILURE_EXIT_CODE:-1}"
fi

# Bound the pull: on a slow registry path an unbounded pull holds this VM's
# only job slot until the job itself times out (#10202). A timed-out pull is
# a runner fault, so fail as a system failure (a job with `retry: when:
# runner_system_failure` can then land on another VM). 0 disables the bound;
# a non-numeric value falls back to the default.
PULL_TIMEOUT_SECONDS="${FULLSEND_PODMAN_PULL_TIMEOUT_SECONDS:-900}"
if ! [[ "${PULL_TIMEOUT_SECONDS}" =~ ^[0-9]+$ ]]; then
  echo "WARN: FULLSEND_PODMAN_PULL_TIMEOUT_SECONDS is not a number (${PULL_TIMEOUT_SECONDS}); using 900" >&2
  PULL_TIMEOUT_SECONDS=900
fi
PULL_TIMEOUT_SECONDS=$((10#${PULL_TIMEOUT_SECONDS}))
# cached=yes: the image was already in local storage before the pull (a
# moved tag can still fetch new layers).
if podman image exists -- "${IMAGE}" >/dev/null 2>&1; then
  echo "cached=yes" 2>/dev/null >> "${TIMING_FILE}" || true
else
  echo "cached=no" 2>/dev/null >> "${TIMING_FILE}" || true
fi
echo "Pulling image: ${IMAGE}"
pull_rc=0
phase_start=$(fullsend_timing_now)
timeout --kill-after=30 "${PULL_TIMEOUT_SECONDS}" podman pull -- "${IMAGE}" || pull_rc=$?
# Recorded before the result is checked: a slow or timed-out pull is the
# case the timing exists for.
fullsend_timing_record "${TIMING_FILE}" pull "${phase_start}"
if [ "${pull_rc}" -eq 124 ] || [ "${pull_rc}" -eq 137 ]; then
  echo "ERROR: image pull did not finish in ${PULL_TIMEOUT_SECONDS} seconds (FULLSEND_PODMAN_PULL_TIMEOUT_SECONDS); retry the job" >&2
  exit "${SYSTEM_FAILURE_EXIT_CODE:-1}"
elif [ "${pull_rc}" -ne 0 ]; then
  exit "${pull_rc}"
fi

# ensure_job_openshell_gateway sets OPENSHELL_PROVENANCE_VERIFIED_AT once the
# image's provenance checks pass; time before it as provenance and after it
# as gateway. A failed check times the whole call as provenance.
phase_start=$(fullsend_timing_now)
OPENSHELL_PROVENANCE_VERIFIED_AT=""
gateway_rc=0
ensure_job_openshell_gateway "${IMAGE}" || gateway_rc=$?
if [ -n "${OPENSHELL_PROVENANCE_VERIFIED_AT}" ]; then
  fullsend_timing_record "${TIMING_FILE}" provenance "${phase_start}" "${OPENSHELL_PROVENANCE_VERIFIED_AT}"
  fullsend_timing_record "${TIMING_FILE}" gateway "${OPENSHELL_PROVENANCE_VERIFIED_AT}"
else
  fullsend_timing_record "${TIMING_FILE}" provenance "${phase_start}"
fi
if [ "${gateway_rc}" -ne 0 ]; then
  echo "ERROR: failed to start a per-job OpenShell gateway" >&2
  exit 1
fi

# The image passed the provenance check above: record its use so
# podman-prune.sh keeps it for the next job (#10202).
record_image_last_used "${IMAGE}"

# --network=host is required so the container can reach the OpenShell gateway.
# The host CA trust bundle is injected into containers via the OCI createRuntime
# hook (install_ca_hook in setup.sh). Gateway mTLS credentials are mounted
# read-only from the runner user's OpenShell config.
OPENSHELL_CONFIG="${HOME}/.config/openshell"

OPENSHELL_MOUNT=()
if [ -d "${OPENSHELL_CONFIG}" ]; then
  OPENSHELL_STAGING="${STATE_DIR}/openshell-${JOB_ID}"
  stage_openshell_config "${OPENSHELL_CONFIG}" "${OPENSHELL_STAGING}" || {
    echo "ERROR: could not stage ${OPENSHELL_CONFIG} for the job container (openshell-gateway.service: $(openshell_gateway_state))" >&2
    exit 1
  }
  OPENSHELL_MOUNT=(-v "${OPENSHELL_STAGING}:/root/.config/openshell:ro,z")
fi

# Bind-mount the host's gitlab-runner binary into the container so that
# artifact upload/download and cache stages work with the custom executor.
# Without this, GitLab Runner's generated upload_artifacts_on_success script
# checks for `gitlab-runner --version` inside the container, fails to find it,
# and silently disables artifact upload — breaking downstream jobs that depend
# on artifacts.
GITLAB_RUNNER_MOUNT=()
if [ -x /usr/local/bin/gitlab-runner ]; then
  GITLAB_RUNNER_MOUNT=(-v /usr/local/bin/gitlab-runner:/usr/local/bin/gitlab-runner:ro)
fi

# The builds and cache trees are mounted without :z. On every container start,
# :z made podman walk and relabel the whole tree, about 2.2 s per job on a
# tree of about 188k files (#10225). Instead, label_job_dirs in setup.sh labels
# both roots container_file_t:s0 once at provisioning, and new entries inherit
# that label. label=level:s0 runs the container at the same level as that
# shared label. Under the default per-container MCS level, files a job
# creates would carry that job's categories, and the next job could not read
# them.
echo "Creating container: ${CONTAINER_NAME}"
phase_start=$(fullsend_timing_now)
# Record the name before creating it: if prepare.sh dies between create and
# the write, cleanup.sh has no way to find the container and it leaks.
echo "${CONTAINER_NAME}" > "${STATE_FILE}"
podman create \
  --name "${CONTAINER_NAME}" \
  --network=host \
  --pids-limit 4096 \
  --cap-drop=ALL \
  --security-opt=no-new-privileges \
  --security-opt=label=level:s0 \
  --env XDG_CACHE_HOME=/tmp/cache \
  --entrypoint "" \
  -v "${BUILDS_DIR}:${BUILDS_DIR}" \
  -v "${CACHE_DIR}:${CACHE_DIR}" \
  "${OPENSHELL_MOUNT[@]}" \
  "${GITLAB_RUNNER_MOUNT[@]}" \
  -- "${IMAGE}" \
  sleep infinity

podman start "${CONTAINER_NAME}"
fullsend_timing_record "${TIMING_FILE}" start "${phase_start}"

# The job container is up: release the prune lock so the hourly timer (or a
# concurrent cleanup.sh) can run again. The EXIT trap makes this a no-op
# safety net if anything above returned early instead.
release_podman_prune_lock

# Host CA trust is injected into all containers by the OCI createRuntime hook
# installed by setup.sh (install_ca_hook). No per-container CA injection needed.

echo "Container ${CONTAINER_NAME} started"
