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

JOB_ID=$(resolve_job_id) || JOB_ID=""
STATE_DIR="${HOME}/.local/state/gitlab-runner"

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
# even when the job id is missing. A leftover is also reaped by the next
# job's prepare.sh.
teardown_openshell_gateway || true

# Job class, read the same way as prepare.sh (#10201, #10202): exactly
# "control" means a control-plane job, anything else is the agent path.
# Control jobs never create sandboxes, and the per-job prune is skipped for
# them; agent jobs and the hourly prune timer still reclaim disk. The
# container removal and gateway teardown above run for every job.
if [ "${CUSTOM_ENV_FULLSEND_RUNNER_JOB_CLASS:-}" = control ]; then
  echo "Skipping Podman storage prune for control-plane job"
else
  # Reclaim unused images now that this job's container is gone. Bounded and
  # best-effort so cleanup still succeeds if prune is slow (#7663). Protect
  # the job's own image, as prepare.sh does: the next job on this VM most
  # likely needs it, and reclaiming it is left to podman-prune.sh's retention
  # rule for recently used runner images (#10202).
  prune_unused_podman_storage "${CUSTOM_ENV_CI_JOB_IMAGE:-}"
fi
