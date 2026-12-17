#!/usr/bin/env bash
# smoke-test.sh — check a built control image (#9527).
#
# Usage: images/control/smoke-test.sh <image> [expected-version]
#
#   <image>             the control image to check, already present locally
#                       (for example fullsend-control:local)
#   [expected-version]  optional; the version `fullsend --version` must
#                       report exactly (for example 1.2.3)
#   CONTAINER_ENGINE    podman or docker (default: podman if installed,
#                       otherwise docker)
#   MAX_IMAGE_MB        uncompressed image size budget in MiB (default 400;
#                       the full runner image is several GiB)
#
# Runs images/control/check-control-image.sh inside the image with no
# network, against this checkout's GitLab scaffold scripts, after checking
# the size budget. Exits non-zero if any check fails.

set -euo pipefail

image="${1:?usage: smoke-test.sh <image> [expected-version]}"
expected_version="${2:-}"
max_mb="${MAX_IMAGE_MB:-400}"

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
check_script="${repo_root}/images/control/check-control-image.sh"
scripts_dir="${repo_root}/internal/scaffold/fullsend-repo-gitlab/.gitlab/ci/scripts"

engine="${CONTAINER_ENGINE:-}"
if [ -z "${engine}" ]; then
  if command -v podman >/dev/null 2>&1; then
    engine=podman
  elif command -v docker >/dev/null 2>&1; then
    engine=docker
  else
    echo "ERROR: neither podman nor docker is installed; set CONTAINER_ENGINE" >&2
    exit 1
  fi
fi

case "${max_mb}" in
  '' | *[!0-9]*)
    echo "ERROR: MAX_IMAGE_MB must be a whole number of MiB, got '${max_mb}'" >&2
    exit 1
    ;;
esac

size_bytes="$("${engine}" image inspect --format '{{.Size}}' "${image}")"
size_mb=$((size_bytes / 1024 / 1024))
if [ "${size_mb}" -gt "${max_mb}" ]; then
  echo "FAIL: ${image} is ${size_mb} MiB uncompressed, over the ${max_mb} MiB budget" >&2
  exit 1
fi
echo "ok: ${image} is ${size_mb} MiB uncompressed (budget ${max_mb} MiB)"

"${engine}" run --rm --network none --entrypoint '' \
  -e EXPECTED_VERSION="${expected_version}" \
  -v "${check_script}:/fullsend-check/check-control-image.sh:ro,z" \
  -v "${scripts_dir}:/fullsend-check/scripts:ro,z" \
  "${image}" \
  bash /fullsend-check/check-control-image.sh /fullsend-check/scripts
