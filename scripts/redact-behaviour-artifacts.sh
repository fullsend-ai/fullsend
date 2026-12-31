#!/usr/bin/env bash
# redact-behaviour-artifacts.sh — Strip job secrets from behaviour debug artifacts
# before upload.
#
# Invoked from .github/workflows/e2e.yml after every relevant behaviour test run,
# whether it succeeds or fails. The workflow checks out this script from the base
# branch (not PR head) and runs it in a clean environment so PR-head code cannot
# tamper with the redaction toolchain.
#
# Handles plain text (logs, JSON, JSONL), nested archives (zip, tar.gz, gzip), and
# replaces opaque or encrypted blobs that cannot be scanned safely.
#
# Prior art: fullsend-ai/agents scripts/lib/post-failure-report.lib.sh

set -euo pipefail
shopt -s inherit_errexit

export PATH=/usr/bin:/bin
export LC_ALL=C
unset LD_PRELOAD BASH_ENV

ARTIFACT_DIR="${ARTIFACT_DIR:?ARTIFACT_DIR is required}"

# SYNC-WITH: perFileLimit/totalExtractLimit in pkg/behaviourtest/drivers/ci/githubactions/githubactions.go
readonly ARCHIVE_PER_FILE_LIMIT=$((10 << 20))
readonly ARCHIVE_TOTAL_LIMIT=$((100 << 20))
readonly LITERAL_SECRET_MIN_LINE_LEN=8

if [ ! -d "${ARTIFACT_DIR}" ]; then
  echo "::notice::No behaviour artifact dir at ${ARTIFACT_DIR} — skipping redaction"
  exit 0
fi

ARTIFACT_DIR="$(cd "${ARTIFACT_DIR}" && pwd)"

_read_text_file() {
  local file="$1"
  /usr/bin/python3 -I -c "
import pathlib
import sys

try:
    sys.stdout.write(pathlib.Path(sys.argv[1]).read_text())
except OSError:
    sys.exit(1)
" "${file}"
}

_redact_multiline_pem() {
  /usr/bin/awk '
    function is_pem_begin(line) {
      return tolower(line) ~ /-----begin .*private key.*-----/
    }
    function is_pem_end(line) {
      return tolower(line) ~ /-----end .*private key.*-----/
    }
    is_pem_begin($0) {
      print "[REDACTED PRIVATE KEY]"
      if (!is_pem_end($0)) {
        in_pem = 1
      }
      next
    }
    is_pem_end($0) {
      in_pem = 0
      next
    }
    in_pem { next }
    { print }
  '
}

_redact_patterns() {
  /usr/bin/sed -E \
    -e 's/gh[a-z]_[A-Za-z0-9_]{20,}/[REDACTED]/g' \
    -e 's/github_pat_[A-Za-z0-9_]+/[REDACTED]/g' \
    -e 's/x-access-token:[^@[:space:]]+/x-access-token:[REDACTED]/g' \
    -e 's/(Bearer|token)[[:space:]]+[^[:space:]]+/\1 [REDACTED]/gI' \
    -e 's/ya29\.[A-Za-z0-9._-]+/[REDACTED]/g'
}

