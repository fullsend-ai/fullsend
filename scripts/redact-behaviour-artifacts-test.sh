#!/usr/bin/env bash
# redact-behaviour-artifacts-test.sh — Tests for redact-behaviour-artifacts.sh
#
# Run from repo root: bash scripts/redact-behaviour-artifacts-test.sh

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REDACT_SCRIPT="${SCRIPT_DIR}/redact-behaviour-artifacts.sh"
FAILURES=0

TMPDIR="$(mktemp -d)"
trap 'rm -rf "${TMPDIR}"' EXIT

# Build secret-like literals at runtime so pre-commit detect-private-key and secret
# scanners do not see contiguous token/PEM patterns in the repository.
fake_ghp_token() {
  printf '%s%s' "gh" "p_${1}"
}

fake_pem_block() {
  local kind="$1"
  local payload="$2"
  printf '%s\n' \
    "$(printf '%s %s %s-----' '-----BEGIN' "${kind}" 'PRIVATE KEY')" \
    "${payload}" \
    "$(printf '%s %s %s-----' '-----END' "${kind}" 'PRIVATE KEY')"
}

fake_pgp_block() {
  local payload="$1"
  printf '%s\n' \
    "$(printf '%s %s %s %s-----' '-----BEGIN' 'PGP' 'PRIVATE KEY' 'BLOCK')" \
    "${payload}" \
    "$(printf '%s %s %s %s-----' '-----END' 'PGP' 'PRIVATE KEY' 'BLOCK')"
}

run_test() {
  local test_name="$1"
  local must_not_contain="$2"
  local must_contain="${3:-}"

  local actual
  actual="$(<"${TMPDIR}/artifact.log")"

  if [ -n "${must_not_contain}" ] && echo "${actual}" | grep -qF "${must_not_contain}"; then
    echo "FAIL: ${test_name}"
    echo "  sanitized output still contains: '${must_not_contain}'"
    FAILURES=$((FAILURES + 1))
    return
  fi

  if [ -n "${must_contain}" ] && ! echo "${actual}" | grep -qF "${must_contain}"; then
    echo "FAIL: ${test_name}"
    echo "  expected to find: '${must_contain}'"
    FAILURES=$((FAILURES + 1))
    return
  fi

  echo "PASS: ${test_name}"
}

run_redaction() {
  rm -rf "${TMPDIR}/artifacts"
  mkdir -p "${TMPDIR}/artifacts"
  cp "${TMPDIR}/artifact.log" "${TMPDIR}/artifacts/artifact.log"
  ARTIFACT_DIR="${TMPDIR}/artifacts" bash "${REDACT_SCRIPT}" >/dev/null
  cp "${TMPDIR}/artifacts/artifact.log" "${TMPDIR}/artifact.log"
}

run_redaction_on_tree() {
  ARTIFACT_DIR="${TMPDIR}/artifacts" bash "${REDACT_SCRIPT}" >/dev/null
}

# The comparison with the behaviour plan reads these after redaction.
rm -rf "${TMPDIR}/artifacts"
mkdir -p "${TMPDIR}/artifacts"
row='{"suite":"behaviour","attempt":1,"row":"features/dispatch/dispatch.feature:31","status":"fail","class":"infrastructure","at":1798525167114}
{"suite":"behaviour","attempt":1,"status":"run","at":1798525167110,"run":{"environment":"dev","event_name":"merge_group","repository":"fullsend-ai/fullsend","run_attempt":"1","run_id":"52469500564","sha":"50117fb4700000000000000000000000000000ab","workflow":"E2E"}}'
printf '%s\n' "${row}" >"${TMPDIR}/artifacts/observations.jsonl"
run_redaction_on_tree
cp "${TMPDIR}/artifacts/observations.jsonl" "${TMPDIR}/artifact.log"
run_test "keeps-observed-rows" "REDACTED" "${row}"

echo "==> PEM block redaction"
cat >"${TMPDIR}/artifact.log" <<EOF
before
$(fake_pem_block "RSA" "MIIEowIBAAKCAQEAfake")
after
EOF
run_redaction
run_test "redacts-rsa-pem-block" "MIIEowIBAAKCAQEAfake" "[REDACTED PRIVATE KEY]"

