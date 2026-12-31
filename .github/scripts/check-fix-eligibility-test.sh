#!/usr/bin/env bash
# check-fix-eligibility-test.sh — Tests for check-fix-eligibility.sh
#
# Run from the repo root:
#   bash .github/scripts/check-fix-eligibility-test.sh

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="${SCRIPT_DIR}/check-fix-eligibility.sh"
FAILURES=0

TMPDIR="$(mktemp -d)"
trap 'rm -rf "${TMPDIR}"' EXIT

# build_mock creates a mock gh binary that returns preconfigured PR JSON.
#   $1 — is_bot value (true/false/null)
#   $2 — login value
#   $3 — comma-separated labels (optional)
build_mock() {
  local is_bot="$1" login="$2" labels="${3:-}"
  local mock_bin="${TMPDIR}/bin"

  rm -rf "${mock_bin}"
  mkdir -p "${mock_bin}"

  local labels_json="[]"
  if [[ -n "${labels}" ]]; then
    labels_json=$(printf '%s' "${labels}" | jq -R 'split(",")')
  fi

  local json
  json=$(jq -n \
    --argjson is_bot "${is_bot}" \
    --arg login "${login}" \
    --argjson labels "${labels_json}" \
    '{labels: $labels, is_bot: $is_bot, login: $login}')

  printf '%s' "${json}" > "${TMPDIR}/pr-json.txt"
  printf '%s' "${TMPDIR}/pr-json.txt" > "${TMPDIR}/pr-json-path"

  cat > "${mock_bin}/gh" <<'MOCKEOF'
#!/usr/bin/env bash
MOCK_DIR="$(cd "$(dirname "$0")/.." && pwd)"
PR_JSON_FILE="$(cat "${MOCK_DIR}/pr-json-path")"
if [[ "$1" == "pr" && "$2" == "view" ]]; then
  shift 2
  json_arg="" jq_arg=""
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --repo) shift ;;
      --json) shift; json_arg="$1" ;;
      --jq)   shift; jq_arg="$1" ;;
      *)      ;;
    esac
    shift
  done
  if [[ "${json_arg}" != "labels,author" ]]; then
    echo "mock gh: unexpected --json arg: ${json_arg}" >&2
    exit 1
  fi
  if [[ "${jq_arg}" != '{labels: [.labels[].name], is_bot: .author.is_bot, login: .author.login}' ]]; then
    echo "mock gh: unexpected --jq arg: ${jq_arg}" >&2
    exit 1
  fi
  cat "${PR_JSON_FILE}"
  exit 0
fi
echo "unexpected gh call: $*" >&2
exit 1
MOCKEOF

  chmod +x "${mock_bin}/gh"

  echo "${mock_bin}"
}

