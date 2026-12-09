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
      podman stop --time 10 "${CONTAINER_NAME}" 2>/dev/null || true
      podman rm -f "${CONTAINER_NAME}" 2>/dev/null || true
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

# Reclaim unused images now that this job's container is gone. Bounded and
# best-effort so cleanup still succeeds if prune is slow (#7663).
prune_unused_podman_storage