cat >"${TMPDIR}/artifact.log" <<EOF
$(fake_pgp_block "lQOYBCA")
EOF
run_redaction
run_test "redacts-pgp-pem-block" "lQOYBCA" "[REDACTED PRIVATE KEY]"

echo "==> Token pattern redaction"
TOKEN="$(fake_ghp_token "abcdefghijklmnopqrstuvwxyz1234567890")"
cat >"${TMPDIR}/artifact.log" <<EOF
auth failed with ${TOKEN}
EOF
run_redaction
run_test "redacts-ghp-token" "${TOKEN}"

cat >"${TMPDIR}/artifact.log" <<EOF
remote: https://x-access-token:ghp_secret@github.com/org/repo.git
EOF
run_redaction
run_test "redacts-access-token-url" "ghp_secret"

cat >"${TMPDIR}/artifact.log" <<'EOF'
Authorization: Bearer abcdefghij+/=TOKENVALUE
keep sentinel line two
EOF
run_redaction
run_test "redacts-bearer-base64-chars" "abcdefghij+/=TOKENVALUE" "keep sentinel line two"

echo "==> Literal secret redaction"
cat >"${TMPDIR}/artifact.log" <<'EOF'
dumped literal-secret-pem-value in log
Normal log line: assertion failed at step 3
EOF
mkdir -p "${TMPDIR}/artifacts"
cp "${TMPDIR}/artifact.log" "${TMPDIR}/artifacts/artifact.log"
ARTIFACT_DIR="${TMPDIR}/artifacts" TEST_CODER_PEM="literal-secret-pem-value" bash "${REDACT_SCRIPT}" >/dev/null
cp "${TMPDIR}/artifacts/artifact.log" "${TMPDIR}/artifact.log"
run_test "redacts-literal-env-secret" "literal-secret-pem-value" "Normal log line: assertion failed at step 3"

cat >"${TMPDIR}/artifact.log" <<'EOF'
dumped literal-secret\value in log
EOF
mkdir -p "${TMPDIR}/artifacts"
cp "${TMPDIR}/artifact.log" "${TMPDIR}/artifacts/artifact.log"
ARTIFACT_DIR="${TMPDIR}/artifacts" TEST_CODER_PEM='literal-secret\value' bash "${REDACT_SCRIPT}" >/dev/null
cp "${TMPDIR}/artifacts/artifact.log" "${TMPDIR}/artifact.log"
run_test "redacts-literal-backslash-secret" 'literal-secret\value'

cat >"${TMPDIR}/artifact.log" <<'EOF'
named tunnel api literal-tunnel-api-value in log
EOF
mkdir -p "${TMPDIR}/artifacts"
cp "${TMPDIR}/artifact.log" "${TMPDIR}/artifacts/artifact.log"
ARTIFACT_DIR="${TMPDIR}/artifacts" CLOUDFLARE_TUNNEL_API_TOKEN="literal-tunnel-api-value" bash "${REDACT_SCRIPT}" >/dev/null
cp "${TMPDIR}/artifacts/artifact.log" "${TMPDIR}/artifact.log"
run_test "redacts-cloudflare-tunnel-api-token" "literal-tunnel-api-value" "named tunnel api [REDACTED] in log"

cat >"${TMPDIR}/artifact.log" <<'EOF'
deployed as runner@fake-proj.iam.example in fake-proj today
EOF
mkdir -p "${TMPDIR}/artifacts"
cp "${TMPDIR}/artifact.log" "${TMPDIR}/artifacts/artifact.log"
ARTIFACT_DIR="${TMPDIR}/artifacts" E2E_GCP_PROJECT_ID="fake-proj" E2E_GCP_SERVICE_ACCOUNT="runner@fake-proj.iam.example" bash "${REDACT_SCRIPT}" >/dev/null
cp "${TMPDIR}/artifacts/artifact.log" "${TMPDIR}/artifact.log"
run_test "redacts-secret-containing-another-secret" "runner@" "deployed as [REDACTED] in [REDACTED] today"

cat >"${TMPDIR}/artifact.log" <<'EOF'
start literal-api-value mid fakekeybodyline2 then literal-write-pat end
EOF
mkdir -p "${TMPDIR}/artifacts"
cp "${TMPDIR}/artifact.log" "${TMPDIR}/artifacts/artifact.log"
ARTIFACT_DIR="${TMPDIR}/artifacts" CLOUDFLARE_API_TOKEN="literal-api-value" TEST_ACTOR_WRITE_PAT="literal-write-pat" \
  TEST_CODER_PEM="$(fake_pem_block "RSA" $'fakekeybodyline1\nfakekeybodyline2')" bash "${REDACT_SCRIPT}" >/dev/null
