#!/usr/bin/env bash
# verify-published-images.sh — Check that published container images can be
# pulled anonymously and were built from a given commit.
#
# GitLab runners pull the runner and control images without credentials, so
# a release is only usable when every tag it references is public, exists for
# every architecture, and was built from the release commit. For each image
# reference and each architecture this script runs
#
#   skopeo inspect --no-creds --override-os linux --override-arch <arch> \
#     --no-tags docker://<ref>
#
# and checks that the image's .Architecture matches and that its
# org.opencontainers.image.revision label equals --revision. It prints one
# line per reference and architecture, and exits nonzero if any check fails.
# A failure names the reference and says which of these it is:
#
#   missing or private  the registry refused the anonymous pull (403
#                       Forbidden or unauthorized while requesting the bearer
#                       token) or has no such tag
#   wrong architecture  the image has no manifest for the architecture, or
#                       its manifest reports another one
#   wrong revision      the revision label is not --revision
#
# Registry reads can lag right after a push, so a failing skopeo call is
# retried with exponential backoff before it counts as a failure. A refused
# anonymous pull (403, unauthorized, denied) is not retried: a private
# package does not turn public within seconds.
#
# Usage:
#   verify-published-images.sh --revision <sha> [--arch <arch>]...
#     [--retries <n>] <image-ref>...
#
#   --revision <sha>  commit every image must be built from (40 hex chars)
#   --arch <arch>     architecture to check; repeatable (default: amd64 and
#                     arm64)
#   --retries <n>     retries after the first failed skopeo call (default: 3)
#
# Example:
#   verify-published-images.sh --revision "$(git rev-parse v0.60.0^{commit})" \
#     ghcr.io/fullsend-ai/fullsend-runner:0.60.0 \
#     ghcr.io/fullsend-ai/fullsend-control:0.60.0
#
# Environment:
#   VERIFY_IMAGES_BACKOFF_SECONDS  delay before the first retry, doubled for
#                                  each further retry (default: 2)
#
# Exits 0 when every check passes, 1 when any check fails, 2 on a usage
# error.
#
# Requires: skopeo, jq.

set -euo pipefail

usage() {
  echo "usage: ${0##*/} --revision <sha> [--arch <arch>]... [--retries <n>] <image-ref>..." >&2
  exit 2
}

revision=""
retries=3
archs=()
refs=()

