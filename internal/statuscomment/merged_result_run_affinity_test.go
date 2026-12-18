package statuscomment

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// Interleaved runs of the same bot (#10277, #9335): two CI runs can
// interleave their comments — A start, B start, A result, B result — and
// the timeline scan must never claim another run's result as its merge
// target. Every posting door keeps the agent result marker byte-for-byte
// in the body and carries the posting run's CI run ID in a separate
// hidden run marker beside it (tracker.RunMarkerBase,
// "<!-- fullsend:triage-agent-run:<runID> -->"; the Jira comment entity
// property stores the run-scoped form, and a marker outside the
// fullsend namespace has no run marker and keeps its plain form alone),
// and the preferred result claim accepts only this run's scoped form,
// plus the plain legacy marker that keeps the positional rule for older
// comments. These tests
// interleave two runs per tracker and complete them in the order that
// exercises the claim: B first — its scan sees A's result before its own
// — then A, whose start comment B never touched.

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
	// The wire shape the review door posts in CI: the plain review marker
	// byte-for-byte plus the separate run marker naming the run.
	runA.SetRunResultMarker(reviewRunMarkerBase)
	runB.SetRunResultMarker(reviewRunMarkerBase)

	ctx := context.Background()
	// A start, B start, A result, B result.
	require.NoError(t, runA.PostStart(ctx, "Reviewing pull request"))
	require.NoError(t, runB.PostStart(ctx, "Reviewing pull request"))
	startAID := fakeForgeCommentID(t, runA.startCommentID)
	startBID := fakeForgeCommentID(t, runB.startCommentID)
	const resultABody = "<!-- fullsend:review-agent -->\n<!-- fullsend:review-run:run-A -->\n**Review A**\n\n- run A finding"
	const resultBBody = "<!-- fullsend:review-agent -->\n<!-- fullsend:review-run:run-B -->\n**Review B**\n\n- run B finding"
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
	assert.Contains(t, mergedB, "<!-- fullsend:review-agent -->")
	assert.Contains(t, mergedB, "<!-- fullsend:review-run:run-B -->",
		"the merged comment keeps the run's own run marker")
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
	assert.Contains(t, mergedA, "<!-- fullsend:review-run:run-A -->")
	assert.NotContains(t, mergedA, "run-B", "run A's merged comment carries none of run B's markers")
	assert.Contains(t, byID[resultB.ID].Body, "<!-- fullsend:agent-status:run-B -->",
		"run B's merged comment is not rewritten by run A's completion")
	assert.Equal(t, []int{startBID, startAID}, fc.DeletedComments,
		"each run removed only its own start comment")
}

