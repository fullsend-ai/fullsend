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
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// A merged result comment with nothing to report in the run details — no
// commit, no workflow run link, no runtime/model/cost — leaves the
// <details> section out entirely (#9335: "Leave out empty sections").
func TestPostCompletion_MergedResultOmitsEmptyRunDetails(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	n := New(tracker.NewForgeClient(fc), cfg, "org/repo", 7, "", "", "run-42")
	n.now = fixedTime

	require.NoError(t, n.PostStart(context.Background(), "Triaging issue"))
	_, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7,
		"<!-- fullsend:triage-agent -->\nResult body")
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Triaging issue", "success"))

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1, "one comment per run")
	body := comments[0].Body
	assert.Contains(t, body, "Finished Triaging issue")
	assert.Contains(t, body, "Result body")
	assert.NotContains(t, body, "<details", "no run-details section when there is nothing to report")
	assert.NotContains(t, body, "Run details")
}

// Cancellation guidance stays visible in a merged result comment — it is
// reader-facing retry instruction, not run detail, so it sits outside the
// fold.
func TestPostCompletion_MergedResultKeepsCancellationGuidanceVisible(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)
	n.SetCancellationGuidance("If no review is queued or running, comment `/fs-review` to retry.")

	require.NoError(t, n.PostStart(context.Background(), "Reviewing this PR"))
	_, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7,
		"<!-- fullsend:review-agent -->\nReview findings")
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Reviewing this PR", "cancelled"))

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1, "one comment per run")
	body := comments[0].Body
	assert.Contains(t, body, "⚠️ Cancelled")
	assert.Contains(t, body, "Review findings")

	// The guidance must render with the details collapsed: it stands after
	// the closing </details> tag, not inside the fold.
	closeIdx := strings.LastIndex(body, "</details>")
	require.NotEqual(t, -1, closeIdx, "the run-details section must be closed")
	assert.Contains(t, body[closeIdx:], "If no review is queued", "guidance sits outside the fold")
}
