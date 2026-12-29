package githubactions

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/ci"
)

var _ ci.EmptyMatrixWaiter = (*Driver)(nil)

const emptyMatrixPlaceholderJob = "dispatch / Harness run (${{ matrix.agent }})"

func emptyMatrixClient(runs []forge.WorkflowRun, jobs map[int][]forge.WorkflowJob) *forge.FakeClient {
	client := forge.NewFakeClient()
	client.WorkflowRunsList = map[string][]forge.WorkflowRun{"org/repo/fullsend.yaml": runs}
	client.WorkflowRunJobs = jobs
	return client
}

func TestWaitForHarnessEmptyMatrix_Success(t *testing.T) {
	t.Parallel()

	after := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	client := emptyMatrixClient(
		[]forge.WorkflowRun{{ID: 10, Status: "completed", Conclusion: "success", CreatedAt: "2026-01-02T00:00:00Z"}},
		map[int][]forge.WorkflowJob{10: {
			{ID: 1, Name: "dispatch / Route", Status: "completed", Conclusion: "success"},
			{ID: 2, Name: "dispatch / Harness dispatch", Status: "completed", Conclusion: "success"},
			{ID: 3, Name: emptyMatrixPlaceholderJob, Status: "completed", Conclusion: "skipped"},
		}},
	)

	run, err := newTestDriver(client).WaitForHarnessEmptyMatrix(context.Background(), "org", "repo", after)
	require.NoError(t, err)
	require.NotNil(t, run)
	assert.Equal(t, 10, run.ID)
}

func TestWaitForHarnessEmptyMatrix_IgnoresCancelledAndOlderRuns(t *testing.T) {
	t.Parallel()

	after := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	client := emptyMatrixClient(
		[]forge.WorkflowRun{
			{ID: 5, Status: "completed", Conclusion: "failure", CreatedAt: "2025-12-31T00:00:00Z"},
			{ID: 10, Status: "completed", Conclusion: "cancelled", CreatedAt: "2026-01-02T00:00:00Z"},
			{ID: 20, Status: "completed", Conclusion: "success", CreatedAt: "2026-01-02T00:01:00Z"},
		},
		map[int][]forge.WorkflowJob{
			10: {{ID: 1, Name: "dispatch / Harness dispatch", Status: "completed", Conclusion: "cancelled"}},
			20: {
				{ID: 2, Name: "dispatch / Harness dispatch", Status: "completed", Conclusion: "success"},
				{ID: 4, Name: emptyMatrixPlaceholderJob, Status: "completed", Conclusion: "skipped"},
			},
		},
	)

	run, err := newTestDriver(client).WaitForHarnessEmptyMatrix(context.Background(), "org", "repo", after)
	require.NoError(t, err)
	assert.Equal(t, 20, run.ID)
}

func TestWaitForHarnessEmptyMatrix_IgnoresSkippedRuns(t *testing.T) {
	t.Parallel()

	after := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	client := emptyMatrixClient(
		[]forge.WorkflowRun{
			{ID: 10, Status: "completed", Conclusion: "skipped", CreatedAt: "2026-01-02T00:00:00Z"},
			// Held for approval: no jobs, so no listing entry (#9221).
			{ID: 15, Status: "completed", Conclusion: "action_required", CreatedAt: "2026-01-02T00:00:30Z"},
			{ID: 20, Status: "completed", Conclusion: "success", CreatedAt: "2026-01-02T00:01:00Z"},
		},
		map[int][]forge.WorkflowJob{
			10: {{ID: 1, Name: "dispatch", Status: "completed", Conclusion: "skipped"}},
			20: {
				{ID: 2, Name: "dispatch / Harness dispatch", Status: "completed", Conclusion: "success"},
				{ID: 4, Name: emptyMatrixPlaceholderJob, Status: "completed", Conclusion: "skipped"},
			},
		},
	)

	run, err := newTestDriver(client).WaitForHarnessEmptyMatrix(context.Background(), "org", "repo", after)
	require.NoError(t, err)
	assert.Equal(t, 20, run.ID)
}

