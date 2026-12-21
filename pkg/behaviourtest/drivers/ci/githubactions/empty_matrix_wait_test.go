package githubactions

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/failclass"
)

// settledWaitStart is the trigger time and the first clock reading of the
// settled-empty-matrix tests.
var settledWaitStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// recordingClock is steppingClock that also remembers its last reading,
// so a test can tell how far into the wait it ended.
type recordingClock struct {
	next func() time.Time
	last atomic.Int64
}

func newRecordingClock(start time.Time, step time.Duration) *recordingClock {
	return &recordingClock{next: steppingClock(start, step)}
}

func (c *recordingClock) now() time.Time {
	t := c.next()
	c.last.Store(t.UnixNano())
	return t
}

func (c *recordingClock) lastReading() time.Time {
	return time.Unix(0, c.last.Load()).UTC()
}

// incidentRun and incidentJobs are the #10485 shape: the event's run
// completed, its Harness dispatch job succeeded with an empty matrix
// (the bot-role lookup denied the bot), and nothing else ran.
func incidentRun(id int, createdAt string) forge.WorkflowRun {
	return forge.WorkflowRun{
		ID: id, Status: "completed", Conclusion: "success", Event: "pull_request_review",
		CreatedAt: createdAt, HTMLURL: "https://github.com/org/repo/actions/runs/" + strconv.Itoa(id),
	}
}

func incidentJobs() []forge.WorkflowJob {
	return []forge.WorkflowJob{
		{ID: 1, Name: "dispatch / Route", Status: "completed", Conclusion: "success"},
		{ID: 2, Name: "dispatch / Harness dispatch", Status: "completed", Conclusion: "success"},
		{ID: 3, Name: "dispatch / Review", Status: "completed", Conclusion: "skipped"},
		{ID: 4, Name: emptyMatrixPlaceholderJob, Status: "completed", Conclusion: "skipped"},
	}
}

func newSettledTestDriver(client forge.Client, clock *recordingClock) *Driver {
	return &Driver{Client: client, afterFunc: instantAfter, nowFunc: clock.now}
}

// TestWaitForHarnessAgent_SettledEmptyMatrixEndsWait pins #10485 ask 1:
// a wait whose only harness run settled with an empty matrix ends soon
// after the grace period, not after dispatchWait, and returns the run
// with describeAgentJob's empty-matrix diagnosis.
func TestWaitForHarnessAgent_SettledEmptyMatrixEndsWait(t *testing.T) {
	t.Parallel()

	client := forge.NewFakeClient()
	client.WorkflowRunsList = map[string][]forge.WorkflowRun{
		"org/repo/fullsend.yaml": {incidentRun(300, "2026-01-01T00:00:30Z")},
	}
	client.WorkflowRunJobs = map[int][]forge.WorkflowJob{300: incidentJobs()}

	clock := newRecordingClock(settledWaitStart, time.Minute)
	run, err := newSettledTestDriver(client, clock).WaitForHarnessAgent(context.Background(), "org", "repo", "needs-review-bot", settledWaitStart)
	require.Error(t, err)
	require.NotNil(t, run, "the settled run is returned so its logs can be saved")
	assert.Equal(t, 300, run.ID)
	msg := err.Error()
	assert.Contains(t, msg, `harness agent "needs-review-bot" will not run`)
	assert.Contains(t, msg, "no newer run appeared within 2m0s")
	assert.Contains(t, msg, `the "dispatch / Harness dispatch" job succeeded with an empty matrix, so no harness was dispatched for this event`)
	assert.NotContains(t, msg, "did not complete successfully", "the wait must not run out its deadline")

	ended := clock.lastReading()
	assert.False(t, ended.Before(settledWaitStart.Add(dispatchTimeout)), "the wait never ends this way before dispatchTimeout since the trigger, ended at %s", ended)
	assert.Less(t, ended.Sub(settledWaitStart), dispatchWait/2, "the wait must end well before dispatchWait, ended at %s", ended)
}

// changingRunsClient serves a different harness run listing from its
// switchAt-th ListWorkflowRuns call on.
type changingRunsClient struct {
	*forge.FakeClient
	before, after []forge.WorkflowRun
	switchAt      int

	mu    sync.Mutex
	calls int
}

