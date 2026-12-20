package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// budgetStub configures the openshell stub that useBudgetRunStubWith installs.
type budgetStub struct {
	// costPerIteration is the total_cost_usd each claude invocation reports.
	costPerIteration float64
	// failDownload makes `sandbox download` exit 1, so target-repo
	// extraction fails every iteration and the loop retries via its
	// `continue` path without ever reaching validation.
	failDownload bool
	// rejectRepo makes every download a tree whose root .git is a file,
	// which SafeDownload rejects as a repository-validation failure.
	rejectRepo bool
	// failRunFrom makes every claude invocation from this one on exit with
	// the runtime's hooks-missing code and no result event, which rt.Run
	// returns as an error. Zero never fails.
	failRunFrom int
	// failIterationEnv fails both the write and the removal of the
	// per-iteration deadline file, so the run ends before the agent starts.
	failIterationEnv bool
	// hangRun makes every claude invocation emit its init event and then
	// block until killed, so a test can cancel the run mid-iteration.
	hangRun bool
}

// useBudgetRunStub is useBudgetRunStubWith for the common case: every claude
// invocation succeeds and reports costPerIteration.
func useBudgetRunStub(t *testing.T, costPerIteration float64, failDownload bool) string {
	t.Helper()
	return useBudgetRunStubWith(t, budgetStub{costPerIteration: costPerIteration, failDownload: failDownload})
}

// useBudgetRunStubWith installs an openshell stub that lets runAgent get all
// the way through the validation loop: sandbox creation succeeds, the sandbox
// reports Ready, and the claude invocation (recognised by its
// `--output-format stream-json` flag) streams a canned result event whose
// total_cost_usd is stub.costPerIteration. Every claude invocation appends a
// RUN line to the returned log file, so tests can count how many iterations
// actually started.
func useBudgetRunStubWith(t *testing.T, stub budgetStub) string {
	t.Helper()
	if testing.Short() {
		t.Skip("drives the whole runAgent loop through a subprocess stub")
	}
	neutralizeAgentsRepoFallback(t)
	t.Setenv("GITHUB_ACTIONS", "")
	t.Setenv("FULLSEND_MINT_URL", "")
	t.Setenv("FULLSEND_GCP_OIDC_URL", "")

	binDir := t.TempDir()
	logPath := filepath.Join(binDir, "openshell.log")
	downloadAction := `mkdir -p "$5"; exit 0`
	if stub.failDownload {
		downloadAction = "exit 1"
	}
	if stub.rejectRepo {
		downloadAction = `mkdir -p "$5"; : > "$5/.git"; exit 0`
	}
	failRun := ""
	if stub.failRunFrom > 0 {
		// 97 is the runtime's hooks-missing exit code (claudeHooksMissingExit).
		failRun = fmt.Sprintf("        if [ \"$(grep -c '^RUN$' %s)\" -ge %d ]; then exit 97; fi\n",
			shellQuoteForTest(logPath), stub.failRunFrom)
	}
	initLine := shellQuoteForTest(`{"type":"system","subtype":"init","model":"stub-model"}`)
	hang := ""
	if stub.hangRun {
		// exec, so killing the process the runner started kills the sleep.
		hang = "        printf '%s\\n' " + initLine + "\n        exec sleep 60\n"
	}
	iterationEnv := ""
	if stub.failIterationEnv {
		// Only the two commands that write and remove the file: .env
		// sources it, so other commands name it too.
		iterationEnv = "      *FULLSEND_ITERATION_DEADLINE=*|*'rm -f '*iteration.env*) exit 1 ;;\n"
	}
	resultLine := fmt.Sprintf(
		`{"type":"result","subtype":"success","is_error":false,"num_turns":1,"total_cost_usd":%v,"usage":{"input_tokens":10,"output_tokens":5}}`,
		stub.costPerIteration)
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + shellQuoteForTest(logPath) + "\n" +
		"case \"$1 $2\" in\n" +
		"  'gateway list') echo default-gateway; exit 0 ;;\n" +
		// Ready, with the policy section createOnce verifies when the
		// harness names a policy.
		"  'sandbox get') printf 'Phase: Ready\\nPolicy source: sandbox\\nPolicy:\\n  version: 1\\n'; exit 0 ;;\n" +
		"  'sandbox exec')\n" +
		"    case \"$*\" in\n" +
		"      *'--output-format stream-json'*)\n" +
		"        echo RUN >> " + shellQuoteForTest(logPath) + "\n" +
		failRun +
		hang +
		"        printf '%s\\n' " + initLine + "\n" +
		"        printf '%s\\n' " + shellQuoteForTest(resultLine) + "\n" +
		"        exit 0 ;;\n" +
		// The GitHub connectivity preflight probes for a token; reporting
		// NOTOKEN makes it skip cleanly.
		"      *NOTOKEN*) echo NOTOKEN; exit 0 ;;\n" +
		// Bootstrap reads the harness hook variables back from .env as
		// separator-joined values; report both as unset.
		"      *fullsend-env-sep*) printf '%s' '|fullsend-env-sep|'; exit 0 ;;\n" +
		// The hook preflight resolves an interpreter and trusted PATH,
		// then checks it is Python 3 (as env_manifest_collector_test's stub).
		"      *fullsend-hook-sep*) echo '/usr/bin/python3|fullsend-hook-sep|/usr/bin:/bin'; exit 0 ;;\n" +
		"      *sys.version_info*) echo 3.12; exit 0 ;;\n" +
		iterationEnv +
		"      *) exit 0 ;;\n" +
		"    esac ;;\n" +
		// `sandbox download <name> <remote> <local>`: create the local
		// destination so SafeDownload's sanitize walk sees a directory —
		// or fail, to drive the extraction-failure retry path.
		"  'sandbox download') " + downloadAction + " ;;\n" +
		"esac\n" +
		"exit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	orig := sandbox.RetrySleepFn
	sandbox.RetrySleepFn = func(time.Duration) {}
	t.Cleanup(func() { sandbox.RetrySleepFn = orig })

	return logPath
}

