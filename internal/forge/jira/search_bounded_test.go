package jira

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// boundedIssues returns n issues keyed PROJ-<start>...
func boundedIssues(start, n int) []Issue {
	issues := make([]Issue, n)
	for i := range issues {
		issues[i] = Issue{ID: fmt.Sprintf("%d", start+i), Key: fmt.Sprintf("PROJ-%d", start+i)}
	}
	return issues
}

func TestSearchIssuesBounded_PaginatesToLastPage(t *testing.T) {
	t.Parallel()
	client, mux := setupTest(t)
	var tokens []string
	mux.HandleFunc("/rest/api/3/search/jql", func(w http.ResponseWriter, r *http.Request) {
		var body searchRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, `project = "PROJ" AND summary ~ "flaky"`, body.JQL)
		assert.Equal(t, []string{"summary", "status"}, body.Fields)
		tokens = append(tokens, body.NextPageToken)
		switch body.NextPageToken {
		case "":
			assert.Equal(t, 100, body.MaxResults)
			writeJSON(t, w, http.StatusOK, SearchResult{Issues: boundedIssues(1, 100), NextPageToken: "p2"})
		case "p2":
			assert.Equal(t, 100, body.MaxResults)
			writeJSON(t, w, http.StatusOK, SearchResult{Issues: boundedIssues(101, 20), IsLast: true})
		}
	})

	issues, complete, err := client.SearchIssuesBounded(context.Background(), `project = "PROJ" AND summary ~ "flaky"`, []string{"summary", "status"}, 1000)
	require.NoError(t, err)
	assert.True(t, complete)
	assert.Len(t, issues, 120)
	assert.Equal(t, []string{"", "p2"}, tokens)
}

func TestSearchIssuesBounded_Incomplete(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		max       int
		respond   func(page int) SearchResult
		wantLen   int
		wantPages int
	}{
		{
			name: "max results reached before the last page",
			max:  150,
			respond: func(page int) SearchResult {
				return SearchResult{Issues: boundedIssues(page*100, 100), NextPageToken: "more"}
			},
			wantLen:   150,
			wantPages: 2,
		},
		{
			name:      "last page returns more than the bound",
			max:       5,
			respond:   func(int) SearchResult { return SearchResult{Issues: boundedIssues(1, 10), IsLast: true} },
			wantLen:   5,
			wantPages: 1,
		},
		{
			name:      "empty pages until the page cap",
			max:       10,
			respond:   func(int) SearchResult { return SearchResult{NextPageToken: "more"} },
			wantLen:   0,
			wantPages: maxSearchPages,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, mux := setupTest(t)
			pages := 0
			mux.HandleFunc("/rest/api/3/search/jql", func(w http.ResponseWriter, r *http.Request) {
				pages++
				writeJSON(t, w, http.StatusOK, tc.respond(pages))
			})

			issues, complete, err := client.SearchIssuesBounded(context.Background(), "project = PROJ", nil, tc.max)
			require.NoError(t, err)
			assert.False(t, complete)
			assert.Len(t, issues, tc.wantLen)
			assert.Equal(t, tc.wantPages, pages)
		})
	}
}

func TestSearchIssuesBounded_RequestsOnlyTheRemainingBound(t *testing.T) {
	t.Parallel()
	client, mux := setupTest(t)
	mux.HandleFunc("/rest/api/3/search/jql", func(w http.ResponseWriter, r *http.Request) {
		var body searchRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, 7, body.MaxResults)
		writeJSON(t, w, http.StatusOK, SearchResult{Issues: boundedIssues(1, 7), IsLast: true})
	})

	issues, complete, err := client.SearchIssuesBounded(context.Background(), "project = PROJ", nil, 7)
	require.NoError(t, err)
	assert.True(t, complete, "the last page within the bound is complete")
	assert.Len(t, issues, 7)
}

