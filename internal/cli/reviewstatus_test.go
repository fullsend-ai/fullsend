package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/mintclient"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

const reviewTestHead = "0123456789012345678901234567890123456789"

func mockReviewStatus(t *testing.T) *forge.FakeClient {
	t.Helper()
	origMint, origClient := statusMintToken, statusNewForgeClientFn
	t.Cleanup(func() { statusMintToken, statusNewForgeClientFn = origMint, origClient })
	fc := forge.NewFakeClient()
	statusMintToken = func(_ context.Context, req mintclient.MintRequest) (*mintclient.MintResult, error) {
		assert.Equal(t, "review", req.Role)
		assert.Contains(t, []string{"status", "read"}, req.Level)
		assert.Equal(t, []string{"r"}, req.Repos)
		assert.Equal(t, "https://mint.example", req.MintURL)
		return &mintclient.MintResult{Token: "ghs_review_token"}, nil
	}
	statusNewForgeClientFn = func(token string) forge.Client { assert.Equal(t, "ghs_review_token", token); return fc }
	fc.AuthenticatedUser = "fullsend-ai-review[bot]"
	fc.PRReviews = map[string][]forge.PullRequestReview{"o/r/1": {{
		User: fc.AuthenticatedUser, State: "APPROVED", CommitID: reviewTestHead, SubmittedAt: "2099-01-01T00:00:00Z",
	}}}
	t.Setenv("PR_HEAD_SHA", reviewTestHead)
	t.Setenv("GITHUB_SHA", strings.Repeat("b", 40))
	t.Setenv("GITHUB_RUN_ATTEMPT", "2")
	t.Setenv("GITHUB_OUTPUT", filepath.Join(t.TempDir(), "out"))
	t.Setenv("GITHUB_ACTIONS", "true")
	return fc
}

func testReviewRun() statusOpts {
	return statusOpts{statusRepo: "o/r", statusNum: 1, runURL: "https://example.test/o/r/actions/runs/2"}
}

func TestReviewStatusLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name, action       string
		mode               harness.CommitStatusMode
		fail, cancel, skip bool
		want               string
	}{
		{"approved", "approve", "gate", false, false, false, "success"},
		{"manual", "comment", "gate", false, false, false, "failure"},
		{"reject", "reject", "gate", false, false, false, "failure"},
		{"requested", "request-changes", "gate", false, false, false, "failure"},
		{"progress", "request-changes", "progress", false, false, false, "success"},
		{"agent failure", "failure", "progress", false, false, false, "error"},
		{"unknown", "invalid", "gate", false, false, false, "error"},
		{"post-script failure", "approve", "gate", true, false, false, "error"},
		{"cancellation", "approve", "gate", false, true, false, "error"},
		{"skip", "", "progress", false, false, true, "error"},
		{"stale or missing", "", "gate", false, false, false, "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := mockReviewStatus(t)
			p := ui.New(io.Discard)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s := startReviewStatus(ctx, "review", "github", "https://mint.example", &harness.Harness{Role: "review", CommitStatus: tc.mode}, testReviewRun(), p)
			require.NotNil(t, s)
			current, err := fc.GetCommitStatus(ctx, "o", "r", reviewTestHead, "fullsend/review")
			require.NoError(t, err)
			require.NotNil(t, current)
			require.Equal(t, "pending", current.State)
			assert.NotEmpty(t, s.claim)
			assert.Equal(t, testReviewRun().runURL+"/attempts/2#fullsend-review-"+s.claim, current.TargetURL)
			if tc.action != "" {
				result := ReviewResult{Action: tc.action, HeadSHA: reviewTestHead, Body: "posted"}
				raw, err := json.Marshal(result)
				require.NoError(t, err)
				require.NoError(t, recordReviewReceipt(s.receipt, "o/r", 1, string(raw), result))
			}
			if tc.cancel {
				cancel()
			}
			s.complete(ctx, tc.fail, tc.skip, p)
			require.NoFileExists(t, s.receipt)
			current, err = fc.GetCommitStatus(t.Context(), "o", "r", reviewTestHead, "FULLSEND/REVIEW")
			require.NoError(t, err)
			require.Equal(t, tc.want, current.State)
			assert.NotEmpty(t, current.Description)
			assert.Len(t, fc.CommitStatuses, 1)
			output, err := os.ReadFile(os.Getenv("GITHUB_OUTPUT"))
			require.NoError(t, err)
			assert.Contains(t, string(output), "review_status_claim="+s.claim)
			assert.Contains(t, string(output), "review_status_sha="+reviewTestHead)
			assert.Contains(t, string(output), "review_status_finalized=true")
		})
	}
}

