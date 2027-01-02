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
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

func fixedTime() time.Time {
	return time.Date(2026, 6, 3, 14, 34, 0, 0, time.UTC)
}

func newTestNotifier(fc *forge.FakeClient, cfg config.StatusNotificationConfig) (*Notifier, *forge.FakeClient) {
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	tc := tracker.NewForgeClient(fc)
	n := New(tc, cfg, "org/repo", 7, "https://ci/run/42", "a1b2c3d4e5f6789", "run-42")
	n.now = fixedTime
	return n, fc
}

func TestPostStart_CommentEnabled(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Reviewing this PR")
	require.NoError(t, err)

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1)
	assert.Contains(t, comments[0].Body, "<!-- fullsend:agent-status:run-42 -->")
	assert.Contains(t, comments[0].Body, "🤖 Reviewing this PR · Started 2:34 PM UTC")
	assert.Contains(t, comments[0].Body, "Commit: `a1b2c3d`")
	assert.Contains(t, comments[0].Body, "[View workflow run →](https://ci/run/42)")
}

func TestPostStart_CommentDisabled(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "disabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working on issue")
	require.NoError(t, err)

	assert.Empty(t, fc.IssueComments)
}

func TestPostStart_DefaultEnabled(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)

	assert.Len(t, fc.IssueComments["org/repo/7"], 1)
}

func TestPostCompletion_EditInPlace(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Reviewing this PR")
	require.NoError(t, err)
	require.Equal(t, "1", n.startCommentID)

	completionTime := fixedTime().Add(7 * time.Minute)
	n.now = func() time.Time { return completionTime }

	err = n.PostCompletion(context.Background(), "Reviewing this PR", "success")
	require.NoError(t, err)

	require.Len(t, fc.UpdatedComments, 1)
	assert.Equal(t, 1, fc.UpdatedComments[0].CommentID)
	assert.Contains(t, fc.UpdatedComments[0].Body, "Finished Reviewing this PR")
	assert.Contains(t, fc.UpdatedComments[0].Body, "✅ Success")
	assert.Contains(t, fc.UpdatedComments[0].Body, "Started 2:34 PM UTC")
	assert.Contains(t, fc.UpdatedComments[0].Body, "Completed 2:41 PM UTC")
}

func TestPostCompletion_NewComment_WhenInterveningHumanActivity(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Triaging issue")
	require.NoError(t, err)

	// Simulate a human comment (different author than the bot).
	fc.IssueComments["org/repo/7"] = append(fc.IssueComments["org/repo/7"], forge.IssueComment{
		ID:     9999,
		Body:   "A human comment",
		Author: "some-human",
	})

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	err = n.PostCompletion(context.Background(), "Triaging issue", "success")
	require.NoError(t, err)

	assert.Empty(t, fc.UpdatedComments, "should post new comment when non-bot activity intervenes")
	// The separate completion removes the start comment (#9335), so the
	// thread keeps the human's comment and the terminal completion only.
	require.Equal(t, []int{1}, fc.DeletedComments)

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 2)
	assert.Contains(t, comments[1].Body, "Finished Triaging issue")
}

func TestPostCompletion_MergesIntoResultComment_WhenAgentPostedOutput(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Triaging issue")
	require.NoError(t, err)

	// Agent posts its own output (same bot author, no status marker).
	fc.CreateIssueComment(context.Background(), "org", "repo", 7, "<!-- fullsend:triage-agent -->\nTriage result here")

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	err = n.PostCompletion(context.Background(), "Triaging issue", "success")
	require.NoError(t, err)

	// The result absorbs the status (#9335): the agent's comment is the one
	// rewritten, carrying the terminal status and the folded run details.
	require.Len(t, fc.UpdatedComments, 1)
	assert.Equal(t, 2, fc.UpdatedComments[0].CommentID)
	assert.Contains(t, fc.UpdatedComments[0].Body, "Finished Triaging issue")
	assert.Contains(t, fc.UpdatedComments[0].Body, "Triage result here")
	assert.Contains(t, fc.UpdatedComments[0].Body, "<!-- fullsend:triage-agent -->")

	// The start comment is deleted: one comment per run.
	require.Equal(t, []int{1}, fc.DeletedComments)
	comments := fc.IssueComments["org/repo/7"]
	assert.Len(t, comments, 1)
}

func TestPostCompletion_MergesIntoResultComment_WhenAgentAndHumanPosted(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Reviewing this PR")
	require.NoError(t, err)

	// Human comments, then agent posts output.
	fc.IssueComments["org/repo/7"] = append(fc.IssueComments["org/repo/7"], forge.IssueComment{
		ID:     9999,
		Body:   "Human question here",
		Author: "some-human",
	})
	agentComment, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7, "<!-- fullsend:review-agent -->\nReview findings")
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(7 * time.Minute) }
	err = n.PostCompletion(context.Background(), "Reviewing this PR", "success")
	require.NoError(t, err)

	// Agent posted output → merge into it, even though a human also commented;
	// the human's comment stays untouched and the start comment is deleted.
	require.Len(t, fc.UpdatedComments, 1)
	assert.Equal(t, agentComment.ID, fc.UpdatedComments[0].CommentID)
	assert.Contains(t, fc.UpdatedComments[0].Body, "Finished Reviewing this PR")
	assert.Contains(t, fc.UpdatedComments[0].Body, "Review findings")
	require.Equal(t, []int{1}, fc.DeletedComments)

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 2)
	assert.Equal(t, 9999, comments[0].ID, "the human's comment stays first and untouched")
	assert.Equal(t, agentComment.ID, comments[1].ID)
}

func TestPostCompletion_Cancelled(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)
	require.Len(t, fc.IssueComments["org/repo/7"], 1)

	completionTime := fixedTime().Add(2 * time.Minute)
	n.now = func() time.Time { return completionTime }

	err = n.PostCompletion(context.Background(), "Working", "cancelled")
	require.NoError(t, err)

	assert.Empty(t, fc.DeletedComments, "should update, not delete")
	require.Len(t, fc.UpdatedComments, 1)
	assert.Equal(t, 1, fc.UpdatedComments[0].CommentID)
	assert.Contains(t, fc.UpdatedComments[0].Body, "Finished Working")
	assert.Contains(t, fc.UpdatedComments[0].Body, "⚠️ Cancelled")
}

func TestPostCompletion_Skipped(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)
	require.Len(t, fc.IssueComments["org/repo/7"], 1)

	completionTime := fixedTime().Add(2 * time.Minute)
	n.now = func() time.Time { return completionTime }

	err = n.PostCompletion(context.Background(), "Working", "skipped")
	require.NoError(t, err)

	require.Len(t, fc.UpdatedComments, 1)
	assert.Contains(t, fc.UpdatedComments[0].Body, "Finished Working")
	assert.Contains(t, fc.UpdatedComments[0].Body, "⏭️ Skipped")
}

func TestAllDisabled_NoAPICalls(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "disabled", Completion: "disabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(time.Minute) }
	err = n.PostCompletion(context.Background(), "Working", "success")
	require.NoError(t, err)

	assert.Empty(t, fc.IssueComments)
	assert.Empty(t, fc.UpdatedComments)
}

func TestRunURL_Omitted(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{}
	tc := tracker.NewForgeClient(fc)
	n := New(tc, cfg, "org/repo", 7, "", "abc123", "run-1")
	n.now = fixedTime

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)

	body := fc.IssueComments["org/repo/7"][0].Body
	assert.NotContains(t, body, "View workflow run")
	assert.Contains(t, body, "Commit: `abc123`")
}

func TestSHA_Omitted(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{}
	tc := tracker.NewForgeClient(fc)
	n := New(tc, cfg, "org/repo", 7, "https://ci/run/1", "", "run-1")
	n.now = fixedTime

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)

	body := fc.IssueComments["org/repo/7"][0].Body
	assert.NotContains(t, body, "Commit:")
	assert.Contains(t, body, "[View workflow run →](https://ci/run/1)")
}

func TestPostCompletion_Failure(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Coding issue #42")
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(10 * time.Minute) }
	err = n.PostCompletion(context.Background(), "Coding issue #42", "failure")
	require.NoError(t, err)

	require.Len(t, fc.UpdatedComments, 1)
	assert.Contains(t, fc.UpdatedComments[0].Body, "❌ Failure")
}

func TestPostCompletionWithDetail_FailureShowsErrorMessage(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Coding issue #99"))

	completionTime := fixedTime().Add(5 * time.Minute)
	n.now = func() time.Time { return completionTime }

	err := n.PostCompletionWithDetail(context.Background(), "Coding issue #99", "failure",
		"Fix iteration 6 exceeds bot cap of 5")
	require.NoError(t, err)

	require.Len(t, fc.UpdatedComments, 1)
	assert.Contains(t, fc.UpdatedComments[0].Body, "❌ Failure (Fix iteration 6 exceeds bot cap of 5)")
}

func TestPostCompletionWithDetail_FailureWithoutDetail(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Coding issue #99"))

	completionTime := fixedTime().Add(5 * time.Minute)
	n.now = func() time.Time { return completionTime }

	err := n.PostCompletionWithDetail(context.Background(), "Coding issue #99", "failure", "")
	require.NoError(t, err)

	require.Len(t, fc.UpdatedComments, 1)
	body := fc.UpdatedComments[0].Body
	assert.Contains(t, body, "❌ Failure")
	assert.NotContains(t, body, "Failure (")
}

func TestPostCompletionWithDetail_FailureDetailSanitized(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Working"))

	completionTime := fixedTime().Add(3 * time.Minute)
	n.now = func() time.Time { return completionTime }

	err := n.PostCompletionWithDetail(context.Background(), "Working", "failure",
		"pre-script failed\nexit status 1")
	require.NoError(t, err)

	require.Len(t, fc.UpdatedComments, 1)
	body := fc.UpdatedComments[0].Body
	assert.Contains(t, body, "❌ Failure (pre-script failed exit status 1)")
	assert.NotContains(t, body, "\n❌")
}

func TestPostCompletion_UnknownStatus(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(3 * time.Minute) }
	err = n.PostCompletion(context.Background(), "Working", "timeout")
	require.NoError(t, err)

	require.Len(t, fc.UpdatedComments, 1)
	assert.Contains(t, fc.UpdatedComments[0].Body, "⚠️ Timeout")
}

func TestPostCompletion_NoStartComment(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "disabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(time.Minute) }
	err = n.PostCompletion(context.Background(), "Working", "success")
	require.NoError(t, err)

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1)
	assert.Contains(t, comments[0].Body, "Finished Working")
}

func TestCapitalize(t *testing.T) {
	assert.Equal(t, "Success", capitalize("success"))
	assert.Equal(t, "Failure", capitalize("failure"))
	assert.Equal(t, "", capitalize(""))
}

func TestFormatTime(t *testing.T) {
	ts := time.Date(2026, 1, 15, 9, 5, 0, 0, time.UTC)
	assert.Equal(t, "9:05 AM UTC", formatTime(ts))
}

func TestShortSHA(t *testing.T) {
	assert.Equal(t, "a1b2c3d", shortSHA("a1b2c3d4e5f6789"))
	assert.Equal(t, "abc", shortSHA("abc"))
}

