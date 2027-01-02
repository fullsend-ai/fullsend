#!/usr/bin/env bash
# Called by Renovate postUpgradeTasks after an astral-sh/uv bump.
# Downloads the gnu release tarballs, checks them against the sha256
# GitHub records for each asset, and updates UV_SHA256_{AMD64,ARM64}
# in the code Containerfile. Release tags have no "v" prefix.
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib-checksums.sh"

asset_url() {
  local triple
  case "$1" in
    AMD64) triple="x86_64-unknown-linux-gnu" ;;
    ARM64) triple="aarch64-unknown-linux-gnu" ;;
    *) return 1 ;;
  esac
  echo "https://github.com/astral-sh/uv/releases/download/${VERSION}/uv-${triple}.tar.gz"
}
published_sha() { github_asset_digest astral-sh/uv "${VERSION}" "${2##*/}"; }

update_pin UV multi images/code/Containerfile
