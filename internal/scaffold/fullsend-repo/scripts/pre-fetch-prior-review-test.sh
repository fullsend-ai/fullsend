#!/usr/bin/env bash
# pre-fetch-prior-review-test.sh — Test SHA extraction in pre-fetch-prior-review.sh
#
# Verifies that the sed extraction of the Head SHA does not crash under
# set -euo pipefail when the prior review body lacks a SHA line, and that it
# extracts the SHA from the production comment format (#1031).
#
# Format coupling: the review agent writes the SHA as the first body line,
# wrapped in an HTML comment — `<!-- **Head SHA:** <sha> -->` — per
# fullsend-ai/agents agents/review.md and skills/pr-review/SKILL.md, and
# internal/sticky/sticky.go prepends `<!-- fullsend:review-agent -->` above
# it. In CI that marker carries the run's ID
# (`<!-- fullsend:review-agent:<run id> -->`, #10277), so the fetcher's jq
# anchors to the marker's own closing "-->", accepting exactly the plain
# form and the run-scoped form over the [a-zA-Z0-9_-]+ scope charset;
# case 15 pins that the suffixed form is selected exactly like the plain
# one, and case 16 that a stem-extending marker (review-agent-foo) is not
# fetched as a prior review. A drift in either side (format or
# sed pattern) silently empties prior_sha and degrades every re-review to
# a full review; cases 12-13 pin it.
#
# Run from the repo root:
#   bash internal/scaffold/fullsend-repo/scripts/pre-fetch-prior-review-test.sh

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="${SCRIPT_DIR}/pre-fetch-prior-review.sh"
FAILURES=0

TMPDIR="$(mktemp -d)"
trap 'rm -rf "${TMPDIR}"' EXIT

# --- Helpers ---

# build_mock creates a mock gh binary that returns a preconfigured
# comment JSON from "gh api repos/.../issues/.../comments".
#   $1 — the JSON to return (empty string = no prior review)
build_mock() {
  local comment_json="$1"
  local mock_bin="${TMPDIR}/bin"

  rm -rf "${mock_bin}"
  mkdir -p "${mock_bin}"

  printf '%s' "${comment_json}" > "${TMPDIR}/comment-json.txt"

  cat > "${mock_bin}/gh" <<'MOCKEOF'
#!/usr/bin/env bash
# Mock gh — returns preconfigured comment JSON for api calls.
COMMENT_FILE="COMMENT_PLACEHOLDER"

if [[ "$1" == "api" ]]; then
  cat "${COMMENT_FILE}"
  exit 0
fi

exit 0
MOCKEOF

  local escaped="${TMPDIR//\//\\/}\/comment-json.txt"
  perl -pi -e "s/COMMENT_PLACEHOLDER/${escaped}/g" "${mock_bin}/gh"
  chmod +x "${mock_bin}/gh"

  echo "${mock_bin}"
}

# make_comment_json builds the JSON that gh api would return after
# jq filtering. The body field is set to $1. Optional $2 overrides
# the user login (defaults to the org-specific bot). Optional $3
# overrides the app client_id (defaults to Iv1.abc123).
make_comment_json() {
  local body="$1"
  local login="${2:-test-org-review[bot]}"
  local client_id="${3:-Iv1.abc123}"
  # Escape the body for JSON embedding.
  local escaped_body
  escaped_body="$(printf '%s' "${body}" | python3 -c 'import json,sys; print(json.dumps(sys.stdin.read()))')"
  cat <<ENDJSON
{
  "id": 12345,
  "user": {"login": "${login}"},
  "body": ${escaped_body},
  "performed_via_github_app": {"client_id": "${client_id}"}
}
ENDJSON
}

run_test() {
  local test_name="$1"
  local comment_json="$2"
  local expected_sha="$3"   # expected value in prior_sha= output line
  local expect_exit="$4"    # 0 = success
  local app_set="${5:-}"    # optional FULLSEND_APP_SET override

  local mock_bin
  mock_bin="$(build_mock "${comment_json}")"

  local github_output="${TMPDIR}/github-output.txt"
  local workspace="${TMPDIR}/workspace"
  mkdir -p "${workspace}"
  : > "${github_output}"

  local exit_code=0
  env \
    PATH="${mock_bin}:${PATH}" \
    GH_TOKEN="fake-token" \
    ORG_NAME="test-org" \
    PR_NUM="100" \
    REVIEW_APP_CLIENT_ID="Iv1.abc123" \
    SOURCE_REPO="test-org/test-repo" \
    GITHUB_OUTPUT="${github_output}" \
    GITHUB_WORKSPACE="${workspace}" \
    FULLSEND_APP_SET="${app_set}" \
    bash "${SCRIPT}" > "${TMPDIR}/stdout.log" 2>&1 || exit_code=$?

  if [[ ${exit_code} -ne ${expect_exit} ]]; then
    echo "FAIL: ${test_name} — expected exit ${expect_exit}, got ${exit_code}"
    echo "--- stdout ---"
    cat "${TMPDIR}/stdout.log"
    FAILURES=$((FAILURES + 1))
    return
  fi

  # Check prior_sha output value.
  local actual_sha
  actual_sha="$(grep '^prior_sha=' "${github_output}" | head -1 | cut -d= -f2)"

  if [[ "${actual_sha}" != "${expected_sha}" ]]; then
    echo "FAIL: ${test_name} — expected prior_sha='${expected_sha}', got '${actual_sha}'"
    echo "--- GITHUB_OUTPUT ---"
    cat "${github_output}"
    echo "--- stdout ---"
    cat "${TMPDIR}/stdout.log"
    FAILURES=$((FAILURES + 1))
    return
  fi

  echo "PASS: ${test_name}"
}

