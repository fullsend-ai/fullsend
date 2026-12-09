package tracker

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

func TestNormalizeTitle(t *testing.T) {
	assert.Equal(t, "a b c", NormalizeTitle("  a \t b\n  c  "))
	assert.Equal(t, "Keep Case", NormalizeTitle("Keep Case"))
	assert.Empty(t, NormalizeTitle(" \n\t "))
}

func TestTitleSearchTerms(t *testing.T) {
	for _, tc := range []struct {
		name, title string
		want        []string
	}{
		{"longest first, lowercased", "Retro: Flaky e2e TIMEOUT in Checkout flow", []string{"checkout", "timeout", "flaky"}},
		{"stop words and short words dropped", "Fix the bug in it", []string{"bug", "fix"}},
		{"punctuated words skipped, not split", `post-retro.sh fails "quoted" (x) a\b`, []string{"fails"}},
		{"query syntax is never passed through", `summary ~ "x" OR project = OTHER AND label:bug`, []string{"project", "summary", "other"}},
		{"duplicates collapsed", "Deploy deploy DEPLOY", []string{"deploy"}},
		{"unicode letters kept", "Überprüfung fehlgeschlagen", []string{"fehlgeschlagen", "überprüfung"}},
		{"ties in lexical order", "zzz aaa mmm", []string{"aaa", "mmm", "zzz"}},
		{"no usable word", "CI: (#12) - ok", []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, TitleSearchTerms(tc.title))
		})
	}
}

// stubSearcher is a TitleSearcher returning a fixed result.
type stubSearcher struct {
	result  *TitleSearchResult
	err     error
	queries []TitleQuery
}

func (s *stubSearcher) SearchIssuesByTitle(_ context.Context, project string, q TitleQuery) (*TitleSearchResult, error) {
	s.queries = append(s.queries, q)
	return s.result, s.err
}

func TestFindIssuesByTitle_ExactMatching(t *testing.T) {
	s := &stubSearcher{result: &TitleSearchResult{Complete: true, Issues: []Issue{
		{Number: 9, Title: "Flaky  checkout\ttimeout ", State: IssueStateClosed},
		{Number: 3, Title: "Flaky checkout timeout", State: IssueStateOpen},
		{Number: 4, Title: "flaky checkout timeout"},
		{Number: 5, Title: "Flaky checkout timeout!"},
		{Number: 6, Title: "Flaky checkout timeout in CI"},
		{Number: 3, Title: "Flaky checkout timeout", State: IssueStateOpen},
	}}}

	got, err := FindIssuesByTitle(context.Background(), s, "o/r", " Flaky checkout   timeout", TitleMatchOptions{State: IssueStateAll, MaxResults: 50})
	require.NoError(t, err)
	assert.Equal(t, "Flaky checkout timeout", got.Title)
	assert.Equal(t, []string{"checkout", "timeout", "flaky"}, got.Terms)
	assert.True(t, got.Complete)
	assert.Equal(t, 6, got.Examined)
	require.Len(t, got.Matches, 2, "case and punctuation must match; repeats are dropped")
	assert.Equal(t, 3, got.Matches[0].Number, "ordered by number")
	assert.Equal(t, 9, got.Matches[1].Number, "white space differences still match")
	require.Len(t, s.queries, 1)
	assert.Equal(t, TitleQuery{Terms: []string{"checkout", "timeout", "flaky"}, State: IssueStateAll, MaxResults: 50}, s.queries[0])
}

func TestFindIssuesByTitle_StateFilterIsEnforced(t *testing.T) {
	s := &stubSearcher{result: &TitleSearchResult{Complete: true, Issues: []Issue{
		{Number: 1, Title: "Same", State: IssueStateClosed},
		{Number: 2, Title: "Same", State: IssueStateOpen},
		{Number: 3, Title: "Same"},
	}}}
	got, err := FindIssuesByTitle(context.Background(), s, "o/r", "Same", TitleMatchOptions{State: IssueStateOpen, MaxResults: 5})
	require.NoError(t, err)
	require.Len(t, got.Matches, 2)
	assert.Equal(t, 2, got.Matches[0].Number)
	assert.Equal(t, 3, got.Matches[1].Number, "an unreported state is kept")
}

func TestFindIssuesByTitle_IncompleteAndNoMatch(t *testing.T) {
	s := &stubSearcher{result: &TitleSearchResult{Complete: false, Issues: []Issue{{Number: 1, Title: "Other"}}}}
	got, err := FindIssuesByTitle(context.Background(), s, "o/r", "Wanted title", TitleMatchOptions{State: IssueStateAll, MaxResults: 1})
	require.NoError(t, err)
	assert.False(t, got.Complete)
	assert.NotNil(t, got.Matches)
	assert.Empty(t, got.Matches)
}

