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
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/ci"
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

const (
	dnsRunID = 48709856941
	dnsJobID = 31
)

// dnsRunFailure is the error a driver returns for the run dnsPreflightWorld
// lists. A zero job means the driver only saw the run fail.
func dnsRunFailure(job int) error {
	return &ci.RunFailure{RunID: dnsRunID, JobID: job, Err: errors.New(`workflow run 48709856941 concluded with "failure"`)}
}

// failedJobLog is one failed job's part of a run's logs, as the GitHub client
// writes it.
func failedJobLog(job int, log string) string {
	return fmt.Sprintf("=== dispatch / Code (job %d) [completed/failure] ===\n%s", job, log)
}

// dnsPreflightWorld returns a World whose CI driver lists one completed,
// failed agent run in the scenario window, with logs as its failed job's log.
func dnsPreflightWorld(logs string) (*world.World, *fakeListerCI) {
	begin := time.Date(2026, 12, 11, 4, 59, 0, 0, time.UTC)
	fake := &fakeListerCI{
		runs: []forge.WorkflowRun{{
			ID: dnsRunID, Name: "code", Event: "workflow_dispatch", Status: "completed", Conclusion: "failure",
			CreatedAt: "2026-12-11T05:00:00Z",
		}},
		logs: map[int]string{dnsRunID: failedJobLog(dnsJobID, logs)},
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
	scenarioErr := dnsRunFailure(0)

	got := CollectFailureLogs(context.Background(), w, scenarioErr)

	assert.Equal(t, map[int]map[int]bool{dnsRunID: {dnsJobID: true}}, w.SandboxDNSJobs)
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
// failure, logs without it, and a DNS failure that is not what failed the
// scenario: an assertion, another run or job, or a joined scenario cause.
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
			err:      errors.Join(dnsRunFailure(0), errors.New("expected label ready-to-code, got none")),
			wantFlag: true,
		},
		"assertion next to a DNS failure": {
			logs:     preflightLog("DNS resolution failed"),
			err:      errors.New("expected label ready-to-code, got none"),
			wantFlag: true,
		},
		"another run failed the scenario": {
			logs:     preflightLog("DNS resolution failed"),
			err:      &ci.RunFailure{RunID: dnsRunID + 1, Err: errors.New("run failed")},
			wantFlag: true,
		},
		"another job failed the scenario": {
			logs:     preflightLog("DNS resolution failed") + failedJobLog(dnsJobID+1, "agent exited with code 1\n"),
			err:      dnsRunFailure(dnsJobID + 1),
			wantFlag: true,
		},
		"run with a second failed job": {
			logs:     preflightLog("DNS resolution failed") + failedJobLog(dnsJobID+1, "agent exited with code 1\n"),
			wantFlag: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("BEHAVIOUR_ARTIFACT_DIR", t.TempDir())

			w, _ := dnsPreflightWorld(tc.logs)
			scenarioErr := tc.err
			if scenarioErr == nil {
				scenarioErr = dnsRunFailure(0)
			}

			got := CollectFailureLogs(context.Background(), w, scenarioErr)

			assert.Equal(t, tc.wantFlag, len(w.SandboxDNSJobs) > 0)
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

	assert.Empty(t, w.SandboxDNSJobs)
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
	require.NotEmpty(t, w.SandboxDNSJobs, "the in-scenario save records the evidence")

	got := CollectFailureLogs(context.Background(), w, fmt.Errorf("waiting for review: %w", dnsRunFailure(dnsJobID)))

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

	got := CollectFailureLogs(context.Background(), w, dnsRunFailure(dnsJobID))

	assert.Empty(t, fake.fetched, "the saved run is not fetched again")
	assert.Equal(t, behaviourfail.Infrastructure, failclass.Classify(got))
}

// TestSandboxDNSJobs reads each forge client's job headings, and checks that
// the clients still write them: a reworded heading would silently turn the
// DNS case back into a scenario failure.
func TestSandboxDNSJobs(t *testing.T) {
	dns := preflightLog("DNS resolution failed")
	for name, tc := range map[string]struct {
		logs, src, format string
		want              map[int]bool
	}{
		"github": {
			logs: "=== Route (job 1) [completed/success] ===\nok\n=== dispatch / Harness run (fix) (job 2) [completed/failure] ===\n" + dns +
				"=== Review (job 3) [completed/timed_out] ===\nslow\n",
			src: "github/github.go", format: `"=== %s (job %d) [%s/%s] ===\n"`,
			want: map[int]bool{2: true, 3: false},
		},
		"forgejo": {
			logs: "=== job 1: Route (success) ===\nok\n=== job 3: Harness run (triage) (failure) ===\n" + dns + "=== job 4: Review (failure) ===\nboom\n",
			src:  "forgejo/actions.go", format: `"=== job %d: %s (%s) ===\n"`,
			want: map[int]bool{3: true, 4: false},
		},
		"gitlab": {
			logs: "=== Job 1 (route) [skipped] ===\n=== Job 2 (triage) ===\n" + dns + "=== Job 2 (triage): " + forge.LogNoteTraceTruncated + " 10 bytes ===\n",
			src:  "gitlab/ci.go", format: `"=== Job %d (%s) ===\n%s\n"`,
			want: map[int]bool{2: true},
		},
		"no heading": {logs: dns, src: "github/github.go", want: map[int]bool{}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, sandboxDNSJobs(tc.logs))
			src, err := os.ReadFile(filepath.Join("..", "..", "..", "internal", "forge", filepath.FromSlash(tc.src)))
			require.NoError(t, err)
			assert.Contains(t, string(src), tc.format)
		})
	}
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

	assert.Empty(t, w.SandboxDNSJobs)
	assert.Same(t, scenarioErr, got, "the error is returned unchanged")
	assert.Equal(t, behaviourfail.Scenario, failclass.Classify(got))
}