func (c *changingRunsClient) ListWorkflowRuns(context.Context, string, string, string) ([]forge.WorkflowRun, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.calls >= c.switchAt {
		return append([]forge.WorkflowRun(nil), c.after...), nil
	}
	return append([]forge.WorkflowRun(nil), c.before...), nil
}

// ListWorkflowRunsSince serves the same listing as the latest
// ListWorkflowRuns call, without counting as one.
func (c *changingRunsClient) ListWorkflowRunsSince(context.Context, string, string, string, time.Time) ([]forge.WorkflowRun, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.calls >= c.switchAt {
		return append([]forge.WorkflowRun(nil), c.after...), nil
	}
	return append([]forge.WorkflowRun(nil), c.before...), nil
}

// TestWaitForHarnessAgent_NewerRunWithinGraceKeepsWaiting checks the grace
// period: a newer run for the event that appears after the first run
// settled empty resumes the wait, so the wait does not end early.
func TestWaitForHarnessAgent_NewerRunWithinGraceKeepsWaiting(t *testing.T) {
	t.Parallel()

	fake := forge.NewFakeClient()
	fake.WorkflowRunJobs = map[int][]forge.WorkflowJob{
		300: incidentJobs(),
		301: {{ID: 5, Name: "dispatch / Route", Status: "in_progress"}},
	}
	settled := incidentRun(300, "2026-01-01T00:00:30Z")
	newer := forge.WorkflowRun{ID: 301, Status: "in_progress", CreatedAt: "2026-01-01T00:01:30Z"}
	client := &changingRunsClient{
		FakeClient: fake,
		before:     []forge.WorkflowRun{settled},
		after:      []forge.WorkflowRun{settled, newer},
		switchAt:   2,
	}

	clock := newRecordingClock(settledWaitStart, time.Minute)
	run, err := newSettledTestDriver(client, clock).WaitForHarnessAgent(context.Background(), "org", "repo", "needs-review-bot", settledWaitStart)
	require.Error(t, err)
	assert.Nil(t, run)
	assert.Contains(t, err.Error(), `harness agent "needs-review-bot" did not complete successfully`)
	assert.NotContains(t, err.Error(), "will not run")
}

// TestWaitForHarnessAgent_NewerSettledRunRestartsGrace checks that a newer
// run that also settles empty restarts the grace period instead of
// ending the wait on the first run's timer.
func TestWaitForHarnessAgent_NewerSettledRunRestartsGrace(t *testing.T) {
	t.Parallel()

	fake := forge.NewFakeClient()
	fake.WorkflowRunJobs = map[int][]forge.WorkflowJob{300: incidentJobs(), 301: incidentJobs()}
	first := incidentRun(300, "2026-01-01T00:00:30Z")
	second := incidentRun(301, "2026-01-01T00:01:30Z")
	client := &changingRunsClient{
		FakeClient: fake,
		before:     []forge.WorkflowRun{first},
		after:      []forge.WorkflowRun{second, first},
		switchAt:   3,
	}

	// Each poll reads the clock twice (budget, then settled state), one
	// minute apart: poll 3 first sees the newer run at minute 6, when the
	// first run's grace (seen at minute 2) and dispatchTimeout have
	// both passed.
	clock := newRecordingClock(settledWaitStart, time.Minute)
	run, err := newSettledTestDriver(client, clock).WaitForHarnessAgent(context.Background(), "org", "repo", "needs-review-bot", settledWaitStart)
	require.Error(t, err)
	require.NotNil(t, run)
	assert.Equal(t, 301, run.ID, "the newest settled run carries the diagnosis")
	assert.Contains(t, err.Error(), "2 harness run(s) since the trigger completed without dispatching anything")
	newerSeen := settledWaitStart.Add(6 * time.Minute)
	assert.False(t, clock.lastReading().Before(newerSeen.Add(emptyMatrixGrace)),
		"the newer run restarts the grace period, ended at %s", clock.lastReading())
}