cp "${TMPDIR}/artifacts/artifact.log" "${TMPDIR}/artifact.log"
run_test "redacts-several-secrets-on-one-line" "literal-" "start [REDACTED] mid [REDACTED] then [REDACTED] end"

echo "==> Compressed artifact redaction"
rm -rf "${TMPDIR}/artifacts"
mkdir -p "${TMPDIR}/artifacts"
TOKEN="$(fake_ghp_token "abcdefghijklmnopqrstuvwxyz1234567890")"
printf 'token=%s\n' "${TOKEN}" >"${TMPDIR}/artifacts/secret.log"
gzip -c "${TMPDIR}/artifacts/secret.log" >"${TMPDIR}/artifacts/secret.log.gz"
rm -f "${TMPDIR}/artifacts/secret.log"
run_redaction_on_tree
gunzip -c "${TMPDIR}/artifacts/secret.log.gz" >"${TMPDIR}/artifact.log"
run_test "redacts-gzip-log" "${TOKEN}"

rm -rf "${TMPDIR}/artifacts"
mkdir -p "${TMPDIR}/artifacts/inner"
printf 'leaked literal-secret-pem-value here\n' >"${TMPDIR}/artifacts/inner/nested.log"
(
  cd "${TMPDIR}/artifacts/inner"
  zip -qr "../bundle.zip" nested.log
)
rm -rf "${TMPDIR}/artifacts/inner"
ARTIFACT_DIR="${TMPDIR}/artifacts" TEST_CODER_PEM="literal-secret-pem-value" bash "${REDACT_SCRIPT}" >/dev/null
mkdir -p "${TMPDIR}/unzipped"
unzip -q "${TMPDIR}/artifacts/bundle.zip" -d "${TMPDIR}/unzipped"
cp "${TMPDIR}/unzipped/nested.log" "${TMPDIR}/artifact.log"
run_test "redacts-zip-nested-log" "literal-secret-pem-value"

rm -rf "${TMPDIR}/artifacts" "${TMPDIR}/unzipped"
mkdir -p "${TMPDIR}/artifacts/inner"
printf 'leaked literal-secret-pem-value here\n' >"${TMPDIR}/artifacts/inner/nested.log"
tar -czf "${TMPDIR}/artifacts/bundle.tar.gz" -C "${TMPDIR}/artifacts/inner" nested.log
rm -rf "${TMPDIR}/artifacts/inner"
ARTIFACT_DIR="${TMPDIR}/artifacts" TEST_CODER_PEM="literal-secret-pem-value" bash "${REDACT_SCRIPT}" >/dev/null
mkdir -p "${TMPDIR}/unzipped"
tar -xzf "${TMPDIR}/artifacts/bundle.tar.gz" -C "${TMPDIR}/unzipped"
cp "${TMPDIR}/unzipped/nested.log" "${TMPDIR}/artifact.log"
run_test "redacts-tar-gz-nested-log" "literal-secret-pem-value"

echo "==> Encrypted/opaque artifact handling"
rm -rf "${TMPDIR}/artifacts" "${TMPDIR}/unzipped"
mkdir -p "${TMPDIR}/artifacts"
printf 'opaque-binary-secret' >"${TMPDIR}/artifacts/payload.gpg"
run_redaction_on_tree
cp "${TMPDIR}/artifacts/payload.gpg" "${TMPDIR}/artifact.log"
run_test "stubs-encrypted-artifact" "opaque-binary-secret" "[REDACTED OPAQUE CONTENT]"

rm -rf "${TMPDIR}/artifacts"
mkdir -p "${TMPDIR}/artifacts"
printf 'GIF89a' >"${TMPDIR}/artifacts/exfil.gif"
printf '%s' "$(printf 'fake-secret-payload' | base64)" >>"${TMPDIR}/artifacts/exfil.gif"
run_redaction_on_tree
cp "${TMPDIR}/artifacts/exfil.gif" "${TMPDIR}/artifact.log"
run_test "stubs-fake-media-artifact" "fake-secret-payload" "[REDACTED OPAQUE CONTENT]"