// newBudgetHarnessDir builds a minimal fullsend dir whose code harness has
// the given max_cost_usd and an always-failing validation loop, so every
// completed iteration wants a retry.
func newBudgetHarnessDir(t *testing.T, maxCostUSD float64, maxIterations int) string {
	t.Helper()
	return newBudgetHarnessDirValidating(t, maxCostUSD, maxIterations, "exit 1\n")
}

// newBudgetHarnessDirValidating is newBudgetHarnessDir with the body of the
// validation script given, so a test can let validation pass.
func newBudgetHarnessDirValidating(t *testing.T, maxCostUSD float64, maxIterations int, validation string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "agents", "code.md"),
		[]byte("You are a coding agent."), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/code.yaml\n"), 0o644))
	writePolicyFixture(t, dir)

	harnessYAML := fmt.Sprintf(
		"agent: agents/code.md\nrole: test\npolicy: policies/base.yaml\nmax_cost_usd: %v\nvalidation_loop:\n  script: %s\n  max_iterations: %d\n",
		maxCostUSD, writePreScript(t, validation), maxIterations)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "harness", "code.yaml"),
		[]byte(harnessYAML), 0o644))
	return dir
}

// countStubRuns returns how many claude invocations the openshell stub saw.
func countStubRuns(t *testing.T, logPath string) int {
	t.Helper()
	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	runs := 0
	for _, line := range strings.Split(string(data), "\n") {
		if line == "RUN" {
			runs++
		}
	}
	return runs
}

// readRunMetrics finds the single run directory under outputBase and
// unmarshals its metrics.json.
func readRunMetrics(t *testing.T, outputBase string) aggregateMetrics {
	t.Helper()
	entries, err := os.ReadDir(outputBase)
	require.NoError(t, err)
	require.Len(t, entries, 1, "expected exactly one run dir under %s", outputBase)
	data, err := os.ReadFile(filepath.Join(outputBase, entries[0].Name(), "metrics.json"))
	require.NoError(t, err)
	var m aggregateMetrics
	require.NoError(t, json.Unmarshal(data, &m))
	return m
}

