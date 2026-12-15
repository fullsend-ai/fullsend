package statuscomment

import (
	"context"
	"fmt"
	"strings"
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

// The separate-completion path's start-comment cleanup (#9335), which
// applies to every agent, not only review runs: a non-review agent whose
// run was pushed past its start by other activity posts a separate
// completion, and its start comment must not survive in a non-terminal
// state — reconcile-status takes the first comment carrying the run
// marker and would rewrite the thread of a successfully completed run as
// interrupted.

func TestPostCompletion_SeparateCompletion_NonReviewAgentDeletesStartComment(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Coding issue"))

	// A human comment pushes past the start; the agent posts no result.
	fc.IssueComments["org/repo/7"] = append(fc.IssueComments["org/repo/7"], forge.IssueComment{
		ID:     9999,
		Body:   "Taking a look meanwhile",
		Author: "some-human",
	})

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Coding issue", "success"))

	// The separate completion is posted and the start comment removed, so
	// no comment carrying the run marker stays non-terminal.
	require.Equal(t, []int{1}, fc.DeletedComments,
		"every agent reaching the separate-completion path removes its start comment")
	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 2)
	assert.Equal(t, 9999, comments[0].ID, "the human's comment stays untouched")
	assert.Contains(t, comments[1].Body, "Finished Coding issue")
	for _, c := range comments {
		if strings.Contains(c.Body, "<!-- fullsend:agent-status:run-42 -->") {
			assert.Contains(t, c.Body, "<!-- fullsend:status:terminal -->",
				"every comment carrying the run's marker must be terminal")
		}
	}

	// ReconcileOrphaned over the same thread therefore changes nothing: the
	// first comment carrying the run marker is the terminal completion, so
	// no interrupted rewrite happens for the successful run.
	tc := tracker.NewForgeClient(fc)
	require.NoError(t, ReconcileOrphaned(context.Background(), tc, "org/repo", 7,
		"run-42", "https://ci/run/42", "a1b2c3d4e5f6789", ReasonTerminated,
		"enabled", "success", false, "Coding issue", ReconcileOptions{}))
	after := fc.IssueComments["org/repo/7"]
	require.Len(t, after, 2, "reconcile must not rewrite or add anything")
	assert.Equal(t, comments[1].Body, after[1].Body,
		"the terminal completion must not be rewritten as interrupted")
	assert.Empty(t, fc.UpdatedComments)
}

// TestPostCompletion_SeparateCompletion_DeleteFails_FinalizesStartComment
// pins the separate-completion branch's delete-failure fallback: a review
// run whose start comment cannot be removed after posting a separate
// completion finalizes the start comment in place, upholding the same
// no-non-terminal-marker invariant as the merge branch's fallbacks.
func TestPostCompletion_SeparateCompletion_DeleteFails_FinalizesStartComment(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)
	n.SetPreferredResultMarker("<!-- fullsend:review-agent -->")

	require.NoError(t, n.PostStart(context.Background(), "Reviewing pull request"))
	// A human comment pushes the run past its start; no comment carries
	// the preferred review marker, so the separate-completion rule runs.
	fc.IssueComments["org/repo/7"] = append(fc.IssueComments["org/repo/7"], forge.IssueComment{
		ID:     9998,
		Body:   "Question about the diff",
		Author: "some-human",
	})

	fc.Errors = map[string]error{"DeleteIssueComment": fmt.Errorf("api down")}

	var warnings []string
	n.SetWarnFunc(func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Reviewing pull request", "success"))

	// The delete failed, so the start comment was finalized in place: the
	// run still ends with no non-terminal marker.
	require.Len(t, fc.UpdatedComments, 1)
	assert.Equal(t, 1, fc.UpdatedComments[0].CommentID)
	assert.Contains(t, fc.UpdatedComments[0].Body, "Finished Reviewing pull request")
	assert.Contains(t, fc.UpdatedComments[0].Body, "<!-- fullsend:status:terminal -->")
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "failed to delete start comment after posting a separate completion")

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 3,
		"the human's comment, the finalized start and the separate completion remain")
	for _, c := range comments {
		if strings.Contains(c.Body, "<!-- fullsend:agent-status:run-42 -->") {
			assert.Contains(t, c.Body, "<!-- fullsend:status:terminal -->",
				"every comment carrying the run's marker must be terminal")
		}
	}
}

// TestPostCompletion_SuppressedStartWithResult_PostsSeparateCompletion
// pins the suppressed-start path documented on PostCompletionWithDetail: a
// run whose start comment is suppressed cannot merge into its posted
// result — the completion posts separately and the result stays exactly as
// posted.
func TestPostCompletion_SuppressedStartWithResult_PostsSeparateCompletion(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "disabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Working"))
	result, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7,
		"<!-- fullsend:triage-agent -->\n**Triage complete**")
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Working", "success"))

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 2)
	assert.Equal(t, result.ID, comments[0].ID)
	assert.Equal(t, "<!-- fullsend:triage-agent -->\n**Triage complete**", comments[0].Body,
		"a run with a suppressed start never rewrites its posted result")
	assert.Contains(t, comments[1].Body, "Finished Working")
	assert.Contains(t, comments[1].Body, "<!-- fullsend:status:terminal -->",
		"the separate completion carries the terminal record")
	assert.Empty(t, fc.UpdatedComments, "nothing is merged when no start comment exists")
	assert.Empty(t, fc.DeletedComments)
}

