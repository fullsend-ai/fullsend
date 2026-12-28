package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestCreateIssueWithLabels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "/repos/owner/repo/issues", r.URL.Path)

		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		assert.Equal(t, "Follow-up", body["title"])
		assert.Equal(t, "Body", body["body"])
		assert.Equal(t, []any{"type/chore"}, body["labels"])

		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{
			"number":   77,
			"title":    "Follow-up",
			"body":     "Body",
			"html_url": "https://github.com/owner/repo/issues/77",
			"labels":   []map[string]any{{"name": "type/chore"}},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	issue, err := client.CreateIssue(context.Background(), "owner", "repo", "Follow-up", "Body", "type/chore")
	require.NoError(t, err)
	assert.Equal(t, 77, issue.Number)
	assert.Equal(t, "Follow-up", issue.Title)
	assert.Equal(t, "Body", issue.Body)
	assert.Equal(t, []string{"type/chore"}, issue.Labels)
}

func TestCreateIssueEscapesRepositoryPathSegment(t *testing.T) {
	tests := []struct {
		name string
		repo string
		path string
	}{
		{name: "fragment", repo: "widgets#ignored", path: "/repos/acme/widgets%23ignored/issues"},
		{name: "query", repo: "widgets?ignored", path: "/repos/acme/widgets%3Fignored/issues"},
		{name: "extra path segments", repo: "widgets/issues/42/comments", path: "/repos/acme/widgets%2Fissues%2F42%2Fcomments/issues"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handlerCalled := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handlerCalled = true
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, tc.path, r.URL.EscapedPath())
				assert.Empty(t, r.URL.RawQuery)
				json.NewEncoder(w).Encode(map[string]any{"number": 1, "title": "title"})
			}))
			defer srv.Close()

			_, err := newTestClient(t, srv).CreateIssue(context.Background(), "acme", tc.repo, "title", "body")
			require.NoError(t, err)
			assert.True(t, handlerCalled, "handler was not called — URL path mismatch")
		})
	}
}

func TestCreateIssueRetriesWithoutLabelsOnValidationError(t *testing.T) {
	call := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call++
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "/repos/owner/repo/issues", r.URL.Path)

		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if call == 1 {
			assert.Equal(t, []any{"missing-label"}, body["labels"])
			w.WriteHeader(http.StatusUnprocessableEntity)
			json.NewEncoder(w).Encode(map[string]any{
				"message": "Validation Failed",
				"errors":  []map[string]any{{"field": "labels", "code": "invalid"}},
			})
			return
		}

		_, hasLabels := body["labels"]
		assert.False(t, hasLabels)
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{
			"number":   78,
			"title":    "Follow-up",
			"body":     "Body",
			"html_url": "https://github.com/owner/repo/issues/78",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	issue, err := client.CreateIssue(context.Background(), "owner", "repo", "Follow-up", "Body", "missing-label")
	require.NoError(t, err)
	assert.Equal(t, 78, issue.Number)
	assert.Equal(t, 2, call)
}

func TestCreateIssueDoesNotRetryNonLabelValidationErrors(t *testing.T) {
	call := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call++
		w.WriteHeader(http.StatusUnprocessableEntity)
		json.NewEncoder(w).Encode(map[string]any{
			"message": "Validation Failed",
			"errors":  []map[string]any{{"field": "title", "code": "missing"}},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.CreateIssue(context.Background(), "owner", "repo", "Follow-up", "Body", "type/chore")
	require.Error(t, err)
	assert.Equal(t, 1, call)
	var apiErr *APIError
	require.True(t, errors.As(err, &apiErr))
	assert.Equal(t, http.StatusUnprocessableEntity, apiErr.StatusCode)
	require.Len(t, apiErr.Errors, 1)
	assert.Equal(t, "title", apiErr.Errors[0].Field)
}

func TestCreateIssueReturnsNonLabelErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]any{"message": "Resource not accessible by integration"})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.CreateIssue(context.Background(), "owner", "repo", "Follow-up", "Body", "type/chore")
	require.Error(t, err)
	var apiErr *APIError
	require.True(t, errors.As(err, &apiErr))
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
	assert.True(t, forge.IsForbidden(err), "a non-rate-limit 403 on create is a permission refusal")
}

func TestCreateIssueNotFoundIsNotForbidden(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.CreateIssue(context.Background(), "owner", "repo", "Follow-up", "Body")
	require.Error(t, err)
	assert.True(t, forge.IsNotFound(err))
	assert.False(t, forge.IsForbidden(err))
}

