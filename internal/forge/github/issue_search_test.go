package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestGetIssue_ContextFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"number":     7,
			"title":      "Bug",
			"state":      "open",
			"created_at": "2026-11-14T00:05:58Z",
			"updated_at": "2026-11-15T10:00:00Z",
			"user":       map[string]any{"login": "octocat"},
			"assignees":  []map[string]any{{"login": "alice"}, {"login": "bob"}},
		})
	}))
	defer srv.Close()

	issue, err := newTestClient(t, srv).GetIssue(context.Background(), "org", "repo", 7)
	require.NoError(t, err)
	assert.Equal(t, "2026-11-15T10:00:00Z", issue.UpdatedAt)
	assert.Equal(t, "octocat", issue.Author)
	assert.Equal(t, []string{"alice", "bob"}, issue.Assignees)
}

func TestGetIssue_NoAuthorOrAssignees(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"number": 7, "user": nil, "assignees": nil})
	}))
	defer srv.Close()

	issue, err := newTestClient(t, srv).GetIssue(context.Background(), "org", "repo", 7)
	require.NoError(t, err)
	assert.Empty(t, issue.Author)
	assert.NotNil(t, issue.Assignees)
	assert.Empty(t, issue.Assignees)
}

// searchItem builds one /search/issues item.
func searchItem(number int, title string) map[string]any {
	return map[string]any{
		"id":       int64(1000 + number),
		"number":   number,
		"title":    title,
		"html_url": fmt.Sprintf("https://github.com/org/repo/issues/%d", number),
		"state":    "open",
	}
}

func TestSearchIssuesByTitle_QueryAndState(t *testing.T) {
	for _, tc := range []struct {
		state string
		want  string
	}{
		{forge.IssueStateAll, "repo:org/repo is:issue in:title flaky checkout"},
		{forge.IssueStateOpen, "repo:org/repo is:issue in:title is:open flaky checkout"},
		{forge.IssueStateClosed, "repo:org/repo is:issue in:title is:closed flaky checkout"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/search/issues", r.URL.Path)
				assert.Equal(t, tc.want, r.URL.Query().Get("q"))
				assert.Equal(t, "100", r.URL.Query().Get("per_page"))
				assert.Equal(t, "1", r.URL.Query().Get("page"))
				json.NewEncoder(w).Encode(map[string]any{
					"total_count": 1,
					"items":       []map[string]any{searchItem(3, "Flaky checkout")},
				})
			}))
			defer srv.Close()

			res, err := newTestClient(t, srv).SearchIssuesByTitle(context.Background(), "org", "repo", forge.IssueTitleQuery{
				Terms: []string{"flaky", "checkout"}, State: tc.state, MaxResults: 10,
			})
			require.NoError(t, err)
			assert.True(t, res.Complete)
			require.Len(t, res.Issues, 1)
			assert.Equal(t, forge.Issue{ID: 1003, Number: 3, Title: "Flaky checkout", URL: "https://github.com/org/repo/issues/3", State: "open"}, res.Issues[0])
		})
	}
}

func TestSearchIssuesByTitle_PaginatesToTotalAndSkipsPullRequests(t *testing.T) {
	var pages []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		pages = append(pages, page)
		var items []map[string]any
		switch page {
		case "1":
			for i := 1; i <= 100; i++ {
				items = append(items, searchItem(i, "t"))
			}
			items[0]["pull_request"] = map[string]any{"url": "x"}
		case "2":
			items = []map[string]any{searchItem(101, "t")}
		}
		json.NewEncoder(w).Encode(map[string]any{"total_count": 101, "items": items})
	}))
	defer srv.Close()

	res, err := newTestClient(t, srv).SearchIssuesByTitle(context.Background(), "org", "repo", forge.IssueTitleQuery{State: forge.IssueStateAll, MaxResults: 1000})
	require.NoError(t, err)
	assert.Equal(t, []string{"1", "2"}, pages)
	assert.True(t, res.Complete)
	assert.Len(t, res.Issues, 100, "the pull request is skipped")
	assert.Equal(t, 2, res.Issues[0].Number)
}

func TestSearchIssuesByTitle_RejectsInvalidRepository(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s", r.URL)
	}))
	defer srv.Close()

	for _, tc := range []struct{ name, owner, repo string }{
		{"qualifier in repo", "acme", "widgets -label:bug"},
		{"qualifier in owner", "acme repo:other/x", "widgets"},
		{"quote", "acme", `wid"gets`},
		{"empty owner", "", "widgets"},
		{"empty repo", "acme", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newTestClient(t, srv).SearchIssuesByTitle(context.Background(), tc.owner, tc.repo, forge.IssueTitleQuery{State: forge.IssueStateAll, MaxResults: 10})
			require.ErrorContains(t, err, "invalid repository")
		})
	}
}