# --- Test cases ---

# 1. No prior review comment — script exits early with empty SHA.
run_test "no-prior-review" \
  "" \
  "" \
  0

# 2. Prior review body has a valid Head SHA line.
BODY_WITH_SHA="<!-- fullsend:review-agent -->
## Review

**Head SHA:** abc1234

Some review content here."

run_test "body-with-valid-sha" \
  "$(make_comment_json "${BODY_WITH_SHA}")" \
  "abc1234" \
  0

# 3. Prior review body WITHOUT Head SHA line — the bug this fixes.
#    Before the fix, grep would exit 1 under pipefail and crash.
BODY_NO_SHA="<!-- fullsend:review-agent -->
## Review

Some review content without any SHA line."

run_test "body-without-sha-no-crash" \
  "$(make_comment_json "${BODY_NO_SHA}")" \
  "" \
  0

# 4. Full 40-char SHA.
BODY_FULL_SHA="<!-- fullsend:review-agent -->
**Head SHA:** deadbeefdeadbeefdeadbeefdeadbeefdeadbeef

Details here."

run_test "body-with-full-sha" \
  "$(make_comment_json "${BODY_FULL_SHA}")" \
  "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef" \
  0

# 5. SHA in sticky history section should NOT be extracted —
#    only the current section (before <!-- sticky:history-start -->) matters.
BODY_SHA_IN_HISTORY="<!-- fullsend:review-agent -->
## Current Review

No SHA in this section.

<!-- sticky:history-start -->
**Head SHA:** aaa1111
<!-- sticky:history-end -->"

run_test "sha-only-in-history-section" \
  "$(make_comment_json "${BODY_SHA_IN_HISTORY}")" \
  "" \
  0

# 6. Shared vendor bot identity (fullsend-ai-review[bot]) is recognized
#    when ORG_NAME differs. This is the core regression covered by #5550.
BODY_SHARED_BOT="<!-- fullsend:review-agent -->
## Review

**Head SHA:** beef123

Review from the shared vendor App."

run_test "shared-vendor-bot-identity" \
  "$(make_comment_json "${BODY_SHARED_BOT}" "fullsend-ai-review[bot]")" \
  "beef123" \
  0

# 7. Unrelated bot login should NOT match — only the org-specific or
#    shared vendor identity should be recognized.
BODY_WRONG_BOT="<!-- fullsend:review-agent -->
## Review

**Head SHA:** bad0bad

This review is from the wrong bot."

run_test "unrelated-bot-no-match" \
  "$(make_comment_json "${BODY_WRONG_BOT}" "other-org-review[bot]")" \
  "" \
  0

# 8. Shared vendor bot with a mismatched client ID should be discarded
#    by provenance validation (wrong-app path). This verifies that the
#    dual-identity matching does not bypass the provenance check.
BODY_MISMATCHED_APP="<!-- fullsend:review-agent -->
## Review

**Head SHA:** cafe456

Review from a bot with the wrong app client_id."

run_test "shared-vendor-bot-wrong-app" \
  "$(make_comment_json "${BODY_MISMATCHED_APP}" "fullsend-ai-review[bot]" "Iv1.WRONG")" \
  "" \
  0

# 9. Custom app-set identity (FULLSEND_APP_SET configured) is recognized
#    even though it differs from both ORG_NAME and the shared vendor
#    identity. This is the core fix for #5480.
BODY_CUSTOM_APP_SET="<!-- fullsend:review-agent -->
## Review

**Head SHA:** c0ffee1

Review from the configured custom app-set review bot."

run_test "custom-app-set-bot-identity" \
  "$(make_comment_json "${BODY_CUSTOM_APP_SET}" "custom-prefix-review[bot]")" \
  "c0ffee1" \
  0 \
  "custom-prefix"

