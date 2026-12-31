package githubactions

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/ci"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/env"
)

// pollInterval is how often a harness-run wait polls the run once it has
// been detected. BEHAVIOUR_RUN_POLL_INTERVAL overrides it (a Go duration),
// for a local forge where runs finish in seconds.
var pollInterval = env.MustDuration("BEHAVIOUR_RUN_POLL_INTERVAL", 15*time.Second)

const (
	// dispatchWait bounds how long WaitForHarnessAgent and friends wait
	// for a harness run to settle. Raised from 12 to 20 minutes to give
	// longer-running playback scenarios (which replay a full dummy-agent
	// pipeline rather than a single dispatch) room to complete without
	// spuriously timing out.
	dispatchWait = 20 * time.Minute

	// Dispatch detection uses exponential backoff: the poll interval
	// starts at dispatchPollInit, doubles each iteration up to
	// dispatchPollMax, and the total detection window is dispatchTimeout.
	// This replaces the previous fixed dispatchPoll × dispatchMaxTry
	// window to tolerate transient GitHub Actions dispatch latency.
	dispatchPollInit = 2 * time.Second
	dispatchPollMax  = 30 * time.Second
	dispatchTimeout  = 5 * time.Minute

	// countSettlePoll is the fixed poll interval used by
	// CountHarnessDispatches while waiting for in-progress runs to
	// reach a terminal state.
	countSettlePoll = 5 * time.Second

	// maxJobsRereads bounds how often the dispatch count and absence checks
	// reread an inconclusive jobs list for a completed run. At countSettlePoll
	// that is 30 seconds.
	maxJobsRereads = 6

	// pollMinBudget is the least wait budget a harness poll is started
	// with. A poll that would begin with less than this is skipped, so
	// the driver never cuts its own last poll short and then reports the
	// cutoff as a listing failure.
	pollMinBudget = 5 * time.Second

	// timeoutDiagnosticsBudget bounds the whole diagnostics pass made
	// while building a harness-wait timeout message, and lookupBudget
	// bounds each API call within it. The token may still be rate
	// limited at that point; the wait already recorded the informative
	// error, so one stalled lookup must not consume the budget of the
	// others.
	timeoutDiagnosticsBudget = 2 * time.Minute
	lookupBudget             = 30 * time.Second

	artifactRunPoll = 5 * time.Second
	artifactRunWait = 5 * time.Minute

	agentWorkflowName = "Triage Agent"

	assertNoWorkflowChecks = 3
	assertNoWorkflowDelay  = 10 * time.Second

	// harnessWorkflowFile is the workflow filename used by the harness.
	// Used to scope fail-fast and diagnostic queries to harness runs only,
	// avoiding false positives from unrelated workflow failures.
	harnessWorkflowFile = "fullsend.yaml"

	// emptyMatrixGrace is how long WaitForHarnessAgent waits, once every
	// harness run since the trigger has settled with an empty matrix and
	// dispatched nothing, for a newer run (a redelivery or a second
	// dispatch of the event) before it ends the wait (#10485). The wait
	// also never ends this way before dispatchTimeout has passed since
	// the trigger, the window the suite allows for a run to be created.
	emptyMatrixGrace = 2 * time.Minute

	// suiteDeadlineMargin is how long before the go test deadline
	// (Driver.SuiteDeadline) every wait is capped to end, so a stuck wait
	// fails one scenario with an infrastructure error instead of running
	// into the suite timeout, which panics every running scenario and is
	// never retried (#10485). It covers the timeout diagnostics
	// (timeoutDiagnosticsBudget) and the scenario's log collection and
	// teardown that follow a failed wait.
	suiteDeadlineMargin = 5 * time.Minute
)

// Driver implements ci.Driver against GitHub Actions.
type Driver struct {
	Client forge.Client
	Token  string

	// afterFunc is the timer function used by poll loops. It defaults to
	// time.After in New(). Tests inject an instant-return implementation
	// to avoid sleeping on real wall-clock intervals.
	afterFunc func(time.Duration) <-chan time.Time

	// nowFunc is the clock used by the harness-wait deadlines. It
	// defaults to time.Now in New(). Tests inject a stepping clock so
	// the timeout branch — and the diagnostics it builds — can be
	// exercised without waiting out dispatchWait on the wall clock.
	nowFunc func() time.Time

	// SuiteDeadline is the go test deadline of the suite the driver
	// serves (testing.T.Deadline), or zero for none. Every wait is capped
	// to end suiteDeadlineMargin before it, and a wait the cap ends
	// returns an infrastructure-marked error (#10485), except a harness
	// wait whose runs had all settled with an empty matrix (see
	// WaitForHarnessAgent). It is set once at construction and never
	// changed, so the driver stays safe to share.
	SuiteDeadline time.Time
}

func New(client forge.Client, token string) ci.Driver {
	return &Driver{Client: client, Token: token, afterFunc: time.After, nowFunc: time.Now}
}

// NewWithSuiteDeadline is New with Driver.SuiteDeadline set to
// suiteDeadline. A zero suiteDeadline leaves the waits uncapped.
func NewWithSuiteDeadline(client forge.Client, token string, suiteDeadline time.Time) ci.Driver {
	return &Driver{Client: client, Token: token, afterFunc: time.After, nowFunc: time.Now, SuiteDeadline: suiteDeadline}
}

// waitDeadline is the deadline of one wait: its own budget from now, or
// the suite cap (SuiteDeadline less suiteDeadlineMargin) when that comes
// first.
type waitDeadline struct {
	at time.Time
	// capped reports that the suite cap, not the wait's own budget, set
	// at, so a wait that runs out of time was ended by the cap.
	capped bool
	suite  time.Time
	// budget is how long the wait may last from its start: the wait's
	// own budget, or less when the cap set at. Timeout messages report
	// it, so a capped wait does not claim it ran for its full budget.
	budget time.Duration
}

// deadlineFor returns the deadline of a wait that may last budget from
// now, capped by SuiteDeadline (#10485).
func (d *Driver) deadlineFor(budget time.Duration) waitDeadline {
	now := d.now()
	wd := waitDeadline{at: now.Add(budget), budget: budget}
	if d.SuiteDeadline.IsZero() {
		return wd
	}
	if limit := d.SuiteDeadline.Add(-suiteDeadlineMargin); limit.Before(wd.at) {
		wd = waitDeadline{at: limit, capped: true, suite: d.SuiteDeadline, budget: max(limit.Sub(now), 0).Round(time.Second)}
	}
	return wd
}

// suiteCapText describes the cap for a timeout message that does not
// wrap the wait's usual error.
func (wd waitDeadline) suiteCapText() string {
	return fmt.Sprintf("the wait was cut short at %s, %s before the go test deadline %s",
		wd.at.UTC().Format(time.RFC3339), suiteDeadlineMargin, wd.suite.UTC().Format(time.RFC3339))
}

// timeout returns err, the error of a wait that ran out of time. When the
// suite cap set the deadline, err is instead wrapped with the cap's
// details and marked infrastructure (behaviourfail.Mark), so the suite's
// infrastructure retry can rerun the scenario instead of the whole suite
// panicking at its timeout (#10485).
func (wd waitDeadline) timeout(err error) error {
	if !wd.capped || err == nil {
		return err
	}
	return behaviourfail.Mark(fmt.Errorf("%w; %s", err, wd.suiteCapText()), "wait cut short by the suite deadline")
}

// pollBound bounds one poll's API calls by what is left of the wait, so a
// slow call or the client's rate-limit retries cannot run past the wait's
// deadline, and with it past the suite cap.
func (d *Driver) pollBound(ctx context.Context, wd waitDeadline) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, wd.at.Sub(d.now()))
}

// pollCutShort reports that a poll failed because pollBound's bound ran
// out, not because the caller's ctx ended: the wait has run out of time.
func pollCutShort(ctx, pollCtx context.Context, err error) bool {
	return err != nil && ctx.Err() == nil &&
		errors.Is(pollCtx.Err(), context.DeadlineExceeded) && errors.Is(err, context.DeadlineExceeded)
}

// now returns the current time from nowFunc, falling back to time.Now
// so that a zero-value Driver still works.
func (d *Driver) now() time.Time {
	if d.nowFunc != nil {
		return d.nowFunc()
	}
	return time.Now()
}

// timerAfter returns a channel that fires after dur. It uses afterFunc
// when set, falling back to time.After so that a zero-value Driver
// (used in some tests) still works.
func (d *Driver) timerAfter(dur time.Duration) <-chan time.Time {
	if d.afterFunc != nil {
		return d.afterFunc(dur)
	}
	return time.After(dur)
}

// nextBackoff doubles current, capping at max.
func nextBackoff(current, max time.Duration) time.Duration {
	next := current * 2
	if next > max {
		return max
	}
	return next
}

// WaitForWorkflow waits for a run of workflowFile triggered by event after
// the trigger time to be dispatched (within dispatchTimeout) and then to
// complete successfully (within dispatchWait). Each poll's API calls are
// bounded by the phase's deadline, so a rate-limited client cannot
// stretch one poll past it, and a core quota exhausted until after the
// deadline ends the wait at once (quotaExhaustedError, #10310).
//
// The dispatch phase compares the reset against its own 5-minute
// deadline. A reset 5 to 10 minutes away, which an unbounded cached
// listing used to sleep through, now ends the wait as infrastructure,
// so the suite reruns the scenario on a fresh slot instead of waiting.
//
// Both phases are capped by SuiteDeadline (#10485). A phase the cap ends
// returns an infrastructure-marked error; in the dispatch phase it does
// not wrap ci.ErrWorkflowNotDispatched, like the quota error.
func (d *Driver) WaitForWorkflow(ctx context.Context, owner, repo, workflowFile string, after time.Time, event string) (*forge.WorkflowRun, error) {
	workflowFile = filepath.Base(workflowFile)
	var triageRun *forge.WorkflowRun
	var listErrs pollErrors
	// The quota error names the usual timeout but does not wrap
	// ci.ErrWorkflowNotDispatched: a caller that retries a dispatch
	// timeout would only meet the same exhausted quota.
	dispatchHead := (&ci.NotDispatchedError{WorkflowFile: workflowFile, Event: event}).Error()
	wd := d.deadlineFor(dispatchTimeout)
	deadline := wd.at
	interval := dispatchPollInit
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-d.timerAfter(interval):
		}
		interval = nextBackoff(interval, dispatchPollMax)
		remaining := deadline.Sub(d.now())
		if remaining < pollMinBudget {
			break
		}
		if err := d.quotaExhaustedError(ctx, dispatchHead, owner, deadline, nil); err != nil {
			return nil, err
		}
		pollCtx, cancel := context.WithTimeout(ctx, remaining)
		runs, err := d.Client.ListWorkflowRuns(pollCtx, owner, repo, workflowFile)
		listErrs.record(pollCtx, err)
		cancel()
		if err != nil {
			if qerr := d.quotaExhaustedError(ctx, dispatchHead, owner, deadline, takeRateLimited(&listErrs)); qerr != nil {
				return nil, qerr
			}
			continue
		}
		if candidate := selectWorkflowRun(runs, after, event); candidate != nil {
			if candidate.Status == "completed" && candidate.Conclusion != "success" {
				return nil, fmt.Errorf("workflow %s run %d concluded with %q during dispatch", workflowFile, candidate.ID, candidate.Conclusion)
			}
			triageRun = candidate
			break
		}
	}
	if triageRun == nil {
		// The poll-error tail tells a blind wait (every listing failed)
		// apart from one that listed successfully and found no run.
		if wd.capped {
			// Like the quota error, this does not wrap
			// ci.ErrWorkflowNotDispatched: retrying the wait would only
			// meet the same cap.
			return nil, behaviourfail.Mark(fmt.Errorf("%s%s; %s", dispatchHead, listErrs.describe(nil, "polls"), wd.suiteCapText()),
				"wait cut short by the suite deadline")
		}
		return nil, &ci.NotDispatchedError{WorkflowFile: workflowFile, Event: event, Detail: listErrs.describe(nil, "polls")}
	}

	wd = d.deadlineFor(dispatchWait)
	deadline = wd.at
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-d.timerAfter(pollInterval):
		}
		remaining := deadline.Sub(d.now())
		if remaining < pollMinBudget {
			break
		}
		head := fmt.Sprintf("workflow %s run %d did not complete within deadline", workflowFile, triageRun.ID)
		if err := d.quotaExhaustedError(ctx, head, owner, deadline, nil); err != nil {
			return nil, err
		}
		run, replacement, err := d.workflowCompletionPoll(ctx, remaining, owner, repo, workflowFile, triageRun.ID, after, event)
		if err != nil {
			if qerr := d.quotaExhaustedError(ctx, head, owner, deadline, err); qerr != nil {
				return nil, qerr
			}
			continue
		}
		if run.Status == "completed" {
			if run.Conclusion == "success" {
				return run, nil
			}
			if replacement != nil && replacement.ID > triageRun.ID {
				triageRun = replacement
				continue
			}
			return run, fmt.Errorf("workflow %s run %d concluded with %q", workflowFile, run.ID, run.Conclusion)
		}
	}
	return nil, wd.timeout(fmt.Errorf("workflow %s run %d did not complete within deadline", workflowFile, triageRun.ID))
}

// workflowCompletionPoll performs one WaitForWorkflow completion poll
// with its API calls bounded by the remaining wait budget. When the run
// completed without success, it also returns the newest successful run
// that could replace it, or nil.
func (d *Driver) workflowCompletionPoll(ctx context.Context, remaining time.Duration, owner, repo, workflowFile string, runID int, after time.Time, event string) (run, replacement *forge.WorkflowRun, err error) {
	ctx, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()
	run, err = d.Client.GetWorkflowRun(ctx, owner, repo, runID)
	if err != nil {
		return nil, nil, err
	}
	if run.Status == "completed" && run.Conclusion != "success" {
		replacement = selectSuccessfulWorkflowRun(latestRuns(ctx, d, owner, repo, workflowFile), after, event)
	}
	return run, replacement, nil
}

func latestRuns(ctx context.Context, d *Driver, owner, repo, workflowFile string) []forge.WorkflowRun {
	runs, err := d.Client.ListWorkflowRuns(ctx, owner, repo, workflowFile)
	if err != nil {
		return nil
	}
	return runs
}

