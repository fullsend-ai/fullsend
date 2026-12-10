package statuscomment

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// Interleaved runs of the same bot (#10277): two CI runs can interleave
// their comments — A start, B start, A result, B result — and the
// timeline scan must never claim another run's result as its merge
// target. post-review scopes the review marker with the posting run's CI
// run ID ("<!-- fullsend:review-agent:<runID> -->"), and the preferred
// result claim accepts only this run's scoped form, plus the plain legacy
// marker that keeps the positional rule for older comments. These tests
// interleave two review runs per tracker and complete them in the order
// that exercises the claim: B first — its scan sees A's result before its
// own — then A, whose start comment B never touched.

// interleaveCfg is the review-run notification config both runs use.
func interleaveCfg() config.StatusNotificationConfig {
	return config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
}

// fakeForgeCommentID parses a numeric fake forge comment ID.
func fakeForgeCommentID(t *testing.T, id string) int {
	t.Helper()
	n, err := strconv.Atoi(id)
	require.NoError(t, err)
	return n
}

// TestPostCompletion_InterleavedRuns_GitHubEachRunMergesOwnResult drives
// the interleave on the GitHub forge fake: run B's completion must skip
// run A's run-scoped result and merge only run B's, and run A's
// completion must then merge only run A's — each run's comments and no
// other run's are rewritten, and each start comment is removed by its own
// run.
func TestPostCompletion_InterleavedRuns_GitHubEachRunMergesOwnResult(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	cfg := interleaveCfg()
	tc := tracker.NewForgeClient(fc)

	runA := New(tc, cfg, "org/repo", 7, "https://ci/run/A", "a1b2c3d4e5f6789", "run-A")
	runB := New(tc, cfg, "org/repo", 7, "https://ci/run/B", "a1b2c3d4e5f6789", "run-B")
	runA.now = fixedTime
	runB.now = fixedTime
	runA.SetPreferredResultMarker(testPreferredMarker)
	runB.SetPreferredResultMarker(testPreferredMarker)

	ctx := context.Background()
	// A start, B start, A result, B result.
	require.NoError(t, runA.PostStart(ctx, "Reviewing pull request"))
	require.NoError(t, runB.PostStart(ctx, "Reviewing pull request"))
	startAID := fakeForgeCommentID(t, runA.startCommentID)
	startBID := fakeForgeCommentID(t, runB.startCommentID)
	const resultABody = "<!-- fullsend:review-agent:run-A -->\n**Review A**\n\n- run A finding"
	const resultBBody = "<!-- fullsend:review-agent:run-B -->\n**Review B**\n\n- run B finding"
	resultA, err := fc.CreateIssueComment(ctx, "org", "repo", 7, resultABody)
	require.NoError(t, err)
	resultB, err := fc.CreateIssueComment(ctx, "org", "repo", 7, resultBBody)
	require.NoError(t, err)

	// Run B completes first — the order whose positional scan today grabs
	// the first review-marked comment, run A's.
	runB.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, runB.PostCompletion(ctx, "Reviewing pull request", "success"))

	// Run B merged into its own result and removed its own start
	// comment; run A's start and result are untouched.
	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 3, "run B's start comment is deleted, everything else remains")
	byID := make(map[int]forge.IssueComment, len(comments))
	for _, c := range comments {
		byID[c.ID] = c
	}
	assert.Equal(t, resultABody, byID[resultA.ID].Body,
		"run A's result must stay exactly as posted when run B completes")
	assert.Contains(t, byID[startAID].Body, "Started 2:34 PM UTC",
		"run A's start comment must still be the one run A posted")
	mergedB := byID[resultB.ID].Body
	assert.Contains(t, mergedB, "**Review B**", "run B's result is merged into its own comment")
	assert.Contains(t, mergedB, "Finished Reviewing pull request")
	assert.Contains(t, mergedB, "<!-- fullsend:agent-status:run-B -->",
		"the merged comment carries run B's status marker")
	assert.Contains(t, mergedB, "<!-- fullsend:status:terminal -->")
	assert.Contains(t, mergedB, "<!-- fullsend:review-agent:run-B -->")
	assert.NotContains(t, mergedB, "run-A", "run B's merged comment carries none of run A's markers")
	assert.Equal(t, []int{startBID}, fc.DeletedComments,
		"run B removed only its own start comment")

	// Run A completes and merges into its own result comment.
	runA.now = func() time.Time { return fixedTime().Add(6 * time.Minute) }
	require.NoError(t, runA.PostCompletion(ctx, "Reviewing pull request", "success"))

	comments = fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 2,
		"each run ends as exactly one comment: its own merged result")
	byID = make(map[int]forge.IssueComment, len(comments))
	for _, c := range comments {
		byID[c.ID] = c
	}
	mergedA := byID[resultA.ID].Body
	assert.Contains(t, mergedA, "**Review A**", "run A's result content survives the merge verbatim")
	assert.Contains(t, mergedA, "Finished Reviewing pull request")
	assert.Contains(t, mergedA, "<!-- fullsend:agent-status:run-A -->")
	assert.Contains(t, mergedA, "<!-- fullsend:status:terminal -->")
	assert.Contains(t, mergedA, "<!-- fullsend:review-agent:run-A -->")
	assert.NotContains(t, mergedA, "run-B", "run A's merged comment carries none of run B's markers")
	assert.Contains(t, byID[resultB.ID].Body, "<!-- fullsend:agent-status:run-B -->",
		"run B's merged comment is not rewritten by run A's completion")
	assert.Equal(t, []int{startBID, startAID}, fc.DeletedComments,
		"each run removed only its own start comment")
}