func TestMarkerUniqueness(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{}
	tc := tracker.NewForgeClient(fc)
	n1 := New(tc, cfg, "org/repo", 7, "", "", "run-1")
	n2 := New(tc, cfg, "org/repo", 7, "", "", "run-2")
	assert.NotEqual(t, n1.marker, n2.marker)
	assert.Contains(t, n1.marker, "run-1")
	assert.Contains(t, n2.marker, "run-2")
}

func TestBuildMarker_SanitizesRunID(t *testing.T) {
	m, err := buildMarker("run-42")
	require.NoError(t, err)
	assert.Contains(t, m, "run-42")

	m, err = buildMarker("123_abc")
	require.NoError(t, err)
	assert.Contains(t, m, "123_abc")

	_, err = buildMarker("-->injected")
	assert.Error(t, err)

	_, err = buildMarker("run id with spaces")
	assert.Error(t, err)

	_, err = buildMarker("")
	assert.Error(t, err)
}

func TestMustBuildMarker_PanicsOnInvalid(t *testing.T) {
	assert.Panics(t, func() { mustBuildMarker("-->bad") })
}

func TestMustBuildMarker_ValidInput(t *testing.T) {
	assert.NotPanics(t, func() {
		m := mustBuildMarker("run-42")
		assert.Contains(t, m, "run-42")
	})
}

func setNow(t *testing.T, fixed time.Time) {
	t.Helper()
	orig := now
	now = func() time.Time { return fixed }
	t.Cleanup(func() { now = orig })
}

func TestReconcileOrphaned_InvalidRunID(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	tc := tracker.NewForgeClient(fc)
	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "-->bad", "", "", ReasonTerminated, "", "", false, "", ReconcileOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid run ID")
}

func TestPostCompletion_CompletionDisabled_CleansUpStartComment(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "disabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)
	require.Equal(t, "1", n.startCommentID)

	n.now = func() time.Time { return fixedTime().Add(time.Minute) }
	err = n.PostCompletion(context.Background(), "Working", "success")
	require.NoError(t, err)

	assert.Empty(t, fc.UpdatedComments, "should not update start comment")
	require.Len(t, fc.DeletedComments, 1, "should delete orphaned start comment")
	assert.Equal(t, 1, fc.DeletedComments[0])
	assert.Empty(t, fc.IssueComments["org/repo/7"], "start comment should be removed")
}

func TestPostCompletion_CancelledWithCompletionDisabled(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "disabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)
	require.Equal(t, "1", n.startCommentID)

	n.now = func() time.Time { return fixedTime().Add(time.Minute) }
	err = n.PostCompletion(context.Background(), "Working", "cancelled")
	require.NoError(t, err)

	assert.Empty(t, fc.UpdatedComments, "should not update start comment")
	require.Len(t, fc.DeletedComments, 1, "should delete orphaned start comment")
	assert.Equal(t, 1, fc.DeletedComments[0])
	assert.Empty(t, fc.IssueComments["org/repo/7"], "start comment should be removed")
}

func TestRunURL_UnsafeDropped(t *testing.T) {
	tests := []struct {
		name   string
		url    string
		inBody bool
	}{
		{"https valid", "https://github.com/org/repo/actions/runs/123", true},
		{"http rejected", "http://example.com/run", false},
		{"javascript rejected", "javascript:alert(1)", false},
		{"paren in url", "https://example.com/run)", false},
		{"bracket in url", "https://evil.com/x](evil)[click", false},
		{"newline in url", "https://example.com/run\ninjected", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := forge.NewFakeClient()
			cfg := config.StatusNotificationConfig{}
			tc := tracker.NewForgeClient(fc)
			n := New(tc, cfg, "org/repo", 7, tt.url, "abc123", "run-1")
			n.now = fixedTime

			err := n.PostStart(context.Background(), "Working")
			require.NoError(t, err)

			body := fc.IssueComments["org/repo/7"][0].Body
			if tt.inBody {
				assert.Contains(t, body, "View workflow run")
			} else {
				assert.NotContains(t, body, "View workflow run")
			}
		})
	}
}

func TestAnalyzeTimeline_EmptyBotUser_FallsBackToPositionOnly(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	fc.AuthenticatedUser = ""
	tc := tracker.NewForgeClient(fc)
	n := New(tc, cfg, "org/repo", 7, "https://ci/run/42", "a1b2c3d4e5f6789", "run-42")
	n.now = fixedTime

	err := n.PostStart(context.Background(), "Reviewing this PR")
	require.NoError(t, err)
	require.Equal(t, "1", n.startCommentID)

	// Start is the last comment → should edit in place even without bot user identity.
	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	err = n.PostCompletion(context.Background(), "Reviewing this PR", "success")
	require.NoError(t, err)

	require.Len(t, fc.UpdatedComments, 1, "should edit start in place via finalize-in-place fallback")
	assert.Contains(t, fc.UpdatedComments[0].Body, "Finished Reviewing this PR")
}

func TestAnalyzeTimeline_EmptyBotUser_NewCommentWhenNotLast(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	fc.AuthenticatedUser = ""
	tc := tracker.NewForgeClient(fc)
	n := New(tc, cfg, "org/repo", 7, "https://ci/run/42", "a1b2c3d4e5f6789", "run-42")
	n.now = fixedTime

	err := n.PostStart(context.Background(), "Reviewing this PR")
	require.NoError(t, err)

	fc.IssueComments["org/repo/7"] = append(fc.IssueComments["org/repo/7"], forge.IssueComment{
		ID:     9999,
		Body:   "Some output",
		Author: "fullsend-bot[bot]",
	})

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	err = n.PostCompletion(context.Background(), "Reviewing this PR", "success")
	require.NoError(t, err)

	assert.Empty(t, fc.UpdatedComments, "should not edit start when bot identity unknown and not last")
	require.Equal(t, []int{1}, fc.DeletedComments,
		"the start comment is removed once the separate completion is posted")
	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 2)
	assert.Contains(t, comments[1].Body, "Finished Reviewing this PR")
}

func TestAnalyzeTimeline_UsesStartCommentAuthor(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	fc.Errors = map[string]error{"GetAuthenticatedUser": fmt.Errorf("should not be called")}
	tc := tracker.NewForgeClient(fc)
	n := New(tc, cfg, "org/repo", 7, "https://ci/run/42", "a1b2c3d4e5f6789", "run-42")
	n.now = fixedTime

	err := n.PostStart(context.Background(), "Reviewing this PR")
	require.NoError(t, err)

	fc.CreateIssueComment(context.Background(), "org", "repo", 7, "Review findings here")

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	err = n.PostCompletion(context.Background(), "Reviewing this PR", "success")
	require.NoError(t, err)

	require.Len(t, fc.UpdatedComments, 1)
	assert.Equal(t, 2, fc.UpdatedComments[0].CommentID, "the bot's own comment is the merged result")
	assert.Contains(t, fc.UpdatedComments[0].Body, "Finished Reviewing this PR")
	assert.Contains(t, fc.UpdatedComments[0].Body, "Review findings here")
}

func TestShortSHA_NonHexRejected(t *testing.T) {
	assert.Equal(t, "", shortSHA("not-a-sha"))
	assert.Equal(t, "", shortSHA("abc`injected"))
	assert.Equal(t, "", shortSHA(""))
	assert.Equal(t, "abc123", shortSHA("abc123"))
	assert.Equal(t, "a1b2c3d", shortSHA("a1b2c3d4e5f6789"))
	assert.Equal(t, "ABCDEF0", shortSHA("ABCDEF0123456789"))
}

func TestReconcileOrphaned_UpdatesStartedComment(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	fc.IssueComments = map[string][]forge.IssueComment{}
	setNow(t, time.Date(2026, 6, 3, 7, 12, 0, 0, time.UTC))

	fc.IssueComments["org/repo/7"] = []forge.IssueComment{
		{
			ID:     42,
			Body:   "<!-- fullsend:agent-status:run-99 -->\n🤖 Code · Started 6:43 AM UTC\nCommit: `abc1234` · [View workflow run →](https://ci/run/99)",
			Author: "fullsend-bot[bot]",
		},
	}

	tc := tracker.NewForgeClient(fc)
	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
	require.NoError(t, err)

	require.Len(t, fc.UpdatedComments, 1)
	body := fc.UpdatedComments[0].Body
	assert.Equal(t, 42, fc.UpdatedComments[0].CommentID)
	assert.Contains(t, body, "Code")
	assert.Contains(t, body, "❌ Terminated")
	assert.Contains(t, body, "Started 6:43 AM UTC")
	assert.Contains(t, body, "Ended 7:12 AM UTC")
	assert.Contains(t, body, "<!-- fullsend:agent-status:run-99 -->")
	assert.Contains(t, body, "<!-- fullsend:status:terminal -->")
	assert.Contains(t, body, "Commit: `abc1234`")
	assert.Contains(t, body, "[View workflow run →](https://ci/run/99)")
}

func TestReconcileOrphaned_SkipsAlreadyFinished(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	fc.IssueComments = map[string][]forge.IssueComment{}

	fc.IssueComments["org/repo/7"] = []forge.IssueComment{
		{
			ID:     42,
			Body:   "<!-- fullsend:agent-status:run-99 -->\n<!-- fullsend:status:terminal -->\n🤖 Finished Code · ✅ Success · Started 6:43 AM UTC · Completed 6:50 AM UTC",
			Author: "fullsend-bot[bot]",
		},
	}

	tc := tracker.NewForgeClient(fc)
	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
	require.NoError(t, err)

	assert.Empty(t, fc.UpdatedComments, "should not update already-finished comment")
}

