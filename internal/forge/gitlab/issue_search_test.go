package gitlab

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

const issueSearchPath = "/api/v4/projects/owner%2Frepo/issues"

func TestGetIssue_ContextFields(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc(issueSearchPath+"/5", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"id": 1, "iid": 5, "title": "T", "state": "closed",
			"created_at": "2026-11-14T00:05:58Z",
			"updated_at": "2026-11-15T10:00:00Z",
			"author":     map[string]any{"username": "alice"},
			"assignees":  []map[string]any{{"username": "bob"}},
		})
	})

	issue, err := client.GetIssue(context.Background(), "owner", "repo", 5)
	require.NoError(t, err)
	assert.Equal(t, "closed", issue.State)
	assert.Equal(t, "2026-11-14T00:05:58Z", issue.CreatedAt)
	assert.Equal(t, "2026-11-15T10:00:00Z", issue.UpdatedAt)
	assert.Equal(t, "alice", issue.Author)
	assert.Equal(t, []string{"bob"}, issue.Assignees)
}

func TestGetIssue_OpenedStateAndNoAuthor(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc(issueSearchPath+"/5", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{"id": 1, "iid": 5, "state": "opened"})
	})

	issue, err := client.GetIssue(context.Background(), "owner", "repo", 5)
	require.NoError(t, err)
	assert.Equal(t, "open", issue.State)
	assert.Empty(t, issue.Author)
	assert.Empty(t, issue.Assignees)
}

// TestGetIssue_MergeRequestNoteTarget pins that a merge request client
// reads the merge request with the IID, never the issue with the same IID.
func TestGetIssue_MergeRequestNoteTarget(t *testing.T) {
	client, mux := setupTest(t)
	client.noteTarget = "merge_requests"
	mux.HandleFunc(issueSearchPath+"/5", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the issue with the same IID was read")
		w.WriteHeader(http.StatusInternalServerError)
	})
	mux.HandleFunc("/api/v4/projects/owner%2Frepo/merge_requests/5", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"id": 9, "iid": 5, "title": "MR", "state": "opened",
			"web_url": "https://gitlab.example.com/moved/repo/-/merge_requests/5",
		})
	})

	issue, err := client.GetIssue(context.Background(), "owner", "repo", 5)
	require.NoError(t, err)
	assert.Equal(t, 5, issue.Number)
	assert.True(t, issue.IsPullRequest)
	assert.Equal(t, "https://gitlab.example.com/moved/repo/-/merge_requests/5", issue.URL)
}

// gitlabSearchItems builds n issue items numbered from start.
func gitlabSearchItems(start, n int) []map[string]any {
	items := make([]map[string]any, n)
	for i := range items {
		iid := start + i
		items[i] = map[string]any{
			"id":      10000 + iid,
			"iid":     iid,
			"title":   fmt.Sprintf("Issue %d", iid),
			"web_url": fmt.Sprintf("https://gitlab.example/owner/repo/-/issues/%d", iid),
			"state":   "opened",
		}
	}
	return items
}

func TestSearchIssuesByTitle_GitLabQueryAndState(t *testing.T) {
	for _, tc := range []struct {
		state, want string
	}{
		{forge.IssueStateAll, "all"},
		{forge.IssueStateOpen, "opened"},
		{forge.IssueStateClosed, "closed"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			client, mux := setupTest(t)
			mux.HandleFunc(issueSearchPath, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				assert.Equal(t, "flaky checkout", q.Get("search"))
				assert.Equal(t, "title", q.Get("in"))
				assert.Equal(t, tc.want, q.Get("state"))
				assert.Equal(t, "created_at", q.Get("order_by"))
				assert.Equal(t, "asc", q.Get("sort"))
				assert.Equal(t, "100", q.Get("per_page"))
				assert.Equal(t, "1", q.Get("page"))
				w.Header().Set("X-Next-Page", "")
				writeJSON(t, w, http.StatusOK, gitlabSearchItems(1, 1))
			})

			res, err := client.SearchIssuesByTitle(context.Background(), "owner", "repo", forge.IssueTitleQuery{
				Terms: []string{"flaky", "checkout"}, State: tc.state, MaxResults: 10,
			})
			require.NoError(t, err)
			assert.True(t, res.Complete)
			require.Len(t, res.Issues, 1)
			assert.Equal(t, forge.Issue{ID: 10001, Number: 1, Title: "Issue 1", URL: "https://gitlab.example/owner/repo/-/issues/1", State: "open"}, res.Issues[0])
		})
	}
}

