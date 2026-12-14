package githubactions

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/ci"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/failclass"
)

// quotaWaitStart is the first reading of the quota tests' stepping clock,
// so it is the instant every wait in these tests computes its deadline
// from: quotaWaitStart + dispatchWait for the harness waits.
var quotaWaitStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// errPrimaryQuotaExhausted mirrors the error the live GitHub client
// returns at once when an exhausted primary quota resets after the
// request's context deadline (internal/forge/github's request loop).
var errPrimaryQuotaExhausted = &gh.APIError{
	StatusCode: 403,
	Message:    "rate limit: primary quota exhausted, reset in 59m0s is beyond the context deadline on GET /repos/org/repo/actions/workflows/fullsend.yaml/runs [remaining=0/5000 reset=2026-01-01T01:00:00Z resource=core]",
}

// quotaClient wraps FakeClient with a forge.RateLimitReporter and counts
// the run and artifact lookups the waits poll with. Its reading is
// before until exhaustAfter lookups have started, and after from then
// on, the way the live client's reading changes when a response carries
// new headers. With block set, the lookups wait for their context to
// end, the way a cached listing sleeps towards a reset.
type quotaClient struct {
	*forge.FakeClient
	before       forge.RateLimit
	beforeSeen   bool
	after        forge.RateLimit
	exhaustAfter int
	block        bool

	mu    sync.Mutex
	calls int
}

func (c *quotaClient) RateLimit() (forge.RateLimit, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.calls < c.exhaustAfter {
		return c.before, c.beforeSeen
	}
	return c.after, true
}