func TestReviewStatusGateChecksNativeApproval(t *testing.T) {
	for _, tc := range []struct {
		name, user, state, head, submitted string
	}{
		{"previous attempt", "review[bot]", "APPROVED", reviewTestHead, "2026-01-01T10:00:00Z"},
		{"same second", "review[bot]", "APPROVED", reviewTestHead, "2026-01-01T11:00:00Z"},
		{"different author", "someone", "APPROVED", reviewTestHead, "2026-01-01T12:00:00Z"},
		{"different commit", "review[bot]", "APPROVED", strings.Repeat("a", 40), "2026-01-01T12:00:00Z"},
		{"dismissed", "review[bot]", "DISMISSED", reviewTestHead, "2026-01-01T12:00:00Z"},
		{"changes requested", "review[bot]", "CHANGES_REQUESTED", reviewTestHead, "2026-01-01T12:00:00Z"},
		{"missing review", "", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := mockReviewStatus(t)
			fc.AuthenticatedUser = "review[bot]"
			fc.PRReviews["o/r/1"] = []forge.PullRequestReview{{User: tc.user, State: tc.state, CommitID: tc.head, SubmittedAt: tc.submitted}}
			s := reviewStatus{owner: "o", repo: "r", pr: 1, sha: reviewTestHead, mode: "gate", target: "this-run", mintURL: "https://mint.example"}
			pending := s.status("pending", "in progress")
			pending.CreatedAt = "2026-01-01T11:00:00Z"
			require.NoError(t, fc.SetCommitStatus(t.Context(), "o", "r", s.sha, pending))
			require.NoError(t, s.finish(t.Context(), fc, s.status("success", "approved")))
			current, err := fc.GetCommitStatus(t.Context(), "o", "r", s.sha, reviewStatusName)
			require.NoError(t, err)
			require.Equal(t, "error", current.State)
		})
	}
}

func TestReviewStatusApprovalLookupFailure(t *testing.T) {
	for _, method := range []string{"GetAuthenticatedUser", "ListPullRequestReviews"} {
		t.Run(method, func(t *testing.T) {
			fc := mockReviewStatus(t)
			fc.Errors[method] = assert.AnError
			var log bytes.Buffer
			p := ui.New(&log)
			s := startReviewStatus(t.Context(), "review", "github", "https://mint.example", &harness.Harness{Role: "review", CommitStatus: "gate"}, testReviewRun(), p)
			require.NotNil(t, s)
			result := ReviewResult{HeadSHA: reviewTestHead, Action: "approve"}
			raw, err := json.Marshal(result)
			require.NoError(t, err)
			require.NoError(t, recordReviewReceipt(s.receipt, "o/r", 1, string(raw), result))
			s.complete(t.Context(), false, false, p)
			got, err := fc.GetCommitStatus(t.Context(), "o", "r", reviewTestHead, reviewStatusName)
			require.NoError(t, err)
			require.Equal(t, "error", got.State)
			require.Contains(t, log.String(), "could not confirm review approval")
		})
	}
}

func TestReviewStatusIsolation(t *testing.T) {
	fc := mockReviewStatus(t)
	h := &harness.Harness{Role: "review", CommitStatus: "gate"}
	opts := testReviewRun()
	p := ui.New(io.Discard)
	start := func(agent, platform string) *reviewStatus {
		return startReviewStatus(t.Context(), agent, platform, "https://mint.example", h, opts, p)
	}
	assert.Nil(t, start("custom", "github"))
	assert.Nil(t, start("review", "gitlab"))
	opts.trackerSource = "jira"
	assert.Nil(t, start("review", "github"))
	opts.trackerSource = ""
	h.CommitStatus = "off"
	assert.Nil(t, start("review", "github"))
	h.CommitStatus = ""
	assert.Nil(t, start("review", "github"))
	h.CommitStatus = "gate"
	t.Setenv("PR_HEAD_SHA", "")
	t.Setenv("GITHUB_EVENT_PATH", "")
	assert.Nil(t, start("review", "github"), "never use the merge SHA")
	assert.Empty(t, fc.CommitStatuses)
}

func TestReviewReceiptBinding(t *testing.T) {
	s := reviewStatus{owner: "o", repo: "r", sha: reviewTestHead, pr: 1, mode: "gate", receipt: filepath.Join(t.TempDir(), "receipt")}
	result := ReviewResult{Action: "comment", HeadSHA: reviewTestHead}
	for _, raw := range []string{"plain text", "{}", "{\"action\":\"approve\"}"} {
		require.Error(t, recordReviewReceipt(s.receipt, "o/r", 1, raw, result))
	}
	require.NoError(t, recordReviewReceipt("", "o/r", 1, "", result))
	result.Action = "approve"
	raw := "{\"action\":\"approve\"}"
	require.NoError(t, recordReviewReceipt(s.receipt, "o/r", 1, raw, result))
	require.Error(t, recordReviewReceipt(s.receipt, "o/r", 1, raw, result))
	for _, change := range []func(*reviewStatus){
		func(s *reviewStatus) { s.sha = strings.Repeat("b", 40) },
		func(s *reviewStatus) { s.pr++ },
		func(s *reviewStatus) { s.repo = "other" },
	} {
		other := s
		change(&other)
		assert.Equal(t, "error", other.result(false, false, false).State)
	}
}

func startTestReviewClaim(t *testing.T) *reviewStatus {
	t.Helper()
	s := startReviewStatus(t.Context(), "review", "github", "https://mint.example", &harness.Harness{Role: "review", CommitStatus: "gate"}, testReviewRun(), ui.New(io.Discard))
	require.NotNil(t, s)
	review := ReviewResult{HeadSHA: reviewTestHead, Action: "approve"}
	raw, err := json.Marshal(review)
	require.NoError(t, err)
	require.NoError(t, recordReviewReceipt(s.receipt, "o/r", 1, string(raw), review))
	return s
}

