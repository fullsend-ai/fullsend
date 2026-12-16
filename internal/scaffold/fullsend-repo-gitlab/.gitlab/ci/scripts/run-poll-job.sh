#!/usr/bin/env bash
# run-poll-job.sh — GitLab poll job body.
#
# Source this file from fullsend-poll.yml (do not execute it) so
# FULLSEND_JOB_TOKEN and sibling-secret unsets persist for `fullsend poll`.

set -euo pipefail

# CI_DEBUG_TRACE guard — deny-before-admit. YAML rules also refuse to
# start the job when debug tracing is enabled (secrets materialize at
# job init, so a mid-script abort is too late). This script-level
# guard is defense-in-depth and MUST run before any identity pin,
# token select, or admit/allowlist logic. Matches the full truthy set
# gitlab-runner accepts for this variable (Go strconv.ParseBool: "1",
# "t"/"T", "true"/"TRUE"/"True"), not just an exact "true".
case "${CI_DEBUG_TRACE:-}" in
  1|[tT]|[tT][rR][uU][eE])
    echo "ERROR: CI_DEBUG_TRACE enabled — aborting to protect secrets" >&2
    exit 1
    ;;
esac

# Clear the webhook fast-path credentials. GitLab injects
# FULLSEND_TRIGGER_TOKEN, FULLSEND_GITLAB_TRIGGER_ACCOUNT_TOKEN, and
# FULLSEND_WEBHOOK_SECRET into every protected-branch job. Both trigger tokens
# can start pipelines; the poller needs none of these values. Unset them
# before any later code can read them.
unset FULLSEND_TRIGGER_TOKEN FULLSEND_GITLAB_TRIGGER_ACCOUNT_TOKEN FULLSEND_WEBHOOK_SECRET

# Clear the Jira credentials. `repos install` writes FULLSEND_JIRA_TOKEN and
# FULLSEND_JIRA_EMAIL, or FULLSEND_JIRA_CLIENT_ID and
# FULLSEND_JIRA_CLIENT_SECRET, as project-wide variables, so GitLab injects
# them into every protected-branch job. Only the Jira poller and the agent jobs consume
# them; the slash/events poller needs neither value. The Jira poll mode is
# selected by the job rules from the "fullsend jira poll" schedule identity.
if [ "${FULLSEND_POLL_MODE:-events}" != "jira" ]; then
  unset FULLSEND_JIRA_TOKEN FULLSEND_JIRA_EMAIL FULLSEND_JIRA_CLIENT_ID FULLSEND_JIRA_CLIENT_SECRET
fi

# Pin job/pipeline/project identity to the CI_JOB_TOKEN job record
# and admit only source=schedule. Disjoint from the agent (api) and
# the dispatcher (trigger, #7771). Runs before any PAT-bearing call
# so a trigger-token holder who forges CI_PIPELINE_SOURCE=schedule
# cannot reach the poller PAT.
# shellcheck disable=SC2034  # consumed by sourced pin-ci-job-identity.sh
FULLSEND_ADMIT_SOURCE=schedule
. "${CI_PROJECT_DIR:-.}/.gitlab/ci/scripts/pin-ci-job-identity.sh"

# The PAT-bearing fullsend_gate_curl call below targets this pinned API
# root, not the overridable CI_API_V4_URL pipeline variable — same
# outrankable class as CI_PROJECT_ID (ADR 0125). Fail closed rather than
# silently fall back to the overridable variable if it is ever
# unexpectedly unset after a successful identity pin.
if [ -z "${FULLSEND_PINNED_GITLAB_URL:-}" ]; then
  echo "ERROR: FULLSEND_PINNED_GITLAB_URL is unset after a successful identity pin — refusing to make PAT-bearing calls without a pinned API root (fail-closed)" >&2
  exit 1
fi
FULLSEND_PINNED_API_V4_URL="${FULLSEND_PINNED_GITLAB_URL}/api/v4"