func TestSearchIssuesBounded_Errors(t *testing.T) {
	t.Parallel()
	t.Run("more results without a token", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		mux.HandleFunc("/rest/api/3/search/jql", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, http.StatusOK, SearchResult{Issues: boundedIssues(1, 1)})
		})
		issues, complete, err := client.SearchIssuesBounded(context.Background(), "project = PROJ", nil, 10)
		require.ErrorContains(t, err, "no nextPageToken")
		assert.False(t, complete)
		assert.Nil(t, issues)
	})
	t.Run("provider failure on a later page", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		pages := 0
		mux.HandleFunc("/rest/api/3/search/jql", func(w http.ResponseWriter, r *http.Request) {
			pages++
			if pages == 1 {
				writeJSON(t, w, http.StatusOK, SearchResult{Issues: boundedIssues(1, 100), NextPageToken: "p2"})
				return
			}
			writeJSON(t, w, http.StatusBadRequest, map[string]any{"errorMessages": []string{"bad jql"}})
		})
		issues, complete, err := client.SearchIssuesBounded(context.Background(), "project = PROJ", nil, 1000)
		require.ErrorContains(t, err, "search issues (page 2)")
		assert.False(t, complete)
		assert.Nil(t, issues, "a failed search returns no partial result")
	})
	t.Run("non-positive bound", func(t *testing.T) {
		t.Parallel()
		client, _ := setupTest(t)
		_, _, err := client.SearchIssuesBounded(context.Background(), "project = PROJ", nil, 0)
		require.ErrorContains(t, err, "maxResults must be positive")
	})
}

func TestListCommentsWithCompleteness(t *testing.T) {
	t.Parallel()
	t.Run("complete", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		mux.HandleFunc("/rest/api/3/issue/PROJ-1/comment", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, http.StatusOK, CommentPage{Comments: []Comment{{ID: "1"}, {ID: "2"}}, Total: 2})
		})
		comments, complete, err := client.ListCommentsWithCompleteness(context.Background(), "PROJ-1")
		require.NoError(t, err)
		assert.True(t, complete)
		assert.Len(t, comments, 2)
	})
	t.Run("stopped by the page cap", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		pages := 0
		mux.HandleFunc("/rest/api/3/issue/PROJ-1/comment", func(w http.ResponseWriter, r *http.Request) {
			pages++
			writeJSON(t, w, http.StatusOK, CommentPage{Comments: []Comment{{ID: fmt.Sprintf("%d", pages)}}, Total: 1 << 20})
		})
		comments, complete, err := client.ListCommentsWithCompleteness(context.Background(), "PROJ-1")
		require.NoError(t, err)
		assert.False(t, complete)
		assert.Len(t, comments, maxListPages, "the comments read are kept")

		// ListComments keeps returning the partial listing.
		comments, err = client.ListComments(context.Background(), "PROJ-1")
		require.NoError(t, err)
		assert.Len(t, comments, maxListPages)
	})
	t.Run("failure", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		mux.HandleFunc("/rest/api/3/issue/PROJ-1/comment", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, http.StatusBadRequest, map[string]any{})
		})
		_, _, err := client.ListCommentsWithCompleteness(context.Background(), "PROJ-1")
		require.Error(t, err)
		_, err = client.ListComments(context.Background(), "PROJ-1")
		require.Error(t, err)
	})
}

func TestListChangelogWithCompleteness(t *testing.T) {
	t.Parallel()
	t.Run("complete", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		mux.HandleFunc("/rest/api/3/issue/PROJ-1/changelog", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, http.StatusOK, changelogPage{Values: []ChangelogEntry{{ID: "1"}, {ID: "2"}}, Total: 2, IsLast: true})
		})
		entries, complete, err := client.ListChangelogWithCompleteness(context.Background(), "PROJ-1")
		require.NoError(t, err)
		assert.True(t, complete)
		assert.Len(t, entries, 2)
	})
	t.Run("stopped by the page cap", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		pages := 0
		mux.HandleFunc("/rest/api/3/issue/PROJ-1/changelog", func(w http.ResponseWriter, r *http.Request) {
			pages++
			writeJSON(t, w, http.StatusOK, changelogPage{Values: []ChangelogEntry{{ID: fmt.Sprintf("%d", pages)}}, Total: 1 << 20})
		})
		entries, complete, err := client.ListChangelogWithCompleteness(context.Background(), "PROJ-1")
		require.NoError(t, err)
		assert.False(t, complete)
		assert.Len(t, entries, maxListPages, "the entries read are kept")

		// ListChangelog keeps returning the partial listing.
		entries, err = client.ListChangelog(context.Background(), "PROJ-1")
		require.NoError(t, err)
		assert.Len(t, entries, maxListPages)
	})
	t.Run("failure", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		handlerCalled := false
		mux.HandleFunc("/rest/api/3/issue/PROJ-1/changelog", func(w http.ResponseWriter, r *http.Request) {
			handlerCalled = true
			writeJSON(t, w, http.StatusBadRequest, map[string]any{})
		})
		_, _, err := client.ListChangelogWithCompleteness(context.Background(), "PROJ-1")
		require.Error(t, err)
		assert.True(t, handlerCalled, "the changelog handler was not called")
		_, err = client.ListChangelog(context.Background(), "PROJ-1")
		require.Error(t, err)
	})
}