_redact_literal_secrets() {
  local secret_names=(
    TEST_FULLSEND_PEM
    TEST_TRIAGE_PEM
    TEST_CODER_PEM
    TEST_REVIEW_PEM
    TEST_RETRO_PEM
    TEST_PRIORITIZE_PEM
    CLOUDFLARE_ACCOUNT_ID
    CLOUDFLARE_API_TOKEN
    CLOUDFLARE_TUNNEL_API_TOKEN
    TEST_ACTOR_WRITE_PAT
    TEST_ACTOR_TRIAGE_PAT
    TEST_ACTOR_OUTSIDER_PAT
    E2E_GCP_PROJECT_ID
    E2E_GCP_WIF_PROVIDER
    E2E_GCP_SERVICE_ACCOUNT
    E2E_INFERENCE_GATEWAY_URL
    E2E_INFERENCE_GATEWAY_TEST_KEY
  )

  # One process for all secrets: one per secret and PEM line took 12 minutes in CI.
  /usr/bin/python3 -I -c '
import json
import os
import re
import sys

min_line_len = int(sys.argv[1])
secrets = {}
for name in sys.argv[2:]:
    value = os.environb.get(name.encode(), b"").decode("utf-8", "surrogateescape")
    # Artifacts are read with universal newlines, so CRLF would never match.
    secrets[name] = value.replace("\r\n", "\n").strip("\r\n")

literals = set(secrets.values())
for value in secrets.values():
    if "\n" in value:
        literals.update(l for l in value.split("\n") if len(l) >= min_line_len)

# The gateway URL is secret because it embeds the GCP project number.
url = secrets.get("E2E_INFERENCE_GATEWAY_URL", "").strip().rstrip("/")
host = re.match(r"(?:https?://)?([^/:]+)", url)
number = re.match(r"projects/(\d{6,})/", secrets.get("E2E_GCP_WIF_PROVIDER", ""))
literals.update([url] + [m.group(1) for m in (host, number) if m])
literals.discard("")

GO_ESCAPES = {"\a": "a", "\b": "b", "\f": "f", "\n": "n", "\r": "r", "\t": "t", "\v": "v"}

def go_quote(value):
    # strconv.Quote without the surrounding quotes. JSON writes control
    # characters differently (ESC is \u001b in JSON, \x1b in Go).
    out = []
    for char in value:
        code = ord(char)
        if char in "\"\\":
            out.append("\\" + char)
        elif 0xDC80 <= code <= 0xDCFF:
            # A byte that is not valid UTF-8, decoded with surrogateescape.
            out.append("\\x%02x" % (code - 0xDC00))
        elif char.isprintable():
            out.append(char)
        elif char in GO_ESCAPES:
            out.append("\\" + GO_ESCAPES[char])
        elif code < 0x20 or code == 0x7F:
            out.append("\\x%02x" % code)
        elif code < 0x10000:
            out.append("\\u%04x" % code)
        else:
            out.append("\\U%08x" % code)
    return "".join(out)

# SYNC-WITH: registerSecretForms in pkg/behaviourtest/steps/debuglogs.go
tokens = set(literals)
for literal in literals:
    quoted = json.dumps(literal, ensure_ascii=False)[1:-1]
    go_json = re.sub("[<>&]", lambda m: "\\u%04x" % ord(m.group()), quoted)
    tokens.update((quoted, go_json, json.dumps(literal)[1:-1], go_quote(literal)))

data = sys.stdin.buffer.read().decode("utf-8", "surrogateescape")
spans = []
for token in tokens:
    start = data.find(token)
    while start != -1:
        spans.append((start, start + len(token)))
        start = data.find(token, start + 1)

# Merge overlapping matches, so replacing one secret cannot leave part of another.
out = []
end = 0
for start, stop in sorted(spans):
    if start >= end:
        out += [data[end:start], "[REDACTED]"]
    end = max(end, stop)
out.append(data[end:])
sys.stdout.buffer.write("".join(out).encode("utf-8", "surrogateescape"))
' "${LITERAL_SECRET_MIN_LINE_LEN}" "${secret_names[@]}"
}

_redact_text_content() {
  # Key blocks first: known keys share their BEGIN line with unknown ones.
  # Patterns last: they can cut a known secret short and hide it from an exact match.
  printf '%s\n' "$1" | _redact_multiline_pem | _redact_literal_secrets | _redact_patterns
}

_contains_nul_bytes() {
  local file="$1"
  /usr/bin/python3 -I -c "import sys
try:
    data = open(sys.argv[1], 'rb').read()
except OSError:
    sys.exit(0)
sys.exit(0 if b'\\x00' in data else 1)" "${file}" 2>/dev/null
}

_sanitize_log_path() {
  local value="$1"
  value="${value//$'\n'/}"
  value="${value//$'\r'/}"
  value="${value//::/}"
  value="${value//%0A/}"
  value="${value//%0a/}"
  value="${value//%0D/}"
  value="${value//%0d/}"
  value="${value//%25/}"
  value="$(printf '%s' "${value}" | /usr/bin/sed $'s/\x1b\\[[0-9;]*[A-Za-z]//g')"
  printf '%s' "${value}"
}