// TestPostCompletion_InterleavedRuns_GitHubACompletesFirst is the other
// completion order of the same interleave: run A completes first, so by
// the time run B completes the timeline holds a same-bot status comment
// — run A's merged result — sitting before run B's own result. A run
// with a preferred result marker is not bounded by that comment: the
// run-affine claim picks the target, so run B merges into its own
// result instead of finalizing its start in place (#9335). Run A's own
// scan passes run B's start comment — a same-bot status comment — the
// same way.
func TestPostCompletion_InterleavedRuns_GitHubACompletesFirst(t *testing.T) {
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
	runA.SetRunResultMarker(reviewRunMarkerBase)
	runB.SetRunResultMarker(reviewRunMarkerBase)

	ctx := context.Background()
	// A start, B start, A result, B result.
	require.NoError(t, runA.PostStart(ctx, "Reviewing pull request"))
	require.NoError(t, runB.PostStart(ctx, "Reviewing pull request"))
	startAID := fakeForgeCommentID(t, runA.startCommentID)
	startBID := fakeForgeCommentID(t, runB.startCommentID)
	const resultABody = "<!-- fullsend:review-agent -->\n<!-- fullsend:review-run:run-A -->\n**Review A**\n\n- run A finding"
	const resultBBody = "<!-- fullsend:review-agent -->\n<!-- fullsend:review-run:run-B -->\n**Review B**\n\n- run B finding"
	resultA, err := fc.CreateIssueComment(ctx, "org", "repo", 7, resultABody)
	require.NoError(t, err)
	resultB, err := fc.CreateIssueComment(ctx, "org", "repo", 7, resultBBody)
	require.NoError(t, err)

	// Run A completes first: its scan passes run B's start comment — a
	// same-bot status comment — and merges into run A's own result.
	runA.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, runA.PostCompletion(ctx, "Reviewing pull request", "success"))

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 3, "run A's start comment is deleted, everything else remains")
	byID := make(map[int]forge.IssueComment, len(comments))
	for _, c := range comments {
		byID[c.ID] = c
	}
	assert.Contains(t, byID[startBID].Body, "Started 2:34 PM UTC",
		"run B's start comment must still be the one run B posted")
	mergedA := byID[resultA.ID].Body
	assert.Contains(t, mergedA, "**Review A**", "run A's result content survives the merge verbatim")
	assert.Contains(t, mergedA, "Finished Reviewing pull request")
	assert.Contains(t, mergedA, "<!-- fullsend:agent-status:run-A -->")
	assert.Contains(t, mergedA, "<!-- fullsend:status:terminal -->")
	assert.NotContains(t, mergedA, "run-B", "run A's merged comment carries none of run B's markers")
	assert.Equal(t, resultBBody, byID[resultB.ID].Body,
		"run B's result must stay exactly as posted when run A completes")
	assert.Equal(t, []int{startAID}, fc.DeletedComments,
		"run A removed only its own start comment")

	// Run B completes last: run A's merged result is now a same-bot
	// status comment sitting before run B's result on the timeline; the
	// claim, not the positional bound, picks run B's own result.
	runB.now = func() time.Time { return fixedTime().Add(6 * time.Minute) }
	require.NoError(t, runB.PostCompletion(ctx, "Reviewing pull request", "success"))

	comments = fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 2,
		"each run ends as exactly one comment: its own merged result")
	byID = make(map[int]forge.IssueComment, len(comments))
	for _, c := range comments {
		byID[c.ID] = c
	}
	assert.Contains(t, byID[resultA.ID].Body, "<!-- fullsend:agent-status:run-A -->",
		"run A's merged result keeps its own terminal state after run B completes")
	assert.NotContains(t, byID[resultA.ID].Body, "run-B",
		"run A's merged result is not rewritten by run B's completion")
	mergedB := byID[resultB.ID].Body
	assert.Contains(t, mergedB, "**Review B**", "run B's result content survives the merge verbatim")
	assert.Contains(t, mergedB, "Finished Reviewing pull request")
	assert.Contains(t, mergedB, "<!-- fullsend:agent-status:run-B -->")
	assert.Contains(t, mergedB, "<!-- fullsend:status:terminal -->")
	assert.Contains(t, mergedB, "<!-- fullsend:review-run:run-B -->")
	assert.NotContains(t, mergedB, "run-A", "run B's merged comment carries none of run A's markers")
	assert.Equal(t, []int{startAID, startBID}, fc.DeletedComments,
		"each run removed only its own start comment")
}

// TestPostCompletion_InterleavedRuns_GitLabEachRunMergesOwnResult is the
// GitLab leg: the same interleave over the production gitlab.LiveClient
// against the stateful note fake, so the run-affine claim is verified on
// the wire form too — GitLab stores note bodies as written, so the plain
// review marker and the separate run marker reach the timeline scan
// byte-for-byte.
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
	// The wire shape the review door posts in CI: the plain review marker
	// byte-for-byte plus the separate run marker naming the run.
	runA.SetRunResultMarker(reviewRunMarkerBase)
	runB.SetRunResultMarker(reviewRunMarkerBase)

	ctx := context.Background()
	// A start, B start, A result, B result.
	require.NoError(t, runA.PostStart(ctx, "Reviewing pull request"))
	startAID := fakeForgeCommentID(t, runA.startCommentID)
	require.NoError(t, runB.PostStart(ctx, "Reviewing pull request"))
	startBID := fakeForgeCommentID(t, runB.startCommentID)
	const resultABody = "<!-- fullsend:review-agent -->\n<!-- fullsend:review-run:run-A -->\n**Review A**\n\n- run A finding"
	const resultBBody = "<!-- fullsend:review-agent -->\n<!-- fullsend:review-run:run-B -->\n**Review B**\n\n- run B finding"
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
	assert.Contains(t, bodies[0], "<!-- fullsend:review-run:run-A -->")
	assert.NotContains(t, bodies[0], "run-B")
	assert.Contains(t, bodies[1], "**Review B**")
	assert.Contains(t, bodies[1], "<!-- fullsend:agent-status:run-B -->")
	assert.NotContains(t, bodies[1], "run-A")
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Equal(t, 0, f.projectListCalls,
		"the interleaved merges stay on the direct note endpoints")
}