func TestWaitForHarnessEmptyMatrix_DispatchJobFailed(t *testing.T) {
	t.Parallel()

	after := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	client := emptyMatrixClient(
		[]forge.WorkflowRun{{ID: 10, Status: "completed", Conclusion: "failure", CreatedAt: "2026-01-02T00:00:00Z"}},
		map[int][]forge.WorkflowJob{10: {
			{ID: 2, Name: "dispatch / Harness dispatch", Status: "completed", Conclusion: "failure"},
			{ID: 3, Name: emptyMatrixPlaceholderJob, Status: "completed", Conclusion: "skipped"},
		}},
	)

	_, err := newTestDriver(client).WaitForHarnessEmptyMatrix(context.Background(), "org", "repo", after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "concluded failure")
}

func TestWaitForHarnessEmptyMatrix_AgentScheduled(t *testing.T) {
	t.Parallel()

	after := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	client := emptyMatrixClient(
		[]forge.WorkflowRun{{ID: 10, Status: "completed", Conclusion: "success", CreatedAt: "2026-01-02T00:00:00Z"}},
		map[int][]forge.WorkflowJob{10: {
			{ID: 2, Name: "dispatch / Harness dispatch", Status: "completed", Conclusion: "success"},
			{ID: 3, Name: "dispatch / Harness run (fork-auth-probe)", Status: "completed", Conclusion: "success"},
		}},
	)

	_, err := newTestDriver(client).WaitForHarnessEmptyMatrix(context.Background(), "org", "repo", after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Harness run (fork-auth-probe)")
}

func TestWaitForHarnessEmptyMatrix_NoRunTimesOut(t *testing.T) {
	t.Parallel()

	after := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	client := emptyMatrixClient(nil, nil)

	_, err := newTimeoutTestDriver(client).WaitForHarnessEmptyMatrix(context.Background(), "org", "repo", after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no harness run created after the trigger time")
}

func TestWaitForHarnessEmptyMatrix_PendingRunTimesOut(t *testing.T) {
	t.Parallel()

	after := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	client := emptyMatrixClient(
		[]forge.WorkflowRun{{ID: 10, Status: "in_progress", CreatedAt: "2026-01-02T00:00:00Z"}},
		nil,
	)

	_, err := newTimeoutTestDriver(client).WaitForHarnessEmptyMatrix(context.Background(), "org", "repo", after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "still in progress")
}

// TestWaitForHarnessEmptyMatrix_TimeoutIncludesRateLimitState extends the
// pending-run timeout case to a client that implements
// forge.RateLimitReporter: the timeout error must carry the last-seen
// rate-limit state as its final section, mirroring the WaitForHarnessAgent
// timeout contract, so a reader of the failure can tell whether GitHub API
// quota exhaustion contributed to the wait never settling. Only the
// presence of the age clause is pinned, not its value: how many clock
// readings a timed-out wait makes before the state line is a poll-loop
// detail.
func TestWaitForHarnessEmptyMatrix_TimeoutIncludesRateLimitState(t *testing.T) {
	t.Parallel()

	after := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	client := &rateLimitReportingClient{
		FakeClient: emptyMatrixClient(
			[]forge.WorkflowRun{{ID: 10, Status: "in_progress", CreatedAt: "2026-01-02T00:00:00Z"}},
			nil,
		),
		rateLimit: forge.RateLimit{
			Limit:     5000,
			Remaining: 1234,
			Reset:     time.Date(2026, 10, 25, 18, 0, 0, 0, time.UTC),
			Resource:  "core",
			Observed:  after.Add(-34 * time.Second),
		},
		rateLimitSeen: true,
	}

	_, err := newTimeoutTestDriver(client).WaitForHarnessEmptyMatrix(context.Background(), "org", "repo", after)
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "still in progress")
	assert.Contains(t, msg, "github rate limit: remaining=1234/5000 reset=2026-10-25T18:00:00Z resource=core")
	assert.Regexp(t, `, observed \S+ ago$`, msg, "the observation age is part of the state line")
}

func TestWaitForHarnessEmptyMatrix_MissingDispatchJobTimesOut(t *testing.T) {
	t.Parallel()

	after := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	client := emptyMatrixClient(
		[]forge.WorkflowRun{{ID: 10, Status: "completed", Conclusion: "success", CreatedAt: "2026-01-02T00:00:00Z"}},
		map[int][]forge.WorkflowJob{10: {{ID: 1, Name: "dispatch / Route", Status: "completed", Conclusion: "success"}}},
	)

	_, err := newTimeoutTestDriver(client).WaitForHarnessEmptyMatrix(context.Background(), "org", "repo", after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "still in progress")
}

func TestWaitForHarnessEmptyMatrix_MissingPlaceholderTimesOut(t *testing.T) {
	t.Parallel()

	after := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	client := emptyMatrixClient(
		[]forge.WorkflowRun{{ID: 10, Status: "completed", Conclusion: "success", CreatedAt: "2026-01-02T00:00:00Z"}},
		map[int][]forge.WorkflowJob{10: {
			{ID: 2, Name: "dispatch / Harness dispatch", Status: "completed", Conclusion: "success"},
		}},
	)

	_, err := newTimeoutTestDriver(client).WaitForHarnessEmptyMatrix(context.Background(), "org", "repo", after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "still in progress")
}

func TestWaitForHarnessEmptyMatrix_NonSkippedPlaceholderFails(t *testing.T) {
	t.Parallel()

	for _, conclusion := range []string{"cancelled", "failure", "timed_out"} {
		t.Run(conclusion, func(t *testing.T) {
			t.Parallel()

			after := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			client := emptyMatrixClient(
				[]forge.WorkflowRun{{ID: 10, Status: "completed", Conclusion: "failure", CreatedAt: "2026-01-02T00:00:00Z"}},
				map[int][]forge.WorkflowJob{10: {
					{ID: 2, Name: "dispatch / Harness dispatch", Status: "completed", Conclusion: "success"},
					{ID: 3, Name: emptyMatrixPlaceholderJob, Status: "completed", Conclusion: conclusion},
				}},
			)

			_, err := newTestDriver(client).WaitForHarnessEmptyMatrix(context.Background(), "org", "repo", after)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "concluded "+conclusion+" without expanding")
		})
	}
}

