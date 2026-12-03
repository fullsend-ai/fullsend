#!/usr/bin/env bash
# check-review-schema-pin-test.sh — Tests for check-review-schema-pin.sh
#
# Run from the repo root:
#   bash scripts/check-review-schema-pin-test.sh

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="${SCRIPT_DIR}/check-review-schema-pin.sh"
FAILURES=0

TMPDIR="$(mktemp -d)"
trap 'rm -rf "${TMPDIR}"' EXIT

# build_pin writes a pin file.
#   $1 — commit (or "invalid")
build_pin() {
  local commit="$1"
  local dir
  dir="$(mktemp -d "${TMPDIR}/pin.XXXXXX")"

  if [[ "${commit}" == "invalid" ]]; then
    commit="not-a-sha"
  fi

  cat > "${dir}/review-result.schema.pin" <<EOF
repo=fullsend-ai/agents
commit=${commit}
path=schemas/review-result.schema.json
EOF
  echo "${dir}/review-result.schema.pin"
}

# write_schema writes the vendored schema and echoes its path.
#   $1 — JSON content
write_schema() {
  local content="$1"
  local dir="${TMPDIR}/schema"
  rm -rf "${dir}"
  mkdir -p "${dir}"
  printf '%s' "${content}" > "${dir}/review-result.schema.json"
  echo "${dir}/review-result.schema.json"
}

# build_mock creates a mock gh that prints content for any api call.
#   $1 — content file to print
#   $2 — "fail" to simulate an API error (optional)
build_mock() {
  local content_file="$1"
  local fail_mode="${2:-}"
  local mock_bin="${TMPDIR}/bin"

  rm -rf "${mock_bin}"
  mkdir -p "${mock_bin}"

  cat > "${mock_bin}/gh" <<MOCKEOF
#!/usr/bin/env bash
if [[ "\${1:-}" == "api" ]]; then
  if [[ "${fail_mode}" == "fail" ]]; then
    echo "gh: API error" >&2
    exit 1
  fi
  cat "${content_file}"
  exit 0
fi
echo "mock gh: unexpected command: \$*" >&2
exit 1
MOCKEOF

  chmod +x "${mock_bin}/gh"
  echo "${mock_bin}"
}

# run_test runs the check script and asserts exit code and output.
#   $1 — test name
#   $2 — expected exit code
#   $3 — pin path
#   $4 — schema path
#   $5 — mock content file
#   $6 — expected output substring (optional)
#   $7 — mock fail mode (optional, "fail")
run_test() {
  local name="$1" expected_exit="$2" pin="$3" schema="$4" content="$5"
  local expected_output="${6:-}" fail_mode="${7:-}"

  local mock_bin
  mock_bin="$(build_mock "${content}" "${fail_mode}")"

  local actual_exit=0 output
  output=$(
    PATH="${mock_bin}:${PATH}" \
    REVIEW_SCHEMA_PIN="${pin}" \
    REVIEW_SCHEMA_PATH="${schema}" \
    GH_TOKEN="fake" \
    bash "${SCRIPT}" 2>&1
  ) || actual_exit=$?

  if [[ "${actual_exit}" -ne "${expected_exit}" ]]; then
    echo "FAIL: ${name} — expected exit ${expected_exit}, got ${actual_exit}"
    echo "  output: ${output}"
    FAILURES=$((FAILURES + 1))
    return
  fi

  if [[ -n "${expected_output}" ]] && [[ "${output}" != *"${expected_output}"* ]]; then
    echo "FAIL: ${name} — expected '${expected_output}' not found in output"
    echo "  output: ${output}"
    FAILURES=$((FAILURES + 1))
    return
  fi

  echo "PASS: ${name}"
}

echo "=== check-review-schema-pin tests ==="

VENDORED='{"title":"Review Agent Result","action":{"enum":["approve","comment"]},"required":["action"]}'

# Upstream is the same document with different spacing and key order — no drift.
pin="$(build_pin "cec09212b99fcd78bf7afc7637d8fe0b2007e109")"
schema="$(write_schema "${VENDORED}")"
reformatted='{
  "required": ["action"],
  "action": { "enum": ["approve", "comment"] },
  "title": "Review Agent Result"
}'
upstream_file="${TMPDIR}/upstream-same.json"
printf '%s' "${reformatted}" > "${upstream_file}"
run_test "upstream matches semantically" 0 "${pin}" "${schema}" "${upstream_file}" "pin is current"

# Upstream added an enum value — drift.
upstream_drift="${TMPDIR}/upstream-drift.json"
printf '%s' '{"title":"Review Agent Result","action":{"enum":["approve","comment","request-changes"]},"required":["action"]}' > "${upstream_drift}"
run_test "upstream drift is reported" 1 "${pin}" "${schema}" "${upstream_drift}" "schema drift"

# Missing pin file.
run_test "missing pin file" 1 "${TMPDIR}/does-not-exist.pin" "${schema}" "${upstream_file}" "pin file not found"

# Invalid commit in the pin.
bad_pin="$(build_pin "invalid")"
run_test "invalid commit" 1 "${bad_pin}" "${schema}" "${upstream_file}" "invalid commit"

# gh API failure.
run_test "gh api failure" 1 "${pin}" "${schema}" "${upstream_file}" "Failed to fetch" "fail"

# Missing vendored schema.
run_test "missing vendored schema" 1 "${pin}" "${TMPDIR}/does-not-exist.json" "${upstream_file}" "Vendored review-result schema not found"

if [[ "${FAILURES}" -ne 0 ]]; then
  echo "${FAILURES} test(s) failed"
  exit 1
fi

echo "All check-review-schema-pin tests passed"
