package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// runGetJSON runs issues get and returns its output decoded both into the
// result type and into raw keys.
func runGetJSON(t *testing.T, cfg issuesGetConfig) (issueGetResult, map[string]json.RawMessage) {
	t.Helper()
	var buf bytes.Buffer
	cfg.testWriter = &buf
	require.NoError(t, runIssuesGet(context.Background(), &cfg))
	var result issueGetResult
	require.NoError(t, json.Unmarshal(buf.Bytes(), &result))
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(buf.Bytes(), &raw))
	return result, raw
}

func TestRunIssuesGet_ForgeContextFields(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "bot"
	fc.OpenIssues = map[string][]forge.Issue{"acme/widgets": {{
		Number: 1, Title: "T", Body: "B", URL: "https://github.com/acme/widgets/issues/1",
		State: "closed", CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-02T00:00:00Z",
		Author: "alice", Assignees: []string{"bob"},
	}}}

	result, raw := runGetJSON(t, issuesGetConfig{project: "acme/widgets", number: 1, testClient: tracker.NewForgeClient(fc)})

	// Pre-existing keys keep their meaning and presence.
	for _, key := range []string{"number", "title", "body", "url", "labels", "comments"} {
		assert.Contains(t, raw, key)
	}
	assert.NotContains(t, raw, "issue_type", "still omitted for GitHub/GitLab")
	assert.NotContains(t, raw, "components", "still omitted for GitHub/GitLab")
	assert.NotContains(t, raw, "key", "Jira only")

	assert.Equal(t, "acme/widgets", result.Project)
	require.NotNil(t, result.State)
	assert.Equal(t, "closed", *result.State)
	assert.Equal(t, "null", string(raw["status"]))
	assert.Equal(t, "2026-01-01T00:00:00Z", *result.CreatedAt)
	assert.Equal(t, "2026-01-02T00:00:00Z", *result.UpdatedAt)
	assert.Equal(t, &issuePersonResult{Name: "alice"}, result.Reporter)
	assert.Equal(t, []issuePersonResult{{Name: "bob"}}, result.Assignees)
	assert.Equal(t, "null", string(raw["parent"]))
	assert.Equal(t, "null", string(raw["links"]), "links are unavailable, not empty")
	assert.Equal(t, []string{"issue_type", "components", "status", "parent", "links"}, result.UnavailableFields)
	assert.True(t, result.CommentsComplete)
	assert.False(t, result.CommentsTruncated)
	assert.Equal(t, 0, result.CommentsTotal)
}

func TestRunIssuesGet_UnreportedValuesAreNull(t *testing.T) {
	fc := forge.NewFakeClient()
	_, err := fc.CreateIssue(context.Background(), "acme", "widgets", "T", "B")
	require.NoError(t, err)

	result, raw := runGetJSON(t, issuesGetConfig{project: "acme/widgets", number: 1, testClient: tracker.NewForgeClient(fc)})
	for _, key := range []string{"state", "created_at", "updated_at", "reporter"} {
		assert.Equal(t, "null", string(raw[key]), key)
	}
	assert.Equal(t, "[]", string(raw["assignees"]))
	assert.Empty(t, result.Assignees)
}

// newJiraContextTracker returns a Jira tracker with PROJ-5 carrying the
// full retro context and n comments.
func newJiraContextTracker(t *testing.T, n int) (tracker.Client, *tracker.FakeJiraClient) {
	t.Helper()
	tc, fake, err := tracker.NewFakeJiraClientWithFake("https://acme.atlassian.net")
	require.NoError(t, err)
	fake.Issues = map[string]*jira.Issue{"PROJ-5": {ID: "10005", Key: "PROJ-5", Fields: jira.IssueFields{
		Summary:   "Retro context",
		IssueType: &jira.IssueType{Name: "Bug"},
		Status:    jira.Status{Name: "In Review", StatusCategory: jira.StatusCategory{Key: "indeterminate"}},
		Labels:    []string{"retro"},
		Created:   "2026-01-02T03:04:05.000+0000",
		Updated:   "2026-01-03T03:04:05.000+0000",
		Reporter:  jira.User{AccountID: "acc-r", DisplayName: "Rita"},
		Project:   &jira.ProjectRef{ID: "1", Key: "MOVED"},
		Parent:    &jira.LinkedIssue{Key: "PROJ-1", Fields: jira.LinkedIssueFields{Summary: "Epic"}},
		IssueLinks: []jira.IssueLink{{
			Type:        jira.IssueLinkType{Name: "Blocks", Inward: "is blocked by", Outward: "blocks"},
			InwardIssue: &jira.LinkedIssue{Key: "OPS-2", Fields: jira.LinkedIssueFields{Summary: "Blocker"}},
		}},
	}}}
	comments := make([]jira.Comment, n)
	for i := range comments {
		comments[i] = jira.Comment{ID: fmt.Sprintf("%d", i+1), Body: fmt.Sprintf("comment %d ✓", i+1), Author: jira.User{DisplayName: "U"}}
	}
	fake.Comments = map[string][]jira.Comment{"PROJ-5": comments}
	return tc, fake
}