// lookup counts one call and, in block mode, waits for ctx to end.
func (c *quotaClient) lookup(ctx context.Context) error {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	if c.block {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (c *quotaClient) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func (c *quotaClient) ListRepositoryArtifacts(ctx context.Context, owner, repo string, perPage int) ([]forge.RepositoryArtifact, error) {
	if err := c.lookup(ctx); err != nil {
		return nil, err
	}
	return c.FakeClient.ListRepositoryArtifacts(ctx, owner, repo, perPage)
}

func (c *quotaClient) ListWorkflowRunsSince(ctx context.Context, owner, repo, workflowFile string, since time.Time) ([]forge.WorkflowRun, error) {
	if err := c.lookup(ctx); err != nil {
		return nil, err
	}
	return c.FakeClient.ListWorkflowRunsSince(ctx, owner, repo, workflowFile, since)
}

func (c *quotaClient) ListWorkflowRuns(ctx context.Context, owner, repo, workflowFile string) ([]forge.WorkflowRun, error) {
	if err := c.lookup(ctx); err != nil {
		return nil, err
	}
	return c.FakeClient.ListWorkflowRuns(ctx, owner, repo, workflowFile)
}

func (c *quotaClient) GetWorkflowRun(ctx context.Context, owner, repo string, runID int) (*forge.WorkflowRun, error) {
	if err := c.lookup(ctx); err != nil {
		return nil, err
	}
	return c.FakeClient.GetWorkflowRun(ctx, owner, repo, runID)
}

// newQuotaClient returns a quotaClient whose listings all fail with
// pollErr (none when nil) and whose reading is rl from the first lookup.
func newQuotaClient(pollErr error, rl forge.RateLimit) *quotaClient {
	fake := forge.NewFakeClient()
	if pollErr != nil {
		fake.Errors = map[string]error{
			"ListWorkflowRuns":        pollErr,
			"ListWorkflowRunsSince":   pollErr,
			"ListRepositoryArtifacts": pollErr,
		}
	}
	return &quotaClient{FakeClient: fake, after: rl}
}

// exhaustedCore is a core-quota reading with nothing left that resets at
// reset.
func exhaustedCore(reset time.Time) forge.RateLimit {
	return forge.RateLimit{Limit: 5000, Remaining: 0, Reset: reset, Resource: "core", Observed: quotaWaitStart}
}

// healthyCore is a core-quota reading with quota left.
func healthyCore() forge.RateLimit {
	return forge.RateLimit{Limit: 5000, Remaining: 4000, Reset: quotaWaitStart.Add(time.Hour), Resource: "core", Observed: quotaWaitStart}
}

// newQuotaTestDriver returns a Driver with instant timers, a clock that
// advances one minute per reading from quotaWaitStart, and a count of
// the timer waits, which is the number of wait-loop iterations started.
func newQuotaTestDriver(client forge.Client) (*Driver, *atomic.Int64) {
	var timers atomic.Int64
	return &Driver{
		Client: client,
		afterFunc: func(d time.Duration) <-chan time.Time {
			timers.Add(1)
			return instantAfter(d)
		},
		nowFunc: steppingClock(quotaWaitStart, time.Minute),
	}, &timers
}

// quotaWaits runs each harness wait that ends early on an exhausted quota,
// paired with the timeout text its error keeps.
var quotaWaits = []struct {
	name string
	head string
	wait func(context.Context, *Driver) error
}{
	{
		name: "WaitForHarnessAgent",
		head: `harness agent "triage" did not complete successfully`,
		wait: func(ctx context.Context, d *Driver) error {
			_, err := d.WaitForHarnessAgent(ctx, "org", "repo", "triage", quotaWaitStart)
			return err
		},
	},
	{
		name: "WaitForHarnessAgentRound",
		head: `harness agent "triage" did not complete a new round successfully`,
		wait: func(ctx context.Context, d *Driver) error {
			_, err := d.WaitForHarnessAgentRound(ctx, "org", "repo", "triage", quotaWaitStart, nil)
			return err
		},
	},
	{
		name: "WaitForFailedHarnessAgent",
		head: `harness agent "triage" did not complete with a failure`,
		wait: func(ctx context.Context, d *Driver) error {
			_, err := d.WaitForFailedHarnessAgent(ctx, "org", "repo", "triage", quotaWaitStart)
			return err
		},
	},
	{
		name: "WaitForHarnessEmptyMatrix",
		head: "harness dispatch did not settle with an empty matrix",
		wait: func(ctx context.Context, d *Driver) error {
			_, err := d.WaitForHarnessEmptyMatrix(ctx, "org", "repo", quotaWaitStart)
			return err
		},
	},
}

// assertQuotaError checks the shape every quota-exhausted error shares:
// infrastructure-marked, containing the wait's usual text, and naming the
// org, the reset and the deadline.
func assertQuotaError(t *testing.T, err error, head, reset, deadline string) {
	t.Helper()
	require.Error(t, err)
	assert.True(t, behaviourfail.Is(err), "the error must carry the infrastructure mark")
	assert.Equal(t, behaviourfail.Infrastructure, failclass.Classify(err))
	assert.Contains(t, err.Error(), "infrastructure failure (github core quota exhausted): "+head+
		`; github core quota for org "org" is exhausted until `+reset+", after the wait deadline "+deadline)
}

// TestHarnessWaits_QuotaExhaustedAfterPollEndsWait pins #10310: a poll
// that fails on an exhausted core quota whose reset is after the wait's
// deadline ends the wait at once, wrapping the poll's rate-limit error,
// instead of polling the exhausted quota until the wait's own deadline.
func TestHarnessWaits_QuotaExhaustedAfterPollEndsWait(t *testing.T) {
	t.Parallel()

	for _, w := range quotaWaits {
		t.Run(w.name, func(t *testing.T) {
			t.Parallel()

			client := newQuotaClient(errPrimaryQuotaExhausted, exhaustedCore(quotaWaitStart.Add(time.Hour)))
			client.before, client.beforeSeen, client.exhaustAfter = healthyCore(), true, 1
			d, timers := newQuotaTestDriver(client)
			err := w.wait(context.Background(), d)

			assertQuotaError(t, err, w.head, "2026-01-01T01:00:00Z", "2026-01-01T00:20:00Z")
			assert.Equal(t, int64(1), timers.Load(), "the wait must end within its first poll")
			assert.ErrorIs(t, err, errPrimaryQuotaExhausted, "the poll error stays reachable")
			assert.Contains(t, err.Error(), "github rate limit: remaining=0/5000 reset=2026-01-01T01:00:00Z resource=core")
		})
	}
}

// TestHarnessWaits_QuotaExhaustedBeforePollEndsWait: a reading that
// already shows the quota exhausted past the deadline ends the wait
// before its first poll is made.
func TestHarnessWaits_QuotaExhaustedBeforePollEndsWait(t *testing.T) {
	t.Parallel()

	for _, w := range quotaWaits {
		t.Run(w.name, func(t *testing.T) {
			t.Parallel()

			client := newQuotaClient(nil, exhaustedCore(quotaWaitStart.Add(time.Hour)))
			d, _ := newQuotaTestDriver(client)
			err := w.wait(context.Background(), d)

			assertQuotaError(t, err, w.head, "2026-01-01T01:00:00Z", "2026-01-01T00:20:00Z")
			assert.Zero(t, client.callCount(), "no poll may be made")
			var apiErr *gh.APIError
			assert.False(t, errors.As(err, &apiErr), "there is no poll error to wrap")
		})
	}
}

// TestHarnessWaits_QuotaExhaustedAfterCutShortPollEndsWait: a poll cut
// short by its deadline records no rate-limit error (a cached listing
// sleeps towards the reset instead of failing), so the reading taken
// after the poll is what ends the wait.
func TestHarnessWaits_QuotaExhaustedAfterCutShortPollEndsWait(t *testing.T) {
	t.Parallel()

	for _, w := range quotaWaits {
		t.Run(w.name, func(t *testing.T) {
			t.Parallel()

			client := newQuotaClient(nil, exhaustedCore(quotaWaitStart.Add(time.Hour)))
			client.before, client.beforeSeen, client.exhaustAfter = healthyCore(), true, 1
			client.block = true
			d, timers := newQuotaTestDriver(client)
			// The step's deadline stands in for the poll's: the stepping
			// clock gives every poll minutes of real budget.
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			err := w.wait(ctx, d)

			assertQuotaError(t, err, w.head, "2026-01-01T01:00:00Z", "2026-01-01T00:20:00Z")
			assert.Equal(t, int64(1), timers.Load(), "the wait must end after its first poll")
			assert.GreaterOrEqual(t, client.callCount(), 1)
			var apiErr *gh.APIError
			assert.False(t, errors.As(err, &apiErr), "a cut-short poll has no rate-limit error to wrap")
		})
	}
}

// TestHarnessWaits_QuotaKeepsWaiting covers the cases that keep today's
// behaviour: the wait polls until its deadline and fails with its usual,
// unmarked timeout error.
func TestHarnessWaits_QuotaKeepsWaiting(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		pollErr error
		rl      forge.RateLimit
	}{
		{
			// The live client waits out a reset that falls inside the
			// poll's deadline, so the wait must not give up on it.
			name:    "reset before the deadline",
			pollErr: errPrimaryQuotaExhausted,
			rl:      exhaustedCore(quotaWaitStart.Add(10 * time.Minute)),
		},
		{
			name:    "non-rate-limit poll error with quota left",
			pollErr: errors.New("connection reset by peer"),
			rl:      healthyCore(),
		},
		{
			// A secondary limit fires with quota left; the client
			// retries it.
			name: "secondary rate limit with quota left",
			pollErr: &gh.APIError{
				StatusCode: 403,
				Message:    "rate limit: You have exceeded a secondary rate limit",
			},
			rl: forge.RateLimit{Limit: 5000, Remaining: 1234, Reset: quotaWaitStart.Add(time.Hour), Resource: "core"},
		},
		{
			// Another resource's exhaustion says nothing about the
			// core quota the listings spend.
			name:    "exhausted non-core resource",
			pollErr: errPrimaryQuotaExhausted,
			rl:      forge.RateLimit{Limit: 5000, Remaining: 0, Reset: quotaWaitStart.Add(time.Hour), Resource: "graphql"},
		},
	}
	for _, tc := range cases {
		for _, w := range quotaWaits {
			t.Run(tc.name+"/"+w.name, func(t *testing.T) {
				t.Parallel()

				client := newQuotaClient(tc.pollErr, tc.rl)
				d, timers := newQuotaTestDriver(client)
				err := w.wait(context.Background(), d)
				require.Error(t, err)

				assert.Greater(t, timers.Load(), int64(1), "the wait must keep polling")
				assert.False(t, behaviourfail.Is(err), "a timeout must not carry the infrastructure mark")
				assert.Contains(t, err.Error(), w.head)
				assert.NotContains(t, err.Error(), "is exhausted until")
			})
		}
	}
}

// TestHarnessWait_QuotaNonReportingClientKeepsWaiting: a client that does
// not report its rate-limit state gives no reset time to compare, so the
// wait keeps today's behaviour even on a rate-limit error.
func TestHarnessWait_QuotaNonReportingClientKeepsWaiting(t *testing.T) {
	t.Parallel()

	client := forge.NewFakeClient()
	client.Errors = map[string]error{
		"ListWorkflowRuns":        errPrimaryQuotaExhausted,
		"ListRepositoryArtifacts": errPrimaryQuotaExhausted,
	}
	_, err := newTimeoutTestDriver(client).WaitForHarnessAgent(context.Background(), "org", "repo", "triage", quotaWaitStart)
	require.Error(t, err)
	assert.False(t, behaviourfail.Is(err))
	assert.Contains(t, err.Error(), `harness agent "triage" did not complete successfully; run listing failed: `)
}

// TestHarnessWait_QuotaNoReadingYetPollsFirst: before the client has seen
// any rate-limit headers there is nothing to compare, so the wait makes
// its first poll, and the reading that poll leaves ends the wait.
func TestHarnessWait_QuotaNoReadingYetPollsFirst(t *testing.T) {
	t.Parallel()

	client := newQuotaClient(errPrimaryQuotaExhausted, exhaustedCore(quotaWaitStart.Add(time.Hour)))
	client.exhaustAfter = 1 // unseen until the first lookup
	d, _ := newQuotaTestDriver(client)
	_, err := d.WaitForHarnessAgent(context.Background(), "org", "repo", "triage", quotaWaitStart)
	require.Error(t, err)
	assert.True(t, behaviourfail.Is(err))
	assert.GreaterOrEqual(t, client.callCount(), 1, "the first poll must be made")
}

// TestWaitForWorkflow_QuotaExhausted covers WaitForWorkflow's two phases:
// an exhausted core quota past the phase's deadline ends it at once with a
// marked error that keeps the usual timeout text, read before a poll or
// after one that failed.
func TestWaitForWorkflow_QuotaExhausted(t *testing.T) {
	t.Parallel()

	inProgress := &forge.WorkflowRun{ID: 7, Status: "in_progress", Event: "issues", CreatedAt: "2026-01-02T00:00:00Z"}
	cases := []struct {
		name         string
		exhaustAfter int
		errors       map[string]error
		runs         bool
		head         string
		deadline     string
		calls        int
		wrapsPollErr bool
	}{
		{
			name:     "dispatch, before the first poll",
			head:     "workflow fullsend.yaml (issues) was not dispatched",
			deadline: "2026-01-01T00:05:00Z",
		},
		{
			name:         "dispatch, after a failed poll",
			exhaustAfter: 1,
			errors:       map[string]error{"ListWorkflowRuns": errPrimaryQuotaExhausted},
			head:         "workflow fullsend.yaml (issues) was not dispatched",
			deadline:     "2026-01-01T00:05:00Z",
			calls:        1,
			wrapsPollErr: true,
		},
		{
			name:         "completion, before the first poll",
			exhaustAfter: 1,
			runs:         true,
			head:         "workflow fullsend.yaml run 7 did not complete within deadline",
			// Clock readings: deadline (0m), dispatch poll (1m),
			// completion deadline (2m).
			deadline: "2026-01-01T00:22:00Z",
			calls:    1,
		},
		{
			name:         "completion, after a failed poll",
			exhaustAfter: 2,
			runs:         true,
			errors:       map[string]error{"GetWorkflowRun": errPrimaryQuotaExhausted},
			head:         "workflow fullsend.yaml run 7 did not complete within deadline",
			deadline:     "2026-01-01T00:22:00Z",
			calls:        2,
			wrapsPollErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client := newQuotaClient(nil, exhaustedCore(quotaWaitStart.Add(time.Hour)))
			client.before, client.beforeSeen, client.exhaustAfter = healthyCore(), true, tc.exhaustAfter
			client.Errors = tc.errors
			if tc.runs {
				client.WorkflowRuns = map[string]*forge.WorkflowRun{"org/repo/fullsend.yaml": inProgress}
			}
			d, _ := newQuotaTestDriver(client)
			_, err := d.WaitForWorkflow(context.Background(), "org", "repo", "fullsend.yaml", quotaWaitStart, "issues")

			assertQuotaError(t, err, tc.head, "2026-01-01T01:00:00Z", tc.deadline)
			assert.Equal(t, tc.calls, client.callCount())
			assert.NotErrorIs(t, err, ci.ErrWorkflowNotDispatched, "a dispatch retry would meet the same quota")
			if tc.wrapsPollErr {
				assert.ErrorIs(t, err, errPrimaryQuotaExhausted)
			}
		})
	}
}

