package steps

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/scm"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/world"
)

// fakeForgeStateSCM implements the scm.Driver reads the forge-state
// steps use. Unused methods come from the embedded interface and panic
// when called.
type fakeForgeStateSCM struct {
	scm.Driver

	items      map[int]forge.Issue          // issue/PR number → item returned by GetIssue
	comments   map[int][]forge.IssueComment // issue/PR number → comments
	openIssues []forge.Issue
	labelsSeen [][]string // label filters ListOpenIssues was called with
	err        error      // returned by every read when set
}

func (f *fakeForgeStateSCM) GetIssue(_ context.Context, _, _ string, number int) (*forge.Issue, error) {
	if f.err != nil {
		return nil, f.err
	}
	item, ok := f.items[number]
	if !ok {
		return nil, forge.ErrNotFound
	}
	return &item, nil
}

func (f *fakeForgeStateSCM) ListComments(_ context.Context, _, _ string, number int) ([]forge.IssueComment, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.comments[number], nil
}

func (f *fakeForgeStateSCM) ListOpenIssues(_ context.Context, _, _ string, labels ...string) ([]forge.Issue, error) {
	f.labelsSeen = append(f.labelsSeen, labels)
	if f.err != nil {
		return nil, f.err
	}
	return f.openIssues, nil
}

// forgeStateWorld returns a World whose scenario issue is #7 and pull
// request is #8.
func forgeStateWorld(f *fakeForgeStateSCM) *world.World {
	return &world.World{
		SCM:         f,
		RepoOwner:   "org",
		RepoName:    "repo",
		IssueNumber: 7,
		PRNumber:    8,
	}
}

func TestTargetNumber(t *testing.T) {
	t.Parallel()

	w := forgeStateWorld(&fakeForgeStateSCM{})
	n, err := targetNumber(w, targetIssue)
	require.NoError(t, err)
	assert.Equal(t, 7, n)
	n, err = targetNumber(w, targetPullRequest)
	require.NoError(t, err)
	assert.Equal(t, 8, n)

	_, err = targetNumber(&world.World{}, targetIssue)
	require.ErrorContains(t, err, "no issue created")
	_, err = targetNumber(&world.World{}, targetPullRequest)
	require.ErrorContains(t, err, "no pull request opened")
	_, err = targetNumber(w, "commit")
	require.ErrorContains(t, err, `unknown forge item "commit"`)
}

func TestThenTargetLabel(t *testing.T) {
	t.Parallel()

	f := &fakeForgeStateSCM{items: map[int]forge.Issue{
		7: {Number: 7, Labels: []string{"ready-to-code"}},
		8: {Number: 8, Labels: []string{"ready-for-review"}},
	}}
	w := forgeStateWorld(f)

	// Issue label present (the existing step) and absent.
	require.NoError(t, thenIssueHasLabel(w, "ready-to-code"))
	require.ErrorContains(t, thenIssueHasLabel(w, "needs-info"), `issue #7 labels [ready-to-code] do not include "needs-info"`)
	require.NoError(t, thenTargetLabel(w, targetIssue, "needs-info", false))
	require.ErrorContains(t, thenTargetLabel(w, targetIssue, "ready-to-code", false), `issue #7 labels [ready-to-code] include "ready-to-code"`)

	// Pull request label present and absent read the PR, not the issue.
	require.NoError(t, thenTargetLabel(w, targetPullRequest, "ready-for-review", true))
	require.ErrorContains(t, thenTargetLabel(w, targetPullRequest, "ready-to-code", true), "pull request #8")
	require.NoError(t, thenTargetLabel(w, targetPullRequest, "ready-to-code", false))
	require.ErrorContains(t, thenTargetLabel(w, targetPullRequest, "ready-for-review", false), "include")
}