// selectWorkflowRun returns the newest workflow run after triggerTime that matches
// the optional event filter. Callers decide how to handle non-success conclusions.
func selectWorkflowRun(runs []forge.WorkflowRun, triggerTime time.Time, event string) *forge.WorkflowRun {
	var best *forge.WorkflowRun
	for _, run := range runs {
		if !workflowRunMatches(run, triggerTime, event) {
			continue
		}
		if best == nil || run.ID > best.ID {
			r := run
			best = &r
		}
	}
	return best
}

func selectSuccessfulWorkflowRun(runs []forge.WorkflowRun, triggerTime time.Time, event string) *forge.WorkflowRun {
	var best *forge.WorkflowRun
	for _, run := range runs {
		if !workflowRunMatches(run, triggerTime, event) {
			continue
		}
		if run.Status != "completed" || run.Conclusion != "success" {
			continue
		}
		if best == nil || run.ID > best.ID {
			r := run
			best = &r
		}
	}
	return best
}

// createdBefore reports whether a run or artifact created at created is
// earlier than the trigger. created_at has second precision, so the
// trigger is truncated to whole seconds first: otherwise a run created in
// the trigger's own second (trigger 21:56:29.4, created_at 21:56:29)
// reads as created before it and is never matched (#9495).
//
// Every positive wait uses this. The truncation also lets a wait match a
// run or artifact created up to one second before the trigger, the same
// window steps that truncate ScenarioStart already accept (#7957); each
// selector additionally filters on event, workflow, run name, artifact
// name or agent job, and prefers the newest match. The harness run
// listings also serve AssertNoHarnessAgentArtifact, which fails only on a
// non-skipped job for the named agent. AssertNoWorkflow, whose only
// filter is the workflow file, keeps the exact trigger time.
func createdBefore(created, trigger time.Time) bool {
	return created.Before(trigger.Truncate(time.Second))
}

func workflowRunMatches(run forge.WorkflowRun, triggerTime time.Time, event string) bool {
	runTime, parseErr := time.Parse(time.RFC3339, run.CreatedAt)
	if parseErr != nil || createdBefore(runTime, triggerTime) {
		return false
	}
	if event != "" && run.Event != event {
		return false
	}
	return true
}

func (d *Driver) FindCompletedWorkflowRun(ctx context.Context, owner, repo, workflowFile string, after time.Time) (*forge.WorkflowRun, error) {
	workflowFile = filepath.Base(workflowFile)
	wd := d.deadlineFor(artifactRunWait)
	for d.now().Before(wd.at) {
		pollCtx, cancel := d.pollBound(ctx, wd)
		run, err := d.findCompletedWorkflowRunOnce(pollCtx, owner, repo, workflowFile, after)
		cancel()
		if pollCutShort(ctx, pollCtx, err) {
			break
		}
		if err != nil {
			return nil, err
		}
		if run != nil {
			return run, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-d.timerAfter(artifactRunPoll):
		}
	}
	return nil, wd.timeout(fmt.Errorf("no completed workflow run for %s after %s", workflowFile, after.Format(time.RFC3339)))
}

func (d *Driver) findCompletedWorkflowRunOnce(ctx context.Context, owner, repo, workflowFile string, after time.Time) (*forge.WorkflowRun, error) {
	workflowFile = filepath.Base(workflowFile)
	for _, wf := range []string{workflowFile, ".github/workflows/" + workflowFile} {
		runs, err := d.Client.ListWorkflowRuns(ctx, owner, repo, wf)
		if err != nil {
			continue
		}
		if run := selectCompletedSuccessRun(runs, after); run != nil {
			return run, nil
		}
	}
	runs, err := d.Client.ListRecentWorkflowRuns(ctx, owner, repo, 30)
	if err != nil {
		return nil, err
	}
	return selectCompletedSuccessRunByName(runs, after, agentWorkflowName), nil
}

func selectCompletedSuccessRunByName(runs []forge.WorkflowRun, after time.Time, name string) *forge.WorkflowRun {
	var best *forge.WorkflowRun
	for _, run := range runs {
		if run.Name != name {
			continue
		}
		runTime, parseErr := time.Parse(time.RFC3339, run.CreatedAt)
		if parseErr != nil || createdBefore(runTime, after) {
			continue
		}
		if run.Status != "completed" || run.Conclusion != "success" {
			continue
		}
		if best == nil || run.ID > best.ID {
			r := run
			best = &r
		}
	}
	return best
}

func selectCompletedSuccessRun(runs []forge.WorkflowRun, after time.Time) *forge.WorkflowRun {
	var best *forge.WorkflowRun
	for _, run := range runs {
		runTime, parseErr := time.Parse(time.RFC3339, run.CreatedAt)
		if parseErr != nil || createdBefore(runTime, after) {
			continue
		}
		if run.Status != "completed" || run.Conclusion != "success" {
			continue
		}
		if best == nil || run.ID > best.ID {
			r := run
			best = &r
		}
	}
	return best
}

func (d *Driver) AssertNoWorkflow(ctx context.Context, owner, repo, workflowFile string, after time.Time) error {
	for attempt := 0; attempt < assertNoWorkflowChecks; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-d.timerAfter(assertNoWorkflowDelay):
			}
		}
		runs, err := d.Client.ListWorkflowRuns(ctx, owner, repo, workflowFile)
		if err != nil {
			return err
		}
		for _, run := range runs {
			runTime, parseErr := time.Parse(time.RFC3339, run.CreatedAt)
			if parseErr != nil {
				continue
			}
			// A negative check with no filter beyond the workflow file,
			// so the exact trigger time is kept rather than createdBefore:
			// truncating would fail on an unrelated run created earlier in
			// the trigger's own second. The cost is that a run created in
			// that same second after the trigger is not flagged either.
			if !runTime.Before(after) {
				return fmt.Errorf("unexpected workflow run %d for %s", run.ID, workflowFile)
			}
		}
	}
	return nil
}

func (d *Driver) GetRunLogs(ctx context.Context, owner, repo string, runID int) (string, error) {
	return d.Client.GetWorkflowRunLogs(ctx, owner, repo, runID)
}

// ListRecentRuns implements ci.RunLister.
func (d *Driver) ListRecentRuns(ctx context.Context, owner, repo string, limit int) ([]forge.WorkflowRun, error) {
	return d.Client.ListRecentWorkflowRuns(ctx, owner, repo, limit)
}

func (d *Driver) DownloadNamedArtifactFromRun(ctx context.Context, owner, repo string, runID int, artifactName string, destDir string) error {
	return d.downloadArtifactsFromRun(ctx, owner, repo, runID, artifactName, destDir, func(actual string) bool {
		return actual == artifactName
	})
}

func (d *Driver) DownloadAgentArtifactsFromRun(ctx context.Context, owner, repo string, runID int, agent string, destDir string) error {
	artifactName := "fullsend-" + agent
	return d.downloadArtifactsFromRun(ctx, owner, repo, runID, artifactName, destDir, func(actual string) bool {
		return agentArtifactNameMatches(actual, artifactName)
	})
}

func (d *Driver) downloadArtifactsFromRun(ctx context.Context, owner, repo string, runID int, requestedName, destDir string, matches func(string) bool) error {
	artifacts, err := d.Client.ListWorkflowRunArtifacts(ctx, owner, repo, runID)
	if err != nil {
		return err
	}
	var found bool
	for _, art := range artifacts {
		if !matches(art.Name) {
			continue
		}
		found = true
		zipData, err := d.Client.DownloadWorkflowRunArtifact(ctx, owner, repo, art.ID)
		if err != nil {
			return err
		}
		if err := extractArtifactZip(art.Name, zipData, destDir); err != nil {
			return err
		}
	}
	if found {
		return nil
	}
	return fmt.Errorf("artifact %q not found on workflow run %d", requestedName, runID)
}

func (d *Driver) DownloadArtifacts(ctx context.Context, owner, repo string, runID int, destDir string) error {
	artifacts, err := d.Client.ListWorkflowRunArtifacts(ctx, owner, repo, runID)
	if err != nil {
		return err
	}
	for _, art := range artifacts {
		zipData, err := d.Client.DownloadWorkflowRunArtifact(ctx, owner, repo, art.ID)
		if err != nil {
			return err
		}
		if err := extractArtifactZip(art.Name, zipData, destDir); err != nil {
			return err
		}
	}
	return nil
}

func (d *Driver) DownloadNamedArtifactAfter(ctx context.Context, owner, repo, artifactName string, after time.Time, destDir string) error {
	return d.downloadArtifactAfter(ctx, owner, repo, artifactName, after, destDir, false, func(actual string) bool {
		return actual == artifactName
	})
}

func (d *Driver) DownloadAgentArtifactsAfter(ctx context.Context, owner, repo, agent string, after time.Time, destDir string) error {
	artifactName := "fullsend-" + agent
	return d.downloadArtifactAfter(ctx, owner, repo, artifactName, after, destDir, true, func(actual string) bool {
		return agentArtifactNameMatches(actual, artifactName)
	})
}

func (d *Driver) downloadArtifactAfter(ctx context.Context, owner, repo, artifactName string, after time.Time, destDir string, waitForRun bool, matches func(string) bool) error {
	wd := d.deadlineFor(artifactRunWait)
	deadline := wd.at
	var lastNewestCreatedAt string
	for d.now().Before(deadline) {
		pollCtx, cancel := d.pollBound(ctx, wd)
		arts, err := d.Client.ListRepositoryArtifacts(pollCtx, owner, repo, 100)
		cancel()
		if pollCutShort(ctx, pollCtx, err) {
			break
		}
		if err != nil {
			return err
		}
		newestCreatedAt := newestRepositoryArtifactCreatedAt(arts)
		if newestCreatedAt != "" && newestCreatedAt == lastNewestCreatedAt {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-d.timerAfter(artifactRunPoll):
			}
			continue
		}
		lastNewestCreatedAt = newestCreatedAt

		matching := repositoryArtifactsAfter(arts, after, matches)
		if len(matching) > 0 {
			// A repository can have several workflow runs after the same
			// scenario start, and each run can publish the same matrix names.
			// Use the repository listing (a single bounded page) only to pick
			// the newest run. Then enumerate that run's artifacts through the
			// paginated run listing, so a run with many artifacts is
			// downloaded in full and older output cannot overwrite it.
			runID := matching[0].WorkflowRunID
			for _, art := range matching[1:] {
				if art.WorkflowRunID > runID {
					runID = art.WorkflowRunID
				}
			}
			if waitForRun {
				// Repeated-agent matrix jobs upload separate artifacts as
				// they finish, so wait for the run to reach a terminal
				// status before listing it, or a partial set is downloaded.
				if err := d.waitForRunCompleted(ctx, owner, repo, runID, deadline); err != nil {
					// Its only errors are a cancelled ctx, the (already
					// marked) quota error and running out of time.
					if ctx.Err() == nil && !behaviourfail.Is(err) {
						err = wd.timeout(err)
					}
					return err
				}
			}
			if d.SuiteDeadline.IsZero() {
				return d.downloadArtifactsFromRun(ctx, owner, repo, runID, artifactName, destDir, matches)
			}
			// The download is a transfer, not a poll, so the discovery
			// budget does not bound it, but the suite cap does: a stalled
			// listing or download must not run into the go test deadline.
			capWD := waitDeadline{at: d.SuiteDeadline.Add(-suiteDeadlineMargin), capped: true, suite: d.SuiteDeadline}
			dlCtx, cancel := d.pollBound(ctx, capWD)
			defer cancel()
			err := d.downloadArtifactsFromRun(dlCtx, owner, repo, runID, artifactName, destDir, matches)
			if pollCutShort(ctx, dlCtx, err) {
				return capWD.timeout(fmt.Errorf("artifact %q download from run %d did not finish: %w", artifactName, runID, err))
			}
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-d.timerAfter(artifactRunPoll):
		}
	}
	return wd.timeout(fmt.Errorf("artifact %q not found after %s", artifactName, after.Format(time.RFC3339)))
}