// TestPostCompletion_InterleavedRuns_JiraEachRunMergesOwnResult is the
// Jira leg. A Jira review run posts its result through the issues
// post-comment door, which stores the marker as a comment entity
// property — the scoped form the door writes in CI, run ID included —
// and timeline analysis reads that property as the claim text (see
// Comment.StoredMarker, filled where the listing is converted), so the
// run-affine claim works on Jira too: each interleaved run merges into
// its own result and never rewrites the other's. The completion also
// costs one comment listing for the whole scan — the status identity
// and the stored marker ride on the listed Comment — not one per
// candidate (#9335).
func TestPostCompletion_InterleavedRuns_JiraEachRunMergesOwnResult(t *testing.T) {
	jiraFake, fake, err := tracker.NewFakeJiraClientWithFake("https://jira.example.com")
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
	// the Jira posting door creates them in CI: the marker as a scoped
	// comment entity property, the body carrying none of it.
	require.NoError(t, runA.PostStart(ctx, "Reviewing issue"))
	startA := runA.startCommentID
	require.NoError(t, runB.PostStart(ctx, "Reviewing issue"))
	startB := runB.startCommentID
	const resultABody = "**Review A**\n\n- run A finding"
	const resultBBody = "**Review B**\n\n- run B finding"
	resultA, err := jiraFake.CreateCommentWithMarker(ctx, "PROJ", 42, tracker.Body(resultABody),
		tracker.RunScopedMarker(testPreferredMarker, "run-A"))
	require.NoError(t, err)
	resultB, err := jiraFake.CreateCommentWithMarker(ctx, "PROJ", 42, tracker.Body(resultBBody),
		tracker.RunScopedMarker(testPreferredMarker, "run-B"))
	require.NoError(t, err)

	// Run B completes first: its scan sees run A's result before its own
	// and must skip it — the property names run A.
	runB.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	listingsBefore := fake.CommentListCalls
	require.NoError(t, runB.PostCompletion(ctx, "Reviewing issue", "success"))
	assert.Equal(t, listingsBefore+1, fake.CommentListCalls,
		"the whole completion costs one comment listing: the status identity and the stored marker ride on the listed comments, so the scan never re-lists per candidate (#9335)")

	comments, err := jiraFake.ListComments(ctx, "PROJ", 42)
	require.NoError(t, err)
	require.Len(t, comments, 3,
		"run B's start comment is deleted, everything else remains")
	seen := map[string]bool{}
	for _, c := range comments {
		seen[c.ID] = true
		switch c.ID {
		case startA:
			assert.Contains(t, string(c.Body), "Started 2:34 PM UTC",
				"run A's start comment is untouched while run B completes")
		case resultA.ID:
			assert.Equal(t, resultABody, string(c.Body),
				"run A's result stays exactly as posted when run B completes")
		case resultB.ID:
			assert.Contains(t, string(c.Body), "Finished Reviewing issue",
				"run B's terminal status is merged into its own result")
			assert.Contains(t, string(c.Body), "**Review B**")
		default:
			t.Fatalf("unexpected comment %v on the thread", c.ID)
		}
	}
	assert.False(t, seen[startB], "run B removed only its own start comment")

	// Run A completes and merges into its own result comment.
	runA.now = func() time.Time { return fixedTime().Add(6 * time.Minute) }
	require.NoError(t, runA.PostCompletion(ctx, "Reviewing issue", "success"))

	comments, err = jiraFake.ListComments(ctx, "PROJ", 42)
	require.NoError(t, err)
	require.Len(t, comments, 2,
		"each run ends as exactly one comment: its own merged result")
	for _, c := range comments {
		switch c.ID {
		case resultA.ID:
			assert.Contains(t, string(c.Body), "Finished Reviewing issue",
				"run A's terminal status lives on its own result comment")
			assert.Contains(t, string(c.Body), "**Review A**")
		case resultB.ID:
			assert.Contains(t, string(c.Body), "**Review B**",
				"run B's merged result is not rewritten by run A's completion")
		default:
			t.Fatalf("unexpected comment %v on the thread", c.ID)
		}
	}

	// Each run's terminal state is recorded on its own comment only.
	statusA, terminalA, err := jiraFake.FindStatusComment(ctx, "PROJ", 42, mustBuildMarker("run-A"))
	require.NoError(t, err)
	require.NotNil(t, statusA)
	assert.Equal(t, resultA.ID, statusA.ID, "run A's terminal state is on its own result")
	assert.True(t, terminalA)
	statusB, terminalB, err := jiraFake.FindStatusComment(ctx, "PROJ", 42, mustBuildMarker("run-B"))
	require.NoError(t, err)
	require.NotNil(t, statusB)
	assert.Equal(t, resultB.ID, statusB.ID, "run B's terminal state is on its own result")
	assert.True(t, terminalB)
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

// TestPostCompletion_InterleavedRuns_PlainResultBeyondForeignStartNotClaimed
// pins the boundary the run-affine claim needs (#9335): with a preferred
// result marker configured the scan passes another run's start comment,
// and a plain legacy result posted after that start — the form older
// posting CLIs and non-CI runs still write — belongs to that run's
// window, not this one's. Completing this run must leave it exactly as
// posted and fall back to the run's own completion comment, where the
// same plain result inside this run's window still merges (see
// TestPostCompletion_PlainLegacyResultKeepsPositionalRule).
func TestPostCompletion_InterleavedRuns_PlainResultBeyondForeignStartNotClaimed(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	cfg := interleaveCfg()
	tc := tracker.NewForgeClient(fc)

	runA := New(tc, cfg, "org/repo", 7, "https://ci/run/A", "a1b2c3d4e5f6789", "run-A")
	runB := New(tc, cfg, "org/repo", 7, "https://ci/run/B", "a1b2c3d4e5f6789", "run-B")
	runA.now, runB.now = fixedTime, fixedTime
	runA.SetPreferredResultMarker(triageMarker)
	runB.SetPreferredResultMarker(triageMarker)
	runA.SetRunResultMarker(tracker.RunMarkerBase(triageMarker))
	runB.SetRunResultMarker(tracker.RunMarkerBase(triageMarker))

	ctx := context.Background()
	// A start, B start, then B's result as an older posting CLI wrote it:
	// the plain marker, no run marker beside it.
	require.NoError(t, runA.PostStart(ctx, "Triaging issue"))
	require.NoError(t, runB.PostStart(ctx, "Triaging issue"))
	const plainResultBody = "<!-- fullsend:triage-agent -->\n**Triage B**\n\n- plain marker, older CLI"
	plainResult, err := fc.CreateIssueComment(ctx, "org", "repo", 7, plainResultBody)
	require.NoError(t, err)

	// Run A completes: its scan passes run B's start comment, so the plain
	// result beyond it is run B's, never run A's merge target.
	runA.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, runA.PostCompletion(ctx, "Triaging issue", "success"))

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 3,
		"run A's start is deleted and its completion posts as its own comment; run B's start and result remain")
	byID := make(map[int]forge.IssueComment, len(comments))
	for _, c := range comments {
		byID[c.ID] = c
	}
	assert.Equal(t, plainResultBody, byID[plainResult.ID].Body,
		"a plain result posted under another run's window stays exactly as posted")
	var completion *forge.IssueComment
	for _, c := range comments {
		if strings.Contains(c.Body, "Finished Triaging issue") {
			completion = &c
			break
		}
	}
	require.NotNil(t, completion, "run A falls back to its own completion comment")
	assert.Contains(t, completion.Body, "<!-- fullsend:agent-status:run-A -->")
	assert.NotContains(t, completion.Body, "**Triage B**",
		"run A's completion carries none of run B's result")
}