# Bot token from the registered Poller credential — selected
# unconditionally; there is no shared FULLSEND_FORGE_TOKEN fallback
# (ADR-0067 / gitlab-role-credentials.md).
# shellcheck disable=SC2034  # consumed by sourced select-gitlab-role-token.sh
FULLSEND_JOB_KIND=poller
. "${CI_PROJECT_DIR:-.}/.gitlab/ci/scripts/select-gitlab-role-token.sh"

# Export the registered Analyst's numeric user ID while its credential is
# still present, so `fullsend poll` can retain the Analyst's
# changes-requested markers for the fix stage (#8807). Only the ID
# outlives this step. See fullsend_resolve_gitlab_analyst_user_id in
# pin-ci-job-identity.sh.
fullsend_resolve_gitlab_analyst_user_id

# Blank sibling role secrets for the rest of the poller job's
# lifetime. GitLab injects every registered role secret
# (FULLSEND_GITLAB_ANALYST_TOKEN, FULLSEND_GITLAB_CODER_TOKEN, any
# custom FULLSEND_GITLAB_ROLE_*_TOKEN) plus FULLSEND_FORGE_TOKEN
# into every protected-branch job regardless of which one this job
# selected above. Leaving them present would let anything later in
# this job (or a host-side pre/post-script that inherits the
# process environment) read a higher-privileged analyst/coder PAT
# directly, weakening the blast-radius goal of role separation —
# mirrors clearSiblingGitLabRoleSecrets in internal/cli/gitlab_role.go.
# select-gitlab-role-token.sh itself is left unchanged: the agent
# template still needs these siblings present until its own HMAC
# reselect and the STAGE=fix analyst-identity lookup.
#
# Unconditional for every job: select-gitlab-role-token.sh has no
# shared-token path left where every role resolved to the same
# value, so a sibling secret is always a real, distinct
# higher-privileged credential that must be cleared.
for _fs_sibling in $(compgen -v | grep -E '^FULLSEND_(GITLAB_(ANALYST|CODER|POLLER|ROLE_[A-Z0-9_]+)_TOKEN|FORGE_TOKEN)$' || true); do
  if [ "${_fs_sibling}" != "${FULLSEND_JOB_TOKEN_NAME:-}" ]; then
    unset "${_fs_sibling}"
  fi
done
unset _fs_sibling

# Select the agent dispatch route (#8438): the CI_JOB_TOKEN child-pipeline
# route when this pipeline was created by the ready trigger-only account,
# otherwise the Poller-credential pipelines API route. See
# fullsend_select_gitlab_dispatch_route in pin-ci-job-identity.sh.
fullsend_select_gitlab_dispatch_route

# Validate FULLSEND_POLL_MODE before use in URLs and commands.
case "${FULLSEND_POLL_MODE:-events}" in
  slash|events|jira) ;;
  *)
    echo "ERROR: FULLSEND_POLL_MODE must be 'slash', 'events' or 'jira', got '${FULLSEND_POLL_MODE:-}'" >&2
    exit 1
    ;;
esac

# Resource group self-heal — set process_mode so stale locks from
# cancelled/deleted pipelines are preempted by new jobs.
# slash mode: newest_first (latest command wins)
# events mode: oldest_first (complete long-running discovery)
# jira mode: newest_first (each cycle resumes from Jira checkpoints)
# Best-effort: failures don't block the job. Routed through
# fullsend_gate_curl (not plain curl) so a trigger-supplied
# HTTP_PROXY/HTTPS_PROXY cannot intercept this PAT-bearing call. Uses
# the pinned project id (from the CI_JOB_TOKEN job record), not the
# overridable CI_PROJECT_ID pipeline variable.
PROCESS_MODE="newest_first"
if [ "${FULLSEND_POLL_MODE:-events}" = "events" ]; then
  PROCESS_MODE="oldest_first"
fi
fullsend_gate_curl \
  -X PUT "${FULLSEND_PINNED_API_V4_URL}/projects/${FULLSEND_PINNED_PROJECT_ID}/resource_groups/fullsend-poll-${FULLSEND_POLL_MODE:-events}" \
  -H "PRIVATE-TOKEN: ${FULLSEND_JOB_TOKEN}" \
  -H "Content-Type: application/x-www-form-urlencoded" \
  -d "process_mode=${PROCESS_MODE}" > /dev/null 2>&1 || true