// truncatedRunsClient wraps FakeClient so ListWorkflowRuns returns only a
// configured subset, simulating the live client's single-page cap, while
// ListWorkflowRunsSince returns the full configured list.
type truncatedRunsClient struct {
	*forge.FakeClient
	truncated []forge.WorkflowRun
}

func (c *truncatedRunsClient) ListWorkflowRuns(_ context.Context, _, _, _ string) ([]forge.WorkflowRun, error) {
	return append([]forge.WorkflowRun(nil), c.truncated...), nil
}

func TestWaitForHarnessEmptyMatrix_EarlierViolatingRunBeyondFirstPage(t *testing.T) {
	t.Parallel()

	after := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fake := forge.NewFakeClient()

	// An earlier run whose dispatch job failed, followed by ten newer
	// runs with a proper empty-matrix decision that fill a single page.
	full := []forge.WorkflowRun{
		{ID: 100, Status: "completed", Conclusion: "failure", CreatedAt: "2026-01-02T00:00:00Z"},
	}
	jobs := map[int][]forge.WorkflowJob{
		100: {{ID: 1, Name: "dispatch / Harness dispatch", Status: "completed", Conclusion: "failure"}},
	}
	for i := 0; i < 10; i++ {
		id := 200 + i
		full = append(full, forge.WorkflowRun{
			ID: id, Status: "completed", Conclusion: "success",
			CreatedAt: fmt.Sprintf("2026-01-02T01:%02d:00Z", i),
		})
		jobs[id] = []forge.WorkflowJob{
			{ID: 2, Name: "dispatch / Harness dispatch", Status: "completed", Conclusion: "success"},
			{ID: 3, Name: emptyMatrixPlaceholderJob, Status: "completed", Conclusion: "skipped"},
		}
	}
	fake.WorkflowRunsList = map[string][]forge.WorkflowRun{"org/repo/fullsend.yaml": full}
	fake.WorkflowRunJobs = jobs

	client := &truncatedRunsClient{FakeClient: fake, truncated: full[1:]}

	_, err := newTestDriver(client).WaitForHarnessEmptyMatrix(context.Background(), "org", "repo", after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "workflow run 100")
}