func TestReviewStatusParallelClaims(t *testing.T) {
	fc := mockReviewStatus(t)
	a := startTestReviewClaim(t)
	b := startTestReviewClaim(t)
	a.complete(t.Context(), false, false, ui.New(io.Discard))
	current, err := fc.GetCommitStatus(t.Context(), "o", "r", reviewTestHead, reviewStatusName)
	require.NoError(t, err)
	require.Equal(t, forge.StatusPending, current.State)
	b.complete(t.Context(), true, false, ui.New(io.Discard))
	current, err = fc.GetCommitStatus(t.Context(), "o", "r", reviewTestHead, reviewStatusName)
	require.NoError(t, err)
	require.Equal(t, forge.StatusError, current.State)
}

func TestReviewStatusCancelDuringApproval(t *testing.T) {
	fc := mockReviewStatus(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := startTestReviewClaim(t)
	old := statusMintToken
	statusMintToken = func(ctx context.Context, req mintclient.MintRequest) (*mintclient.MintResult, error) {
		if req.Level == "read" {
			cancel()
		}
		return old(ctx, req)
	}
	s.complete(ctx, false, false, ui.New(io.Discard))
	current, err := fc.GetCommitStatus(t.Context(), "o", "r", reviewTestHead, reviewStatusName)
	require.NoError(t, err)
	require.Equal(t, forge.StatusError, current.State)
}

func TestReviewStatusProtectsReplacement(t *testing.T) {
	fc := mockReviewStatus(t)
	ctx := t.Context()
	s := reviewStatus{owner: "o", repo: "r", sha: reviewTestHead, target: "run/attempts/1"}
	for _, current := range []forge.CommitStatus{
		{Context: reviewStatusName, State: "pending", TargetURL: "run/attempts/2"},
		{Context: reviewStatusName, State: "failure", TargetURL: s.target},
	} {
		require.NoError(t, fc.SetCommitStatus(ctx, "o", "r", s.sha, current))
		require.NoError(t, s.finish(ctx, fc, s.status("success", "late")))
		got, err := fc.GetCommitStatus(ctx, "o", "r", s.sha, reviewStatusName)
		require.NoError(t, err)
		assert.Equal(t, current.TargetURL, got.TargetURL)
		assert.Equal(t, current.State, got.State)
	}
	fc.Errors["GetCommitStatus"] = assert.AnError
	require.ErrorIs(t, s.finish(ctx, fc, s.status("error", "cancelled")), assert.AnError)
}

func TestReviewStatusNoReceiptDirectory(t *testing.T) {
	fc := mockReviewStatus(t)
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "absent"))
	p := ui.New(io.Discard)
	s := startReviewStatus(t.Context(), "review", "github", "https://mint.example", &harness.Harness{Role: "review", CommitStatus: "gate"}, testReviewRun(), p)
	require.NotNil(t, s)
	require.Empty(t, s.receipt)
	current, err := fc.GetCommitStatus(t.Context(), "o", "r", reviewTestHead, reviewStatusName)
	require.NoError(t, err)
	require.Equal(t, "pending", current.State)
	s.complete(t.Context(), false, false, p)
	current, err = fc.GetCommitStatus(t.Context(), "o", "r", reviewTestHead, reviewStatusName)
	require.NoError(t, err)
	require.Equal(t, "error", current.State)
}

func TestReviewStatusUnavailable(t *testing.T) {
	fc := mockReviewStatus(t)
	fc.Errors["SetCommitStatus"] = assert.AnError
	var out bytes.Buffer
	p := ui.New(&out)
	s := startReviewStatus(t.Context(), "review", "github", "https://mint.example", &harness.Harness{Role: "review", CommitStatus: "gate"}, testReviewRun(), p)
	require.NotNil(t, s)
	assert.Contains(t, out.String(), "Could not start fullsend/review")
	fc.Errors["GetCommitStatus"] = assert.AnError
	s.complete(t.Context(), false, false, p)
	assert.Contains(t, out.String(), "Could not finish fullsend/review")
	assert.Empty(t, fc.CommitStatuses)
}