// TestWaitForWorkflow_QuotaResetBeforeDeadlineKeepsWaiting: a reset the
// phase's deadline covers is waited out, and the phase ends with its
// usual, unmarked timeout error.
func TestWaitForWorkflow_QuotaResetBeforeDeadlineKeepsWaiting(t *testing.T) {
	t.Parallel()

	t.Run("dispatch", func(t *testing.T) {
		t.Parallel()

		client := newQuotaClient(errPrimaryQuotaExhausted, exhaustedCore(quotaWaitStart.Add(2*time.Minute)))
		d, timers := newQuotaTestDriver(client)
		_, err := d.WaitForWorkflow(context.Background(), "org", "repo", "fullsend.yaml", quotaWaitStart, "issues")
		require.Error(t, err)
		assert.False(t, behaviourfail.Is(err))
		assert.ErrorIs(t, err, ci.ErrWorkflowNotDispatched)
		assert.Greater(t, timers.Load(), int64(1), "the wait must keep polling")
	})
	t.Run("completion", func(t *testing.T) {
		t.Parallel()

		// Exhausted only once dispatched, so the dispatch phase (deadline
		// +5m) does not end on it; the completion deadline is +22m.
		client := newQuotaClient(nil, exhaustedCore(quotaWaitStart.Add(10*time.Minute)))
		client.before, client.beforeSeen, client.exhaustAfter = healthyCore(), true, 1
		client.Errors = map[string]error{"GetWorkflowRun": errPrimaryQuotaExhausted}
		client.WorkflowRuns = map[string]*forge.WorkflowRun{
			"org/repo/fullsend.yaml": {ID: 7, Status: "in_progress", Event: "issues", CreatedAt: "2026-01-02T00:00:00Z"},
		}
		d, _ := newQuotaTestDriver(client)
		_, err := d.WaitForWorkflow(context.Background(), "org", "repo", "fullsend.yaml", quotaWaitStart, "issues")
		require.Error(t, err)
		assert.False(t, behaviourfail.Is(err))
		assert.Equal(t, "workflow fullsend.yaml run 7 did not complete within deadline", err.Error())
		assert.Greater(t, client.callCount(), 2, "the completion wait must keep polling")
	})
}