// The separate-completion cleanup's missing-start cases (#9335): a start
// comment deleted externally before the run completes is nothing to clean
// up. The completion posts, the call returns nil and the reaction swaps,
// as this path did before the merge — a failed cleanup here would log a
// failed completion for a run that completed and leave the trigger
// wearing its in-progress reaction.

func TestPostCompletion_SeparateCompletion_StartCommentGone(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment:  config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
		Reaction: config.ReactionNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Coding issue"))
	require.Len(t, fc.AddedReactions, 1)

	// The start comment is deleted externally before the run completes; a
	// human comment is all that remains on the thread.
	fc.IssueComments["org/repo/7"] = []forge.IssueComment{
		{ID: 9997, Body: "Removed the stale status comment", Author: "some-human"},
	}

	var warnings []string
	n.SetWarnFunc(func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Coding issue", "success"),
		"a missing start comment must not fail the completion")

	// The completion posted as its own comment and nothing was deleted or
	// rewritten: there was no start comment left to clean up.
	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 2)
	assert.Equal(t, 9997, comments[0].ID, "the human's comment stays untouched")
	assert.Contains(t, comments[1].Body, "Finished Coding issue")
	assert.Contains(t, comments[1].Body, "<!-- fullsend:status:terminal -->",
		"the separate completion carries the terminal record")
	assert.Empty(t, fc.DeletedComments)
	assert.Empty(t, fc.UpdatedComments)

	// The reaction still swapped, as this path did before the merge.
	require.Len(t, fc.DeletedReactions, 1, "the start reaction is removed")
	require.Len(t, fc.AddedReactions, 2)
	assert.Equal(t, "+1", fc.AddedReactions[1].Content)

	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "not found on timeline")
}

func TestPostCompletion_SeparateCompletion_DeleteNotFound_ContinuesToReactionSwap(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment:  config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
		Reaction: config.ReactionNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Coding issue"))

	// A human comment pushes the run past its start; the agent posts no
	// result, so the separate-completion rule runs.
	fc.IssueComments["org/repo/7"] = append(fc.IssueComments["org/repo/7"], forge.IssueComment{
		ID:     9996,
		Body:   "Taking a look meanwhile",
		Author: "some-human",
	})

	// The start comment is deleted between the timeline read and the
	// cleanup delete: not-found is nothing to clean up.
	fc.Errors = map[string]error{"DeleteIssueComment": fmt.Errorf("delete comment 1: %w", forge.ErrNotFound)}

	var warnings []string
	n.SetWarnFunc(func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Coding issue", "success"),
		"a start comment that vanished mid-cleanup must not fail the completion")

	// The completion posted, the fallback finalize never ran (there was
	// nothing to finalize), and the reaction swapped.
	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 3, "the human's comment, the start and the completion remain")
	assert.Contains(t, comments[2].Body, "Finished Coding issue")
	assert.Empty(t, fc.UpdatedComments,
		"not-found from the delete skips the in-place fallback: there is nothing to finalize")
	require.Len(t, fc.DeletedReactions, 1)
	require.Len(t, fc.AddedReactions, 2)
	assert.Equal(t, "+1", fc.AddedReactions[1].Content)

	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "already gone before its cleanup")
}

// TestPostCompletion_MergeDeleteNotFound_ContinuesToReactionSwap is the
// merge branch's sibling of the separate-completion case above (#9335):
// the start comment is already gone when the cleanup delete runs after a
// successful merge — not-found is nothing to clean up, so the merged
// result stands, the run's status is not failed and the reaction swaps.
func TestPostCompletion_MergeDeleteNotFound_ContinuesToReactionSwap(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment:  config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
		Reaction: config.ReactionNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Triaging issue"))
	result, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7,
		"<!-- fullsend:triage-agent -->\n**Triage complete**\n\n- P1: parser drops unknown flags")
	require.NoError(t, err)

	// The start comment is deleted externally between the timeline read
	// and the cleanup delete: not-found is nothing to clean up.
	fc.Errors = map[string]error{"DeleteIssueComment": fmt.Errorf("delete comment 1: %w", forge.ErrNotFound)}

	var warnings []string
	n.SetWarnFunc(func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Triaging issue", "success"),
		"a start comment that vanished after the merge must not fail the completion")

	// The merged result stands with the terminal status; the start
	// comment (which the fake still holds, its delete having answered
	// not-found) was never finalized in place, and the reaction swapped.
	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 2, "the start comment and the merged result remain in the fake")
	byID := make(map[int]forge.IssueComment, len(comments))
	for _, c := range comments {
		byID[c.ID] = c
	}
	start := byID[fakeForgeCommentID(t, n.startCommentID)]
	assert.Contains(t, start.Body, "Started 2:34 PM UTC",
		"not-found from the delete skips the in-place fallback: the start keeps its start body")
	assert.NotContains(t, start.Body, "Finished Triaging issue")
	merged := byID[result.ID].Body
	assert.Contains(t, merged, "**Triage complete**")
	assert.Contains(t, merged, "Finished Triaging issue")
	assert.Contains(t, merged, "<!-- fullsend:status:terminal -->")
	require.Len(t, fc.UpdatedComments, 1,
		"only the result comment was rewritten; not-found from the delete skips the in-place fallback")
	require.Len(t, fc.DeletedReactions, 1)
	require.Len(t, fc.AddedReactions, 2)
	assert.Equal(t, "+1", fc.AddedReactions[1].Content)

	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "already gone after the merge")
}