// waitForRunCompleted polls the run until it is completed, the context ends,
// or the deadline passes. If completion is not confirmed by the deadline it
// returns a timeout error (wrapping the last run lookup error, if any), so the
// caller never reports a possibly partial artifact set as complete.
//
// Each lookup is bounded by the deadline, a lookup cut short by it is not
// reported as the last error, and a core quota exhausted until after the
// deadline ends the wait at once (quotaExhaustedError, #10310).
func (d *Driver) waitForRunCompleted(ctx context.Context, owner, repo string, runID int, deadline time.Time) error {
	var lastErr error
	lastStatus := ""
	head := fmt.Sprintf("workflow run %d did not complete before the artifact wait deadline", runID)
	for {
		remaining := deadline.Sub(d.now())
		if remaining <= 0 {
			break
		}
		if err := d.quotaExhaustedError(ctx, head, owner, deadline, nil); err != nil {
			return err
		}
		pollCtx, cancel := context.WithTimeout(ctx, remaining)
		run, err := d.Client.GetWorkflowRun(pollCtx, owner, repo, runID)
		cutShort := err != nil && errors.Is(pollCtx.Err(), context.DeadlineExceeded) && errors.Is(err, context.DeadlineExceeded)
		cancel()
		switch {
		case err == nil:
			if run.Status == "completed" {
				return nil
			}
			lastErr = nil
			lastStatus = run.Status
		case !cutShort:
			lastErr = err
		}
		if err != nil {
			if qerr := d.quotaExhaustedError(ctx, head, owner, deadline, err); qerr != nil {
				return qerr
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-d.timerAfter(artifactRunPoll):
		}
	}
	if lastErr != nil {
		return fmt.Errorf("workflow run %d did not complete before the artifact wait deadline: %w", runID, lastErr)
	}
	return fmt.Errorf("workflow run %d did not complete before the artifact wait deadline (last status %q)", runID, lastStatus)
}

func newestRepositoryArtifactCreatedAt(arts []forge.RepositoryArtifact) string {
	var newest string
	for _, art := range arts {
		if art.CreatedAt > newest {
			newest = art.CreatedAt
		}
	}
	return newest
}

func selectRepositoryArtifactAfter(arts []forge.RepositoryArtifact, name string, after time.Time) *forge.RepositoryArtifact {
	var best *forge.RepositoryArtifact
	for _, art := range arts {
		if !agentArtifactNameMatches(art.Name, name) {
			continue
		}
		artTime, parseErr := time.Parse(time.RFC3339, art.CreatedAt)
		if parseErr != nil || createdBefore(artTime, after) {
			continue
		}
		if best == nil || art.ID > best.ID {
			a := art
			best = &a
		}
	}
	return best
}

func repositoryArtifactsAfter(arts []forge.RepositoryArtifact, after time.Time, matches func(string) bool) []forge.RepositoryArtifact {
	var matching []forge.RepositoryArtifact
	for _, art := range arts {
		if !matches(art.Name) {
			continue
		}
		artTime, parseErr := time.Parse(time.RFC3339, art.CreatedAt)
		if parseErr != nil || createdBefore(artTime, after) {
			continue
		}
		matching = append(matching, art)
	}
	return matching
}

// agentArtifactNameMatches accepts the stable exact name and the readable
// matrix suffix for the same logical agent. Agent names are restricted to
// alphanumerics, underscores, and hyphens, so the dot before "matrix" cannot
// be part of another agent's legacy name.
func agentArtifactNameMatches(actual, requested string) bool {
	const logicalPrefix = "fullsend-"
	if !strings.HasPrefix(requested, logicalPrefix) {
		return false
	}
	agent := strings.TrimPrefix(requested, logicalPrefix)
	if !artifactAgentNamePattern.MatchString(agent) {
		return false
	}
	if actual == requested {
		return true
	}
	suffixPrefix := requested + ".matrix-"
	if !strings.HasPrefix(actual, suffixPrefix) {
		return false
	}
	return artifactMatrixIndexPattern.MatchString(strings.TrimPrefix(actual, suffixPrefix))
}

var (
	artifactAgentNamePattern   = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	artifactMatrixIndexPattern = regexp.MustCompile(`^[0-9]+$`)
)

func extractArtifactZip(name string, zipData []byte, destDir string) error {
	tmp, err := os.CreateTemp("", "behaviour-artifact-*.zip")
	if err != nil {
		return fmt.Errorf("create temp artifact zip: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if _, err := tmp.Write(zipData); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp artifact zip: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp artifact zip: %w", err)
	}

	safeName := filepath.Base(name)
	if safeName == "" || safeName == "." {
		safeName = "artifact"
	}
	artDir := filepath.Join(destDir, safeName)
	if err := os.MkdirAll(artDir, 0o755); err != nil {
		return err
	}

	zr, err := zip.OpenReader(tmpPath)
	if err != nil {
		return fmt.Errorf("parse artifact zip %q: %w", safeName, err)
	}
	defer zr.Close()

	const perFileLimit = 10 << 20
	const totalExtractLimit = 100 << 20
	var totalExtracted int64
	for _, f := range zr.File {
		if f.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("artifact zip %q contains symlink entry %q", safeName, f.Name)
		}
		outPath := filepath.Join(artDir, f.Name)
		if !strings.HasPrefix(filepath.Clean(outPath), filepath.Clean(artDir)+string(os.PathSeparator)) {
			return fmt.Errorf("artifact zip %q contains path traversal entry %q", safeName, f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(outPath, 0o755); err != nil {
				return fmt.Errorf("create artifact dir %q: %w", f.Name, err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
			return fmt.Errorf("create artifact parent dir for %q: %w", f.Name, err)
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		data, err := readLimited(rc, perFileLimit)
		rc.Close()
		if err != nil {
			return fmt.Errorf("read artifact entry %q: %w", f.Name, err)
		}
		totalExtracted += int64(len(data))
		if totalExtracted > totalExtractLimit {
			return fmt.Errorf("artifact zip %q exceeds %d byte aggregate extraction limit", safeName, totalExtractLimit)
		}
		if err := os.WriteFile(outPath, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("entry exceeds %d byte limit", limit)
	}
	return data, nil
}

// isTerminalFailure reports whether a workflow run conclusion represents a
// real failure that should trigger fail-fast. Skipped and cancelled runs are
// excluded because they are typically concurrency-group noise, not harness
// failures.
func isTerminalFailure(conclusion string) bool {
	switch conclusion {
	case "failure", "timed_out", "startup_failure":
		return true
	default:
		return false
	}
}

// listHarnessRunsAfter returns harness workflow runs created at or after
// the trigger time. The listing error is returned rather than swallowed:
// during the #6647 flake the pool-org installation token was rate
// limited for the whole wait, every poll's listing failed, and the wait
// reported "no recent workflow runs found" for runs that existed.
// Callers record the error and surface it in their timeout diagnostics.
//
// This is capped at the live client's single-page ListWorkflowRuns listing
// (10 newest runs), which is fine for callers that only care about the
// newest eligible run (e.g. WaitForHarnessAgent's latest-eligible-run
// selection and the timeout diagnostics): the newest runs are always on
// that page. harnessRoundPollOnce's earliest-round selection cannot rely
// on that — see listHarnessRunsAfterPaginated.
func (d *Driver) listHarnessRunsAfter(ctx context.Context, owner, repo string, after time.Time) ([]forge.WorkflowRun, error) {
	runs, err := d.Client.ListWorkflowRuns(ctx, owner, repo, harnessWorkflowFile)
	if err != nil {
		return nil, err
	}
	var matched []forge.WorkflowRun
	for _, run := range runs {
		runTime, parseErr := time.Parse(time.RFC3339, run.CreatedAt)
		if parseErr != nil || createdBefore(runTime, after) {
			continue
		}
		matched = append(matched, run)
	}
	return matched, nil
}

// listHarnessRunsAfterPaginated returns harness workflow runs created at or
// after the trigger time, like listHarnessRunsAfter, but through
// ListWorkflowRunsSince, which paginates back to that time boundary
// instead of returning only the live client's newest 10 runs.
// harnessRoundPollOnce's earliest-round selection needs every eligible,
// not-yet-consumed run: ten newer harness runs — for this agent or others
// — can otherwise push an earlier eligible run off ListWorkflowRuns's
// single page, so sorting and checking consumed can no longer recover it
// and a later successful round is returned instead of the correct one
// (#7996 review).
func (d *Driver) listHarnessRunsAfterPaginated(ctx context.Context, owner, repo string, after time.Time) ([]forge.WorkflowRun, error) {
	// ListWorkflowRunsSince stops paginating at the first run created
	// before since, so it gets the truncated trigger too, or a run created
	// in the trigger's own second would end the listing.
	runs, err := d.Client.ListWorkflowRunsSince(ctx, owner, repo, harnessWorkflowFile, after.Truncate(time.Second))
	if err != nil {
		return nil, err
	}
	var matched []forge.WorkflowRun
	for _, run := range runs {
		runTime, parseErr := time.Parse(time.RFC3339, run.CreatedAt)
		if parseErr != nil || createdBefore(runTime, after) {
			continue
		}
		matched = append(matched, run)
	}
	return matched, nil
}

// formatArtifactDiagnostics summarises, for a timeout error, why the
// repo-level artifact lookup did not select the target artifact. Each
// name match is classified against the trigger time the poll loop used,
// so the message states which filter actually rejected it instead of
// guessing: absent from the (100-item) listing, created before the
// trigger time, unparseable created_at, or eligible — in which case the
// listing did not cause the miss and the run diagnostics are the place
// to look.
func formatArtifactDiagnostics(arts []forge.RepositoryArtifact, targetName string, after time.Time) string {
	if len(arts) == 0 {
		return "no repository artifacts listed"
	}
	var matched int
	var b strings.Builder
	for _, art := range arts {
		if !agentArtifactNameMatches(art.Name, targetName) {
			continue
		}
		matched++
		fmt.Fprintf(&b, "\n  artifact %d: run=%d created_at=%s ", art.ID, art.WorkflowRunID, art.CreatedAt)
		artTime, err := time.Parse(time.RFC3339, art.CreatedAt)
		switch {
		case err != nil:
			b.WriteString("(rejected: unparseable created_at)")
		case createdBefore(artTime, after):
			fmt.Fprintf(&b, "(rejected: created before trigger time %s)", after.UTC().Format(time.RFC3339))
		default:
			b.WriteString("(eligible by trigger time; not explained by the listing — run lookup failed, run not completed or cancelled/skipped, or artifact appeared after the last poll; see the run diagnostics)")
		}
	}
	if matched == 0 {
		return fmt.Sprintf("artifact %q not among the %d listed artifacts (listing is capped at 100 newest)", targetName, len(arts))
	}
	return fmt.Sprintf("artifact %q listed %d time(s):%s", targetName, matched, b.String())
}

// harnessJobPlaceholder is the job name GitHub renders when the harness
// matrix is empty, so the matrix job never expanded into a
// "Harness run (<agent>)" job. Seeing it skipped means the harness was
// never dispatched — no amount of waiting will produce an artifact.
// describeAgentJob attributes the empty matrix through the Harness
// dispatch job's own conclusion.
const harnessJobPlaceholder = "Harness run (${{ matrix.agent }})"

// harnessDispatchJobSuffix is the job that computes the harness matrix.
// Its conclusion says whether an unexpanded matrix was a decision (the
// job succeeded with an empty matrix) or a failure of the job itself.
const harnessDispatchJobSuffix = "Harness dispatch"

// describeAgentJob reports the state of the agent's harness job in a
// run, for timeout diagnostics. It distinguishes the job having run
// (with its conclusion), the matrix never having expanded (attributed
// through the Harness dispatch job's own conclusion), and the job simply
// not being present.
func (d *Driver) describeAgentJob(ctx context.Context, owner, repo string, runID int, agent string) string {
	jobs, err, cut := withLookupBudget(ctx, func(ctx context.Context) ([]forge.WorkflowJob, error) {
		return d.Client.ListWorkflowRunJobs(ctx, owner, repo, runID)
	})
	if cut {
		return "job lookup cut short by the diagnostics budget"
	}
	if err != nil {
		return fmt.Sprintf("job lookup failed: %v", err)
	}
	return describeAgentJobs(jobs, agent)
}

// describeAgentJobs is describeAgentJob for a run's job list that has
// already been read.
func describeAgentJobs(jobs []forge.WorkflowJob, agent string) string {
	if len(jobs) == 0 {
		return "no jobs listed for run (not populated yet?)"
	}
	suffix := harnessJobSuffix(agent)
	var placeholder, dispatch *forge.WorkflowJob
	for i := range jobs {
		j := &jobs[i]
		switch {
		case strings.HasSuffix(j.Name, suffix):
			return fmt.Sprintf("agent job %q status=%s conclusion=%s", j.Name, j.Status, j.Conclusion)
		case strings.HasSuffix(j.Name, harnessJobPlaceholder):
			placeholder = j
		case strings.HasSuffix(j.Name, harnessDispatchJobSuffix):
			dispatch = j
		}
	}
	if placeholder == nil {
		return fmt.Sprintf("no %q job in run", suffix)
	}
	head := fmt.Sprintf("harness matrix not expanded (job %q conclusion=%s)", placeholder.Name, placeholder.Conclusion)
	switch {
	case placeholder.Conclusion == "cancelled":
		// An empty matrix renders as a skipped placeholder; a cancelled
		// one means the run ended before the job was evaluated, which
		// says nothing about the matrix.
		return head + ": the run was cancelled before the matrix was evaluated, not dispatched with an empty matrix; see the run"
	case placeholder.Conclusion != "skipped":
		// Neither shape we can attribute (e.g. failure, timed_out):
		// report the observation only.
		return head + fmt.Sprintf(": the matrix job concluded %s without expanding; see the run", placeholder.Conclusion)
	case dispatch == nil:
		return head + fmt.Sprintf(": no %q job in run to attribute it to", harnessDispatchJobSuffix)
	case dispatch.Conclusion == "success":
		return head + fmt.Sprintf(": the %q job succeeded with an empty matrix, so no harness was dispatched for this event (possible causes include no registered harness triggers, no trigger matching the event, the actor's role not resolving or not being authorized, or a kill switch); see that job's log", dispatch.Name)
	default:
		return head + fmt.Sprintf(": the %q job concluded %s; see its log", dispatch.Name, dispatch.Conclusion)
	}
}

// withLookupBudget runs one diagnostics API call under its own
// lookupBudget slice of the diagnostics envelope. cut reports that the
// call's own context had expired when it returned a deadline error —
// the same test pollErrors.record applies — so a deadline error raised
// while the context was still live (an HTTP client timeout), or under a
// context that was cancelled rather than expired, is not mistaken for
// the driver's own cutoff.
func withLookupBudget[T any](ctx context.Context, call func(context.Context) (T, error)) (v T, err error, cut bool) {
	ctx, cancel := context.WithTimeout(ctx, lookupBudget)
	defer cancel()
	v, err = call(ctx)
	cut = err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) && errors.Is(err, context.DeadlineExceeded)
	return v, err, cut
}

// formatRunDiagnosticsWithJobs lists the harness runs after the trigger
// time with the agent's job state for every completed run, so a timeout
// caused by the harness never being dispatched reads as such instead of
// as a mysteriously successful run with no artifact.
func (d *Driver) formatRunDiagnosticsWithJobs(ctx context.Context, owner, repo, agent string, runs []forge.WorkflowRun) string {
	if len(runs) == 0 {
		return "no recent workflow runs found after trigger time"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "recent workflow runs (%d):", len(runs))
	for _, r := range runs {
		fmt.Fprintf(&b, "\n  run %d: status=%s conclusion=%s url=%s",
			r.ID, r.Status, r.Conclusion, r.HTMLURL)
		if r.Status == "completed" {
			b.WriteString("; " + d.describeAgentJob(ctx, owner, repo, r.ID, agent))
		}
	}
	return b.String()
}

// pollErrors tracks how often a call failed during a wait loop. The
// loops keep polling through failures — a transient error must not end
// a scenario — but the timeout message must say the wait was blind, not
// that nothing existed. Calls cut short by the poll's own wait budget
// are counted separately: they are the driver's doing, not an API
// failure, and must never be presented as one.
type pollErrors struct {
	calls    int
	failed   int
	cutShort int
	last     error

	// rateLimited is the first GitHub rate-limit failure recorded since
	// the last takeRateLimited, so a wait loop can check, after each
	// poll, whether that poll hit an exhausted quota.
	rateLimited error
}

// record classifies the outcome of one call made under ctx.
func (p *pollErrors) record(ctx context.Context, err error) {
	p.calls++
	if err == nil {
		return
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) && errors.Is(err, context.DeadlineExceeded) {
		p.cutShort++
		return
	}
	p.failed++
	p.last = err
	if p.rateLimited == nil && gh.IsRateLimitError(err) {
		p.rateLimited = err
	}
}

// takeRateLimited returns the first rate-limit failure any of ps
// recorded since the previous call, and clears it from all of them.
func takeRateLimited(ps ...*pollErrors) error {
	var first error
	for _, p := range ps {
		if first == nil {
			first = p.rateLimited
		}
		p.rateLimited = nil
	}
	return first
}

// quotaExhaustedError ends a wait whose org's primary GitHub core quota
// is exhausted until after the wait's deadline, since no poll can
// succeed before then (#10310). The waits call it before each poll and
// after each poll that did not settle, whatever that poll returned. A
// poll does not reliably fail with a rate-limit error on such a quota:
// an uncached request fails at once when the reset is past its context
// deadline, but the cached listings (ListWorkflowRuns,
// ListRepositoryArtifacts and friends) fetch detached under the
// client's own 10-minute bound, so with a reset inside that bound the
// poll sleeps towards the reset and is cut short by the wait's deadline
// instead. Both cases leave the client's last rate-limit reading
// (forge.RateLimitReporter) at remaining=0 with the reset, which is
// what this checks.
//
// The returned error contains head, the wait's usual timeout text,
// names the org (owner) and the reset time, wraps pollErr when it is a
// GitHub rate-limit error, and is marked as an infrastructure failure
// (the mark prefixes the text) so the suite's infrastructure retry can
// rerun the scenario on a fresh slot.
//
// The reading is client-wide. The behaviour suite builds one client per
// org, so it is the same org's quota; a concurrent request can replace
// it with another resource's reading, and then the wait keeps today's
// behaviour. It returns nil, keeping today's behaviour, unless the
// client reports a core quota (or an unnamed resource) with remaining=0
// and a reset after deadline: a reset before the deadline is waited out
// by the client within a poll, secondary rate limits leave remaining
// above zero, and a client that reports no reading gives no reset time
// to compare. A cancelled ctx also returns nil, so the wait reports the
// cancellation, which stays a scenario failure.
func (d *Driver) quotaExhaustedError(ctx context.Context, head, owner string, deadline time.Time, pollErr error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil
	}
	reporter, ok := d.Client.(forge.RateLimitReporter)
	if !ok {
		return nil
	}
	rl, seen := reporter.RateLimit()
	if !seen || rl.Remaining != 0 || rl.Reset.IsZero() || !rl.Reset.After(deadline) {
		return nil
	}
	if rl.Resource != "" && rl.Resource != "core" {
		return nil
	}
	msg := fmt.Sprintf("%s; github core quota for org %q is exhausted until %s, after the wait deadline %s (github rate limit: %s)",
		head, owner, rl.Reset.UTC().Format(time.RFC3339), deadline.UTC().Format(time.RFC3339), rl)
	var err error
	if pollErr != nil && gh.IsRateLimitError(pollErr) {
		err = fmt.Errorf("%s: %w", msg, pollErr)
	} else {
		err = errors.New(msg)
	}
	return behaviourfail.Mark(err, "github core quota exhausted")
}

// lastDelayRe strips the jittered retry delay the GitHub client embeds
// in its exhausted-retry errors, so consecutive rate-limit errors
// compare equal.
var lastDelayRe = regexp.MustCompile(`\s*\(last delay: [^)]*\)`)

func sameError(a, b error) bool {
	return a != nil && b != nil && lastDelayRe.ReplaceAllString(a.Error(), "") == lastDelayRe.ReplaceAllString(b.Error(), "")
}

// describe renders the failure tail for a timeout message. current is
// the error from the same lookup made while building the diagnostics;
// when it repeats the last recorded error, the text is not printed
// twice. what names the counted unit ("polls", "run lookups").
func (p pollErrors) describe(current error, what string) string {
	var b strings.Builder
	if p.failed > 0 {
		if sameError(current, p.last) {
			fmt.Fprintf(&b, " (same error on %d of %d %s during the wait)", p.failed, p.calls, what)
		} else {
			fmt.Fprintf(&b, " (failed on %d of %d %s during the wait; last: %v)", p.failed, p.calls, what, p.last)
		}
	}
	if p.cutShort > 0 {
		fmt.Fprintf(&b, " (%d of %d %s cut short by the wait budget)", p.cutShort, p.calls, what)
	}
	return b.String()
}

// harnessTimeoutDiagnostics builds the diagnostic tail of a harness-wait
// timeout error: the runs after the trigger time with the agent's job
// state, the artifact-listing classification, the errors recorded during
// the wait, and finally the client's last-seen GitHub rate-limit state
// when it tracks one (describeRateLimitState), so every wait site that
// reports a timeout carries the quota it observed — including the
// no-poll-failure timeouts that otherwise carry no quota information at
// all. Lookups made here can fail the same way the polls did (the token
// may still be rate limited), so each gets its own lookupBudget inside
// the timeoutDiagnosticsBudget envelope, and a lookup that is itself cut
// short reports the last poll error as the headline rather than its own
// cutoff.
func (d *Driver) harnessTimeoutDiagnostics(ctx context.Context, owner, repo, agent string, after time.Time, runsErrs, artifactErrs, lookupErrs pollErrors) string {
	ctx, cancel := context.WithTimeout(ctx, timeoutDiagnosticsBudget)
	defer cancel()

	// Both single-call listings go first: the per-run job lookups that
	// follow can each spend a lookupBudget, and the artifact
	// classification must not be the section that gets starved.
	runs, runsErr, runsCut := withLookupBudget(ctx, func(ctx context.Context) ([]forge.WorkflowRun, error) {
		return d.listHarnessRunsAfter(ctx, owner, repo, after)
	})
	arts, artsErr, artsCut := withLookupBudget(ctx, func(ctx context.Context) ([]forge.RepositoryArtifact, error) {
		return d.Client.ListRepositoryArtifacts(ctx, owner, repo, 100)
	})

	var b strings.Builder
	switch {
	case runsCut:
		b.WriteString("run listing cut short by the diagnostics budget" + lastPollError(runsErrs))
	case runsErr != nil:
		fmt.Fprintf(&b, "run listing failed: %v%s", runsErr, runsErrs.describe(runsErr, "polls"))
	default:
		b.WriteString(d.formatRunDiagnosticsWithJobs(ctx, owner, repo, agent, runs))
		b.WriteString(runsErrs.describe(nil, "polls"))
	}
	switch {
	case artsCut:
		b.WriteString("; artifact listing cut short by the diagnostics budget" + lastPollError(artifactErrs))
	case artsErr != nil:
		fmt.Fprintf(&b, "; artifact listing failed: %v%s", artsErr, artifactErrs.describe(artsErr, "polls"))
	default:
		b.WriteString("; " + formatArtifactDiagnostics(arts, "fullsend-"+agent, after))
		b.WriteString(artifactErrs.describe(nil, "polls"))
	}
	if tail := lookupErrs.describe(nil, "lookups"); tail != "" {
		b.WriteString("; run lookups" + tail)
	}
	// The rate-limit state is read outside the lookup-budget envelope:
	// RateLimit() is in-memory client state, so it costs no API call and
	// is still appended when every budgeted lookup above was cut short.
	if line := d.describeRateLimitState(); line != "" {
		b.WriteString("; " + line)
	}
	return b.String()
}

// lastPollError renders the informative error recorded during the wait
// for a lookup that the diagnostics budget cut short, if there is one.
func lastPollError(p pollErrors) string {
	if p.last == nil {
		return ""
	}
	return fmt.Sprintf("; last poll error (%d of %d polls failed): %v", p.failed, p.calls, p.last)
}

// describeRateLimitState renders the polling client's last-seen GitHub
// rate-limit state as the final section of a harness-wait timeout tail.
// The client is consumed by type assertion — the same pattern as the slot
// allocator's quota gate — because requiring the reporter in the driver's
// constructor would break every other client and test fake for a
// diagnostic-only need: a client that does not implement
// forge.RateLimitReporter (the GitLab client, and the plain fakes) adds no
// line and its timeout errors are unchanged, while a client that tracks
// rate limits but has not seen the headers yet renders an explicit
// unknown, matching the boundary-summary convention, so "tracks, nothing
// observed" stays distinguishable from "does not track". The body reuses
// RateLimit.String so timeout errors and lease-boundary summaries share
// one format; only the observed-age clause is added here, omitted
// defensively when the observation carries no timestamp. RateLimit() is
// an in-memory read, so it is made outside the diagnostics lookup-budget
// envelope and can neither be cut short nor spend the budget of a real
// lookup.
func (d *Driver) describeRateLimitState() string {
	reporter, ok := d.Client.(forge.RateLimitReporter)
	if !ok {
		return ""
	}
	rl, seen := reporter.RateLimit()
	if !seen {
		return "github rate limit: unknown (no observation yet)"
	}
	line := "github rate limit: " + rl.String()
	if !rl.Observed.IsZero() {
		line += fmt.Sprintf(", observed %s ago", d.now().Sub(rl.Observed).Round(time.Second))
	}
	return line
}

// harnessJobSuffix returns the job name suffix used by the harness workflow
// matrix for a given agent. The full job name includes a caller prefix
// (e.g. "dispatch / Harness run (pr-ping)"), so callers use HasSuffix or
// Contains to match.
func harnessJobSuffix(agent string) string {
	return "Harness run (" + agent + ")"
}

// harnessJobNameMarker matches any harness matrix job name, per-agent
// (e.g. "Harness run (triage)") or the unexpanded-matrix placeholder
// (harnessJobPlaceholder). Its presence in a run's job list means the
// harness dispatch job has produced matrix output — either concrete
// per-agent jobs or a deliberate empty matrix — as opposed to a run whose
// dispatch job is still computing the matrix, where no such job exists yet.
const harnessJobNameMarker = "Harness run ("

// builtinRoleJobName returns the static job name reusable-dispatch.yml
// assigns to one of fullsend's built-in stages (e.g. "Triage", "Code"),
// or "" if agent is not one of config.ValidAgentNames(). Built-in stages
// run as fixed per-role jobs, unlike a user-registered custom harness,
// which runs as a single matrix job named "Harness run (<agent>)"
// (harnessJobSuffix). Both forms are prefixed by the caller job id when
// surfaced through the Jobs API (e.g. "dispatch / Triage", "dispatch /
// Harness run (pr-ping)"), so matching uses HasSuffix either way.
func builtinRoleJobName(agent string) string {
	for _, name := range config.ValidAgentNames() {
		if name == agent && agent != "" {
			return strings.ToUpper(agent[:1]) + agent[1:]
		}
	}
	return ""
}

// matchAgentJob reports whether jobs contains the harness job for agent,
// returning the matched job when found. agent may name either a
// user-registered custom harness (job "Harness run (<agent>)") or one of
// the built-in stages (job named after the stage, e.g. "Triage"); both
// forms are checked (#7957).
//
// A single job list can contain both forms for the same agent name: a
// built-in stage's static job exists on every run but is skipped (or, on
// a concurrency-group cancellation unrelated to whether a same-named
// custom harness matrix job actually ran, cancelled) when that trigger
// did not schedule the stage, while a same-named user-registered custom
// harness runs as a separate matrix job that can actually execute.
// Scanning stops at the first match regardless of its state would let
// job-list order alone decide the outcome: a built-in job that already
// succeeded could shadow a same-named custom job that is still running or
// has genuinely failed, letting round polling report success prematurely
// and dispatch counting settle a count while the custom job is still in
// flight (#7996 review). To avoid that, every matching job is ranked by
// jobMatchTier and the highest-tier match wins regardless of list order:
// a still-running match outranks any completed one (the round is not
// settled yet), a genuine failure outranks a success (it must not be
// hidden), and a success outranks a weak (skipped or cancelled) match.
// Only when every match is weak does the function report one of those,
// picked arbitrarily by job-list order between a skipped and a cancelled
// match. That arbitrary pick is fine for the fail-fast/superseding
// callers, which only care whether the match is weak at all, but it is
// not a reliable evidence source for a negative assertion that must tell
// skipped and cancelled apart (#7996 review) — such callers use
// matchingAgentJobs directly instead (e.g. AssertNoHarnessAgentArtifact,
// which must still treat a cancelled match as possible execution even
// when a skipped match for the same agent is also present).
func matchAgentJob(jobs []forge.WorkflowJob, agent string) (bool, forge.WorkflowJob) {
	matches := matchingAgentJobs(jobs, agent)
	found := false
	var best forge.WorkflowJob
	bestTier := -1
	for _, j := range matches {
		tier := jobMatchTier(j)
		if !found || tier > bestTier {
			found = true
			best = j
			bestTier = tier
		}
	}
	return found, best
}

// jobMatchTier ranks a matched job by how decisive its state is for
// matchAgentJob's selection among multiple same-named matches (#7996
// review). From most to least decisive: a still-running job (the
// candidate is not settled yet, regardless of what any completed sibling
// shows), a genuine terminal failure (must not be hidden behind a
// sibling's success), a success, and finally a weak (skipped or
// cancelled) match, which carries no information about whether the agent
// actually ran.
func jobMatchTier(j forge.WorkflowJob) int {
	switch {
	case j.Status != "completed":
		return 3
	case isWeakJobMatch(j):
		return 0
	case j.Conclusion == "success":
		return 1
	default:
		return 2
	}
}

// matchingAgentJobs returns every job in jobs whose name matches the
// harness job for agent — either a user-registered custom harness job
// ("Harness run (<agent>)") or a built-in stage's static job (e.g.
// "Triage") — per matchAgentJob's doc. Unlike matchAgentJob, which
// collapses the list down to a single representative job for callers
// that need one "best" match, this returns every match so a caller that
// must not let one weak match (skipped or cancelled) shadow another can
// inspect them independently (AssertNoHarnessAgentArtifact, #7996 review).
func matchingAgentJobs(jobs []forge.WorkflowJob, agent string) []forge.WorkflowJob {
	suffix := harnessJobSuffix(agent)
	builtinSuffix := builtinRoleJobName(agent)
	var matches []forge.WorkflowJob
	for _, j := range jobs {
		if strings.HasSuffix(j.Name, suffix) || (builtinSuffix != "" && strings.HasSuffix(j.Name, builtinSuffix)) {
			matches = append(matches, j)
		}
	}
	return matches
}

// isWeakJobMatch reports whether j is a completed job that was either
// skipped (the built-in stage wasn't scheduled for this trigger) or
// cancelled. A built-in static job and a same-named custom harness
// matrix job run in distinct concurrency groups, so the static job's
// cancellation says nothing about whether the matrix job executed
// (#7957 review, fifth pass): matchAgentJob must let a stronger
// (pending, successful, or genuinely failed) match found elsewhere in
// the job list supersede either kind of weak match, the same way it
// already did for skipped alone.
func isWeakJobMatch(j forge.WorkflowJob) bool {
	return j.Status == "completed" && (j.Conclusion == "skipped" || j.Conclusion == "cancelled")
}

// isBuiltinRoleMatch reports whether job matched agent through its
// built-in stage name (e.g. "Triage", builtinRoleJobName) rather than
// through the user-registered custom-harness matrix job name
// ("Harness run (<agent>)", harnessJobSuffix). The built-in stage and a
// same-named custom harness run in distinct jobs — one static, one a
// matrix entry computed by the independent Harness dispatch job — so the
// built-in job's own conclusion, whatever it is (success, a genuine
// failure, or a weak skip/cancel), says nothing about whether a custom
// harness job will also appear for this run until the matrix itself
// resolves. Callers combine this with harnessMatrixUnresolved to decide
// whether a built-in match is decisive yet (#7996 review).
func isBuiltinRoleMatch(j forge.WorkflowJob, agent string) bool {
	return !strings.HasSuffix(j.Name, harnessJobSuffix(agent))
}

// harnessMatrixExpanded reports whether jobs shows that the harness
// workflow's matrix has resolved — either into concrete per-agent
// "Harness run (<agent>)" jobs, or into the unexpanded-matrix placeholder
// for a deliberately empty matrix. Until one of these appears, the
// dispatch job that computes the matrix is still running, so the absence
// of any particular agent's job in jobs says nothing about whether that
// agent will be scheduled.
func harnessMatrixExpanded(jobs []forge.WorkflowJob) bool {
	for _, j := range jobs {
		if strings.Contains(j.Name, harnessJobNameMarker) {
			return true
		}
	}
	return false
}

// harnessMatrixUnresolved reports whether the harness dispatch decision is
// still in progress. An unrelated expanded matrix is not sufficient evidence
// that the requested built-in stage has been scheduled: the Route job can
// still be pending while another matrix is already visible. Keep the
// candidate inconclusive until Route completes or the requested matrix has
// resolved (#7996 review).
//
// Route and the Harness dispatch job (harnessDispatchJobSuffix) are
// independent: Route decides whether built-in stages are scheduled, while
// Harness dispatch computes and expands the custom-harness matrix. Neither
// job's completion proves the matrix has resolved: downstream job
// visibility can lag the producer jobs' completion. Until expanded matrix
// jobs or the empty-matrix placeholder are visible
// (harnessMatrixExpanded), the matrix is therefore unresolved regardless of
// the Route and Harness dispatch jobs' states (#7996 review).
func harnessMatrixUnresolved(jobs []forge.WorkflowJob) bool {
	if !harnessMatrixExpanded(jobs) {
		return true
	}
	for _, j := range jobs {
		if strings.HasSuffix(j.Name, "Route") && j.Status != "completed" {
			return true
		}
	}
	return false
}

// runHasAgentJob reports whether the given workflow run contains a job
// whose name matches the harness job for agent. It also returns the
// matched job when found, and any error from the API call.
func (d *Driver) runHasAgentJob(ctx context.Context, owner, repo string, runID int, agent string) (bool, forge.WorkflowJob, error) {
	jobs, err := d.Client.ListWorkflowRunJobs(ctx, owner, repo, runID)
	if err != nil {
		return false, forge.WorkflowJob{}, fmt.Errorf("list jobs for run %d: %w", runID, err)
	}
	hasJob, job := matchAgentJob(jobs, agent)
	return hasJob, job, nil
}

// WaitForHarnessAgent waits for a successful harness-run workflow job for
// the named agent. It fails fast only when a workflow run that contains the
// agent's "Harness run (<agent>)" job reaches a terminal failure conclusion
// and no newer run for the same agent is still pending or has already
// succeeded. A dual-dispatch race can leave an earlier sibling concluding
// failure while a later run of the same agent goes on to succeed (#7574).
// Sibling workflow runs that do not schedule the agent's job are ignored.
// On a fail-fast the failed run is returned together with the error, so
// the caller can save its logs before the scenario's repository is deleted.
//
// Listing failures never end the wait — the loop keeps polling — but they
// are counted and reported on timeout so that a wait spent rate limited
// is not mistaken for a harness that never ran (#6697). The one exception
// is a core quota exhausted until after the wait's deadline, read before
// and after each poll: that ends the wait at once (quotaExhaustedError,
// #10310).
//
// The wait also ends early, returning the newest run with the empty-matrix
// diagnosis, once every harness run since the trigger has completed
// without dispatching anything and no newer run has appeared for
// emptyMatrixGrace (settledEmptyMatrix, #10485): such a wait can never
// succeed. A wait capped by SuiteDeadline that runs out of time returns an
// infrastructure-marked error, unless every run had already settled with
// an empty matrix: that stays the unmarked empty-matrix diagnosis.
func (d *Driver) WaitForHarnessAgent(ctx context.Context, owner, repo, agent string, after time.Time) (*forge.WorkflowRun, error) {
	wd := d.deadlineFor(dispatchWait)
	deadline := wd.at
	interval := dispatchPollInit
	var artifactErrs, runsErrs, lookupErrs pollErrors
	var watch emptyMatrixWatch
	head := fmt.Sprintf("harness agent %q did not complete successfully", agent)
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-d.timerAfter(interval):
		}
		interval = nextBackoff(interval, dispatchPollMax)
		// One clock reading decides both whether to poll and how much
		// budget the poll gets, so the two cannot disagree.
		remaining := deadline.Sub(d.now())
		if remaining < pollMinBudget {
			break
		}
		if err := d.quotaExhaustedError(ctx, head, owner, deadline, nil); err != nil {
			return nil, err
		}
		// Only a poll that checks the settled state again may confirm it.
		watch.confirmed = false
		run, done, err := d.harnessPollOnce(ctx, remaining, owner, repo, agent, after, &artifactErrs, &runsErrs, &lookupErrs, &watch)
		if done {
			return run, err
		}
		if err := d.quotaExhaustedError(ctx, head, owner, deadline, takeRateLimited(&artifactErrs, &runsErrs, &lookupErrs)); err != nil {
			return nil, err
		}
	}

	if wd.capped && watch.confirmed {
		// The cap ended the wait during the grace period, after the last
		// poll confirmed the settled state with every check the early end
		// makes except the grace: dispatchTimeout had passed and the
		// paginated listing showed no other run. That is the early end's
		// diagnosis, not an infrastructure failure: it stays scenario, so
		// a real deny (such as the mint 5xx of #9473) is not retried away
		// (#10472).
		return watch.newest, fmt.Errorf("harness agent %q will not run: %s, and the suite deadline ended the wait before the %s grace for a newer run was up (%s); %s",
			agent, watch.diag, emptyMatrixGrace, wd.suiteCapText(), watch.runDiag)
	}
	return nil, wd.timeout(fmt.Errorf("harness agent %q did not complete successfully; %s",
		agent, d.harnessTimeoutDiagnostics(ctx, owner, repo, agent, after, runsErrs, artifactErrs, lookupErrs)))
}

// emptyMatrixWatch is WaitForHarnessAgent's state between polls for
// settledEmptyMatrix.
type emptyMatrixWatch struct {
	// verdicts caches the decided verdict of each completed run attempt,
	// so a settled run's jobs are not listed again on every poll.
	verdicts map[runAttempt]emptyMatrixVerdict
	// runs names the set of runs the settled state was last seen with,
	// and since is when it was first seen with that set.
	runs  string
	since time.Time
	// newest, diag and runDiag are the newest run of the settled set and
	// the diagnosis an early end would return, kept so a wait the suite
	// cap ends during the grace period still reports it as a scenario
	// failure (see WaitForHarnessAgent).
	newest  *forge.WorkflowRun
	diag    string
	runDiag string
	// confirmed reports that the latest poll found the settled state
	// with every check the early end makes except the grace period.
	// WaitForHarnessAgent clears it before each poll.
	confirmed bool
}

type runAttempt struct{ id, attempt int }

// emptyMatrixVerdict says whether a completed run dispatched nothing,
// keeping its jobs for the diagnosis when it did not.
type emptyMatrixVerdict struct {
	empty bool
	jobs  []forge.WorkflowJob
}

func (w *emptyMatrixWatch) reset() {
	w.runs = ""
	w.since = time.Time{}
	w.newest = nil
	w.diag, w.runDiag = "", ""
	w.confirmed = false
}

// emptyMatrixVerdictFor classifies a completed run's jobs. The run is
// empty when its Harness dispatch job succeeded, the unexpanded matrix
// job (harnessJobPlaceholder) is listed, and every job other than Route
// and Harness dispatch was skipped: no harness and no built-in stage ran,
// so nothing in the run can still produce the agent or an event that
// would. decided is false when the listing may still lag (a job missing
// or not yet completed), so the verdict must not be cached.
func emptyMatrixVerdictFor(jobs []forge.WorkflowJob) (v emptyMatrixVerdict, decided bool) {
	var dispatch, placeholder bool
	for _, j := range jobs {
		switch {
		case strings.HasSuffix(j.Name, harnessDispatchJobSuffix):
			if j.Status != "completed" {
				return emptyMatrixVerdict{}, false
			}
			if j.Conclusion != "success" {
				return emptyMatrixVerdict{}, true
			}
			dispatch = true
		case strings.HasSuffix(j.Name, "Route"):
			// Route only decides which built-in stages run; a stage it
			// scheduled shows as a job of its own.
		case j.Status != "completed":
			return emptyMatrixVerdict{}, false
		case j.Conclusion != "skipped":
			return emptyMatrixVerdict{}, true
		case strings.HasSuffix(j.Name, harnessJobPlaceholder):
			placeholder = true
		}
	}
	if !dispatch || !placeholder {
		return emptyMatrixVerdict{}, false
	}
	return emptyMatrixVerdict{empty: true, jobs: jobs}, true
}

// settledEmptyMatrix ends WaitForHarnessAgent early when the wait can
// never succeed (#10485): every harness run since the trigger that was
// not cancelled and ran a job has completed with an empty matrix and
// nothing else run (emptyMatrixVerdictFor), and that same set of runs
// has held for emptyMatrixGrace, so no newer run — a redelivery or a
// second dispatch for the event — has appeared. It also waits until
// dispatchTimeout has passed since the trigger, the window the suite
// allows a run to be created, in case the settled run belongs to an
// earlier event and the trigger's own run is still to come.
//
// runs is one page of the newest runs (listHarnessRunsAfter), enough to
// start the grace period. Once dispatchTimeout has passed, the check
// lists every run back to the trigger instead, on every poll: a run the
// page no longer shows may be the agent's own, still in progress, pushed
// off by newer runs its events created. A poll that passes every check
// but the grace marks the watch confirmed (see WaitForHarnessAgent's
// suite-cap case).
//
// It returns the newest of those runs, so the caller can save its logs,
// and an error carrying describeAgentJob's diagnosis; nil when the wait
// should go on. A lookup that fails leaves the watch as it is.
func (d *Driver) settledEmptyMatrix(ctx context.Context, owner, repo, agent string, after time.Time, runs []forge.WorkflowRun, w *emptyMatrixWatch, lookupErrs *pollErrors) (*forge.WorkflowRun, error) {
	now := d.now()
	complete := !now.Before(after.Add(dispatchTimeout))
	if complete {
		// A run still going on the page already rules the early end out
		// on the full listing too, so skip paging for it: that is the
		// usual state of a healthy wait, and paging costs quota.
		for _, r := range runs {
			if !runOutOfEmptyMatrixSet(r) && r.Status != "completed" {
				w.reset()
				return nil, nil
			}
		}
		all, err := d.listHarnessRunsAfterPaginated(ctx, owner, repo, after)
		lookupErrs.record(ctx, err)
		if err != nil {
			return nil, nil
		}
		runs = all
	}
	var eligible []forge.WorkflowRun
	for _, r := range runs {
		if runOutOfEmptyMatrixSet(r) {
			continue
		}
		if r.Status != "completed" {
			w.reset()
			return nil, nil
		}
		eligible = append(eligible, r)
	}
	if len(eligible) == 0 {
		w.reset()
		return nil, nil
	}
	var newest forge.WorkflowRun
	var newestJobs []forge.WorkflowJob
	keys := make([]string, 0, len(eligible))
	seen := make(map[runAttempt]bool, len(eligible))
	for _, r := range eligible {
		key := runAttempt{id: r.ID, attempt: r.RunAttempt}
		if seen[key] {
			// A paginated listing can repeat a run that moved pages.
			continue
		}
		seen[key] = true
		v, ok := d.emptyMatrixVerdictOf(ctx, owner, repo, r, w, lookupErrs)
		if !ok {
			return nil, nil
		}
		if !v.empty {
			w.reset()
			return nil, nil
		}
		keys = append(keys, fmt.Sprintf("%d:%d", r.ID, r.RunAttempt))
		if len(keys) == 1 || workflowRunNewer(r, newest) {
			newest, newestJobs = r, v.jobs
		}
	}
	slices.Sort(keys)
	set := strings.Join(keys, ",")
	if w.since.IsZero() || w.runs != set {
		w.runs, w.since = set, now
	}
	if !complete {
		return nil, nil
	}
	w.newest = &newest
	w.diag = fmt.Sprintf("%d harness run(s) since the trigger completed without dispatching anything", len(keys))
	w.runDiag = fmt.Sprintf("run %d (url=%s): %s", newest.ID, newest.HTMLURL, describeAgentJobs(newestJobs, agent))
	w.confirmed = true
	if now.Sub(w.since) < emptyMatrixGrace {
		return nil, nil
	}
	return &newest, fmt.Errorf("harness agent %q will not run: %s, and no newer run appeared within %s; %s",
		agent, w.diag, emptyMatrixGrace, w.runDiag)
}

// emptyMatrixVerdictOf returns the empty-matrix verdict of a completed
// run, from the watch's cache or by listing the run's jobs. ok is false
// when the job lookup failed.
func (d *Driver) emptyMatrixVerdictOf(ctx context.Context, owner, repo string, r forge.WorkflowRun, w *emptyMatrixWatch, lookupErrs *pollErrors) (v emptyMatrixVerdict, ok bool) {
	key := runAttempt{id: r.ID, attempt: r.RunAttempt}
	if v, cached := w.verdicts[key]; cached {
		return v, true
	}
	jobs, err := d.Client.ListWorkflowRunJobs(ctx, owner, repo, r.ID)
	lookupErrs.record(ctx, err)
	if err != nil {
		return emptyMatrixVerdict{}, false
	}
	v, decided := emptyMatrixVerdictFor(jobs)
	if decided {
		if w.verdicts == nil {
			w.verdicts = make(map[runAttempt]emptyMatrixVerdict)
		}
		w.verdicts[key] = v
	}
	return v, true
}

// runOutOfEmptyMatrixSet reports a run settledEmptyMatrix leaves out: a
// cancelled run, or one that ran no job.
func runOutOfEmptyMatrixSet(r forge.WorkflowRun) bool {
	return (r.Status == "completed" && r.Conclusion == "cancelled") || runRanNoJob(r)
}

// harnessPollOnce performs one WaitForHarnessAgent poll with its API
// calls bounded by the remaining wait budget, so the client's rate-limit
// retries (up to five, each waiting on Retry-After) cannot stretch a
// poll past the deadline — attempt 1 of the #6647 flake ran 26 minutes
// against a 12-minute dispatchWait. done reports whether the wait should
// end with the returned run/error. watch carries settledEmptyMatrix's
// state between polls; nil skips that check.
func (d *Driver) harnessPollOnce(ctx context.Context, remaining time.Duration, owner, repo, agent string, after time.Time, artifactErrs, runsErrs, lookupErrs *pollErrors, watch *emptyMatrixWatch) (run *forge.WorkflowRun, done bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()
	artifactName := "fullsend-" + agent

	// Quick-success: check for the agent's artifact (a completed harness
	// job uploads the legacy exact name or its readable matrix suffix).
	arts, err := d.Client.ListRepositoryArtifacts(ctx, owner, repo, 100)
	artifactErrs.record(ctx, err)
	if err == nil {
		if art := selectRepositoryArtifactAfter(arts, artifactName, after); art != nil {
			candidate, err := d.Client.GetWorkflowRun(ctx, owner, repo, art.WorkflowRunID)
			lookupErrs.record(ctx, err)
			if err == nil && candidate.Status == "completed" {
				if candidate.Conclusion == "success" {
					return candidate, true, nil
				}
				// The harness workflow uploads the agent artifact with
				// if: always(), so a dual-dispatch sibling — cancelled,
				// skipped, or a genuine failure — can produce this
				// artifact while a later run for the same agent is
				// still going or has already succeeded.
				// selectRepositoryArtifactAfter only returns the single
				// highest-ID matching artifact, and artifact IDs are
				// assigned at upload time — if the non-success run
				// finishes uploading after the successful run, its
				// artifact keeps winning that selection on every poll,
				// hiding the success artifact from this branch
				// entirely. Scan the other matching artifacts for one
				// whose run already completed successfully before
				// deciding how to treat this artifact's conclusion —
				// otherwise a cancelled/skipped artifact that keeps
				// winning the max-ID selection would hide a
				// lower-ID success forever, since the early return
				// below never reaches this scan.
				if success := d.harnessArtifactRunSuccess(ctx, owner, repo, arts, artifactName, after, art.ID, lookupErrs); success != nil {
					return success, true, nil
				}
				// Cancelled/skipped runs are concurrency-group noise —
				// the superseding run will produce its own artifact.
				// Keep polling without a fail-fast scan this round.
				if isConcurrencySuperseded(candidate.Conclusion) {
					return nil, false, nil
				}
				// Apply the same supersede check as the recentRuns
				// job-scan branch below (#7574) before treating this
				// artifact's run as authoritative.
				recentRuns, runsErr := d.listHarnessRunsAfter(ctx, owner, repo, after)
				runsErrs.record(ctx, runsErr)
				if runsErr != nil {
					// Listing failures never end the wait (doc comment
					// above): an empty recentRuns from the error would
					// make hasSupersedingAgentRun report false and fall
					// through to the fail-fast return below on
					// incomplete information. Keep polling instead.
					return nil, false, nil
				}
				if d.hasSupersedingAgentRun(ctx, owner, repo, agent, *candidate, recentRuns, lookupErrs) {
					return nil, false, nil
				}
				return candidate, true, fmt.Errorf("harness run for %q concluded with %q (run %d: %s)",
					agent, candidate.Conclusion, candidate.ID, candidate.HTMLURL)
			}
		}
	}

	// Fail-fast: check recent harness runs for terminal failures,
	// but only attribute failure to runs that actually scheduled
	// this agent's harness job. A newer pending or successful run
	// for the same agent supersedes an earlier failure (#7574).
	recentRuns, runsErr := d.listHarnessRunsAfter(ctx, owner, repo, after)
	runsErrs.record(ctx, runsErr)
	for _, r := range recentRuns {
		if r.Status != "completed" || !isTerminalFailure(r.Conclusion) {
			continue
		}
		hasJob, job, err := d.runHasAgentJob(ctx, owner, repo, r.ID, agent)
		lookupErrs.record(ctx, err)
		// builtinRoleJobName (#7957) means hasJob is also true for a
		// built-in stage's job that exists on every run but was skipped
		// for this particular trigger (e.g. the workflow schedules a
		// "Fix" job that only runs conditionally). The run's overall
		// failure can come entirely from a sibling job in that case, so
		// only attribute it to agent when agent's own job actually ran
		// and concluded a real failure.
		if !hasJob || !isTerminalFailure(job.Conclusion) {
			continue
		}
		if d.hasSupersedingAgentRun(ctx, owner, repo, agent, r, recentRuns, lookupErrs) {
			continue
		}
		failed := r
		return &failed, true, fmt.Errorf("harness agent %q: workflow run %d concluded with %q before producing artifact (url=%s)",
			agent, r.ID, r.Conclusion, r.HTMLURL)
	}
	if watch != nil && runsErr == nil {
		if settled, err := d.settledEmptyMatrix(ctx, owner, repo, agent, after, recentRuns, watch, lookupErrs); err != nil {
			return settled, true, err
		}
	}
	return nil, false, nil
}

// WaitForHarnessAgentRound waits for the named agent's harness run to
// succeed, selecting the earliest eligible run not in consumed instead of
// WaitForHarnessAgent's latest-eligible-run selection (see interface doc,
// #7957). Unlike WaitForHarnessAgent, it does not attempt dual-dispatch
// fail-fast reconciliation (#7574): a playback scenario's harness runs are
// driven by the dummy runtime rather than racing real webhook redelivery,
// so a terminal failure on an eligible, not-yet-consumed run is reported
// directly.
func (d *Driver) WaitForHarnessAgentRound(ctx context.Context, owner, repo, agent string, after time.Time, consumed map[int]bool) (*forge.WorkflowRun, error) {
	wd := d.deadlineFor(dispatchWait)
	deadline := wd.at
	interval := dispatchPollInit
	var runsErrs, lookupErrs pollErrors
	head := fmt.Sprintf("harness agent %q did not complete a new round successfully", agent)
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-d.timerAfter(interval):
		}
		interval = nextBackoff(interval, dispatchPollMax)
		remaining := deadline.Sub(d.now())
		if remaining < pollMinBudget {
			break
		}
		if err := d.quotaExhaustedError(ctx, head, owner, deadline, nil); err != nil {
			return nil, err
		}
		run, done, err := d.harnessRoundPollOnce(ctx, remaining, owner, repo, agent, after, consumed, &runsErrs, &lookupErrs)
		if done {
			return run, err
		}
		if err := d.quotaExhaustedError(ctx, head, owner, deadline, takeRateLimited(&runsErrs, &lookupErrs)); err != nil {
			return nil, err
		}
	}
	return nil, wd.timeout(fmt.Errorf("harness agent %q did not complete a new round successfully; %s",
		agent, d.harnessTimeoutDiagnostics(ctx, owner, repo, agent, after, runsErrs, pollErrors{}, lookupErrs)))
}