_stub_opaque_file() {
  local file="$1"
  local reason="${2:-could not be scanned for job secrets}"
  local tmp safe_file
  tmp="$(mktemp)"
  printf '%s\n' "[REDACTED OPAQUE CONTENT]" "This file was removed from behaviour debug artifacts because it ${reason}." >"${tmp}"
  mv "${tmp}" "${file}"
  safe_file="$(_sanitize_log_path "${file}")"
  echo "::warning::Replaced opaque artifact file: ${safe_file}"
}

_replace_symlink_with_stub() {
  local file="$1"
  local reason="${2:-was a symlink and could not be scanned for job secrets}"
  local tmp safe_file
  rm -f "${file}"
  tmp="$(mktemp)"
  printf '%s\n' "[REDACTED OPAQUE CONTENT]" "This file was removed from behaviour debug artifacts because it ${reason}." >"${tmp}"
  mv "${tmp}" "${file}"
  safe_file="$(_sanitize_log_path "${file}")"
  echo "::warning::Replaced symlink artifact: ${safe_file}"
}

_remove_symlinks() {
  local dir="$1"
  local link list

  # A failure of find inside < <(...) would go unnoticed and skip files.
  list="$(mktemp)"
  /usr/bin/find "${dir}" -type l -print0 >"${list}"
  while IFS= read -r -d '' link; do
    _replace_symlink_with_stub "${link}"
  done <"${list}"
  rm -f "${list}"
}

