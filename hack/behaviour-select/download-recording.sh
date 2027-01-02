#!/usr/bin/env bash
# download-recording.sh — Download the newest recording of the
# behaviour scenarios into a directory and print the file's path.
#
# Only one that behaviour-recording.yml made on this repository's own main
# counts: other runs can upload an artifact of any name. After three days it
# counts as none, since main may have gained calls it does not know. Without
# one it prints a warning on stderr and nothing on stdout, and succeeds:
# hack/behaviour-select then selects every scenario.
#
# Usage: download-recording.sh <directory>
# Needs GH_TOKEN with actions: read, and GITHUB_REPOSITORY.

set -euo pipefail

dir="${1:?usage: ${0} <directory>}"
repo="${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required}"

since="$(date -u -d '3 days ago' +%FT%TZ)"
runs="$(gh api "repos/${repo}/actions/workflows/behaviour-recording.yml/runs?branch=main&status=completed&created=>=${since}" \
  --jq '.workflow_runs[] | select(.head_repository.id == .repository.id).id')" || runs=""
for run in ${runs}; do
  if gh run download "${run}" -R "${repo}" -n behaviour-recording -D "${dir}" >&2; then
    echo "${dir}/recording.json"
    exit 0
  fi
done
echo "::warning::No recent recording of the behaviour scenarios to look the change up in" >&2
