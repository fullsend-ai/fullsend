package statuscomment

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
)

// The review run's merge target (#9335). A review posts several result
// comments after the start — the risk assessment, the review itself, the
// open-threads summary — so the first-result rule would merge the status
// into the risk assessment, which is not the run's result. A run with a
// preferred result marker (the review run sets the review marker) merges
// into the comment carrying that marker and leaves the others exactly as
// posted; every other agent keeps the first-result rule.

const (
	testRiskAssessmentBody = "<!-- fullsend:risk-assessment -->\n**Risk assessment**\n\nLow risk: two-line fix with a frozen test."
	testReviewResultBody   = "<!-- fullsend:review-agent -->\n**Review findings**\n\n- high: the parser drops unknown flags"
	testOpenThreadsBody    = "<!-- fullsend:review-open-threads -->\n**Open threads**\n\n- none"
	testPreferredMarker    = "<!-- fullsend:review-agent -->"
	// reviewRunMarkerBase is the base form of the separate run marker the
	// review door posts beside the plain review marker in CI
	// (cli.reviewRunIDMarkerBase); scoped with a run ID it names the run a
	// comment was posted under (#9335).
	reviewRunMarkerBase = "<!-- fullsend:review-run -->"
)

// postReviewRunResults posts the review run's three result comments after
// the start, in posting order, and returns them.
func postReviewRunResults(t *testing.T, fc *forge.FakeClient) (risk, review, openThreads *forge.IssueComment) {
	t.Helper()
	risk, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7, testRiskAssessmentBody)
	require.NoError(t, err)
	review, err = fc.CreateIssueComment(context.Background(), "org", "repo", 7, testReviewResultBody)
	require.NoError(t, err)
	openThreads, err = fc.CreateIssueComment(context.Background(), "org", "repo", 7, testOpenThreadsBody)
	require.NoError(t, err)
	return risk, review, openThreads
}

// TestPostCompletion_ReviewRun_MergesIntoReviewComment pins the review
// ordering: the status merges into the review comment — not the risk
// assessment posted before it — and the risk assessment and open-threads
// comments are left exactly as posted.
func TestPostCompletion_ReviewRun_MergesIntoReviewComment(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)
	n.SetPreferredResultMarker(testPreferredMarker)

	require.NoError(t, n.PostStart(context.Background(), "Reviewing pull request"))
	risk, review, openThreads := postReviewRunResults(t, fc)

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Reviewing pull request", "success"))

	// The start comment is gone and the three result comments remain:
	// risk assessment and open threads untouched, the review rewritten to
	// carry the status.
	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 3,
		"the start comment is deleted and the review run's three result comments remain")
	assert.Equal(t, risk.ID, comments[0].ID)
	assert.Equal(t, review.ID, comments[1].ID)
	assert.Equal(t, openThreads.ID, comments[2].ID,
		"the merged comment stays in its posted position on the timeline")

	assert.Equal(t, testRiskAssessmentBody, comments[0].Body,
		"the risk assessment must be left exactly as posted")
	assert.Equal(t, testOpenThreadsBody, comments[2].Body,
		"the open-threads comment must be left exactly as posted")

	merged := comments[1].Body
	assert.Contains(t, merged, "**Review findings**", "the review body must be in the merged comment")
	assert.Contains(t, merged, "- high: the parser drops unknown flags")
	assert.Contains(t, merged, "Finished Reviewing pull request")
	assert.Contains(t, merged, "✅ Success")
	assert.Contains(t, merged, "<!-- fullsend:agent-status:run-42 -->")
	assert.Contains(t, merged, "<!-- fullsend:status:terminal -->")
	assert.Contains(t, merged, testPreferredMarker, "the review marker must survive the merge")
}

// TestPostCompletion_ReviewRun_NoReviewComment_PostsSeparateCompletion
// pins the no-match case: a review run whose review comment failed to post
// never merges into one of its other comments — the risk assessment stays
// as posted and the completion takes the no-result path. The start comment
// is removed with it, so no non-terminal marker of the run survives for
// reconcile-status to report as interrupted.
func TestPostCompletion_ReviewRun_NoReviewComment_PostsSeparateCompletion(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)
	n.SetPreferredResultMarker(testPreferredMarker)

	require.NoError(t, n.PostStart(context.Background(), "Reviewing pull request"))
	risk, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7, testRiskAssessmentBody)
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Reviewing pull request", "success"))

	// No comment carries the preferred marker, so nothing is rewritten:
	// the risk assessment keeps its posted body and a fresh completion
	// comment is posted (rule 3 — other activity pushed past the start).
	// The start comment is deleted, so the run's marker survives only on
	// the terminal completion comment.
	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 2,
		"the risk assessment and a new completion comment remain; the start comment is deleted")
	assert.Equal(t, risk.ID, comments[0].ID)
	assert.Equal(t, testRiskAssessmentBody, comments[0].Body,
		"the risk assessment must not be rewritten when no review comment was posted")
	assert.Contains(t, comments[1].Body, "Finished Reviewing pull request")
	assert.Contains(t, comments[1].Body, "<!-- fullsend:status:terminal -->")
	// Assert directly that the completion comment carries the run marker:
	// without this, the invariant loop below only asserts inside a marker
	// condition and would pass vacuously if the marker were missing.
	assert.Contains(t, comments[1].Body, "<!-- fullsend:agent-status:run-42 -->",
		"the completion comment must carry the run marker")
	for _, c := range comments {
		if strings.Contains(c.Body, "<!-- fullsend:agent-status:run-42 -->") {
			assert.Contains(t, c.Body, "<!-- fullsend:status:terminal -->",
				"every comment carrying the run's marker must be terminal")
		}
	}
}

// TestPostCompletion_OtherAgents_KeepFirstResultRule pins the contrast:
// without a preferred result marker, the same posting order merges into
// the first non-status comment — the risk assessment — as before.
func TestPostCompletion_OtherAgents_KeepFirstResultRule(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Reviewing pull request"))
	risk, review, openThreads := postReviewRunResults(t, fc)

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Reviewing pull request", "success"))

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 3,
		"the start comment is deleted and the run's three result comments remain")
	assert.Equal(t, risk.ID, comments[0].ID,
		"the first non-status comment — the risk assessment — is the result for a run without a preferred marker")
	assert.Equal(t, review.ID, comments[1].ID)
	assert.Equal(t, openThreads.ID, comments[2].ID)
	assert.Contains(t, comments[0].Body, "Finished Reviewing pull request",
		"the first result absorbs the status")
	assert.Contains(t, comments[0].Body, "**Risk assessment**",
		"the first result's body is kept in the merged comment")
	assert.Equal(t, testReviewResultBody, comments[1].Body,
		"the review comment is left as posted: it is not the result without a preferred marker")
	assert.Equal(t, testOpenThreadsBody, comments[2].Body)
}