# run_test runs the eligibility script with mocked PR data and asserts exit code
# and (optionally) annotation text.
#   $1 — test name
#   $2 — expected exit code
#   $3 — is_bot value
#   $4 — login value
#   $5 — trigger source
#   $6 — labels (optional, comma-separated)
#   $7 — expected annotation substring (optional)
#   $8 — FULLSEND_APP_SET override (optional)
#   $9 — expected policy_skip when it is not implied by the exit code.
#        A policy skip exits 0 and sets policy_skip=true.
run_test() {
  local name="$1" expected_exit="$2" is_bot="$3" login="$4" trigger="$5" labels="${6:-}" expected_annotation="${7:-}" app_set="${8:-}"
  local mock_bin
  mock_bin=$(build_mock "${is_bot}" "${login}" "${labels}")

  : > "${TMPDIR}/eligibility-output"

  local actual_exit=0 output
  output=$(PATH="${mock_bin}:${PATH}" \
    TRIGGER_SOURCE="${trigger}" \
    PR_NUM="123" \
    SOURCE_REPO="org/repo" \
    GH_TOKEN="fake" \
    FULLSEND_APP_SET="${app_set}" \
    GITHUB_OUTPUT="${TMPDIR}/eligibility-output" \
    bash "${SCRIPT}" 2>&1) || actual_exit=$?

  if [[ "${actual_exit}" -ne "${expected_exit}" ]]; then
    echo "FAIL: ${name} — expected exit ${expected_exit}, got ${actual_exit}"
    FAILURES=$((FAILURES + 1))
    return
  fi

  if [[ -n "${expected_annotation}" ]] && [[ "${output}" != *"${expected_annotation}"* ]]; then
    echo "FAIL: ${name} — expected annotation '${expected_annotation}' not found in output"
    FAILURES=$((FAILURES + 1))
    return
  fi

  # $9 overrides the exit-code guess. A policy skip exits 0 and still
  # sets policy_skip=true; an operational failure exits 1 with false.
  local expected_policy="${9:-}" actual_policy
  if [[ -z "${expected_policy}" ]]; then
    expected_policy=false
    if [[ "${expected_exit}" -eq 1 ]]; then
      expected_policy=true
    fi
  fi
  actual_policy="$(grep '^policy_skip=' "${TMPDIR}/eligibility-output" | tail -n 1 || true)"
  if [[ "${actual_policy}" != "policy_skip=${expected_policy}" ]]; then
    echo "FAIL: ${name} — expected final policy_skip=${expected_policy} output"
    FAILURES=$((FAILURES + 1))
    return
  fi

  echo "PASS: ${name}"
}

echo "=== check-fix-eligibility tests ==="

# Human trigger always proceeds (exit 0)
run_test "human trigger skips gate" 0 "false" "some-user" "human-user"

# Human trigger ignores fullsend-no-fix label (exit 0)
run_test "human trigger ignores no-fix label" 0 "false" "some-user" "human-user" "fullsend-no-fix"

# Human trigger ignores both labels (exit 0)
run_test "human trigger ignores both labels" 0 "false" "some-user" "human-user" "fullsend-no-fix,fullsend-fix"

# Coder bot PR auto-fixes (exit 0)
run_test "coder bot auto-fixes" 0 "true" "app/fullsend-ai-coder" "review-bot[bot]"

# Custom app-set coder bot auto-fixes without requiring fullsend-fix.
run_test "custom app-set coder bot auto-fixes" 0 "true" "app/custom-prefix-coder" "custom-prefix-review[bot]" "" "" "custom-prefix"

# A different app-set coder remains gated by the fullsend-fix label.
run_test "different app-set coder without label skipped" 0 "true" "app/other-prefix-coder" "custom-prefix-review[bot]" "" "lacks 'fullsend-fix' label" "custom-prefix" true

# Human-authored PR without label is skipped (exit 0, policy_skip=true)
run_test "human PR without label skipped" 0 "false" "some-user" "review-bot[bot]" "" "lacks 'fullsend-fix' label" "" true

# Human-authored PR with fullsend-fix label proceeds (exit 0)
run_test "human PR with label proceeds" 0 "false" "some-user" "review-bot[bot]" "fullsend-fix"

# Other bot (renovate) without label is skipped (exit 0, policy_skip=true)
run_test "renovate bot without label skipped" 0 "true" "app/renovate-fullsend" "review-bot[bot]" "" "lacks 'fullsend-fix' label" "" true

# Other bot (renovate) with label proceeds (exit 0)
run_test "renovate bot with label proceeds" 0 "true" "app/renovate-fullsend" "review-bot[bot]" "fullsend-fix"

# fullsend-no-fix label blocks even coder bot (exit 0, policy_skip=true)
run_test "no-fix label blocks coder bot" 0 "true" "app/fullsend-ai-coder" "review-bot[bot]" "fullsend-no-fix" "has a stop label" "" true

# fullsend-no-fix takes priority over fullsend-fix (exit 0, policy_skip=true)
run_test "no-fix priority over fix label" 0 "true" "app/fullsend-ai-coder" "review-bot[bot]" "fullsend-no-fix,fullsend-fix" "has a stop label" "" true

