#!/usr/bin/env bash
# verify-published-images-test.sh — Tests for verify-published-images.sh
#
# Run from the repo root:
#   bash scripts/verify-published-images-test.sh

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="${SCRIPT_DIR}/verify-published-images.sh"
FAILURES=0

TMPDIR="$(mktemp -d)"
trap 'rm -rf "${TMPDIR}"' EXIT

REV_A="aaaa1111bbbb2222cccc3333dddd4444eeee5555"
REV_B="5555eeee4444dddd3333cccc2222bbbb1111aaaa"
RUNNER="ghcr.io/fullsend-ai/fullsend-runner:0.60.0"
CONTROL="ghcr.io/fullsend-ai/fullsend-control:0.60.0"

MOCK_BIN="${TMPDIR}/bin"
STATE="${TMPDIR}/state"
mkdir -p "${MOCK_BIN}"

# The stub skopeo answers from files in ${STUB_STATE}, keyed by the image
# reference (with "/" and ":" replaced by "_") and the architecture:
#   <key>_<arch>.json  — printed on success
#   <key>_<arch>.err   — printed to stderr, then exit 1
#   <key>_<arch>.flaky — number of calls that fail with a transient error
#                        before the stub answers normally
# It fails any call that does not ask for an anonymous linux pull.
cat >"${MOCK_BIN}/skopeo" <<'MOCKEOF'
#!/usr/bin/env bash
if [[ "$1" != "inspect" ]]; then
  echo "mock skopeo: unexpected command: $*" >&2
  exit 1
fi
shift
arch="" os="" ref="" no_creds=0 no_tags=0
while [[ $# -gt 0 ]]; do
  case "$1" in
    --no-creds) no_creds=1; shift ;;
    --no-tags) no_tags=1; shift ;;
    --override-os) os="$2"; shift 2 ;;
    --override-arch) arch="$2"; shift 2 ;;
    docker://*) ref="${1#docker://}"; shift ;;
    *) echo "mock skopeo: unexpected argument: $1" >&2; exit 1 ;;
  esac
done
if [[ "${no_creds}" -ne 1 || "${no_tags}" -ne 1 || "${os}" != "linux" || -z "${arch}" || -z "${ref}" ]]; then
  echo "mock skopeo: missing required flags" >&2
  exit 1
fi
key="${ref//\//_}"
key="${STUB_STATE}/${key//:/_}_${arch}"
echo "${ref} ${arch}" >>"${STUB_STATE}/calls"
if [[ -f "${key}.flaky" ]]; then
  n=$(cat "${key}.flaky")
  if [[ "${n}" -gt 0 ]]; then
    echo $((n - 1)) >"${key}.flaky"
    echo "Error: reading manifest 0.60.0 in ${ref}: received unexpected HTTP status: 502 Bad Gateway" >&2
    exit 1
  fi
fi
if [[ -f "${key}.err" ]]; then
  cat "${key}.err" >&2
  exit 1
fi
if [[ -f "${key}.json" ]]; then
  cat "${key}.json"
  exit 0
fi
echo "mock skopeo: no response configured for ${ref} ${arch}" >&2
exit 1
MOCKEOF
chmod +x "${MOCK_BIN}/skopeo"

# reset clears the stub's configured responses and call log.
reset() {
  rm -rf "${STATE}"
  mkdir -p "${STATE}"
  : >"${STATE}/calls"
}

key_for() {
  local ref="$1" arch="$2" key
  key="${ref//\//_}"
  echo "${STATE}/${key//:/_}_${arch}"
}

# image <ref> <arch> <reported-arch> <revision> — configure a good answer.
image() {
  local ref="$1" arch="$2" got_arch="$3" rev="$4"
  printf '{"Architecture":"%s","Os":"linux","Labels":{"org.opencontainers.image.revision":"%s","org.opencontainers.image.version":"0.60.0"}}\n' \
    "${got_arch}" "${rev}" >"$(key_for "${ref}" "${arch}").json"
}

# error <ref> <arch> <stderr> — configure a skopeo failure.
error() {
  printf '%s\n' "$3" >"$(key_for "$1" "$2").err"
}

# flaky <ref> <arch> <n> — fail the first n calls with a transient error.
flaky() {
  echo "$3" >"$(key_for "$1" "$2").flaky"
}

# good <ref> — configure a correct image on both default architectures.
good() {
  image "$1" amd64 amd64 "${REV_A}"
  image "$1" arm64 arm64 "${REV_A}"
}