// harnessRoundPollOnce performs one WaitForHarnessAgentRound poll. It scans
// runs created at or after `after`, oldest first, skipping any run already
// in consumed, and settles on the first one that schedules agent's job:
// success returns it; a genuine terminal failure (not skipped/cancelled)
// returns it with an error; a still-in-flight job for that earliest
// candidate holds off considering any later run until it settles, so an
// earlier round cannot be skipped over while still pending. An earliest
// candidate whose matrix has not resolved yet (harnessMatrixExpanded) and
// has not reached a terminal run state is treated the same way: agent's
// absence from its current job list does not yet rule out scheduling, so a
// later, already-resolved run must not be allowed to win selection instead
// (#7957 review). The same unresolved-matrix interval also applies when
// matchAgentJob reports a match on a built-in stage job (e.g. "Triage"):
// that static job exists on every run regardless of whether a same-named
// custom harness matrix job will later run on this candidate, so its
// conclusion — skipped, cancelled, a success, or a genuine failure — does
// not rule out scheduling until either the run terminates or its matrix
// resolves (#7957 review, second pass; cancelled static jobs added #7996
// review; success/failure built-in matches added #7996 review, second
// pass).
func (d *Driver) harnessRoundPollOnce(ctx context.Context, remaining time.Duration, owner, repo, agent string, after time.Time, consumed map[int]bool, runsErrs, lookupErrs *pollErrors) (run *forge.WorkflowRun, done bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()

	recentRuns, err := d.listHarnessRunsAfterPaginated(ctx, owner, repo, after)
	runsErrs.record(ctx, err)
	if err != nil {
		return nil, false, nil
	}

	ordered := make([]forge.WorkflowRun, len(recentRuns))
	copy(ordered, recentRuns)
	for i := 1; i < len(ordered); i++ {
		for j := i; j > 0 && workflowRunNewer(ordered[j-1], ordered[j]); j-- {
			ordered[j-1], ordered[j] = ordered[j], ordered[j-1]
		}
	}

	for i := range ordered {
		r := ordered[i]
		if consumed[r.ID] {
			continue
		}
		jobs, err := d.Client.ListWorkflowRunJobs(ctx, owner, repo, r.ID)
		lookupErrs.record(ctx, err)
		if err != nil {
			// The earliest not-yet-consumed candidate's job state is
			// unknown — do not let the scan fall through to a later,
			// already-resolved run while that is still uncertain
			// (#7957 review): a transient lookup failure here must not
			// let a later round win selection out of order.
			return nil, false, nil
		}
		hasJob, job := matchAgentJob(jobs, agent)
		matrixUnresolved := r.Status != "completed" && harnessMatrixUnresolved(jobs)
		if !hasJob {
			if matrixUnresolved {
				// The dispatch job that computes this run's matrix has
				// not resolved yet, and the run itself has not reached
				// a terminal state — agent's absence from jobs says
				// nothing about whether it will still be scheduled on
				// this earliest not-yet-consumed run (harnessMatrixExpanded
				// doc, #7957 review). Wait rather than letting a later,
				// already-resolved run win selection out of order.
				return nil, false, nil
			}
			continue
		}
		if matrixUnresolved && (isWeakJobMatch(job) || isBuiltinRoleMatch(job, agent)) {
			// matchAgentJob matched a built-in stage's static job — e.g.
			// "Triage" — which exists on every run independent of whether
			// a same-named custom harness matrix job will run on this
			// candidate. Until the matrix resolves or the run terminates,
			// that job's conclusion does not rule out scheduling here,
			// regardless of whether it is weak (skipped/cancelled) or
			// already settled (success or a genuine failure): a success
			// must not return this round prematurely while the
			// independent Harness dispatch job is still computing the
			// matrix, and a failure must not be reported before the real
			// custom-harness job is known either. Treat it the same as
			// the !hasJob case above rather than letting a completed
			// built-in conclusion settle this candidate and hand
			// selection to a later run (#7957 review, second pass;
			// cancelled static jobs added #7996 review; success/failure
			// built-in matches added #7996 review, second pass).
			return nil, false, nil
		}
		if job.Status != "completed" {
			// The earliest not-yet-consumed candidate that schedules
			// agent is still running; wait for it rather than
			// considering a later run out of order.
			return nil, false, nil
		}
		if job.Conclusion == "success" {
			found := r
			return &found, true, nil
		}
		if isConcurrencySuperseded(job.Conclusion) {
			continue
		}
		failed := r
		return &failed, true, fmt.Errorf("harness agent %q: workflow run %d's job concluded with %q (url=%s)",
			agent, r.ID, job.Conclusion, r.HTMLURL)
	}
	return nil, false, nil
}

