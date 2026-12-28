#!/usr/bin/env bash
# Regression coverage for the PR/merge-group filters in both live suites.
set -euo pipefail

repo_root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
mapfile -t filters < <(sed -n "s/.*grep -qE '\(.*\)'; then/\1/p" \
  "$repo_root/.github/workflows/e2e.yml")

mapfile -t exclusions < <(sed -n "s/.*grep -vE '\(.*\)' || true)/\1/p" \
  "$repo_root/.github/workflows/e2e.yml")

if [[ ${#filters[@]} -ne 2 || ${filters[0]} != "${filters[1]}" ||
  ${#exclusions[@]} -ne 2 || ${exclusions[0]} != "${exclusions[1]}" ]]; then
  echo 'Expected identical behaviour and playback relevance filters' >&2
  exit 1
fi

relevant() { # relevant FILTER PATH...
  local filter=$1 files
  shift
  files=$(printf '%s\n' "$@" | grep -vE "${exclusions[0]}" || true)
  echo "$files" | grep -qE "$filter"
}

for filter in "${filters[@]}"; do
  # Each case is a single-file PR or merge-group change list.
  for path in \
    internal/fetch/fetch.go \
    internal/security/redact.go \
    internal/another-shared-package/helper.go \
    e2e/behaviour/suite_test.go \
    internal/sentencetoken/english.json \
    go.mod \
    go.sum \
    action.yml \
    .github/scripts/install-podman.sh \
    .github/scripts/install-openshell.sh \
    .github/scripts/openshell-version.sh \
    e2e/behaviour/features/playback.feature \
    e2e/org-pool/setup-org.sh \
    internal/security/hooks/check.sh \
    internal/scaffold/fullsend-repo/template.yaml \
    internal/dispatch/gcf/mintsrc/go.mod \
    .github/workflows/e2e.yml \
    .github/workflows/e2e-ok-to-test.yml \
    .github/workflows/mint-deploy.yml \
    .github/workflows/reusable-prioritize.yml \
    .github/actions/check-e2e-authorization/action.yml \
    scripts/check-e2e-authorization.sh \
    scripts/run-with-infra-retry.sh \
    Makefile; do
    if ! relevant "$filter" "$path"; then
      printf 'Expected live-test relevance for %s\n' "$path" >&2
      exit 1
    fi
  done

  for path in docs/README.md action.yml.bak internal/fetch/fetch.go.md \
    internal/sentencetoken/english.json.bak \
    cmd/fullsend/main_test.go internal/fetch/fetch_test.go \
    pkg/behaviourtest/steps/dispatch_test.go \
    e2e/behaviour/github-emulator/shards.txt; do
    if relevant "$filter" "$path"; then
      printf 'Unexpected live-test relevance for %s\n' "$path" >&2
      exit 1
    fi
  done

  # An excluded file must not hide a relevant one beside it.
  if ! relevant "$filter" internal/fetch/fetch_test.go internal/fetch/fetch.go; then
    echo 'Expected live-test relevance for a unit test changed with its code' >&2
    exit 1
  fi
done

echo 'Live-test relevance regression checks passed'