func TestSearchIssuesByTitle_Incomplete(t *testing.T) {
	full := func(start int) []map[string]any {
		items := make([]map[string]any, 100)
		for i := range items {
			items[i] = searchItem(start+i, "t")
		}
		return items
	}
	for _, tc := range []struct {
		name      string
		max       int
		respond   func(page int) map[string]any
		wantPages int
		wantLen   int
	}{
		{
			name: "provider flags incomplete results",
			max:  100,
			respond: func(int) map[string]any {
				return map[string]any{"total_count": 1, "incomplete_results": true, "items": []map[string]any{searchItem(1, "t")}}
			},
			wantPages: 1, wantLen: 1,
		},
		{
			name: "max results reached with more remaining",
			max:  150,
			respond: func(page int) map[string]any {
				return map[string]any{"total_count": 300, "items": full((page-1)*100 + 1)}
			},
			wantPages: 2, wantLen: 150,
		},
		{
			name: "result cap of 1000",
			max:  10000,
			respond: func(page int) map[string]any {
				return map[string]any{"total_count": 5000, "items": full((page-1)*100 + 1)}
			},
			wantPages: 10, wantLen: 1000,
		},
		{
			name: "fewer results returned than counted",
			max:  1000,
			respond: func(page int) map[string]any {
				if page == 1 {
					return map[string]any{"total_count": 150, "items": full(1)}
				}
				return map[string]any{"total_count": 150, "items": []map[string]any{}}
			},
			wantPages: 2, wantLen: 100,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pages := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				pages++
				page, _ := strconv.Atoi(r.URL.Query().Get("page"))
				json.NewEncoder(w).Encode(tc.respond(page))
			}))
			defer srv.Close()

			res, err := newTestClient(t, srv).SearchIssuesByTitle(context.Background(), "org", "repo", forge.IssueTitleQuery{State: forge.IssueStateAll, MaxResults: tc.max})
			require.NoError(t, err)
			assert.False(t, res.Complete)
			assert.Equal(t, tc.wantPages, pages)
			assert.Len(t, res.Issues, tc.wantLen)
		})
	}
}

func TestSearchIssuesByTitle_MaxResultsExactlyAllResultsIsComplete(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"total_count": 2, "items": []map[string]any{searchItem(1, "a"), searchItem(2, "b")}})
	}))
	defer srv.Close()

	res, err := newTestClient(t, srv).SearchIssuesByTitle(context.Background(), "org", "repo", forge.IssueTitleQuery{State: forge.IssueStateAll, MaxResults: 2})
	require.NoError(t, err)
	assert.True(t, res.Complete)
	assert.Len(t, res.Issues, 2)
}

func TestSearchIssuesByTitle_Errors(t *testing.T) {
	t.Run("provider error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			w.Write([]byte(`{"message":"Validation Failed"}`))
		}))
		defer srv.Close()
		_, err := newTestClient(t, srv).SearchIssuesByTitle(context.Background(), "org", "repo", forge.IssueTitleQuery{State: forge.IssueStateAll, MaxResults: 1})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "search issues page 1")
	})
	t.Run("forbidden", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"message":"Resource not accessible"}`))
		}))
		defer srv.Close()
		_, err := newTestClient(t, srv).SearchIssuesByTitle(context.Background(), "org", "repo", forge.IssueTitleQuery{State: forge.IssueStateAll, MaxResults: 1})
		require.Error(t, err)
		assert.True(t, forge.IsForbidden(err))
	})
	t.Run("malformed response", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"items": "nope"}`))
		}))
		defer srv.Close()
		_, err := newTestClient(t, srv).SearchIssuesByTitle(context.Background(), "org", "repo", forge.IssueTitleQuery{State: forge.IssueStateAll, MaxResults: 1})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "decode issue search page 1")
	})
	t.Run("invalid query", func(t *testing.T) {
		c := New("test-token")
		_, err := c.SearchIssuesByTitle(context.Background(), "org", "repo", forge.IssueTitleQuery{State: forge.IssueStateAll})
		require.ErrorContains(t, err, "MaxResults must be positive")
		_, err = c.SearchIssuesByTitle(context.Background(), "org", "repo", forge.IssueTitleQuery{State: "merged", MaxResults: 1})
		require.ErrorContains(t, err, `unsupported state "merged"`)
	})
}