// harnessArtifactRunSuccess scans arts for a matching artifact — other than
// skipID, the one already selected as the highest-ID match — that was
// created at or after after and belongs to a completed, successful
// workflow run. selectRepositoryArtifactAfter only ever returns the single
// highest-ID artifact for a logical agent, but the harness workflow uploads
// its artifact with if: always(), so a dual-dispatch sibling that
// concludes failure, cancelled, or skipped can win that selection over an
// already-succeeded run's own artifact whenever the non-success run
// finishes uploading later (#7574). This scan finds that hidden success
// without waiting for its artifact to eventually outrank the other run's
// by ID, which it may never do — including when the higher-ID artifact
// belongs to a cancelled/skipped run, which would otherwise keep winning
// the max-ID selection on every poll and hide the success forever.
func (d *Driver) harnessArtifactRunSuccess(ctx context.Context, owner, repo string, arts []forge.RepositoryArtifact, name string, after time.Time, skipID int, lookupErrs *pollErrors) *forge.WorkflowRun {
	for _, art := range arts {
		if !agentArtifactNameMatches(art.Name, name) || art.ID == skipID {
			continue
		}
		artTime, parseErr := time.Parse(time.RFC3339, art.CreatedAt)
		if parseErr != nil || createdBefore(artTime, after) {
			continue
		}
		run, err := d.Client.GetWorkflowRun(ctx, owner, repo, art.WorkflowRunID)
		lookupErrs.record(ctx, err)
		if err == nil && run.Status == "completed" && run.Conclusion == "success" {
			return run
		}
	}
	return nil
}

