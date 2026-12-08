package statuscomment

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// The merge branch's two error fallbacks (#9335): when the merged-result
// rewrite fails, and when the start comment cannot be deleted after a
// successful merge, the start comment is finalized in place. A
// non-terminal marker left behind is resurrected by reconcile-status as a
// false interrupted status, next to the terminal comment the run just
// wrote — so the fallback must always leave the start comment terminal.

// failOnceUpdateClient fails the first UpdateComment call — the merged
// result rewrite — and passes every later call through, so the fallback
// can be observed against a working API.
type failOnceUpdateClient struct {
	tracker.Client
	failed bool
}

func (c *failOnceUpdateClient) UpdateComment(ctx context.Context, project string, number int, commentID string, body tracker.Body) error {
	if !c.failed {
		c.failed = true
		return fmt.Errorf("api rate limited")
	}
	return c.Client.UpdateComment(ctx, project, number, commentID, body)
}

func TestPostCompletion_MergeRewriteFails_FinalizesStartComment(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n := New(&failOnceUpdateClient{Client: tracker.NewForgeClient(fc)}, cfg,
		"org/repo", 7, "https://ci/run/42", "a1b2c3d4e5f6789", "run-42")
	n.now = fixedTime

	require.NoError(t, n.PostStart(context.Background(), "Triaging issue"))
	result, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7,
		"<!-- fullsend:triage-agent -->\n**Triage complete**")
	require.NoError(t, err)

	var warnings []string
	n.SetWarnFunc(func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Triaging issue", "success"))

	// The rewrite failed and the start comment was finalized in its place,
	// so no non-terminal marker of the run survives.
	require.Len(t, fc.UpdatedComments, 1)
	assert.Equal(t, 1, fc.UpdatedComments[0].CommentID)
	assert.Contains(t, fc.UpdatedComments[0].Body, "Finished Triaging issue")
	assert.Contains(t, fc.UpdatedComments[0].Body, "<!-- fullsend:status:terminal -->")
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "failed to rewrite the result comment")

	// The result comment is untouched and nothing was deleted: the run
	// ends as two comments rather than a half-merged one.
	assert.Empty(t, fc.DeletedComments)
	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 2)
	assert.Equal(t, result.ID, comments[1].ID)
	assert.Equal(t, "<!-- fullsend:triage-agent -->\n**Triage complete**", comments[1].Body,
		"the result must stay exactly as posted when the rewrite fails")
}

func TestPostCompletion_MergeDeleteFails_FinalizesStartComment(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Triaging issue"))
	result, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7,
		"<!-- fullsend:triage-agent -->\n**Triage complete**")
	require.NoError(t, err)

	fc.Errors = map[string]error{"DeleteIssueComment": fmt.Errorf("api down")}

	var warnings []string
	n.SetWarnFunc(func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Triaging issue", "success"))

	// The result was merged...
	require.Len(t, fc.UpdatedComments, 2)
	assert.Equal(t, result.ID, fc.UpdatedComments[0].CommentID)
	assert.Contains(t, fc.UpdatedComments[0].Body, "Triage complete")
	assert.Contains(t, fc.UpdatedComments[0].Body, "Finished Triaging issue")
	// ...and, the delete failing, the start comment was finalized too, so
	// no non-terminal marker of the run survives for reconcile-status.
	assert.Equal(t, 1, fc.UpdatedComments[1].CommentID)
	assert.Contains(t, fc.UpdatedComments[1].Body, "Finished Triaging issue")
	assert.Contains(t, fc.UpdatedComments[1].Body, "<!-- fullsend:status:terminal -->")
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "failed to delete start comment")

	// Both comments remain — the delete failed — and both are terminal.
	assert.Len(t, fc.IssueComments["org/repo/7"], 2)
}