func TestThenIssueHasExactlyOneLabel(t *testing.T) {
	t.Parallel()

	const canonical, legacy = "fs:code:ready", "ready-to-code"
	for _, labels := range [][]string{
		{"fs:triage:category/bug", canonical}, {"bug", legacy},
	} {
		w := forgeStateWorld(&fakeForgeStateSCM{items: map[int]forge.Issue{
			7: {Number: 7, Labels: labels},
		}})
		require.NoError(t, thenIssueHasExactlyOneLabel(w, canonical, legacy))
	}
	for _, labels := range [][]string{{"bug"}, {canonical, legacy}} {
		w := forgeStateWorld(&fakeForgeStateSCM{items: map[int]forge.Issue{
			7: {Number: 7, Labels: labels},
		}})
		require.ErrorContains(t, thenIssueHasExactlyOneLabel(w, canonical, legacy), "want exactly one")
	}
	w := forgeStateWorld(&fakeForgeStateSCM{err: errors.New("HTTP 403")})
	require.ErrorContains(t, thenIssueHasExactlyOneLabel(w, canonical, legacy), "HTTP 403")
}

func TestThenTargetLabel_Errors(t *testing.T) {
	t.Parallel()

	require.ErrorContains(t, thenTargetLabel(&world.World{}, targetPullRequest, "x", true), "no pull request opened")

	w := forgeStateWorld(&fakeForgeStateSCM{err: errors.New("HTTP 403")})
	require.ErrorContains(t, thenTargetLabel(w, targetIssue, "x", false), "reading issue #7: HTTP 403")
}

func TestThenIssueClosedAs(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		issue   forge.Issue
		reason  string
		wantErr string
	}{
		"closed completed":        {forge.Issue{Number: 7, State: "closed", StateReason: "completed"}, "completed", ""},
		"closed not planned":      {forge.Issue{Number: 7, State: "closed", StateReason: "not_planned"}, "not_planned", ""},
		"closed duplicate":        {forge.Issue{Number: 7, State: "closed", StateReason: "duplicate"}, "duplicate", ""},
		"still open":              {forge.Issue{Number: 7, State: "open"}, "completed", `issue #7 is "open", want closed as "completed"`},
		"wrong reason":            {forge.Issue{Number: 7, State: "closed", StateReason: "completed"}, "not_planned", `issue #7 closed as "completed", want "not_planned"`},
		"no reason (e.g. GitLab)": {forge.Issue{Number: 7, State: "closed"}, "completed", `closed as "", want "completed"`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := forgeStateWorld(&fakeForgeStateSCM{items: map[int]forge.Issue{7: tc.issue}})
			err := thenIssueClosedAs(w, tc.reason)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
		})
	}

	require.ErrorContains(t, thenIssueClosedAs(&world.World{}, "completed"), "no issue created")
}

func TestThenPullRequestClosed(t *testing.T) {
	t.Parallel()

	f := &fakeForgeStateSCM{items: map[int]forge.Issue{
		7: {Number: 7, State: "closed"},
		8: {Number: 8, State: "open"},
	}}
	w := forgeStateWorld(f)
	require.ErrorContains(t, thenPullRequestClosed(w), `pull request #8 is "open", want closed`)

	f.items[8] = forge.Issue{Number: 8, State: "closed"}
	require.NoError(t, thenPullRequestClosed(w))

	require.ErrorContains(t, thenPullRequestClosed(&world.World{}), "no pull request opened")
}

func TestThenTargetCommentContains(t *testing.T) {
	t.Parallel()

	f := &fakeForgeStateSCM{comments: map[int][]forge.IssueComment{
		7: {
			{Body: "unrelated"},
			{Body: "<!-- fullsend:agent-status:123 -->\nTriage finished"},
		},
		8: {{Body: "<!-- fullsend:review -->\nLooks good"}},
	}}
	w := forgeStateWorld(f)

	require.NoError(t, thenTargetCommentContains(w, targetIssue, "<!-- fullsend:agent-status:"))
	require.NoError(t, thenTargetCommentContains(w, targetPullRequest, "Looks good"))
	require.ErrorContains(t, thenTargetCommentContains(w, targetPullRequest, "Triage finished"),
		`no comment on pull request #8 contains "Triage finished" (1 comments checked)`)

	require.ErrorContains(t, thenTargetCommentContains(&world.World{}, targetIssue, "x"), "no issue created")

	f.err = errors.New("HTTP 403")
	require.ErrorContains(t, thenTargetCommentContains(w, targetIssue, "x"), "listing comments on issue #7")
}