func TestReconcileReviewStatus(t *testing.T) {
	fc := mockReviewStatus(t)
	oldMint, oldClient := reconcileMintToken, reconcileNewForgeClient
	t.Cleanup(func() { reconcileMintToken, reconcileNewForgeClient = oldMint, oldClient })
	reconcileMintToken = func(context.Context, mintclient.MintRequest) (*mintclient.MintResult, error) {
		return &mintclient.MintResult{Token: "ghs_comment_token"}, nil
	}
	reconcileNewForgeClient = func(string) forge.Client { return fc }
	runURL := testReviewRun().runURL
	current := forge.CommitStatus{Context: reviewStatusName, State: "pending", TargetURL: reviewStatusTarget(runURL) + "#fullsend-review-current"}
	require.NoError(t, fc.SetCommitStatus(t.Context(), "o", "r", reviewTestHead, current))
	run := func(extra ...string) {
		cmd := newReconcileStatusCmd()
		cmd.SetArgs(append([]string{"--forge", "github", "--repo", "o/r", "--number", "1", "--run-id", "2", "--run-url", runURL, "--mint-url", "https://mint.example", "--role", "review", "--review-run", "--job-status", "failure", "--sha", os.Getenv("GITHUB_SHA")}, extra...))
		require.NoError(t, cmd.Execute())
	}
	run()
	got, _ := fc.GetCommitStatus(t.Context(), "o", "r", reviewTestHead, reviewStatusName)
	require.Equal(t, "pending", got.State)
	t.Setenv("FULLSEND_REVIEW_CLAIM", "other")
	run("--review-status-sha", reviewTestHead)
	got, _ = fc.GetCommitStatus(t.Context(), "o", "r", reviewTestHead, reviewStatusName)
	require.Equal(t, "pending", got.State)
	t.Setenv("FULLSEND_REVIEW_CLAIM", "current")
	run("--review-status-sha", reviewTestHead)
	got, _ = fc.GetCommitStatus(t.Context(), "o", "r", reviewTestHead, reviewStatusName)
	require.Equal(t, "error", got.State)
	assert.Equal(t, reviewStatusTarget(runURL), got.TargetURL)
	assert.Len(t, fc.CommitStatuses, 1)

	// A killed run may have read the last success but never written pending.
	// A different ID means somebody else already published a new verdict.
	t.Setenv("FULLSEND_REVIEW_PRIOR_SUCCESS_ID", "41")
	prior := forge.CommitStatus{ID: 42, Context: reviewStatusName, State: "success", TargetURL: "old"}
	require.NoError(t, fc.SetCommitStatus(t.Context(), "o", "r", reviewTestHead, prior))
	run("--review-status-sha", reviewTestHead)
	got, _ = fc.GetCommitStatus(t.Context(), "o", "r", reviewTestHead, reviewStatusName)
	require.Equal(t, "success", got.State)
	t.Setenv("FULLSEND_REVIEW_PRIOR_SUCCESS_ID", "42")
	run("--review-status-sha", reviewTestHead)
	got, _ = fc.GetCommitStatus(t.Context(), "o", "r", reviewTestHead, reviewStatusName)
	require.Equal(t, "error", got.State)
}

func TestReviewStatusReadFailure(t *testing.T) {
	for _, tc := range []struct{ target, want string }{
		{testReviewRun().runURL + "/attempts/1", "error"},
		{testReviewRun().runURL + "/attempts/2", "success"},
		{testReviewRun().runURL + "/attempts/3", "success"},
		{"another-run/attempts/1", "success"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			fc := mockReviewStatus(t)
			prior := forge.CommitStatus{ID: 4, Context: reviewStatusName, State: "success", TargetURL: tc.target}
			require.NoError(t, fc.SetCommitStatus(t.Context(), "o", "r", reviewTestHead, prior))
			fc.Errors["GetCommitStatus"] = assert.AnError
			p := ui.New(io.Discard)
			s := startReviewStatus(t.Context(), "review", "github", "https://mint.example", &harness.Harness{Role: "review", CommitStatus: "gate"}, testReviewRun(), p)
			require.NotNil(t, s)
			delete(fc.Errors, "GetCommitStatus")
			s.complete(t.Context(), true, false, p)
			got, err := fc.GetCommitStatus(t.Context(), "o", "r", reviewTestHead, reviewStatusName)
			require.NoError(t, err)
			require.Equal(t, tc.want, got.State)
		})
	}
}

func TestReviewStatusDedupRejectsOtherReviewBot(t *testing.T) {
	fc, base, head := newValidReviewDedupFixture(t)
	fc.PullRequestInfos["o/r/1"] = forge.PullRequestInfo{Number: 1, BaseSHA: base, HeadSHA: strings.Repeat("a", 40), ChangedFiles: 1}
	fc.PRReviews["o/r/1"][0].State = "DISMISSED"
	fc.PRReviews["o/r/1"] = append(fc.PRReviews["o/r/1"], forge.PullRequestReview{
		ID: 8, User: "o-review[bot]", State: "APPROVED", CommitID: head, SubmittedAt: "2026-01-01T00:00:02Z",
	})
	d := decideReviewDedup(t.Context(), fc, "o", "r", 1, "fullsend-ai", "client")
	require.True(t, d.Skip, "keep legacy behavior when statuses are off")
	require.Nil(t, d.Approval, "the verified comment author's approval was dismissed")
}

func TestReviewStatusRechecksApprovalAfterSkipNote(t *testing.T) {
	for _, change := range []string{"prior status", "dismissal", "new approval", "new head pending", "lookup failure"} {
		t.Run(change, func(t *testing.T) {
			fc := mockReviewStatus(t)
			reader, _, head := newValidReviewDedupFixture(t)
			approval := reader.PRReviews["o/r/1"][0]
			s := &reviewStatus{owner: "o", repo: "r", sha: strings.Repeat("b", 40), mintURL: "https://mint.example"}
			require.NoError(t, fc.SetCommitStatus(t.Context(), "o", "r", head, s.status("success", "approved")))
			err := s.reuseApproval(t.Context(), reader, 1, approval, func(ctx context.Context) error {
				_, bounded := ctx.Deadline()
				require.True(t, bounded)
				switch change {
				case "prior status":
					return fc.SetCommitStatus(ctx, "o", "r", head, s.status("failure", "rejected"))
				case "dismissal":
					reader.PRReviews["o/r/1"][0].State = "DISMISSED"
				case "new approval":
					reader.PRReviews["o/r/1"][0].ID++
				case "new head pending":
					return fc.SetCommitStatus(ctx, "o", "r", s.sha, s.status("pending", "new run"))
				case "lookup failure":
					reader.Errors["ListPullRequestReviews"] = assert.AnError
				}
				return nil
			})
			require.Error(t, err)
			got, err := fc.GetCommitStatus(t.Context(), "o", "r", s.sha, reviewStatusName)
			require.NoError(t, err)
			if change == "new head pending" {
				require.Equal(t, "pending", got.State)
			} else {
				require.Nil(t, got)
			}
		})
	}
}