// workflowRunNewer reports whether a was created after b. CreatedAt is
// compared when both parse as RFC3339; otherwise run ID is the tiebreak
// (GitHub run IDs are monotonic).
func workflowRunNewer(a, b forge.WorkflowRun) bool {
	at, aErr := time.Parse(time.RFC3339, a.CreatedAt)
	bt, bErr := time.Parse(time.RFC3339, b.CreatedAt)
	if aErr == nil && bErr == nil && !at.Equal(bt) {
		return at.After(bt)
	}
	return a.ID > b.ID
}

// hasSupersedingAgentRun reports whether recentRuns contains a run newer
// than failed that either has scheduled agent's harness job and that job
// is still pending or concluded success, or cannot yet be ruled out as
// such. Dual-dispatch can leave an earlier sibling concluding failure
// while a later run of the same agent is still going, still expanding its
// job matrix, or has already succeeded; fail-fast must not treat the
// earlier failure as authoritative in any of these cases (#7574). A
// candidate is only confirmed not to supersede once either its own
// matching job has itself completed without succeeding (cancelled,
// skipped, or failure — the overall run's conclusion does not decide
// this, only the agent's own job does), or its matrix has resolved
// (harnessMatrixExpanded) without scheduling the agent at all.
//
// A job-listing error on a candidate, or a candidate whose matrix has not
// resolved yet, leaves that candidate's outcome unknown; both are treated
// as inconclusive (return true) so the caller keeps polling instead of
// fail-fasting on incomplete information. The same inconclusive treatment
// applies when the only match is a skipped or cancelled built-in stage job
// (e.g. "Triage") on a still-executing candidate whose matrix has not
// resolved: a same-named custom harness matrix job can still appear on it
// (matchAgentJob doc), so that conclusion alone does not yet rule the
// candidate out as superseding (#7957 review, third pass — mirrors
// harnessRoundPollOnce's guard; cancelled static jobs added #7996 review).
func (d *Driver) hasSupersedingAgentRun(ctx context.Context, owner, repo, agent string, failed forge.WorkflowRun, recentRuns []forge.WorkflowRun, lookupErrs *pollErrors) bool {
	for _, other := range recentRuns {
		if other.ID == failed.ID || !workflowRunNewer(other, failed) {
			continue
		}
		if other.Status == "completed" && other.Conclusion != "success" {
			continue
		}
		jobs, err := d.Client.ListWorkflowRunJobs(ctx, owner, repo, other.ID)
		lookupErrs.record(ctx, err)
		if err != nil {
			return true
		}
		if hasJob, job := matchAgentJob(jobs, agent); hasJob {
			// The overall run can conclude "success" while this agent's
			// own job was skipped or cancelled (other matrix jobs
			// succeeded) — that must not suppress fail-fast on a genuine
			// earlier failure. Only a still-pending or successfully
			// concluded agent job supersedes.
			if job.Status != "completed" || job.Conclusion == "success" {
				return true
			}
			if (isWeakJobMatch(job) || isBuiltinRoleMatch(job, agent)) && other.Status != "completed" && harnessMatrixUnresolved(jobs) {
				return true
			}
			continue
		}
		if other.Status != "completed" && harnessMatrixUnresolved(jobs) {
			return true
		}
	}
	return false
}