func TestThenNoTargetCommentContains(t *testing.T) {
	t.Parallel()

	f := &fakeForgeStateSCM{comments: map[int][]forge.IssueComment{
		7: {
			{Body: "unrelated"},
			{Body: "<!-- fullsend:agent-status:123 -->\nTriage finished"},
		},
		8: {{Body: "<!-- fullsend:review -->\nLooks good"}},
	}}
	w := forgeStateWorld(f)

	require.NoError(t, thenNoTargetCommentContains(w, targetIssue, "Looks good"))
	require.NoError(t, thenNoTargetCommentContains(w, targetPullRequest, "Previous run"))
	require.ErrorContains(t, thenNoTargetCommentContains(w, targetIssue, "Triage finished"),
		`a comment on issue #7 contains "Triage finished"`)

	require.ErrorContains(t, thenNoTargetCommentContains(&world.World{}, targetIssue, "x"), "no issue created")

	f.err = errors.New("HTTP 403")
	require.ErrorContains(t, thenNoTargetCommentContains(w, targetIssue, "x"), "listing comments on issue #7")
}

func TestThenIssueCommentCountContains(t *testing.T) {
	t.Parallel()

	f := &fakeForgeStateSCM{comments: map[int][]forge.IssueComment{
		7: {
			{Body: "<!-- fullsend:triage-agent -->\nThis issue is ready for implementation."},
			{Body: "unrelated"},
			{Body: "<!-- fullsend:triage-agent -->\nRe-triage on the second run"},
		},
	}}
	w := forgeStateWorld(f)

	require.NoError(t, thenIssueCommentCountContains(w, 2, "<!-- fullsend:triage-agent -->"))
	require.NoError(t, thenIssueCommentCountContains(w, 1, "Re-triage on the second run"))
	require.ErrorContains(t, thenIssueCommentCountContains(w, 1, "<!-- fullsend:triage-agent -->"),
		`issue #7 has 2 comments containing "<!-- fullsend:triage-agent -->", want 1 (3 comments checked)`)
	require.ErrorContains(t, thenIssueCommentCountContains(w, 2, "Re-triage on the second run"),
		`issue #7 has 1 comments containing "Re-triage on the second run", want 2 (3 comments checked)`)

	require.ErrorContains(t, thenIssueCommentCountContains(&world.World{}, 1, "x"), "no issue created")

	f.err = errors.New("HTTP 403")
	require.ErrorContains(t, thenIssueCommentCountContains(w, 1, "x"), "listing comments on issue #7")
}

func TestThenLastIssueCommentContains(t *testing.T) {
	t.Parallel()

	f := &fakeForgeStateSCM{comments: map[int][]forge.IssueComment{
		7: {
			{Body: "<!-- fullsend:triage-agent -->\nThis issue is ready for implementation."},
			{Body: "<!-- fullsend:triage-agent -->\nRe-triage on the second run"},
		},
		8: {},
	}}
	w := forgeStateWorld(f)

	require.NoError(t, thenLastIssueCommentContains(w, "Re-triage on the second run"))
	require.ErrorContains(t, thenLastIssueCommentContains(w, "This issue is ready for implementation."),
		`the last comment on issue #7 does not contain "This issue is ready for implementation."`)

	// An issue with no comments has no last comment to assert on.
	f2 := &fakeForgeStateSCM{comments: map[int][]forge.IssueComment{7: {}}}
	require.ErrorContains(t, thenLastIssueCommentContains(forgeStateWorld(f2), "x"), "issue #7 has no comments")

	f.err = errors.New("HTTP 403")
	require.ErrorContains(t, thenLastIssueCommentContains(w, "x"), "listing comments on issue #7")
}