// TestWaitForWorkflow_CompletionBoundsEachPoll: each completion poll runs
// under a deadline no later than the phase's, so a slow lookup cannot
// stretch the wait.
func TestWaitForWorkflow_CompletionBoundsEachPoll(t *testing.T) {
	t.Parallel()

	client := &pollDeadlineClient{FakeClient: forge.NewFakeClient()}
	client.WorkflowRuns = map[string]*forge.WorkflowRun{
		"org/repo/fullsend.yaml": {ID: 7, Status: "in_progress", Event: "issues", CreatedAt: "2026-01-02T00:00:00Z"},
	}
	d := &Driver{Client: client, afterFunc: instantAfter, nowFunc: steppingClock(quotaWaitStart, time.Minute)}
	start := time.Now()
	_, err := d.WaitForWorkflow(context.Background(), "org", "repo", "fullsend.yaml", quotaWaitStart, "issues")
	require.EqualError(t, err, "workflow fullsend.yaml run 7 did not complete within deadline")

	client.mu.Lock()
	defer client.mu.Unlock()
	require.Greater(t, client.calls, 2, "both phases must poll")
	assert.Zero(t, client.unbounded, "every poll must run under a deadline")
	for _, dl := range client.deadlines {
		assert.True(t, dl.Before(start.Add(dispatchWait)), "every poll must be bounded by the phase's budget")
	}
}

