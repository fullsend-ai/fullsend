#!/usr/bin/env bash
# Regression coverage for the PR/merge-group filters in both live suites.
set -euo pipefail

repo_root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
mapfile -t filters < <(sed -n "s/.*grep -qE '\(.*\)'; then/\1/p" \
  "$repo_root/.github/workflows/e2e.yml")

if [[ ${#filters[@]} -ne 2 || ${filters[0]} != "${filters[1]}" ]]; then
  echo 'Expected identical behaviour and playback relevance filters' >&2
  exit 1
fi

for filter in "${filters[@]}"; do
  # Each case is a single-file PR or merge-group change list.
  for path in \
    internal/fetch/fetch.go \
    internal/security/redact.go \
    internal/another-shared-package/helper.go \
    internal/fetch/fetch_test.go \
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
    if ! printf '%s\n' "$path" | grep -qE "$filter"; then
      printf 'Expected live-test relevance for %s\n' "$path" >&2
      exit 1
    fi
  done

  for path in docs/README.md action.yml.bak internal/fetch/fetch.go.md hack/script-test.mk \
    internal/sentencetoken/english.json.bak; do
    if printf '%s\n' "$path" | grep -qE "$filter"; then
      printf 'Unexpected live-test relevance for %s\n' "$path" >&2
      exit 1
    fi
  done
done

# The live jobs do not watch this file. Keep it independent of the Makefile
# and reject unrelated definitions in the script-test list.
if grep -qE '^[[:blank:]]*(-?include|sinclude)[[:blank:]].*hack/script-test\.mk' "$repo_root/Makefile"; then
  echo 'Invoke hack/script-test.mk with recursive make. Keep it out of the root Makefile includes.' >&2
  exit 1
fi
if ! awk '
  /^[[:blank:]]*($|#)/ { next }
  /^define run-timed$/ && !macro && !defined { macro = 1; defined = 1; next }
  /^endef$/ && macro { macro = 0; next }
  macro { next }
  /^\.PHONY: script-test$/ { next }
  /^script-test:$/ && !target { target = 1; next }
  /^\t\$\(call run-timed,.*\)$/ && target { next }
  { bad = 1; exit }
  END { if (bad || macro || !defined || !target) exit 1 }
' "$repo_root/hack/script-test.mk"; then
  echo 'hack/script-test.mk must contain only the script-test list and its timing helper.' >&2
  exit 1
fi

tmp_dir=$(mktemp -d)
trap 'rm -rf -- "$tmp_dir"' EXIT
mkdir "$tmp_dir/hack"
cp "$repo_root/hack/script-test.mk" "$tmp_dir/hack/"
awk '
  { print }
  /^\t@\$\(MAKE\).*hack\/script-test\.mk script-test$/ { print "\t$(call run-timed,false)" }
' "$repo_root/Makefile" > "$tmp_dir/Makefile"
if output=$(make -n -C "$tmp_dir" script-test 2>&1) ||
  ! grep -Fq 'Add script-test suites to hack/script-test.mk' <<<"$output"; then
  echo 'A script suite accidentally added to the Makefile must fail explicitly.' >&2
  printf '%s\n' "$output" >&2
  exit 1
fi

echo 'Live-test relevance regression checks passed'