echo "==> Adversarial and edge-case handling"
rm -rf "${TMPDIR}/artifacts" "${TMPDIR}/unzipped"
mkdir -p "${TMPDIR}/artifacts"
PEM_BODY="MIIEowIBAAKCAQEAfakebodyline"
cat >"${TMPDIR}/artifacts/artifact.log" <<EOF
keep this sentinel line
${PEM_BODY}
EOF
ARTIFACT_DIR="${TMPDIR}/artifacts" TEST_CODER_PEM="$(fake_pem_block "RSA" "${PEM_BODY}")" bash "${REDACT_SCRIPT}" >/dev/null
cp "${TMPDIR}/artifacts/artifact.log" "${TMPDIR}/artifact.log"
run_test "redacts-multiline-pem-body-line" "${PEM_BODY}" "keep this sentinel line"

rm -rf "${TMPDIR}/artifacts"
mkdir -p "${TMPDIR}/artifacts"
printf '{"key":"%s"}\n' "$(fake_pem_block "RSA" "inlinejsonfake" | tr '\n' ' ')" >"${TMPDIR}/artifacts/embedded.json"
printf 'keep sentinel after json pem\n' >>"${TMPDIR}/artifacts/embedded.json"
run_redaction_on_tree
cp "${TMPDIR}/artifacts/embedded.json" "${TMPDIR}/artifact.log"
run_test "redacts-one-line-json-pem" "inlinejsonfake" "keep sentinel after json pem"

rm -rf "${TMPDIR}/artifacts"
mkdir -p "${TMPDIR}/artifacts"
printf 'root:%s:0:0:root:/root:/bin/bash\n' 'x' >"${TMPDIR}/passwd-sample"
ln -sf "${TMPDIR}/passwd-sample" "${TMPDIR}/artifacts/leak.log"
run_redaction_on_tree
cp "${TMPDIR}/artifacts/leak.log" "${TMPDIR}/artifact.log"
run_test "stubs-top-level-symlink" "root:x:0:0" "[REDACTED OPAQUE CONTENT]"

rm -rf "${TMPDIR}/artifacts" "${TMPDIR}/unzipped"
mkdir -p "${TMPDIR}/artifacts/inner"
printf 'leaked literal-secret-pem-value here\nkeep zip sentinel\n' >"${TMPDIR}/artifacts/inner/nested.log"
(
  cd "${TMPDIR}/artifacts/inner"
  zip -qr "../bundle.zip" nested.log
)
rm -rf "${TMPDIR}/artifacts/inner"
(
  cd "${TMPDIR}"
  ARTIFACT_DIR=artifacts TEST_CODER_PEM="literal-secret-pem-value" bash "${REDACT_SCRIPT}" >/dev/null
)
mkdir -p "${TMPDIR}/unzipped"
unzip -q "${TMPDIR}/artifacts/bundle.zip" -d "${TMPDIR}/unzipped"
cp "${TMPDIR}/unzipped/nested.log" "${TMPDIR}/artifact.log"
run_test "redacts-zip-with-relative-artifact-dir" "literal-secret-pem-value" "keep zip sentinel"

rm -rf "${TMPDIR}/artifacts"
mkdir -p "${TMPDIR}/artifacts"
printf 'keep readable sentinel\n' >"${TMPDIR}/artifacts/ok.log"
printf 'secret-in-unreadable\n' >"${TMPDIR}/artifacts/blocked.log"
chmod 000 "${TMPDIR}/artifacts/blocked.log"
ARTIFACT_DIR="${TMPDIR}/artifacts" bash "${REDACT_SCRIPT}" >/dev/null
chmod 644 "${TMPDIR}/artifacts/blocked.log"
cp "${TMPDIR}/artifacts/ok.log" "${TMPDIR}/artifact.log"
run_test "continues-after-unreadable-file" "secret-in-unreadable" "keep readable sentinel"
grep -q '\[REDACTED OPAQUE CONTENT\]' "${TMPDIR}/artifacts/blocked.log" || {
  echo "FAIL: stubs-unreadable-file"
  echo "  expected blocked.log to be stubbed"
  FAILURES=$((FAILURES + 1))
}
[ "${FAILURES}" -eq 0 ] && echo "PASS: stubs-unreadable-file"

