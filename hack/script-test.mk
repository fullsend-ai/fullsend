# The suites of `make script-test`, one line each. Add new ones here.
# Not in the Makefile, and not included by it: the live suites start with
# `make behaviour-test` and `make playback-test`, so any change to the Makefile
# runs them, and one to this file does not. No uvx or npx here: the version-pin
# hook reads only the Makefile.

define run-timed
	@start=$$(date +%s); \
	rc=0; $(1) || rc=$$?; \
	elapsed=$$(($$(date +%s) - $$start)); \
	printf '::debug::script-test timing: %s completed in %ds\n' '$(1)' "$$elapsed"; \
	exit $$rc
endef

.PHONY: script-test
script-test:
	$(call run-timed,bash scripts/check-live-test-relevance-test.sh)
	$(call run-timed,bash scripts/check-e2e-authorization-test.sh)
	$(call run-timed,bash scripts/vouch-sweep-test.sh)
	$(call run-timed,bash scripts/notify-adr-merge-test.sh)
	$(call run-timed,bash scripts/redact-behaviour-artifacts-test.sh)
	$(call run-timed,bash scripts/run-with-infra-retry-test.sh)
	$(call run-timed,bash .github/scripts/check-fix-eligibility-test.sh)
	$(call run-timed,bash .github/scripts/configure-podman-dns-test.sh)
	$(call run-timed,bash .github/scripts/count-fix-commits-test.sh)
	$(call run-timed,bash .github/scripts/jira-poll-record-digest-test.sh)
	$(call run-timed,bash .github/scripts/pre-fetch-review-body-test.sh)
	$(call run-timed,bash .github/scripts/report-agent-startup-failure-test.sh)
	$(call run-timed,bash .github/scripts/retry-with-backoff-test.sh)
	$(call run-timed,bash scripts/check-agents-gate-pin-test.sh)
	$(call run-timed,bash scripts/semgrep-scan-test.sh)
	$(call run-timed,bash scripts/verify-release-tag-test.sh)
	$(call run-timed,bash scripts/verify-published-images-test.sh)
	$(call run-timed,bash skills/cutting-releases/scripts/prepend-release-highlights-test.sh)
	$(call run-timed,bash skills/e2e-health/scripts/scan-ratelimit-evidence_test.sh)
	$(call run-timed,bash scripts/renovate/update-go-checksums-test.sh)
	$(call run-timed,bash scripts/renovate/update-pin-checksums-test.sh)
	$(call run-timed,bash internal/scaffold/fullsend-repo/scripts/pre-fetch-prior-review-test.sh)
	$(call run-timed,bash internal/scaffold/fullsend-repo/.github/scripts/setup-agent-env-test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/executor/prepare_validation_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/executor/gateway_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/executor/cleanup_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/executor/run_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/lib_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/setup_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/vm_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/create-openshift-vm_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/create-gcp-vm_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/podman-prune_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/os-update_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/grow-root-fs_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/health-probe_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/health-check_test.sh)
	$(call run-timed,bash hack/gitlab-runner-vm/virtctl-repair-podman-secret-store_test.sh)
	$(call run-timed,bash hack/setup-e2e-inference-gateway_test.sh)
	$(call run-timed,bash e2e/org-pool/setup-org_test.sh)
	$(call run-timed,bash hack/pad-e2e-org-repos_test.sh)
	$(call run-timed,bash internal/runtime/kill_stray_processes_test.sh)
	$(call run-timed,bash hack/ci-local/ci-local_test.sh)
	$(call run-timed,python3 skills/topissues/scripts/topissues_test.py)
	$(call run-timed,python3 skills/nextwork/scripts/nextwork_test.py)
	$(call run-timed,python3 skills/adr-corner/scripts/adr_corner_test.py)
	$(call run-timed,python3 skills/analyze-transcript/analyze_transcript_test.py)
	$(call run-timed,python3 skills/user-forum-whats-new/scripts/gather_test.py)
	$(call run-timed,python3 -m pytest .github/scripts/semgrep_ruleset_drift_test.py -q)
	$(call run-timed,python3 -m pytest gitlint_rules_test.py -v)
	$(call run-timed,python3 -m pytest hack/check_gateway_doc_configs_test.py -q)
	$(call run-timed,python3 -m pytest hack/tool_fetch_pins_test.py -q)
	$(call run-timed,python3 -m pytest hack/workflow_triggers_test.py -q)
	$(call run-timed,python3 -m pytest internal/security/hooks/ -q)
	$(call run-timed,node --test internal/runtime/pi_extension/*.test.mjs)
