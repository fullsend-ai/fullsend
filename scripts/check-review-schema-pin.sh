#!/usr/bin/env bash
# check-review-schema-pin.sh — Report drift between the vendored review-result
# schema and the upstream copy at the pinned commit.
#
# The jsonsanitize tests validate their output against a vendored copy of
# fullsend-ai/agents schemas/review-result.schema.json. If that upstream file
# changes (a new enum value, a new required member) the tests keep passing
# against a stale copy, so this check compares the vendored file with the
# upstream content at the commit recorded in the pin file.
#
# Exits 0 when the two documents are equal as JSON (formatting and key order are
# ignored), and exits 1 on drift, an unreadable or malformed pin, or a fetch
# error.
#
# Inputs (env vars):
#   REVIEW_SCHEMA_PIN  — pin file (default: internal/security/testdata/review-result.schema.pin)
#   REVIEW_SCHEMA_PATH — vendored schema (default: internal/security/testdata/review-result.schema.json)
#
# Requires: gh (authenticated with read access to the repo in the pin) and jq.

set -euo pipefail

PIN="${REVIEW_SCHEMA_PIN:-internal/security/testdata/review-result.schema.pin}"
SCHEMA="${REVIEW_SCHEMA_PATH:-internal/security/testdata/review-result.schema.json}"

fail() {
  echo "::error::${1//::/}"
  exit 1
}

[[ -f "${PIN}" ]] || fail "Review-result schema pin file not found: ${PIN}"
[[ -f "${SCHEMA}" ]] || fail "Vendored review-result schema not found: ${SCHEMA}"

repo="" commit="" path=""
while IFS='=' read -r key value; do
  case "${key}" in
    repo) repo="${value}" ;;
    commit) commit="${value}" ;;
    path) path="${value}" ;;
    *) ;;
  esac
done < <(grep -vE '^[[:space:]]*(#|$)' "${PIN}")

[[ -n "${repo}" ]] || fail "Pin file ${PIN} has no repo="
[[ -n "${path}" ]] || fail "Pin file ${PIN} has no path="
[[ "${commit}" =~ ^[a-f0-9]{40}$ ]] || fail "Pin file ${PIN} has an invalid commit: ${commit:-<empty>}"

if ! jq -e . "${SCHEMA}" >/dev/null 2>&1; then
  fail "Vendored review-result schema is not valid JSON: ${SCHEMA}"
fi

upstream="$(mktemp)"
trap 'rm -f "${upstream}"' EXIT

if ! gh api -H "Accept: application/vnd.github.raw" \
  "repos/${repo}/contents/${path}?ref=${commit}" > "${upstream}" 2>/dev/null; then
  fail "Failed to fetch ${repo}/${path} at ${commit}"
fi

if ! jq -e . "${upstream}" >/dev/null 2>&1; then
  fail "Upstream ${repo}/${path} at ${commit} is not valid JSON"
fi

# Compare the documents semantically: a re-vendored file may be reformatted or
# have its keys reordered without drifting from upstream.
if diff <(jq -S . "${upstream}") <(jq -S . "${SCHEMA}") >/dev/null; then
  echo "::notice::review-result schema pin is current: ${repo}/${path}@${commit}"
  exit 0
fi

fail "review-result schema drift: ${SCHEMA} differs from ${repo}/${path}@${commit}; re-vendor the schema and update ${PIN}"
