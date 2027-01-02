#!/usr/bin/env bash
# Called by Renovate postUpgradeTasks after a suzuki-shunsuke/pinact bump.
# Downloads the linux release tarballs, checks them against the sha256
# GitHub records for each asset, and updates PINACT_SHA256_{AMD64,ARM64}
# in the code Containerfile.
set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib-checksums.sh"

asset_url() {
  local arch
  case "$1" in
    AMD64) arch="amd64" ;;
    ARM64) arch="arm64" ;;
    *) return 1 ;;
  esac
  echo "https://github.com/suzuki-shunsuke/pinact/releases/download/v${VERSION}/pinact_linux_${arch}.tar.gz"
}
published_sha() { github_asset_digest suzuki-shunsuke/pinact "v${VERSION}" "${2##*/}"; }

update_pin PINACT multi images/code/Containerfile