func TestCreateIssueForbiddenAfterLabelRetry(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusUnprocessableEntity)
			json.NewEncoder(w).Encode(map[string]any{
				"message": "Validation Failed",
				"errors":  []map[string]any{{"resource": "Issue", "field": "labels", "code": "invalid"}},
			})
			return
		}
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]any{"message": "Resource not accessible by integration"})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.CreateIssue(context.Background(), "owner", "repo", "Follow-up", "Body", "type/chore")
	require.Error(t, err)
	assert.Equal(t, 2, calls)
	assert.True(t, forge.IsForbidden(err))
}

func TestListOpenIssuesSkipsPullRequests(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/repos/owner/repo/issues", r.URL.Path)
		assert.Equal(t, "open", r.URL.Query().Get("state"))
		assert.Equal(t, "100", r.URL.Query().Get("per_page"))
		assert.Equal(t, "1", r.URL.Query().Get("page"))

		json.NewEncoder(w).Encode([]map[string]any{
			{
				"number":   1,
				"title":    "Issue",
				"body":     "Issue body",
				"html_url": "https://github.com/owner/repo/issues/1",
				"labels":   []map[string]any{{"name": "type/chore"}},
			},
			{
				"number":       2,
				"title":        "PR",
				"body":         "PR body",
				"html_url":     "https://github.com/owner/repo/pull/2",
				"pull_request": map[string]any{"url": "https://api.github.com/repos/owner/repo/pulls/2"},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	issues, err := client.ListOpenIssues(context.Background(), "owner", "repo")
	require.NoError(t, err)
	require.Len(t, issues, 1)
	assert.Equal(t, 1, issues[0].Number)
	assert.Equal(t, "Issue body", issues[0].Body)
	assert.Equal(t, []string{"type/chore"}, issues[0].Labels)
}

func TestListOpenIssuesFiltersByLabels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/repos/owner/repo/issues", r.URL.Path)
		assert.Equal(t, "open", r.URL.Query().Get("state"))
		assert.Equal(t, "type/chore", r.URL.Query().Get("labels"))

		json.NewEncoder(w).Encode([]map[string]any{
			{
				"number":   1,
				"title":    "Issue",
				"body":     "Issue body",
				"html_url": "https://github.com/owner/repo/issues/1",
				"labels":   []map[string]any{{"name": "type/chore"}},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	issues, err := client.ListOpenIssues(context.Background(), "owner", "repo", "type/chore")
	require.NoError(t, err)
	require.Len(t, issues, 1)
	assert.Equal(t, []string{"type/chore"}, issues[0].Labels)
}

func TestListOpenIssuesPaginatesUntilShortPage(t *testing.T) {
	call := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call++
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/repos/owner/repo/issues", r.URL.Path)
		assert.Equal(t, "open", r.URL.Query().Get("state"))
		assert.Equal(t, "100", r.URL.Query().Get("per_page"))
		assert.Equal(t, strconv.Itoa(call), r.URL.Query().Get("page"))

		items := make([]map[string]any, 0, 100)
		limit := 100
		if call == 2 {
			limit = 1
		}
		for i := 0; i < limit; i++ {
			number := ((call - 1) * 100) + i + 1
			items = append(items, map[string]any{
				"number":   number,
				"title":    "Issue",
				"body":     "Issue body",
				"html_url": "https://github.com/owner/repo/issues/1",
			})
		}
		json.NewEncoder(w).Encode(items)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	issues, err := client.ListOpenIssues(context.Background(), "owner", "repo")
	require.NoError(t, err)
	require.Len(t, issues, 101)
	assert.Equal(t, 2, call)
	assert.Equal(t, 101, issues[100].Number)
}

func TestCreateIssueComment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "/repos/owner/repo/issues/42/comments", r.URL.Path)

		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		assert.Equal(t, "Great work!", body["body"])

		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{
			"id":         123,
			"body":       "Great work!",
			"user":       map[string]any{"login": "bot"},
			"created_at": "2026-01-01T00:00:00Z",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	comment, err := client.CreateIssueComment(context.Background(), "owner", "repo", 42, "Great work!")
	require.NoError(t, err)
	assert.Equal(t, 123, comment.ID)
	assert.Equal(t, "Great work!", comment.Body)
	assert.Equal(t, "bot", comment.Author)
}

func TestUpdateIssueComment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "PATCH", r.Method)
		assert.Equal(t, "/repos/owner/repo/issues/comments/456", r.URL.Path)

		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		assert.Equal(t, "Updated body", body["body"])

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{
			"id":   456,
			"body": "Updated body",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.UpdateIssueComment(context.Background(), "owner", "repo", 456, "Updated body")
	require.NoError(t, err)
}

func TestListIssueComments_SinglePage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/repos/owner/repo/issues/10/comments", r.URL.Path)
		assert.Equal(t, "100", r.URL.Query().Get("per_page"))
		assert.Equal(t, "1", r.URL.Query().Get("page"))

		json.NewEncoder(w).Encode([]map[string]any{
			{"id": 1, "body": "first", "user": map[string]any{"login": "alice"}, "created_at": "2026-01-01T00:00:00Z", "performed_via_github_app": map[string]any{"client_id": "app-client"}},
			{"id": 2, "body": "second", "user": map[string]any{"login": "bob"}, "created_at": "2026-01-02T00:00:00Z"},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	comments, err := client.ListIssueComments(context.Background(), "owner", "repo", 10)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	assert.Equal(t, 1, comments[0].ID)
	assert.Equal(t, "first", comments[0].Body)
	assert.Equal(t, "alice", comments[0].Author)
	assert.Equal(t, "app-client", comments[0].AppClientID)
	assert.Equal(t, 2, comments[1].ID)
	assert.Equal(t, "second", comments[1].Body)
	assert.Equal(t, "bob", comments[1].Author)
	assert.Empty(t, comments[1].AppClientID)
}

func TestListIssueComments_Pagination(t *testing.T) {
	page := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page++
		assert.Equal(t, "GET", r.Method)

		switch page {
		case 1:
			assert.Equal(t, "1", r.URL.Query().Get("page"))
			// Return exactly 100 comments to trigger pagination.
			comments := make([]map[string]any, 100)
			for i := range comments {
				comments[i] = map[string]any{
					"id":         i + 1,
					"body":       "comment",
					"user":       map[string]any{"login": "bot"},
					"created_at": "2026-01-01T00:00:00Z",
				}
			}
			json.NewEncoder(w).Encode(comments)
		case 2:
			assert.Equal(t, "2", r.URL.Query().Get("page"))
			// Return fewer than 100 — pagination stops.
			json.NewEncoder(w).Encode([]map[string]any{
				{"id": 101, "body": "last", "user": map[string]any{"login": "bot"}, "created_at": "2026-01-02T00:00:00Z"},
			})
		default:
			t.Fatalf("unexpected page %d requested", page)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	comments, err := client.ListIssueComments(context.Background(), "owner", "repo", 5)
	require.NoError(t, err)
	assert.Len(t, comments, 101)
	assert.Equal(t, 2, page, "should have fetched exactly 2 pages")
	assert.Equal(t, 101, comments[100].ID)
	assert.Equal(t, "last", comments[100].Body)
}

func TestListIssueComments_PaginationLimitFailsOpen(t *testing.T) {
	page := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page++
		assert.LessOrEqual(t, page, 100)
		comments := make([]map[string]any, 100)
		for i := range comments {
			comments[i] = map[string]any{
				"id":         i + 1,
				"body":       "comment",
				"user":       map[string]any{"login": "bot"},
				"created_at": "2026-01-01T00:00:00Z",
			}
		}
		json.NewEncoder(w).Encode(comments)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	comments, err := client.ListIssueComments(context.Background(), "owner", "repo", 5)
	assert.Error(t, err)
	assert.Nil(t, comments)
	assert.ErrorIs(t, err, forge.ErrPaginationLimit)
	assert.Equal(t, 100, page)
}

func TestListIssueComments_APIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	comments, err := client.ListIssueComments(context.Background(), "owner", "repo", 999)
	assert.Error(t, err)
	assert.Nil(t, comments)
	assert.Contains(t, err.Error(), "list issue comments page 1")
}

func TestMinimizeComment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "/graphql", r.URL.Path)

		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		assert.Contains(t, body["query"], "minimizeComment")

		vars := body["variables"].(map[string]any)
		assert.Equal(t, "IC_kwDOTest", vars["id"])
		assert.Equal(t, "OUTDATED", vars["reason"])

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"minimizeComment": map[string]any{
					"minimizedComment": map[string]any{
						"isMinimized": true,
					},
				},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.MinimizeComment(context.Background(), "IC_kwDOTest", "OUTDATED")
	require.NoError(t, err)
}

func TestMinimizeComment_GraphQLError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{
			"errors": []map[string]any{
				{"message": "Could not resolve to a node with the global id of 'IC_kwDOTest'"},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.MinimizeComment(context.Background(), "IC_kwDOTest", "OUTDATED")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "minimize comment IC_kwDOTest")
	assert.Contains(t, err.Error(), "Could not resolve to a node")
}

// minimizedStatesPage builds one GraphQL page of comment minimized states
// under repository.issueOrPullRequest.comments.
func minimizedStatesPage(nodes []map[string]any, hasNext bool, endCursor string) map[string]any {
	return map[string]any{
		"data": map[string]any{
			"repository": map[string]any{
				"issueOrPullRequest": map[string]any{
					"comments": map[string]any{
						"nodes":    nodes,
						"pageInfo": map[string]any{"hasNextPage": hasNext, "endCursor": endCursor},
					},
				},
			},
		},
	}
}

func TestListCommentMinimizedStates_Paginates(t *testing.T) {
	var cursors []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "/graphql", r.URL.Path)

		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		query := body["query"].(string)
		assert.Contains(t, query, "issueOrPullRequest(number: $number)")
		assert.Contains(t, query, "comments(first: 100, after: $cursor)")
		assert.NotContains(t, query, "node(id:", "the emulator's node() does not resolve comments")
		vars := body["variables"].(map[string]any)
		assert.Equal(t, "o", vars["owner"])
		assert.Equal(t, "r", vars["name"])
		assert.EqualValues(t, 7, vars["number"])
		cursors = append(cursors, vars["cursor"])

		if vars["cursor"] == nil {
			_ = json.NewEncoder(w).Encode(minimizedStatesPage([]map[string]any{
				{"id": "IC_1", "isMinimized": true},
				{"id": "IC_2", "isMinimized": false},
			}, true, "c2"))
			return
		}
		_ = json.NewEncoder(w).Encode(minimizedStatesPage([]map[string]any{
			{"id": "IC_3", "isMinimized": true},
		}, false, "c3"))
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	got, err := client.ListCommentMinimizedStates(context.Background(), "o", "r", 7)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"IC_1": true, "IC_2": false, "IC_3": true}, got)
	assert.Equal(t, []any{nil, "c2"}, cursors, "the second page starts after the first page's end cursor")
}