func TestSearchIssuesByTitle_GitLabNoTermsListsEverything(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc(issueSearchPath, func(w http.ResponseWriter, r *http.Request) {
		assert.False(t, r.URL.Query().Has("search"))
		assert.False(t, r.URL.Query().Has("in"))
		writeJSON(t, w, http.StatusOK, []map[string]any{})
	})

	res, err := client.SearchIssuesByTitle(context.Background(), "owner", "repo", forge.IssueTitleQuery{State: forge.IssueStateAll, MaxResults: 10})
	require.NoError(t, err)
	assert.True(t, res.Complete)
	assert.Empty(t, res.Issues)
	assert.NotNil(t, res.Issues)
}

func TestSearchIssuesByTitle_GitLabPagination(t *testing.T) {
	for _, tc := range []struct {
		name         string
		max          int
		total        int
		nextHeader   bool // send X-Next-Page
		wantComplete bool
		wantPages    int
		wantLen      int
	}{
		{name: "short last page", max: 1000, total: 150, wantComplete: true, wantPages: 2, wantLen: 150},
		{name: "full last page with empty next page header", max: 1000, total: 200, nextHeader: true, wantComplete: true, wantPages: 2, wantLen: 200},
		{name: "full last page without header needs an empty page", max: 1000, total: 200, wantComplete: true, wantPages: 3, wantLen: 200},
		{name: "max results reached with more remaining", max: 150, total: 300, nextHeader: true, wantComplete: false, wantPages: 2, wantLen: 150},
		{name: "max results equal to total", max: 100, total: 100, nextHeader: true, wantComplete: true, wantPages: 1, wantLen: 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, mux := setupTest(t)
			pages := 0
			mux.HandleFunc(issueSearchPath, func(w http.ResponseWriter, r *http.Request) {
				pages++
				page, _ := strconv.Atoi(r.URL.Query().Get("page"))
				start := (page-1)*100 + 1
				n := min(100, max(0, tc.total-start+1))
				if tc.nextHeader {
					next := ""
					if start+n <= tc.total {
						next = strconv.Itoa(page + 1)
					}
					w.Header().Set("X-Next-Page", next)
				}
				writeJSON(t, w, http.StatusOK, gitlabSearchItems(start, n))
			})

			res, err := client.SearchIssuesByTitle(context.Background(), "owner", "repo", forge.IssueTitleQuery{State: forge.IssueStateAll, MaxResults: tc.max})
			require.NoError(t, err)
			assert.Equal(t, tc.wantComplete, res.Complete)
			assert.Equal(t, tc.wantPages, pages)
			assert.Len(t, res.Issues, tc.wantLen)
		})
	}
}

func TestSearchIssuesByTitle_GitLabPageCap(t *testing.T) {
	client, mux := setupTest(t)
	pages := 0
	mux.HandleFunc(issueSearchPath, func(w http.ResponseWriter, r *http.Request) {
		pages++
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		writeJSON(t, w, http.StatusOK, gitlabSearchItems((page-1)*100+1, 100))
	})

	res, err := client.SearchIssuesByTitle(context.Background(), "owner", "repo", forge.IssueTitleQuery{State: forge.IssueStateAll, MaxResults: 1 << 30})
	require.NoError(t, err)
	assert.False(t, res.Complete)
	assert.Equal(t, gitlabIssueSearchMaxPages, pages)
}

func TestSearchIssuesByTitle_GitLabErrors(t *testing.T) {
	t.Run("provider error", func(t *testing.T) {
		client, mux := setupTest(t)
		mux.HandleFunc(issueSearchPath, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, http.StatusBadRequest, map[string]any{"message": "bad"})
		})
		_, err := client.SearchIssuesByTitle(context.Background(), "owner", "repo", forge.IssueTitleQuery{State: forge.IssueStateAll, MaxResults: 1})
		require.ErrorContains(t, err, "search issues page 1")
	})
	t.Run("malformed response", func(t *testing.T) {
		client, mux := setupTest(t)
		mux.HandleFunc(issueSearchPath, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, http.StatusOK, map[string]any{"not": "a list"})
		})
		_, err := client.SearchIssuesByTitle(context.Background(), "owner", "repo", forge.IssueTitleQuery{State: forge.IssueStateAll, MaxResults: 1})
		require.ErrorContains(t, err, "decode issue search page 1")
	})
	t.Run("invalid query", func(t *testing.T) {
		client, _ := setupTest(t)
		_, err := client.SearchIssuesByTitle(context.Background(), "owner", "repo", forge.IssueTitleQuery{State: forge.IssueStateAll})
		require.ErrorContains(t, err, "MaxResults must be positive")
		_, err = client.SearchIssuesByTitle(context.Background(), "owner", "repo", forge.IssueTitleQuery{State: "merged", MaxResults: 1})
		require.ErrorContains(t, err, `unsupported state "merged"`)
	})
}