# Cancel queued poll jobs of this mode (#10178). When the control runners
# are busy, every schedule tick queues another poll pipeline behind this
# mode's resource group, and each would later run a full poll cycle,
# taking a runner slot, pulling the image and installing the CLI. One poll
# covers everything from its mode's shared watermark (or Jira checkpoint)
# up to the moment it runs, so a poll that starts now makes every poll of
# this mode still queued redundant, whether it was created before or
# after this one. This poll therefore cancels those jobs and does the
# work itself. It does not instead exit in favour of a newer queued poll:
# that poll cannot start until this job releases the resource group, and
# then it waits for a runner again, so under sustained congestion no poll
# would ever run.
#
# Only jobs that are still queued (created, waiting_for_resource or
# pending) are cancelled, never running ones, so a long events discovery
# still finishes. A job is matched by this mode's job name (the job is
# named after its schedule description; see the rules in fullsend-poll.yml),
# the pinned ref and a schedule-sourced pipeline other than this one. The
# job is cancelled rather than its pipeline, so other jobs in the same
# schedule pipeline are untouched. Dropping a queued poll cannot lose an
# event: polls are safe to repeat (watermarks plus dispatched keys) and
# this run, or the next schedule tick, covers the same window.
#
# Fails open: any API error, unexpected response or refused cancel (the
# Poller may lack permission to cancel a pipeline on the protected ref) is
# logged and the poll runs as before. Routed through fullsend_gate_curl
# with the pinned API root and project ID, like the resource group call.
fullsend_cancel_queued_poll_jobs() {
  local _fs_job_name _fs_page _fs_body _fs_count _fs_found _fs_pair
  local _fs_job_id _fs_pipeline_id _fs_cancelled=0
  case "${FULLSEND_POLL_MODE:-events}" in
    slash) _fs_job_name="fullsend slash poll" ;;
    events) _fs_job_name="fullsend event poll" ;;
    jira) _fs_job_name="fullsend jira poll" ;;
    *) return 0 ;;
  esac

  # Collect every match before cancelling anything: a cancelled job leaves
  # the queued scopes, which would shift later offset pages.
  _fs_found=""
  _fs_page=1
  while :; do
    if ! _fs_body=$(fullsend_gate_curl \
      -H "PRIVATE-TOKEN: ${FULLSEND_JOB_TOKEN}" \
      "${FULLSEND_PINNED_API_V4_URL}/projects/${FULLSEND_PINNED_PROJECT_ID}/jobs?scope%5B%5D=created&scope%5B%5D=waiting_for_resource&scope%5B%5D=pending&per_page=100&page=${_fs_page}"); then
      echo "WARNING: could not list queued jobs; not cancelling queued ${FULLSEND_POLL_MODE:-events} polls" >&2
      return 0
    fi
    if ! _fs_count=$(printf '%s' "${_fs_body}" | jq -e 'if type == "array" then length else error("not an array") end' 2>/dev/null); then
      echo "WARNING: unexpected queued-jobs response; not cancelling queued ${FULLSEND_POLL_MODE:-events} polls" >&2
      return 0
    fi
    # The status test repeats the scope filter so a server that ignores
    # the scope can never get a running job cancelled.
    if ! _fs_pair=$(printf '%s' "${_fs_body}" | jq -r \
      --arg name "${_fs_job_name}" \
      --arg ref "${FULLSEND_PINNED_REF}" \
      --arg pipeline "${FULLSEND_PINNED_PIPELINE_ID}" \
      '.[] | select(type == "object"
          and .name == $name
          and .ref == $ref
          and (.status == "created" or .status == "waiting_for_resource" or .status == "pending")
          and (.pipeline | type) == "object"
          and .pipeline.source == "schedule"
          and (.pipeline.id | tostring) != $pipeline)
        | "\(.id) \(.pipeline.id)"
        | select(test("^[0-9]+ [0-9]+$"))' 2>/dev/null); then
      echo "WARNING: unexpected queued-jobs response; not cancelling queued ${FULLSEND_POLL_MODE:-events} polls" >&2
      return 0
    fi
    if [ -n "${_fs_pair}" ]; then
      _fs_found="${_fs_found}${_fs_pair}"$'\n'
    fi
    if [ "${_fs_count}" -lt 100 ] || [ "${_fs_page}" -ge 10 ]; then
      break
    fi
    _fs_page=$((_fs_page + 1))
  done

  while read -r _fs_job_id _fs_pipeline_id; do
    [ -n "${_fs_job_id}" ] || continue
    if fullsend_gate_curl \
      -X POST "${FULLSEND_PINNED_API_V4_URL}/projects/${FULLSEND_PINNED_PROJECT_ID}/jobs/${_fs_job_id}/cancel" \
      -H "PRIVATE-TOKEN: ${FULLSEND_JOB_TOKEN}" > /dev/null 2>&1; then
      echo "Cancelled queued ${FULLSEND_POLL_MODE:-events} poll job ${_fs_job_id} (pipeline ${_fs_pipeline_id}): superseded by pipeline ${FULLSEND_PINNED_PIPELINE_ID}"
      _fs_cancelled=$((_fs_cancelled + 1))
    else
      # The gate already retried; a refusal that persists is most likely a
      # missing permission that would refuse every other cancel too.
      echo "WARNING: could not cancel queued ${FULLSEND_POLL_MODE:-events} poll job ${_fs_job_id} (pipeline ${_fs_pipeline_id}); leaving queued polls in place" >&2
      break
    fi
  done <<< "${_fs_found}"
  if [ "${_fs_cancelled}" -gt 0 ]; then
    echo "Cancelled ${_fs_cancelled} queued ${FULLSEND_POLL_MODE:-events} poll job(s); running this poll"
  fi
  return 0
}
fullsend_cancel_queued_poll_jobs || true