# run_test runs the script with the given arguments under the stub and checks
# its exit code and that each expected substring is in the output.
#   $1 — test name
#   $2 — expected exit code
#   $3 — newline-separated expected output substrings ("" to skip)
#   $@ — arguments for the script (after the first three)
run_test() {
  local name="$1" expected_exit="$2" expected_output="$3"
  shift 3

  local actual_exit=0 output
  output=$(
    PATH="${MOCK_BIN}:${PATH}" \
      STUB_STATE="${STATE}" \
      VERIFY_IMAGES_BACKOFF_SECONDS=0 \
      bash "${SCRIPT}" "$@" 2>&1
  ) || actual_exit=$?

  if [[ "${actual_exit}" -ne "${expected_exit}" ]]; then
    echo "FAIL: ${name} — expected exit ${expected_exit}, got ${actual_exit}"
    echo "  output: ${output}"
    FAILURES=$((FAILURES + 1))
    return
  fi

  local want
  while IFS= read -r want; do
    [[ -n "${want}" ]] || continue
    if [[ "${output}" != *"${want}"* ]]; then
      echo "FAIL: ${name} — expected '${want}' not found in output"
      echo "  output: ${output}"
      FAILURES=$((FAILURES + 1))
      return
    fi
  done <<<"${expected_output}"

  echo "PASS: ${name}"
}

# assert_calls checks how many times the stub was called.
assert_calls() {
  local name="$1" expected="$2" actual
  actual=$(wc -l <"${STATE}/calls" | tr -d ' ')
  if [[ "${actual}" -ne "${expected}" ]]; then
    echo "FAIL: ${name} — expected ${expected} skopeo call(s), got ${actual}"
    FAILURES=$((FAILURES + 1))
    return
  fi
  echo "PASS: ${name}"
}

echo "=== verify-published-images tests ==="

# Both images correct on both architectures.
reset
good "${RUNNER}"
good "${CONTROL}"
run_test "pass" 0 "ok ${RUNNER} amd64 revision=${REV_A}
ok ${RUNNER} arm64 revision=${REV_A}
ok ${CONTROL} amd64 revision=${REV_A}
ok ${CONTROL} arm64 revision=${REV_A}
All 4 check(s) passed" \
  --revision "${REV_A}" "${RUNNER}" "${CONTROL}"
assert_calls "pass makes one call per ref and arch" 4

# A private or missing package: the bearer token request is refused.
reset
error "${CONTROL}" amd64 "time=\"2026-12-14T00:00:00Z\" level=fatal msg=\"Error parsing image name \\\"docker://${CONTROL}\\\": Requesting bearer token: invalid status code from registry 403 (Forbidden)\""
error "${CONTROL}" arm64 "Error: Requesting bearer token: invalid status code from registry 403 (Forbidden)"
run_test "private image (403)" 1 "FAIL ${CONTROL} (amd64): missing or private
FAIL ${CONTROL} (arm64): missing or private
2 check(s) failed" \
  --revision "${REV_A}" --retries 0 "${CONTROL}"

# A refused anonymous pull is not retried: a private package does not turn
# public within seconds.
reset
error "${CONTROL}" amd64 "Error: Requesting bearer token: invalid status code from registry 403 (Forbidden)"
run_test "private image is not retried" 1 "FAIL ${CONTROL} (amd64): missing or private" \
  --revision "${REV_A}" --retries 3 --arch amd64 "${CONTROL}"
assert_calls "private image makes one call despite --retries" 1

# Same, reported as unauthorized.
reset
error "${CONTROL}" amd64 "Error: reading manifest 0.60.0 in ghcr.io/fullsend-ai/fullsend-control: unauthorized: authentication required"
run_test "private image (unauthorized)" 1 "FAIL ${CONTROL} (amd64): missing or private" \
  --revision "${REV_A}" --retries 0 --arch amd64 "${CONTROL}"

# A tag that does not exist.
reset
error "${RUNNER}" amd64 "Error: reading manifest 0.60.0 in ghcr.io/fullsend-ai/fullsend-runner: manifest unknown"
run_test "missing tag" 1 "FAIL ${RUNNER} (amd64): missing or private: the tag does not exist" \
  --revision "${REV_A}" --retries 0 --arch amd64 "${RUNNER}"

# An index with no arm64 manifest.
reset
image "${RUNNER}" amd64 amd64 "${REV_A}"
error "${RUNNER}" arm64 "Error: choosing image instance: no image found in image index for architecture \"arm64\", variant \"\", OS \"linux\""
run_test "missing architecture" 1 "ok ${RUNNER} amd64
FAIL ${RUNNER} (arm64): wrong architecture" \
  --revision "${REV_A}" --retries 0 "${RUNNER}"