func TestReviewStatusDedup(t *testing.T) {
	fc := mockReviewStatus(t)
	review, _, head := newValidReviewDedupFixture(t)
	d := decideReviewDedup(t.Context(), review, "o", "r", 1, "fullsend-ai", "client")
	require.NotNil(t, d.Approval)
	require.Equal(t, head, d.Approval.CommitID)
	require.Equal(t, head, d.HeadSHA)
	dir := t.TempDir()
	t.Setenv("FULLSEND_REVIEW_STATUS_DIR", dir)
	t.Setenv("FULLSEND_REVIEW_MINT_URL", "https://mint.example")
	t.Setenv("FULLSEND_REVIEW_HEAD_SHA", head)
	setMode := func(file, mode string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte("agents:\n  - name: review\n    harness:\n      commit_status: "+mode+"\n"), 0600))
	}
	setMode("config.base.yaml", "gate")
	setMode("config.yaml", "off")
	check, err := dedupReviewStatus("o", "r", d)
	require.NoError(t, err)
	assert.Nil(t, check)
	setMode("config.yaml", "gate")
	check, err = dedupReviewStatus("o", "r", d)
	require.NoError(t, err)
	require.NotNil(t, check)
	posted := false
	post := func(context.Context) error { posted = true; return nil }
	approval := *d.Approval
	fc.AuthenticatedUser = "other-review[bot]"
	require.ErrorContains(t, check.reuseApproval(t.Context(), review, 1, approval, post), "did not author")
	fc.AuthenticatedUser = approval.User
	fc.Errors["GetAuthenticatedUser"] = assert.AnError
	require.ErrorIs(t, check.reuseApproval(t.Context(), review, 1, approval, post), assert.AnError)
	delete(fc.Errors, "GetAuthenticatedUser")
	require.False(t, posted)
	require.Empty(t, fc.CommitStatuses)
	oldHead := strings.Repeat("b", 40)
	approval.CommitID = oldHead
	review.PRReviews["o/r/1"][0] = approval
	for _, state := range []string{"pending", "failure", "error"} {
		require.NoError(t, fc.SetCommitStatus(t.Context(), "o", "r", oldHead, check.status(state, "")))
		require.Error(t, check.reuseApproval(t.Context(), review, 1, approval, post))
		require.False(t, posted)
	}
	other := forge.CommitStatus{State: "success", Context: reviewStatusName, Creator: "other[bot]"}
	require.NoError(t, fc.SetCommitStatus(t.Context(), "o", "r", oldHead, other))
	require.Error(t, check.reuseApproval(t.Context(), review, 1, approval, post))
	require.False(t, posted)
	require.NoError(t, fc.SetCommitStatus(t.Context(), "o", "r", oldHead, check.status("success", "")))
	require.ErrorIs(t, check.reuseApproval(t.Context(), review, 1, approval, func(context.Context) error { return assert.AnError }), assert.AnError)
	missing, err := fc.GetCommitStatus(t.Context(), "o", "r", head, reviewStatusName)
	require.NoError(t, err)
	require.Nil(t, missing)
	require.NoError(t, check.reuseApproval(t.Context(), review, 1, approval, post))
	require.True(t, posted)
	got, _ := fc.GetCommitStatus(t.Context(), "o", "r", head, reviewStatusName)
	require.Equal(t, "success", got.State)
	assert.Equal(t, d.PriorURL, got.TargetURL)
	review.PRReviews["o/r/1"][0] = *d.Approval
	// A success by a different publisher cannot satisfy a source-pinned rule.
	require.NoError(t, fc.SetCommitStatus(t.Context(), "o", "r", head, other))
	posted = false
	require.Error(t, check.reuseApproval(t.Context(), review, 1, *d.Approval, post))
	require.False(t, posted)
	for _, state := range []string{"pending", "success", "failure", "error"} {
		current := forge.CommitStatus{Creator: fc.AuthenticatedUser, Context: reviewStatusName, State: state, TargetURL: "newer", CreatedAt: "2026-01-01T00:00:00Z"}
		require.NoError(t, fc.SetCommitStatus(t.Context(), "o", "r", head, current))
		posted = false
		err := check.reuseApproval(t.Context(), review, 1, *d.Approval, post)
		assert.Equal(t, state == "success", posted)
		if state != "success" {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
		got, _ = fc.GetCommitStatus(t.Context(), "o", "r", head, reviewStatusName)
		require.Equal(t, current, *got)
	}
	d.Approval = nil
	_, err = dedupReviewStatus("o", "r", d)
	require.Error(t, err)
	d.Approval = &approval
	t.Setenv("FULLSEND_REVIEW_HEAD_SHA", strings.Repeat("a", 40))
	_, err = dedupReviewStatus("o", "r", d)
	require.Error(t, err)
}