func TestListNewestComments(t *testing.T) {
	t.Parallel()
	t.Run("reads newest first and returns oldest first", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		mux.HandleFunc("/rest/api/3/issue/PROJ-1/comment", func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "-created", r.URL.Query().Get("orderBy"))
			assert.Equal(t, "0", r.URL.Query().Get("startAt"))
			assert.Equal(t, "2", r.URL.Query().Get("maxResults"))
			writeJSON(t, w, http.StatusOK, CommentPage{Comments: []Comment{{ID: "10"}, {ID: "9"}}, Total: 10})
		})
		comments, total, err := client.ListNewestComments(context.Background(), "PROJ-1", 2)
		require.NoError(t, err)
		assert.Equal(t, 10, total)
		require.Len(t, comments, 2)
		assert.Equal(t, "9", comments[0].ID)
		assert.Equal(t, "10", comments[1].ID)
	})
	t.Run("fewer comments than requested", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		mux.HandleFunc("/rest/api/3/issue/PROJ-1/comment", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, http.StatusOK, CommentPage{Comments: []Comment{{ID: "2"}, {ID: "1"}}, Total: 2})
		})
		comments, total, err := client.ListNewestComments(context.Background(), "PROJ-1", 50)
		require.NoError(t, err)
		assert.Equal(t, 2, total)
		require.Len(t, comments, 2)
		assert.Equal(t, "1", comments[0].ID)
	})
	t.Run("rejects a non-positive count", func(t *testing.T) {
		t.Parallel()
		client, _ := setupTest(t)
		_, _, err := client.ListNewestComments(context.Background(), "PROJ-1", 0)
		require.ErrorContains(t, err, "n must be positive")
	})
	t.Run("failure", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		mux.HandleFunc("/rest/api/3/issue/PROJ-1/comment", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, http.StatusBadRequest, map[string]any{})
		})
		_, _, err := client.ListNewestComments(context.Background(), "PROJ-1", 2)
		require.Error(t, err)
	})
}

func TestIssueFields_DecodesParentAndLinks(t *testing.T) {
	t.Parallel()
	var issue Issue
	require.NoError(t, json.Unmarshal([]byte(`{
		"key": "PROJ-2",
		"fields": {
			"parent": {"id": "10", "key": "PROJ-1", "fields": {"summary": "Epic"}},
			"issuelinks": [
				{"id": "1", "type": {"name": "Blocks", "inward": "is blocked by", "outward": "blocks"},
				 "outwardIssue": {"key": "PROJ-3", "fields": {"summary": "Downstream"}}},
				{"id": "2", "type": {"name": "Relates", "inward": "relates to", "outward": "relates to"},
				 "inwardIssue": {"key": "OTHER-4", "fields": {"summary": "Related"}}}
			]
		}
	}`), &issue))
	require.NotNil(t, issue.Fields.Parent)
	assert.Equal(t, "PROJ-1", issue.Fields.Parent.Key)
	assert.Equal(t, "Epic", issue.Fields.Parent.Fields.Summary)
	require.Len(t, issue.Fields.IssueLinks, 2)
	assert.Equal(t, "blocks", issue.Fields.IssueLinks[0].Type.Outward)
	assert.Equal(t, "PROJ-3", issue.Fields.IssueLinks[0].OutwardIssue.Key)
	assert.Nil(t, issue.Fields.IssueLinks[0].InwardIssue)
	assert.Equal(t, "OTHER-4", issue.Fields.IssueLinks[1].InwardIssue.Key)
}
