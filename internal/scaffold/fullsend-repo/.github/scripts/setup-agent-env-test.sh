#!/usr/bin/env bash
# Tests for setup-agent-env.sh: prefix stripping and the FULLSEND_* override
# passthrough from repository variables.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
script="${here}/setup-agent-env.sh"
fail=0
check() { # name expected actual
  if [[ "$2" == "$3" ]]; then echo "PASS: $1"; else echo "FAIL: $1 — expected [$2], got [$3]"; fail=1; fi
}

run() { # env assignments... ; prints GITHUB_ENV content
  local envfile; envfile="$(mktemp)"
  ( export GITHUB_ENV="${envfile}"; env "$@" bash "${script}" >/dev/null )
  cat "${envfile}"; rm -f "${envfile}"
}

# 1. Prefix stripping still works.
out="$(run AGENT_PREFIX=TRIAGE_ TRIAGE_TARGET_REPO_DIR=target-repo)"
check "prefix stripped" "1" "$(grep -c '^TARGET_REPO_DIR<<' <<<"${out}")"

# 2. No FULLSEND_REPO_VARS: nothing extra exported.
check "no vars no overrides" "0" "$(grep -c '^FULLSEND_' <<<"${out}" || true)"

# 3. Plain and role-prefixed variables; role wins.
vars='{"FULLSEND_MODEL":"opus","TRIAGE_FULLSEND_MODEL":"google-vertex/gemini-2.5-flash","FULLSEND_EFFORT":"medium","OTHER":"x"}'
out="$(run AGENT_PREFIX=TRIAGE_ FULLSEND_REPO_VARS="${vars}")"
check "role-prefixed wins" "FULLSEND_MODEL=google-vertex/gemini-2.5-flash" "$(grep '^FULLSEND_MODEL=' <<<"${out}")"
check "plain applies" "FULLSEND_EFFORT=medium" "$(grep '^FULLSEND_EFFORT=' <<<"${out}")"
check "other vars ignored" "0" "$(grep -c '^OTHER' <<<"${out}" || true)"

# 4. Another role sees the plain value.
out="$(run AGENT_PREFIX=CODE_ FULLSEND_REPO_VARS="${vars}")"
check "other role gets plain" "FULLSEND_MODEL=opus" "$(grep '^FULLSEND_MODEL=' <<<"${out}")"

# 5. Unsafe values are skipped (newline, shell metacharacters).
vars='{"FULLSEND_MODEL":"opus; rm -rf /","FULLSEND_RUNTIME":"pi\nx","FULLSEND_PI_PROVIDER":"anthropic-vertex"}'
out="$(run AGENT_PREFIX=TRIAGE_ FULLSEND_REPO_VARS="${vars}")"
check "metachars skipped" "0" "$(grep -c '^FULLSEND_MODEL=' <<<"${out}" || true)"
check "newline skipped" "0" "$(grep -c '^FULLSEND_RUNTIME=' <<<"${out}" || true)"
check "safe value kept" "FULLSEND_PI_PROVIDER=anthropic-vertex" "$(grep '^FULLSEND_PI_PROVIDER=' <<<"${out}")"

# 6. The legacy pi-only name is still forwarded (CLI treats it as an alias).
vars='{"FULLSEND_PI_MODEL":"claude-opus-4-8"}'
out="$(run AGENT_PREFIX=TRIAGE_ FULLSEND_REPO_VARS="${vars}")"
check "legacy pi model forwarded" "FULLSEND_PI_MODEL=claude-opus-4-8" "$(grep '^FULLSEND_PI_MODEL=' <<<"${out}")"

# 7. The codex model knob is forwarded the same way (#6920): a repo on
# runtime: codex sets it once as a repository variable, and the documented CI
# route depends on this loop passing it through.
vars='{"FULLSEND_CODEX_MODEL":"openai/gpt-5.6-luna"}'
out="$(run AGENT_PREFIX=TRIAGE_ FULLSEND_REPO_VARS="${vars}")"
check "codex model forwarded" "FULLSEND_CODEX_MODEL=openai/gpt-5.6-luna" "$(grep '^FULLSEND_CODEX_MODEL=' <<<"${out}")"

# 8. Role-prefixed wins over the plain name, as for every other override.
vars='{"TRIAGE_FULLSEND_CODEX_MODEL":"openai/gpt-5.6-sol","FULLSEND_CODEX_MODEL":"openai/gpt-5.6-luna"}'
out="$(run AGENT_PREFIX=TRIAGE_ FULLSEND_REPO_VARS="${vars}")"
check "role-prefixed codex model wins" "FULLSEND_CODEX_MODEL=openai/gpt-5.6-sol" "$(grep '^FULLSEND_CODEX_MODEL=' <<<"${out}")"

# 9. Fallback chain keeps commas.
vars='{"FULLSEND_FALLBACK_MODELS":"sonnet,haiku"}'
out="$(run AGENT_PREFIX=TRIAGE_ FULLSEND_REPO_VARS="${vars}")"
check "fallback chain" "FULLSEND_FALLBACK_MODELS=sonnet,haiku" "$(grep '^FULLSEND_FALLBACK_MODELS=' <<<"${out}")"

# 7. Stall timeout forwards, plain and role-prefixed (Go durations pass the
# value regex).
vars='{"FULLSEND_STALL_TIMEOUT":"5m","TRIAGE_FULLSEND_STALL_TIMEOUT":"90s"}'
out="$(run AGENT_PREFIX=TRIAGE_ FULLSEND_REPO_VARS="${vars}")"
check "stall timeout role-prefixed wins" "FULLSEND_STALL_TIMEOUT=90s" "$(grep '^FULLSEND_STALL_TIMEOUT=' <<<"${out}")"
out="$(run AGENT_PREFIX=CODE_ FULLSEND_REPO_VARS="${vars}")"
check "stall timeout plain applies" "FULLSEND_STALL_TIMEOUT=5m" "$(grep '^FULLSEND_STALL_TIMEOUT=' <<<"${out}")"

# 8. The duration pattern admits every Go spelling — sign, µ/μ microseconds,
# fractions, bare 0 — and still rejects injection attempts and non-durations.
for good in "+5m" "1µs" "1μs" "1.5h" "0" "1h30m"; do
  out="$(run AGENT_PREFIX=TRIAGE_ FULLSEND_REPO_VARS="{\"FULLSEND_STALL_TIMEOUT\":\"${good}\"}")"
  check "duration ${good} forwarded" "FULLSEND_STALL_TIMEOUT=${good}" "$(grep '^FULLSEND_STALL_TIMEOUT=' <<<"${out}")"
done
# A sibling value in the same payload shows that the run itself worked: on the
# count alone, a run that wrote nothing at all would pass as a rejection.
for bad in "5m;rm -rf /" "ten minutes" "opus"; do
  out="$(run AGENT_PREFIX=TRIAGE_ FULLSEND_REPO_VARS="{\"FULLSEND_STALL_TIMEOUT\":\"${bad}\",\"FULLSEND_EFFORT\":\"medium\"}")"
  check "duration [${bad}] rejected" "0" "$(grep -c '^FULLSEND_STALL_TIMEOUT=' <<<"${out}" || true)"
  check "duration [${bad}] rejected, other overrides kept" "FULLSEND_EFFORT=medium" "$(grep '^FULLSEND_EFFORT=' <<<"${out}")"
done

exit "${fail}"
