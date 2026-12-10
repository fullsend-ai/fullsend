#!/usr/bin/env bash
# GitLab Runner custom executor — prepare stage.
# Pulls the job image and creates a container for the build.
# Idempotent: safe to re-run (reaps leftovers from a killed prior job)
# and must stay that way.
set -euo pipefail

IMAGE="${CUSTOM_ENV_CI_JOB_IMAGE:-}"
if [ -z "${IMAGE}" ]; then
  echo "ERROR: CUSTOM_ENV_CI_JOB_IMAGE is not set — job must specify an image"
  exit 1
fi
if [[ "${IMAGE}" == -* ]]; then
  echo "ERROR: CUSTOM_ENV_CI_JOB_IMAGE must not start with a dash (got: ${IMAGE})"
  exit 1
fi

# Job class (#10201). The scaffold's control-plane jobs (poll and webhook
# dispatcher) set FULLSEND_RUNNER_JOB_CLASS=control in their CI template,
# which this stage sees as CUSTOM_ENV_FULLSEND_RUNNER_JOB_CLASS. Those jobs
# only call forge APIs and never create a sandbox, so they skip the image
# prune, the Podman secret probe, the per-job OpenShell gateway (with its
# image provenance checks) and the gateway credential mount. They still get
# the leftover reap, the prune lock, the pull, a job container, and the
# record of the image's last use that podman-prune.sh's retention relies on.
# This is NOT a security boundary. Like every CUSTOM_ENV_* value it is
# job-controlled, so any job can claim either class. It only spares
# control jobs routed here by misconfiguration the sandbox setup cost; a
# job that claims "control" only withholds the sandbox from itself. Any
# other value, or none, keeps the full agent path (fail closed to the
# pre-#10201 behavior).
JOB_CLASS=agent
case "${CUSTOM_ENV_FULLSEND_RUNNER_JOB_CLASS:-}" in
  control)
    JOB_CLASS=control
    echo "WARN: control-plane job (FULLSEND_RUNNER_JOB_CLASS=control) on a sandbox runner VM;" \
      "skipping OpenShell gateway setup. Route control jobs to a runner without sandbox" \
      "capacity with gitlab.control_runner_tags; see \"Control-plane jobs\" in" \
      "hack/gitlab-runner-vm/README.md" >&2
    ;;
  ""|agent) ;;
  *)
    echo "WARN: unknown FULLSEND_RUNNER_JOB_CLASS value; treating the job as an agent job" >&2
    ;;
esac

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
# resolved path is what podman bind-mounts (and relabels, via :z).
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
trap release_podman_prune_lock EXIT

if [ "${JOB_CLASS}" = agent ]; then
  # Reclaim unused images so this pull has disk headroom (#7663). Protect
  # this job's own image: the keep-file only lists the provision-time warm
  # cache, and `podman images` lists newest-first, so a cached copy of
  # ${IMAGE} could otherwise be the first rmi target right before the pull
  # below needs it. Control jobs skip this; cleanup.sh skips it for them too
  # (it keeps the runner image cached), and the hourly timer and agent jobs
  # still prune.
  prune_unused_podman_storage "${IMAGE}"

  # OpenShell creates a Podman secret for every sandbox. If Podman's secret
  # store is unreadable — e.g. secrets/secrets.json or
  # secrets/filedriver/secretsdata.json under the storage root truncated to
  # zero bytes — every sandbox creation fails with "unexpected end of JSON
  # input", while jobs that never create a sandbox still pass (#9675). A
  # truncated secretsdata.json does not break `podman secret ls`, so probe
  # with a throwaway secret create and rm, the same write OpenShell does per
  # sandbox. Fail prepare as a runner system failure so GitLab reports a
  # runner fault instead of a script failure (a job with `retry: when:
  # runner_system_failure` can then land on another VM), and do it before
  # the image pull. Run it inside the prune-lock section, after the prune
  # and before the pull: the EXIT trap above releases the lock if the probe
  # fails.
  # The probe name is fixed per job, so a probe left by an earlier attempt
  # of this job (create succeeded, rm failed or prepare was killed in
  # between) would make this create fail on a healthy store. Remove any
  # leftover first; a failure here is ignored because the create below
  # reports a real fault.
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
echo "Pulling image: ${IMAGE}"
pull_rc=0
timeout --kill-after=30 "${PULL_TIMEOUT_SECONDS}" podman pull -- "${IMAGE}" || pull_rc=$?
if [ "${pull_rc}" -eq 124 ] || [ "${pull_rc}" -eq 137 ]; then
  echo "ERROR: image pull did not finish in ${PULL_TIMEOUT_SECONDS} seconds (FULLSEND_PODMAN_PULL_TIMEOUT_SECONDS); retry the job" >&2
  exit "${SYSTEM_FAILURE_EXIT_CODE:-1}"
elif [ "${pull_rc}" -ne 0 ]; then
  exit "${pull_rc}"
fi

if [ "${JOB_CLASS}" = agent ]; then
  ensure_job_openshell_gateway "${IMAGE}" || {
    echo "ERROR: failed to start a per-job OpenShell gateway" >&2
    exit 1
  }
fi

# Record the image's use so podman-prune.sh keeps it for the next job
# (#10202). Every job class records it: agent jobs after the provenance check
# in ensure_job_openshell_gateway above, control jobs (which skip the gateway)
# straight after the pull. Poll and dispatcher jobs are the most frequent jobs
# on a hub VM, so an unrecorded image would be pruned and pulled on every poll.
record_image_last_used "${IMAGE}"

# --network=host is required so the container can reach the OpenShell gateway.
# The host CA trust bundle is injected into containers via the OCI createRuntime
# hook (install_ca_hook in setup.sh). Gateway mTLS credentials are mounted
# read-only from the runner user's OpenShell config, for agent jobs only:
# control jobs get no gateway and do not need them.
OPENSHELL_CONFIG="${HOME}/.config/openshell"

OPENSHELL_MOUNT=()
if [ "${JOB_CLASS}" = agent ] && [ -d "${OPENSHELL_CONFIG}" ]; then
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

echo "Creating container: ${CONTAINER_NAME}"
# Record the name before creating it: if prepare.sh dies between create and
# the write, cleanup.sh has no way to find the container and it leaks.
echo "${CONTAINER_NAME}" > "${STATE_FILE}"
podman create \
  --name "${CONTAINER_NAME}" \
  --network=host \
  --pids-limit 4096 \
  --cap-drop=ALL \
  --security-opt=no-new-privileges \
  --env XDG_CACHE_HOME=/tmp/cache \
  --entrypoint "" \
  -v "${BUILDS_DIR}:${BUILDS_DIR}:z" \
  -v "${CACHE_DIR}:${CACHE_DIR}:z" \
  "${OPENSHELL_MOUNT[@]}" \
  "${GITLAB_RUNNER_MOUNT[@]}" \
  -- "${IMAGE}" \
  sleep infinity

podman start "${CONTAINER_NAME}"

# The job container is up: release the prune lock so the hourly timer (or a
# concurrent cleanup.sh) can run again. The EXIT trap makes this a no-op
# safety net if anything above returned early instead.
release_podman_prune_lock

# Host CA trust is injected into all containers by the OCI createRuntime hook
# installed by setup.sh (install_ca_hook). No per-container CA injection needed.

echo "Container ${CONTAINER_NAME} started"