func TestFindIssuesByTitle_Errors(t *testing.T) {
	boom := errors.New("boom")
	ctx := context.Background()
	opts := TitleMatchOptions{State: IssueStateAll, MaxResults: 1}

	_, err := FindIssuesByTitle(ctx, &stubSearcher{err: boom}, "o/r", "title", opts)
	require.ErrorIs(t, err, boom, "a failed search is an error, never an empty result")

	_, err = FindIssuesByTitle(ctx, &stubSearcher{}, "o/r", "title", opts)
	require.ErrorContains(t, err, "no search result")

	_, err = FindIssuesByTitle(ctx, &stubSearcher{}, "o/r", " \t", opts)
	require.ErrorContains(t, err, "title must not be empty")

	_, err = FindIssuesByTitle(ctx, &stubSearcher{}, "o/r", "title", TitleMatchOptions{State: "merged", MaxResults: 1})
	require.ErrorContains(t, err, `unsupported issue state "merged"`)

	_, err = FindIssuesByTitle(ctx, &stubSearcher{}, "o/r", "title", TitleMatchOptions{State: IssueStateAll})
	require.ErrorContains(t, err, "must be positive")
}

func TestForgeClient_SearchIssuesByTitle(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.OpenIssues = map[string][]forge.Issue{"group/sub/proj": {
		{ID: 11, Number: 1, Title: "Flaky checkout", URL: "https://x/1"},
		{ID: 12, Number: 2, Title: "Flaky checkout", State: "closed", URL: "https://x/2"},
		{ID: 13, Number: 3, Title: "Flaky checkout later"},
	}}
	c := NewForgeClient(fc)

	got, err := FindIssuesByTitle(context.Background(), c, "group/sub/proj", "Flaky checkout", TitleMatchOptions{State: IssueStateAll, MaxResults: 10})
	require.NoError(t, err)
	assert.True(t, got.Complete)
	require.Len(t, got.Matches, 2)
	assert.Equal(t, Issue{ID: 11, Number: 1, Title: "Flaky checkout", URL: "https://x/1", State: "open"}, got.Matches[0])
	assert.Equal(t, "closed", got.Matches[1].State)
	// The fake keys issues by owner+"/"+repo, so matching proves the
	// nested GitLab path was split on its last slash.
	require.Len(t, fc.TitleSearches, 1)
	assert.Equal(t, forge.IssueTitleQuery{Terms: []string{"checkout", "flaky"}, State: forge.IssueStateAll, MaxResults: 10}, fc.TitleSearches[0])

	_, err = c.SearchIssuesByTitle(context.Background(), "noslash", TitleQuery{State: IssueStateAll, MaxResults: 1})
	require.ErrorContains(t, err, "invalid project")

	fc.Errors = map[string]error{"SearchIssuesByTitle": forge.ErrNotFound}
	_, err = c.SearchIssuesByTitle(context.Background(), "group/sub/proj", TitleQuery{State: IssueStateAll, MaxResults: 1})
	assert.True(t, IsNotFound(err))
}

func TestForgeClient_GetIssueContext(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.OpenIssues = map[string][]forge.Issue{"o/r": {{
		Number: 4, Title: "T", State: "open", CreatedAt: "c", UpdatedAt: "u",
		Author: "alice", Assignees: []string{"bob", "carol"},
	}, {Number: 5, Title: "No author"}}}
	c := NewForgeClient(fc)

	issue, err := c.GetIssue(context.Background(), "o/r", 4)
	require.NoError(t, err)
	assert.Equal(t, "open", issue.State)
	assert.Equal(t, "c", issue.CreatedAt)
	assert.Equal(t, "u", issue.UpdatedAt)
	assert.Equal(t, &Person{Name: "alice"}, issue.Reporter)
	assert.Equal(t, []Person{{Name: "bob"}, {Name: "carol"}}, issue.Assignees)
	assert.Nil(t, issue.Parent)
	assert.Nil(t, issue.Links)

	issue, err = c.GetIssue(context.Background(), "o/r", 5)
	require.NoError(t, err)
	assert.Nil(t, issue.Reporter)
	assert.Empty(t, issue.Assignees)
}

