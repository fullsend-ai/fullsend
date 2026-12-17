#!/usr/bin/env bash
# jira-poll-record-digest-test.sh — digest and workflow-contract tests for the
# Jira poll batch check.
#
# The batch check is only evidence while its stand-in workflows hand the
# batch over the way the real ones do. The contract cases below fail when the
# real hand-off changes and the stand-ins do not follow.
#
# Run from the repo root:
#   bash .github/scripts/jira-poll-record-digest-test.sh

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="${SCRIPT_DIR}/jira-poll-record-digest.sh"
WORKFLOWS="${SCRIPT_DIR}/../workflows"
TEMPLATE="${SCRIPT_DIR}/../../internal/scaffold/fullsend-repo/templates/jira-poll-per-repo.yaml"
HARNESS="${SCRIPT_DIR}/../../hack/prove-jira-poll-batch/main.go"

fail() { echo "FAIL: $*" >&2; exit 1; }
contains() { grep -Fq -- "$2" "$1" || fail "${1} does not contain ${2}"; }
digest() { printf '%s' "$1" | "${SCRIPT}"; }

# The digest is of the content, not of how the JSON is written.
want="$(digest '{"agent":"triage","event_payload":{"body":"a<b 語","n":7}}')"
[[ "${want}" =~ ^[0-9a-f]{64}$ ]] || fail "digest is not a SHA-256: ${want}"

reordered="$(digest '{
  "event_payload": {
    "n": 7,
    "body": "a<b 語"
  },
  "agent": "triage"
}')"
[[ "${reordered}" == "${want}" ]] || fail "key order and whitespace changed the digest"

escaped="$(digest '{"agent":"triage","event_payload":{"body":"a\u003cb \u8a9e","n":7}}')"
[[ "${escaped}" == "${want}" ]] || fail "escaping a character changed the digest"

changed="$(digest '{"agent":"triage","event_payload":{"body":"a<b 語","n":8}}')"
[[ "${changed}" != "${want}" ]] || fail "a changed value kept the digest"

truncated="$(digest '{"agent":"triage","event_payload":{"body":"a<b ","n":7}}')"
[[ "${truncated}" != "${want}" ]] || fail "a shortened string kept the digest"

if digest '{"agent":' >/dev/null 2>&1; then
  fail "input that is not JSON produced a digest"
fi

# The poll stand-in builds the matrix output in the real workflow's matrix
# job, which differs only in taking its runner and timeout from inputs.
matrix_job() { awk '/^  matrix:$/ { on = 1 } on && !/^    (runs-on|timeout-minutes): /' "$1"; }
real_job="$(matrix_job "${WORKFLOWS}/reusable-poll-jira.yml")"
[[ -n "${real_job}" ]] || fail "reusable-poll-jira.yml has no matrix job"
[[ "$(matrix_job "${WORKFLOWS}/jira-poll-batch-check-poll.yml")" == "${real_job}" ]] ||
  fail "the matrix job of jira-poll-batch-check-poll.yml differs from reusable-poll-jira.yml"

# Both return that job's output, and feed the job from the poll job's
# artifact under the same name.
for workflow in reusable-poll-jira.yml jira-poll-batch-check-poll.yml; do
  contains "${WORKFLOWS}/${workflow}" "value: \${{ jobs.matrix.outputs.matrix || '{\"include\":[]}' }}"
  contains "${WORKFLOWS}/${workflow}" 'dispatch_count: ${{ steps.check.outputs.count }}'
  contains "${WORKFLOWS}/${workflow}" 'name: fullsend-jira-dispatches-${{ steps.check.outputs.artifact_suffix }}'
done

# The caller hands the matrix on under the managed caller's condition.
# A file without the line gives an empty condition, so the checks below
# report it; under pipefail a bare grep miss would end the script first.
condition() { grep -F 'fromJSON(needs.poll.outputs.matrix)' "$1" | sed 's/^[[:space:]]*//' || true; }
real_condition="$(condition "${TEMPLATE}")"
[[ -n "${real_condition}" ]] || fail "jira-poll-per-repo.yaml has no dispatch condition"
[[ "$(condition "${WORKFLOWS}/jira-poll-batch-check.yml")" == "${real_condition}" ]] ||
  fail "the dispatch condition of jira-poll-batch-check.yml differs from jira-poll-per-repo.yaml"
for caller in "${TEMPLATE}" "${WORKFLOWS}/jira-poll-batch-check.yml"; do
  contains "${caller}" 'matrix: ${{ needs.poll.outputs.matrix }}'
done

# The real dispatch workflow still takes the matrix as a string input and
# makes one job of each record, which the dispatch stand-in copies.
contains "${WORKFLOWS}/reusable-dispatch.yml" 'matrix: ${{ fromJSON(inputs.matrix != '"''"' && inputs.matrix || '
contains "${WORKFLOWS}/reusable-dispatch.yml" 'EVENT_PAYLOAD: ${{ toJSON(matrix.event_payload) }}'
contains "${WORKFLOWS}/jira-poll-batch-check-dispatch.yml" 'matrix: ${{ fromJSON(inputs.matrix) }}'
contains "${WORKFLOWS}/jira-poll-batch-check-dispatch.yml" 'RECORD: ${{ toJSON(matrix) }}'

# The batch check offers exactly the harness's cases: the keys of its cases
# map and the workflow's case options are the same names. Either list being
# empty fails, so a changed layout cannot pass by comparing nothing.
harness_cases() {
  awk '/^var cases = map\[string\]batchCase[{]$/ { on = 1; next }
    on && /^}/ { exit }
    on && /^\t"[^"]+": [{]/ { split($0, f, "\""); print f[2] }' "$1" | LC_ALL=C sort
}
workflow_cases() {
  awk '/^      case:$/ { in_case = 1; next }
    in_case && /^        options:$/ { on = 1; next }
    on && /^          - / { sub(/^          - /, ""); print; next }
    on { exit }' "$1" | LC_ALL=C sort
}
want_cases="$(harness_cases "${HARNESS}")"
[[ -n "${want_cases}" ]] || fail "found no cases in the cases map of hack/prove-jira-poll-batch/main.go"
have_cases="$(workflow_cases "${WORKFLOWS}/jira-poll-batch-check.yml")"
[[ -n "${have_cases}" ]] || fail "found no case options in jira-poll-batch-check.yml"
if [[ "${have_cases}" != "${want_cases}" ]]; then
  missing="$(LC_ALL=C comm -23 <(printf '%s\n' "${want_cases}") <(printf '%s\n' "${have_cases}") | paste -sd ' ' -)"
  extra="$(LC_ALL=C comm -13 <(printf '%s\n' "${want_cases}") <(printf '%s\n' "${have_cases}") | paste -sd ' ' -)"
  fail "the case options of jira-poll-batch-check.yml differ from the cases of hack/prove-jira-poll-batch/main.go:" \
    "missing from the workflow: ${missing:-none}; not in the harness: ${extra:-none}"
fi

echo "jira poll record digest and workflow-contract tests passed"