// The merged result's kill window (#9335): a hard kill between the merged
// terminal write and the start-comment cleanup leaves one terminal merged
// result and one non-terminal start, both carrying the run's marker. The
// reconciler resolves the run's state within the whole group — whichever
// of the two appears first — so a run that succeeded is never rewritten
// as interrupted; the stale start is deleted instead, the cleanup the
// killed completion was about to do.
func TestReconcileOrphaned_TerminalMergedResultWinsOverStaleStart(t *testing.T) {
	startBody := "<!-- fullsend:agent-status:run-99 -->\n🤖 Code · Started 6:43 AM UTC"
	mergedBody := "<!-- fullsend:agent-status:run-99 -->\n<!-- fullsend:status:terminal -->\n🤖 Finished Code · ✅ Success · Started 6:43 AM UTC · Ended 6:50 AM UTC\n\nAgent result"

	t.Run("stale start listed first", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "fullsend-bot[bot]"
		fc.IssueComments = map[string][]forge.IssueComment{}
		fc.IssueComments["org/repo/7"] = []forge.IssueComment{
			{ID: 42, Body: startBody, Author: "fullsend-bot[bot]"},
			{ID: 43, Body: mergedBody, Author: "fullsend-bot[bot]"},
		}
		tc := tracker.NewForgeClient(fc)

		err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
		require.NoError(t, err)

		assert.Empty(t, fc.UpdatedComments,
			"a run whose merged result is terminal is never rewritten as interrupted")
		assert.Equal(t, []int{42}, fc.DeletedComments,
			"the stale start is deleted, the cleanup the killed completion was about to do")
		comments := fc.IssueComments["org/repo/7"]
		require.Len(t, comments, 1)
		assert.Equal(t, 43, comments[0].ID)
		assert.Equal(t, mergedBody, comments[0].Body, "the terminal merged result stays as written")
	})

	t.Run("terminal merged result listed first", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "fullsend-bot[bot]"
		fc.IssueComments = map[string][]forge.IssueComment{}
		fc.IssueComments["org/repo/7"] = []forge.IssueComment{
			{ID: 44, Body: mergedBody, Author: "fullsend-bot[bot]"},
			{ID: 45, Body: startBody, Author: "fullsend-bot[bot]"},
		}
		tc := tracker.NewForgeClient(fc)

		err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
		require.NoError(t, err)

		assert.Empty(t, fc.UpdatedComments)
		assert.Equal(t, []int{45}, fc.DeletedComments,
			"the orphaned start behind the terminal merged result is cleaned up too")
		comments := fc.IssueComments["org/repo/7"]
		require.Len(t, comments, 1)
		assert.Equal(t, 44, comments[0].ID)
		assert.Equal(t, mergedBody, comments[0].Body)
	})

	t.Run("jira", func(t *testing.T) {
		jiraFake, err := tracker.NewFakeJiraClient("https://jira.example.com")
		require.NoError(t, err)
		ctx := context.Background()
		marker, err := buildMarker("run-99")
		require.NoError(t, err)

		// The start comment, then the merged terminal result the killed
		// completion wrote onto the agent's result comment: both carry
		// the run's status property, the start non-terminal.
		_, err = jiraFake.CreateStatusComment(ctx, "PROJ", 42, tracker.Body("🤖 Code · Started 6:43 AM UTC"), marker, false)
		require.NoError(t, err)
		_, err = jiraFake.CreateStatusComment(ctx, "PROJ", 42, tracker.Body("🤖 Finished Code · ✅ Success · Started 6:43 AM UTC · Ended 6:50 AM UTC\n\nAgent result"), marker, true)
		require.NoError(t, err)

		err = ReconcileOrphaned(ctx, jiraFake, "PROJ", 42, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
		require.NoError(t, err)

		comments, err := jiraFake.ListComments(ctx, "PROJ", 42)
		require.NoError(t, err)
		require.Len(t, comments, 1, "the stale start is deleted; only the terminal merged result remains")
		assert.Contains(t, string(comments[0].Body), "Finished Code",
			"the terminal merged result stays as written, never rewritten as interrupted")
		assert.True(t, comments[0].StatusProp, "the survivor is the comment whose status property is terminal")
	})
}

func TestReconcileOrphaned_NoMatchingComment(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	tc := tracker.NewForgeClient(fc)

	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
	require.NoError(t, err)
	assert.Empty(t, fc.UpdatedComments)
}

func TestReconcileOrphaned_OnFailure_SynthesizesWhenNoMarker(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	tc := tracker.NewForgeClient(fc)
	setNow(t, time.Date(2026, 6, 3, 14, 0, 0, 0, time.UTC))

	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "on_failure", "failure", false, "", ReconcileOptions{})
	require.NoError(t, err)

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1, "should synthesize an interrupted comment")
	body := comments[0].Body
	assert.Contains(t, body, "<!-- fullsend:agent-status:run-99 -->")
	assert.Contains(t, body, "<!-- fullsend:status:terminal -->")
	assert.Contains(t, body, "❌ Terminated")
	assert.Contains(t, body, "Ended 2:00 PM UTC")
	assert.Contains(t, body, "Commit: `abc1234`")
	assert.Contains(t, body, "[View workflow run →](https://ci/run/99)")
}

func TestReconcileOrphaned_OnFailure_NoSynthesisWhenMarkerExists(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	fc.IssueComments = map[string][]forge.IssueComment{}
	setNow(t, time.Date(2026, 6, 3, 14, 0, 0, 0, time.UTC))

	fc.IssueComments["org/repo/7"] = []forge.IssueComment{
		{
			ID:     42,
			Body:   "<!-- fullsend:agent-status:run-99 -->\n🤖 Code · Started 6:43 AM UTC",
			Author: "fullsend-bot[bot]",
		},
	}

	tc := tracker.NewForgeClient(fc)
	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "on_failure", "failure", false, "", ReconcileOptions{})
	require.NoError(t, err)

	require.Len(t, fc.UpdatedComments, 1)
	assert.Equal(t, 42, fc.UpdatedComments[0].CommentID)
	assert.Contains(t, fc.UpdatedComments[0].Body, "❌ Terminated")
}

func TestReconcileOrphaned_EnabledMode_NoSynthesisWhenNoMarker(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	tc := tracker.NewForgeClient(fc)

	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
	require.NoError(t, err)
	assert.Empty(t, fc.IssueComments, "should not synthesize for enabled mode")
	assert.Empty(t, fc.UpdatedComments)
}

func TestReconcileOrphaned_EnabledMode_NoSynthesisWhenJobSucceeded(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	tc := tracker.NewForgeClient(fc)

	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "enabled", "success", false, "", ReconcileOptions{})
	require.NoError(t, err)
	assert.Empty(t, fc.IssueComments)
	assert.Empty(t, fc.UpdatedComments)
}

func TestReconcileOrphaned_EnabledMode_SynthesizesOnFailureWithNoMarker(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	tc := tracker.NewForgeClient(fc)
	setNow(t, time.Date(2026, 6, 3, 14, 0, 0, 0, time.UTC))

	// A status comment should always exist for a run that reached the harness
	// under the default mode — its absence alongside a failed job means the
	// process crashed before it could post anything at all (e.g. during
	// environment validation), leaving maintainers unable to tell "no review
	// was triggered" from "review was attempted and failed silently." See #3635.
	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "failure", false, "Review", ReconcileOptions{})
	require.NoError(t, err)

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1, "should synthesize an interrupted comment for a crash before any comment posted")
	assert.Contains(t, comments[0].Body, "❌ Terminated")
	assert.Contains(t, comments[0].Body, "Review")
}

func TestReconcileOrphaned_EnabledMode_SynthesizesOnCancelledWithNoMarker(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	tc := tracker.NewForgeClient(fc)
	setNow(t, time.Date(2026, 6, 3, 14, 0, 0, 0, time.UTC))

	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonCancelled, "enabled", "cancelled", false, "", ReconcileOptions{})
	require.NoError(t, err)

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1)
	assert.Contains(t, comments[0].Body, "⚠️ Cancelled")
}

func TestReconcileOrphaned_DisabledMode_NoSynthesisEvenOnFailure(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	tc := tracker.NewForgeClient(fc)

	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "disabled", "failure", false, "", ReconcileOptions{})
	require.NoError(t, err)
	assert.Empty(t, fc.IssueComments, "disabled completion mode must never synthesize a comment")
	assert.Empty(t, fc.UpdatedComments)
}

func TestReconcileOrphaned_OnFailure_NoSynthesisWhenJobSucceeded(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	tc := tracker.NewForgeClient(fc)

	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "on_failure", "success", false, "", ReconcileOptions{})
	require.NoError(t, err)
	assert.Empty(t, fc.IssueComments, "should not synthesize when job succeeded")
	assert.Empty(t, fc.UpdatedComments)
}

func TestReconcileOrphaned_OnFailure_NoSynthesisWhenJobStatusEmpty(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	tc := tracker.NewForgeClient(fc)

	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "on_failure", "", false, "", ReconcileOptions{})
	require.NoError(t, err)
	assert.Empty(t, fc.IssueComments, "should not synthesize when job status is unknown")
	assert.Empty(t, fc.UpdatedComments)
}

func TestReconcileOrphaned_OnFailure_SynthesizesWhenSkippedEvenIfJobSucceeded(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	tc := tracker.NewForgeClient(fc)
	setNow(t, time.Date(2026, 6, 3, 14, 0, 0, 0, time.UTC))

	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "on_failure", "success", true, "", ReconcileOptions{})
	require.NoError(t, err)

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1, "should synthesize an interrupted comment despite jobStatus==success")
	// The label is deliberately outcome-neutral: "no completion comment" is
	// true whether the notifier failed to set up (never attempted a post)
	// or its own skip-reason comment post failed — ReconcileOrphaned can't
	// tell those apart, so it shouldn't assert a specific cause. See the
	// review discussion on PR #5736.
	assert.Contains(t, comments[0].Body, "⏭️ Skipped (no completion comment)")
	assert.NotContains(t, comments[0].Body, "comment failed to post")
	assert.NotContains(t, comments[0].Body, "❌ Terminated")
}

func TestReconcileOrphaned_OnFailure_SkippedWithRealCancellationKeepsReason(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	tc := tracker.NewForgeClient(fc)
	setNow(t, time.Date(2026, 6, 3, 14, 0, 0, 0, time.UTC))

	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonCancelled, "on_failure", "cancelled", true, "", ReconcileOptions{})
	require.NoError(t, err)

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1)
	assert.Contains(t, comments[0].Body, "⚠️ Cancelled")
	assert.NotContains(t, comments[0].Body, "Skipped (no completion comment)")
}

func TestReconcileOrphaned_EnabledMode_NoSynthesisWhenSkippedButNotOnFailure(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	tc := tracker.NewForgeClient(fc)

	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "success", true, "", ReconcileOptions{})
	require.NoError(t, err)
	assert.Empty(t, fc.IssueComments, "should not synthesize when completionMode isn't on_failure")
}

func TestReconcileOrphaned_SynthesizedComment_UsesAgentDescription(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	tc := tracker.NewForgeClient(fc)
	setNow(t, time.Date(2026, 6, 3, 14, 0, 0, 0, time.UTC))

	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "on_failure", "failure", false, "Triage", ReconcileOptions{})
	require.NoError(t, err)

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1)
	assert.Contains(t, comments[0].Body, "🤖 Triage · ❌ Terminated")
}

func TestReconcileOrphaned_DifferentRunID(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	fc.IssueComments = map[string][]forge.IssueComment{}

	fc.IssueComments["org/repo/7"] = []forge.IssueComment{
		{
			ID:     42,
			Body:   "<!-- fullsend:agent-status:run-50 -->\n🤖 Code · Started 6:43 AM UTC",
			Author: "fullsend-bot[bot]",
		},
	}

	tc := tracker.NewForgeClient(fc)
	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
	require.NoError(t, err)

	assert.Empty(t, fc.UpdatedComments, "should not touch comment from different run")
}

func TestReconcileOrphaned_ListError(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	fc.Errors = map[string]error{"ListIssueComments": fmt.Errorf("api error")}

	tc := tracker.NewForgeClient(fc)
	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "", "", ReasonTerminated, "", "", false, "", ReconcileOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "listing comments")
}

