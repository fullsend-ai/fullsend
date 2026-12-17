package githubactions

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/ci"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/failclass"
)

// capWaitStart is the trigger time and first clock reading of the
// suite-deadline tests.
var capWaitStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// capSuiteDeadline leaves less room than every wait's own budget once
// suiteDeadlineMargin is taken off, so every wait is capped.
var capSuiteDeadline = capWaitStart.Add(suiteDeadlineMargin + 2*time.Minute)

func TestNewWithSuiteDeadline(t *testing.T) {
	t.Parallel()

	client := forge.NewFakeClient()
	d, ok := NewWithSuiteDeadline(client, "tok", capSuiteDeadline).(*Driver)
	require.True(t, ok)
	assert.Equal(t, capSuiteDeadline, d.SuiteDeadline)
	assert.Same(t, client, d.Client)
	assert.Equal(t, "tok", d.Token)
	assert.NotNil(t, d.afterFunc, "the real timer is set, as in New")
	assert.NotNil(t, d.nowFunc, "the real clock is set, as in New")
}

func TestDeadlineFor(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		suite      time.Time
		wantAt     time.Time
		wantCapped bool
	}{
		{name: "no suite deadline", wantAt: capWaitStart.Add(dispatchWait)},
		{name: "suite deadline far off", suite: capWaitStart.Add(time.Hour), wantAt: capWaitStart.Add(dispatchWait)},
		{name: "suite deadline near", suite: capSuiteDeadline, wantAt: capWaitStart.Add(2 * time.Minute), wantCapped: true},
		{name: "suite deadline already inside the margin", suite: capWaitStart.Add(time.Minute), wantAt: capWaitStart.Add(time.Minute - suiteDeadlineMargin), wantCapped: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := &Driver{nowFunc: func() time.Time { return capWaitStart }, SuiteDeadline: tc.suite}
			wd := d.deadlineFor(dispatchWait)
			assert.Equal(t, tc.wantAt, wd.at)
			assert.Equal(t, tc.wantCapped, wd.capped)
			wantBudget := dispatchWait
			if tc.wantCapped {
				wantBudget = max(tc.wantAt.Sub(capWaitStart), 0)
			}
			assert.Equal(t, wantBudget, wd.budget, "timeout messages report the budget the wait actually had")
		})
	}
}

func TestWaitDeadlineTimeout(t *testing.T) {
	t.Parallel()

	base := errors.New("wait timed out")
	assert.Same(t, base, waitDeadline{}.timeout(base), "an uncapped timeout is returned unchanged")
	assert.NoError(t, waitDeadline{capped: true}.timeout(nil), "marking never invents a failure")

	err := waitDeadline{at: capWaitStart, capped: true, suite: capWaitStart.Add(suiteDeadlineMargin)}.timeout(base)
	assert.True(t, behaviourfail.Is(err))
	assert.ErrorIs(t, err, base)
	assert.Equal(t, "infrastructure failure (wait cut short by the suite deadline): wait timed out; the wait was cut short at 2026-01-01T00:00:00Z, 5m0s before the go test deadline 2026-01-01T00:05:00Z", err.Error())
}

// stuckClient never lets a wait finish: the harness run, the triage run and
// the artifact's run stay in progress, and no completed run exists.
func stuckClient() *forge.FakeClient {
	client := forge.NewFakeClient()
	stuck := forge.WorkflowRun{ID: 7, Status: "in_progress", Event: "issues", CreatedAt: "2026-01-01T00:00:05Z"}
	client.WorkflowRunsList = map[string][]forge.WorkflowRun{
		"org/repo/fullsend.yaml": {stuck},
		"org/repo/triage.yml":    {stuck},
	}
	client.WorkflowRuns = map[string]*forge.WorkflowRun{"org/repo/fullsend.yaml": &stuck}
	client.WorkflowRunJobs = map[int][]forge.WorkflowJob{
		7: {
			{ID: 1, Name: "dispatch / Route", Status: "completed", Conclusion: "success"},
			{ID: 2, Name: "dispatch / Harness run (triage)", Status: "in_progress"},
		},
	}
	client.RepositoryArtifacts = map[string][]forge.RepositoryArtifact{
		"org/repo": {{ID: 70, Name: "fullsend-other", CreatedAt: "2026-01-01T00:00:30Z", WorkflowRunID: 7}},
	}
	return client
}