// The behavioral half of the max_cost_usd contract: once the aggregate cost
// reaches the cap, the validation loop must not start another iteration,
// and metrics.json must record over_budget because a retry was due (the
// validation script always fails) and the cap suppressed it.
func TestRunAgent_BudgetHaltsValidationRetries(t *testing.T) {
	logPath := useBudgetRunStub(t, 0.06, false) // one iteration exhausts the 0.05 cap
	dir := newBudgetHarnessDir(t, 0.05, 3)
	outputBase := t.TempDir()

	var out strings.Builder
	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	err := runAgent(context.Background(), "code", dir, outputBase, t.TempDir(), "", nil, false, "", "", "", rFlags,
		statusOpts{}, ui.New(&out), false, runOverrideFlags{})
	// Validation never passes, so the run reports failure.
	require.EqualError(t, err, "validation failed after 1 iteration(s) (retries stopped by max_cost_usd)")

	assert.Equal(t, 1, countStubRuns(t, logPath),
		"a second iteration started even though iteration 1 exhausted max_cost_usd")
	assert.Contains(t, out.String(), "Skipping remaining retries",
		"a suppressed retry must be announced, not just recorded in metrics.json")

	entries, readErr := os.ReadDir(outputBase)
	require.NoError(t, readErr)
	require.Len(t, entries, 1)
	_, statErr := os.Stat(filepath.Join(outputBase, entries[0].Name(), "iteration-2"))
	assert.True(t, os.IsNotExist(statErr), "iteration-2 directory should never be created")

	m := readRunMetrics(t, outputBase)
	assert.True(t, m.OverBudget, "over_budget must record the suppressed retry")
	assert.InDelta(t, 0.06, m.TotalCostUSD, 1e-9)
	assert.Equal(t, 1, m.Iterations)
}

// "Exactly spent is spent" has to survive float64: the aggregate is a running
// sum, and three 0.7 iterations add up to 2.0999999999999996, one rounding
// unit under a 2.1 cap. The budget is spent all the same, so iteration 4
// must not start and the suppressed retry must be recorded.
func TestRunAgent_BudgetTripsWhenFloatSumLandsUnderTheCap(t *testing.T) {
	logPath := useBudgetRunStub(t, 0.7, false)
	dir := newBudgetHarnessDir(t, 2.1, 4)
	outputBase := t.TempDir()

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	err := runAgent(context.Background(), "code", dir, outputBase, t.TempDir(), "", nil, false, "", "", "", rFlags,
		statusOpts{}, ui.New(io.Discard), false, runOverrideFlags{})
	require.EqualError(t, err, "validation failed after 3 iteration(s) (retries stopped by max_cost_usd)")

	assert.Equal(t, 3, countStubRuns(t, logPath),
		"iteration 4 started even though three 0.7 iterations spent the 2.1 cap exactly")
	m := readRunMetrics(t, outputBase)
	assert.True(t, m.OverBudget, "over_budget must record the suppressed retry")
	assert.Less(t, m.TotalCostUSD, 2.1,
		"precondition: the float64 sum must land under the cap, or this test pins nothing")
	assert.Equal(t, 3, m.Iterations)
}

// The flip side: when the loop ends for its own reasons (iterations
// exhausted), crossing the cap on that final iteration suppresses nothing
// and must NOT be recorded as over_budget. The run log must not claim
// otherwise either — the cap-reached warning fires before the loop knows
// whether a retry is coming, so it may only speak about retries that
// remain, never about halting the run.
func TestRunAgent_BudgetCrossedOnFinalIterationIsNotMarked(t *testing.T) {
	logPath := useBudgetRunStub(t, 0.06, false)
	dir := newBudgetHarnessDir(t, 0.05, 1)
	outputBase := t.TempDir()

	var out strings.Builder
	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	err := runAgent(context.Background(), "code", dir, outputBase, t.TempDir(), "", nil, false, "", "", "", rFlags,
		statusOpts{}, ui.New(&out), false, runOverrideFlags{})
	require.EqualError(t, err, "validation failed after 1 iteration(s)")

	assert.Equal(t, 1, countStubRuns(t, logPath))
	m := readRunMetrics(t, outputBase)
	assert.False(t, m.OverBudget, "a run that was ending anyway must not carry the over_budget marker")
	assert.InDelta(t, 0.06, m.TotalCostUSD, 1e-9)

	assert.Contains(t, out.String(), "any remaining retries will be skipped",
		"crossing the cap is still worth reporting")
	assert.NotContains(t, out.String(), "Skipping remaining retries",
		"nothing was suppressed, so the log must not say retries were skipped")
	assert.NotContains(t, out.String(), "no further iterations will start",
		"the warning must not claim a halt while over_budget stays false")
	assert.Contains(t, out.String(), "max_cost_usd has no effect",
		"a cap on a one-iteration harness can stop nothing; the run must say so up front")
}