func TestReconcileOrphaned_NoURLOrSHA(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	fc.IssueComments = map[string][]forge.IssueComment{}
	setNow(t, time.Date(2026, 6, 3, 7, 12, 0, 0, time.UTC))

	fc.IssueComments["org/repo/7"] = []forge.IssueComment{
		{
			ID:     42,
			Body:   "<!-- fullsend:agent-status:run-99 -->\n🤖 Code · Started 6:43 AM UTC",
			Author: "fullsend-bot[bot]",
		},
	}

	tc := tracker.NewForgeClient(fc)
	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "", "", ReasonTerminated, "", "", false, "", ReconcileOptions{})
	require.NoError(t, err)

	require.Len(t, fc.UpdatedComments, 1)
	body := fc.UpdatedComments[0].Body
	assert.Contains(t, body, "Code")
	assert.Contains(t, body, "❌ Terminated")
	assert.Contains(t, body, "Started 6:43 AM UTC")
	assert.Contains(t, body, "Ended 7:12 AM UTC")
	assert.NotContains(t, body, "Commit:")
	assert.NotContains(t, body, "View workflow run")
}

func TestReconcileOrphaned_SkipsAlreadyInterrupted(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	fc.IssueComments = map[string][]forge.IssueComment{}

	fc.IssueComments["org/repo/7"] = []forge.IssueComment{
		{
			ID:     42,
			Body:   "<!-- fullsend:agent-status:run-99 -->\n<!-- fullsend:status:terminal -->\n🤖 Agent run interrupted (process terminated)",
			Author: "fullsend-bot[bot]",
		},
	}

	tc := tracker.NewForgeClient(fc)
	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
	require.NoError(t, err)

	assert.Empty(t, fc.UpdatedComments, "should not re-update already-interrupted comment")
}

func TestReconcileOrphaned_UpdateError(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	fc.IssueComments = map[string][]forge.IssueComment{}

	fc.IssueComments["org/repo/7"] = []forge.IssueComment{
		{
			ID:     42,
			Body:   "<!-- fullsend:agent-status:run-99 -->\n🤖 Working · Started 1:00 PM UTC",
			Author: "fullsend-bot[bot]",
		},
	}

	fc.Errors = map[string]error{"UpdateIssueComment": fmt.Errorf("api rate limited")}

	tc := tracker.NewForgeClient(fc)
	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "updating orphaned comment")
}

func TestPostStart_ErrorPropagated(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.Errors = map[string]error{"CreateIssueComment": fmt.Errorf("api down")}
	cfg := config.StatusNotificationConfig{}
	n, _ := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "posting start comment")
}

func TestPostCompletion_CancelledWithNoStartComment(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "disabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)
	assert.Equal(t, "", n.startCommentID)

	n.now = func() time.Time { return fixedTime().Add(time.Minute) }
	err = n.PostCompletion(context.Background(), "Working", "cancelled")
	require.NoError(t, err)

	assert.Empty(t, fc.DeletedComments, "should not attempt deletion when no start comment exists")
	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1, "should post a completion comment")
	assert.Contains(t, comments[0].Body, "⚠️ Cancelled")
}

func TestPostCompletion_AnalyzeTimelineError_UpdatesStartInPlace(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)
	require.Equal(t, "1", n.startCommentID)

	fc.Errors = map[string]error{"ListIssueComments": fmt.Errorf("api timeout")}

	var warnings []string
	n.SetWarnFunc(func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	err = n.PostCompletion(context.Background(), "Working", "success")
	require.NoError(t, err)

	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "failed to analyze timeline")

	require.Len(t, fc.UpdatedComments, 1, "should update start comment on timeline error")
	assert.Equal(t, 1, fc.UpdatedComments[0].CommentID)
	assert.Contains(t, fc.UpdatedComments[0].Body, "Finished Working")
	comments := fc.IssueComments["org/repo/7"]
	assert.Len(t, comments, 1, "should not create a new comment")
}

func TestReconcileOrphaned_CancelledReason(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	fc.IssueComments = map[string][]forge.IssueComment{}
	setNow(t, time.Date(2026, 6, 3, 14, 47, 0, 0, time.UTC))

	fc.IssueComments["org/repo/7"] = []forge.IssueComment{
		{
			ID:     42,
			Body:   "<!-- fullsend:agent-status:run-99 -->\n🤖 Reviewing this PR · Started 2:34 PM UTC\nCommit: `abc1234` · [View workflow run →](https://ci/run/99)",
			Author: "fullsend-bot[bot]",
		},
	}

	tc := tracker.NewForgeClient(fc)
	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonCancelled, "", "", false, "", ReconcileOptions{})
	require.NoError(t, err)

	require.Len(t, fc.UpdatedComments, 1)
	body := fc.UpdatedComments[0].Body
	assert.Contains(t, body, "Reviewing this PR")
	assert.Contains(t, body, "⚠️ Cancelled")
	assert.Contains(t, body, "Started 2:34 PM UTC")
	assert.Contains(t, body, "Ended 2:47 PM UTC")
	assert.Contains(t, body, terminalTag)
}

func TestReconcileOrphaned_CancelledReviewIdentifiesCancelledCommit(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	fc.IssueComments = map[string][]forge.IssueComment{
		"org/repo/7": {{
			ID:     42,
			Body:   "<!-- fullsend:agent-status:run-99 -->\n🤖 Reviewing this PR · Started 2:34 PM UTC",
			Author: "fullsend-bot[bot]",
		}},
	}

	err := ReconcileOrphaned(context.Background(), tracker.NewForgeClient(fc), "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonCancelled, "", "cancelled", false, "Review", ReconcileOptions{
		CancellationGuidance: "**Automated review did not complete for this commit. Review the current pull request HEAD before merging. Comment `/fs-review` to retry.**",
	})
	require.NoError(t, err)
	require.Len(t, fc.UpdatedComments, 1)
	body := fc.UpdatedComments[0].Body
	assert.Contains(t, body, "Automated review did not complete for this commit")
	assert.Contains(t, body, "Review the current pull request HEAD before merging")
	assert.NotContains(t, body, "Do not merge")
	assert.Contains(t, body, "`/fs-review`")
}

func TestReconcileOrphaned_CancelledNonReviewDoesNotUseDescriptionAsRole(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	fc.IssueComments = map[string][]forge.IssueComment{
		"org/repo/7": {{
			ID:     42,
			Body:   "<!-- fullsend:agent-status:run-99 -->\n🤖 Review · Started 2:34 PM UTC",
			Author: "fullsend-bot[bot]",
		}},
	}

	err := ReconcileOrphaned(context.Background(), tracker.NewForgeClient(fc), "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonCancelled, "", "cancelled", false, "Review", ReconcileOptions{})
	require.NoError(t, err)
	require.Len(t, fc.UpdatedComments, 1)
	assert.NotContains(t, fc.UpdatedComments[0].Body, "Automated review did not complete")
	assert.NotContains(t, fc.UpdatedComments[0].Body, "`/fs-review`")
}

func TestReconcileOrphaned_StartTimeNotParseable(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	fc.IssueComments = map[string][]forge.IssueComment{}
	setNow(t, time.Date(2026, 6, 3, 14, 47, 0, 0, time.UTC))

	fc.IssueComments["org/repo/7"] = []forge.IssueComment{
		{
			ID:     42,
			Body:   "<!-- fullsend:agent-status:run-99 -->\nSome manually edited comment",
			Author: "fullsend-bot[bot]",
		},
	}

	tc := tracker.NewForgeClient(fc)
	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
	require.NoError(t, err)

	require.Len(t, fc.UpdatedComments, 1)
	body := fc.UpdatedComments[0].Body
	assert.Contains(t, body, "Agent run interrupted")
	assert.Contains(t, body, "❌ Terminated")
	assert.NotContains(t, body, "Started")
	assert.Contains(t, body, "Ended 2:47 PM UTC")
	assert.Contains(t, body, terminalTag)
}

func TestParseStartBody(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantDesc  string
		wantStart string
	}{
		{
			name:      "standard",
			body:      "🤖 Code · Started 2:34 PM UTC",
			wantDesc:  "Code",
			wantStart: "2:34 PM UTC",
		},
		{
			name:      "multi-word description",
			body:      "🤖 Reviewing this PR · Started 6:43 AM UTC\nCommit: `abc`",
			wantDesc:  "Reviewing this PR",
			wantStart: "6:43 AM UTC",
		},
		{
			name:      "midnight",
			body:      "🤖 Working · Started 12:00 AM UTC",
			wantDesc:  "Working",
			wantStart: "12:00 AM UTC",
		},
		{
			name:      "no match",
			body:      "no time here",
			wantDesc:  "",
			wantStart: "",
		},
		{
			name:      "empty body",
			body:      "",
			wantDesc:  "",
			wantStart: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			desc, start := parseStartBody(tt.body)
			assert.Equal(t, tt.wantDesc, desc)
			assert.Equal(t, tt.wantStart, start)
		})
	}
}

func TestReconcileOrphaned_UnknownReasonDefaultsToTerminated(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	fc.IssueComments = map[string][]forge.IssueComment{}
	setNow(t, time.Date(2026, 6, 3, 14, 47, 0, 0, time.UTC))

	fc.IssueComments["org/repo/7"] = []forge.IssueComment{
		{
			ID:     42,
			Body:   "<!-- fullsend:agent-status:run-99 -->\n🤖 Code · Started 6:43 AM UTC",
			Author: "fullsend-bot[bot]",
		},
	}

	tc := tracker.NewForgeClient(fc)
	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", TerminationReason("unknown-value"), "", "", false, "", ReconcileOptions{})
	require.NoError(t, err)

	require.Len(t, fc.UpdatedComments, 1)
	body := fc.UpdatedComments[0].Body
	assert.Contains(t, body, "Code")
	assert.Contains(t, body, "❌ Terminated")
	assert.Contains(t, body, "Started 6:43 AM UTC")
	assert.Contains(t, body, "Ended 2:47 PM UTC")
}