// rerunClient lists first on its first listing and later on every
// listing after it, and looks runs up by ID in runs.
type rerunClient struct {
	*forge.FakeClient
	first, later []forge.WorkflowRun
	runs         map[int]forge.WorkflowRun

	mu       sync.Mutex
	listings int
}

func (c *rerunClient) ListWorkflowRuns(context.Context, string, string, string) ([]forge.WorkflowRun, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.listings++
	if c.listings == 1 {
		return c.first, nil
	}
	return c.later, nil
}

func (c *rerunClient) GetWorkflowRun(_ context.Context, _, _ string, runID int) (*forge.WorkflowRun, error) {
	run := c.runs[runID]
	return &run, nil
}

// TestWaitForWorkflow_CompletedWithoutSuccess covers the bounded
// completion poll's handling of a run that did not succeed: a newer
// successful run replaces it, and without one the wait fails on it.
func TestWaitForWorkflow_CompletedWithoutSuccess(t *testing.T) {
	t.Parallel()

	const created = "2026-01-02T00:00:00Z"
	running := forge.WorkflowRun{ID: 7, Status: "in_progress", Event: "issues", CreatedAt: created}
	failed := forge.WorkflowRun{ID: 7, Status: "completed", Conclusion: "failure", Event: "issues", CreatedAt: created}
	rerun := forge.WorkflowRun{ID: 8, Status: "completed", Conclusion: "success", Event: "issues", CreatedAt: created}
	runs := map[int]forge.WorkflowRun{7: failed, 8: rerun}

	cases := []struct {
		name    string
		first   []forge.WorkflowRun
		later   []forge.WorkflowRun
		wantID  int
		wantErr string
	}{
		{name: "newer successful run replaces it", first: []forge.WorkflowRun{running}, later: []forge.WorkflowRun{failed, rerun}, wantID: 8},
		{name: "no replacement", first: []forge.WorkflowRun{running}, later: []forge.WorkflowRun{failed}, wantID: 7,
			wantErr: `workflow fullsend.yaml run 7 concluded with "failure"`},
		{name: "concluded during dispatch", first: []forge.WorkflowRun{failed},
			wantErr: `workflow fullsend.yaml run 7 concluded with "failure" during dispatch`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client := &rerunClient{FakeClient: forge.NewFakeClient(), first: tc.first, later: tc.later, runs: runs}
			d, _ := newQuotaTestDriver(client)
			run, err := d.WaitForWorkflow(context.Background(), "org", "repo", "fullsend.yaml", quotaWaitStart, "issues")
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			if tc.wantID != 0 {
				require.NotNil(t, run)
				assert.Equal(t, tc.wantID, run.ID)
			}
		})
	}
}