// cappedWaits is every workflow-run wait the driver caps, run against
// stuckClient.
var cappedWaits = []struct {
	name string
	wait func(context.Context, *Driver) error
}{
	{"WaitForHarnessAgent", func(ctx context.Context, d *Driver) error {
		_, err := d.WaitForHarnessAgent(ctx, "org", "repo", "triage", capWaitStart)
		return err
	}},
	{"WaitForHarnessAgentRound", func(ctx context.Context, d *Driver) error {
		_, err := d.WaitForHarnessAgentRound(ctx, "org", "repo", "triage", capWaitStart, nil)
		return err
	}},
	{"WaitForFailedHarnessAgent", func(ctx context.Context, d *Driver) error {
		_, err := d.WaitForFailedHarnessAgent(ctx, "org", "repo", "triage", capWaitStart)
		return err
	}},
	{"WaitForHarnessEmptyMatrix", func(ctx context.Context, d *Driver) error {
		_, err := d.WaitForHarnessEmptyMatrix(ctx, "org", "repo", capWaitStart)
		return err
	}},
	{"CountHarnessDispatches", func(ctx context.Context, d *Driver) error {
		_, err := d.CountHarnessDispatches(ctx, "org", "repo", "triage", capWaitStart)
		return err
	}},
	{"WaitForWorkflow completion", func(ctx context.Context, d *Driver) error {
		_, err := d.WaitForWorkflow(ctx, "org", "repo", "triage.yml", capWaitStart, "issues")
		return err
	}},
	{"WaitForWorkflow dispatch", func(ctx context.Context, d *Driver) error {
		_, err := d.WaitForWorkflow(ctx, "org", "repo", "review.yml", capWaitStart, "issues")
		return err
	}},
	{"FindCompletedWorkflowRun", func(ctx context.Context, d *Driver) error {
		_, err := d.FindCompletedWorkflowRun(ctx, "org", "repo", "review.yml", capWaitStart)
		return err
	}},
	{"DownloadNamedArtifactAfter", func(ctx context.Context, d *Driver) error {
		return d.DownloadNamedArtifactAfter(ctx, "org", "repo", "fullsend-missing", capWaitStart, "")
	}},
	{"DownloadAgentArtifactsAfter run wait", func(ctx context.Context, d *Driver) error {
		return d.DownloadAgentArtifactsAfter(ctx, "org", "repo", "other", capWaitStart, "")
	}},
}

// TestWaits_SuiteDeadlineCapEndsWaitAsInfrastructure pins #10485 ask 3: a
// wait that would outlast the go test deadline ends, before that
// deadline, with an infrastructure-marked error the suite can retry.
func TestWaits_SuiteDeadlineCapEndsWaitAsInfrastructure(t *testing.T) {
	t.Parallel()

	for _, tc := range cappedWaits {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clock := newRecordingClock(capWaitStart, time.Minute)
			d := &Driver{Client: stuckClient(), afterFunc: instantAfter, nowFunc: clock.now, SuiteDeadline: capSuiteDeadline}

			err := tc.wait(context.Background(), d)
			require.Error(t, err)
			assert.True(t, behaviourfail.Is(err), "a wait the cap ends must be marked infrastructure: %v", err)
			assert.Equal(t, behaviourfail.Infrastructure, failclass.Classify(err))
			assert.Contains(t, err.Error(), "infrastructure failure (wait cut short by the suite deadline): ")
			assert.Contains(t, err.Error(), "before the go test deadline 2026-01-01T00:07:00Z")
			assert.True(t, clock.lastReading().Before(capSuiteDeadline), "the wait must end before the suite deadline, ended at %s", clock.lastReading())
			assert.NotErrorIs(t, err, ci.ErrWorkflowNotDispatched, "retrying a capped wait would only meet the cap again")
		})
	}
}

