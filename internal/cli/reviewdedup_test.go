package cli

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

func TestReviewDedupHelpers(t *testing.T) {
	owner, repo, err := splitReviewRepo("owner/repo")
	require.NoError(t, err)
	assert.Equal(t, "owner", owner)
	assert.Equal(t, "repo", repo)
	_, _, err = splitReviewRepo("invalid")
	assert.Error(t, err)

	var stdout, stderr bytes.Buffer
	cmd := newReviewDedupCmd()
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	writeReviewDedupOutput(cmd, reviewDedupResult{Skip: true, PriorURL: "https://example.test/review"})
	assert.Contains(t, stdout.String(), "prior_url=https://example.test/review")
	assert.Contains(t, stdout.String(), "skip=true")
	stdout.Reset()
	stderr.Reset()
	writeReviewDedupOutput(cmd, reviewDedupResult{Reason: "no approved bot review for the reviewed head"})
	assert.Contains(t, stdout.String(), "skip=false")
	assert.Contains(t, stderr.String(), "::notice::Review dedup: no approved bot review for the reviewed head; running review")
}

func TestReviewDedupCommandValidation(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "invalid repository", args: []string{"--repo", "invalid", "--pr", "1"}},
		{name: "non-positive pull request", args: []string{"--repo", "o/r", "--pr", "0"}},
		{name: "unsupported forge", args: []string{"--repo", "o/r", "--pr", "1", "--forge", "unsupported"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := newReviewDedupCmd()
			cmd.SetArgs(tt.args)
			assert.Error(t, cmd.Execute())
		})
	}
}

func TestPublishReviewSkip_EverySkipAppendsNewComment(t *testing.T) {
	ctx := context.Background()
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-ai-review[bot]"
	fc.IssueComments = map[string][]forge.IssueComment{}
	require.NoError(t, publishReviewSkip(ctx, fc, "o", "r", 1, "https://example.test/review", ui.New(io.Discard)))
	require.Len(t, fc.IssueComments["o/r/1"], 1)
	assert.Contains(t, fc.IssueComments["o/r/1"][0].Body, "unchanged")
	assert.Contains(t, fc.IssueComments["o/r/1"][0].Body, "https://example.test/review")

	fc.IssueComments["o/r/1"][0].AppClientID = "client"
	require.NoError(t, publishReviewSkip(ctx, fc, "o", "r", 1, "", ui.New(io.Discard)))
	require.Len(t, fc.IssueComments["o/r/1"], 2)
	assert.Contains(t, fc.IssueComments["o/r/1"][1].Body, "unchanged")
	assert.NotContains(t, fc.IssueComments["o/r/1"][1].Body, "https://example.test/review")
	assert.Contains(t, fc.IssueComments["o/r/1"][0].Body, "https://example.test/review")
	assert.Empty(t, fc.UpdatedComments)
}

func TestPublishReviewSkip_LeavesEarlierNotesUnedited(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-ai-review[bot]"
	fc.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {
			{ID: 10, Author: "fullsend-ai-review[bot]", AppClientID: "client", CreatedAt: "2026-01-01T00:00:00Z", Body: reviewSkipMarker + "\nold"},
			{ID: 11, Author: "fullsend-ai-review[bot]", AppClientID: "client", CreatedAt: "2026-01-02T00:00:00Z", Body: reviewSkipMarker + "\nnewest"},
		},
	}

	require.NoError(t, publishReviewSkip(context.Background(), fc, "o", "r", 1, "", ui.New(io.Discard)))
	require.Empty(t, fc.UpdatedComments)
	require.Len(t, fc.IssueComments["o/r/1"], 3)
	assert.Contains(t, fc.IssueComments["o/r/1"][2].Body, "unchanged")
	assert.Equal(t, reviewSkipMarker+"\nold", fc.IssueComments["o/r/1"][0].Body)
	assert.Equal(t, reviewSkipMarker+"\nnewest", fc.IssueComments["o/r/1"][1].Body)
}