func TestWaitForHarnessEmptyMatrix_ListingErrorReported(t *testing.T) {
	t.Parallel()

	after := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	client := forge.NewFakeClient()
	client.Errors = map[string]error{"ListWorkflowRuns": errors.New("rate limited")}

	_, err := newTimeoutTestDriver(client).WaitForHarnessEmptyMatrix(context.Background(), "org", "repo", after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "last lookup error: rate limited")
}

// TestWaitForHarnessEmptyMatrix_StaleJobStatus covers #10786: GitHub can
// keep listing a finished job as in_progress after the job has a
// conclusion and its run has completed. Once the run is completed, a job
// with a conclusion counts as finished whatever its status says.
func TestWaitForHarnessEmptyMatrix_StaleJobStatus(t *testing.T) {
	t.Parallel()

	after := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name        string
		dispatch    forge.WorkflowJob
		placeholder forge.WorkflowJob
		wantErr     string
	}{
		{
			name:        "stale dispatch status with success settles",
			dispatch:    forge.WorkflowJob{ID: 2, Name: "dispatch / Harness dispatch", Status: "in_progress", Conclusion: "success"},
			placeholder: forge.WorkflowJob{ID: 3, Name: emptyMatrixPlaceholderJob, Status: "completed", Conclusion: "skipped"},
		},
		{
			name:        "stale placeholder status with skipped settles",
			dispatch:    forge.WorkflowJob{ID: 2, Name: "dispatch / Harness dispatch", Status: "completed", Conclusion: "success"},
			placeholder: forge.WorkflowJob{ID: 3, Name: emptyMatrixPlaceholderJob, Status: "in_progress", Conclusion: "skipped"},
		},
		{
			name:        "stale dispatch status with failure fails",
			dispatch:    forge.WorkflowJob{ID: 2, Name: "dispatch / Harness dispatch", Status: "in_progress", Conclusion: "failure"},
			placeholder: forge.WorkflowJob{ID: 3, Name: emptyMatrixPlaceholderJob, Status: "completed", Conclusion: "skipped"},
			wantErr:     "concluded failure in workflow run 10",
		},
		{
			name:        "stale placeholder status with cancelled fails",
			dispatch:    forge.WorkflowJob{ID: 2, Name: "dispatch / Harness dispatch", Status: "completed", Conclusion: "success"},
			placeholder: forge.WorkflowJob{ID: 3, Name: emptyMatrixPlaceholderJob, Status: "in_progress", Conclusion: "cancelled"},
			wantErr:     "concluded cancelled without expanding in workflow run 10",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client := emptyMatrixClient(
				[]forge.WorkflowRun{{ID: 10, Status: "completed", Conclusion: "success", CreatedAt: "2026-01-02T00:00:00Z"}},
				map[int][]forge.WorkflowJob{10: {tc.dispatch, tc.placeholder}},
			)

			run, err := newTestDriver(client).WaitForHarnessEmptyMatrix(context.Background(), "org", "repo", after)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, run)
			assert.Equal(t, 10, run.ID)
		})
	}
}