// TestPostCompletion_InterleavedRuns_GitLabEachRunMergesOwnResult is the
// GitLab leg: the same interleave over the production gitlab.LiveClient
// against the stateful note fake, so the run-affine claim is verified on
// the wire form too — GitLab stores note bodies as written, so the
// scoped marker reaches the timeline scan byte-for-byte.
func TestPostCompletion_InterleavedRuns_GitLabEachRunMergesOwnResult(t *testing.T) {
	f := newGitlabNoteFake(t)
	tc, err := f.client()
	require.NoError(t, err)
	cfg := interleaveCfg()

	runA := New(tc, cfg, "myorg/myrepo", 7, "https://ci/run/A", "a1b2c3d4e5f6789", "run-A")
	runB := New(tc, cfg, "myorg/myrepo", 7, "https://ci/run/B", "a1b2c3d4e5f6789", "run-B")
	runA.now = fixedTime
	runB.now = fixedTime
	runA.SetPreferredResultMarker(testPreferredMarker)
	runB.SetPreferredResultMarker(testPreferredMarker)

	ctx := context.Background()
	// A start, B start, A result, B result.
	require.NoError(t, runA.PostStart(ctx, "Reviewing pull request"))
	startAID := fakeForgeCommentID(t, runA.startCommentID)
	require.NoError(t, runB.PostStart(ctx, "Reviewing pull request"))
	startBID := fakeForgeCommentID(t, runB.startCommentID)
	const resultABody = "<!-- fullsend:review-agent:run-A -->\n**Review A**\n\n- run A finding"
	const resultBBody = "<!-- fullsend:review-agent:run-B -->\n**Review B**\n\n- run B finding"
	resultA, err := tc.CreateComment(ctx, "myorg/myrepo", 7, tracker.Body(resultABody))
	require.NoError(t, err)
	resultAID := fakeForgeCommentID(t, resultA.ID)
	resultB, err := tc.CreateComment(ctx, "myorg/myrepo", 7, tracker.Body(resultBBody))
	require.NoError(t, err)
	resultBID := fakeForgeCommentID(t, resultB.ID)

	// Run B completes first: its scan sees run A's result before its own.
	runB.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, runB.PostCompletion(ctx, "Reviewing pull request", "success"))

	// Run B rewrote exactly its own result note and deleted exactly its
	// own start note; run A's notes are untouched.
	f.mu.Lock()
	require.Len(t, f.deleted, 1, "exactly run B's start note is deleted")
	assert.True(t, f.deleted[startBID], "the deleted note is run B's own start note")
	require.Len(t, f.updated, 1, "exactly run B's result note is rewritten")
	updatedID, updatedBody := 0, ""
	for id, body := range f.updated {
		updatedID, updatedBody = id, body
	}
	byID := make(map[int]gitlabFakeNote, len(f.notes))
	for _, note := range f.notes {
		byID[note.ID] = note
	}
	f.mu.Unlock()
	assert.Equal(t, resultBID, updatedID, "the rewritten note is run B's result")
	assert.Contains(t, updatedBody, "**Review B**")
	assert.Contains(t, updatedBody, "<!-- fullsend:agent-status:run-B -->")
	assert.NotContains(t, updatedBody, "run-A")
	assert.Equal(t, resultABody, byID[resultAID].Body,
		"run A's result note must stay exactly as posted when run B completes")
	assert.Contains(t, byID[startAID].Body, "Started 2:34 PM UTC",
		"run A's start note must still be the one run A posted")

	// Run A completes and merges into its own result note.
	runA.now = func() time.Time { return fixedTime().Add(6 * time.Minute) }
	require.NoError(t, runA.PostCompletion(ctx, "Reviewing pull request", "success"))

	bodies := f.bodies()
	require.Len(t, bodies, 2, "each run ends as exactly one note: its own merged result")
	assert.Contains(t, bodies[0], "**Review A**")
	assert.Contains(t, bodies[0], "Finished Reviewing pull request")
	assert.Contains(t, bodies[0], "<!-- fullsend:agent-status:run-A -->")
	assert.Contains(t, bodies[0], "<!-- fullsend:review-agent:run-A -->")
	assert.NotContains(t, bodies[0], "run-B")
	assert.Contains(t, bodies[1], "**Review B**")
	assert.Contains(t, bodies[1], "<!-- fullsend:agent-status:run-B -->")
	assert.NotContains(t, bodies[1], "run-A")
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Equal(t, 0, f.projectListCalls,
		"the interleaved merges stay on the direct note endpoints")
}