// TestWaitForHarnessAgent_RunsThatDispatchedSomethingDoNotEndWait checks
// that runs which did dispatch something, or whose state is unknown,
// never end the wait early.
func TestWaitForHarnessAgent_RunsThatDispatchedSomethingDoNotEndWait(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		jobs    []forge.WorkflowJob
		jobsErr error
	}{
		{
			name: "a built-in stage ran",
			jobs: []forge.WorkflowJob{
				{ID: 1, Name: "dispatch / Route", Status: "completed", Conclusion: "success"},
				{ID: 2, Name: "dispatch / Harness dispatch", Status: "completed", Conclusion: "success"},
				{ID: 3, Name: "dispatch / Triage", Status: "completed", Conclusion: "success"},
				{ID: 4, Name: emptyMatrixPlaceholderJob, Status: "completed", Conclusion: "skipped"},
			},
		},
		{
			name: "the harness dispatch job failed",
			jobs: []forge.WorkflowJob{
				{ID: 2, Name: "dispatch / Harness dispatch", Status: "completed", Conclusion: "failure"},
				{ID: 4, Name: emptyMatrixPlaceholderJob, Status: "completed", Conclusion: "skipped"},
			},
		},
		{
			name: "the unexpanded matrix job is not listed yet",
			jobs: []forge.WorkflowJob{
				{ID: 2, Name: "dispatch / Harness dispatch", Status: "completed", Conclusion: "success"},
			},
		},
		{
			name:    "the job listing fails",
			jobsErr: errRateLimited,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := forge.NewFakeClient()
			client.WorkflowRunsList = map[string][]forge.WorkflowRun{
				"org/repo/fullsend.yaml": {incidentRun(300, "2026-01-01T00:00:30Z")},
			}
			client.WorkflowRunJobs = map[int][]forge.WorkflowJob{300: tc.jobs}
			if tc.jobsErr != nil {
				client.Errors = map[string]error{"ListWorkflowRunJobs": tc.jobsErr}
			}

			clock := newRecordingClock(settledWaitStart, time.Minute)
			run, err := newSettledTestDriver(client, clock).WaitForHarnessAgent(context.Background(), "org", "repo", "code", settledWaitStart)
			require.Error(t, err)
			assert.Nil(t, run)
			assert.Contains(t, err.Error(), `harness agent "code" did not complete successfully`)
			assert.NotContains(t, err.Error(), "will not run")
		})
	}
}

func TestEmptyMatrixVerdictFor(t *testing.T) {
	t.Parallel()

	dispatchOK := forge.WorkflowJob{Name: "dispatch / Harness dispatch", Status: "completed", Conclusion: "success"}
	placeholder := forge.WorkflowJob{Name: emptyMatrixPlaceholderJob, Status: "completed", Conclusion: "skipped"}
	route := forge.WorkflowJob{Name: "dispatch / Route", Status: "completed", Conclusion: "failure"}
	cases := []struct {
		name        string
		jobs        []forge.WorkflowJob
		wantEmpty   bool
		wantDecided bool
	}{
		{name: "empty matrix, nothing ran", jobs: incidentJobs(), wantEmpty: true, wantDecided: true},
		{name: "Route's conclusion does not matter", jobs: []forge.WorkflowJob{route, dispatchOK, placeholder}, wantEmpty: true, wantDecided: true},
		{name: "no jobs listed yet", jobs: nil},
		{name: "dispatch job still running", jobs: []forge.WorkflowJob{{Name: "dispatch / Harness dispatch", Status: "in_progress"}, placeholder}},
		{name: "dispatch job failed", jobs: []forge.WorkflowJob{{Name: "dispatch / Harness dispatch", Status: "completed", Conclusion: "failure"}, placeholder}, wantDecided: true},
		{name: "another job still running", jobs: []forge.WorkflowJob{dispatchOK, placeholder, {Name: "dispatch / Code", Status: "queued"}}},
		{name: "matrix expanded", jobs: []forge.WorkflowJob{dispatchOK, {Name: "dispatch / Harness run (triage)", Status: "completed", Conclusion: "success"}}, wantDecided: true},
		{name: "unexpanded matrix job cancelled", jobs: []forge.WorkflowJob{dispatchOK, {Name: emptyMatrixPlaceholderJob, Status: "completed", Conclusion: "cancelled"}}, wantDecided: true},
		{name: "no dispatch job", jobs: []forge.WorkflowJob{placeholder}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v, decided := emptyMatrixVerdictFor(tc.jobs)
			assert.Equal(t, tc.wantEmpty, v.empty, "empty")
			assert.Equal(t, tc.wantDecided, decided, "decided")
			if v.empty {
				assert.Equal(t, tc.jobs, v.jobs, "an empty verdict keeps the jobs for the diagnosis")
			}
		})
	}
}