// TestWaitForHarnessEmptyMatrix_PendingJobWithoutConclusionTimesOut: a
// job with no conclusion has not finished, even in a completed run, so
// the wait keeps polling. The timeout names the run and the job's state.
func TestWaitForHarnessEmptyMatrix_PendingJobWithoutConclusionTimesOut(t *testing.T) {
	t.Parallel()

	after := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	client := emptyMatrixClient(
		[]forge.WorkflowRun{{ID: 10, Status: "completed", Conclusion: "success", CreatedAt: "2026-01-02T00:00:00Z"}},
		map[int][]forge.WorkflowJob{10: {
			{ID: 2, Name: "dispatch / Harness dispatch", Status: "in_progress"},
			{ID: 3, Name: emptyMatrixPlaceholderJob, Status: "completed", Conclusion: "skipped"},
		}},
	)

	_, err := newTimeoutTestDriver(client).WaitForHarnessEmptyMatrix(context.Background(), "org", "repo", after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `1 harness run(s) still in progress: run 10 job "dispatch / Harness dispatch" status=in_progress conclusion=`)
}

// TestWaitForHarnessEmptyMatrix_PendingStateNamesRuns pins the pending
// descriptions in the timeout message: each pending run is named with
// what the wait is still waiting for, capped at maxPendingDetails.
func TestWaitForHarnessEmptyMatrix_PendingStateNamesRuns(t *testing.T) {
	t.Parallel()

	after := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("each pending reason", func(t *testing.T) {
		t.Parallel()

		client := emptyMatrixClient(
			[]forge.WorkflowRun{
				{ID: 10, Status: "in_progress", CreatedAt: "2026-01-02T00:00:00Z"},
				{ID: 20, Status: "completed", Conclusion: "success", CreatedAt: "2026-01-02T00:01:00Z"},
				{ID: 30, Status: "completed", Conclusion: "success", CreatedAt: "2026-01-02T00:02:00Z"},
				{ID: 40, Status: "completed", Conclusion: "success", CreatedAt: "2026-01-02T00:03:00Z"},
			},
			map[int][]forge.WorkflowJob{
				20: {{ID: 1, Name: "dispatch / Route", Status: "completed", Conclusion: "success"}},
				30: {{ID: 2, Name: "dispatch / Harness dispatch", Status: "completed", Conclusion: "success"}},
				40: {
					{ID: 3, Name: "dispatch / Harness dispatch", Status: "completed", Conclusion: "success"},
					{ID: 4, Name: emptyMatrixPlaceholderJob, Status: "queued"},
				},
			},
		)

		_, err := newTimeoutTestDriver(client).WaitForHarnessEmptyMatrix(context.Background(), "org", "repo", after)
		require.Error(t, err)
		msg := err.Error()
		assert.Contains(t, msg, "4 harness run(s) still in progress: ")
		assert.Contains(t, msg, "run 10 status=in_progress")
		assert.Contains(t, msg, `run 20 has no "Harness dispatch" job listed yet`)
		assert.Contains(t, msg, `run 30 has no "Harness run (${{ matrix.agent }})" job listed yet`)
		assert.Contains(t, msg, `run 40 job "`+emptyMatrixPlaceholderJob+`" status=queued conclusion=`)
	})

	t.Run("capped", func(t *testing.T) {
		t.Parallel()

		var runs []forge.WorkflowRun
		for i := 0; i < maxPendingDetails+2; i++ {
			runs = append(runs, forge.WorkflowRun{
				ID: 100 + i, Status: "queued",
				CreatedAt: fmt.Sprintf("2026-01-02T00:%02d:00Z", i),
			})
		}
		client := emptyMatrixClient(runs, nil)

		_, err := newTimeoutTestDriver(client).WaitForHarnessEmptyMatrix(context.Background(), "org", "repo", after)
		require.Error(t, err)
		msg := err.Error()
		assert.Contains(t, msg, fmt.Sprintf("%d harness run(s) still in progress: ", maxPendingDetails+2))
		assert.Contains(t, msg, "; and 2 more")
	})
}