func TestThenLastIssueCommentContainingContains(t *testing.T) {
	t.Parallel()

	f := &fakeForgeStateSCM{comments: map[int][]forge.IssueComment{
		7: {
			{Body: "<!-- fullsend:triage-agent -->\nThis issue is ready for implementation."},
			{Body: "<!-- fullsend:triage-agent -->\nRe-triage on the second run"},
			// A status completion appended behind the result: the
			// marker-scoped step must ignore it, where the
			// any-kind last-comment step would read it instead.
			{Body: "🤖 Triage · Completed"},
		},
	}}
	w := forgeStateWorld(f)

	require.NoError(t, thenLastIssueCommentContainingContains(w, "<!-- fullsend:triage-agent -->", "Re-triage on the second run"))
	// Only the last marker comment satisfies the step, not an earlier one.
	require.ErrorContains(t, thenLastIssueCommentContainingContains(w, "<!-- fullsend:triage-agent -->", "This issue is ready for implementation."),
		`the last comment on issue #7 containing "<!-- fullsend:triage-agent -->" does not contain "This issue is ready for implementation."`)
	// The comment behind the last marker comment is not the one asserted on.
	require.ErrorContains(t, thenLastIssueCommentContainingContains(w, "<!-- fullsend:triage-agent -->", "Completed"),
		`does not contain "Completed"`)

	// No comment carries the marker.
	f2 := &fakeForgeStateSCM{comments: map[int][]forge.IssueComment{7: {{Body: "unrelated"}}}}
	require.ErrorContains(t, thenLastIssueCommentContainingContains(forgeStateWorld(f2), "<!-- fullsend:triage-agent -->", "x"),
		`no comment on issue #7 contains "<!-- fullsend:triage-agent -->" (1 comments checked)`)

	require.ErrorContains(t, thenLastIssueCommentContainingContains(&world.World{}, "m", "x"), "no issue created")

	f.err = errors.New("HTTP 403")
	require.ErrorContains(t, thenLastIssueCommentContainingContains(w, "m", "x"), "listing comments on issue #7")
}

// The anchored matching variants pin the marker family exactly on the
// issue-comment steps too (#9335): the plain and run-scoped forms
// satisfy the step, a stem-extending marker never does, and an invalid
// pattern fails the step rather than every comment.
func TestThenIssueCommentCountMatches(t *testing.T) {
	t.Parallel()

	f := &fakeForgeStateSCM{comments: map[int][]forge.IssueComment{
		7: {
			{Body: "<!-- fullsend:triage-agent -->\nThis issue is ready for implementation."},
			{Body: "<!-- fullsend:triage-agent:123456 -->\nRe-triage on the second run"},
			{Body: "<!-- fullsend:triage-agent-extras -->\nNot a triage result"},
		},
	}}
	w := forgeStateWorld(f)
	const family = `<!-- fullsend:triage-agent(:[a-zA-Z0-9_-]+)? -->`

	require.NoError(t, thenIssueCommentCountMatches(w, 2, family),
		"the plain and run-scoped forms match, the stem-extending marker never does")
	require.ErrorContains(t, thenIssueCommentCountMatches(w, 3, family),
		`issue #7 has 2 comments matching "<!-- fullsend:triage-agent(:[a-zA-Z0-9_-]+)? -->", want 3 (3 comments checked)`)
	require.ErrorContains(t, thenIssueCommentCountMatches(w, 1, "("), `parsing comment match pattern "("`)
	require.ErrorContains(t, thenIssueCommentCountMatches(&world.World{}, 1, family), "no issue created")

	f.err = errors.New("HTTP 403")
	require.ErrorContains(t, thenIssueCommentCountMatches(w, 1, family), "listing comments on issue #7")
}