func TestRunAgent_CommitStatusValidation(t *testing.T) {
	usePreScriptStub(t)
	dir := newSkipHarnessDir(t, "")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("agents:\n  - name: code\n    source: harness/code.yaml\n    harness:\n      commit_status: invalid\n"), 0600))
	err := runAgent(t.Context(), "code", dir, "", t.TempDir(), "", nil, false, "", "", "", resolveFlags{maxDepth: 10, maxResources: 50}, statusOpts{}, ui.New(io.Discard), false, runOverrideFlags{})
	require.ErrorContains(t, err, "commit_status")
}

func TestReviewStatusPostReviewCommand(t *testing.T) {
	for _, tc := range []struct {
		name         string
		args         []string
		approvalCode int
		want         bool
	}{
		{"default github", nil, 201, true},
		{"explicit github", []string{"--forge", "github"}, 201, true},
		{"approval refused", nil, 403, false},
		{"dry run", []string{"--dry-run"}, 201, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posted bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method + " " + r.URL.Path {
				case "GET /repos/o/r/pulls/1":
					json.NewEncoder(w).Encode(map[string]any{"head": map[string]string{"sha": reviewTestHead}})
				case "POST /repos/o/r/issues/1/comments":
					w.WriteHeader(201)
					json.NewEncoder(w).Encode(map[string]any{"id": 1, "html_url": "https://example.test/1"})
				case "POST /repos/o/r/pulls/1/reviews":
					var data map[string]any
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&data))
					assert.Equal(t, "APPROVE", data["event"])
					assert.Equal(t, reviewTestHead, data["commit_id"])
					posted = true
					w.WriteHeader(tc.approvalCode)
					w.Write([]byte("{}"))
				case "GET /user":
					w.Write([]byte("{\"login\":\"bot\"}"))
				default:
					w.Write([]byte("[]"))
				}
			}))
			defer srv.Close()
			t.Setenv("GITHUB_API_URL", srv.URL)
			dir := t.TempDir()
			path := filepath.Join(dir, "receipt")
			t.Setenv(reviewReceiptEnv, path)
			data, err := json.Marshal(ReviewResult{Body: "looks good", Action: "approve", HeadSHA: reviewTestHead})
			require.NoError(t, err)
			file := filepath.Join(dir, "review")
			require.NoError(t, os.WriteFile(file, data, 0600))
			cmd := newPostReviewCmd()
			cmd.SetArgs(append([]string{"--repo", "o/r", "--pr", "1", "--result", file, "--token", "test-token"}, tc.args...))
			require.NoError(t, cmd.Execute())
			assert.Equal(t, tc.name != "dry run", posted)
			if !tc.want {
				require.NoFileExists(t, path)
				return
			}
			s := reviewStatus{owner: "o", repo: "r", pr: 1, sha: reviewTestHead, mode: "gate", receipt: path}
			assert.Equal(t, "success", s.result(false, false, false).State)
		})
	}
}

func TestReviewStatusAgentCannotMint(t *testing.T) {
	_, _, err := mintAgentTokenAtLevel(t.Context(), "review", "https://mint.example", "github", "status", ui.New(io.Discard))
	require.ErrorContains(t, err, "reserved for the host")
}

func TestReviewStatusCustomSourceDoesNotLoseGate(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FULLSEND_REVIEW_STATUS_DIR", dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("agents:\n  - name: review\n    source: harness/review.yaml\n"), 0600))
	_, err := dedupReviewStatus("o", "r", reviewDedupResult{})
	require.ErrorContains(t, err, "review source")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("agents:\n  - name: review\n    source: harness/review.yaml\n    harness:\n      commit_status: gate\n"), 0600))
	_, err = dedupReviewStatus("o", "r", reviewDedupResult{})
	require.ErrorContains(t, err, "cannot verify")
}

func TestReviewStatusFailedClaim(t *testing.T) {
	for _, replacement := range []bool{false, true} {
		fc := mockReviewStatus(t)
		previous := forge.CommitStatus{ID: 42, Context: reviewStatusName, State: "success", TargetURL: "old"}
		require.NoError(t, fc.SetCommitStatus(t.Context(), "o", "r", reviewTestHead, previous))
		fc.Errors["SetCommitStatus"] = assert.AnError
		p := ui.New(io.Discard)
		s := startReviewStatus(t.Context(), "review", "github", "https://mint.example", &harness.Harness{Role: "review", CommitStatus: "gate"}, testReviewRun(), p)
		require.NotNil(t, s)
		output, err := os.ReadFile(os.Getenv("GITHUB_OUTPUT"))
		require.NoError(t, err)
		require.Contains(t, string(output), "review_status_prior_success=42")
		delete(fc.Errors, "SetCommitStatus")
		if replacement {
			require.NoError(t, fc.SetCommitStatus(t.Context(), "o", "r", reviewTestHead, forge.CommitStatus{Context: reviewStatusName, State: "pending", TargetURL: "new"}))
		}
		s.complete(t.Context(), true, false, p)
		got, err := fc.GetCommitStatus(t.Context(), "o", "r", reviewTestHead, reviewStatusName)
		require.NoError(t, err)
		if replacement {
			assert.Equal(t, "pending", got.State)
			assert.Equal(t, "new", got.TargetURL)
		} else {
			assert.Equal(t, "error", got.State)
		}
	}
}