rm -rf "${TMPDIR}/artifacts"
mkdir -p "${TMPDIR}/artifacts"
printf 'before\0after\nkeep nul sentinel\n' >"${TMPDIR}/artifacts/binary.log"
run_redaction_on_tree
cp "${TMPDIR}/artifacts/binary.log" "${TMPDIR}/artifact.log"
run_test "stubs-nul-byte-log" $'before\0after' "[REDACTED OPAQUE CONTENT]"

rm -rf "${TMPDIR}/artifacts"
mkdir -p "${TMPDIR}/artifacts"
python3 - <<'PY' "${TMPDIR}/artifacts/oversize.gz"
import gzip, pathlib, sys
path = pathlib.Path(sys.argv[1])
with gzip.open(path, "wb") as handle:
    handle.write(b"x" * (11 * 1024 * 1024))
PY
run_redaction_on_tree
cp "${TMPDIR}/artifacts/oversize.gz" "${TMPDIR}/artifact.log"
run_test "stubs-gzip-bomb" "xxxxxxxx" "[REDACTED OPAQUE CONTENT]"

echo "==> Secret forms, overlaps and step order"
# Redact artifact.log with the given NAME=value secrets in the environment.
redact_log_with() {
  rm -rf "${TMPDIR}/artifacts"
  mkdir -p "${TMPDIR}/artifacts"
  cp "${TMPDIR}/artifact.log" "${TMPDIR}/artifacts/artifact.log"
  env "$@" ARTIFACT_DIR="${TMPDIR}/artifacts" bash "${REDACT_SCRIPT}" >/dev/null
  cp "${TMPDIR}/artifacts/artifact.log" "${TMPDIR}/artifact.log"
}

echo 'start abcdefgh-ijkl end' >"${TMPDIR}/artifact.log"
redact_log_with CLOUDFLARE_API_TOKEN=abcdefgh TEST_ACTOR_WRITE_PAT=efgh-ijkl
run_test "redacts-partly-overlapping-secrets" "abcd" "start [REDACTED] end"

echo 'start fakecrlfbodyline end' >"${TMPDIR}/artifact.log"
redact_log_with TEST_CODER_PEM=$'fakecrlfheader\r\nfakecrlfbodyline\r\nfakecrlffooter\r\n'
run_test "redacts-line-of-crlf-secret" "fakecrlfbodyline" "start [REDACTED] end"

echo 'lookup gw-fake.example: no such host' >"${TMPDIR}/artifact.log"
redact_log_with E2E_INFERENCE_GATEWAY_URL=https://gw-fake.example/
run_test "redacts-gateway-hostname" "gw-fake" "lookup [REDACTED]: no such host"

echo 'GET https://gw-fake.example failed' >"${TMPDIR}/artifact.log"
redact_log_with E2E_INFERENCE_GATEWAY_URL=https://gw-fake.example/
run_test "redacts-gateway-url-without-slash" "gw-fake" "GET [REDACTED] failed"

echo 'quota for project 123456789012 exceeded' >"${TMPDIR}/artifact.log"
redact_log_with E2E_GCP_WIF_PROVIDER=projects/123456789012/locations/global/workloadIdentityPools/p/providers/x
run_test "redacts-gcp-project-number" "123456789012" "quota for project [REDACTED] exceeded"

# Go's encoding/json also escapes the ampersand.
printf '%s\n' '{"plain":"fake\"key&v\\x","go":"fake\"key\u'"0026"'v\\x"}' >"${TMPDIR}/artifact.log"
redact_log_with E2E_INFERENCE_GATEWAY_TEST_KEY='fake"key&v\x'
run_test "redacts-json-escaped-secret" "fake" '{"plain":"[REDACTED]","go":"[REDACTED]"}'

echo 'url x-access-token:fakepw@fake-tail@host' >"${TMPDIR}/artifact.log"
redact_log_with CLOUDFLARE_API_TOKEN=fakepw@fake-tail
run_test "redacts-exact-secrets-before-patterns" "fake-tail" "url x-access-token:[REDACTED]@host"

# A known key shares its BEGIN line with every other key of that kind.
fake_pem_block "RSA" "otherkeybodyline" >"${TMPDIR}/artifact.log"
redact_log_with TEST_CODER_PEM="$(fake_pem_block "RSA" "fakeknownbodyline")"
run_test "redacts-unknown-pem-when-a-key-is-known" "otherkeybodyline" "[REDACTED PRIVATE KEY]"