// hiddenRunClient serves one settled run on the single-page listing and,
// on the paginated listing, also an older run still in progress that the
// page no longer shows.
type hiddenRunClient struct {
	*forge.FakeClient
	page, all []forge.WorkflowRun
}

func (c *hiddenRunClient) ListWorkflowRuns(context.Context, string, string, string) ([]forge.WorkflowRun, error) {
	return append([]forge.WorkflowRun(nil), c.page...), nil
}

func (c *hiddenRunClient) ListWorkflowRunsSince(context.Context, string, string, string, time.Time) ([]forge.WorkflowRun, error) {
	return append([]forge.WorkflowRun(nil), c.all...), nil
}

// TestWaitForHarnessAgent_RunOffThePageKeepsWaiting: the one-page run
// listing shows only newer runs that settled empty, while the agent's own
// run, pushed off that page, is still in progress. The wait must not end
// early; it runs out its deadline as before.
func TestWaitForHarnessAgent_RunOffThePageKeepsWaiting(t *testing.T) {
	t.Parallel()

	fake := forge.NewFakeClient()
	fake.WorkflowRunJobs = map[int][]forge.WorkflowJob{300: incidentJobs()}
	settled := incidentRun(300, "2026-01-01T00:00:30Z")
	agentRun := forge.WorkflowRun{ID: 299, Status: "in_progress", CreatedAt: "2026-01-01T00:00:10Z"}
	client := &hiddenRunClient{FakeClient: fake, page: []forge.WorkflowRun{settled}, all: []forge.WorkflowRun{settled, agentRun}}

	clock := newRecordingClock(settledWaitStart, time.Minute)
	_, err := newSettledTestDriver(client, clock).WaitForHarnessAgent(context.Background(), "org", "repo", "needs-review-bot", settledWaitStart)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "will not run", "a run since the trigger the page did not show may be the agent's")
	assert.Contains(t, err.Error(), "did not complete successfully")
}

// failingRunsClient serves its run listing for the first okCalls
// ListWorkflowRuns calls, then fails every call after.
type failingRunsClient struct {
	*forge.FakeClient
	runs    []forge.WorkflowRun
	okCalls int

	mu    sync.Mutex
	calls int
}

func (c *failingRunsClient) ListWorkflowRuns(context.Context, string, string, string) ([]forge.WorkflowRun, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.calls > c.okCalls {
		return nil, errors.New("listing failed")
	}
	return append([]forge.WorkflowRun(nil), c.runs...), nil
}

// ListWorkflowRunsSince serves the runs while ListWorkflowRuns still
// does, and fails with it after.
func (c *failingRunsClient) ListWorkflowRunsSince(context.Context, string, string, string, time.Time) ([]forge.WorkflowRun, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.calls > c.okCalls {
		return nil, errors.New("listing failed")
	}
	return append([]forge.WorkflowRun(nil), c.runs...), nil
}