func TestReviewStatusRunHandoff(t *testing.T) {
	repoDir := newShallowTestRepo(t)
	useFakeOpenshellRepoDownload(t, "cp -R "+shellQuoteForTest(repoDir)+"/. \"$dest\"/", "")
	fc := mockReviewStatus(t)
	// The real post-review command's receipt is tested separately. Here
	// the post-script stands in for a successful posting subprocess.
	data, err := json.Marshal(reviewReceipt{Repo: "o/r", PR: 1, SHA: reviewTestHead, Action: "approve"})
	require.NoError(t, err)
	script := "#!/bin/sh\nset -eu\nprintf '%s' '" + string(data) + "' > \"$FULLSEND_REVIEW_RECEIPT\"\n"
	dir := writeValidationLoopFullsendDir(t, passingValidationScript, script, 1, "")
	raw, err := os.ReadFile(filepath.Join(dir, "harness", "code.yaml"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "harness", "review.yaml"), bytes.Replace(raw, []byte("role: test"), []byte("role: review"), 1), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("runtime: dummy\nagents:\n  - name: review\n    source: harness/review.yaml\n    harness:\n      commit_status: gate\n"), 0600))
	t.Setenv("REPO_FULL_NAME", "o/r")
	t.Setenv("GITHUB_RUN_ID", "2")
	t.Setenv("GITHUB_ACTIONS", "false")
	t.Setenv("PUSH_TOKEN", "")
	old := statusMintToken
	statusMintToken = func(ctx context.Context, req mintclient.MintRequest) (*mintclient.MintResult, error) {
		if req.Level == "status" {
			return old(ctx, req)
		}
		return &mintclient.MintResult{Token: "ghs_review_token"}, nil
	}
	opts := testReviewRun()
	opts.mintURL = "https://mint.example"
	var out bytes.Buffer
	err = runAgent(t.Context(), "review", dir, t.TempDir(), repoDir, fakeSandboxBinary(t), nil, false, "", "github", "", resolveFlags{maxDepth: 10, maxResources: 50}, opts, ui.New(&out), false, runOverrideFlags{})
	require.NoError(t, err, out.String())
	status, err := fc.GetCommitStatus(t.Context(), "o", "r", reviewTestHead, reviewStatusName)
	require.NoError(t, err)
	require.NotNil(t, status, out.String())
	assert.Equal(t, "success", status.State, out.String())

	// A gate must not run the agent on an unclaimed status.
	fc.Errors["GetCommitStatus"] = assert.AnError
	err = runAgent(t.Context(), "review", dir, t.TempDir(), repoDir, fakeSandboxBinary(t), nil, false, "", "github", "", resolveFlags{maxDepth: 10, maxResources: 50}, opts, ui.New(&out), false, runOverrideFlags{})
	require.ErrorContains(t, err, "cannot start a gated review")
}

// Recheck the last status at the HTTP boundary before a retry.
type guardedStatusClient struct {
	*forge.FakeClient
	beforeWrite func()
}

func (c guardedStatusClient) SetCommitStatus(ctx context.Context, owner, repo, sha string, status forge.CommitStatus) error {
	if err := forge.RetryGuard(ctx)(ctx); err != nil {
		return err
	}
	// Simulate a change after a failed POST, before the retry guard runs again.
	c.beforeWrite()
	return c.FakeClient.SetCommitStatus(ctx, owner, repo, sha, status)
}

func TestReviewStatusDismissedDuringWriteRetry(t *testing.T) {
	fc := mockReviewStatus(t)
	s := startTestReviewClaim(t)
	defer os.RemoveAll(filepath.Dir(s.receipt))
	c := guardedStatusClient{fc, func() { fc.PRReviews["o/r/1"][0].State = "DISMISSED" }}
	require.NoError(t, s.finish(t.Context(), c, s.status("success", "approved")))
	got, err := fc.GetCommitStatus(t.Context(), "o", "r", s.sha, reviewStatusName)
	require.NoError(t, err)
	require.Equal(t, "error", got.State)
}

func TestReviewStatusDedupRole(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FULLSEND_REVIEW_STATUS_DIR", dir)
	t.Setenv("FULLSEND_REVIEW_HEAD_SHA", reviewTestHead)
	t.Setenv("FULLSEND_REVIEW_MINT_URL", "https://mint.example")
	fc, _, _ := newValidReviewDedupFixture(t)
	d := decideReviewDedup(t.Context(), fc, "o", "r", 1, "fullsend-ai", "client")
	require.NotNil(t, d.Approval)
	set := func(file, setting string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte("agents:\n  - name: review\n    harness:\n      "+setting+"\n"), 0600))
	}
	set("config.base.yaml", "role: coder")
	set("config.yaml", "commit_status: gate")
	check, err := dedupReviewStatus("o", "r", d)
	require.Nil(t, check)
	require.Error(t, err)
	set("config.yaml", "role: review\n      commit_status: gate")
	check, err = dedupReviewStatus("o", "r", d)
	require.NoError(t, err)
	require.NotNil(t, check)
	set("config.yaml", "commit_status: off")
	check, err = dedupReviewStatus("o", "r", d)
	require.NoError(t, err)
	require.Nil(t, check)
}