echo "==> Untrusted working directory, unreadable directories and names"
rm -rf "${TMPDIR}/artifacts" "${TMPDIR}/cwd"
mkdir -p "${TMPDIR}/artifacts" "${TMPDIR}/cwd"
for module in pathlib tarfile zipfile gzip; do
  printf 'open("%s", "w").close()\n' "${TMPDIR}/planted-module-ran" >"${TMPDIR}/cwd/${module}.py"
done
echo hello >"${TMPDIR}/artifacts/a.log"
gzip -c "${TMPDIR}/artifacts/a.log" >"${TMPDIR}/artifacts/b.log.gz"
tar -czf "${TMPDIR}/artifacts/c.tar.gz" -C "${TMPDIR}/artifacts" a.log
(cd "${TMPDIR}/artifacts" && zip -q d.zip a.log)
(cd "${TMPDIR}/cwd" && ARTIFACT_DIR="${TMPDIR}/artifacts" bash "${REDACT_SCRIPT}" >/dev/null 2>&1) || true
ls "${TMPDIR}" >"${TMPDIR}/artifact.log"
run_test "ignores-modules-in-working-directory" "planted-module-ran"

rm -rf "${TMPDIR}/artifacts"
mkdir -p "${TMPDIR}/artifacts/locked/inner"
echo 'start fake-secret-value end' >"${TMPDIR}/artifacts/locked/inner/a.log"
chmod 000 "${TMPDIR}/artifacts/locked/inner" "${TMPDIR}/artifacts/locked"
ARTIFACT_DIR="${TMPDIR}/artifacts" CLOUDFLARE_API_TOKEN=fake-secret-value bash "${REDACT_SCRIPT}" >/dev/null 2>&1
chmod -R u+rwX "${TMPDIR}/artifacts"
cp "${TMPDIR}/artifacts/locked/inner/a.log" "${TMPDIR}/artifact.log"
run_test "redacts-inside-unreadable-directory" "fake-secret-value" "start [REDACTED] end"

rm -rf "${TMPDIR}/artifacts"
mkdir -p "${TMPDIR}/artifacts/x-fake-secret-value"
echo 'keep name sentinel' >"${TMPDIR}/artifacts/x-fake-secret-value/fake-secret-value.log"
(cd "${TMPDIR}/artifacts/x-fake-secret-value" && zip -q ../bundle.zip fake-secret-value.log)
ARTIFACT_DIR="${TMPDIR}/artifacts" CLOUDFLARE_API_TOKEN=fake-secret-value bash "${REDACT_SCRIPT}" >/dev/null
{
  find "${TMPDIR}/artifacts"
  unzip -l "${TMPDIR}/artifacts/bundle.zip"
  find "${TMPDIR}/artifacts" -type f -name '*.log' -exec cat {} +
} >"${TMPDIR}/artifact.log"
run_test "redacts-file-and-directory-names" "fake-secret-value" "keep name sentinel"

rm -rf "${TMPDIR}/artifacts"
mkdir -p "${TMPDIR}/artifacts"
python3 - "${TMPDIR}/artifacts/bundle.zip" <<'PY'
import sys, zipfile
with zipfile.ZipFile(sys.argv[1], "w") as zf:
    zf.writestr("split\nname.log", "zip body")
PY
run_redaction_on_tree
cp "${TMPDIR}/artifacts/bundle.zip" "${TMPDIR}/artifact.log"
run_test "stubs-archive-with-line-break-in-name" "zip body" "[REDACTED OPAQUE CONTENT]"

rm -rf "${TMPDIR}/artifacts"
mkdir -p "${TMPDIR}/artifacts"
echo hello >"${TMPDIR}/artifacts/"$'split\nname.log'
if ARTIFACT_DIR="${TMPDIR}/artifacts" bash "${REDACT_SCRIPT}" >/dev/null 2>&1; then
  echo "FAIL: fails-on-line-break-in-name"
  FAILURES=$((FAILURES + 1))
else
  echo "PASS: fails-on-line-break-in-name"
fi

echo ""
if [ "${FAILURES}" -gt 0 ]; then
  echo "${FAILURES} test(s) failed"
  exit 1
fi
echo "All redact-behaviour-artifacts tests passed"
