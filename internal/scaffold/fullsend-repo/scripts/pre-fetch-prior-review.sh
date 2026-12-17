#!/usr/bin/env bash
# pre-fetch-prior-review.sh - Fetch any previous review before the review agent runs
#
# Required environment variables (set by the workflow)
#
#   - GH_TOKEN
#   - ORG_NAME
#   - PR_NUM
#   - REVIEW_APP_CLIENT_ID - review agent's GitHub ID
#   - SOURCE_REPO
#
# Optional environment variables
#
#   - FULLSEND_APP_SET - configured GitHub App set prefix (apps named
#     "{app-set}-{role}"). When set, the review bot login it implies
#     ("${FULLSEND_APP_SET}-review[bot]") is also recognized alongside
#     the org-specific and shared-vendor identities below. Unset is
#     treated identically to pre-FULLSEND_APP_SET behavior.
set -euo pipefail

PRIOR_FILE=${GITHUB_WORKSPACE:-/tmp}/prior-review.txt
REVIEW_BOT="${ORG_NAME}-review[bot]"
SHARED_REVIEW_BOT="fullsend-ai-review[bot]"
CUSTOM_REVIEW_BOT=""
if [[ -n "${FULLSEND_APP_SET:-}" ]]; then
    CUSTOM_REVIEW_BOT="${FULLSEND_APP_SET}-review[bot]"
fi
PROVENANCE="none"

# Fetch full comment object (not just body) for provenance validation.
# Match the org-specific bot, the shared vendor App identity, or the
# configured custom app-set identity (see ADR 0029/0059/0068, #5550,
# and #5480). Identity matching is exact — no wildcard bot matching.
# 2>/dev/null suppresses jq's own stderr only — jq parses the JSON stream
# gh emits, never the comment bodies (they stay escaped strings inside it),
# and gh fetch errors still print to the script's stderr. Any jq failure
# exits non-zero, which the empty fallback below covers, so a failed fetch
# reads as "no prior review".
COMMENT_JSON=$(gh api "repos/${SOURCE_REPO}/issues/${PR_NUM}/comments" \
  --paginate --jq '.[]' \
  | jq --arg bot "${REVIEW_BOT}" --arg shared_bot "${SHARED_REVIEW_BOT}" \
    --arg custom_bot "${CUSTOM_REVIEW_BOT}" -s \
    '[.[] | select((.user.login == $bot or .user.login == $shared_bot
        or ($custom_bot != "" and .user.login == $custom_bot))
      and (.body | test("<!-- fullsend:review-agent(:[a-zA-Z0-9_-]+)? -->")))] | last // empty' \
  2>/dev/null || echo "")

if [[ -z "${COMMENT_JSON}" || "${COMMENT_JSON}" == "null" ]]; then
    echo "No prior review found (first review)"

    # Observability: warn if human reviewers already commented before the
    # first automated review dispatch. This surfaces cases where the
    # automated review missed the initial PR-creation window (e.g. due to
    # a transient webhook delivery failure) and a human had to review first.
    HUMAN_REVIEW_COUNT=$(gh api "repos/${SOURCE_REPO}/pulls/${PR_NUM}/reviews" \
      --paginate --jq '.[]' 2>/dev/null \
      | jq -s '[.[] | select(.user.type != "Bot")] | length' \
      || echo "0")
    if [[ "${HUMAN_REVIEW_COUNT}" -gt 0 ]]; then
        echo "::warning::First automated review dispatch but PR already" \
          "has ${HUMAN_REVIEW_COUNT} human review(s). The automated review" \
          "may have missed the initial PR creation window."
    fi

    : > "${PRIOR_FILE}"  # truncate to 0 bytes
    # shellcheck disable=SC2129
    echo "prior_review_file=${PRIOR_FILE}" >> "${GITHUB_OUTPUT:-/dev/null}"
    echo "prior_sha=" >> "${GITHUB_OUTPUT:-/dev/null}"
    echo "prior_review_provenance=${PROVENANCE}" >> "${GITHUB_OUTPUT:-/dev/null}"
    exit 0
