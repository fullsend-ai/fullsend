#!/usr/bin/env bash
# run-dispatcher-job.sh — GitLab webhook dispatcher job body (#7771).
#
# Source this file from fullsend-dispatcher.yml (do not execute it) so
# FULLSEND_JOB_TOKEN and sibling-secret unsets persist for `fullsend poll`.
# The helper scripts it sources (install-fullsend-cli.sh,
# pin-ci-job-identity.sh, select-gitlab-role-token.sh) are found in this
# script's own directory, not in a CI_PROJECT_DIR checkout (#10283).
#
# Analogous to run-poll-job.sh, but for the source=trigger pipeline that
# GitLab's native "use a webhook" pipeline trigger starts (ADR 0125). The
# webhook body is GitLab's native file-type TRIGGER_PAYLOAD variable and is
# handed to the gitlab-webhook input driver (#7773) unchanged. The driver
# launches any agent pipeline through the same authenticated typed-input
# transport the cron poller uses — CreatePipelineWithInputs, producing a
# source=api agent pipeline carrying the signed scalar metadata and
# event_payload_chunk_NN inputs (ADR 0131) — never through caller-supplied
# pipeline variables, so this job needs no pipeline-variable overrides and
# keeps working under ci_pipeline_variables_minimum_override_role=
# no_one_allowed.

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
# can start pipelines; the dispatcher needs none of these values because the
# webhook already started this pipeline. Unset them before any later code can
# read them.
unset FULLSEND_TRIGGER_TOKEN FULLSEND_GITLAB_TRIGGER_ACCOUNT_TOKEN FULLSEND_WEBHOOK_SECRET

# Clear the Jira credentials. `repos install` writes FULLSEND_JIRA_TOKEN and
# FULLSEND_JIRA_EMAIL, or FULLSEND_JIRA_CLIENT_ID and
# FULLSEND_JIRA_CLIENT_SECRET, as project-wide variables, so GitLab injects
# them into every protected-branch job. Only the Jira poller and the agent jobs consume
# them; the dispatcher needs neither value.
unset FULLSEND_JIRA_TOKEN FULLSEND_JIRA_EMAIL FULLSEND_JIRA_CLIENT_ID FULLSEND_JIRA_CLIENT_SECRET

# Early exit for webhook events that are never routed (#10174). GitLab
# delivers every note, note edit and merge request update to the trigger,
# and the job rules cannot see the payload, so each one runs this job. The
# gitlab-webhook driver ignores the events below (webhookNoteEvents /
# webhookMergeRequestEvents and filterBotEvents in internal/poll):
#   - a note edit (object_kind "note", action "update");
#   - a merge request update with no changes.labels key;
#   - a note create whose author is one of the managed accounts that
#     `repos install` records in FULLSEND_GITLAB_BOT_USER_IDS (the Poller
#     and the Analyst, which the driver always treats as bots), unless the
#     body carries the changes-requested marker. The driver keeps that
#     marker for the Analyst's MR notes, so any note with it continues.
#     The marker literal below must match forge.ChangesRequestedMarker.
# Recognising them here, before the CLI install, ends the job without
# installing the CLI. The check is drop-only: it can end the job with
# success for these events, and never admits, routes or dispatches
# anything. Anything else continues to the full dispatcher, which still
# validates every event it acts on. That includes a missing, unreadable,
# malformed or multi-document payload, a missing jq, a jq failure, and any
# field whose type the driver would reject (fail open). A missing, empty or
# malformed FULLSEND_GITLAB_BOT_USER_IDS (any entry that is not a positive
# integer) drops no bot note. The variable is only a hint for dropping: a
# trigger or pipeline variable can override it, so it is never used to admit
# or route anything. jq parses the untrusted payload as data; the shell
# never expands or evaluates it, and no payload value is logged. Clear the
# loader variables first, as install-fullsend-cli.sh does before its first
# external command. The filter duplicates part of the driver's routing rules;
# TestDispatcherPrefilterDropsOnlyWhatTheDriverIgnores in internal/poll keeps
# the two from drifting apart, and a change to MR push routing (#10146) must
# update both.
unset LD_AUDIT LD_PRELOAD LD_LIBRARY_PATH BASH_ENV TAR_OPTIONS
_fs_noop_filter='
def posint: type == "number" and . > 0 and . == floor;
def botids:
  ($bot_ids | split(",")) as $parts
  | if $bot_ids == "" or (($parts | all(test("^[1-9][0-9]*$"))) | not) then []
    else $parts | map(tonumber) end;
