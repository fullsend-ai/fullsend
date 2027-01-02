package cli

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/marker"
	"github.com/fullsend-ai/fullsend/internal/tracker"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// Issue #10092: issues post-comment --tracker github folds the poster's
// earlier results for superseding markers, as post-comment does (#9957).

func minimizedCommentIDs(fc *forge.FakeClient) []string {
	var ids []string
	for _, m := range fc.MinimizedComments {
		ids = append(ids, m.NodeID)
	}
	return ids
}

// postTwiceOnGitHub runs issues post-comment twice with marker through a
// fake GitHub tracker and returns the fake and the thread afterwards.
func postTwiceOnGitHub(t *testing.T, fc *forge.FakeClient, marker string) []forge.IssueComment {
	t.Helper()
	ctx := context.Background()
	if fc.AuthenticatedUser == "" {
		fc.AuthenticatedUser = "bot"
	}
	allowGitHubPostTarget(t, fc, "acme/widgets", 42)
	cfg := &issuesPostCommentConfig{
		trackerName: trackerGitHub,
		project:     "acme/widgets",
		number:      42,
		marker:      marker,
		testClient:  tracker.NewForgeClient(fc),
		testPrinter: ui.New(io.Discard),
		testBody:    "first run",
	}
	require.NoError(t, runIssuesPostComment(ctx, cfg))
	cfg.testBody = "second run"
	require.NoError(t, runIssuesPostComment(ctx, cfg))
	return fc.IssueComments["acme/widgets/42"]
}

func TestRunIssuesPostComment_GitHubMinimizesSupersededResult(t *testing.T) {
	for _, r := range marker.ResultMarkers {
		t.Run(r.Marker, func(t *testing.T) {
			fc := forge.NewFakeClient()
			comments := postTwiceOnGitHub(t, fc, r.Marker)

			require.Len(t, comments, 2)
			assert.Equal(t, []string{comments[0].NodeID}, minimizedCommentIDs(fc),
				"the first result is folded, the newest stays expanded")
			assert.Equal(t, "OUTDATED", fc.MinimizedComments[0].Reason)
		})
	}
}

func TestRunIssuesPostComment_OtherMarkerMinimizesNothing(t *testing.T) {
	fc := forge.NewFakeClient()
	comments := postTwiceOnGitHub(t, fc, "<!-- fullsend:custom-agent -->")

	require.Len(t, comments, 2)
	assert.Empty(t, fc.MinimizedComments, "only superseding result markers fold earlier comments")
}

func TestRunIssuesPostComment_NeverMinimizesAnotherAuthorsComment(t *testing.T) {
	const marker = "<!-- fullsend:triage-agent -->"
	fc := forge.NewFakeClient()
	fc.IssueComments = map[string][]forge.IssueComment{
		"acme/widgets/42": {{ID: 1, NodeID: "IC_planted", Body: marker + "\nplanted", Author: "mallory"}},
	}
	comments := postTwiceOnGitHub(t, fc, marker)

	require.Len(t, comments, 3)
	assert.Equal(t, []string{comments[1].NodeID}, minimizedCommentIDs(fc),
		"only the poster's own earlier result is folded")
}

func TestRunIssuesPostComment_MinimizeNotSupportedStillPosts(t *testing.T) {
	// GitLab's forge client reports minimize as not supported.
	fc := forge.NewFakeClient()
	fc.Errors = map[string]error{"MinimizeComment": forge.ErrNotSupported}
	comments := postTwiceOnGitHub(t, fc, "<!-- fullsend:triage-agent -->")

	require.Len(t, comments, 2)
	assert.Empty(t, fc.MinimizedComments)
}

func TestRunIssuesPostComment_DryRunMinimizesNothing(t *testing.T) {
	const marker = "<!-- fullsend:triage-agent -->"
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "bot"
	allowGitHubPostTarget(t, fc, "acme/widgets", 42)
	fc.IssueComments = map[string][]forge.IssueComment{
		"acme/widgets/42": {{ID: 1, NodeID: "IC_1", Body: marker + "\nfirst", Author: "bot"}},
	}
	cfg := &issuesPostCommentConfig{
		trackerName: trackerGitHub,
		project:     "acme/widgets",
		number:      42,
		marker:      marker,
		dryRun:      true,
		testClient:  tracker.NewForgeClient(fc),
		testPrinter: ui.New(io.Discard),
		testBody:    "second",
	}
	require.NoError(t, runIssuesPostComment(context.Background(), cfg))
	assert.Empty(t, fc.MinimizedComments)
}

func TestRunIssuesPostComment_OnlyIfExistsNothingPostedMinimizesNothing(t *testing.T) {
	const marker = "<!-- fullsend:triage-agent -->"
	fastSelfLookup(t)
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "bot"
	allowGitHubPostTarget(t, fc, "acme/widgets", 42)
	// Another author's result does not open the gate, so nothing is posted.
	fc.IssueComments = map[string][]forge.IssueComment{
		"acme/widgets/42": {{ID: 1, NodeID: "IC_1", Body: marker + "\nplanted", Author: "mallory"}},
	}
	var out bytes.Buffer
	cfg := &issuesPostCommentConfig{
		trackerName:  trackerGitHub,
		project:      "acme/widgets",
		number:       42,
		marker:       marker,
		onlyIfExists: true,
		testClient:   tracker.NewForgeClient(fc),
		testPrinter:  ui.New(&out),
		testBody:     "all clear",
	}
	require.NoError(t, runIssuesPostComment(context.Background(), cfg))
	assert.Contains(t, out.String(), "nothing to post")
	assert.Len(t, fc.IssueComments["acme/widgets/42"], 1)
	assert.Empty(t, fc.MinimizedComments)
}

func TestRunIssuesPostComment_JiraSupersedingMarkerUnchanged(t *testing.T) {
	// Jira does not implement tracker.SupersededMinimizer: both results stay.
	tc, fake, err := tracker.NewFakeJiraClientWithFake("https://acme.atlassian.net")
	require.NoError(t, err)
	jiraTargets := allowJiraPostTarget(t, fake, 42)
	_, ok := any(tc).(tracker.SupersededMinimizer)
	require.False(t, ok, "Jira cannot fold comments")

	ctx := context.Background()
	cfg := &issuesPostCommentConfig{
		trackerName:      trackerJira,
		project:          "PROJ",
		number:           42,
		marker:           "<!-- fullsend:triage-agent -->",
		testClient:       tc,
		testConfigReader: jiraTargets,
		testPrinter:      ui.New(io.Discard),
		testBody:         "first run",
	}
	require.NoError(t, runIssuesPostComment(ctx, cfg))
	cfg.testBody = "second run"
	require.NoError(t, runIssuesPostComment(ctx, cfg))

	comments, err := tc.ListComments(ctx, "PROJ", 42)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	assert.Contains(t, string(comments[0].Body), "first run")
	assert.Contains(t, string(comments[1].Body), "second run")
}

func TestNewIssuesPostCommentCmd_HelpNamesSupersedingMarkers(t *testing.T) {
	long := newIssuesPostCommentCmd().Long
	for _, r := range marker.ResultMarkers {
		assert.Contains(t, long, r.Marker, "the help text names every marker that folds earlier results")
	}
}