// TestWaits_OwnDeadlineTimeoutStaysUnmarked checks that a wait ended by
// its own budget, with no suite deadline or one far off, keeps today's
// unmarked timeout.
func TestWaits_OwnDeadlineTimeoutStaysUnmarked(t *testing.T) {
	t.Parallel()

	for _, suite := range []time.Time{{}, capWaitStart.Add(2 * time.Hour)} {
		for _, tc := range cappedWaits {
			t.Run(tc.name+"/"+suite.String(), func(t *testing.T) {
				t.Parallel()
				d := &Driver{Client: stuckClient(), afterFunc: instantAfter, nowFunc: steppingClock(capWaitStart, time.Minute), SuiteDeadline: suite}

				err := tc.wait(context.Background(), d)
				require.Error(t, err)
				assert.False(t, behaviourfail.Is(err), "a wait its own budget ended stays unmarked: %v", err)
				assert.NotContains(t, err.Error(), "cut short by the suite deadline")
			})
		}
	}
}

// TestWaitForWorkflow_DispatchUncappedStillNotDispatched checks the
// dispatch phase's uncapped timeout still wraps ErrWorkflowNotDispatched,
// so steps keep their clock-skew retry.
func TestWaitForWorkflow_DispatchUncappedStillNotDispatched(t *testing.T) {
	t.Parallel()

	d := &Driver{Client: stuckClient(), afterFunc: instantAfter, nowFunc: steppingClock(capWaitStart, time.Minute)}
	_, err := d.WaitForWorkflow(context.Background(), "org", "repo", "review.yml", capWaitStart, "issues")
	require.ErrorIs(t, err, ci.ErrWorkflowNotDispatched)
}

// stalledListingClient's listings block until their context ends, like a slow
// call or a client sleeping on a rate-limit retry.
type stalledListingClient struct{ *forge.FakeClient }

