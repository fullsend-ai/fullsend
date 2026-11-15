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

// Issue #9335: one comment per agent run. When the agent's result posts
// successfully and nothing else happened in between, the result absorbs the
// status comment: the thread is left with exactly one comment for the run,
// carrying the result, the terminal status and the run details (start and
// completion time, commit, workflow run link, runtime, model, effort, cost),
// with everything but the outcome and a short summary folded into
// <details> sections. The hidden markers both sides depend on — the run's
// status marker and the agent's result marker — stay in the merged comment.

// visibleLines counts the lines a reader sees with every <details> section
// collapsed: blank lines, HTML comment lines (invisible when rendered) and
// everything inside a <details>…</details> block are excluded.
func visibleLines(body string) int {
	inDetails := false
	count := 0
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.Contains(trimmed, "<details") {
			inDetails = true
		}
		if inDetails {
			if strings.Contains(trimmed, "</details>") {
				inDetails = false
			}
			continue
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "<!--") {
			continue
		}
		count++
	}
	return count
}

func TestPostCompletion_MergesStatusAndResultIntoOneComment(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)
	n.SetRunInfo(RunInfo{
		Runtime:        "claude",
		RequestedModel: "sonnet",
		Effort:         "high",
		CostUSD:        0.5,
	})

	err := n.PostStart(context.Background(), "Triaging issue")
	require.NoError(t, err)

	// The agent's post step posts the result as its own comment, the way
	// `fullsend issues post-comment` does today: same bot identity, the
	// agent's marker, no status marker.
	_, err = fc.CreateIssueComment(context.Background(), "org", "repo", 7,
		"<!-- fullsend:triage-agent -->\n**Triage complete**\n\n- P1: parser drops unknown flags\n- P2: stale cache key")
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	err = n.PostCompletion(context.Background(), "Triaging issue", "success")
	require.NoError(t, err)

	// A run with no other activity in between leaves exactly one comment.
	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1,
		"the status comment and the agent's result must merge into one comment when nothing else was posted in between")
	merged := comments[0].Body

	// The result is in the merged comment.
	assert.Contains(t, merged, "**Triage complete**", "the agent's result summary must be in the merged comment")
	assert.Contains(t, merged, "- P1: parser drops unknown flags", "the agent's result body must be in the merged comment")

	// The merged comment carries everything the status comment reported.
	assert.Contains(t, merged, "Finished", "the terminal status must be visible")
	assert.Contains(t, merged, "✅ Success")
	assert.Contains(t, merged, "Started 2:34 PM UTC")
	assert.Contains(t, merged, "Completed 2:39 PM UTC")
	assert.Contains(t, merged, "Commit: `a1b2c3d`")
	assert.Contains(t, merged, "[View workflow run →](https://ci/run/42)")
	assert.Contains(t, merged, "Runtime: claude")
	assert.Contains(t, merged, "Model: sonnet")
	assert.Contains(t, merged, "Effort: high")
	assert.Contains(t, merged, "Cost: $0.50")

	// The hidden markers the pipeline depends on are kept, so later runs
	// and other agents can still find the latest result and ReconcileOrphaned
	// can still see the run reached a terminal state.
	assert.Contains(t, merged, "<!-- fullsend:agent-status:run-42 -->")
	assert.Contains(t, merged, "<!-- fullsend:status:terminal -->")
	assert.Contains(t, merged, "<!-- fullsend:triage-agent -->")

	// The details are folded: with all sections collapsed the comment is
	// about ten lines or fewer.
	assert.Contains(t, merged, "<details", "everything but the outcome and a short summary sits in <details> sections")
	assert.LessOrEqual(t, visibleLines(merged), 10,
		"with all sections collapsed the merged comment must be about ten lines or fewer, got %d:\n%s",
		visibleLines(merged), merged)
}

// TestPostCompletion_NoResultPosted_StillLeavesFinishedStatus pins the
// fallback: a run whose result fails to post (or posts nothing, e.g. an ok
// triage with no comment) still leaves a visible Finished status, so a run
// is never silent. The merge must not remove that path.
func TestPostCompletion_NoResultPosted_StillLeavesFinishedStatus(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	err := n.PostStart(context.Background(), "Triaging issue")
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	err = n.PostCompletion(context.Background(), "Triaging issue", "success")
	require.NoError(t, err)

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1, "a run that posted no result leaves its one status comment")
	assert.Contains(t, comments[0].Body, "Finished Triaging issue")
	assert.Contains(t, comments[0].Body, "✅ Success")
	assert.Contains(t, comments[0].Body, "<!-- fullsend:status:terminal -->")
}