// pollDeadlineClient records the context deadline of every run
// lookup and listing.
type pollDeadlineClient struct {
	*forge.FakeClient
	mu        sync.Mutex
	calls     int
	unbounded int
	deadlines []time.Time
}

func (c *pollDeadlineClient) note(ctx context.Context) {
	dl, ok := ctx.Deadline()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if !ok {
		c.unbounded++
		return
	}
	c.deadlines = append(c.deadlines, dl)
}

func (c *pollDeadlineClient) ListWorkflowRuns(ctx context.Context, owner, repo, workflowFile string) ([]forge.WorkflowRun, error) {
	c.note(ctx)
	return c.FakeClient.ListWorkflowRuns(ctx, owner, repo, workflowFile)
}

func (c *pollDeadlineClient) GetWorkflowRun(ctx context.Context, owner, repo string, runID int) (*forge.WorkflowRun, error) {
	c.note(ctx)
	return c.FakeClient.GetWorkflowRun(ctx, owner, repo, runID)
}

// TestWaitForRunCompleted_Quota covers the artifact download's run wait:
// an exhausted core quota past its deadline ends it at once, and a reset
// before the deadline is waited out.
func TestWaitForRunCompleted_Quota(t *testing.T) {
	t.Parallel()

	const head = "workflow run 42 did not complete before the artifact wait deadline"
	deadline := quotaWaitStart.Add(artifactRunWait)

	t.Run("before the first poll", func(t *testing.T) {
		t.Parallel()

		client := newQuotaClient(nil, exhaustedCore(quotaWaitStart.Add(time.Hour)))
		d, _ := newQuotaTestDriver(client)
		err := d.waitForRunCompleted(context.Background(), "org", "repo", 42, deadline)
		assertQuotaError(t, err, head, "2026-01-01T01:00:00Z", "2026-01-01T00:05:00Z")
		assert.Zero(t, client.callCount())
	})
	t.Run("after a failed poll", func(t *testing.T) {
		t.Parallel()

		client := newQuotaClient(nil, exhaustedCore(quotaWaitStart.Add(time.Hour)))
		client.before, client.beforeSeen, client.exhaustAfter = healthyCore(), true, 1
		client.Errors = map[string]error{"GetWorkflowRun": errPrimaryQuotaExhausted}
		d, _ := newQuotaTestDriver(client)
		err := d.waitForRunCompleted(context.Background(), "org", "repo", 42, deadline)
		assertQuotaError(t, err, head, "2026-01-01T01:00:00Z", "2026-01-01T00:05:00Z")
		assert.ErrorIs(t, err, errPrimaryQuotaExhausted)
		assert.Equal(t, 1, client.callCount())
	})
	t.Run("reset before the deadline", func(t *testing.T) {
		t.Parallel()

		client := newQuotaClient(nil, exhaustedCore(quotaWaitStart.Add(2*time.Minute)))
		client.Errors = map[string]error{"GetWorkflowRun": errPrimaryQuotaExhausted}
		d, _ := newQuotaTestDriver(client)
		err := d.waitForRunCompleted(context.Background(), "org", "repo", 42, deadline)
		require.Error(t, err)
		assert.False(t, behaviourfail.Is(err))
		assert.ErrorIs(t, err, errPrimaryQuotaExhausted, "the last lookup error is kept")
		assert.Contains(t, err.Error(), head+": ")
		assert.Greater(t, client.callCount(), 1)
	})
}