// The reconciliation author check (#9335): the run marker is public text
// anyone can quote or forge, so a human comment carrying it beside the
// terminal tag must never make a crashed run read as completed, and a
// human comment merely quoting the marker must never become a deletion
// target. Only comments authored by the account this client posts as
// count as the run's bookkeeping.
func TestReconcileOrphaned_HumanForgedTerminalCommentIsNotTrusted(t *testing.T) {
	startBody := "<!-- fullsend:agent-status:run-99 -->\n🤖 Code · Started 6:43 AM UTC"
	forgedBody := "<!-- fullsend:agent-status:run-99 -->\n<!-- fullsend:status:terminal -->\n🤖 Finished Code · ✅ Success · a fake completion a human posted"

	t.Run("github forged terminal beside genuine start", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "fullsend-bot[bot]"
		fc.IssueComments = map[string][]forge.IssueComment{}
		setNow(t, time.Date(2026, 6, 3, 7, 12, 0, 0, time.UTC))
		fc.IssueComments["org/repo/7"] = []forge.IssueComment{
			{ID: 42, Body: startBody, Author: "fullsend-bot[bot]"},
			{ID: 43, Body: forgedBody, Author: "human-commenter"},
		}
		tc := tracker.NewForgeClient(fc)

		err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
		require.NoError(t, err)

		assert.Empty(t, fc.DeletedComments, "the genuine start is never deleted on a human's forged terminal record")
		require.Len(t, fc.UpdatedComments, 1)
		assert.Equal(t, 42, fc.UpdatedComments[0].CommentID)
		assert.Contains(t, fc.UpdatedComments[0].Body, "❌ Terminated",
			"the interrupted run is still reported as interrupted")
		comments := fc.IssueComments["org/repo/7"]
		require.Len(t, comments, 2)
		assert.Equal(t, forgedBody, comments[1].Body, "the forged comment is left exactly as the human wrote it")
	})

	t.Run("jira forged terminal beside genuine start", func(t *testing.T) {
		jc, fake, err := tracker.NewFakeJiraClientWithFake("https://jira.example.com")
		require.NoError(t, err)
		ctx := context.Background()
		marker, err := buildMarker("run-99")
		require.NoError(t, err)

		// The bot's genuine start, carrying the status property.
		_, err = jc.CreateStatusComment(ctx, "PROJ", 42, tracker.Body("🤖 Code · Started 6:43 AM UTC"), marker, false)
		require.NoError(t, err)

		// A human comment whose body quotes the marker and the terminal
		// tag: the legacy body fallback matches it by its marker line,
		// but its author is not the bot account.
		fake.Myself = jira.User{AccountID: "human-account-id", DisplayName: "A Human"}
		_, err = fake.CreateComment(ctx, "PROJ-42", marker+"\n<!-- fullsend:status:terminal -->\na fake completion a human posted")
		require.NoError(t, err)
		fake.Myself = tracker.FakeJiraBot // the reconciliation itself runs as the bot again

		err = ReconcileOrphaned(ctx, jc, "PROJ", 42, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
		require.NoError(t, err)

		comments, err := jc.ListComments(ctx, "PROJ", 42)
		require.NoError(t, err)
		require.Len(t, comments, 2, "the human's comment is left alone and the bot's start is finalized in place")
		assert.Contains(t, string(comments[0].Body), "Terminated",
			"the interrupted run is still reported as interrupted")
		assert.Contains(t, string(comments[1].Body), "a fake completion a human posted",
			"the forged comment is left exactly as the human wrote it")
		assert.True(t, comments[0].StatusProp, "the finalized comment is the bot's start")
	})

	t.Run("jira human-edited bot terminal comment is not trusted", func(t *testing.T) {
		jc, fake, err := tracker.NewFakeJiraClientWithFake("https://jira.example.com")
		require.NoError(t, err)
		ctx := context.Background()
		marker, err := buildMarker("run-99")
		require.NoError(t, err)

		// The bot's genuine terminal result, then its genuine start: a
		// run that completed. A human with Edit All Comments then edited
		// the bot's terminal comment, so its last editor is a foreign
		// account and the comment is no longer the run's bookkeeping.
		_, err = jc.CreateStatusComment(ctx, "PROJ", 42, tracker.Body("🤖 Finished Code · ✅ Success · Started 6:43 AM UTC · Ended 6:50 AM UTC\n\nAgent result"), marker, true)
		require.NoError(t, err)
		_, err = jc.CreateStatusComment(ctx, "PROJ", 42, tracker.Body("🤖 Code · Started 6:43 AM UTC"), marker, false)
		require.NoError(t, err)
		fake.Comments["PROJ-42"][0].UpdateAuthor = jira.User{AccountID: "human-editor", DisplayName: "A Human"}

		err = ReconcileOrphaned(ctx, jc, "PROJ", 42, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
		require.NoError(t, err)

		comments, err := jc.ListComments(ctx, "PROJ", 42)
		require.NoError(t, err)
		require.Len(t, comments, 2, "the human-edited terminal comment is neither deleted nor rewritten")
		assert.Contains(t, string(comments[0].Body), "Finished Code",
			"the edited terminal comment keeps its posted body: a foreign last editor disqualifies it")
		assert.Contains(t, string(comments[1].Body), "Terminated",
			"the run is still reported as interrupted: the edited terminal record is not trusted")
		assert.True(t, comments[1].StatusProp, "the finalized comment is the bot's start")
	})

	t.Run("unresolved identity fails closed", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "" // the authenticated user resolves to nothing
		fc.IssueComments = map[string][]forge.IssueComment{}
		fc.IssueComments["org/repo/7"] = []forge.IssueComment{
			{ID: 42, Body: startBody, Author: "fullsend-bot[bot]"},
		}
		tc := tracker.NewForgeClient(fc)

		err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty login")
		assert.Empty(t, fc.UpdatedComments, "nothing is trusted, rewritten or deleted when the identity is unresolved")
		assert.Empty(t, fc.DeletedComments)
	})
}

// A human comment that merely quotes the run marker is never picked for
// deletion as a stale start (#9335): with a genuine terminal record from
// the bot present, only the bot's own stale start is cleaned up.
func TestReconcileOrphaned_QuotedMarkerCommentIsNotADeletionTarget(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	fc.IssueComments = map[string][]forge.IssueComment{}
	startBody := "<!-- fullsend:agent-status:run-99 -->\n🤖 Code · Started 6:43 AM UTC"
	mergedBody := "<!-- fullsend:agent-status:run-99 -->\n<!-- fullsend:status:terminal -->\n🤖 Finished Code · ✅ Success · Started 6:43 AM UTC · Ended 6:50 AM UTC\n\nAgent result"
	quotedBody := "the run marker <!-- fullsend:agent-status:run-99 --> appeared in my build log, what is it?"
	fc.IssueComments["org/repo/7"] = []forge.IssueComment{
		{ID: 41, Body: startBody, Author: "fullsend-bot[bot]"},
		{ID: 42, Body: quotedBody, Author: "human-commenter"},
		{ID: 43, Body: mergedBody, Author: "fullsend-bot[bot]"},
	}
	tc := tracker.NewForgeClient(fc)

	err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
	require.NoError(t, err)

	assert.Empty(t, fc.UpdatedComments, "a run whose merged result is terminal is never rewritten as interrupted")
	assert.Equal(t, []int{41}, fc.DeletedComments, "only the bot's own stale start is deleted")
	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 2)
	assert.Equal(t, quotedBody, comments[0].Body, "the human's quoting comment survives untouched")
	assert.Equal(t, mergedBody, comments[1].Body)
}

// The body-based status recognition is anchored (#9335): a bot-authored
// result posted around the CLI doors — the agents repo's raw gh post
// scripts — can quote the current run's live marker and the terminal tag
// anywhere below its runner-owned opening, and the unanchored scan used
// to read that quote as a terminal record, deleting the genuine start
// comment of a crashed run instead of reporting it interrupted. The
// match requires the exact run marker as the body's complete first line
// and the terminal tag inside the opening, matching nextwork's parser
// and the Jira property leg.
func TestReconcileOrphaned_QuotedLiveMarkersBelowOpeningNotTrusted(t *testing.T) {
	startBody := "<!-- fullsend:agent-status:run-99 -->\n🤖 Code · Started 6:43 AM UTC"
	// A bot-authored agent result quoting the run's live marker and the
	// terminal tag in its agent text: the injection premise. Both
	// markers sit below the runner-owned opening (the text before the
	// first blank line), where no door writes them.
	quotedBody := "**Code report**\n\nthe run posted <!-- fullsend:agent-status:run-99 --> and <!-- fullsend:status:terminal --> inside its result text"

	t.Run("github quoted terminal record beside genuine start", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "fullsend-bot[bot]"
		fc.IssueComments = map[string][]forge.IssueComment{}
		setNow(t, time.Date(2026, 6, 3, 7, 12, 0, 0, time.UTC))
		fc.IssueComments["org/repo/7"] = []forge.IssueComment{
			{ID: 42, Body: startBody, Author: "fullsend-bot[bot]"},
			{ID: 43, Body: quotedBody, Author: "fullsend-bot[bot]"},
		}
		tc := tracker.NewForgeClient(fc)

		err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
		require.NoError(t, err)

		// The quote supplied no terminal record: the genuine start is
		// finalized as interrupted, never deleted as a stale start, and
		// the quoting result is neither a rewrite nor a deletion
		// target.
		assert.Empty(t, fc.DeletedComments, "the genuine start is never deleted on a quoted terminal record")
		require.Len(t, fc.UpdatedComments, 1)
		assert.Equal(t, 42, fc.UpdatedComments[0].CommentID)
		assert.Contains(t, fc.UpdatedComments[0].Body, "❌ Terminated",
			"the interrupted run is still reported as interrupted")
		comments := fc.IssueComments["org/repo/7"]
		require.Len(t, comments, 2)
		assert.Equal(t, quotedBody, comments[1].Body, "the quoting result is left exactly as the agent posted it")
	})

	t.Run("github genuine terminal record with quoted markers below the opening", func(t *testing.T) {
		// The anchoring must not break the genuine path: a merged result
		// carries the marker as its first line and the terminal tag
		// inside its opening, and quotes below the opening change
		// nothing.
		mergedBody := "<!-- fullsend:agent-status:run-99 -->\n<!-- fullsend:status:terminal -->\n🤖 Finished Code · ✅ Success · Started 6:43 AM UTC · Ended 6:50 AM UTC\n\nAgent result quoting <!-- fullsend:agent-status:run-99 --> and <!-- fullsend:status:terminal --> in its text"
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "fullsend-bot[bot]"
		fc.IssueComments = map[string][]forge.IssueComment{}
		setNow(t, time.Date(2026, 6, 3, 7, 12, 0, 0, time.UTC))
		fc.IssueComments["org/repo/7"] = []forge.IssueComment{
			{ID: 41, Body: startBody, Author: "fullsend-bot[bot]"},
			{ID: 43, Body: mergedBody, Author: "fullsend-bot[bot]"},
		}
		tc := tracker.NewForgeClient(fc)

		err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
		require.NoError(t, err)

		assert.Empty(t, fc.UpdatedComments, "a run whose merged result is terminal is never rewritten as interrupted")
		assert.Equal(t, []int{41}, fc.DeletedComments, "the bot's own stale start is still cleaned up")
		assert.Equal(t, mergedBody, fc.IssueComments["org/repo/7"][0].Body)
	})

	t.Run("client naming no identity fails closed", func(t *testing.T) {
		// authenticatedMatches' fail-closed branch: a tracker that names
		// no authenticated identity — neither tracker.
		// CommentAuthorIdentity nor authenticatedLoginResolver — must
		// stop reconciliation before any comment is trusted, rewritten
		// or deleted, pinning the type-assertion order (#9335).
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "fullsend-bot[bot]"
		fc.IssueComments = map[string][]forge.IssueComment{}
		fc.IssueComments["org/repo/7"] = []forge.IssueComment{
			{ID: 42, Body: startBody, Author: "fullsend-bot[bot]"},
		}
		comments, err := tracker.NewForgeClient(fc).ListComments(context.Background(), "org/repo", 7)
		require.NoError(t, err)
		stub := &listOnlyNoIdentityClient{comments: comments}

		err = ReconcileOrphaned(context.Background(), stub, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot name the authenticated account")
		assert.Empty(t, stub.writes, "nothing is trusted, rewritten or deleted when the tracker names no identity")
	})
}

// listOnlyNoIdentityClient implements tracker.Client's comment half
// only and names no authenticated identity — neither tracker.
// CommentAuthorIdentity nor authenticatedLoginResolver — so
// authenticatedMatches takes its fail-closed branch (#9335).
type listOnlyNoIdentityClient struct {
	tracker.Client
	comments []tracker.Comment
	writes   []string
}

func (c *listOnlyNoIdentityClient) ListComments(ctx context.Context, project string, number int) ([]tracker.Comment, error) {
	return c.comments, nil
}