func TestListCommentMinimizedStates_NoComments(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(minimizedStatesPage([]map[string]any{}, false, ""))
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	got, err := client.ListCommentMinimizedStates(context.Background(), "o", "r", 7)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestListCommentMinimizedStates_MissingCursor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(minimizedStatesPage([]map[string]any{}, true, ""))
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListCommentMinimizedStates(context.Background(), "o", "r", 7)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing pagination cursor")
}

func TestListCommentMinimizedStates_NotFound(t *testing.T) {
	for name, data := range map[string]map[string]any{
		"missing issue or pull request": {"repository": map[string]any{"issueOrPullRequest": nil}},
		"missing repository":            {"repository": nil},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			}))
			defer srv.Close()

			client := newTestClient(t, srv)
			_, err := client.ListCommentMinimizedStates(context.Background(), "o", "r", 7)
			assert.ErrorIs(t, err, forge.ErrNotFound)
		})
	}
}

func TestListCommentMinimizedStates_GraphQLError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"errors": []map[string]any{{"message": "Something went wrong"}},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListCommentMinimizedStates(context.Background(), "o", "r", 7)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read minimized comment states on #7")
	assert.Contains(t, err.Error(), "Something went wrong")
}

func TestListCommentMinimizedStates_HTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListCommentMinimizedStates(context.Background(), "o", "r", 7)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read minimized comment states on #7")
}