// TestWaitForRunCompleted_CutShortLookupIsNotTheLastError: a lookup cut
// short by the deadline is the driver's doing, so the timeout reports the
// last real outcome instead of a context error.
func TestWaitForRunCompleted_CutShortLookupIsNotTheLastError(t *testing.T) {
	t.Parallel()

	client := newQuotaClient(nil, healthyCore())
	client.block = true
	d := &Driver{Client: client, afterFunc: instantAfter}
	err := d.waitForRunCompleted(context.Background(), "org", "repo", 42, time.Now().Add(50*time.Millisecond))
	require.EqualError(t, err, `workflow run 42 did not complete before the artifact wait deadline (last status "")`)
	assert.Equal(t, 1, client.callCount())
}

// TestTakeRateLimited pins that a rate-limit failure is reported for the
// poll that recorded it only, and that other failures are not reported.
func TestTakeRateLimited(t *testing.T) {
	t.Parallel()

	var a, b pollErrors
	ctx := context.Background()
	a.record(ctx, errors.New("boom"))
	assert.NoError(t, takeRateLimited(&a, &b), "a non-rate-limit failure is not reported")

	b.record(ctx, errPrimaryQuotaExhausted)
	a.record(ctx, errPrimaryQuotaExhausted)
	assert.Same(t, errPrimaryQuotaExhausted, takeRateLimited(&a, &b))
	assert.NoError(t, takeRateLimited(&a, &b), "the failure is cleared once taken")
	assert.Equal(t, errPrimaryQuotaExhausted, a.last, "the failure stays recorded for the timeout tail")
}

// TestQuotaExhaustedError_CancelledContextIsNotInfrastructure checks that a
// wait whose context has ended returns no quota error, so the wait reports
// the cancellation (scenario) rather than an infrastructure failure.
func TestQuotaExhaustedError_CancelledContextIsNotInfrastructure(t *testing.T) {
	deadline := quotaWaitStart.Add(dispatchWait)
	d := &Driver{Client: newQuotaClient(nil, exhaustedCore(deadline.Add(time.Hour)))}
	d.Client.(*quotaClient).exhaustAfter = 0

	live := d.quotaExhaustedError(context.Background(), "head", "org", deadline, nil)
	require.Error(t, live)
	assert.True(t, behaviourfail.Is(live))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.NoError(t, d.quotaExhaustedError(ctx, "head", "org", deadline, nil))
}