# A single-architecture image answers arm64 requests with its amd64 manifest.
reset
image "${RUNNER}" amd64 amd64 "${REV_A}"
image "${RUNNER}" arm64 amd64 "${REV_A}"
run_test "wrong architecture" 1 "FAIL ${RUNNER} (arm64): wrong architecture: image reports 'amd64', expected 'arm64'" \
  --revision "${REV_A}" "${RUNNER}"

# An image built from another commit.
reset
image "${RUNNER}" amd64 amd64 "${REV_B}"
image "${RUNNER}" arm64 arm64 "${REV_B}"
run_test "wrong revision" 1 "FAIL ${RUNNER} (amd64): wrong revision: image has '${REV_B}', expected '${REV_A}'
FAIL ${RUNNER} (arm64): wrong revision" \
  --revision "${REV_A}" "${RUNNER}"

# An image with no revision label at all.
reset
printf '{"Architecture":"amd64","Labels":null}\n' >"$(key_for "${RUNNER}" amd64).json"
run_test "missing revision label" 1 "FAIL ${RUNNER} (amd64): wrong revision: image has '', expected" \
  --revision "${REV_A}" --arch amd64 "${RUNNER}"

# A version label but no revision label: the version is not mistaken for it.
reset
printf '{"Architecture":"amd64","Labels":{"org.opencontainers.image.version":"0.60.0"}}\n' \
  >"$(key_for "${RUNNER}" amd64).json"
run_test "version label without revision label" 1 "FAIL ${RUNNER} (amd64): wrong revision: image has '', expected" \
  --revision "${REV_A}" --arch amd64 "${RUNNER}"

# Output that is not JSON.
reset
echo "not json" >"$(key_for "${RUNNER}" amd64).json"
run_test "unparseable output" 1 "FAIL ${RUNNER} (amd64): could not parse skopeo inspect output" \
  --revision "${REV_A}" --arch amd64 "${RUNNER}"

# Several refs, one failing: the others still pass and are all checked.
reset
good "${RUNNER}"
image "${CONTROL}" amd64 amd64 "${REV_A}"
image "${CONTROL}" arm64 arm64 "${REV_B}"
good "ghcr.io/fullsend-ai/fullsend-runner:latest"
run_test "several refs, one fails" 1 "ok ${RUNNER} amd64
ok ${RUNNER} arm64
ok ${CONTROL} amd64
FAIL ${CONTROL} (arm64): wrong revision
ok ghcr.io/fullsend-ai/fullsend-runner:latest arm64
1 check(s) failed" \
  --revision "${REV_A}" "${RUNNER}" "${CONTROL}" "ghcr.io/fullsend-ai/fullsend-runner:latest"
assert_calls "several refs checks every ref and arch" 6

# A transient failure right after a push, then success.
reset
good "${RUNNER}"
flaky "${RUNNER}" amd64 2
run_test "retry then success" 0 "retry 1/3: ${RUNNER} (amd64)
retry 2/3: ${RUNNER} (amd64)
ok ${RUNNER} amd64
ok ${RUNNER} arm64" \
  --revision "${REV_A}" "${RUNNER}"
assert_calls "retry then success calls skopeo again" 4

# Retries exhausted: the last error is reported.
reset
good "${RUNNER}"
flaky "${RUNNER}" amd64 5
run_test "retries exhausted" 1 "FAIL ${RUNNER} (amd64): skopeo inspect failed
502 Bad Gateway" \
  --revision "${REV_A}" --retries 2 --arch amd64 "${RUNNER}"
assert_calls "retries exhausted stops after --retries" 3

# --arch overrides the default architecture list.
reset
image "${RUNNER}" s390x s390x "${REV_A}"
run_test "--arch override" 0 "ok ${RUNNER} s390x
All 1 check(s) passed" \
  --revision "${REV_A}" --arch s390x "${RUNNER}"
assert_calls "--arch override checks only that arch" 1

# Usage errors.
reset
run_test "missing --revision" 2 "usage:" "${RUNNER}"
run_test "missing image ref" 2 "usage:" --revision "${REV_A}"
run_test "short revision" 2 "full 40-character commit SHA" --revision "aaaa111" "${RUNNER}"
run_test "bad --retries" 2 "--retries must be a whole number" --revision "${REV_A}" --retries x "${RUNNER}"
run_test "unknown option" 2 "unknown option" --revision "${REV_A}" --bogus "${RUNNER}"
assert_calls "usage errors never call skopeo" 0

echo
if [[ "${FAILURES}" -gt 0 ]]; then
  echo "${FAILURES} test(s) failed"
  exit 1
fi
echo "All tests passed"