// The scope-moved answer (#9335): merge-target selection is run-affine
// for every built-in agent, not only review. The posting doors keep the
// agent result marker byte-for-byte in the body and carry the posting
// run's CI run ID in a separate hidden run marker beside it
// (tracker.RunMarkerBase), and the runner sets the preferred result
// marker for every built-in agent (see marker.AgentResultMarker), so of
// two interleaved non-review runs — and of
// two different agents sharing one Jira account — neither rewrites the
// other's result, and each merges into its own. The plain marker keeps
// the legacy positional rule everywhere (see
// TestPostCompletion_PlainLegacyResultKeepsPositionalRule).
const triageMarker = "<!-- fullsend:triage-agent -->"

// TestPostCompletion_InterleavedRuns_EveryBuiltInAgentIsRunAffine is the
// reviewer's table: two interleaved triage runs on GitHub (re-triage
// after an issue edit, a cancelled run plus its replacement), then two
// different agents — triage and review — sharing one Jira identity.
// Both legs complete run B first, whose positional scan would grab run
// A's result at the head this PR replaced.
func TestPostCompletion_InterleavedRuns_EveryBuiltInAgentIsRunAffine(t *testing.T) {
	t.Run("github two triage runs", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "fullsend-bot[bot]"
		cfg := interleaveCfg()
		tc := tracker.NewForgeClient(fc)

		runA := New(tc, cfg, "org/repo", 7, "https://ci/run/A", "a1b2c3d4e5f6789", "run-A")
		runB := New(tc, cfg, "org/repo", 7, "https://ci/run/B", "a1b2c3d4e5f6789", "run-B")
		runA.now, runB.now = fixedTime, fixedTime
		runA.SetPreferredResultMarker(triageMarker)
		runB.SetPreferredResultMarker(triageMarker)
		// The wire shape the issues post-comment door posts in CI: the
		// plain triage marker byte-for-byte plus the separate run marker
		// naming the run (the runner wires the same base through
		// SetRunResultMarker, as run.go does for every built-in agent).
		runA.SetRunResultMarker(tracker.RunMarkerBase(triageMarker))
		runB.SetRunResultMarker(tracker.RunMarkerBase(triageMarker))

		ctx := context.Background()
		// A start, B start, A result, B result.
		require.NoError(t, runA.PostStart(ctx, "Triaging issue"))
		require.NoError(t, runB.PostStart(ctx, "Triaging issue"))
		const resultABody = "<!-- fullsend:triage-agent -->\n<!-- fullsend:triage-run:run-A -->\n**Triage A**\n\n- run A finding"
		const resultBBody = "<!-- fullsend:triage-agent -->\n<!-- fullsend:triage-run:run-B -->\n**Triage B**\n\n- run B finding"
		resultA, err := fc.CreateIssueComment(ctx, "org", "repo", 7, resultABody)
		require.NoError(t, err)
		resultB, err := fc.CreateIssueComment(ctx, "org", "repo", 7, resultBBody)
		require.NoError(t, err)

		// Run B completes first: its scan sees run A's result before its own.
		runB.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
		require.NoError(t, runB.PostCompletion(ctx, "Triaging issue", "success"))

		comments := fc.IssueComments["org/repo/7"]
		require.Len(t, comments, 3, "run B's start comment is deleted, everything else remains")
		byID := make(map[int]forge.IssueComment, len(comments))
		for _, c := range comments {
			byID[c.ID] = c
		}
		assert.Equal(t, resultABody, byID[resultA.ID].Body,
			"run A's result must stay exactly as posted when run B completes")
		mergedB := byID[resultB.ID].Body
		assert.Contains(t, mergedB, "**Triage B**", "run B's result is merged into its own comment")
		assert.Contains(t, mergedB, "Finished Triaging issue")
		assert.Contains(t, mergedB, "<!-- fullsend:agent-status:run-B -->")
		assert.NotContains(t, mergedB, "run-A", "run B's merged comment carries none of run A's markers")

		// Run A completes and merges into its own result comment.
		runA.now = func() time.Time { return fixedTime().Add(6 * time.Minute) }
		require.NoError(t, runA.PostCompletion(ctx, "Triaging issue", "success"))

		comments = fc.IssueComments["org/repo/7"]
		require.Len(t, comments, 2, "each run ends as exactly one comment: its own merged result")
		byID = make(map[int]forge.IssueComment, len(comments))
		for _, c := range comments {
			byID[c.ID] = c
		}
		assert.Contains(t, byID[resultA.ID].Body, "**Triage A**")
		assert.Contains(t, byID[resultA.ID].Body, "<!-- fullsend:agent-status:run-A -->")
		assert.Contains(t, byID[resultB.ID].Body, "<!-- fullsend:agent-status:run-B -->",
			"run B's merged comment is not rewritten by run A's completion")
	})

	t.Run("jira two agents sharing one identity", func(t *testing.T) {
		jiraFake, err := tracker.NewFakeJiraClient("https://jira.example.com")
		require.NoError(t, err)
		cfg := interleaveCfg()

		// Two different agents — triage and review — posting through the
		// same Jira account: the markers, not the identity, tell their
		// results apart, and the run scope keeps even a re-run of the
		// same agent honest.
		triageRun := New(jiraFake, cfg, "PROJ", 42, "https://ci/run/T", "", "run-T")
		reviewRun := New(jiraFake, cfg, "PROJ", 42, "https://ci/run/R", "", "run-R")
		triageRun.now, reviewRun.now = fixedTime, fixedTime
		triageRun.SetPreferredResultMarker(triageMarker)
		reviewRun.SetPreferredResultMarker(testPreferredMarker)

		ctx := context.Background()
		require.NoError(t, reviewRun.PostStart(ctx, "Reviewing issue"))
		require.NoError(t, triageRun.PostStart(ctx, "Triaging issue"))
		triageStart, reviewStart := triageRun.startCommentID, reviewRun.startCommentID
		const triageBody = "**Triage**\n\n- P1: parser drops unknown flags"
		const reviewBody = "**Review**\n\n- run R finding"
		triageResult, err := jiraFake.CreateCommentWithMarker(ctx, "PROJ", 42, tracker.Body(triageBody),
			tracker.RunScopedMarker(triageMarker, "run-T"))
		require.NoError(t, err)
		reviewResult, err := jiraFake.CreateCommentWithMarker(ctx, "PROJ", 42, tracker.Body(reviewBody),
			tracker.RunScopedMarker(testPreferredMarker, "run-R"))
		require.NoError(t, err)

		// The triage run completes first: its scan sees the review result
		// (another agent's marker) and skips it.
		triageRun.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
		require.NoError(t, triageRun.PostCompletion(ctx, "Triaging issue", "success"))

		comments, err := jiraFake.ListComments(ctx, "PROJ", 42)
		require.NoError(t, err)
		// Pin presence and count before the per-ID checks, the way the
		// GitHub sibling does: a wrongly missing comment fails here, not
		// at the final len check with a misleading failure, and an
		// unexpected survivor hits the default arm.
		require.Len(t, comments, 3,
			"the triage completion merges into its own result and deletes its own start; the review's comments remain")
		for _, c := range comments {
			switch c.ID {
			case reviewResult.ID:
				assert.Equal(t, reviewBody, string(c.Body),
					"the review agent's result is never the triage run's merge target")
			case triageResult.ID:
				assert.Contains(t, string(c.Body), "Finished Triaging issue",
					"the triage run merges into its own result")
				assert.Contains(t, string(c.Body), "**Triage**")
			case reviewStart:
				// The review run has not completed yet: its start comment
				// stays as posted.
			default:
				t.Fatalf("unexpected comment %s survives the triage run's completion", c.ID)
			}
		}

		// The review run completes second: the triage run's merged
		// result — a status comment of the same account posted after
		// the review's start — does not bound the scan, because a run
		// with a preferred result marker picks its result by the
		// run-affine claim, so the review merges into its own result
		// and removes its own start.
		reviewRun.now = func() time.Time { return fixedTime().Add(6 * time.Minute) }
		require.NoError(t, reviewRun.PostCompletion(ctx, "Reviewing issue", "success"))

		comments, err = jiraFake.ListComments(ctx, "PROJ", 42)
		require.NoError(t, err)
		require.Len(t, comments, 2, "each run ends as exactly one comment: its own merged result")
		for _, c := range comments {
			switch c.ID {
			case triageResult.ID:
				assert.Contains(t, string(c.Body), "Finished Triaging issue",
					"the triage result keeps its own terminal state after the review completes")
			case reviewResult.ID:
				assert.Contains(t, string(c.Body), "Finished Reviewing issue",
					"the review run merges into its own result past the triage run's status comment")
				assert.Contains(t, string(c.Body), "**Review**")
			}
			assert.NotEqual(t, triageStart, c.ID, "the triage start is gone; nothing resurrects it")
			assert.NotEqual(t, reviewStart, c.ID, "the review start is gone; nothing resurrects it")
		}
	})
}