// WaitForFailedHarnessAgent waits for the named agent's harness run to
// complete with a terminal failure conclusion. It errors out early when
// the run completes successfully instead — callers use this to assert a
// refuse-to-push (or similar fail-closed) path.
//
// Detection is artifact-first: the fullsend action uploads the agent's
// artifact with `if: always()`, so it exists for failed
// runs too, and it is the only signal that works for both standard stage
// jobs (named e.g. "Code"/"Fix") and custom-harness matrix jobs (named
// "Harness run (<agent>)"). The job-name scan is a fallback for
// custom-harness runs that failed before uploading the artifact.
//
// Listing failures are recorded and reported on timeout, as in
// WaitForHarnessAgent.
func (d *Driver) WaitForFailedHarnessAgent(ctx context.Context, owner, repo, agent string, after time.Time) (*forge.WorkflowRun, error) {
	wd := d.deadlineFor(dispatchWait)
	deadline := wd.at
	interval := dispatchPollInit
	var artifactErrs, runsErrs, lookupErrs pollErrors
	head := fmt.Sprintf("harness agent %q did not complete with a failure", agent)
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-d.timerAfter(interval):
		}
		interval = nextBackoff(interval, dispatchPollMax)
		remaining := deadline.Sub(d.now())
		if remaining < pollMinBudget {
			break
		}
		if err := d.quotaExhaustedError(ctx, head, owner, deadline, nil); err != nil {
			return nil, err
		}
		run, done, err := d.failedHarnessPollOnce(ctx, remaining, owner, repo, agent, after, &artifactErrs, &runsErrs, &lookupErrs)
		if done {
			return run, err
		}
		if err := d.quotaExhaustedError(ctx, head, owner, deadline, takeRateLimited(&artifactErrs, &runsErrs, &lookupErrs)); err != nil {
			return nil, err
		}
	}

	return nil, wd.timeout(fmt.Errorf("harness agent %q did not complete with a failure; %s",
		agent, d.harnessTimeoutDiagnostics(ctx, owner, repo, agent, after, runsErrs, artifactErrs, lookupErrs)))
}

// failedHarnessPollOnce performs one WaitForFailedHarnessAgent poll with
// its API calls bounded by the remaining wait budget. done reports
// whether the wait should end with the returned run/error.
func (d *Driver) failedHarnessPollOnce(ctx context.Context, remaining time.Duration, owner, repo, agent string, after time.Time, artifactErrs, runsErrs, lookupErrs *pollErrors) (run *forge.WorkflowRun, done bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()
	artifactName := "fullsend-" + agent

	// Artifact-first: resolve the agent's run from its artifact and
	// inspect the run conclusion.
	arts, err := d.Client.ListRepositoryArtifacts(ctx, owner, repo, 100)
	artifactErrs.record(ctx, err)
	if err == nil {
		if art := selectRepositoryArtifactAfter(arts, artifactName, after); art != nil {
			candidate, err := d.Client.GetWorkflowRun(ctx, owner, repo, art.WorkflowRunID)
			lookupErrs.record(ctx, err)
			if err == nil && candidate.Status == "completed" {
				if isTerminalFailure(candidate.Conclusion) {
					return candidate, true, nil
				}
				if candidate.Conclusion == "success" {
					return nil, true, fmt.Errorf("harness agent %q run %d concluded successfully; expected failure (url=%s)",
						agent, candidate.ID, candidate.HTMLURL)
				}
			}
		}
	}

	// Fallback: a custom-harness run can fail before uploading the
	// artifact; attribute the failure through its matrix job name.
	// Scans every completed run regardless of overall conclusion —
	// not just runs already known to have failed — so a run whose
	// agent job succeeded despite the artifact lookup missing it
	// still fails fast instead of running out the full timeout.
	recentRuns, err := d.listHarnessRunsAfter(ctx, owner, repo, after)
	runsErrs.record(ctx, err)
	for i := range recentRuns {
		r := recentRuns[i]
		if r.Status != "completed" {
			continue
		}
		hasJob, job, err := d.runHasAgentJob(ctx, owner, repo, r.ID, agent)
		lookupErrs.record(ctx, err)
		if err != nil {
			continue
		}
		if !hasJob {
			continue
		}
		if isTerminalFailure(job.Conclusion) {
			return &r, true, nil
		}
		if job.Conclusion == "success" {
			return nil, true, fmt.Errorf("harness agent %q job in run %d concluded successfully; expected failure (url=%s)",
				agent, r.ID, r.HTMLURL)
		}
		// Skipped/cancelled jobs are concurrency noise — keep polling.
	}
	return nil, false, nil
}

// CountHarnessDispatches returns the number of harness workflow runs that
// scheduled the "Harness run (<agent>)" job after the trigger time.
//
// Runs where the agent's job was cancelled or skipped are excluded.
// GitHub's concurrency groups cancel duplicate runs when two events
// (e.g. synchronize + labeled) race, and webhook at-least-once delivery
// can trigger duplicate workflow runs for the same event. In both cases
// the concurrency group cancels the superseded run, and counting it
// would produce a false-positive exact-count assertion failure (#6053).
//
// The count settles before it is returned: a run whose agent job has not
// reached a terminal conclusion — or whose job matrix has not expanded
// yet — is polled until it completes, so an in-flight duplicate is
// classified by its final conclusion instead of being counted while its
// cancellation is still in progress. A completed run whose job listing does
// not show the matrix yet is read again, up to maxJobsRereads times, and
// then taken as it is.
func (d *Driver) CountHarnessDispatches(ctx context.Context, owner, repo, agent string, after time.Time) (int, error) {
	return d.waitDispatches(ctx, owner, repo, agent, after, false)
}

// WaitForHarnessAbsence implements ci.HarnessAbsenceWaiter. It settles the
// runs as CountHarnessDispatches does, but checks every listing it reads on
// the way, so a job that one listing shows and a later one misses still
// fails the wait. A cancelled job fails it too, because it can have run
// before it was cancelled. A completed run may first list only some of its
// matrix jobs, so reread unless an explicit empty matrix and the relevant
// built-in stage already rule out the agent. A run that never shows its
// matrix is inconclusive, except if it was cancelled or failed without jobs.
func (d *Driver) WaitForHarnessAbsence(ctx context.Context, owner, repo, agent string, after time.Time) error {
	_, err := d.waitDispatches(ctx, owner, repo, agent, after, true)
	return err
}

// waitDispatches polls settleHarnessDispatchCount until no run is pending.
func (d *Driver) waitDispatches(ctx context.Context, owner, repo, agent string, after time.Time, absence bool) (int, error) {
	wd := d.deadlineFor(dispatchWait)
	deadline := wd.at
	completedJobs := make(map[forge.WorkflowRun][]forge.WorkflowJob)
	rereads := make(map[runAttempt]int)
	lastPending := -1
	operation := fmt.Sprintf("harness %q dispatch count", agent)
	if absence {
		operation = fmt.Sprintf("harness %q absence check", agent)
	}
	for {
		pollCtx, cancel := d.pollBound(ctx, wd)
		count, pending, err := d.settleHarnessDispatchCount(pollCtx, owner, repo, agent, after, completedJobs, rereads, absence)
		cancel()
		cut := pollCutShort(ctx, pollCtx, err)
		if cut {
			pending, err = lastPending, nil
		}
		if err != nil {
			return 0, err
		}
		if pending == 0 {
			return count, nil
		}
		lastPending = pending
		if cut || d.now().After(deadline) {
			msg := fmt.Sprintf("%s did not settle: %d run(s) still pending after %s",
				operation, pending, wd.budget)
			if pending < 0 {
				msg = fmt.Sprintf("%s did not settle: the run listing did not finish within %s",
					operation, wd.budget)
			}
			if line := d.describeRateLimitState(); line != "" {
				msg += "; " + line
			}
			return 0, wd.timeout(errors.New(msg))
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-d.timerAfter(countSettlePoll):
		}
	}
}

// runUnstarted reports whether a workflow run is queued before any job
// can run. Its jobs listing cannot classify a dispatch and can still 404
// while the run sits in the queue.
func runUnstarted(status string) bool {
	switch status {
	case "queued", "requested", "pending":
		return true
	}
	return false
}

// jobsReadOutcome classifies a workflow run whose jobs listing could not
// be read.
type jobsReadOutcome int

const (
	// jobsSkipRun: the run cannot hold agent work yet, so the caller
	// ignores it — no dispatch, no violation.
	jobsSkipRun jobsReadOutcome = iota
	// jobsRetryLater: the run may hold agent work but its listing is not
	// readable yet. A settling caller keeps the run pending; a one-shot
	// caller fails closed, because an unreadable listing is not evidence
	// that no agent job ran.
	jobsRetryLater
	// jobsFatal: the listing error is unexpected and must fail the caller.
	jobsFatal
)

// runRanNoJob reports whether a completed run ran no job: skipped (every
// job's if: was false, e.g. the shim's run for a fork pull request) or
// action_required (held for a maintainer's approval, e.g. a first-time
// contributor's fork pull request on pull_request, #9221). Such a run holds
// no agent work and no dispatch decision, and its job listing can 404.
func runRanNoJob(r forge.WorkflowRun) bool {
	return r.Status == "completed" && (r.Conclusion == "skipped" || r.Conclusion == "action_required")
}

// classifyJobsError is the only place that maps a run's status and a
// jobs-listing error to a tolerance rule. The dispatch-count and
// negative-assertion paths both route their listing errors through it
// and must not grow status predicates of their own.
//
// A run that has not started cannot hold agent work, and its listing has
// been observed to 404 on the first page before the run starts, so that
// shape skips the run. A waiting run — one held on an environment
// approval — can already hold a completed agent job, so its unreadable
// listing is retry material, never evidence of absence. Any other error
// is fatal; in particular a later-page 404 means page 1 was already
// readable and may hold a completed agent job, so it is never tolerated.
func classifyJobsError(status string, err error) jobsReadOutcome {
	if !errors.Is(err, forge.ErrJobsListingNotFoundFirstPage) {
		return jobsFatal
	}
	switch {
	case runUnstarted(status):
		return jobsSkipRun
	case status == "waiting":
		return jobsRetryLater
	default:
		return jobsFatal
	}
}