# Rename files and directories whose own name holds a secret. Callers may test
# the result, which turns errexit off here, so every failure returns explicitly.
_redact_names() {
  local dir="$1"
  local list redacted target i
  local -a paths=() names=()

  list="$(mktemp)" || return 1
  # Children first, so a renamed directory does not change paths still to come.
  /usr/bin/find "${dir}" -depth -mindepth 1 -print0 >"${list}" || return 1
  mapfile -d '' -t paths <"${list}" || return 1
  rm -f "${list}"
  if [ "${#paths[@]}" -eq 0 ]; then
    return 0
  fi

  if [[ "${paths[*]##*/}" == *$'\n'* ]]; then
    echo "::warning::Artifact name contains a line break and cannot be redacted"
    return 1
  fi
  redacted="$(printf '%s\n' "${paths[@]##*/}" | _redact_literal_secrets | _redact_patterns)" || return 1
  mapfile -t names <<<"${redacted}" || return 1
  if [ "${#names[@]}" -ne "${#paths[@]}" ]; then
    return 1
  fi

  for i in "${!paths[@]}"; do
    if [ "${names[i]}" = "${paths[i]##*/}" ]; then
      continue
    fi
    # The index keeps two redacted names in one directory apart.
    target="${paths[i]%/*}/${i}-${names[i]}"
    if [ -e "${target}" ]; then
      return 1
    fi
    mv "${paths[i]}" "${target}" || return 1
  done
}

_safe_extract_archive() {
  local archive="$1"
  local dest="$2"
  local format="$3"

  /usr/bin/python3 -I - "${archive}" "${dest}" "${format}" "${ARCHIVE_PER_FILE_LIMIT}" "${ARCHIVE_TOTAL_LIMIT}" <<'PY'
import pathlib
import sys
import tarfile
import zipfile

archive, dest, fmt = sys.argv[1:4]
per_file = int(sys.argv[4])
total_limit = int(sys.argv[5])
root = pathlib.Path(dest)
root.mkdir(parents=True, exist_ok=True)
total = 0


def safe_child(name: str) -> pathlib.Path:
    candidate = (root / name).resolve()
    root_resolved = root.resolve()
    if candidate != root_resolved and root_resolved not in candidate.parents:
        raise ValueError(f"path traversal entry: {name}")
    return candidate


if fmt == "zip":
    with zipfile.ZipFile(archive) as zf:
        for info in zf.infolist():
            mode = (info.external_attr >> 16) & 0o170000
            if mode == 0o120000:
                raise ValueError(f"symlink entry: {info.filename}")
            if info.is_dir():
                safe_child(info.filename).mkdir(parents=True, exist_ok=True)
                continue
            if info.file_size > per_file:
                raise ValueError(f"entry exceeds per-file limit: {info.filename}")
            target = safe_child(info.filename)
            target.parent.mkdir(parents=True, exist_ok=True)
            with zf.open(info) as src, open(target, "wb") as dst:
                chunk = src.read(per_file + 1)
                if len(chunk) > per_file:
                    raise ValueError(f"entry exceeds per-file limit: {info.filename}")
                total += len(chunk)
                if total > total_limit:
                    raise ValueError("archive exceeds total extraction limit")
                dst.write(chunk)
elif fmt == "tar.gz":
    with tarfile.open(archive, "r:gz") as tf:
        for member in tf.getmembers():
            if member.issym() or member.islnk():
                raise ValueError(f"link entry: {member.name}")
            if member.isdir():
                safe_child(member.name).mkdir(parents=True, exist_ok=True)
                continue
            if member.size > per_file:
                raise ValueError(f"entry exceeds per-file limit: {member.name}")
            target = safe_child(member.name)
            target.parent.mkdir(parents=True, exist_ok=True)
            extracted = tf.extractfile(member)
            if extracted is None:
                continue
            data = extracted.read(per_file + 1)
            if len(data) > per_file:
                raise ValueError(f"entry exceeds per-file limit: {member.name}")
            total += len(data)
            if total > total_limit:
                raise ValueError("archive exceeds total extraction limit")
            target.write_bytes(data)
else:
    raise ValueError(f"unsupported archive format: {fmt}")
PY
}

_decompress_gzip_capped() {
  local src="$1"
  local dst="$2"
  local limit="$3"

  /usr/bin/python3 -I - "${src}" "${dst}" "${limit}" <<'PY'
import gzip
import sys

src, dst, limit = sys.argv[1:4]
limit = int(limit)
with gzip.open(src, "rb") as handle:
    data = handle.read(limit + 1)
if len(data) > limit:
    raise ValueError("gzip exceeds safe extraction limit")
open(dst, "wb").write(data)
PY
}

_file_kind() {
  local file="$1"
  local base lower mime

  base="$(basename "${file}")"
  lower="${base,,}"

  case "${lower}" in
    *.tar.gz | *.tgz)
      echo archive-tar-gz
      return 0
      ;;
    *.gz)
      echo archive-gzip
      return 0
      ;;
    *.zip)
      echo archive-zip
      return 0
      ;;
    *.gpg | *.age | *.enc)
      echo encrypted
      return 0
      ;;
  esac

  if _contains_nul_bytes "${file}"; then
    echo binary
    return 0
  fi

  case "${lower}" in
    *.json | *.jsonl | *.log | *.txt | *.md | *.yaml | *.yml | *.xml | *.feature | *.out | *.err)
      echo text
      return 0
      ;;
  esac

  mime="$(/usr/bin/file --brief --mime-type "${file}" 2>/dev/null || true)"
  case "${mime}" in
    text/* | application/json | application/xml | application/x-empty | inode/x-empty)
      echo text
      return 0
      ;;
    application/gzip | application/x-gzip)
      echo archive-gzip
      return 0
      ;;
    application/zip)
      echo archive-zip
      return 0
      ;;
    application/x-tar*)
      echo archive-tar-gz
      return 0
      ;;
    application/pgp-encrypted)
      echo encrypted
      return 0
      ;;
    application/pgp-keys)
      echo text
      return 0
      ;;
    image/* | video/* | audio/* | application/pdf)
      echo media
      return 0
      ;;
  esac

  echo text
}

_redact_zip_file() {
  local file="$1"
  local tmpdir workdir abs_file

  abs_file="$(cd "$(dirname "${file}")" && pwd)/$(basename "${file}")"
  tmpdir="$(mktemp -d)"
  workdir="${tmpdir}/contents"
  mkdir -p "${workdir}"

  if ! _safe_extract_archive "${abs_file}" "${workdir}" zip; then
    rm -rf "${tmpdir}"
    _stub_opaque_file "${abs_file}" "could not be safely extracted as zip"
    return 0
  fi

  _remove_symlinks "${workdir}"
  if ! _redact_names "${workdir}"; then
    rm -rf "${tmpdir}"
    _stub_opaque_file "${abs_file}" "has entry names that could not be redacted"
    return 0
  fi
  _redact_tree "${workdir}"
  rm -f "${abs_file}"
  (cd "${workdir}" && /usr/bin/zip -qr "${abs_file}" .)
  rm -rf "${tmpdir}"
}

_redact_tar_gz_file() {
  local file="$1"
  local tmpdir workdir

  tmpdir="$(mktemp -d)"
  workdir="${tmpdir}/contents"
  mkdir -p "${workdir}"

  if ! _safe_extract_archive "${file}" "${workdir}" tar.gz; then
    rm -rf "${tmpdir}"
    _stub_opaque_file "${file}" "could not be safely extracted as tar.gz"
    return 0
  fi

  _remove_symlinks "${workdir}"
  if ! _redact_names "${workdir}"; then
    rm -rf "${tmpdir}"
    _stub_opaque_file "${file}" "has entry names that could not be redacted"
    return 0
  fi
  _redact_tree "${workdir}"
  rm -f "${file}"
  /usr/bin/tar -czf "${file}" -C "${workdir}" .
  rm -rf "${tmpdir}"
}

_redact_gzip_file() {
  local file="$1"
  local tmpdir content redacted

  tmpdir="$(mktemp -d)"
  if ! _decompress_gzip_capped "${file}" "${tmpdir}/content" "${ARCHIVE_PER_FILE_LIMIT}" 2>/dev/null; then
    rm -rf "${tmpdir}"
    _stub_opaque_file "${file}" "could not be safely decompressed as gzip"
    return 0
  fi

  if _contains_nul_bytes "${tmpdir}/content"; then
    rm -rf "${tmpdir}"
    _stub_opaque_file "${file}" "contained binary content that could not be scanned for job secrets"
    return 0
  fi

  if ! content="$(_read_text_file "${tmpdir}/content")"; then
    rm -rf "${tmpdir}"
    _stub_opaque_file "${file}" "could not be read after gzip decompression"
    return 0
  fi

  if ! redacted="$(_redact_text_content "${content}")"; then
    rm -rf "${tmpdir}"
    _stub_opaque_file "${file}" "could not be redacted after gzip decompression"
    return 0
  fi

  printf '%s' "${redacted}" | /usr/bin/gzip -c >"${file}"
  rm -rf "${tmpdir}"
}

_redact_text_file() {
  local file="$1"
  local content redacted tmp

  if ! content="$(_read_text_file "${file}")"; then
    _stub_opaque_file "${file}" "could not be read"
    return 0
  fi

  if ! redacted="$(_redact_text_content "${content}")"; then
    _stub_opaque_file "${file}" "could not be redacted"
    return 0
  fi

  tmp="$(mktemp)"
  printf '%s' "${redacted}" >"${tmp}"
  mv "${tmp}" "${file}"
}

_redact_tree() {
  local dir="$1"
  local file list

  _remove_symlinks "${dir}"
  list="$(mktemp)"
  /usr/bin/find "${dir}" -type f -print0 >"${list}"
  while IFS= read -r -d '' file; do
    _redact_path "${file}"
  done <"${list}"
  rm -f "${list}"
}

_redact_opaque_file() {
  local file="$1"
  local reason="$2"
  _stub_opaque_file "${file}" "${reason}"
}

_redact_path() {
  local file="$1"
  local kind

  kind="$(_file_kind "${file}")"
  case "${kind}" in
    text)
      _redact_text_file "${file}"
      ;;
    archive-zip)
      _redact_zip_file "${file}"
      ;;
    archive-tar-gz)
      _redact_tar_gz_file "${file}"
      ;;
    archive-gzip)
      _redact_gzip_file "${file}"
      ;;
    media | binary)
      _redact_opaque_file "${file}" "is binary or media and could not be scanned for job secrets"
      ;;
    encrypted)
      _redact_opaque_file "${file}" "is encrypted and could not be scanned for job secrets"
      ;;
  esac
}

# Make directories listable. Any that stay unreadable fail the finds below, so
# nothing is uploaded unscanned.
/usr/bin/find "${ARTIFACT_DIR}" -type d ! -perm -u=rwx -exec chmod u+rwx {} \;
_remove_symlinks "${ARTIFACT_DIR}"
_redact_names "${ARTIFACT_DIR}"

file_list="$(mktemp)"
/usr/bin/find "${ARTIFACT_DIR}" -type f -print0 >"${file_list}"
file_count=0
while IFS= read -r -d '' file; do
  _redact_path "${file}"
  file_count=$((file_count + 1))
done <"${file_list}"
rm -f "${file_list}"

echo "::notice::Redacted secrets in ${file_count} behaviour artifact file(s)"
