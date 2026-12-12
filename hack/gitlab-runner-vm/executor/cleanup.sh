#!/usr/bin/env bash
# GitLab Runner custom executor — cleanup stage.
# Stops and removes the job container and the per-job OpenShell gateway.
# Always succeeds.
# Idempotent: safe to re-run and must stay that way.
# -e intentionally omitted — cleanup must not abort on individual failures.
set -uo pipefail

# shellcheck source=job_id.sh
source "$(dirname "${BASH_SOURCE[0]}")/job_id.sh"
# shellcheck source=gateway.sh
source "$(dirname "${BASH_SOURCE[0]}")/gateway.sh"
CLEANUP_STARTED=$(fullsend_timing_now)

JOB_ID=$(resolve_job_id) || JOB_ID=""
STATE_DIR="${HOME}/.local/state/gitlab-runner"
# When this job started: prepare.sh writes the state file as it creates the
# job container, before any sandbox exists. Read before the file is removed.
JOB_STARTED_EPOCH=""
if [ -n "${JOB_ID}" ] && [ -f "${STATE_DIR}/container-${JOB_ID}" ]; then
  JOB_STARTED_EPOCH=$(stat -c %Y -- "${STATE_DIR}/container-${JOB_ID}" 2>/dev/null) || JOB_STARTED_EPOCH=""
fi

# Hold the shared prune lock for the rest of cleanup, as prepare.sh does.
# The hourly prune timer takes it non-blocking and skips its run while it is
# held, so it cannot remove a sandbox image between the job container's
# removal, the gateway teardown and the recording passes below. The prune
# at the end runs inside it (FULLSEND_PODMAN_PRUNE_LOCK_HELD). The kernel
# releases the fd-backed lock even if this script dies. The wait is bounded
# so a long timer prune cannot use up the stage's deadline before the job's
# resources are removed; without the lock, cleanup still tears down and
# its own prune skips the run, as the timer would.
acquire_podman_prune_lock 20 2>/dev/null \
  || echo "WARN: prune lock still held after 20s — cleaning up without it; this cleanup's prune will skip"
trap release_podman_prune_lock EXIT

# Record the job's sandbox images first: podman-prune.sh keeps only images
# with a recent use. `fullsend run` has usually deleted its sandbox already,
# so the job's start time lets the record read them from Podman's event log.
# This runs before the job container is removed: while runner-${JOB_ID}
# exists, the prune timer's in-flight check skips its run, so a prune cannot
# remove a sandbox image before its use is recorded.
record_sandbox_images_last_used "${JOB_STARTED_EPOCH}" 2>/dev/null || true

if [ -n "${JOB_ID}" ]; then
  STATE_FILE="${STATE_DIR}/container-${JOB_ID}"

  if [ -f "${STATE_FILE}" ]; then
    CONTAINER_NAME=$(cat "${STATE_FILE}")
    if [[ "${CONTAINER_NAME}" =~ ^runner-[0-9]+$ ]]; then
      echo "Cleaning up container: ${CONTAINER_NAME}"
      # The job script has already finished, so nothing needs a graceful
      # stop. PID 1 is `sleep infinity`, which ignores SIGTERM, so any
      # nonzero stop timeout is always waited out in full (#10209). -t 0
      # kills it immediately.
      podman rm -f -t 0 -- "${CONTAINER_NAME}" 2>/dev/null || true
    else
      # Skip only the podman calls — the staging copy of the gateway mTLS
      # material below must still be removed.
      echo "WARN: state file holds an unexpected container name (${CONTAINER_NAME}) — not touching podman"
    fi
    rm -f "${STATE_FILE}"
  fi

  OPENSHELL_STAGING="${STATE_DIR}/openshell-${JOB_ID}"
  rm -rf "${OPENSHELL_STAGING}" 2>/dev/null || true
else
  echo "WARN: could not read job id from JOB_RESPONSE_FILE — skipping job container cleanup"
fi

# Always tear the per-job gateway down (killing any sandboxes it still holds),
# even when the job id is missing. Only a complete teardown writes the clean
# marker; without it the next job's prepare.sh reaps leftovers itself.
clear_openshell_gateway_clean_marker 2>/dev/null || true
if teardown_openshell_gateway; then
  mark_openshell_gateway_clean_marker 2>/dev/null || true
else
  echo "WARN: OpenShell gateway teardown was incomplete — the next job's prepare.sh will reap leftovers"
fi

# Record again now that the gateway is stopped: a sandbox created after the
# first pass, before the teardown, is only in the event log. Markers are
# idempotent, so recording an image twice is harmless.
record_sandbox_images_last_used "${JOB_STARTED_EPOCH}" 2>/dev/null || true

# Reclaim unused images now that this job's container is gone. Bounded and
# best-effort so cleanup still succeeds if prune is slow (#7663). Protect the
# job's own image, as prepare.sh does: the next job on this VM most likely
# needs it, and reclaiming it is left to podman-prune.sh's retention rule for
# recently used Fullsend images (#10202).
prune_unused_podman_storage "${CUSTOM_ENV_CI_JOB_IMAGE:-}"

# One timing summary line per job (#10220): prepare.sh's phases from its
# per-job timing file, plus this stage's duration. GitLab prints cleanup
# output only to the runner's own log, so also write the line to the journal
# (tag fullsend-executor-timing), where operators can aggregate it across
# jobs and VMs. Bounded and best-effort: cleanup always succeeds, with or
# without the saved prepare timings.
TIMING_FILE=""
[ -n "${JOB_ID}" ] && TIMING_FILE="${STATE_DIR}/timing-${JOB_ID}"
cleanup_seconds=$(fullsend_timing_seconds "${CLEANUP_STARTED}" "$(fullsend_timing_now)") || cleanup_seconds="-"
timing_line="${FULLSEND_TIMING_TAG} job=${JOB_ID:--} $(fullsend_timing_summary "${TIMING_FILE}" \
  "${CUSTOM_ENV_CI_JOB_IMAGE:-}" "cleanup=${cleanup_seconds}")"
echo "${timing_line}"
timeout 5 logger -t "${FULLSEND_TIMING_TAG}" -- "${timing_line}" >/dev/null 2>&1 || true
[ -z "${TIMING_FILE}" ] || rm -f -- "${TIMING_FILE}" 2>/dev/null || true