func (c *listOnlyNoIdentityClient) UpdateComment(ctx context.Context, project string, number int, commentID string, body tracker.Body) error {
	c.writes = append(c.writes, "update:"+commentID)
	return nil
}

func (c *listOnlyNoIdentityClient) DeleteComment(ctx context.Context, project string, number int, commentID string) error {
	c.writes = append(c.writes, "delete:"+commentID)
	return nil
}

// A workflow re-run keeps its run ID, so both attempts share one status
// marker (#9335): when the first attempt already completed and the
// re-run is killed, its start comment is newer than every terminal
// record and is finalized as interrupted in place — the attempt keeps
// its record — instead of being deleted as a stale start.
func TestReconcileOrphaned_NewerStartUnderSameMarkerIsFinalizedNotDeleted(t *testing.T) {
	startBody := "<!-- fullsend:agent-status:run-99 -->\n🤖 Code · Started 8:11 AM UTC"
	mergedBody := "<!-- fullsend:agent-status:run-99 -->\n<!-- fullsend:status:terminal -->\n🤖 Finished Code · ✅ Success · Started 6:43 AM UTC · Ended 6:50 AM UTC\n\nAgent result"

	t.Run("github re-run start newer than the terminal record", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "fullsend-bot[bot]"
		fc.IssueComments = map[string][]forge.IssueComment{}
		setNow(t, time.Date(2026, 6, 3, 9, 30, 0, 0, time.UTC))
		fc.IssueComments["org/repo/7"] = []forge.IssueComment{
			{ID: 42, Body: mergedBody, Author: "fullsend-bot[bot]", CreatedAt: "2026-06-03T06:50:00Z"},
			{ID: 43, Body: startBody, Author: "fullsend-bot[bot]", CreatedAt: "2026-06-03T08:11:00Z"},
		}
		tc := tracker.NewForgeClient(fc)

		err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
		require.NoError(t, err)

		assert.Empty(t, fc.DeletedComments, "the re-run attempt's start is never deleted")
		require.Len(t, fc.UpdatedComments, 1)
		assert.Equal(t, 43, fc.UpdatedComments[0].CommentID,
			"the newer start is finalized in place, keeping the killed attempt's record")
		assert.Contains(t, fc.UpdatedComments[0].Body, "❌ Terminated")
		assert.Contains(t, fc.UpdatedComments[0].Body, "Started 8:11 AM UTC")
		comments := fc.IssueComments["org/repo/7"]
		require.Len(t, comments, 2)
		assert.Equal(t, mergedBody, comments[0].Body, "the first attempt's terminal result stays as written")
	})

	t.Run("start older than the terminal record is still deleted", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "fullsend-bot[bot]"
		fc.IssueComments = map[string][]forge.IssueComment{}
		fc.IssueComments["org/repo/7"] = []forge.IssueComment{
			{ID: 42, Body: startBody, Author: "fullsend-bot[bot]", CreatedAt: "2026-06-03T06:43:00Z"},
			{ID: 43, Body: mergedBody, Author: "fullsend-bot[bot]", CreatedAt: "2026-06-03T06:50:00Z"},
		}
		tc := tracker.NewForgeClient(fc)

		err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
		require.NoError(t, err)

		assert.Empty(t, fc.UpdatedComments)
		assert.Equal(t, []int{42}, fc.DeletedComments,
			"a start older than the terminal write is the same attempt's stale start, deleted as before")
	})

	t.Run("jira re-run start newer than the terminal record", func(t *testing.T) {
		jc, fake, err := tracker.NewFakeJiraClientWithFake("https://jira.example.com")
		require.NoError(t, err)
		ctx := context.Background()
		marker, err := buildMarker("run-99")
		require.NoError(t, err)

		// First attempt's terminal result, then the re-run's start: both
		// carry the same run's status property, the start newer.
		_, err = jc.CreateStatusComment(ctx, "PROJ", 42, tracker.Body("🤖 Finished Code · ✅ Success · Started 6:43 AM UTC · Ended 6:50 AM UTC\n\nAgent result"), marker, true)
		require.NoError(t, err)
		_, err = jc.CreateStatusComment(ctx, "PROJ", 42, tracker.Body("🤖 Code · Started 8:11 AM UTC"), marker, false)
		require.NoError(t, err)
		fake.Comments["PROJ-42"][1].Created = "2026-08-06T00:00:05.000+0000"

		err = ReconcileOrphaned(ctx, jc, "PROJ", 42, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
		require.NoError(t, err)

		comments, err := jc.ListComments(ctx, "PROJ", 42)
		require.NoError(t, err)
		require.Len(t, comments, 2, "both comments survive: the terminal result and the finalized re-run start")
		assert.Contains(t, string(comments[1].Body), "Terminated",
			"the re-run's start is finalized as interrupted in place")
		assert.Contains(t, string(comments[0].Body), "Finished Code",
			"the first attempt's terminal result stays as written")
	})
}

func TestClientFactory_CalledBeforePostStart(t *testing.T) {
	fc1 := forge.NewFakeClient()
	fc2 := forge.NewFakeClient()
	fc2.AuthenticatedUser = "mint-bot[bot]"
	cfg := config.StatusNotificationConfig{}

	tc1 := tracker.NewForgeClient(fc1)
	n := New(tc1, cfg, "org/repo", 7, "https://ci/run/42", "a1b2c3d", "run-42")
	n.now = fixedTime

	factoryCalled := false
	n.SetClientFactory(func(ctx context.Context) (tracker.Client, error) {
		factoryCalled = true
		return tracker.NewForgeClient(fc2), nil
	})

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)
	assert.True(t, factoryCalled, "factory should be called before PostStart API calls")
	assert.Len(t, fc2.IssueComments["org/repo/7"], 1, "comment should be on factory-returned client")
	assert.Empty(t, fc1.IssueComments, "original client should not be used")
}

func TestClientFactory_CalledBeforePostCompletion(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "bot[bot]"
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}

	n, fc := newTestNotifier(fc, cfg)
	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)

	fc2 := forge.NewFakeClient()
	fc2.AuthenticatedUser = "bot[bot]"
	fc2.IssueComments = map[string][]forge.IssueComment{
		"org/repo/7": {fc.IssueComments["org/repo/7"][0]},
	}

	completionFactoryCalled := false
	n.SetClientFactory(func(ctx context.Context) (tracker.Client, error) {
		completionFactoryCalled = true
		return tracker.NewForgeClient(fc2), nil
	})

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	err = n.PostCompletion(context.Background(), "Working", "success")
	require.NoError(t, err)
	assert.True(t, completionFactoryCalled, "factory should be called before PostCompletion API calls")
}

func TestClientFactory_ErrorPropagated(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{}
	tc := tracker.NewForgeClient(fc)
	n := New(tc, cfg, "org/repo", 7, "", "", "run-42")
	n.now = fixedTime

	n.SetClientFactory(func(ctx context.Context) (tracker.Client, error) {
		return nil, fmt.Errorf("mint service unavailable")
	})

	err := n.PostStart(context.Background(), "Working")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mint service unavailable")
}

func TestClientFactory_NilUsesStaticClient(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)
	assert.Len(t, fc.IssueComments["org/repo/7"], 1, "static client should be used when no factory set")
}

func TestClientFactory_ErrorOnPostCompletion(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, _ := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)

	n.SetClientFactory(func(ctx context.Context) (tracker.Client, error) {
		return nil, fmt.Errorf("token expired")
	})

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	err = n.PostCompletion(context.Background(), "Working", "success")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "token expired")
}

func TestClientFactory_CompletionDisabled_DeletePath(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "disabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)
	require.NotEqual(t, "", n.startCommentID)

	fc2 := forge.NewFakeClient()
	fc2.AuthenticatedUser = "fullsend-bot[bot]"
	fc2.IssueComments = map[string][]forge.IssueComment{
		"org/repo/7": {fc.IssueComments["org/repo/7"][0]},
	}

	factoryCalled := false
	n.SetClientFactory(func(ctx context.Context) (tracker.Client, error) {
		factoryCalled = true
		return tracker.NewForgeClient(fc2), nil
	})

	n.now = func() time.Time { return fixedTime().Add(time.Minute) }
	err = n.PostCompletion(context.Background(), "Working", "success")
	require.NoError(t, err)
	assert.True(t, factoryCalled, "factory should be called even when completion disabled (for delete)")
	require.Len(t, fc2.DeletedComments, 1)
	assert.Equal(t, 1, fc2.DeletedComments[0])
}

func TestClientFactory_BothDisabled_NoMint(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "disabled", Completion: "disabled"},
	}
	n, _ := newTestNotifier(fc, cfg)

	factoryCalled := false
	n.SetClientFactory(func(ctx context.Context) (tracker.Client, error) {
		factoryCalled = true
		return nil, fmt.Errorf("should not be called")
	})

	err := n.PostCompletion(context.Background(), "Working", "success")
	require.NoError(t, err, "should not error when no API call is needed")
	assert.False(t, factoryCalled, "factory should not be called when both disabled and no start comment")
}

func TestHasClientFactory(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{}
	n, fc := newTestNotifier(fc, cfg)

	assert.False(t, n.HasClientFactory(), "should be false when no factory set")

	n.SetClientFactory(func(ctx context.Context) (tracker.Client, error) {
		return tracker.NewForgeClient(fc), nil
	})
	assert.True(t, n.HasClientFactory(), "should be true after SetClientFactory")
}

func TestClientFactory_CompletionDisabled_MintError(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "disabled"},
	}
	n, _ := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)
	require.NotEqual(t, "", n.startCommentID)

	var warnings []string
	n.SetWarnFunc(func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})
	n.SetClientFactory(func(ctx context.Context) (tracker.Client, error) {
		return nil, fmt.Errorf("mint service down")
	})

	err = n.PostCompletion(context.Background(), "Working", "success")
	require.NoError(t, err, "should not return error — fail-open on cleanup")
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "mint service down")
}

// --- on_failure completion tests ---

func TestPostCompletion_OnFailure_SuppressedOnSuccess(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "on_failure"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)
	assert.Equal(t, "", n.startCommentID, "start comment should be auto-suppressed when completion is on_failure")

	n.now = func() time.Time { return fixedTime().Add(time.Minute) }
	err = n.PostCompletion(context.Background(), "Working", "success")
	require.NoError(t, err)

	assert.Empty(t, fc.IssueComments, "no comments should exist on success")
	assert.Empty(t, fc.UpdatedComments)
	assert.Empty(t, fc.DeletedComments)
}

func TestPostCompletion_OnFailure_PostsOnFailure(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "on_failure"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Coding issue #42")
	require.NoError(t, err)
	assert.Equal(t, "", n.startCommentID, "start comment auto-suppressed")

	n.now = func() time.Time { return fixedTime().Add(10 * time.Minute) }
	err = n.PostCompletion(context.Background(), "Coding issue #42", "failure")
	require.NoError(t, err)

	assert.Empty(t, fc.UpdatedComments)
	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1, "should post completion on failure")
	assert.Contains(t, comments[0].Body, "Finished Coding issue #42")
	assert.Contains(t, comments[0].Body, "❌ Failure")
}