// TestPostCompletion_InterleavedRuns_JiraDocumentsThePropertyStorageException
// is the Jira leg. A Jira review run posts its result through the issues
// post-comment door, which stores the marker as a comment entity
// property: the body carries no marker at all, so the run-affine claim
// never fires and no interleaved result is ever a merge target — the
// runs complete as their own comments, exactly as before #10277. The
// same thread still sees two interleaved review runs, and neither
// rewrites the other's result.
func TestPostCompletion_InterleavedRuns_JiraDocumentsThePropertyStorageException(t *testing.T) {
	jiraFake, err := tracker.NewFakeJiraClient("https://jira.example.com")
	require.NoError(t, err)
	cfg := interleaveCfg()

	runA := New(jiraFake, cfg, "PROJ", 42, "https://ci/run/A", "", "run-A")
	runB := New(jiraFake, cfg, "PROJ", 42, "https://ci/run/B", "", "run-B")
	runA.now = fixedTime
	runB.now = fixedTime
	runA.SetPreferredResultMarker(testPreferredMarker)
	runB.SetPreferredResultMarker(testPreferredMarker)

	ctx := context.Background()
	// A start, B start, A result, B result — the results stored the way
	// the Jira posting door creates them, marker as a property only.
	require.NoError(t, runA.PostStart(ctx, "Reviewing issue"))
	startA := runA.startCommentID
	require.NoError(t, runB.PostStart(ctx, "Reviewing issue"))
	const resultABody = "**Review A**\n\n- run A finding"
	const resultBBody = "**Review B**\n\n- run B finding"
	resultA, err := jiraFake.CreateCommentWithMarker(ctx, "PROJ", 42, tracker.Body(resultABody), testPreferredMarker)
	require.NoError(t, err)
	resultB, err := jiraFake.CreateCommentWithMarker(ctx, "PROJ", 42, tracker.Body(resultBBody), testPreferredMarker)
	require.NoError(t, err)

	// Run B completes first: no body carries either run's claim, so run
	// B posts its own completion and removes its own start comment.
	runB.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, runB.PostCompletion(ctx, "Reviewing issue", "success"))

	comments, err := jiraFake.ListComments(ctx, "PROJ", 42)
	require.NoError(t, err)
	require.Len(t, comments, 4,
		"no merge happens on Jira: A's start, both results and B's separate completion remain")
	for _, c := range comments {
		switch c.ID {
		case startA:
			assert.Contains(t, string(c.Body), "Started 2:34 PM UTC",
				"run A's start comment is untouched while run B completes")
		case resultA.ID:
			assert.Equal(t, resultABody, string(c.Body),
				"run A's result stays as posted: its marker is a property, so no body claim exists")
		case resultB.ID:
			assert.Equal(t, resultBBody, string(c.Body),
				"run B's own result stays as posted too: there is no body marker to claim")
		}
	}

	// Run A's completion claims no result — its scan is bounded by run
	// B's terminal completion comment — so it finalizes its own start
	// comment in place: still no result rewritten.
	runA.now = func() time.Time { return fixedTime().Add(6 * time.Minute) }
	require.NoError(t, runA.PostCompletion(ctx, "Reviewing issue", "success"))

	comments, err = jiraFake.ListComments(ctx, "PROJ", 42)
	require.NoError(t, err)
	require.Len(t, comments, 4, "run A finalized its start in place and added nothing")
	for _, c := range comments {
		switch c.ID {
		case startA:
			assert.Contains(t, string(c.Body), "Finished Reviewing issue",
				"run A's terminal status lives on its own start comment")
		case resultA.ID:
			assert.Equal(t, resultABody, string(c.Body),
				"run A's result is not rewritten by its own completion either")
		case resultB.ID:
			assert.Equal(t, resultBBody, string(c.Body),
				"run B's result is not rewritten by run A's completion")
		}
	}

	// Each run's terminal state is recorded on its own comment only.
	statusA, terminalA, err := jiraFake.FindStatusComment(ctx, "PROJ", 42, mustBuildMarker("run-A"))
	require.NoError(t, err)
	require.NotNil(t, statusA)
	assert.Equal(t, startA, statusA.ID)
	assert.True(t, terminalA)
	statusB, terminalB, err := jiraFake.FindStatusComment(ctx, "PROJ", 42, mustBuildMarker("run-B"))
	require.NoError(t, err)
	require.NotNil(t, statusB)
	assert.NotEqual(t, runB.startCommentID, statusB.ID,
		"run B's terminal state moved to its separate completion comment")
	assert.True(t, terminalB)

	// The unmerged results keep no status classification.
	for _, result := range []tracker.Comment{*resultA, *resultB} {
		isStatus, err := jiraFake.IsStatusComment(ctx, "PROJ", 42, result.ID)
		require.NoError(t, err)
		assert.False(t, isStatus, "an unmerged result stays unclassified: no merge recorded it as status")
	}
}