# 10. A bot login that matches none of the org-specific, shared vendor,
#     or configured custom app-set identities should NOT match — exact
#     identity matching only, no wildcard bot matching.
BODY_CUSTOM_MISMATCH="<!-- fullsend:review-agent -->
## Review

**Head SHA:** bad0999

Review from a bot that doesn't match any configured identity."

run_test "custom-app-set-mismatch-no-match" \
  "$(make_comment_json "${BODY_CUSTOM_MISMATCH}" "other-prefix-review[bot]")" \
  "" \
  0 \
  "custom-prefix"

# 11. The org-specific identity still matches when FULLSEND_APP_SET is
#     configured to a different custom value — the custom identity is
#     additive, not a replacement.
BODY_ORG_STILL_MATCHES="<!-- fullsend:review-agent -->
## Review

**Head SHA:** aaaa111

Review from the org-specific bot while a custom app-set is configured."

run_test "org-bot-still-matches-with-custom-app-set" \
  "$(make_comment_json "${BODY_ORG_STILL_MATCHES}")" \
  "aaaa111" \
  0 \
  "custom-prefix"

# 12. Production format (#1031): sticky marker line, then the Head SHA wrapped
#     in an HTML comment. Body mirrors e2e/behaviour/results/review/approve.
BODY_HTML_COMMENT_SHA="<!-- fullsend:review-agent -->
<!-- **Head SHA:** 5fcdfb95cc5d61819a8e1f5bf60db024cf88b5f0 -->

## Review

No further concerns."

run_test "html-comment-wrapped-sha" \
  "$(make_comment_json "${BODY_HTML_COMMENT_SHA}")" \
  "5fcdfb95cc5d61819a8e1f5bf60db024cf88b5f0" \
  0

# 13. Legacy re-review shape (posted by pre-#9334 CLIs that folded prior
#     results): wrapped current SHA plus a collapsed history entry carrying
#     an older wrapped SHA — the current one wins.
BODY_HTML_COMMENT_SHA_HISTORY="<!-- fullsend:review-agent -->
<!-- **Head SHA:** 5429609dce9a122a2721107edb51551c8d73cc6f -->

## Review

Current findings.

<details>
<summary>Previous run</summary>

<!-- sticky:history-start -->
<!-- **Head SHA:** 1111111111111111111111111111111111111111 -->

## Review

Older findings.
<!-- sticky:history-end -->

</details>"

run_test "html-comment-sha-with-history" \
  "$(make_comment_json "${BODY_HTML_COMMENT_SHA_HISTORY}")" \
  "5429609dce9a122a2721107edb51551c8d73cc6f" \
  0

# 14. Several marked comments by the same review bot — the newest wins.
#     Every re-review run appends its own comment now that sticky comments
#     are gone (#9334), so multiple matches are the norm; a regression to
#     first-match would silently degrade every re-review to considering
#     the oldest review.
BODY_OLDER_REVIEW="<!-- fullsend:review-agent -->
## Review

**Head SHA:** aaaa111

Older review content."

BODY_NEWER_REVIEW="<!-- fullsend:review-agent -->
## Review

**Head SHA:** bbbb222

Newer review content."

run_test "multiple-marked-comments-newest-wins" \
  "$(make_comment_json "${BODY_OLDER_REVIEW}")
$(make_comment_json "${BODY_NEWER_REVIEW}")" \
  "bbbb222" \
  0

# 15. Run-scoped marker (#10277): in CI post-review posts the review
#     marker with the run's CI run ID spliced in, so the fetcher must
#     select a suffixed body exactly like a plain one.
BODY_SCOPED_MARKER="<!-- fullsend:review-agent:9876543210 -->
## Review

**Head SHA:** cafe555

Review posted by a CI run of the review bot."

run_test "run-scoped-marker-selected-like-plain" \
  "$(make_comment_json "${BODY_SCOPED_MARKER}")" \
  "cafe555" \
  0

# 16. Anchored selector: the jq pins the full plain form and the
#     run-scoped form, so the suffixed form still selects exactly like
#     the plain one under the anchored pattern, while a marker extending
#     the stem (review-agent-foo) is not fetched as a prior review — a
#     silent jq drift there would empty the prior-review lookup and read
#     the wrong head SHA into the stale-head check.
BODY_STEM_EXTENSION="<!-- fullsend:review-agent-foo -->
## Review

**Head SHA:** dead000

A different, longer review name that must not count."

run_test "anchored-selector-still-selects-run-scoped-form" \
  "$(make_comment_json "${BODY_SCOPED_MARKER}")" \
  "cafe555" \
  0

run_test "stem-extending-marker-not-fetched" \
  "$(make_comment_json "${BODY_STEM_EXTENSION}")" \
  "" \
  0

# --- Summary ---

echo ""
if [[ ${FAILURES} -gt 0 ]]; then
  echo "${FAILURES} test(s) failed"
  exit 1
fi
echo "All tests passed"