# Run the poller — dispatches pipelines directly via the GitLab API.
# No child pipeline generation needed: the poller creates standalone
# pipelines for each discovered event and logs clickable URLs. Uses
# the pinned project path/API root (from the CI_JOB_TOKEN job
# record), not the overridable CI_PROJECT_PATH / FULLSEND_GITLAB_URL /
# CI_SERVER_URL pipeline variables — same outrankable class as
# CI_PROJECT_ID (ADR 0125).
#
# `fullsend poll` has no --ref flag; internal/cli/poll.go instead reads
# the dispatch ref from CI_COMMIT_REF_NAME, falling back to
# CI_DEFAULT_BRANCH — both overridable pipeline variables in the same
# outrankable class. A pipeline/schedule variable of either name could
# retarget dispatched pipelines to a different (possibly stale,
# pre-hardening) ref while this poller job itself stays correctly
# pinned. Export the pinned ref so the CLI picks it up instead.
export CI_COMMIT_REF_NAME="${FULLSEND_PINNED_REF}"
if [ "${FULLSEND_POLL_MODE:-events}" = "jira" ]; then
  # Jira poll (#9108): the Jira site, project and query come only from
  # tracker.jira in .fullsend/config.yaml; the credentials from
  # FULLSEND_JIRA_TOKEN and the optional FULLSEND_JIRA_EMAIL, or from a
  # service account's FULLSEND_JIRA_CLIENT_ID and FULLSEND_JIRA_CLIENT_SECRET.
  # Built-in agent lookup also inherits the operator's GITHUB_TOKEN CI/CD
  # variable, as install-fullsend-cli.sh does. The CLI prefers GH_TOKEN when
  # both are set; without either or gh auth, it uses anonymous GitHub access.
  # GitLab job/role tokens are separate and cannot authenticate this lookup.
  fullsend poll \
    --input-driver jira-poll \
    --target-forge gitlab \
    --project "${FULLSEND_PINNED_PROJECT_PATH}" \
    --gitlab-url "${FULLSEND_PINNED_GITLAB_URL}" \
    --fullsend-dir .fullsend
else
  fullsend poll \
    --forge gitlab \
    --project "${FULLSEND_PINNED_PROJECT_PATH}" \
    --gitlab-url "${FULLSEND_PINNED_GITLAB_URL}" \
    --fullsend-dir .fullsend \
    --mode "${FULLSEND_POLL_MODE:-events}"
fi