// TestPostCompletion_NoPreferredMarkerNeverClaimsForeignScopedResult is
// the backstop of the scope-moved answer (#9335): the posting doors tie
// every fullsend-namespaced result they post to the CI run ID (a
// separate hidden run marker beside the byte-for-byte plain marker; the
// Jira property stores the run-scoped form; a marker outside the
// fullsend namespace keeps its plain form alone), so a run whose own
// marker the runner cannot name — a custom agent, or a built-in whose
// marker fullsend does not name — never rewrites another run's
// door-scoped result; the refusal is generic over marker stems (see
// tracker.ForeignRunScope), not an allowlist of the built-ins.
func TestPostCompletion_NoPreferredMarkerNeverClaimsForeignScopedResult(t *testing.T) {
	t.Run("github two custom-marker runs", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "fullsend-bot[bot]"
		cfg := interleaveCfg()
		tc := tracker.NewForgeClient(fc)

		runA := New(tc, cfg, "org/repo", 7, "https://ci/run/A", "a1b2c3d4e5f6789", "run-A")
		runB := New(tc, cfg, "org/repo", 7, "https://ci/run/B", "a1b2c3d4e5f6789", "run-B")
		runA.now, runB.now = fixedTime, fixedTime
		// No SetPreferredResultMarker: the runner cannot name a custom
		// agent's marker, so this run claims through the first-result
		// rule and the foreign-scope backstop.

		ctx := context.Background()
		// A start, B start, A result, B result — the results posted the
		// way the post-comment door posts them in CI: the plain custom
		// marker byte-for-byte plus the separate run marker naming the
		// posting run.
		require.NoError(t, runA.PostStart(ctx, "Custom task"))
		require.NoError(t, runB.PostStart(ctx, "Custom task"))
		const resultABody = "<!-- fullsend:custom-agent -->\n<!-- fullsend:custom-run:run-A -->\n**Result A**\n\n- run A output"
		const resultBBody = "<!-- fullsend:custom-agent -->\n<!-- fullsend:custom-run:run-B -->\n**Result B**\n\n- run B output"
		resultA, err := fc.CreateIssueComment(ctx, "org", "repo", 7, resultABody)
		require.NoError(t, err)
		resultB, err := fc.CreateIssueComment(ctx, "org", "repo", 7, resultBBody)
		require.NoError(t, err)

		// Run B completes first: its positional scan reaches run A's
		// result before its own and must skip it — the scope names run A.
		runB.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
		require.NoError(t, runB.PostCompletion(ctx, "Custom task", "success"))

		comments := fc.IssueComments["org/repo/7"]
		require.Len(t, comments, 3, "run B's start comment is deleted, everything else remains")
		byID := make(map[int]forge.IssueComment, len(comments))
		for _, c := range comments {
			byID[c.ID] = c
		}
		assert.Equal(t, resultABody, byID[resultA.ID].Body,
			"run A's result must stay exactly as posted when run B completes")
		mergedB := byID[resultB.ID].Body
		assert.Contains(t, mergedB, "**Result B**", "run B merges into its own scoped result")
		assert.Contains(t, mergedB, "Finished Custom task")
		assert.Contains(t, mergedB, "<!-- fullsend:agent-status:run-B -->")
		assert.NotContains(t, mergedB, "run-A", "run B's merged comment carries none of run A's markers")

		// Run A completes and claims its own result, which precedes run
		// B's now-terminal status comment.
		runA.now = func() time.Time { return fixedTime().Add(6 * time.Minute) }
		require.NoError(t, runA.PostCompletion(ctx, "Custom task", "success"))

		comments = fc.IssueComments["org/repo/7"]
		require.Len(t, comments, 2, "each run ends as exactly one comment: its own merged result")
		byID = make(map[int]forge.IssueComment, len(comments))
		for _, c := range comments {
			byID[c.ID] = c
		}
		assert.Contains(t, byID[resultA.ID].Body, "**Result A**")
		assert.Contains(t, byID[resultA.ID].Body, "<!-- fullsend:agent-status:run-A -->")
		assert.Contains(t, byID[resultB.ID].Body, "<!-- fullsend:agent-status:run-B -->",
			"run B's merged comment is not rewritten by run A's completion")
	})

	t.Run("github scoped risk assessment is not a merge target", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "fullsend-bot[bot]"
		cfg := interleaveCfg()
		tc := tracker.NewForgeClient(fc)

		runC := New(tc, cfg, "org/repo", 7, "https://ci/run/C", "a1b2c3d4e5f6789", "run-C")
		runC.now = fixedTime
		// No preferred marker: a custom agent whose marker the runner
		// cannot name.

		ctx := context.Background()
		require.NoError(t, runC.PostStart(ctx, "Custom task"))
		// A review run of the same bot posts its risk assessment after
		// run C's start; the door scoped it with that run's ID.
		const riskBody = "<!-- fullsend:risk-assessment:run-R -->\n**Risk assessment**\n\nLow risk: covered by a pinned test."
		risk, err := fc.CreateIssueComment(ctx, "org", "repo", 7, riskBody)
		require.NoError(t, err)

		runC.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
		require.NoError(t, runC.PostCompletion(ctx, "Custom task", "success"))

		comments := fc.IssueComments["org/repo/7"]
		require.Len(t, comments, 2,
			"run C removed its start and posted its own completion; the risk assessment is untouched")
		assert.Equal(t, risk.ID, comments[0].ID,
			"another run's door-scoped risk assessment is never this run's merge target")
		assert.Equal(t, riskBody, comments[0].Body,
			"the risk assessment stays exactly as posted")
		assert.Contains(t, comments[1].Body, "Finished Custom task",
			"the run completes as its own comment instead")
	})

	t.Run("github underscored custom marker interleave", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "fullsend-bot[bot]"
		cfg := interleaveCfg()
		tc := tracker.NewForgeClient(fc)

		runA := New(tc, cfg, "org/repo", 7, "https://ci/run/A", "a1b2c3d4e5f6789", "run-A")
		runB := New(tc, cfg, "org/repo", 7, "https://ci/run/B", "a1b2c3d4e5f6789", "run-B")
		runA.now, runB.now = fixedTime, fixedTime
		// No SetPreferredResultMarker: a custom agent whose --marker the
		// runner cannot name — here one whose name carries an underscore,
		// which the posting door accepts and the run-scope parser must
		// read the same way (#9335).

		ctx := context.Background()
		require.NoError(t, runA.PostStart(ctx, "Post review"))
		require.NoError(t, runB.PostStart(ctx, "Post review"))
		// A start, B start, A result, B result — the plain custom marker
		// byte-for-byte plus the separate run marker naming the posting
		// run, the way the post-comment door posts them in CI.
		const resultABody = "<!-- fullsend:post_review -->\n<!-- fullsend:post_review-run:run-A -->\n**Result A**\n\n- run A output"
		const resultBBody = "<!-- fullsend:post_review -->\n<!-- fullsend:post_review-run:run-B -->\n**Result B**\n\n- run B output"
		resultA, err := fc.CreateIssueComment(ctx, "org", "repo", 7, resultABody)
		require.NoError(t, err)
		resultB, err := fc.CreateIssueComment(ctx, "org", "repo", 7, resultBBody)
		require.NoError(t, err)

		// Run B completes first: its positional scan reaches run A's
		// result before its own and must skip it — the underscored stem's
		// scope names run A, so the foreign-scope backstop fires.
		runB.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
		require.NoError(t, runB.PostCompletion(ctx, "Post review", "success"))

		comments := fc.IssueComments["org/repo/7"]
		require.Len(t, comments, 3, "run B's start comment is deleted, everything else remains")
		byID := make(map[int]forge.IssueComment, len(comments))
		for _, c := range comments {
			byID[c.ID] = c
		}
		assert.Equal(t, resultABody, byID[resultA.ID].Body,
			"run A's underscored-marker result stays exactly as posted when run B completes")
		mergedB := byID[resultB.ID].Body
		assert.Contains(t, mergedB, "**Result B**", "run B merges into its own scoped result")
		assert.Contains(t, mergedB, "Finished Post review")
		assert.Contains(t, mergedB, "<!-- fullsend:agent-status:run-B -->")
		assert.NotContains(t, mergedB, "run-A", "run B's merged comment carries none of run A's markers")
	})
}