func TestPostCompletion_OnFailure_PostsOnCancelled(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "on_failure"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)
	assert.Equal(t, "", n.startCommentID, "start comment auto-suppressed")

	n.now = func() time.Time { return fixedTime().Add(2 * time.Minute) }
	err = n.PostCompletion(context.Background(), "Working", "cancelled")
	require.NoError(t, err)

	assert.Empty(t, fc.UpdatedComments)
	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1, "should post completion on cancellation")
	assert.Contains(t, comments[0].Body, "⚠️ Cancelled")
}

func TestPostCompletion_OnFailure_NoStartComment_PostsOnFailure(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "disabled", Completion: "on_failure"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)
	assert.Equal(t, "", n.startCommentID)

	n.now = func() time.Time { return fixedTime().Add(time.Minute) }
	err = n.PostCompletion(context.Background(), "Working", "failure")
	require.NoError(t, err)

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1, "should post completion on failure")
	assert.Contains(t, comments[0].Body, "❌ Failure")
}

func TestPostCompletion_OnFailure_NoStartComment_SuppressedOnSuccess(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "disabled", Completion: "on_failure"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(time.Minute) }
	err = n.PostCompletion(context.Background(), "Working", "success")
	require.NoError(t, err)

	assert.Empty(t, fc.IssueComments, "should not post anything on success with on_failure")
	assert.Empty(t, fc.UpdatedComments)
	assert.Empty(t, fc.DeletedComments)
}

func TestPostCompletion_OnFailure_PostsOnSkipped(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "on_failure"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)
	assert.Equal(t, "", n.startCommentID, "start comment auto-suppressed")

	n.now = func() time.Time { return fixedTime().Add(time.Minute) }
	err = n.PostCompletion(context.Background(), "Working", "skipped")
	require.NoError(t, err)

	assert.Len(t, fc.IssueComments, 1, "skip reason is informative signal — should post even with on_failure")
}

func TestClientFactory_CompletionDisabled_DeleteError(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "disabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)
	require.NotEqual(t, "", n.startCommentID)

	fc2 := forge.NewFakeClient()
	fc2.Errors = map[string]error{"DeleteIssueComment": fmt.Errorf("forbidden")}

	var warnings []string
	n.SetWarnFunc(func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})
	n.SetClientFactory(func(ctx context.Context) (tracker.Client, error) {
		return tracker.NewForgeClient(fc2), nil
	})

	err = n.PostCompletion(context.Background(), "Working", "success")
	require.NoError(t, err, "should not return error — fail-open on cleanup")
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "forbidden")
}

func TestPostCompletionWithDetail_SkippedShowsReason(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Working"))

	completionTime := fixedTime().Add(2 * time.Minute)
	n.now = func() time.Time { return completionTime }

	err := n.PostCompletionWithDetail(context.Background(), "Working", "skipped",
		"PR #123 already addresses this issue")
	require.NoError(t, err)

	require.Len(t, fc.UpdatedComments, 1)
	assert.Contains(t, fc.UpdatedComments[0].Body, "⏭️ Skipped (PR #123 already addresses this issue)")
}

func TestPostCompletionWithDetail_CancelledBuiltInReviewShowsRetryGuidance(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)
	n.SetCancellationGuidance("**Automated review did not complete for this commit. Review the current pull request HEAD before merging. Comment `/fs-review` to retry.**")
	require.NoError(t, n.PostStart(context.Background(), "Reviewing this PR"))

	err := n.PostCompletionWithDetail(context.Background(), "Reviewing this PR", "cancelled", "")
	require.NoError(t, err)

	require.Len(t, fc.UpdatedComments, 1)
	assert.Contains(t, fc.UpdatedComments[0].Body, "Automated review did not complete for this commit")
	assert.Contains(t, fc.UpdatedComments[0].Body, "Comment `/fs-review` to retry")
}

func TestPostCompletionWithDetail_CancelledShowsCallerSuppliedGuidance(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)
	n.SetCancellationGuidance("**Retry with the caller's command.**")
	require.NoError(t, n.PostStart(context.Background(), "Working"))

	require.NoError(t, n.PostCompletionWithDetail(context.Background(), "Working", "cancelled", ""))

	require.Len(t, fc.UpdatedComments, 1)
	assert.Contains(t, fc.UpdatedComments[0].Body, "**Retry with the caller's command.**")
	assert.NotContains(t, fc.UpdatedComments[0].Body, "/fs-review")
}

func TestPostCompletionWithDetail_CancelledNonReviewDoesNotShowRetryGuidance(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)
	require.NoError(t, n.PostStart(context.Background(), "Reviewing this PR"))

	err := n.PostCompletionWithDetail(context.Background(), "Reviewing this PR", "cancelled", "")
	require.NoError(t, err)

	require.Len(t, fc.UpdatedComments, 1)
	assert.NotContains(t, fc.UpdatedComments[0].Body, "Comment `/fs-review` to retry")
}

func TestSanitizeDetail(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		in   string
		want string
	}{
		"empty":                    {"", ""},
		"plain":                    {"open PR exists", "open PR exists"},
		"newline collapses":        {"line one\nline two", "line one line two"},
		"CR collapses":             {"a\rb", "a b"},
		"tabs and NUL collapse":    {"a\t\x00b", "a b"},
		"runs of space collapse":   {"a   b", "a b"},
		"trims":                    {"  padded  ", "padded"},
		"HTML comment neutralized": {"<!-- fullsend:status:terminal -->", "&lt;!-- fullsend:status:terminal -->"},
		"markdown link neutralized": {"see [details](https://evil.example)",
			"see &#91;details](https://evil.example)"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, sanitizeDetail(tc.in))
		})
	}
}

func TestSanitizeDetail_Truncates(t *testing.T) {
	t.Parallel()

	got := sanitizeDetail(strings.Repeat("x", maxDetailLen+50))
	assert.Equal(t, strings.Repeat("x", maxDetailLen)+"…", got)
}

// A reason is script-controlled text, so it must not be able to forge the
// marker comments ReconcileOrphaned depends on, nor escape the status line.
func TestPostCompletionWithDetail_DetailCannotForgeMarkers(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)
	require.NoError(t, n.PostStart(context.Background(), "Working"))

	err := n.PostCompletionWithDetail(context.Background(), "Working", "skipped",
		"evil\n<!-- fullsend:agent-status:999 -->")
	require.NoError(t, err)

	body := fc.UpdatedComments[0].Body
	assert.NotContains(t, body, "<!-- fullsend:agent-status:999")
	assert.Equal(t, 1, strings.Count(body, "<!-- fullsend:agent-status"))
	assert.Equal(t, 1, strings.Count(body, terminalTag))
	assert.Contains(t, body, "⏭️ Skipped (evil &lt;!-- fullsend:agent-status:999 -->)")
}

// Verify that buildStartBody, buildCompletionBody, and
// buildInterruptedBody use \n\n (paragraph break) between the status
// line and the metadata line. A bare \n renders as inline whitespace
// on GitLab (strict CommonMark), collapsing the two lines into one.
func TestParagraphBreak_BetweenStatusAndMetadata(t *testing.T) {
	t.Run("start body", func(t *testing.T) {
		fc := forge.NewFakeClient()
		cfg := config.StatusNotificationConfig{}
		n, fc := newTestNotifier(fc, cfg)

		err := n.PostStart(context.Background(), "Triaging issue")
		require.NoError(t, err)

		body := fc.IssueComments["org/repo/7"][0].Body
		assert.Contains(t, body, "Started 2:34 PM UTC\n\nCommit:",
			"start body should use paragraph break before metadata line")
	})

	t.Run("completion body", func(t *testing.T) {
		fc := forge.NewFakeClient()
		cfg := config.StatusNotificationConfig{
			Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
		}
		n, fc := newTestNotifier(fc, cfg)

		require.NoError(t, n.PostStart(context.Background(), "Triaging issue"))
		n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
		require.NoError(t, n.PostCompletion(context.Background(), "Triaging issue", "success"))

		require.Len(t, fc.UpdatedComments, 1)
		body := fc.UpdatedComments[0].Body
		assert.Contains(t, body, "Completed 2:39 PM UTC\n\nCommit:",
			"completion body should use paragraph break before metadata line")
	})

	t.Run("interrupted body", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "fullsend-bot[bot]"
		fc.IssueComments = map[string][]forge.IssueComment{}
		setNow(t, time.Date(2026, 6, 3, 7, 12, 0, 0, time.UTC))

		fc.IssueComments["org/repo/7"] = []forge.IssueComment{
			{
				ID:     42,
				Body:   "<!-- fullsend:agent-status:run-99 -->\n🤖 Code · Started 6:43 AM UTC\nCommit: `abc1234` · [View workflow run →](https://ci/run/99)",
				Author: "fullsend-bot[bot]",
			},
		}

		tc := tracker.NewForgeClient(fc)
		err := ReconcileOrphaned(context.Background(), tc, "org/repo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
		require.NoError(t, err)

		require.Len(t, fc.UpdatedComments, 1)
		body := fc.UpdatedComments[0].Body
		assert.Contains(t, body, "Ended 7:12 AM UTC\n\nCommit:",
			"interrupted body should use paragraph break before metadata line")
	})
}

func TestBuildRunInfoFooter_DifferentModels(t *testing.T) {
	info := &RunInfo{
		Runtime:        "pi",
		RequestedModel: "haiku",
		ReportedModel:  "gemini-2.5-pro",
		Effort:         "medium",
		CostUSD:        0.42,
	}
	footer := BuildRunInfoFooter(info)
	assert.Equal(t, "Runtime: pi · Model: haiku → gemini-2.5-pro · Effort: medium · Cost: $0.42", footer)
}

func TestBuildRunInfoFooter_SameModel(t *testing.T) {
	info := &RunInfo{
		Runtime:        "claude",
		RequestedModel: "sonnet",
		ReportedModel:  "sonnet",
		Effort:         "high",
		CostUSD:        1.23,
	}
	footer := BuildRunInfoFooter(info)
	assert.Equal(t, "Runtime: claude · Model: sonnet · Effort: high · Cost: $1.23", footer)
}

func TestBuildRunInfoFooter_UnknownFieldsOmitted(t *testing.T) {
	info := &RunInfo{
		Runtime:        "pi",
		RequestedModel: "haiku",
	}
	footer := BuildRunInfoFooter(info)
	assert.Equal(t, "Runtime: pi · Model: haiku", footer)
}

func TestBuildRunInfoFooter_NilReturnsEmpty(t *testing.T) {
	assert.Equal(t, "", BuildRunInfoFooter(nil))
}

func TestBuildRunInfoFooter_AllFieldsEmpty(t *testing.T) {
	info := &RunInfo{}
	assert.Equal(t, "", BuildRunInfoFooter(info))
}

func TestCompletionBody_IncludesRunInfoFooter(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Code")
	require.NoError(t, err)

	n.SetRunInfo(RunInfo{
		Runtime:        "claude",
		RequestedModel: "sonnet",
		ReportedModel:  "sonnet",
		Effort:         "high",
		CostUSD:        1.50,
	})

	completionTime := fixedTime().Add(7 * time.Minute)
	n.now = func() time.Time { return completionTime }

	err = n.PostCompletion(context.Background(), "Code", "success")
	require.NoError(t, err)

	require.Len(t, fc.UpdatedComments, 1)
	body := fc.UpdatedComments[0].Body
	assert.Contains(t, body, "Runtime: claude · Model: sonnet · Effort: high · Cost: $1.50")
}