func (stalledListingClient) ListWorkflowRuns(ctx context.Context, _, _, _ string) ([]forge.WorkflowRun, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (stalledListingClient) ListWorkflowRunsSince(ctx context.Context, _, _, _ string, _ time.Time) ([]forge.WorkflowRun, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (stalledListingClient) ListRecentWorkflowRuns(ctx context.Context, _, _ string, _ int) ([]forge.WorkflowRun, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (stalledListingClient) ListRepositoryArtifacts(ctx context.Context, _, _ string, _ int) ([]forge.RepositoryArtifact, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestWaits_SuiteCapBoundsAPICalls: the cap reaches the API calls of the
// waits that poll without a per-poll bound of their own, so a call that
// never returns ends at the cap, marked infrastructure, instead of running
// into the go test deadline.
func TestWaits_SuiteCapBoundsAPICalls(t *testing.T) {
	t.Parallel()

	waits := []struct {
		name string
		wait func(context.Context, *Driver) error
	}{
		{"FindCompletedWorkflowRun", func(ctx context.Context, d *Driver) error {
			_, err := d.FindCompletedWorkflowRun(ctx, "org", "repo", "review.yml", capWaitStart)
			return err
		}},
		{"DownloadNamedArtifactAfter", func(ctx context.Context, d *Driver) error {
			return d.DownloadNamedArtifactAfter(ctx, "org", "repo", "fullsend-missing", capWaitStart, "")
		}},
		{"CountHarnessDispatches", func(ctx context.Context, d *Driver) error {
			_, err := d.CountHarnessDispatches(ctx, "org", "repo", "triage", capWaitStart)
			return err
		}},
	}
	for _, tc := range waits {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// A fixed clock: only the real-time bound on the call can end
			// the wait, 100ms after it starts.
			d := &Driver{
				Client:        stalledListingClient{forge.NewFakeClient()},
				afterFunc:     instantAfter,
				nowFunc:       func() time.Time { return capWaitStart },
				SuiteDeadline: capWaitStart.Add(suiteDeadlineMargin + 100*time.Millisecond),
			}
			done := make(chan error, 1)
			go func() { done <- tc.wait(context.Background(), d) }()
			select {
			case err := <-done:
				require.Error(t, err)
				assert.True(t, behaviourfail.Is(err), "a call the cap ends is infrastructure: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("the cap did not reach the blocked API call")
			}
		})
	}
}

// stalledDownloadClient lists a matching repository artifact at once, then
// blocks on the run's artifact listing until its context ends.
type stalledDownloadClient struct{ *forge.FakeClient }

func (stalledDownloadClient) ListWorkflowRunArtifacts(ctx context.Context, _, _ string, _ int) ([]forge.WorkflowArtifact, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestDownloadNamedArtifactAfter_SuiteCapBoundsDownload: an artifact found
// just before the cap, whose download then stalls, still ends at the cap,
// marked infrastructure.
func TestDownloadNamedArtifactAfter_SuiteCapBoundsDownload(t *testing.T) {
	t.Parallel()

	fake := forge.NewFakeClient()
	fake.RepositoryArtifacts = map[string][]forge.RepositoryArtifact{
		"org/repo": {{ID: 70, Name: "fullsend-review", CreatedAt: "2026-01-01T00:00:30Z", WorkflowRunID: 7}},
	}
	d := &Driver{
		Client:        stalledDownloadClient{fake},
		afterFunc:     instantAfter,
		nowFunc:       func() time.Time { return capWaitStart },
		SuiteDeadline: capWaitStart.Add(suiteDeadlineMargin + 100*time.Millisecond),
	}
	done := make(chan error, 1)
	go func() {
		done <- d.DownloadNamedArtifactAfter(context.Background(), "org", "repo", "fullsend-review", capWaitStart, t.TempDir())
	}()
	select {
	case err := <-done:
		require.Error(t, err)
		assert.True(t, behaviourfail.Is(err), "a download the cap ends is infrastructure: %v", err)
		assert.Contains(t, err.Error(), "download from run 7 did not finish")
	case <-time.After(10 * time.Second):
		t.Fatal("the cap did not reach the stalled download")
	}
}

// jumpingDownloadClient lists a matching repository artifact, then blocks
// on the run's artifact listing. listed is set once the artifact was
// listed, so the test clock can move on to just before the suite cap.
type jumpingDownloadClient struct {
	*forge.FakeClient
	listed atomic.Bool
}

func (c *jumpingDownloadClient) ListRepositoryArtifacts(ctx context.Context, owner, repo string, perPage int) ([]forge.RepositoryArtifact, error) {
	arts, err := c.FakeClient.ListRepositoryArtifacts(ctx, owner, repo, perPage)
	c.listed.Store(true)
	return arts, err
}

func (*jumpingDownloadClient) ListWorkflowRunArtifacts(ctx context.Context, _, _ string, _ int) ([]forge.WorkflowArtifact, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestDownloadNamedArtifactAfter_SuiteCapBoundsDownloadAfterUncappedDiscovery:
// the suite deadline is past the discovery budget, so discovery is not
// capped, but the download still ends at the suite cap, marked
// infrastructure, instead of running into the go test deadline.
func TestDownloadNamedArtifactAfter_SuiteCapBoundsDownloadAfterUncappedDiscovery(t *testing.T) {
	t.Parallel()

	fake := forge.NewFakeClient()
	fake.RepositoryArtifacts = map[string][]forge.RepositoryArtifact{
		"org/repo": {{ID: 70, Name: "fullsend-review", CreatedAt: "2026-01-01T00:00:30Z", WorkflowRunID: 7}},
	}
	client := &jumpingDownloadClient{FakeClient: fake}
	suiteCap := capWaitStart.Add(artifactRunWait + time.Minute)
	d := &Driver{
		Client:    client,
		afterFunc: instantAfter,
		// Before the listing the clock is at the start; after it, 100ms
		// before the suite cap, so only the cap can end the download soon.
		nowFunc: func() time.Time {
			if client.listed.Load() {
				return suiteCap.Add(-100 * time.Millisecond)
			}
			return capWaitStart
		},
		SuiteDeadline: suiteCap.Add(suiteDeadlineMargin),
	}
	require.False(t, d.deadlineFor(artifactRunWait).capped, "discovery must not be capped in this test")
	done := make(chan error, 1)
	go func() {
		done <- d.DownloadNamedArtifactAfter(context.Background(), "org", "repo", "fullsend-review", capWaitStart, t.TempDir())
	}()
	select {
	case err := <-done:
		require.Error(t, err)
		assert.True(t, behaviourfail.Is(err), "a download the suite cap ends is infrastructure: %v", err)
		assert.Contains(t, err.Error(), "download from run 7 did not finish")
	case <-time.After(10 * time.Second):
		t.Fatal("the suite cap did not reach the download")
	}
}