// Issue #9957: a new skip note folds the poster's earlier skip notes as
// outdated and leaves other authors' notes and the review it links to
// visible.
func TestPublishReviewSkip_MinimizesOwnEarlierSkipNotes(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-ai-review[bot]"
	fc.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {
			{ID: 10, NodeID: "IC_10", Author: "fullsend-ai-review[bot]", Body: reviewMarker + "\napproved review"},
			{ID: 11, NodeID: "IC_11", Author: "fullsend-ai-review[bot]", Body: reviewSkipMarker + "\nold skip"},
			{ID: 12, NodeID: "IC_12", Author: "someone-else", Body: reviewSkipMarker + "\nplanted"},
		},
	}

	var out bytes.Buffer
	require.NoError(t, publishReviewSkip(context.Background(), fc, "o", "r", 1, "", ui.New(&out)))
	require.Len(t, fc.MinimizedComments, 1)
	assert.Equal(t, "IC_11", fc.MinimizedComments[0].NodeID)
	assert.Equal(t, "OUTDATED", fc.MinimizedComments[0].Reason)
	assert.Contains(t, out.String(), "Minimizing 1 superseded comment(s)")
}

func TestPublishReviewSkip_MinimizeFailureStillPublishes(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-ai-review[bot]"
	fc.Errors = map[string]error{"ListIssueComments": assert.AnError}

	require.NoError(t, publishReviewSkip(context.Background(), fc, "o", "r", 1, "", ui.New(io.Discard)))
	assert.Len(t, fc.IssueComments["o/r/1"], 1)
}

type reviewDedupInfoSequenceClient struct {
	*forge.FakeClient
	infos []forge.PullRequestInfo
	index int
}

func (c *reviewDedupInfoSequenceClient) GetPullRequestInfo(_ context.Context, _, _ string, _ int) (*forge.PullRequestInfo, error) {
	info := c.infos[c.index]
	if c.index < len(c.infos)-1 {
		c.index++
	}
	return &info, nil
}

func TestReviewHashAndHead_IgnoresStickyHistory(t *testing.T) {
	hash := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	head := "0123456789012345678901234567890123456789"
	body := "<!-- fullsend:review-agent -->\n" +
		"<!-- fullsend:review-diff-hash:" + hash + " -->\n" +
		"<!-- fullsend:review-head:" + head + " -->\nfindings\n" +
		"<details><summary>Previous run</summary><!-- sticky:history-start -->\n" +
		"<!-- fullsend:review-diff-hash:" + "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff" + " -->\n<!-- sticky:history-end --></details>"

	gotHash, gotHead := reviewHashAndHead(body)
	assert.Equal(t, hash, gotHash)
	assert.Equal(t, head, gotHead)
}

func TestDecideReviewDedup_SkipsMatchingApprovedReview(t *testing.T) {
	const head = "0123456789012345678901234567890123456789"
	const base = "abcdefabcdefabcdefabcdefabcdefabcdefabcdef"
	fc := forge.NewFakeClient()
	fc.PullRequestInfos = map[string]forge.PullRequestInfo{}
	fc.PRFileDiffs = map[string][]forge.PullRequestFileDiff{}
	fc.IssueComments = map[string][]forge.IssueComment{}
	fc.PRReviews = map[string][]forge.PullRequestReview{}
	fc.PullRequestInfos["o/r/1"] = forge.PullRequestInfo{Number: 1, BaseSHA: base, HeadSHA: head, ChangedFiles: 1}
	fc.PRFileDiffs["o/r/1"] = []forge.PullRequestFileDiff{{
		Path: "file.go", Status: "modified", Patch: "@@ -1 +1 @@\n-old\n+new", OldMode: "100644", NewMode: "100644", ModesVerified: true,
	}}
	fc.IssueComments["o/r/1"] = []forge.IssueComment{{
		HTMLURL: "https://github.com/o/r/issues/1#issuecomment-1", Author: "fullsend-ai-review[bot]",
		AppClientID: "client", CreatedAt: "2026-01-01T00:00:00Z",
		Body: "<!-- fullsend:review-agent -->\n<!-- fullsend:review-diff-hash:" + "" + " -->",
	}}
	// Fill the hash from the same canonicalizer used by post-review.
	diffs, err := fc.ListPullRequestFileDiffs(context.Background(), "o", "r", 1)
	require.NoError(t, err)
	hash, err := pullRequestDiffHashFromDiffs(diffs, nil)
	require.NoError(t, err)
	fc.IssueComments["o/r/1"][0].Body = "<!-- fullsend:review-agent -->\n<!-- fullsend:review-diff-hash:" + hash + " -->\n<!-- fullsend:review-head:" + head + " -->"
	fc.PRReviews["o/r/1"] = []forge.PullRequestReview{{User: "fullsend-ai-review[bot]", State: "APPROVED", CommitID: head, SubmittedAt: "2026-01-01T00:00:01Z"}}

	client := &reviewDedupInfoSequenceClient{FakeClient: fc, infos: []forge.PullRequestInfo{
		{Number: 1, BaseSHA: base, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ChangedFiles: 1},
		{Number: 1, BaseSHA: base, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ChangedFiles: 1},
		{Number: 1, BaseSHA: base, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ChangedFiles: 1},
	}}
	result := decideReviewDedup(context.Background(), client, "o", "r", 1, "fullsend-ai", "client")
	assert.True(t, result.Skip)
	assert.Equal(t, "https://github.com/o/r/issues/1#issuecomment-1", result.PriorURL)

	client.index = 0
	client.infos[2].HeadSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	result = decideReviewDedup(context.Background(), client, "o", "r", 1, "fullsend-ai", "client")
	assert.False(t, result.Skip, "a head change before the final check must fail open")
}