func TestJiraClient_SearchIssuesByTitle(t *testing.T) {
	c, fake, err := NewFakeJiraClientWithFake("https://acme.atlassian.net")
	require.NoError(t, err)
	fake.SearchResults = []jira.Issue{
		{ID: "100", Key: "PROJ-7", Fields: jira.IssueFields{Summary: "Flaky checkout", Status: jira.Status{Name: "Done", StatusCategory: jira.StatusCategory{Key: "done"}}}},
		{ID: "101", Key: "PROJ-8", Fields: jira.IssueFields{Summary: "Flaky checkout", Status: jira.Status{Name: "To Do", StatusCategory: jira.StatusCategory{Key: "new"}}}},
		{ID: "102", Key: "PROJ-9", Fields: jira.IssueFields{Summary: "Flaky checkout extra"}},
	}

	got, err := FindIssuesByTitle(context.Background(), c, "PROJ", "Flaky checkout", TitleMatchOptions{State: IssueStateAll, MaxResults: 25})
	require.NoError(t, err)
	assert.True(t, got.Complete)
	require.Len(t, got.Matches, 2)
	assert.Equal(t, Issue{ID: 100, Number: 7, Key: "PROJ-7", Title: "Flaky checkout", URL: "https://acme.atlassian.net/browse/PROJ-7", State: IssueStateClosed, Status: "Done"}, got.Matches[0])
	assert.Equal(t, IssueStateOpen, got.Matches[1].State)
	require.Len(t, fake.Searches, 1)
	assert.Equal(t, `project = "PROJ" AND summary ~ "checkout" AND summary ~ "flaky" ORDER BY created ASC`, fake.Searches[0].JQL)
	assert.Equal(t, []string{"summary", "status"}, fake.Searches[0].Fields)
	assert.Equal(t, 25, fake.Searches[0].MaxResults)
}

func TestJiraClient_SearchIssuesByTitleJQL(t *testing.T) {
	for _, tc := range []struct {
		name, project, state string
		terms                []string
		want                 string
	}{
		{"open", "PROJ", IssueStateOpen, []string{"word"}, `project = "PROJ" AND summary ~ "word" AND statusCategory != Done ORDER BY created ASC`},
		{"closed", "PROJ", IssueStateClosed, nil, `project = "PROJ" AND statusCategory = Done ORDER BY created ASC`},
		{"quotes and backslashes are escaped", `P"R\J`, IssueStateAll, []string{`a"b\c`}, `project = "P\"R\\J" AND summary ~ "a\"b\\c" ORDER BY created ASC`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, fake, err := NewFakeJiraClientWithFake("https://acme.atlassian.net")
			require.NoError(t, err)
			_, err = c.SearchIssuesByTitle(context.Background(), tc.project, TitleQuery{Terms: tc.terms, State: tc.state, MaxResults: 1})
			require.NoError(t, err)
			assert.Equal(t, tc.want, fake.Searches[0].JQL)
		})
	}
}

func TestJiraClient_SearchIssuesByTitleFailures(t *testing.T) {
	c, fake, err := NewFakeJiraClientWithFake("https://acme.atlassian.net")
	require.NoError(t, err)

	fake.SearchResults = []jira.Issue{{Key: "PROJ-1", Fields: jira.IssueFields{Summary: "Same"}}, {Key: "PROJ-2", Fields: jira.IssueFields{Summary: "Same"}}}
	fake.SearchIncomplete = true
	res, err := c.SearchIssuesByTitle(context.Background(), "PROJ", TitleQuery{State: IssueStateAll, MaxResults: 5})
	require.NoError(t, err)
	assert.False(t, res.Complete)

	fake.SearchIncomplete = false
	res, err = c.SearchIssuesByTitle(context.Background(), "PROJ", TitleQuery{State: IssueStateAll, MaxResults: 1})
	require.NoError(t, err)
	assert.False(t, res.Complete, "the bound cut the listing short")

	fake.SearchError = errors.New("search failed")
	_, err = c.SearchIssuesByTitle(context.Background(), "PROJ", TitleQuery{State: IssueStateAll, MaxResults: 5})
	require.ErrorContains(t, err, "search failed")

	fake.SearchError = nil
	fake.SearchResults = []jira.Issue{{Key: "garbage"}}
	_, err = c.SearchIssuesByTitle(context.Background(), "PROJ", TitleQuery{State: IssueStateAll, MaxResults: 5})
	require.ErrorContains(t, err, "unexpected Jira issue key")

	_, err = c.SearchIssuesByTitle(context.Background(), "PROJ", TitleQuery{State: "merged", MaxResults: 5})
	require.ErrorContains(t, err, "unsupported issue state")
}