// Under the cap, the loop must keep retrying: the budget guard must not eat
// iterations that are still affordable.
func TestRunAgent_UnderBudgetStillRetries(t *testing.T) {
	logPath := useBudgetRunStub(t, 0.01, false) // 3 iterations cost 0.03, well under the cap
	dir := newBudgetHarnessDir(t, 5.00, 3)
	outputBase := t.TempDir()

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	start := time.Now()
	err := runAgent(context.Background(), "code", dir, outputBase, t.TempDir(), "", nil, false, "", "", "", rFlags,
		statusOpts{}, ui.New(io.Discard), false, runOverrideFlags{})
	wall := time.Since(start).Seconds()
	require.EqualError(t, err, "validation failed after 3 iteration(s)")

	assert.Equal(t, 3, countStubRuns(t, logPath), "all iterations should run while under budget")
	m := readRunMetrics(t, outputBase)
	assert.False(t, m.OverBudget)
	assert.Equal(t, 3, m.Iterations)
	// The loop feeds the time each runtime call took into duration_seconds,
	// so a run that started agents has spent some, and no more than the run.
	assert.Positive(t, m.DurationSeconds, "runAgent must pass the agent's elapsed time to the aggregate")
	assert.Less(t, m.DurationSeconds, wall)
}

// The extraction-failure half of the contract: a failed repo extraction
// `continue`s past the bottom-of-loop retry check, so only the top-of-loop
// guard can suppress the retry and record over_budget. With the budget
// exhausted on iteration 1 and every download failing, iteration 2 must
// never start and the marker must still be written.
func TestRunAgent_BudgetHaltsExtractionFailureRetries(t *testing.T) {
	logPath := useBudgetRunStub(t, 0.06, true) // downloads fail; 0.06 exhausts the 0.05 cap
	dir := newBudgetHarnessDir(t, 0.05, 3)
	outputBase := t.TempDir()

	var out strings.Builder
	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	err := runAgent(context.Background(), "code", dir, outputBase, t.TempDir(), "", nil, false, "", "", "", rFlags,
		statusOpts{}, ui.New(&out), false, runOverrideFlags{})
	require.EqualError(t, err, "validation failed after 1 iteration(s) (retries stopped by max_cost_usd)")

	assert.Equal(t, 1, countStubRuns(t, logPath),
		"a second iteration started even though the budget was exhausted before the extraction-failure retry")
	assert.Contains(t, out.String(), "Skipping remaining retries",
		"the top-of-loop guard must announce the suppression it records")
	m := readRunMetrics(t, outputBase)
	assert.True(t, m.OverBudget, "the top-of-loop guard must record the suppressed extraction-failure retry")
	assert.InDelta(t, 0.06, m.TotalCostUSD, 1e-9)
	assert.Equal(t, 1, m.Iterations)
}