// The prior-review lookup must find a review posted with the run-scoped
// marker (#10277) exactly like a plain one: post-review writes
// "<!-- fullsend:review-agent:<runID> -->" in CI, which does not contain
// the plain marker as a substring.
func TestLatestVerifiedReviewComment_MatchesRunScopedMarker(t *testing.T) {
	comments := []forge.IssueComment{
		{ID: 1, Author: "fullsend-ai-review[bot]", AppClientID: "client", CreatedAt: "2026-01-01T00:00:00Z",
			Body: reviewMarker + "\nolder plain review"},
		{ID: 2, Author: "fullsend-ai-review[bot]", AppClientID: "client", CreatedAt: "2026-01-02T00:00:00Z",
			Body: "<!-- fullsend:review-agent:9876543210 -->\nnewer scoped review"},
	}
	prior := latestVerifiedReviewComment(comments, "fullsend-ai", "", "client")
	require.NotNil(t, prior)
	assert.Equal(t, 2, prior.ID, "the newest review is found through its run-scoped marker")
}

// A stem-extending marker is not a review marker: a hypothetical
// "<!-- fullsend:review-agent-extras -->" comment must not count as a
// prior review — the selector anchors at the marker's own closer and the
// run-ID charset, matching the supersede fold tests' negative for the
// same marker family.
func TestLatestVerifiedReviewComment_RejectsStemExtension(t *testing.T) {
	comments := []forge.IssueComment{
		{ID: 1, Author: "fullsend-ai-review[bot]", AppClientID: "client", CreatedAt: "2026-01-01T00:00:00Z",
			Body: "<!-- fullsend:review-agent-extras -->\nA different, longer review name."},
	}
	prior := latestVerifiedReviewComment(comments, "fullsend-ai", "", "client")
	assert.Nil(t, prior, "a stem-extending marker does not count as a prior review")
}

func TestHasApprovedReview_UsesLatestBotReviewWithoutAppMetadata(t *testing.T) {
	const head = "0123456789012345678901234567890123456789"
	reviews := []forge.PullRequestReview{
		{User: "fullsend-ai-review[bot]", State: "APPROVED", CommitID: head, SubmittedAt: "2026-01-01T00:00:01Z"},
		{User: "fullsend-ai-review[bot]", State: "CHANGES_REQUESTED", CommitID: head, SubmittedAt: "2026-01-01T00:00:01Z"},
	}
	assert.False(t, hasApprovedReview(reviews, "fullsend-ai", "fullsend-ai", head, head))
	reviews[1].State = "APPROVED"
	assert.True(t, hasApprovedReview(reviews, "fullsend-ai", "fullsend-ai", head, head))
}