func TestThenLastIssueCommentMatchingContains(t *testing.T) {
	t.Parallel()

	f := &fakeForgeStateSCM{comments: map[int][]forge.IssueComment{
		7: {
			{Body: "<!-- fullsend:triage-agent -->\nThis issue is ready for implementation."},
			{Body: "<!-- fullsend:triage-agent:123456 -->\nRe-triage on the second run"},
			{Body: "<!-- fullsend:triage-agent-extras -->\nNot a triage result"},
			// A status completion appended behind the result: the
			// marker-scoped step must ignore it, where the any-kind
			// last-comment step would read it instead.
			{Body: "🤖 Triage · Completed"},
		},
	}}
	w := forgeStateWorld(f)
	const family = `<!-- fullsend:triage-agent(:[a-zA-Z0-9_-]+)? -->`

	require.NoError(t, thenLastIssueCommentMatchingContains(w, family, "Re-triage on the second run"))
	// Only the last marker comment satisfies the step, not an earlier one.
	require.ErrorContains(t, thenLastIssueCommentMatchingContains(w, family, "This issue is ready for implementation."),
		`the last comment on issue #7 matching "<!-- fullsend:triage-agent(:[a-zA-Z0-9_-]+)? -->" does not contain "This issue is ready for implementation."`)
	// The stem-extending marker never satisfies the anchored match, so the
	// step reads the run-scoped result, not the extras comment.
	require.ErrorContains(t, thenLastIssueCommentMatchingContains(w, family, "Not a triage result"),
		`does not contain "Not a triage result"`)
	// The comment behind the last marker comment is not the one asserted on.
	require.ErrorContains(t, thenLastIssueCommentMatchingContains(w, family, "Completed"),
		`does not contain "Completed"`)

	// No comment matches the family.
	f2 := &fakeForgeStateSCM{comments: map[int][]forge.IssueComment{7: {{Body: "unrelated"}}}}
	require.ErrorContains(t, thenLastIssueCommentMatchingContains(forgeStateWorld(f2), family, "x"),
		`no comment on issue #7 matching "<!-- fullsend:triage-agent(:[a-zA-Z0-9_-]+)? -->" (1 comments checked)`)

	require.ErrorContains(t, thenLastIssueCommentMatchingContains(&world.World{}, family, "x"), "no issue created")
	require.ErrorContains(t, thenLastIssueCommentMatchingContains(w, "(", "x"), `parsing comment match pattern "("`)

	f.err = errors.New("HTTP 403")
	require.ErrorContains(t, thenLastIssueCommentMatchingContains(w, family, "x"), "listing comments on issue #7")
}

func TestThenIssueCommentOtherThanLastContains(t *testing.T) {
	t.Parallel()

	f := &fakeForgeStateSCM{comments: map[int][]forge.IssueComment{
		7: {
			{Body: "<!-- fullsend:triage-agent -->\nThis issue is ready for implementation."},
			{Body: "<!-- fullsend:triage-agent -->\nRe-triage on the second run"},
		},
	}}
	w := forgeStateWorld(f)

	require.NoError(t, thenIssueCommentOtherThanLastContains(w, "This issue is ready for implementation."))
	// The last comment's text must not satisfy the step: it checks the
	// comments before the last only.
	require.ErrorContains(t, thenIssueCommentOtherThanLastContains(w, "Re-triage on the second run"),
		`no comment before the last on issue #7 contains "Re-triage on the second run" (1 comments checked)`)
	require.ErrorContains(t, thenIssueCommentOtherThanLastContains(w, "missing"), "no comment before the last on issue #7")

	// A single comment leaves nothing before the last to assert on.
	f2 := &fakeForgeStateSCM{comments: map[int][]forge.IssueComment{7: {}}}
	require.ErrorContains(t, thenIssueCommentOtherThanLastContains(forgeStateWorld(f2), "x"),
		"issue #7 has 0 comments, need at least 2")

	f.err = errors.New("HTTP 403")
	require.ErrorContains(t, thenIssueCommentOtherThanLastContains(w, "x"), "listing comments on issue #7")
}

// minimizedForgeStateSCM adds scm.CommentMinimizedReader to
// fakeForgeStateSCM: node IDs in minimized read as folded, and node IDs
// in unread are left out of the listing.
type minimizedForgeStateSCM struct {
	*fakeForgeStateSCM
	minimized map[string]bool
	unread    map[string]bool
	readErr   error
	reads     int
}

func (f *minimizedForgeStateSCM) ListCommentMinimizedStates(_ context.Context, owner, repo string, number int) (map[string]bool, error) {
	f.reads++
	if f.readErr != nil {
		return nil, f.readErr
	}
	if owner != "org" || repo != "repo" {
		return nil, fmt.Errorf("unexpected repo %s/%s", owner, repo)
	}
	states := map[string]bool{}
	for _, c := range f.comments[number] {
		if !f.unread[c.NodeID] {
			states[c.NodeID] = f.minimized[c.NodeID]
		}
	}
	return states, nil
}

func minimizedWorld(comments []forge.IssueComment, minimized ...string) (*world.World, *minimizedForgeStateSCM) {
	f := &minimizedForgeStateSCM{
		fakeForgeStateSCM: &fakeForgeStateSCM{comments: map[int][]forge.IssueComment{8: comments}},
		minimized:         map[string]bool{},
		unread:            map[string]bool{},
	}
	for _, id := range minimized {
		f.minimized[id] = true
	}
	w := forgeStateWorld(f.fakeForgeStateSCM)
	w.SCM = f
	return w, f
}