func TestRunIssuesGet_JiraContextFields(t *testing.T) {
	tc, _ := newJiraContextTracker(t, 2)
	result, raw := runGetJSON(t, issuesGetConfig{project: "PROJ", number: 5, testClient: tc})

	assert.Equal(t, "PROJ-5", result.Key)
	assert.Equal(t, "MOVED", result.Project, "the project Jira reports")
	assert.Equal(t, "open", *result.State)
	assert.Equal(t, "In Review", *result.Status)
	assert.Equal(t, "2026-01-02T03:04:05.000+0000", *result.CreatedAt)
	assert.Equal(t, &issuePersonResult{Name: "Rita", AccountID: "acc-r"}, result.Reporter)
	assert.Equal(t, []issuePersonResult{}, result.Assignees)
	assert.Equal(t, &issueRefResult{Key: "PROJ-1", Title: "Epic", URL: "https://acme.atlassian.net/browse/PROJ-1"}, result.Parent)
	assert.Equal(t, []issueLinkResult{{
		Type: "Blocks", Direction: "inward", Relation: "is blocked by",
		issueRefResult: issueRefResult{Key: "OPS-2", Title: "Blocker", URL: "https://acme.atlassian.net/browse/OPS-2"},
	}}, result.Links)
	assert.Equal(t, []string{}, result.UnavailableFields)
	assert.Equal(t, "Bug", result.IssueType)
	assert.Equal(t, "[]", string(raw["components"]))
	assert.Equal(t, 2, result.CommentsTotal)
	assert.True(t, result.CommentsComplete)
	assert.False(t, result.CommentsTruncated)
}

func TestRunIssuesGet_JiraNoLinksIsEmpty(t *testing.T) {
	tc, fake := newJiraContextTracker(t, 0)
	fake.Issues["PROJ-5"].Fields.IssueLinks = nil
	fake.Issues["PROJ-5"].Fields.Parent = nil
	_, raw := runGetJSON(t, issuesGetConfig{project: "PROJ", number: 5, testClient: tc})
	assert.Equal(t, "[]", string(raw["links"]), "no links, as opposed to unavailable")
	assert.Equal(t, "null", string(raw["parent"]))
}

func TestRunIssuesGet_BoundedComments(t *testing.T) {
	tc, _ := newJiraContextTracker(t, 5)
	result, _ := runGetJSON(t, issuesGetConfig{project: "PROJ", number: 5, testClient: tc, maxComments: 2, maxCommentChars: 9})

	require.Len(t, result.Comments, 2)
	assert.Equal(t, "4", result.Comments[0].ID, "the newest comments are kept, oldest first")
	assert.Equal(t, "5", result.Comments[1].ID)
	assert.Equal(t, "comment 5", result.Comments[1].Body, "clipped by characters")
	assert.True(t, result.Comments[1].Truncated)
	assert.Equal(t, 5, result.CommentsTotal)
	assert.Equal(t, 3, result.CommentsOmitted)
	assert.True(t, result.CommentsComplete)
	assert.True(t, result.CommentsTruncated)

	result, _ = runGetJSON(t, issuesGetConfig{project: "PROJ", number: 5, testClient: tc, maxComments: 10, maxCommentChars: 11})
	assert.Len(t, result.Comments, 5)
	assert.Equal(t, "comment 1 ✓", result.Comments[0].Body, "a body within the limit is not clipped")
	assert.False(t, result.Comments[0].Truncated)
	assert.Equal(t, 0, result.CommentsOmitted)
	assert.False(t, result.CommentsTruncated)
}