func TestHasApprovedReview_DismissedReview(t *testing.T) {
	const head = "0123456789012345678901234567890123456789"
	const newHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	dismissed := []forge.PullRequestReview{
		{User: "fullsend-ai-review[bot]", State: "DISMISSED", CommitID: head, SubmittedAt: "2026-01-01T00:00:01Z"},
	}
	assert.True(t, hasApprovedReview(dismissed, "fullsend-ai", "fullsend-ai", head, newHead),
		"a review dismissed after the head moved counts as the approval of the reviewed head")
	assert.False(t, hasApprovedReview(dismissed, "fullsend-ai", "fullsend-ai", head, head),
		"a dismissal while the reviewed head is current cannot come from a push")
	assert.False(t, hasApprovedReview(dismissed, "fullsend-ai", "fullsend-ai", head, ""),
		"an unknown current head fails open")
	assert.False(t, hasApprovedReview(dismissed, "fullsend-ai", "fullsend-ai", newHead, newHead),
		"a dismissed review for another commit does not count")
}

func TestDecideReviewDedup_DismissedApproval(t *testing.T) {
	const newHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tests := []struct {
		name     string
		setup    func(fc *forge.FakeClient, base, head string)
		wantSkip bool
		reason   string
	}{
		{
			name: "approval dismissed on push with identical diff skips",
			setup: func(fc *forge.FakeClient, base, _ string) {
				fc.PullRequestInfos["o/r/1"] = forge.PullRequestInfo{Number: 1, BaseSHA: base, HeadSHA: newHead, ChangedFiles: 1}
				fc.PRReviews["o/r/1"][0].State = "DISMISSED"
			},
			wantSkip: true,
		},
		{
			name: "live approval on the reviewed head still skips",
			setup: func(fc *forge.FakeClient, base, _ string) {
				fc.PullRequestInfos["o/r/1"] = forge.PullRequestInfo{Number: 1, BaseSHA: base, HeadSHA: newHead, ChangedFiles: 1}
			},
			wantSkip: true,
		},
		{
			name: "approval dismissed without a head change runs",
			setup: func(fc *forge.FakeClient, _, _ string) {
				fc.PRReviews["o/r/1"][0].State = "DISMISSED"
			},
			reason: "no approved bot review for the reviewed head",
		},
		{
			name: "dismissed approval with a changed diff runs",
			setup: func(fc *forge.FakeClient, base, _ string) {
				fc.PullRequestInfos["o/r/1"] = forge.PullRequestInfo{Number: 1, BaseSHA: base, HeadSHA: newHead, ChangedFiles: 1}
				fc.PRFileDiffs["o/r/1"][0].Patch = "@@ -1 +1 @@\n-old\n+newer"
				fc.PRReviews["o/r/1"][0].State = "DISMISSED"
			},
			reason: "effective diff changed since the previous review",
		},
		{
			name: "dismissed request-changes after the approval runs",
			setup: func(fc *forge.FakeClient, base, _ string) {
				fc.PullRequestInfos["o/r/1"] = forge.PullRequestInfo{Number: 1, BaseSHA: base, HeadSHA: newHead, ChangedFiles: 1}
				// A request-changes run posts its own review comment, which
				// carries no diff-hash marker, before its formal review.
				fc.IssueComments["o/r/1"] = append(fc.IssueComments["o/r/1"], forge.IssueComment{
					HTMLURL: "https://example.test/review-2", Author: "fullsend-ai-review[bot]", AppClientID: "client",
					CreatedAt: "2026-01-02T00:00:00Z", Body: "<!-- fullsend:review-agent -->\nchanges requested",
				})
				fc.PRReviews["o/r/1"] = append(fc.PRReviews["o/r/1"], forge.PullRequestReview{
					User: "fullsend-ai-review[bot]", State: "DISMISSED", CommitID: newHead, SubmittedAt: "2026-01-02T00:00:01Z",
				})
			},
			reason: "previous review has no complete diff hash",
		},
		{
			name: "dismissed review with unknown original verdict runs",
			setup: func(fc *forge.FakeClient, base, head string) {
				fc.PullRequestInfos["o/r/1"] = forge.PullRequestInfo{Number: 1, BaseSHA: base, HeadSHA: newHead, ChangedFiles: 1}
				fc.IssueComments["o/r/1"][0].Body = "<!-- fullsend:review-agent -->\n<!-- fullsend:review-head:" + head + " -->"
				fc.PRReviews["o/r/1"][0].State = "DISMISSED"
			},
			reason: "previous review has no complete diff hash",
		},
		{
			name: "newer bot review after the dismissed approval runs",
			setup: func(fc *forge.FakeClient, base, _ string) {
				fc.PullRequestInfos["o/r/1"] = forge.PullRequestInfo{Number: 1, BaseSHA: base, HeadSHA: newHead, ChangedFiles: 1}
				fc.PRReviews["o/r/1"][0].State = "DISMISSED"
				fc.PRReviews["o/r/1"] = append(fc.PRReviews["o/r/1"], forge.PullRequestReview{
					User: "fullsend-ai-review[bot]", State: "COMMENTED", CommitID: newHead, SubmittedAt: "2026-01-02T00:00:01Z",
				})
			},
			reason: "no approved bot review for the reviewed head",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fc, base, head := newValidReviewDedupFixture(t)
			tc.setup(fc, base, head)
			result := decideReviewDedup(context.Background(), fc, "o", "r", 1, "fullsend-ai", "client")
			assert.Equal(t, tc.wantSkip, result.Skip)
			if tc.wantSkip {
				assert.Equal(t, "https://example.test/review", result.PriorURL)
			} else {
				assert.Equal(t, tc.reason, result.Reason)
			}
		})
	}
}