func TestCompletionBody_RunInfoFooterWithModelDiff(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Code")
	require.NoError(t, err)

	n.SetRunInfo(RunInfo{
		Runtime:        "pi",
		RequestedModel: "haiku",
		ReportedModel:  "gemini-2.5-pro",
		Effort:         "medium",
		CostUSD:        0.42,
	})

	n.now = func() time.Time { return fixedTime().Add(7 * time.Minute) }
	err = n.PostCompletion(context.Background(), "Code", "success")
	require.NoError(t, err)

	require.Len(t, fc.UpdatedComments, 1)
	body := fc.UpdatedComments[0].Body
	assert.Contains(t, body, "Runtime: pi · Model: haiku → gemini-2.5-pro · Effort: medium · Cost: $0.42")
}

// --- Reaction tests ---

func TestPostStart_ReactionEnabled(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Reaction: config.ReactionNotificationConfig{Start: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)

	require.Len(t, fc.AddedReactions, 1)
	assert.Equal(t, forge.ReactionRecord{ID: 1, Owner: "org", Repo: "repo", Number: 7, Content: "eyes"}, fc.AddedReactions[0])
}

func TestPostStart_ReactionDisabledByDefault(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err)

	assert.Empty(t, fc.AddedReactions, "reactions are opt-in, unlike comments")
}

func TestPostCompletion_ReactionSuccess(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment:  config.CommentNotificationConfig{Start: "disabled", Completion: "disabled"},
		Reaction: config.ReactionNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Working"))
	require.Len(t, fc.AddedReactions, 1)
	startReactionID := int64(1)

	require.NoError(t, n.PostCompletion(context.Background(), "Working", "success"))

	assert.Equal(t, []int64{startReactionID}, fc.DeletedReactions, "start reaction is replaced, not stacked")
	require.Len(t, fc.AddedReactions, 2)
	assert.Equal(t, "+1", fc.AddedReactions[1].Content)
}

func TestPostCompletion_ReactionFailure(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment:  config.CommentNotificationConfig{Start: "disabled", Completion: "disabled"},
		Reaction: config.ReactionNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Working"))
	require.NoError(t, n.PostCompletion(context.Background(), "Working", "failure"))

	require.Len(t, fc.AddedReactions, 2)
	assert.Equal(t, "confused", fc.AddedReactions[1].Content)
}

func TestPostCompletion_ReactionOnFailure_SuppressedOnSuccess(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment:  config.CommentNotificationConfig{Start: "disabled", Completion: "disabled"},
		Reaction: config.ReactionNotificationConfig{Start: "enabled", Completion: "on_failure"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Working"))
	require.NoError(t, n.PostCompletion(context.Background(), "Working", "success"))

	assert.Len(t, fc.AddedReactions, 1, "no completion reaction added on success")
	assert.Equal(t, []int64{1}, fc.DeletedReactions, "start reaction is cleaned up, leaving no trace")
}

func TestPostCompletion_ReactionOnFailure_FiresOnFailure(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment:  config.CommentNotificationConfig{Start: "disabled", Completion: "disabled"},
		Reaction: config.ReactionNotificationConfig{Start: "enabled", Completion: "on_failure"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Working"))
	require.NoError(t, n.PostCompletion(context.Background(), "Working", "failure"))

	require.Len(t, fc.AddedReactions, 2)
	assert.Equal(t, "confused", fc.AddedReactions[1].Content)
}

func TestPostCompletion_ReactionDisabled_CleansUpStartReaction(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment:  config.CommentNotificationConfig{Start: "disabled", Completion: "disabled"},
		Reaction: config.ReactionNotificationConfig{Start: "enabled", Completion: "disabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Working"))
	require.NoError(t, n.PostCompletion(context.Background(), "Working", "success"))

	assert.Empty(t, fc.AddedReactions[1:], "no completion reaction posted")
	assert.Equal(t, []int64{1}, fc.DeletedReactions)
}

func TestPostCompletion_ReactionNoStartReaction(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment:  config.CommentNotificationConfig{Start: "disabled", Completion: "disabled"},
		Reaction: config.ReactionNotificationConfig{Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Working"))
	require.NoError(t, n.PostCompletion(context.Background(), "Working", "success"))

	assert.Empty(t, fc.DeletedReactions, "nothing to clean up when start reaction was never posted")
	require.Len(t, fc.AddedReactions, 1)
	assert.Equal(t, "+1", fc.AddedReactions[0].Content)
}

func TestPostStart_ReactionErrorIsNonFatal(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.Errors = map[string]error{"AddIssueReaction": fmt.Errorf("boom")}
	cfg := config.StatusNotificationConfig{
		Reaction: config.ReactionNotificationConfig{Start: "enabled"},
	}
	n, _ := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Working")
	require.NoError(t, err, "a failed reaction should not fail the run")
}

// A comment API failure should leave the start reaction in place rather
// than swapping it to reflect a completion that was never successfully
// recorded — otherwise the reaction and comment tell contradictory stories.
func TestPostCompletion_ReactionNotSwappedWhenCommentFails(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment:  config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
		Reaction: config.ReactionNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Working"))
	require.Len(t, fc.AddedReactions, 1)

	fc.Errors = map[string]error{"UpdateIssueComment": fmt.Errorf("boom")}

	err := n.PostCompletion(context.Background(), "Working", "success")
	require.Error(t, err)

	assert.Empty(t, fc.DeletedReactions, "start reaction should survive a failed completion comment")
	assert.Len(t, fc.AddedReactions, 1, "no completion reaction should be posted when the comment fails")
}

// --- Comment-targeted reaction tests (slash-command triggered runs) ---

func TestPostStart_ReactionTargetsTriggeringComment(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Reaction: config.ReactionNotificationConfig{Start: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)
	n.SetTriggerCommentID("555")

	require.NoError(t, n.PostStart(context.Background(), "Working"))

	assert.Empty(t, fc.AddedReactions, "should not react to the issue/PR when triggered by a slash command")
	require.Len(t, fc.AddedCommentReactions, 1)
	assert.Equal(t, forge.CommentReactionRecord{Owner: "org", Repo: "repo", CommentID: 555, Content: "eyes"}, fc.AddedCommentReactions[0])
}

func TestPostCompletion_ReactionTargetsTriggeringComment(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Reaction: config.ReactionNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)
	n.SetTriggerCommentID("555")

	require.NoError(t, n.PostStart(context.Background(), "Working"))
	require.NoError(t, n.PostCompletion(context.Background(), "Working", "success"))

	assert.Empty(t, fc.DeletedReactions, "cleanup should target the comment reaction, not the issue reaction")
	require.Len(t, fc.DeletedCommentReactions, 1)
	assert.Empty(t, fc.AddedReactions)
	require.Len(t, fc.AddedCommentReactions, 2)
	assert.Equal(t, "+1", fc.AddedCommentReactions[1].Content)
}

// --- Tracker-agnostic destination test ---

func TestNotifier_ReactionsSkippedForNonReactorTracker(t *testing.T) {
	// Simulate a tracker.Client that does NOT implement tracker.Reactor
	// (like a Jira client — Jira Cloud supports comment reactions but not
	// issue reactions, so JiraClient doesn't implement the full Reactor
	// interface). Reactions should be silently skipped.
	jiraFake, err := tracker.NewFakeJiraClient("https://acme.atlassian.net")
	require.NoError(t, err)

	cfg := config.StatusNotificationConfig{
		Comment:  config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
		Reaction: config.ReactionNotificationConfig{Start: "enabled", Completion: "enabled"},
	}

	n := New(jiraFake, cfg, "PROJ", 123, "https://ci/run/42", "a1b2c3d4e5f6789", "run-42")
	n.now = fixedTime

	require.NoError(t, n.PostStart(context.Background(), "Code"))
	require.NotEqual(t, "", n.startCommentID, "comment should still be posted")
	assert.Equal(t, int64(0), n.startReactionID, "no reaction on non-Reactor tracker")

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Code", "success"))

	comments, err := jiraFake.ListComments(context.Background(), "PROJ", 123)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.NotContains(t, string(comments[0].Body), "fullsend:agent-status")
	assert.NotContains(t, string(comments[0].Body), "fullsend:status:terminal")
}

func TestJiraMarkerMatchesAcrossCreationAndReconciliation(t *testing.T) {
	// Verify that a status comment created by a Jira-backed notifier
	// can be found and finalized by ReconcileOrphaned using the same
	// runID. Jira stores the marker and terminal state in comment properties,
	// keeping both implementation details out of the visible body.
	jiraFake, err := tracker.NewFakeJiraClient("https://acme.atlassian.net")
	require.NoError(t, err)

	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}

	const runID = "gh-run-98765"
	n := New(jiraFake, cfg, "PROJ", 42, "https://ci/run/98765", "", runID)
	n.now = fixedTime

	ctx := context.Background()
	require.NoError(t, n.PostStart(ctx, "Triaging issue"))
	require.NotEqual(t, "", n.startCommentID, "start comment should have been posted")

	// Simulate the process being hard-killed before PostCompletion.
	// ReconcileOrphaned should find and update the orphaned comment.
	reconcileTime := fixedTime().Add(10 * time.Minute)
	setNow(t, reconcileTime)

	err = ReconcileOrphaned(ctx, jiraFake, "PROJ", 42, runID, "https://ci/run/98765", "", ReasonTerminated, "", "", false, "Triage", ReconcileOptions{})
	require.NoError(t, err)

	// The comment should have been updated to a terminated state.
	comments, listErr := jiraFake.ListComments(ctx, "PROJ", 42)
	require.NoError(t, listErr)
	require.Len(t, comments, 1)
	assert.Contains(t, string(comments[0].Body), "Terminated", "orphaned comment should be finalized")
	assert.NotContains(t, string(comments[0].Body), "fullsend:agent-status")
	assert.NotContains(t, string(comments[0].Body), "fullsend:status:terminal")

	statusComment, terminal, findErr := jiraFake.FindStatusComment(ctx, "PROJ", 42, mustBuildMarker(runID))
	require.NoError(t, findErr)
	require.NotNil(t, statusComment)
	assert.True(t, terminal)
}

func TestJiraCompletionDisabled_CleansUpStartComment(t *testing.T) {
	jiraFake, err := tracker.NewFakeJiraClient("https://acme.atlassian.net")
	require.NoError(t, err)

	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "disabled"},
	}
	n := New(jiraFake, cfg, "PROJ", 42, "https://ci/run/42", "", "run-42")
	n.now = fixedTime

	ctx := context.Background()
	require.NoError(t, n.PostStart(ctx, "Working"))
	require.NotEmpty(t, n.startCommentID)

	require.NoError(t, n.PostCompletion(ctx, "Working", "success"))
	comments, err := jiraFake.ListComments(ctx, "PROJ", 42)
	require.NoError(t, err)
	assert.Empty(t, comments, "suppressed Jira completion should delete the start comment")
}