// A repository-validation failure under feedback_mode: append retries through
// its own `continue`. With the budget already reached, the log must not
// promise that retry and then skip it.
func TestRunAgent_BudgetHaltsRepositoryValidationRetryWithoutPromisingIt(t *testing.T) {
	logPath := useBudgetRunStubWith(t, budgetStub{costPerIteration: 0.06, rejectRepo: true})
	dir := newBudgetHarnessDir(t, 0.05, 3)
	f, err := os.OpenFile(filepath.Join(dir, "harness", "code.yaml"), os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString("  feedback_mode: append\n") // validation_loop is the last block
	require.NoError(t, err)
	require.NoError(t, f.Close())
	outputBase := t.TempDir()

	var out strings.Builder
	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	err = runAgent(context.Background(), "code", dir, outputBase, t.TempDir(), "", nil, false, "", "", "", rFlags,
		statusOpts{}, ui.New(&out), false, runOverrideFlags{})
	require.EqualError(t, err, "validation failed after 1 iteration(s) (retries stopped by max_cost_usd)")

	assert.Equal(t, 1, countStubRuns(t, logPath))
	assert.Contains(t, out.String(), "Repository validation failed")
	assert.Contains(t, out.String(), "Skipping remaining retries")
	assert.NotContains(t, out.String(), "Will retry")
	assert.NotContains(t, out.String(), "retrying with validation feedback")
	assert.True(t, readRunMetrics(t, outputBase).OverBudget)
}

// Enforcement relies on runtime-reported cost: an iteration reporting $0
// while a cap is set must produce a warning, because the cap silently
// cannot account for it.
func TestRunAgent_ZeroCostIterationWarnsWhenCapSet(t *testing.T) {
	useBudgetRunStub(t, 0, false) // runtime reports no cost
	dir := newBudgetHarnessDir(t, 5.00, 1)
	outputBase := t.TempDir()

	var out strings.Builder
	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	err := runAgent(context.Background(), "code", dir, outputBase, t.TempDir(), "", nil, false, "", "", "", rFlags,
		statusOpts{}, ui.New(&out), false, runOverrideFlags{})
	require.ErrorContains(t, err, "validation failed after 1 iteration(s)")

	assert.Contains(t, out.String(), "no cost data",
		"a zero-cost iteration under a cap must be called out in the run log")
	m := readRunMetrics(t, outputBase)
	assert.False(t, m.OverBudget)
	assert.Zero(t, m.TotalCostUSD)
}

// The other half of the zero-cost warning: without a cap there is nothing the
// missing cost weakens, so a run on a runtime that reports no cost must stay
// quiet.
func TestRunAgent_ZeroCostIterationDoesNotWarnWithoutCap(t *testing.T) {
	useBudgetRunStub(t, 0, false)
	dir := newBudgetHarnessDir(t, 0, 1) // max_cost_usd: 0 is unlimited
	outputBase := t.TempDir()

	var out strings.Builder
	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	err := runAgent(context.Background(), "code", dir, outputBase, t.TempDir(), "", nil, false, "", "", "", rFlags,
		statusOpts{}, ui.New(&out), false, runOverrideFlags{})
	require.ErrorContains(t, err, "validation failed after 1 iteration(s)")

	assert.NotContains(t, out.String(), "no cost data")
}

// Crossing the cap suppresses nothing when the iteration that crossed it
// passes validation: the loop ends for its own reasons, so over_budget stays
// out of metrics.json and no retry is reported as skipped.
func TestRunAgent_BudgetCrossedWithPassingValidationIsNotMarked(t *testing.T) {
	logPath := useBudgetRunStub(t, 0.06, false)
	dir := newBudgetHarnessDirValidating(t, 0.05, 3, "exit 0\n")
	outputBase := t.TempDir()

	var out strings.Builder
	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	err := runAgent(context.Background(), "code", dir, outputBase, t.TempDir(), "", nil, false, "", "", "", rFlags,
		statusOpts{}, ui.New(&out), false, runOverrideFlags{})
	require.NoError(t, err)

	assert.Equal(t, 1, countStubRuns(t, logPath))
	assert.Contains(t, out.String(), "any remaining retries will be skipped")
	assert.NotContains(t, out.String(), "Skipping remaining retries")
	m := readRunMetrics(t, outputBase)
	assert.False(t, m.OverBudget)
	assert.InDelta(t, 0.06, m.TotalCostUSD, 1e-9)

	entries, readErr := os.ReadDir(outputBase)
	require.NoError(t, readErr)
	raw, readErr := os.ReadFile(filepath.Join(outputBase, entries[0].Name(), "metrics.json"))
	require.NoError(t, readErr)
	assert.NotContains(t, string(raw), "over_budget")
}

// Runtime output is untrusted: a negative cost must not lower the aggregate
// the cap is checked against. It counts as unreported, and the run says so.
func TestRunAgent_InvalidCostCountsAsUnreported(t *testing.T) {
	useBudgetRunStub(t, -1, false)
	dir := newBudgetHarnessDir(t, 5.00, 1)
	outputBase := t.TempDir()

	var out strings.Builder
	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	err := runAgent(context.Background(), "code", dir, outputBase, t.TempDir(), "", nil, false, "", "", "", rFlags,
		statusOpts{}, ui.New(&out), false, runOverrideFlags{})
	require.ErrorContains(t, err, "validation failed after 1 iteration(s)")

	assert.Contains(t, out.String(), "invalid cost")
	assert.Zero(t, readRunMetrics(t, outputBase).TotalCostUSD)
}

// An agent failure returns from inside the loop, past the write that follows
// it. The deferred write is what keeps the cost of the iteration that was
// already paid for.
func TestRunAgent_AgentFailureAfterPaidIterationKeepsMetrics(t *testing.T) {
	logPath := useBudgetRunStubWith(t, budgetStub{costPerIteration: 0.01, failRunFrom: 2})
	dir := newBudgetHarnessDir(t, 5.00, 3)
	outputBase := t.TempDir()

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	err := runAgent(context.Background(), "code", dir, outputBase, t.TempDir(), "", nil, false, "", "", "", rFlags,
		statusOpts{}, ui.New(io.Discard), false, runOverrideFlags{})
	require.ErrorContains(t, err, "running agent (iteration 2)")

	assert.Equal(t, 2, countStubRuns(t, logPath))
	m := readRunMetrics(t, outputBase)
	assert.InDelta(t, 0.01, m.TotalCostUSD, 1e-9)
	assert.Equal(t, 2, m.Iterations)
}

// A run that ends before any agent ran leaves no metrics.json: readers take
// the file to mean an iteration ran, and an all-zero one would read as a
// cheap, short run.
func TestRunAgent_NoMetricsWhenNoAgentRan(t *testing.T) {
	logPath := useBudgetRunStubWith(t, budgetStub{costPerIteration: 0.01, failIterationEnv: true})
	dir := newBudgetHarnessDir(t, 5.00, 3)
	outputBase := t.TempDir()

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	err := runAgent(context.Background(), "code", dir, outputBase, t.TempDir(), "", nil, false, "", "", "", rFlags,
		statusOpts{}, ui.New(io.Discard), false, runOverrideFlags{})
	require.ErrorContains(t, err, "clearing stale iteration deadline (iteration 1)")

	assert.Zero(t, countStubRuns(t, logPath))
	entries, readErr := os.ReadDir(outputBase)
	require.NoError(t, readErr)
	require.Len(t, entries, 1)
	_, statErr := os.Stat(filepath.Join(outputBase, entries[0].Name(), "metrics.json"))
	assert.True(t, os.IsNotExist(statErr), "metrics.json was written although no agent ran")
}

// A cancelled run writes metrics.json once: the cancellation path goes
// through the run's one writer, so the deferred write does not repeat it.
// metrics.json is made a directory mid-run so every write attempt fails and
// logs a line the test can count.
func TestRunAgent_CancelledRunWritesMetricsOnce(t *testing.T) {
	logPath := useBudgetRunStubWith(t, budgetStub{hangRun: true})
	dir := newBudgetHarnessDir(t, 5.00, 3)
	outputBase := t.TempDir()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer cancel()
		for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if data, _ := os.ReadFile(logPath); strings.Contains(string(data), "\nRUN\n") {
				if entries, _ := os.ReadDir(outputBase); len(entries) == 1 {
					_ = os.Mkdir(filepath.Join(outputBase, entries[0].Name(), "metrics.json"), 0o755)
				}
				return
			}
		}
	}()

	var out strings.Builder
	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	err := runAgent(ctx, "code", dir, outputBase, t.TempDir(), "", nil, false, "", "", "", rFlags,
		statusOpts{}, ui.New(&out), false, runOverrideFlags{})
	require.ErrorContains(t, err, "run cancelled (iteration 1)")
	assert.Equal(t, 1, strings.Count(out.String(), "Failed to write metrics.json"), out.String())
}
