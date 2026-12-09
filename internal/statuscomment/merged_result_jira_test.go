package statuscomment

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// The merge branch of PostCompletionWithDetail runs materially different
// code on Jira (#9335): the status marker and terminal state live in a
// comment entity property, not the body, so the agent's result comment —
// a comment the notifier did not create — is re-tagged by property, its
// visible body carries the terminal status header and the result, and the
// start comment is deleted.
func TestPostCompletion_JiraMergesStatusAndResultIntoOneComment(t *testing.T) {
	jiraFake, err := tracker.NewFakeJiraClient("https://jira.example.com")
	require.NoError(t, err)

	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n := New(jiraFake, cfg, "PROJ", 42, "https://ci/run/42", "a1b2c3d4e5f6789", "run-42")
	n.now = fixedTime
	n.SetRunInfo(RunInfo{Runtime: "claude", RequestedModel: "sonnet", Effort: "high", CostUSD: 0.5})

	ctx := context.Background()
	require.NoError(t, n.PostStart(ctx, "Triaging issue"))
	require.NotEmpty(t, n.startCommentID, "start comment should have been posted")

	// The agent's result the way the Jira posting path creates it: the
	// sticky marker stored as a comment property, no status property.
	const agentMarker = "<!-- fullsend:triage-agent -->"
	_, err = jiraFake.CreateCommentWithMarker(ctx, "PROJ", 42,
		tracker.Body("**Triage complete**\n\n- P1: parser drops unknown flags"), agentMarker)
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(ctx, "Triaging issue", "success"))

	// A run with no other activity in between leaves exactly one comment.
	comments, err := jiraFake.ListComments(ctx, "PROJ", 42)
	require.NoError(t, err)
	require.Len(t, comments, 1,
		"the status comment and the agent's result must merge into one comment when nothing else was posted in between")

	// The merged comment carries the terminal status and the result.
	body := string(comments[0].Body)
	assert.Contains(t, body, "Finished Triaging issue")
	assert.Contains(t, body, "Success")
	assert.Contains(t, body, "Triage complete")
	assert.Contains(t, body, "P1: parser drops unknown flags")

	// The run details are folded, not merely present (#9335 criterion 4).
	// The Jira write path converts the body to ADF, where a <details>
	// block becomes a native expand node — the only form Jira renders
	// collapsed — and this fake mirrors that conversion, so the body
	// read back carries the expand's round-tripped shape. Asserting that
	// shape, and the visible-line budget with the section collapsed, is
	// the evidence that Jira stores a collapsed section rather than the
	// run details as plain visible lines.
	assert.Contains(t, body, "<details><summary>Run details</summary>",
		"the run details must reach Jira as a folded (expand) section, not plain visible lines")
	assert.Contains(t, body, "a1b2c3d", "the run details fold carries the commit")
	assert.LessOrEqual(t, visibleLines(body), 10,
		"with all sections collapsed the merged comment must be about ten lines or fewer on Jira, got %d:\n%s",
		visibleLines(body), body)

	// The run's status is property-based on Jira: the merged comment —
	// not authored by the notifier — now carries this run's marker as a
	// terminal status property, so later runs and ReconcileOrphaned see
	// the run reached a terminal state.
	statusComment, terminal, findErr := jiraFake.FindStatusComment(ctx, "PROJ", 42, mustBuildMarker("run-42"))
	require.NoError(t, findErr)
	require.NotNil(t, statusComment, "the merged comment carries this run's status marker")
	assert.True(t, terminal, "the merged comment is terminal")
	assert.Equal(t, comments[0].ID, statusComment.ID)

	isStatus, err := jiraFake.IsStatusComment(ctx, "PROJ", 42, comments[0].ID)
	require.NoError(t, err)
	assert.True(t, isStatus, "analyzeTimeline classifies the merged comment as a status comment")
}

// A Markdown link title in the agent's result survives the Jira merge:
// the rewrite reads the result comment back as Markdown from its stored
// ADF and writes the merged body through ADF again, so the read
// conversion must keep the title the initial post stored in the link
// mark (#9335).
func TestPostCompletion_JiraMergeKeepsLinkTitles(t *testing.T) {
	jiraFake, err := tracker.NewFakeJiraClient("https://jira.example.com")
	require.NoError(t, err)

	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n := New(jiraFake, cfg, "PROJ", 42, "https://ci/run/42", "a1b2c3d4e5f6789", "run-42")
	n.now = fixedTime

	ctx := context.Background()
	require.NoError(t, n.PostStart(ctx, "Triaging issue"))

	const agentMarker = "<!-- fullsend:triage-agent -->"
	const resultBody = "Triage complete — see [the docs](https://example.com/docs \"Full documentation\")."
	_, err = jiraFake.CreateCommentWithMarker(ctx, "PROJ", 42, tracker.Body(resultBody), agentMarker)
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(ctx, "Triaging issue", "success"))

	comments, err := jiraFake.ListComments(ctx, "PROJ", 42)
	require.NoError(t, err)
	require.Len(t, comments, 1, "one comment per run")
	body := string(comments[0].Body)
	assert.Contains(t, body, `[the docs](https://example.com/docs "Full documentation")`,
		"the merged result must keep the link's title through the ADF round-trip")
}