func TestListCommentMinimizedStates_PaginationLimit(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		_ = json.NewEncoder(w).Encode(minimizedStatesPage([]map[string]any{
			{"id": fmt.Sprintf("IC_%d", requests), "isMinimized": false},
		}, true, fmt.Sprintf("c%d", requests)))
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListCommentMinimizedStates(context.Background(), "o", "r", 7)
	assert.ErrorIs(t, err, forge.ErrPaginationLimit)
	assert.Equal(t, 100, requests)
}

func TestMinimizeComment_InvalidReason(t *testing.T) {
	client := New("test-token")
	err := client.MinimizeComment(context.Background(), "IC_kwDOTest", "INVALID")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid reason")
}

func TestCreatePullRequestReview(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "/repos/owner/repo/pulls/7/reviews", r.URL.Path)

		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		assert.Equal(t, "APPROVE", body["event"])
		assert.Equal(t, "Looks good!", body["body"])
		assert.Equal(t, "abc123", body["commit_id"])

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{"id": 999})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.CreatePullRequestReview(context.Background(), "owner", "repo", 7, "APPROVE", "Looks good!", "abc123", nil)
	require.NoError(t, err)
}

func TestCreatePullRequestReview_NoCommitSHA(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		assert.Equal(t, "APPROVE", body["event"])
		_, hasCommitID := body["commit_id"]
		assert.False(t, hasCommitID, "commit_id should not be present when empty")

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{"id": 999})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.CreatePullRequestReview(context.Background(), "owner", "repo", 7, "APPROVE", "Looks good!", "", nil)
	require.NoError(t, err)
}

