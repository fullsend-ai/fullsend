package steps

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/failclass"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/world"
)

// preflightLog returns an agent run log ending the way the fullsend CLI
// ends it when the GitHub API pre-flight check fails with variant (the
// parenthesised part of the CLI's message).
func preflightLog(variant string) string {
	return "2026-12-11T05:00:01.0000000Z ✓ Pre-agent scan passed\n" +
		"2026-12-11T05:00:18.0000000Z ✗ GitHub API unreachable from sandbox\n" +
		"2026-12-11T05:00:18.0000000Z Error: pre-flight connectivity check: GitHub API connectivity check failed after 4 attempts: " +
		"GitHub API unreachable from sandbox (" + variant + "):\n" +
		"2026-12-11T05:00:18.0000000Z error connecting to api.github.com\n"
}

// dnsPreflightWorld returns a World whose CI driver lists one completed,
// failed agent run in the scenario window, with logs.
func dnsPreflightWorld(logs string) (*world.World, *fakeListerCI) {
	begin := time.Date(2026, 12, 11, 4, 59, 0, 0, time.UTC)
	fake := &fakeListerCI{
		runs: []forge.WorkflowRun{{
			ID: 48709856941, Name: "code", Event: "workflow_dispatch", Status: "completed", Conclusion: "failure",
			CreatedAt: "2026-12-11T05:00:00Z",
		}},
		logs: map[int]string{48709856941: logs},
	}
	return &world.World{
		Org: "halfsend-18", RepoName: "test-repo-04",
		ScenarioName:  "review re-run minimizes the earlier review",
		ScenarioBegin: begin,
		CI:            fake,
		Logf:          func(string, ...any) {},
	}, fake
}

// TestCollectFailureLogs_SandboxDNSPreflightIsInfrastructure pins
// #10334: when an agent run's log shows the GitHub API pre-flight check
// failing on DNS in its sandbox, the error CollectFailureLogs returns is
// infrastructure, so the suite retries the scenario on a fresh sandbox.
func TestCollectFailureLogs_SandboxDNSPreflightIsInfrastructure(t *testing.T) {
	artifactDir := t.TempDir()
	t.Setenv("BEHAVIOUR_ARTIFACT_DIR", artifactDir)

	w, _ := dnsPreflightWorld(preflightLog("DNS resolution failed"))
	scenarioErr := errors.New(`workflow run 48709856941 concluded with "failure"`)

	got := CollectFailureLogs(context.Background(), w, scenarioErr)

	assert.True(t, w.SandboxDNSPreflightFailed)
	assert.Equal(t, behaviourfail.Infrastructure, failclass.Classify(got))
	var infra *behaviourfail.InfraError
	require.ErrorAs(t, got, &infra)
	assert.Equal(t, sandboxDNSPreflightReason, infra.Reason)
	assert.ErrorIs(t, got, scenarioErr, "the scenario error stays reachable")
	assert.Equal(t, behaviourfail.Scenario, failclass.Classify(scenarioErr), "the input error is not changed")

	summary := readFailureSummary(t, artifactDir)
	assert.Contains(t, summary, "Classification:\n  infrastructure: an agent run's GitHub API pre-flight check could not resolve the API host")
}

// TestCollectFailureLogs_SandboxDNSPreflightMarkIsNarrow covers the
// cases that must stay scenario: the policy variants of the pre-flight
// failure, logs without it, and a DNS failure joined with an independent
// scenario cause.
func TestCollectFailureLogs_SandboxDNSPreflightMarkIsNarrow(t *testing.T) {
	tests := map[string]struct {
		logs     string
		err      error
		wantFlag bool
	}{
		"403 proxy allowlist": {
			logs: preflightLog("HTTP 403 — proxy allowlist issue"),
		},
		"connection not permitted": {
			logs: preflightLog("connection not permitted"),
		},
		"no pre-flight failure": {
			logs: "2026-12-11T05:00:18.0000000Z agent finished\n",
		},
		"DNS failure joined with a scenario cause": {
			logs:     preflightLog("DNS resolution failed"),
			err:      errors.Join(errors.New("workflow run failed"), errors.New("expected label ready-to-code, got none")),
			wantFlag: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("BEHAVIOUR_ARTIFACT_DIR", t.TempDir())

			w, _ := dnsPreflightWorld(tc.logs)
			scenarioErr := tc.err
			if scenarioErr == nil {
				scenarioErr = errors.New(`workflow run 48709856941 concluded with "failure"`)
			}

			got := CollectFailureLogs(context.Background(), w, scenarioErr)

			assert.Equal(t, tc.wantFlag, w.SandboxDNSPreflightFailed)
			assert.Same(t, scenarioErr, got, "the error is returned unchanged")
			assert.Equal(t, behaviourfail.Scenario, failclass.Classify(got))
		})
	}
}

// TestCollectFailureLogs_SandboxDNSPreflightInSuccessfulRunStaysScenario
// checks that the DNS text in the log of a run that did not fail does not
// mark the scenario: only a failed run is evidence of why it failed.
func TestCollectFailureLogs_SandboxDNSPreflightInSuccessfulRunStaysScenario(t *testing.T) {
	t.Setenv("BEHAVIOUR_ARTIFACT_DIR", t.TempDir())

	w, fake := dnsPreflightWorld(preflightLog("DNS resolution failed"))
	fake.runs[0].Conclusion = "success"
	scenarioErr := errors.New("expected label ready-to-code, got none")

	got := CollectFailureLogs(context.Background(), w, scenarioErr)

	assert.False(t, w.SandboxDNSPreflightFailed)
	assert.Same(t, scenarioErr, got, "the error is returned unchanged")
	assert.Equal(t, behaviourfail.Scenario, failclass.Classify(got))
}