func TestDecideReviewDedup_FailsOpenWhenModesAreUnverified(t *testing.T) {
	const head = "0123456789012345678901234567890123456789"
	fc := forge.NewFakeClient()
	fc.PullRequestInfos = map[string]forge.PullRequestInfo{}
	fc.PRFileDiffs = map[string][]forge.PullRequestFileDiff{}
	fc.PRFileDiffModes = map[string]bool{"o/r/1": false}
	fc.PullRequestInfos["o/r/1"] = forge.PullRequestInfo{Number: 1, BaseSHA: "base", HeadSHA: head, ChangedFiles: 1}
	fc.PRFileDiffs["o/r/1"] = []forge.PullRequestFileDiff{{Path: "file.go", Status: "modified", Patch: "@@ -1 +1 @@", ModesVerified: false}}

	result := decideReviewDedup(context.Background(), fc, "o", "r", 1, "fullsend-ai", "client")
	assert.False(t, result.Skip)
}

func newValidReviewDedupFixture(t *testing.T) (*forge.FakeClient, string, string) {
	t.Helper()
	const head = "0123456789012345678901234567890123456789"
	const base = "abcdefabcdefabcdefabcdefabcdefabcdefabcdef"
	fc := forge.NewFakeClient()
	fc.PullRequestInfos = map[string]forge.PullRequestInfo{
		"o/r/1": {Number: 1, BaseSHA: base, HeadSHA: head, ChangedFiles: 1},
	}
	fc.PRFileDiffs = map[string][]forge.PullRequestFileDiff{
		"o/r/1": {{Path: "file.go", Status: "modified", Patch: "@@ -1 +1 @@\n-old\n+new", OldMode: "100644", NewMode: "100644", ModesVerified: true}},
	}
	diffs, err := fc.ListPullRequestFileDiffs(context.Background(), "o", "r", 1)
	require.NoError(t, err)
	hash, err := pullRequestDiffHashFromDiffs(diffs, nil)
	require.NoError(t, err)
	fc.IssueComments = map[string][]forge.IssueComment{"o/r/1": {{
		HTMLURL: "https://example.test/review", Author: "fullsend-ai-review[bot]", AppClientID: "client",
		CreatedAt: "2026-01-01T00:00:00Z", Body: "<!-- fullsend:review-agent -->\n<!-- fullsend:review-diff-hash:" + hash + " -->\n<!-- fullsend:review-head:" + head + " -->",
	}}}
	fc.PRReviews = map[string][]forge.PullRequestReview{"o/r/1": {{
		User: "fullsend-ai-review[bot]", State: "APPROVED", CommitID: head, SubmittedAt: "2026-01-01T00:00:01Z",
	}}}
	return fc, base, head
}