func TestCreatePullRequestReview_WithInlineComments(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "/repos/owner/repo/pulls/7/reviews", r.URL.Path)

		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		assert.Equal(t, "REQUEST_CHANGES", body["event"])
		assert.Equal(t, "abc123", body["commit_id"])

		comments, ok := body["comments"].([]any)
		require.True(t, ok, "comments should be an array")
		require.Len(t, comments, 1)

		c := comments[0].(map[string]any)
		assert.Equal(t, "internal/service.go", c["path"])
		assert.Equal(t, float64(42), c["line"])
		assert.Contains(t, c["body"], "missing-test")

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{"id": 999})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	comments := []forge.ReviewComment{
		{Path: "internal/service.go", Line: 42, Body: "**[high]** missing-test\n\nAdd test coverage."},
	}
	err := client.CreatePullRequestReview(context.Background(), "owner", "repo", 7, "REQUEST_CHANGES", "Review", "abc123", comments)
	require.NoError(t, err)
}

func TestListPullRequestFileDiffs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		switch r.URL.Path {
		case "/repos/owner/repo/pulls/5/files":
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode([]map[string]any{
				{
					"filename": "main.go",
					"patch":    "@@ -10,5 +10,7 @@ func main() {\n context\n+added line",
				},
				{
					"filename": "binary.png",
				},
			})
		case "/repos/owner/repo/pulls/5":
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]any{
				"base": map[string]string{"sha": "base"},
				"head": map[string]string{"sha": "head"},
			})
		case "/repos/owner/repo/compare/base...head":
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]any{
				"merge_base_commit": map[string]string{"sha": "merge-base"},
			})
		case "/repos/owner/repo/git/trees/merge-base", "/repos/owner/repo/git/trees/head":
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]any{
				"truncated": false,
				"tree": []map[string]string{
					{"path": "main.go", "mode": "100644", "type": "blob"},
					{"path": "binary.png", "mode": "100644", "type": "blob"},
				},
			})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	files, err := client.ListPullRequestFileDiffs(context.Background(), "owner", "repo", 5)
	require.NoError(t, err)
	require.Len(t, files, 2)
	assert.Equal(t, "main.go", files[0].Path)
	assert.Contains(t, files[0].Patch, "@@ -10,5 +10,7 @@")
	assert.Equal(t, "binary.png", files[1].Path)
	assert.Empty(t, files[1].Patch)
}

func TestListPullRequestFileDiffs_ReturnsAvailableFilesWithTruncationError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/repos/owner/repo/pulls/5/files", r.URL.Path)
		files := make([]map[string]any, 100)
		for i := range files {
			files[i] = map[string]any{
				"filename": "file-" + strconv.Itoa(i),
				"patch":    "@@ -1 +1 @@\n-old\n+new",
			}
		}
		json.NewEncoder(w).Encode(files)
	}))
	defer srv.Close()

	files, err := newTestClient(t, srv).ListPullRequestFileDiffs(context.Background(), "owner", "repo", 5)
	require.ErrorIs(t, err, forge.ErrDiffListingTruncated)
	assert.Len(t, files, 3000)
}