// TestCollectFailureLogs_SandboxDNSPreflightInRunStillInProgress checks
// that a run with no conclusion yet counts: a harness wait returns as soon
// as the agent's job fails, and its logs are saved while the run itself
// may still be in progress.
func TestCollectFailureLogs_SandboxDNSPreflightInRunStillInProgress(t *testing.T) {
	t.Setenv("BEHAVIOUR_ARTIFACT_DIR", t.TempDir())

	w, fake := dnsPreflightWorld(preflightLog("DNS resolution failed"))
	// The listing the After hook reads shows the run still in progress
	// too, so only the in-scenario save can supply the evidence.
	fake.runs[0].Status, fake.runs[0].Conclusion = "in_progress", ""
	run := fake.runs[0]
	saveWorkflowRunLogs(context.Background(), w, "review", &run)
	require.True(t, w.SandboxDNSPreflightFailed, "the in-scenario save records the evidence")

	got := CollectFailureLogs(context.Background(), w,
		fmt.Errorf("harness agent %q: workflow run %d's job concluded with %q", "review", run.ID, "failure"))

	assert.True(t, w.SandboxDNSPreflightFailed)
	assert.Equal(t, behaviourfail.Infrastructure, failclass.Classify(got))
}

// TestCollectFailureLogs_SandboxDNSPreflightSavedDuringScenario checks
// that logs a step saved during the scenario count too: the After hook
// does not fetch an already saved run again.
func TestCollectFailureLogs_SandboxDNSPreflightSavedDuringScenario(t *testing.T) {
	t.Setenv("BEHAVIOUR_ARTIFACT_DIR", t.TempDir())

	w, fake := dnsPreflightWorld(preflightLog("DNS resolution failed"))
	run := fake.runs[0]
	saveWorkflowRunLogs(context.Background(), w, "code", &run)
	require.True(t, w.SavedLogRunIDs[run.ID])
	fake.fetched = nil

	got := CollectFailureLogs(context.Background(), w, fmt.Errorf("harness agent %q did not complete successfully", "code"))

	assert.Empty(t, fake.fetched, "the saved run is not fetched again")
	assert.Equal(t, behaviourfail.Infrastructure, failclass.Classify(got))
}

func TestMarkSandboxDNSPreflight_KeepsExistingMark(t *testing.T) {
	marked := behaviourfail.Mark(errors.New("not dispatched"), freshRepoNoRunReason)

	got, ok := markSandboxDNSPreflight(marked)

	assert.False(t, ok)
	assert.Same(t, marked, got)

	got, ok = markSandboxDNSPreflight(nil)
	assert.False(t, ok)
	assert.NoError(t, got)
}

// TestSandboxDNSPreflightMarkerMatchesCLI pins the duplicated marker to
// the message the CLI's pre-flight check writes, so a reworded CLI
// message fails here rather than silently turning the DNS case back into
// a scenario failure. It also pins that the sandbox-replacement warning
// does not contain the marker, so only the terminal failure carries it.
func TestSandboxDNSPreflightMarkerMatchesCLI(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "..", "internal", "cli", "preflight_github.go"))
	require.NoError(t, err)
	assert.Contains(t, string(src), `errors.New("`+sandboxDNSPreflightMarker+`")`)

	replaceSrc, err := os.ReadFile(filepath.Join("..", "..", "..", "internal", "cli", "preflight_github_replace.go"))
	require.NoError(t, err)
	assert.NotContains(t, string(replaceSrc), sandboxDNSPreflightMarker)
}

// TestCollectFailureLogs_RecoveredSandboxDNSStaysScenario pins that a run
// whose sandbox was replaced after a DNS failure, and that then failed
// for another reason, is not marked infrastructure: the replacement
// warning in its log is not the terminal DNS failure (#10474).
func TestCollectFailureLogs_RecoveredSandboxDNSStaysScenario(t *testing.T) {
	t.Setenv("BEHAVIOUR_ARTIFACT_DIR", t.TempDir())

	logs := "2026-12-11T05:00:01.0000000Z ✓ Pre-agent scan passed\n" +
		"2026-12-11T05:00:18.0000000Z ⚠ sandbox cannot look up the GitHub API host, replacing the sandbox (1/2)\n" +
		"2026-12-11T05:00:40.0000000Z ✓ Sandbox recreated\n" +
		"2026-12-11T05:03:00.0000000Z Error: agent exited with code 1: policy denied the request\n"
	w, _ := dnsPreflightWorld(logs)
	scenarioErr := errors.New(`workflow run 48709856941 concluded with "failure"`)

	got := CollectFailureLogs(context.Background(), w, scenarioErr)

	assert.False(t, w.SandboxDNSPreflightFailed)
	assert.Same(t, scenarioErr, got, "the error is returned unchanged")
	assert.Equal(t, behaviourfail.Scenario, failclass.Classify(got))
}