func TestDecideReviewDedup_FailsOpenForIncompleteInputs(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*forge.FakeClient)
	}{
		{name: "pull request lookup error", setup: func(fc *forge.FakeClient) { fc.Errors["GetPullRequestInfo"] = assert.AnError }},
		{name: "diff lookup error", setup: func(fc *forge.FakeClient) { fc.Errors["ListPullRequestFileDiffs"] = assert.AnError }},
		{name: "diff count mismatch", setup: func(fc *forge.FakeClient) {
			fc.PullRequestInfos["o/r/1"] = forge.PullRequestInfo{Number: 1, BaseSHA: "base", HeadSHA: "head", ChangedFiles: 2}
		}},
		{name: "comments lookup error", setup: func(fc *forge.FakeClient) { fc.Errors["ListIssueComments"] = assert.AnError }},
		{name: "reviews lookup error", setup: func(fc *forge.FakeClient) { fc.Errors["ListPullRequestReviews"] = assert.AnError }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fc, _, _ := newValidReviewDedupFixture(t)
			tc.setup(fc)
			assert.False(t, decideReviewDedup(context.Background(), fc, "o", "r", 1, "fullsend-ai", "client").Skip)
		})
	}
}

func TestPublishReviewSkip_FailsOpenOnPublicationErrors(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend-ai-review[bot]"
	fc.Errors = map[string]error{"CreateIssueComment": assert.AnError}
	assert.Error(t, publishReviewSkip(context.Background(), fc, "o", "r", 1, "", ui.New(io.Discard)))
}

func TestSupersedeReviewSkip_UpdatesOnlyVerifiedBotNotes(t *testing.T) {
	// A skip note a run's completion merged its status preamble onto
	// (#9335) carries the run's terminal record, so it must be left
	// alone even though the skip marker starts a line of its body.
	mergedSkipNote := "<!-- fullsend:agent-status:run-7 -->\n" +
		"<!-- fullsend:status:terminal -->\n" +
		"🤖 Finished Review · ✅ Success · Started 2:34 PM UTC · Completed 2:39 PM UTC\n\n" +
		reviewSkipMarker + "\nskip text"
	fc := forge.NewFakeClient()
	fc.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {
			{ID: 1, Author: "o-review[bot]", AppClientID: "client", Body: reviewSkipMarker + "\nold"},
			{ID: 2, Author: "o-review[bot]", AppClientID: "other", Body: reviewSkipMarker + "\nleave me alone"},
			{ID: 3, Author: "human", AppClientID: "client", Body: reviewSkipMarker + "\nleave me alone"},
			{ID: 4, Author: "o-review[bot]", AppClientID: "client", Body: mergedSkipNote},
		},
	}

	require.NoError(t, supersedeReviewSkip(context.Background(), fc, "o", "r", 1,
		"0123456789012345678901234567890123456789", "fullsend-ai", "client"))

	comments := fc.IssueComments["o/r/1"]
	assert.Contains(t, comments[0].Body, "superseded by a full review")
	assert.Equal(t, reviewSkipMarker+"\nleave me alone", comments[1].Body)
	assert.Equal(t, reviewSkipMarker+"\nleave me alone", comments[2].Body)
	assert.Equal(t, mergedSkipNote, comments[3].Body, "a merged skip note keeps the run's terminal record")
	require.Len(t, fc.UpdatedComments, 1)
}

func TestSupersedeReviewSkip_SkipsAlreadySupersededNotes(t *testing.T) {
	fc := forge.NewFakeClient()
	alreadySuperseded := reviewSkipMarker + "\nFullsend's earlier unchanged-diff skip note " + supersededSkipPhrase +
		" a full review for commit 0000000000000000000000000000000000000000."
	fc.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {
			{ID: 1, Author: "o-review[bot]", AppClientID: "client", Body: reviewSkipMarker + "\nold"},
			{ID: 2, Author: "o-review[bot]", AppClientID: "client", Body: alreadySuperseded},
		},
	}

	require.NoError(t, supersedeReviewSkip(context.Background(), fc, "o", "r", 1,
		"0123456789012345678901234567890123456789", "fullsend-ai", "client"))

	comments := fc.IssueComments["o/r/1"]
	assert.Contains(t, comments[0].Body, "superseded by a full review for commit 012345678901")
	assert.Equal(t, alreadySuperseded, comments[1].Body)
	require.Len(t, fc.UpdatedComments, 1)
	assert.Equal(t, 1, fc.UpdatedComments[0].CommentID)
}

func TestSupersedeReviewSkip_WithoutClientIDIsNoop(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.Errors = map[string]error{"ListIssueComments": assert.AnError}

	require.NoError(t, supersedeReviewSkip(context.Background(), fc, "o", "r", 1,
		"0123456789012345678901234567890123456789", "fullsend-ai", ""))
	assert.Empty(t, fc.UpdatedComments)
}