// emptyHarnessMatrixDecided confirms that the dispatch job published an
// empty matrix. The first visible matrix job can appear before its peers.
func emptyHarnessMatrixDecided(jobs []forge.WorkflowJob) bool {
	if harnessMatrixUnresolved(jobs) {
		return false
	}
	var dispatched, matrixEmpty, matrixHasAgents bool
	for _, job := range jobs {
		if strings.HasSuffix(job.Name, harnessDispatchJobSuffix) {
			dispatched = job.Status == "completed" && job.Conclusion == "success"
		}
		if strings.Contains(job.Name, harnessJobNameMarker) {
			if strings.Contains(job.Name, "${{") {
				matrixEmpty = matrixEmpty || (job.Status == "completed" && job.Conclusion == "skipped")
			} else {
				matrixHasAgents = true
			}
		}
	}
	return dispatched && matrixEmpty && !matrixHasAgents
}

// settleHarnessDispatchCount classifies harness runs created after the
// trigger time into counted dispatches and pending runs. A run is pending
// when its agent job exists but has not completed, or when the run itself
// is still executing and the agent's job has not appeared yet. It is also
// pending when the only match is a built-in stage job (e.g. "Triage") on a
// still-executing run whose matrix has not resolved yet, regardless of
// that job's conclusion (skipped, cancelled, a success, or a genuine
// failure): a same-named custom harness matrix job can still appear on
// this candidate (matchAgentJob doc), so that conclusion alone does not
// yet rule out — or confirm — a dispatch here. Without this, such a run
// was either silently classified as neither counted nor pending (a weak
// match, settling and undercounting before a same-named matrix job it was
// still waiting on even appeared), or counted immediately on a successful
// built-in match before the independent Harness dispatch job finished
// computing the matrix (#7957 review, third pass — mirrors
// harnessRoundPollOnce's guard; cancelled static jobs added #7996 review;
// success/failure built-in matches added #7996 review, second pass).
//
// The job listing can lag behind a run's completion, so a completed run
// without a decisive match is pending too while its matrix is not visible.
// rereads counts those reads per run attempt and ends that state after
// maxJobsRereads. A nil rereads takes the first listing as final.
//
// With absence set, nothing is counted. A matching job that could have
// run is an error. An unresolved matrix is only tolerated for runs that
// ended before scheduling agent work (see WaitForHarnessAbsence).
func (d *Driver) settleHarnessDispatchCount(ctx context.Context, owner, repo, agent string, after time.Time, completedJobs map[forge.WorkflowRun][]forge.WorkflowJob, rereads map[runAttempt]int, absence bool) (count, pending int, err error) {
	allRuns, err := d.listHarnessRunsAfterPaginated(ctx, owner, repo, after)
	if err != nil {
		return 0, 0, err
	}
	for _, r := range allRuns {
		if runRanNoJob(r) {
			continue
		}
		if runUnstarted(r.Status) {
			// classifyJobsError would skip these runs anyway; skipping
			// before the read also avoids a listing call that 404s while
			// the run sits in the queue.
			pending++
			continue
		}
		jobs, cached := completedJobs[r]
		if !cached {
			jobs, err = d.Client.ListWorkflowRunJobs(ctx, owner, repo, r.ID)
			if err != nil {
				// Settling, so both skippable and retryable runs stay
				// pending rather than fail the count.
				if outcome := classifyJobsError(r.Status, err); outcome == jobsSkipRun || outcome == jobsRetryLater {
					pending++
					continue
				}
				return 0, 0, err
			}
		}
		if absence {
			builtinSkipped, builtinPending := false, false
			for _, job := range matchingAgentJobs(jobs, agent) {
				builtin := isBuiltinRoleMatch(job, agent)
				switch {
				case job.Conclusion == "skipped":
					builtinSkipped = builtinSkipped || builtin
				case builtin && r.Status != "completed" && job.Conclusion == "" && runUnstarted(job.Status):
					// Route can still skip a queued built-in stage. A
					// concrete custom matrix job is already a dispatch.
					builtinPending = true
				default:
					return 0, 0, fmt.Errorf("expected harness %q not to run, but job %q found in workflow run %d", agent, job.Name, r.ID)
				}
			}
			// Skip further polling once both dispatch paths are ruled out.
			if !builtinPending && (builtinRoleJobName(agent) == "" || builtinSkipped) && emptyHarnessMatrixDecided(jobs) {
				continue
			}
			if r.Status != "completed" {
				pending++
				continue
			}
			if r.Conclusion == "startup_failure" && len(jobs) == 0 {
				continue
			}
			// Completion and a visible matrix peer do not establish that the
			// job listing already shows every agent. Allow the same bounded
			// settling window whether the matrix is missing or partly visible.
			key := runAttempt{r.ID, r.RunAttempt}
			if rereads[key] < maxJobsRereads {
				rereads[key]++
				pending++
				continue
			}
			if harnessMatrixUnresolved(jobs) && r.Conclusion != "cancelled" && !(r.Conclusion == "failure" && len(jobs) == 0) {
				return 0, 0, fmt.Errorf("cannot tell whether harness %q ran: the jobs of workflow run %d (conclusion %s) never showed the harness matrix",
					agent, r.ID, r.Conclusion)
			}
			continue
		}
		hasJob, job := matchAgentJob(jobs, agent)
		if !cached {
			// Only a counted terminal match is decisive; missing jobs can still become visible.
			cacheable := r.Status == "completed" && r.RunAttempt > 0 && hasJob &&
				job.Conclusion != "" && !isConcurrencySuperseded(job.Conclusion)
			// Reruns reuse IDs; only reuse completed jobs from the same known attempt.
			for _, job := range jobs {
				if job.Status != "completed" || job.RunAttempt != r.RunAttempt {
					cacheable = false
					break
				}
			}
			if cacheable && completedJobs != nil {
				completedJobs[r] = jobs
			}
		}
		switch {
		case hasJob && job.Status != "completed":
			pending++
		case hasJob && r.Status != "completed" && harnessMatrixUnresolved(jobs) && (isWeakJobMatch(job) || isBuiltinRoleMatch(job, agent)):
			pending++
		case hasJob && !isConcurrencySuperseded(job.Conclusion):
			count++
		case !hasJob && r.Status != "completed":
			// The agent's matrix job does not exist until the Route
			// job finishes expanding the matrix, so an executing run
			// cannot be classified yet.
			pending++
		case rereads != nil && r.Conclusion != "cancelled" && harnessMatrixUnresolved(jobs):
			if key := (runAttempt{r.ID, r.RunAttempt}); rereads[key] < maxJobsRereads {
				rereads[key]++
				pending++
			}
		}
	}
	return count, pending, nil
}

// WaitForHarnessEmptyMatrix implements ci.EmptyMatrixWaiter. It waits
// for the harness runs created after the trigger time to settle, and
// requires each run that was not cancelled to show an affirmative
// empty-matrix decision: the run completed, its Harness dispatch job
// succeeded, and the matrix job was skipped without expanding into any
// "Harness run (<agent>)" job. A
// run whose dispatch job failed (for example on an event or
// authorization error) fails the wait immediately, and so does a run
// that scheduled any agent. Absent runs are waited for rather than
// treated as a pass, so a denial is never inferred from a run that has
// not been created yet. Cancelled runs are concurrency noise and are
// ignored.
func (d *Driver) WaitForHarnessEmptyMatrix(ctx context.Context, owner, repo string, after time.Time) (*forge.WorkflowRun, error) {
	const emptyMatrixHead = "harness dispatch did not settle with an empty matrix"
	wd := d.deadlineFor(dispatchWait)
	deadline := wd.at
	interval := dispatchPollInit
	var lastErr error
	var state string
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-d.timerAfter(interval):
		}
		interval = nextBackoff(interval, dispatchPollMax)
		remaining := deadline.Sub(d.now())
		if remaining < pollMinBudget {
			break
		}
		if qerr := d.quotaExhaustedError(ctx, emptyMatrixHead, owner, deadline, nil); qerr != nil {
			return nil, qerr
		}
		run, done, err := d.emptyMatrixPollOnce(ctx, remaining, owner, repo, after, &state)
		if done {
			return run, err
		}
		if err != nil {
			lastErr = err
		}
		if qerr := d.quotaExhaustedError(ctx, emptyMatrixHead, owner, deadline, err); qerr != nil {
			return nil, qerr
		}
	}
	msg := fmt.Sprintf("harness dispatch did not settle with an empty matrix within %s: %s", wd.budget, state)
	if lastErr != nil {
		msg += fmt.Sprintf(" (last lookup error: %v)", lastErr)
	}
	if line := d.describeRateLimitState(); line != "" {
		msg += "; " + line
	}
	return nil, wd.timeout(errors.New(msg))
}

// emptyMatrixPollOnce performs one WaitForHarnessEmptyMatrix poll with
// its API calls bounded by the remaining wait budget. done reports
// whether the wait should end with the returned run and error; a non-nil
// error with done false is a lookup failure to keep polling through. It
// records a description of what the poll is still waiting for in state.
func (d *Driver) emptyMatrixPollOnce(ctx context.Context, remaining time.Duration, owner, repo string, after time.Time, state *string) (*forge.WorkflowRun, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()

	// Every non-cancelled run since the trigger time must be checked, so
	// use the paginated listing: the single-page listing could drop an
	// earlier violating run once more than ten newer runs exist.
	runs, err := d.listHarnessRunsAfterPaginated(ctx, owner, repo, after)
	if err != nil {
		return nil, false, err
	}
	var settled *forge.WorkflowRun
	pending := 0
	for i := range runs {
		r := runs[i]
		// A skipped or approval-held run ran no job, e.g. the shim's run
		// for a bot comment, so it holds no dispatch decision.
		if (r.Status == "completed" && r.Conclusion == "cancelled") || runRanNoJob(r) {
			continue
		}
		if r.Status != "completed" {
			pending++
			continue
		}
		jobs, err := d.Client.ListWorkflowRunJobs(ctx, owner, repo, r.ID)
		if err != nil {
			return nil, false, fmt.Errorf("list jobs for run %d: %w", r.ID, err)
		}
		var dispatch, placeholder *forge.WorkflowJob
		for j := range jobs {
			job := jobs[j]
			if strings.HasSuffix(job.Name, harnessDispatchJobSuffix) {
				dispatch = &jobs[j]
			}
			if strings.HasSuffix(job.Name, harnessJobPlaceholder) {
				placeholder = &jobs[j]
			} else if strings.Contains(job.Name, harnessJobNameMarker) {
				return nil, true, fmt.Errorf("expected an empty harness matrix, but job %q was scheduled in workflow run %d", job.Name, r.ID)
			}
		}
		switch {
		case dispatch == nil:
			// A completed run's jobs are final, but the job listing
			// can lag; keep polling until the dispatch job shows up.
			pending++
		case dispatch.Status != "completed":
			pending++
		case dispatch.Conclusion != "success":
			return nil, true, fmt.Errorf("expected the %q job to succeed with an empty matrix, but it concluded %s in workflow run %d; see the run logs", dispatch.Name, dispatch.Conclusion, r.ID)
		case placeholder == nil:
			// The unexpanded matrix job is the evidence of an empty
			// matrix; without it nothing was demonstrated. The job
			// listing can lag, so keep polling.
			pending++
		case placeholder.Status != "completed":
			pending++
		case placeholder.Conclusion != "skipped":
			// A cancelled, failed, or timed-out matrix job that never
			// expanded is not an empty-matrix decision.
			return nil, true, fmt.Errorf("expected the %q job to be skipped with an empty matrix, but it concluded %s without expanding in workflow run %d; see the run logs", placeholder.Name, placeholder.Conclusion, r.ID)
		case settled == nil:
			settled = &runs[i]
		}
	}
	switch {
	case pending > 0:
		*state = fmt.Sprintf("%d harness run(s) still in progress", pending)
		return nil, false, nil
	case settled == nil:
		*state = "no harness run created after the trigger time"
		return nil, false, nil
	}
	return settled, true, nil
}

// isConcurrencySuperseded reports whether a job conclusion indicates
// the run was superseded by a concurrency group (cancelled or skipped).
// These runs should not count toward dispatch totals because the
// platform handled deduplication correctly.
func isConcurrencySuperseded(conclusion string) bool {
	switch conclusion {
	case "cancelled", "skipped":
		return true
	default:
		return false
	}
}

// AssertNoHarnessAgentArtifact asserts that the named agent's harness job
// did not run after the trigger time. It checks workflow run jobs rather
// than artifacts so that sibling runs for other agents are not mistaken
// for evidence.
func (d *Driver) AssertNoHarnessAgentArtifact(ctx context.Context, owner, repo, agent string, after time.Time) error {
	allRuns, err := d.listHarnessRunsAfterPaginated(ctx, owner, repo, after)
	if err != nil {
		return err
	}
	for _, r := range allRuns {
		if runRanNoJob(r) {
			continue
		}
		jobs, err := d.Client.ListWorkflowRunJobs(ctx, owner, repo, r.ID)
		if err != nil {
			// One-shot, so only a run that cannot hold agent work yet is
			// skipped: an unreadable listing is not evidence that no
			// agent job ran, so retryable and fatal both fail closed.
			if classifyJobsError(r.Status, err) != jobsSkipRun {
				return err
			}
			continue
		}
		// Every matching job is inspected independently here, rather than
		// through matchAgentJob's single "best" match: a job list can
		// contain both a skipped built-in stage job (e.g. "Triage") and a
		// cancelled same-named custom harness matrix job for the same
		// agent, and matchAgentJob's tie-break — which treats skipped and
		// cancelled as equally "weak" for the fail-fast/superseding paths
		// that need one representative job — would arbitrarily keep
		// whichever came first in job-list order. A negative assertion
		// cannot depend on that order: a skipped job (builtinRoleJobName,
		// #7957) is present on every run but never evidence the agent
		// ran, while a cancelled job can mean it ran before being
		// cancelled — forge.WorkflowJob exposes no started-at metadata
		// that would let us rule that out — so a cancelled match must
		// still fail the assertion even when a skipped match for the
		// same agent is also present (#7996 review).
		for _, job := range matchingAgentJobs(jobs, agent) {
			if job.Conclusion != "skipped" {
				return fmt.Errorf("expected harness %q not to run, but job %q found in workflow run %d",
					agent, job.Name, r.ID)
			}
		}
	}
	return nil
}