var reviewComments = []forge.IssueComment{
	{ID: 1, NodeID: "IC_1", Body: "<!-- fullsend:review-agent -->\nFirst review"},
	{ID: 2, NodeID: "IC_2", Body: "<!-- fullsend:risk-assessment -->\nRisk"},
	{ID: 3, NodeID: "IC_3", Body: "<!-- fullsend:review-agent -->\nSecond review"},
	{ID: 4, NodeID: "IC_4", Body: "<!-- fullsend:review-agent -->\nThird review"},
}

func TestThenTargetVisibleCommentCountContains(t *testing.T) {
	t.Parallel()

	w, f := minimizedWorld(reviewComments, "IC_1", "IC_3")
	require.NoError(t, thenTargetVisibleCommentCountContains(w, targetPullRequest, 1, "<!-- fullsend:review-agent -->"))
	assert.Equal(t, 1, f.reads, "the thread's minimized states are read once, not once per comment")
	require.NoError(t, thenTargetVisibleCommentCountContains(w, targetPullRequest, 1, "<!-- fullsend:risk-assessment -->"))
	require.ErrorContains(t, thenTargetVisibleCommentCountContains(w, targetPullRequest, 3, "<!-- fullsend:review-agent -->"),
		`pull request #8 has 1 visible comments containing "<!-- fullsend:review-agent -->", want 3 (3 matching comments checked)`)

	f.readErr = errors.New("HTTP 403")
	require.ErrorContains(t, thenTargetVisibleCommentCountContains(w, targetPullRequest, 1, "<!-- fullsend:review-agent -->"),
		"reading minimized comment states on pull request #8")

	// A matching comment the minimized-state listing lacks is an error,
	// not a visible comment.
	f.readErr = nil
	f.unread["IC_3"] = true
	require.ErrorContains(t, thenTargetVisibleCommentCountContains(w, targetPullRequest, 1, "<!-- fullsend:review-agent -->"),
		`no minimized state read for comment 3 (node "IC_3") on pull request #8`)
	// A comment that does not match the text needs no state.
	require.NoError(t, thenTargetVisibleCommentCountContains(w, targetPullRequest, 1, "<!-- fullsend:risk-assessment -->"))

	delete(f.unread, "IC_3")
	f.err = errors.New("HTTP 500")
	require.ErrorContains(t, thenTargetVisibleCommentCountContains(w, targetPullRequest, 1, "x"), "listing comments on pull request #8")

	plain := forgeStateWorld(&fakeForgeStateSCM{})
	require.ErrorContains(t, thenTargetVisibleCommentCountContains(plain, targetPullRequest, 1, "x"),
		"the SCM driver cannot read whether a comment is minimized")
}

func TestThenTargetEarlierCommentsMinimized(t *testing.T) {
	t.Parallel()

	marker := "<!-- fullsend:review-agent -->"
	w, _ := minimizedWorld(reviewComments, "IC_1", "IC_3")
	require.NoError(t, thenTargetEarlierCommentsMinimized(w, targetPullRequest, marker))

	w, _ = minimizedWorld(reviewComments, "IC_1")
	require.ErrorContains(t, thenTargetEarlierCommentsMinimized(w, targetPullRequest, marker),
		`comment 3 on pull request #8 containing "<!-- fullsend:review-agent -->" is not minimized`)

	w, _ = minimizedWorld(reviewComments, "IC_1", "IC_3", "IC_4")
	require.ErrorContains(t, thenTargetEarlierCommentsMinimized(w, targetPullRequest, marker),
		`the newest comment on pull request #8 containing "<!-- fullsend:review-agent -->" is minimized`)

	w, _ = minimizedWorld(reviewComments)
	require.ErrorContains(t, thenTargetEarlierCommentsMinimized(w, targetPullRequest, "<!-- fullsend:risk-assessment -->"),
		`pull request #8 has 1 comments containing "<!-- fullsend:risk-assessment -->", need at least 2`)

	plain := forgeStateWorld(&fakeForgeStateSCM{})
	require.ErrorContains(t, thenTargetEarlierCommentsMinimized(plain, targetPullRequest, marker),
		"the SCM driver cannot read whether a comment is minimized")

	w, f := minimizedWorld(reviewComments)
	f.readErr = errors.New("HTTP 403")
	require.ErrorContains(t, thenTargetEarlierCommentsMinimized(w, targetPullRequest, marker),
		"reading minimized comment states on pull request #8")
}