func TestRunIssuesGet_IncompleteJiraComments(t *testing.T) {
	tc, fake := newJiraContextTracker(t, 3)
	fake.IncompleteComments = map[string]bool{"PROJ-5": true}
	result, _ := runGetJSON(t, issuesGetConfig{project: "PROJ", number: 5, testClient: tc})
	assert.Len(t, result.Comments, 3, "the comments read are still printed")
	assert.False(t, result.CommentsComplete)
	assert.True(t, result.CommentsTruncated)
	assert.Equal(t, 0, result.CommentsOmitted)
}

func TestRunIssuesGet_IncompleteJiraCommentsBounded(t *testing.T) {
	tc, fake := newJiraContextTracker(t, 6)
	// The incomplete listing holds only the oldest 3 of the 6 comments.
	fake.IncompleteComments = map[string]bool{"PROJ-5": true}
	fake.IncompleteCommentsRead = map[string]int{"PROJ-5": 3}
	result, _ := runGetJSON(t, issuesGetConfig{project: "PROJ", number: 5, testClient: tc, maxComments: 2})
	require.Len(t, result.Comments, 2)
	assert.Equal(t, "5", result.Comments[0].ID, "the issue's newest comments are kept, oldest first")
	assert.Equal(t, "6", result.Comments[1].ID)
	assert.Equal(t, 6, result.CommentsTotal)
	assert.Equal(t, 4, result.CommentsOmitted)
	assert.False(t, result.CommentsComplete)
	assert.True(t, result.CommentsTruncated)
}

func TestRunIssuesGet_IncompleteJiraCommentsBoundedRetrievesAll(t *testing.T) {
	tc, fake := newJiraContextTracker(t, 6)
	// The listing is incomplete, but --max-comments exceeds the total, so
	// the newest-comments fallback returns every comment.
	fake.IncompleteComments = map[string]bool{"PROJ-5": true}
	fake.IncompleteCommentsRead = map[string]int{"PROJ-5": 3}
	result, _ := runGetJSON(t, issuesGetConfig{project: "PROJ", number: 5, testClient: tc, maxComments: 10})
	assert.Len(t, result.Comments, 6)
	assert.Equal(t, 6, result.CommentsTotal)
	assert.Equal(t, 0, result.CommentsOmitted)
	assert.True(t, result.CommentsComplete)
	assert.False(t, result.CommentsTruncated)
}

func TestRunIssuesGet_BodyClipping(t *testing.T) {
	fc := forge.NewFakeClient()
	_, err := fc.CreateIssue(context.Background(), "acme", "widgets", "T", "héllo wörld")
	require.NoError(t, err)
	tc := tracker.NewForgeClient(fc)

	result, _ := runGetJSON(t, issuesGetConfig{project: "acme/widgets", number: 1, testClient: tc, maxBodyChars: 5})
	assert.Equal(t, "héllo", result.Body)
	assert.True(t, result.BodyTruncated)

	result, _ = runGetJSON(t, issuesGetConfig{project: "acme/widgets", number: 1, testClient: tc})
	assert.Equal(t, "héllo wörld", result.Body)
	assert.False(t, result.BodyTruncated)
}

func TestRunIssuesGet_NegativeBounds(t *testing.T) {
	tc := tracker.NewForgeClient(forge.NewFakeClient())
	for name, cfg := range map[string]issuesGetConfig{
		"--max-comments":      {maxComments: -1},
		"--max-body-chars":    {maxBodyChars: -1},
		"--max-comment-chars": {maxCommentChars: -1},
	} {
		cfg.project, cfg.number, cfg.testClient, cfg.testWriter = "acme/widgets", 1, tc, &bytes.Buffer{}
		err := runIssuesGet(context.Background(), &cfg)
		require.ErrorContains(t, err, name+" must not be negative")
	}
}

func TestNewIssuesGetCmd_BoundFlags(t *testing.T) {
	cmd := newIssuesGetCmd()
	for _, name := range []string{"max-comments", "max-body-chars", "max-comment-chars"} {
		f := cmd.Flags().Lookup(name)
		require.NotNil(t, f, name)
		assert.Equal(t, "0", f.DefValue, "unbounded by default, as before")
	}
}

func TestClipChars(t *testing.T) {
	got, cut := clipChars("abc", 0)
	assert.Equal(t, "abc", got)
	assert.False(t, cut)
	got, cut = clipChars("日本語テキスト", 3)
	assert.Equal(t, "日本語", got, "never splits a multi-byte character")
	assert.True(t, cut)
	got, cut = clipChars("abc", 3)
	assert.Equal(t, "abc", got)
	assert.False(t, cut)
}