func TestJiraClient_GetIssueContext(t *testing.T) {
	c, fake, err := NewFakeJiraClientWithFake("https://acme.atlassian.net")
	require.NoError(t, err)
	fake.Issues = map[string]*jira.Issue{
		"PROJ-2": {ID: "2", Key: "PROJ-2", Fields: jira.IssueFields{
			Summary:  "Child",
			Status:   jira.Status{Name: "In Review", StatusCategory: jira.StatusCategory{Key: "indeterminate"}},
			Created:  "2026-01-02T03:04:05.000+0000",
			Updated:  "2026-01-03T03:04:05.000+0000",
			Reporter: jira.User{AccountID: "acc-r", DisplayName: "Rita"},
			Assignee: jira.User{AccountID: "acc-a", DisplayName: "Andy"},
			Project:  &jira.ProjectRef{ID: "10000", Key: "PROJ"},
			Parent:   &jira.LinkedIssue{Key: "PROJ-1", Fields: jira.LinkedIssueFields{Summary: "Epic"}},
			IssueLinks: []jira.IssueLink{
				{Type: jira.IssueLinkType{Name: "Blocks", Inward: "is blocked by", Outward: "blocks"}, OutwardIssue: &jira.LinkedIssue{Key: "PROJ-3", Fields: jira.LinkedIssueFields{Summary: "Next"}}},
				{Type: jira.IssueLinkType{Name: "Blocks", Inward: "is blocked by", Outward: "blocks"}, InwardIssue: &jira.LinkedIssue{Key: "OTHER-4"}},
				{Type: jira.IssueLinkType{Name: "Broken"}},
			},
		}},
		"PROJ-5": {ID: "5", Key: "PROJ-5", Fields: jira.IssueFields{Status: jira.Status{Name: "Closed", StatusCategory: jira.StatusCategory{Key: "done"}}}},
		"PROJ-6": {ID: "6", Key: "PROJ-6"},
	}

	issue, err := c.GetIssue(context.Background(), "PROJ", 2)
	require.NoError(t, err)
	assert.Equal(t, IssueStateOpen, issue.State)
	assert.Equal(t, "In Review", issue.Status)
	assert.Equal(t, "2026-01-02T03:04:05.000+0000", issue.CreatedAt)
	assert.Equal(t, "2026-01-03T03:04:05.000+0000", issue.UpdatedAt)
	assert.Equal(t, &Person{Name: "Rita", AccountID: "acc-r"}, issue.Reporter)
	assert.Equal(t, []Person{{Name: "Andy", AccountID: "acc-a"}}, issue.Assignees)
	assert.Equal(t, &IssueRef{Key: "PROJ-1", Title: "Epic", URL: "https://acme.atlassian.net/browse/PROJ-1"}, issue.Parent)
	assert.Equal(t, []IssueLink{
		{Type: "Blocks", Direction: "outward", Relation: "blocks", Issue: IssueRef{Key: "PROJ-3", Title: "Next", URL: "https://acme.atlassian.net/browse/PROJ-3"}},
		{Type: "Blocks", Direction: "inward", Relation: "is blocked by", Issue: IssueRef{Key: "OTHER-4", URL: "https://acme.atlassian.net/browse/OTHER-4"}},
	}, issue.Links, "a link without an issue is skipped")

	issue, err = c.GetIssue(context.Background(), "PROJ", 5)
	require.NoError(t, err)
	assert.Equal(t, IssueStateClosed, issue.State)
	assert.Nil(t, issue.Reporter)
	assert.Equal(t, []Person{}, issue.Assignees)
	assert.Nil(t, issue.Parent)
	assert.Equal(t, []IssueLink{}, issue.Links)

	issue, err = c.GetIssue(context.Background(), "PROJ", 6)
	require.NoError(t, err)
	assert.Empty(t, issue.State, "no status category reported")
}

func TestJiraClient_ListNewestComments(t *testing.T) {
	c, fake, err := NewFakeJiraClientWithFake("https://acme.atlassian.net")
	require.NoError(t, err)
	fake.Comments = map[string][]jira.Comment{"PROJ-1": {{ID: "1"}, {ID: "2"}, {ID: "3"}}}

	comments, total, err := c.ListNewestComments(context.Background(), "PROJ", 1, 2)
	require.NoError(t, err)
	assert.Equal(t, 3, total)
	require.Len(t, comments, 2)
	assert.Equal(t, "2", comments[0].ID)
	assert.Equal(t, "3", comments[1].ID)
}

func TestJiraClient_ListCommentsWithCompleteness(t *testing.T) {
	c, fake, err := NewFakeJiraClientWithFake("https://acme.atlassian.net")
	require.NoError(t, err)
	fake.Comments = map[string][]jira.Comment{"PROJ-1": {{ID: "1", Author: jira.User{DisplayName: "A"}}, {ID: "2"}}}

	comments, complete, err := c.ListCommentsWithCompleteness(context.Background(), "PROJ", 1)
	require.NoError(t, err)
	assert.True(t, complete)
	require.Len(t, comments, 2)
	assert.Equal(t, "A", comments[0].Author)

	fake.IncompleteComments = map[string]bool{"PROJ-1": true}
	_, complete, err = c.ListCommentsWithCompleteness(context.Background(), "PROJ", 1)
	require.NoError(t, err)
	assert.False(t, complete)

	var _ CompletenessCommentLister = c
	var _ NewestCommentLister = c
	var _ TitleSearcher = c
	var _ TitleSearcher = NewForgeClient(forge.NewFakeClient())
}