// The anchored matching variants pin the marker family exactly: the
// plain and run-scoped forms satisfy the step, a stem-extending marker
// never does, and an invalid pattern fails the step rather than every
// comment (#9335).
func TestThenTargetVisibleCommentCountMatches(t *testing.T) {
	t.Parallel()

	comments := []forge.IssueComment{
		{ID: 1, NodeID: "IC_1", Body: "<!-- fullsend:review-agent:123456 -->\nFirst review (CI run-scoped)"},
		{ID: 2, NodeID: "IC_2", Body: "<!-- fullsend:risk-assessment:123456 -->\nRisk"},
		{ID: 3, NodeID: "IC_3", Body: "<!-- fullsend:review-agent -->\nSecond review"},
		{ID: 4, NodeID: "IC_4", Body: "<!-- fullsend:review-agent-extras -->\nNot a review"},
	}
	const family = `<!-- fullsend:review-agent(:[a-zA-Z0-9_-]+)? -->`

	w, _ := minimizedWorld(comments, "IC_1", "IC_3")
	require.NoError(t, thenTargetVisibleCommentCountMatches(w, targetPullRequest, 0, family),
		"the minimized plain and scoped review comments count as no visible ones")
	w, _ = minimizedWorld(comments, "IC_3")
	require.NoError(t, thenTargetVisibleCommentCountMatches(w, targetPullRequest, 1, family))
	w, _ = minimizedWorld(comments)
	require.NoError(t, thenTargetVisibleCommentCountMatches(w, targetPullRequest, 2, family),
		"the stem-extending marker never satisfies the anchored family match")
	w, _ = minimizedWorld(comments)
	require.ErrorContains(t, thenTargetVisibleCommentCountMatches(w, targetPullRequest, 1, family),
		`pull request #8 has 2 visible comments matching "<!-- fullsend:review-agent(:[a-zA-Z0-9_-]+)? -->", want 1 (2 matching comments checked)`)

	require.ErrorContains(t, thenTargetVisibleCommentCountMatches(w, targetPullRequest, 1, "("),
		`parsing comment match pattern "("`)
}

func TestThenTargetEarlierCommentsMatchMinimized(t *testing.T) {
	t.Parallel()

	comments := []forge.IssueComment{
		{ID: 1, NodeID: "IC_1", Body: "<!-- fullsend:review-agent:123456 -->\nFirst review"},
		{ID: 2, NodeID: "IC_2", Body: "<!-- fullsend:review-agent-extras -->\nNot a review"},
		{ID: 3, NodeID: "IC_3", Body: "<!-- fullsend:review-agent -->\nSecond review"},
	}
	const family = `<!-- fullsend:review-agent(:[a-zA-Z0-9_-]+)? -->`

	w, _ := minimizedWorld(comments, "IC_1")
	require.NoError(t, thenTargetEarlierCommentsMatchMinimized(w, targetPullRequest, family))

	w, _ = minimizedWorld(comments)
	require.ErrorContains(t, thenTargetEarlierCommentsMatchMinimized(w, targetPullRequest, family),
		`comment 1 on pull request #8 matching "<!-- fullsend:review-agent(:[a-zA-Z0-9_-]+)? -->" is not minimized`)

	w, _ = minimizedWorld(comments, "IC_1", "IC_3")
	require.ErrorContains(t, thenTargetEarlierCommentsMatchMinimized(w, targetPullRequest, family),
		`the newest comment on pull request #8 matching "<!-- fullsend:review-agent(:[a-zA-Z0-9_-]+)? -->" is minimized`)

	comments = comments[:1]
	w, _ = minimizedWorld(comments)
	require.ErrorContains(t, thenTargetEarlierCommentsMatchMinimized(w, targetPullRequest, family),
		`pull request #8 has 1 comments matching "<!-- fullsend:review-agent(:[a-zA-Z0-9_-]+)? -->", need at least 2`)
}