// TestPostCompletion_PlainLegacyResultKeepsPositionalRule pins the legacy
// half of the claim (#10277): a comment with no run scope posted by an
// older CLI (or outside CI) keeps today's positional rule — it is the
// merge target — while another run's scoped marker sitting before it on
// the timeline is skipped and left exactly as posted.
func TestPostCompletion_PlainLegacyResultKeepsPositionalRule(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)
	n.SetPreferredResultMarker(testPreferredMarker)

	ctx := context.Background()
	require.NoError(t, n.PostStart(ctx, "Reviewing pull request"))
	const otherRunBody = "<!-- fullsend:review-agent:run-4056 -->\n**Another run's review**"
	_, err := fc.CreateIssueComment(ctx, "org", "repo", 7, otherRunBody)
	require.NoError(t, err)
	const legacyBody = "<!-- fullsend:review-agent -->\n**Legacy review**\n\n- plain marker, older CLI"
	legacy, err := fc.CreateIssueComment(ctx, "org", "repo", 7, legacyBody)
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(ctx, "Reviewing pull request", "success"))

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 2,
		"the start comment is deleted; the other run's comment and the legacy result remain")
	assert.Equal(t, otherRunBody, comments[0].Body,
		"another run's scoped result is never chosen and must stay exactly as posted")
	assert.Equal(t, legacy.ID, comments[1].ID,
		"the plain legacy marker keeps today's positional rule and is the merge target")
	assert.Contains(t, comments[1].Body, "**Legacy review**")
	assert.Contains(t, comments[1].Body, "Finished Reviewing pull request")
	assert.Contains(t, comments[1].Body, "<!-- fullsend:agent-status:run-42 -->")
	assert.NotContains(t, comments[1].Body, "run-4056",
		"the other run's marker never enters this run's merged comment")
}