def intornull: . == null or (type == "number" and . == floor);
def strornull: . == null or type == "string";
def objornull: . == null or type == "object";
def wellformed:
  (.object_kind | type) == "string"
  and (.user | type) == "object" and (.user.id | posint)
  and (.object_attributes | type) == "object"
  and (.object_attributes.id | intornull)
  and (.object_attributes.iid | intornull)
  and (.object_attributes.action | strornull)
  and (.object_attributes.noteable_type | strornull)
  and (.changes | objornull)
  and (.issue | objornull) and (.issue.iid | intornull)
  and (.merge_request | objornull) and (.merge_request.iid | intornull);
if length != 1 or (.[0] | type) != "object" then "dispatch"
else .[0] |
  if wellformed | not then "dispatch"
  elif .object_kind == "note" and .object_attributes.action == "update"
    and (.object_attributes.id | posint)
    and ((.object_attributes.noteable_type == "Issue" and (.issue.iid | posint))
      or (.object_attributes.noteable_type == "MergeRequest" and (.merge_request.iid | posint)))
  then "note-edit"
  elif .object_kind == "merge_request" and .object_attributes.action == "update"
    and (.object_attributes.iid | posint)
    and (.changes == null or (.changes | has("labels") | not))
  then "mr-update"
  elif .object_kind == "note" and .object_attributes.action == "create"
    and (.object_attributes.id | posint)
    and ((.object_attributes.noteable_type == "Issue" and (.issue.iid | posint))
      or (.object_attributes.noteable_type == "MergeRequest" and (.merge_request.iid | posint)))
    and (.user.id as $uid | any(botids[]; . == $uid))
    and (.object_attributes.note | type) == "string"
    and ((.object_attributes.note | contains("<!-- fullsend:changes-requested -->")) | not)
  then "bot-note"
  else "dispatch"
  end
end'
_fs_noop=""
if [ -n "${TRIGGER_PAYLOAD:-}" ] && [ -f "${TRIGGER_PAYLOAD}" ] && [ -r "${TRIGGER_PAYLOAD}" ] \
  && command -v jq >/dev/null 2>&1; then
  _fs_noop=$(jq -r -s --arg bot_ids "${FULLSEND_GITLAB_BOT_USER_IDS:-}" "${_fs_noop_filter}" "${TRIGGER_PAYLOAD}" 2>/dev/null || true)
fi
case "${_fs_noop}" in
  note-edit)
    echo "webhook: ignoring note edit before the CLI install: not a routable transition, nothing dispatched"
    exit 0
    ;;
  bot-note)
    echo "webhook: ignoring a note by a managed bot account before the CLI install: bot-authored notes are not routed, nothing dispatched"
    exit 0
    ;;
  mr-update)
    echo "webhook: ignoring merge request update without changes.labels before the CLI install: not a routable transition, nothing dispatched"
    exit 0
    ;;
esac
unset _fs_noop _fs_noop_filter

# Sibling helper scripts are sourced from this script's own directory.
# Bash records each sourced file's path in its BASH_SOURCE array, but a
# BASH_SOURCE value in the process environment replaces that array with the
# inherited string. Refuse anything but bash's own array so an inherited
# value can never choose which scripts are sourced.
# The directory variable name is specific to this script because the
# scripts source one another.
case "$(declare -p BASH_SOURCE 2>/dev/null)" in
  "declare -a"*) ;;
  *)
    echo "ERROR: BASH_SOURCE is set in the job environment, which hides the path bash records for this script, so its sibling scripts cannot be located — remove that variable (fail-closed)" >&2
    exit 1
    ;;
esac
_fs_dispatcher_job_dir="${BASH_SOURCE[0]%/*}"
[ "${_fs_dispatcher_job_dir}" != "${BASH_SOURCE[0]}" ] || _fs_dispatcher_job_dir=.

# Trust the GitLab CI CA and install the CLI. Runs here, after the
# early exit above, rather than in the job's before_script, so that
# never-routed events skip it (#10174).
. "${_fs_dispatcher_job_dir}/install-fullsend-cli.sh"