// TestWaitForHarnessAgent_SuiteCapOnSettledEmptyMatrix covers the suite cap
// ending a wait whose runs settled with an empty matrix. The wait reports
// the empty-matrix diagnosis unmarked (scenario, so a real deny is not
// retried away, #10472) only when its last poll confirmed the settled state
// with every check the early end makes except the grace period. Otherwise
// the capped timeout stays infrastructure.
func TestWaitForHarnessAgent_SuiteCapOnSettledEmptyMatrix(t *testing.T) {
	t.Parallel()

	// The trigger is 4 minutes before the wait starts, so dispatchTimeout
	// has passed one minute in.
	early := settledWaitStart.Add(-4 * time.Minute)
	settled := incidentRun(300, "2025-12-31T23:56:30Z")
	jobs := map[int][]forge.WorkflowJob{300: incidentJobs()}

	cases := []struct {
		name     string
		client   func() forge.Client
		trigger  time.Time
		scenario bool
	}{
		{
			name: "confirmed during the grace stays scenario",
			client: func() forge.Client {
				c := forge.NewFakeClient()
				c.WorkflowRunsList = map[string][]forge.WorkflowRun{"org/repo/fullsend.yaml": {settled}}
				c.WorkflowRunJobs = jobs
				return c
			},
			trigger:  early,
			scenario: true,
		},
		{
			name: "before dispatchTimeout is infrastructure",
			client: func() forge.Client {
				c := forge.NewFakeClient()
				c.WorkflowRunsList = map[string][]forge.WorkflowRun{"org/repo/fullsend.yaml": {incidentRun(300, "2026-01-01T00:00:30Z")}}
				c.WorkflowRunJobs = jobs
				return c
			},
			trigger: settledWaitStart,
		},
		{
			name: "a run off the page still in progress is infrastructure",
			client: func() forge.Client {
				fake := forge.NewFakeClient()
				fake.WorkflowRunJobs = jobs
				agentRun := forge.WorkflowRun{ID: 299, Status: "in_progress", CreatedAt: "2025-12-31T23:56:10Z"}
				return &hiddenRunClient{FakeClient: fake, page: []forge.WorkflowRun{settled}, all: []forge.WorkflowRun{settled, agentRun}}
			},
			trigger: early,
		},
		{
			name: "a settled state the last poll could not confirm is infrastructure",
			client: func() forge.Client {
				fake := forge.NewFakeClient()
				fake.WorkflowRunJobs = jobs
				return &failingRunsClient{FakeClient: fake, runs: []forge.WorkflowRun{settled}, okCalls: 1}
			},
			trigger: early,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clock := newRecordingClock(settledWaitStart, 30*time.Second)
			d := newSettledTestDriver(tc.client(), clock)
			d.SuiteDeadline = settledWaitStart.Add(suiteDeadlineMargin + 2*time.Minute)
			run, err := d.WaitForHarnessAgent(context.Background(), "org", "repo", "needs-review-bot", tc.trigger)
			require.Error(t, err)
			if tc.scenario {
				require.NotNil(t, run, "the settled run is returned so its logs are saved")
				assert.Equal(t, 300, run.ID)
				assert.Contains(t, err.Error(), `harness agent "needs-review-bot" will not run`)
				assert.Contains(t, err.Error(), "the suite deadline ended the wait before the 2m0s grace")
				assert.Contains(t, err.Error(), "succeeded with an empty matrix")
				assert.False(t, behaviourfail.Is(err), "a confirmed empty matrix stays scenario: %v", err)
				assert.Equal(t, behaviourfail.Scenario, failclass.Classify(err))
				return
			}
			assert.NotContains(t, err.Error(), "will not run")
			assert.True(t, behaviourfail.Is(err), "a capped wait without a confirmed empty matrix is infrastructure: %v", err)
		})
	}
}

// TestWaitForHarnessAgent_EmptyRunOffThePageStillEndsWait: a run the one-page
// listing no longer shows, but that also settled with an empty matrix, does
// not hold the wait open. The early end still fires and counts it.
func TestWaitForHarnessAgent_EmptyRunOffThePageStillEndsWait(t *testing.T) {
	t.Parallel()

	fake := forge.NewFakeClient()
	fake.WorkflowRunJobs = map[int][]forge.WorkflowJob{299: incidentJobs(), 300: incidentJobs()}
	settled := incidentRun(300, "2026-01-01T00:00:30Z")
	older := incidentRun(299, "2026-01-01T00:00:10Z")
	client := &hiddenRunClient{FakeClient: fake, page: []forge.WorkflowRun{settled}, all: []forge.WorkflowRun{settled, older}}

	clock := newRecordingClock(settledWaitStart, time.Minute)
	run, err := newSettledTestDriver(client, clock).WaitForHarnessAgent(context.Background(), "org", "repo", "needs-review-bot", settledWaitStart)
	require.Error(t, err)
	require.NotNil(t, run)
	assert.Equal(t, 300, run.ID, "the newest run is returned")
	assert.Contains(t, err.Error(), "will not run")
	assert.Contains(t, err.Error(), "2 harness run(s) since the trigger completed without dispatching anything")
}