while [[ $# -gt 0 ]]; do
  case "$1" in
    --revision)
      [[ $# -ge 2 ]] || usage
      revision="$2"
      shift 2
      ;;
    --arch)
      [[ $# -ge 2 ]] || usage
      archs+=("$2")
      shift 2
      ;;
    --retries)
      [[ $# -ge 2 ]] || usage
      retries="$2"
      shift 2
      ;;
    -h | --help)
      usage
      ;;
    --)
      shift
      refs+=("$@")
      break
      ;;
    -*)
      echo "${0##*/}: unknown option: $1" >&2
      usage
      ;;
    *)
      refs+=("$1")
      shift
      ;;
  esac
done

if [[ -z "${revision}" || ${#refs[@]} -eq 0 ]]; then
  usage
fi
if [[ ! "${revision}" =~ ^[0-9a-f]{40}$ ]]; then
  echo "${0##*/}: --revision must be a full 40-character commit SHA, got '${revision}'" >&2
  exit 2
fi
if [[ ! "${retries}" =~ ^[0-9]+$ ]]; then
  echo "${0##*/}: --retries must be a whole number, got '${retries}'" >&2
  exit 2
fi
backoff="${VERIFY_IMAGES_BACKOFF_SECONDS:-2}"
if [[ ! "${backoff}" =~ ^[0-9]+$ ]]; then
  echo "${0##*/}: VERIFY_IMAGES_BACKOFF_SECONDS must be a whole number, got '${backoff}'" >&2
  exit 2
fi
if [[ ${#archs[@]} -eq 0 ]]; then
  archs=(amd64 arm64)
fi
for arch in "${archs[@]}"; do
  if [[ ! "${arch}" =~ ^[a-z0-9_]+$ ]]; then
    echo "${0##*/}: invalid --arch value '${arch}'" >&2
    exit 2
  fi
done

for tool in skopeo jq; do
  if ! command -v "${tool}" >/dev/null 2>&1; then
    echo "::error::${0##*/} requires ${tool} on PATH"
    exit 1
  fi
done

errfile="$(mktemp)"
trap 'rm -f "${errfile}"' EXIT

# inspect <ref> <arch> — run skopeo, retrying failures with backoff. Prints
# the inspect JSON on success. On failure, the last attempt's stderr is left
# in ${errfile}.
inspect() {
  local ref="$1" arch="$2" attempt=0 delay="${backoff}" out
  while :; do
    if out=$(skopeo inspect --no-creds --override-os linux --override-arch "${arch}" \
      --no-tags "docker://${ref}" 2>"${errfile}"); then
      printf '%s\n' "${out}"
      return 0
    fi
    if ((attempt >= retries)) || grep -Eiq 'forbidden|unauthorized|denied' "${errfile}"; then
      return 1
    fi
    attempt=$((attempt + 1))
    echo "retry ${attempt}/${retries}: ${ref} (${arch}) in ${delay}s" >&2
    sleep "${delay}"
    delay=$((delay * 2))
  done
}

# last_error prints the last non-empty line of skopeo's stderr, with "::"
# removed so it cannot start a workflow command.
last_error() {
  local line
  line=$(grep -v '^[[:space:]]*$' "${errfile}" | tail -n 1 || true)
  printf '%s' "${line//::/}"
}

failures=0
for ref in "${refs[@]}"; do
  for arch in "${archs[@]}"; do
    if ! json=$(inspect "${ref}" "${arch}"); then
      detail=$(last_error)
      if grep -Eiq 'forbidden|unauthorized|denied' "${errfile}"; then
        echo "::error::FAIL ${ref} (${arch}): missing or private: the registry refused an anonymous pull. If the same check with credentials succeeds, the package is private and must be made public. ${detail}"
      elif grep -Eiq 'manifest unknown|not found' "${errfile}" &&
        ! grep -Eiq 'architecture' "${errfile}"; then
        echo "::error::FAIL ${ref} (${arch}): missing or private: the tag does not exist. ${detail}"
      elif grep -Eiq 'architecture' "${errfile}"; then
        echo "::error::FAIL ${ref} (${arch}): wrong architecture: no image for linux/${arch}. ${detail}"
      else
        echo "::error::FAIL ${ref} (${arch}): skopeo inspect failed: ${detail}"
      fi
      failures=$((failures + 1))
      continue
    fi

    if ! got_arch=$(jq -r '.Architecture // ""' <<<"${json}") ||
      ! got_revision=$(jq -r '(.Labels // {})["org.opencontainers.image.revision"] // ""' <<<"${json}") ||
      ! got_version=$(jq -r '(.Labels // {})["org.opencontainers.image.version"] // ""' <<<"${json}"); then
      echo "::error::FAIL ${ref} (${arch}): could not parse skopeo inspect output"
      failures=$((failures + 1))
      continue
    fi

    if [[ "${got_arch}" != "${arch}" ]]; then
      echo "::error::FAIL ${ref} (${arch}): wrong architecture: image reports '${got_arch//::/}', expected '${arch}'"
      failures=$((failures + 1))
      continue
    fi
    if [[ "${got_revision}" != "${revision}" ]]; then
      echo "::error::FAIL ${ref} (${arch}): wrong revision: image has '${got_revision//::/}', expected '${revision}'"
      failures=$((failures + 1))
      continue
    fi
    echo "ok ${ref} ${got_arch} revision=${got_revision} version=${got_version//::/}"
  done
done

if ((failures > 0)); then
  echo "${failures} check(s) failed" >&2
  exit 1
fi
echo "All $((${#refs[@]} * ${#archs[@]})) check(s) passed"