# Both stop spellings win over either opt-in, including mixed installations.
for stop_label in fullsend-no-fix fs:fix:no-fix; do
  for opt_in_label in fullsend-fix fs:fix:opt-in; do
    run_test "${stop_label} overrides ${opt_in_label}" 0 "false" "some-user" "review-bot[bot]" "${stop_label},${opt_in_label}" "has a stop label" "" true
    run_test "human command bypasses ${stop_label} with ${opt_in_label}" 0 "false" "some-user" "human-user" "${stop_label},${opt_in_label}"
  done
  run_test "${stop_label} blocks coder bot" 0 "true" "app/fullsend-ai-coder" "review-bot[bot]" "${stop_label}" "has a stop label" "" true
done
run_test "canonical opt-in admits human PR" 0 "false" "some-user" "review-bot[bot]" "fs:fix:opt-in"
run_test "canonical opt-in admits other bot PR" 0 "true" "app/renovate-fullsend" "review-bot[bot]" "fs:fix:opt-in"

# null is_bot (old gh CLI) without label is skipped (exit 0, policy_skip=true)
run_test "null is_bot without label skipped" 0 "null" "app/fullsend-ai-coder" "review-bot[bot]" "" "lacks 'fullsend-fix' label" "" true

# null is_bot (old gh CLI) with fullsend-fix label proceeds (exit 0)
run_test "null is_bot with label proceeds" 0 "null" "app/fullsend-ai-coder" "review-bot[bot]" "fullsend-fix" "did not return is_bot field"

# is_bot=false with coder login (login alone doesn't bypass label gate)
run_test "false is_bot coder login without label skipped" 0 "false" "app/fullsend-ai-coder" "review-bot[bot]" "" "lacks 'fullsend-fix' label" "" true

# is_bot=false with coder login and label proceeds (exit 0)
run_test "false is_bot coder login with label proceeds" 0 "false" "app/fullsend-ai-coder" "review-bot[bot]" "fullsend-fix"

# gh pr view failure (network error / invalid token) emits ::error:: and exits 1
run_test_gh_failure() {
  local mock_bin="${TMPDIR}/bin-fail"
  rm -rf "${mock_bin}"
  mkdir -p "${mock_bin}"

  cat > "${mock_bin}/gh" <<'MOCKEOF'
#!/usr/bin/env bash
if [[ "$1" == "pr" && "$2" == "view" ]]; then
  echo "gh: Could not resolve to a PullRequest" >&2
  exit 1
fi
echo "unexpected gh call: $*" >&2
exit 1
MOCKEOF
  chmod +x "${mock_bin}/gh"

  local actual_exit=0 output
  output=$(PATH="${mock_bin}:${PATH}" \
    TRIGGER_SOURCE="review-bot[bot]" \
    PR_NUM="999" \
    SOURCE_REPO="org/repo" \
    GH_TOKEN="fake" \
    GITHUB_OUTPUT="${TMPDIR}/eligibility-output" \
    bash "${SCRIPT}" 2>&1) || actual_exit=$?

  if [[ "${actual_exit}" -ne 1 ]]; then
    echo "FAIL: gh pr view failure — expected exit 1, got ${actual_exit}"
    FAILURES=$((FAILURES + 1))
    return
  fi

  if [[ "${output}" != *"::error::Failed to fetch PR info"* ]]; then
    echo "FAIL: gh pr view failure — expected ::error:: annotation not found in output"
    FAILURES=$((FAILURES + 1))
    return
  fi

  local actual_policy
  actual_policy="$(grep '^policy_skip=' "${TMPDIR}/eligibility-output" | tail -n 1 || true)"
  if [[ "${actual_policy}" != "policy_skip=false" ]]; then
    echo "FAIL: gh pr view failure — expected final policy_skip=false output"
    FAILURES=$((FAILURES + 1))
    return
  fi

  echo "PASS: gh pr view failure"
}
run_test_gh_failure

echo ""
if [[ "${FAILURES}" -gt 0 ]]; then
  echo "${FAILURES} test(s) FAILED"
  exit 1
else
  echo "All tests passed"
fi