# Pin job/pipeline/project identity to the CI_JOB_TOKEN job record
# and admit only source=trigger. Disjoint from the poller (schedule)
# and the agent (api). Runs before any PAT-bearing call so a caller who
# forges CI_PIPELINE_SOURCE=trigger on some other pipeline, or targets a
# protected-but-non-default ref, cannot reach the poller PAT.
# shellcheck disable=SC2034  # consumed by sourced pin-ci-job-identity.sh
FULLSEND_ADMIT_SOURCE=trigger
. "${_fs_dispatcher_job_dir}/pin-ci-job-identity.sh"

# The gitlab-webhook driver targets this pinned API root, not the
# overridable CI_API_V4_URL / FULLSEND_GITLAB_URL / CI_SERVER_URL
# pipeline variables — same outrankable class as CI_PROJECT_ID (ADR
# 0125). Fail closed rather than silently fall back to an overridable
# variable if it is ever unexpectedly unset after a successful pin.
if [ -z "${FULLSEND_PINNED_GITLAB_URL:-}" ]; then
  echo "ERROR: FULLSEND_PINNED_GITLAB_URL is unset after a successful identity pin — refusing to make PAT-bearing calls without a pinned API root (fail-closed)" >&2
  exit 1
fi
if [ -z "${FULLSEND_PINNED_PROJECT_PATH:-}" ]; then
  echo "ERROR: FULLSEND_PINNED_PROJECT_PATH is unset after a successful identity pin — refusing to dispatch without a pinned project (fail-closed)" >&2
  exit 1
fi

# Native webhook payload. GitLab exposes TRIGGER_PAYLOAD as a file-type
# variable: its value is the path to a temporary file holding the webhook
# body, not the body itself. Only check that the path names a readable
# regular file — the contents are untrusted hinting that the
# gitlab-webhook driver parses and re-fetches through the pinned API; they
# are never expanded or evaluated by this shell (only the drop-only jq
# check above parses them, as data).
if [ -z "${TRIGGER_PAYLOAD:-}" ]; then
  echo "ERROR: TRIGGER_PAYLOAD is unset — the dispatcher only runs for GitLab webhook-triggered pipelines (fail-closed)" >&2
  exit 1
fi
if [ ! -f "${TRIGGER_PAYLOAD}" ] || [ ! -r "${TRIGGER_PAYLOAD}" ]; then
  echo "ERROR: TRIGGER_PAYLOAD does not name a readable file — refusing to dispatch (fail-closed)" >&2
  exit 1
fi
export TRIGGER_PAYLOAD

# Bot token from the registered Poller credential — the dispatcher is a
# second writer into the poller's dispatch spine and uses the same
# Developer-level runtime credential (ADR 0131). Selected
# unconditionally; there is no shared FULLSEND_FORGE_TOKEN fallback
# (ADR-0067 / gitlab-role-credentials.md).
# shellcheck disable=SC2034  # consumed by sourced select-gitlab-role-token.sh
FULLSEND_JOB_KIND=poller
. "${_fs_dispatcher_job_dir}/select-gitlab-role-token.sh"
unset _fs_dispatcher_job_dir

# Export the registered Analyst's numeric user ID while its credential is
# still present — same as run-poll-job.sh (#8807). Only the ID outlives
# this step.
fullsend_resolve_gitlab_analyst_user_id

# Blank sibling role secrets for the rest of the dispatcher job's
# lifetime — same reasoning as run-poll-job.sh: GitLab injects every
# registered role secret plus FULLSEND_FORGE_TOKEN into every
# protected-branch job, and nothing later in this job needs the
# higher-privileged analyst/coder PATs. Mirrors
# clearSiblingGitLabRoleSecrets in internal/cli/gitlab_role.go.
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

# Run the gitlab-webhook input driver (#7773). Uses the pinned project
# path/API root (from the CI_JOB_TOKEN job record), not the overridable
# CI_PROJECT_PATH / FULLSEND_GITLAB_URL / CI_SERVER_URL pipeline
# variables. `fullsend poll` reads the dispatch ref from
# CI_COMMIT_REF_NAME (falling back to CI_DEFAULT_BRANCH), both in the
# same overridable class, so export the pinned ref — see run-poll-job.sh.
export CI_COMMIT_REF_NAME="${FULLSEND_PINNED_REF}"
fullsend poll \
  --input-driver gitlab-webhook \
  --project "${FULLSEND_PINNED_PROJECT_PATH}" \
  --gitlab-url "${FULLSEND_PINNED_GITLAB_URL}" \
  --fullsend-dir .fullsend