// TestWaitForHarnessAgent_ExcludedOnlyPageStillEndsWait: the one-page
// listing holds only cancelled runs, and the trigger's empty-matrix run has
// been pushed off it. The paginated listing still finds that run, so the
// wait ends early with the diagnosis.
func TestWaitForHarnessAgent_ExcludedOnlyPageStillEndsWait(t *testing.T) {
	t.Parallel()

	fake := forge.NewFakeClient()
	fake.WorkflowRunJobs = map[int][]forge.WorkflowJob{300: incidentJobs()}
	var page []forge.WorkflowRun
	for i := range 10 {
		page = append(page, forge.WorkflowRun{ID: 400 + i, Status: "completed", Conclusion: "cancelled", CreatedAt: "2026-01-01T00:01:00Z"})
	}
	settled := incidentRun(300, "2026-01-01T00:00:30Z")
	client := &hiddenRunClient{FakeClient: fake, page: page, all: append(append([]forge.WorkflowRun(nil), page...), settled)}

	clock := newRecordingClock(settledWaitStart, time.Minute)
	run, err := newSettledTestDriver(client, clock).WaitForHarnessAgent(context.Background(), "org", "repo", "needs-review-bot", settledWaitStart)
	require.Error(t, err)
	require.NotNil(t, run)
	assert.Equal(t, 300, run.ID)
	assert.Contains(t, err.Error(), "will not run")
	assert.Contains(t, err.Error(), "1 harness run(s) since the trigger completed without dispatching anything")
}

// countingSinceClient counts ListWorkflowRunsSince calls.
type countingSinceClient struct {
	*forge.FakeClient
	since atomic.Int64
}

func (c *countingSinceClient) ListWorkflowRunsSince(ctx context.Context, owner, repo, file string, since time.Time) ([]forge.WorkflowRun, error) {
	c.since.Add(1)
	return c.FakeClient.ListWorkflowRunsSince(ctx, owner, repo, file, since)
}

// TestWaitForHarnessAgent_InProgressRunSkipsPaging: while the page shows a
// harness run still going, the full listing would not change the outcome,
// so the wait does not page back to the trigger and spend quota on it.
func TestWaitForHarnessAgent_InProgressRunSkipsPaging(t *testing.T) {
	t.Parallel()

	fake := forge.NewFakeClient()
	fake.WorkflowRunsList = map[string][]forge.WorkflowRun{
		"org/repo/fullsend.yaml": {{ID: 301, Status: "in_progress", CreatedAt: "2026-01-01T00:00:30Z"}},
	}
	client := &countingSinceClient{FakeClient: fake}

	clock := newRecordingClock(settledWaitStart, time.Minute)
	_, err := newSettledTestDriver(client, clock).WaitForHarnessAgent(context.Background(), "org", "repo", "needs-review-bot", settledWaitStart)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "will not run")
	assert.Zero(t, client.since.Load(), "no paginated listing while a run is in progress on the page")
}

// TestWaitForHarnessAgent_RepeatedRunCountedOnce: a paginated listing that
// repeats a run (it moved pages between requests) counts it once.
func TestWaitForHarnessAgent_RepeatedRunCountedOnce(t *testing.T) {
	t.Parallel()

	fake := forge.NewFakeClient()
	fake.WorkflowRunJobs = map[int][]forge.WorkflowJob{299: incidentJobs(), 300: incidentJobs()}
	settled := incidentRun(300, "2026-01-01T00:00:30Z")
	older := incidentRun(299, "2026-01-01T00:00:10Z")
	client := &hiddenRunClient{FakeClient: fake, page: []forge.WorkflowRun{settled}, all: []forge.WorkflowRun{settled, settled, older}}

	clock := newRecordingClock(settledWaitStart, time.Minute)
	run, err := newSettledTestDriver(client, clock).WaitForHarnessAgent(context.Background(), "org", "repo", "needs-review-bot", settledWaitStart)
	require.Error(t, err)
	require.NotNil(t, run)
	assert.Contains(t, err.Error(), "2 harness run(s) since the trigger completed without dispatching anything")
}