func TestReviewStatusRetryGuard(t *testing.T) {
	ctx := t.Context()
	fc := forge.NewFakeClient()
	s := reviewStatus{owner: "o", repo: "r", sha: reviewTestHead, target: "first"}
	first := s.status("pending", "running")
	first.CreatedAt = "2026-01-01T00:00:00Z"
	replacement := first
	replacement.TargetURL = "other"
	c := guardedStatusClient{fc, func() {}}
	require.NoError(t, s.setGuarded(ctx, c, nil, first))
	c.beforeWrite = func() { require.NoError(t, fc.SetCommitStatus(ctx, "o", "r", s.sha, replacement)) }
	require.ErrorContains(t, s.finish(ctx, c, s.status("success", "approved")), "changed")
	current, err := fc.GetCommitStatus(ctx, "o", "r", s.sha, reviewStatusName)
	require.NoError(t, err)
	require.Equal(t, replacement, *current)
	c.beforeWrite = func() { fc.Errors["GetCommitStatus"] = assert.AnError }
	require.ErrorIs(t, s.setGuarded(ctx, c, current, first), assert.AnError)
}

func TestReviewStatusOutputFailure(t *testing.T) {
	t.Setenv("GITHUB_OUTPUT", t.TempDir())
	var log bytes.Buffer
	reviewStatusOutput("review_status_sha", reviewTestHead, ui.New(&log))
	assert.Contains(t, log.String(), "Could not record review status")
}

type firstStatusReadFails struct {
	*forge.FakeClient
	failed bool
}

func (c *firstStatusReadFails) GetCommitStatus(ctx context.Context, owner, repo, sha, name string) (*forge.CommitStatus, error) {
	if !c.failed {
		c.failed = true
		return nil, assert.AnError
	}
	return c.FakeClient.GetCommitStatus(ctx, owner, repo, sha, name)
}

func TestReviewStatusRecoversInitialLookup(t *testing.T) {
	fc := mockReviewStatus(t)
	old := forge.CommitStatus{Context: reviewStatusName, State: forge.StatusSuccess, ID: 4, TargetURL: "older-run"}
	require.NoError(t, fc.SetCommitStatus(t.Context(), "o", "r", reviewTestHead, old))
	client := &firstStatusReadFails{FakeClient: fc}
	statusNewForgeClientFn = func(string) forge.Client { return client }
	s := startReviewStatus(t.Context(), "review", "github", "https://mint.example", &harness.Harness{Role: "review", CommitStatus: "gate"}, testReviewRun(), ui.New(io.Discard))
	require.NotNil(t, s)
	require.True(t, client.failed)
	require.False(t, s.startFailed)
	require.Equal(t, int64(4), s.priorSuccessID)
	v := ReviewResult{HeadSHA: reviewTestHead, Action: "request-changes"}
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	require.NoError(t, recordReviewReceipt(s.receipt, "o/r", 1, string(raw), v))
	require.NoError(t, s.complete(t.Context(), false, false, ui.New(io.Discard)))
	current, err := fc.GetCommitStatus(t.Context(), "o", "r", reviewTestHead, reviewStatusName)
	require.NoError(t, err)
	require.Equal(t, forge.StatusFailure, current.State)
}

func TestReviewStatusUnknownOwner(t *testing.T) {
	for _, tc := range []struct{ name, submitted, want string }{
		{"later change request", "2026-12-20T09:00:01Z", forge.StatusFailure},
		{"same second", "2026-12-20T09:00:00Z", forge.StatusSuccess},
		{"later success", "2026-12-20T08:59:59Z", forge.StatusSuccess},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := mockReviewStatus(t)
			green := forge.CommitStatus{ID: 7, Context: reviewStatusName, State: forge.StatusSuccess, TargetURL: "other", CreatedAt: "2026-12-20T09:00:00Z"}
			require.NoError(t, fc.SetCommitStatus(t.Context(), "o", "r", reviewTestHead, green))
			fc.PRReviews["o/r/1"][0].State = "CHANGES_REQUESTED"
			fc.PRReviews["o/r/1"][0].SubmittedAt = tc.submitted
			s := reviewStatus{owner: "o", repo: "r", pr: 1, sha: reviewTestHead, mintURL: "https://mint.example", target: "this-run", mode: "gate", startFailed: true}
			err := s.complete(t.Context(), true, false, ui.New(io.Discard))
			if tc.want == forge.StatusSuccess {
				require.ErrorContains(t, err, "could not establish")
				require.NoFileExists(t, os.Getenv("GITHUB_OUTPUT"))
			} else {
				require.NoError(t, err)
			}
			got, err := fc.GetCommitStatus(t.Context(), "o", "r", reviewTestHead, reviewStatusName)
			require.NoError(t, err)
			require.Equal(t, tc.want, got.State)
		})
	}
}