fi

# Previous review exists — extract ID
COMMENT_ID="$(echo "${COMMENT_JSON}" | jq -r '.id')"

# Validate that the comment was created by the expected GitHub App.
# The REST API does not expose comment edit history — we can verify
# original authorship but not post-creation edits. HMAC-based content
# integrity is tracked as a follow-up to close the edit-detection gap.
APP_CLIENT_ID="$(echo "${COMMENT_JSON}" | jq -r '.performed_via_github_app.client_id // ""')"

if [[ -z "${APP_CLIENT_ID}" ]]; then
    echo "::warning::Prior review comment ${COMMENT_ID} has no GitHub App provenance — discarding (cannot verify authorship)"
    PROVENANCE="unverifiable-no-app"
elif [[ "${APP_CLIENT_ID}" != "${REVIEW_APP_CLIENT_ID}" ]]; then
    echo "::error::Prior review comment ${COMMENT_ID} created by app client_id=${APP_CLIENT_ID}, expected ${REVIEW_APP_CLIENT_ID} — discarding (wrong app)"
    PROVENANCE="unverifiable-wrong-app"
else
    PROVENANCE="app-verified"
fi

if [[ "${PROVENANCE}" != "app-verified" ]]; then
    : > "${PRIOR_FILE}"  # truncate to 0 bytes
    # shellcheck disable=SC2129
    echo "prior_review_file=${PRIOR_FILE}" >> "${GITHUB_OUTPUT:-/dev/null}"
    echo "prior_sha=" >> "${GITHUB_OUTPUT:-/dev/null}"
    echo "prior_review_provenance=${PROVENANCE}" >> "${GITHUB_OUTPUT:-/dev/null}"
    exit 0
fi

# Provenance passed — extract body
echo "${COMMENT_JSON}" | jq -r '.body // ""' > "${PRIOR_FILE}"

BYTE_COUNT="$(wc -c < "${PRIOR_FILE}")"
echo "Prior review body: ${BYTE_COUNT} bytes"

MAX_BYTES=1048576  # 1 MB
if [[ "${BYTE_COUNT}" -gt "${MAX_BYTES}" ]]; then
    echo "::warning::Prior review body too large, skipping anchoring"
    echo "" > "${PRIOR_FILE}"
    BYTE_COUNT=0
fi

echo "prior_review_file=${PRIOR_FILE}" >> "${GITHUB_OUTPUT:-/dev/null}"

if [[ "${BYTE_COUNT}" -gt 1 ]]; then
    # Extract SHA from current section only (before sticky history sentinels).
    # Read-side shim: pre-#9334 CLIs folded prior results below the
    # <!-- sticky:history-start --> sentinel when they edited one comment in
    # place; #9517 removed the writer, and this cut stays until those old
    # review comments have aged out of open PRs.
    CURRENT_SECTION="$(awk '/<!-- sticky:history-start -->/{exit} {print}' "${PRIOR_FILE}")"
    # sed -nE, not grep -oP: BSD grep (macOS) has no -P, so the PCRE
    # lookbehind exited with "invalid option" and the `|| true` swallowed
    # it — PRIOR_SHA came back empty and the two SHA tests failed on every
    # macOS checkout. sed -nE is the same expression in POSIX ERE and works
    # on both. A no-match prints nothing and still exits 0, so this keeps
    # the no-SHA case off pipefail too (body-without-sha-no-crash).
    PRIOR_SHA="$(echo "${CURRENT_SECTION}" \
        | sed -nE 's/.*\*\*Head SHA:\*\* ([0-9a-f]{7,64}).*/\1/p' | head -1)"
    echo "prior_sha=${PRIOR_SHA}" >> "${GITHUB_OUTPUT:-/dev/null}"
    echo "Prior review SHA: ${PRIOR_SHA:-none}"
else
    echo "No usable prior review content"
    echo "prior_sha=" >> "${GITHUB_OUTPUT:-/dev/null}"
fi

echo "prior_review_provenance=${PROVENANCE}" >> "${GITHUB_OUTPUT:-/dev/null}"