func TestThenPullRequestBodyContains(t *testing.T) {
	t.Parallel()

	f := &fakeForgeStateSCM{items: map[int]forge.Issue{
		8: {Number: 8, Body: "## Summary\n\nFix the thing.\n\nCloses #7"},
	}}
	w := forgeStateWorld(f)

	require.NoError(t, thenPullRequestBodyContains(w, "Closes #<issue>"))
	require.NoError(t, thenPullRequestBodyContains(w, "Fix the thing"))

	w.IssueNumber = 70
	require.ErrorContains(t, thenPullRequestBodyContains(w, "Closes #<issue>"), `pull request #8 body does not contain "Closes #70"`)

	require.ErrorContains(t, thenPullRequestBodyContains(&world.World{IssueNumber: 7}, "Closes #<issue>"), "no pull request opened")
	require.ErrorContains(t, thenPullRequestBodyContains(&world.World{PRNumber: 8}, "Closes #<issue>"), "no issue exists yet")
}

func TestThenIssueWithLabelAndTitleExists(t *testing.T) {
	t.Parallel()

	f := &fakeForgeStateSCM{openIssues: []forge.Issue{
		{Number: 7, Title: "Retro: flaky login test"}, // the scenario's own issue
		{Number: 12, Title: "Unrelated follow-up"},
		{Number: 13, Title: "Retro: flaky login test (follow-up)"},
	}}
	w := forgeStateWorld(f)

	require.NoError(t, thenIssueWithLabelAndTitleExists(w, "retro", "flaky login"))
	assert.Equal(t, [][]string{{"retro"}}, f.labelsSeen, "the label filter is passed to the forge")
	assert.Equal(t, []int{13}, w.CreatedIssueNumbers, "the matched issue is closed at cleanup")

	err := thenIssueWithLabelAndTitleExists(w, "retro", "missing")
	require.ErrorContains(t, err, `no open issue labeled "retro" has a title containing "missing"`)
	assert.Contains(t, err.Error(), `#12 "Unrelated follow-up"`)

	f.openIssues = append(f.openIssues, forge.Issue{Number: 14, Title: "Retro for #7"})
	require.NoError(t, thenIssueWithLabelAndTitleExists(w, "retro", "for #<issue>"))
	assert.Equal(t, []int{13, 14}, w.CreatedIssueNumbers, "<issue> expands to the scenario's issue")

	f.openIssues = f.openIssues[:1]
	err = thenIssueWithLabelAndTitleExists(w, "retro", "flaky login")
	require.ErrorContains(t, err, "(labeled: none)", "the scenario's own issue does not count")
}

func TestThenIssueWithLabelAndTitleExists_Errors(t *testing.T) {
	t.Parallel()

	require.ErrorContains(t, thenIssueWithLabelAndTitleExists(&world.World{SCM: &fakeForgeStateSCM{}}, "x", "y"), "no repo configured")

	w := forgeStateWorld(&fakeForgeStateSCM{err: errors.New("HTTP 403")})
	require.ErrorContains(t, thenIssueWithLabelAndTitleExists(w, "x", "y"), `listing open issues labeled "x": HTTP 403`)
}

func TestGivenPullRequestChangingPath(t *testing.T) {
	t.Parallel()

	w, drivers := actorWorld()
	require.NoError(t, givenPullRequestChangingPath(w, "scripts/x.sh"))
	d := drivers["default"]
	assert.Equal(t, []string{"scripts/x.sh"}, d.paths)
	require.Len(t, d.openedPRs, 1)
	assert.Equal(t, 11, w.PRNumber)
	assert.Equal(t, []int{11}, w.CreatedPRNumbers, "the PR is closed at cleanup")
	assert.Equal(t, d.branches, w.CreatedBranches, "the branch is deleted at cleanup")

	require.ErrorContains(t, givenPullRequestChangingPath(w, " "), "must not be empty")

	w, drivers = actorWorld()
	drivers["default"].commitErr = errors.New("push rejected")
	require.ErrorContains(t, givenPullRequestChangingPath(w, "scripts/x.sh"), "push rejected")
	assert.Equal(t, drivers["default"].branches, w.CreatedBranches, "a pushed branch is still cleaned up")
	assert.Empty(t, w.CreatedPRNumbers)
}