func TestListPullRequestCommits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/repos/owner/repo/pulls/5/commits", r.URL.Path)

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode([]map[string]any{
			{"sha": "first"},
			{"sha": "second"},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	shas, err := client.ListPullRequestCommits(context.Background(), "owner", "repo", 5)
	require.NoError(t, err)
	assert.Equal(t, []string{"first", "second"}, shas, "must keep GitHub's oldest-first order")
}

func TestListPullRequestCommits_PaginatesAndErrors(t *testing.T) {
	t.Run("paginates full pages", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			page := r.URL.Query().Get("page")
			n := 100
			if page == "2" {
				n = 1
			}
			out := make([]map[string]any, 0, n)
			for i := 0; i < n; i++ {
				out = append(out, map[string]any{"sha": "p" + page + "-" + strconv.Itoa(i)})
			}
			json.NewEncoder(w).Encode(out)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		shas, err := client.ListPullRequestCommits(context.Background(), "owner", "repo", 5)
		require.NoError(t, err)
		require.Len(t, shas, 101)
		assert.Equal(t, "p2-0", shas[100])
	})

	t.Run("request error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		_, err := client.ListPullRequestCommits(context.Background(), "owner", "repo", 5)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "list pull request commits page 1")
	})

	t.Run("decode error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte("not json"))
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		_, err := client.ListPullRequestCommits(context.Background(), "owner", "repo", 5)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "decoding pull request commits page 1")
	})
}

func TestListPullRequestReviews(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/repos/owner/repo/pulls/3/reviews", r.URL.Path)
		assert.Equal(t, "100", r.URL.Query().Get("per_page"))

		json.NewEncoder(w).Encode([]map[string]any{
			{
				"id":           10,
				"node_id":      "PRR_abc",
				"user":         map[string]any{"login": "reviewer"},
				"state":        "APPROVED",
				"body":         "LGTM",
				"submitted_at": "2026-01-01T00:00:00Z",
				"commit_id":    "deadbeef",
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	reviews, err := client.ListPullRequestReviews(context.Background(), "owner", "repo", 3)
	require.NoError(t, err)
	require.Len(t, reviews, 1)
	assert.Equal(t, 10, reviews[0].ID)
	assert.Equal(t, "PRR_abc", reviews[0].NodeID)
	assert.Equal(t, "reviewer", reviews[0].User)
	assert.Equal(t, "APPROVED", reviews[0].State)
	assert.Equal(t, "LGTM", reviews[0].Body)
	assert.Equal(t, "deadbeef", reviews[0].CommitID)
}

func TestListPullRequestReviews_PaginationLimitFailsOpen(t *testing.T) {
	page := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page++
		assert.LessOrEqual(t, page, 100)
		reviews := make([]map[string]any, 100)
		for i := range reviews {
			reviews[i] = map[string]any{
				"id":           i + 1,
				"user":         map[string]any{"login": "bot"},
				"state":        "APPROVED",
				"submitted_at": "2026-01-01T00:00:00Z",
				"commit_id":    "head",
			}
		}
		json.NewEncoder(w).Encode(reviews)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	reviews, err := client.ListPullRequestReviews(context.Background(), "owner", "repo", 3)
	assert.Error(t, err)
	assert.Nil(t, reviews)
	assert.ErrorIs(t, err, forge.ErrPaginationLimit)
	assert.Equal(t, 100, page)
}

func TestAddIssueReaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "/repos/owner/repo/issues/42/reactions", r.URL.Path)

		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		assert.Equal(t, "eyes", body["content"])

		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"id": 789})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	id, err := client.AddIssueReaction(context.Background(), "owner", "repo", 42, "eyes")
	require.NoError(t, err)
	assert.Equal(t, int64(789), id)
}

func TestAddIssueReaction_InvalidContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("request should not be sent for invalid content")
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.AddIssueReaction(context.Background(), "owner", "repo", 42, "bogus")
	assert.Error(t, err)
}

func TestDeleteIssueReaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "DELETE", r.Method)
		assert.Equal(t, "/repos/owner/repo/issues/42/reactions/789", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.DeleteIssueReaction(context.Background(), "owner", "repo", 42, 789)
	require.NoError(t, err)
}

func TestAddIssueCommentReaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "/repos/owner/repo/issues/comments/555/reactions", r.URL.Path)

		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		assert.Equal(t, "eyes", body["content"])

		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"id": 789})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	id, err := client.AddIssueCommentReaction(context.Background(), "owner", "repo", 555, "eyes")
	require.NoError(t, err)
	assert.Equal(t, int64(789), id)
}

func TestAddIssueCommentReaction_InvalidContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("request should not be sent for invalid content")
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.AddIssueCommentReaction(context.Background(), "owner", "repo", 555, "bogus")
	assert.Error(t, err)
}

func TestDeleteIssueCommentReaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "DELETE", r.Method)
		assert.Equal(t, "/repos/owner/repo/issues/comments/555/reactions/789", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.DeleteIssueCommentReaction(context.Background(), "owner", "repo", 555, 789)
	require.NoError(t, err)
}
