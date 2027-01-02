package github

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// noWaitAfter returns a channel that is immediately ready, eliminating
// real sleeps in retry loops during tests.
func noWaitAfter(time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	ch <- time.Time{}
	return ch
}

// newTestClient creates a LiveClient pointed at the given httptest server
// with retry delays disabled for fast tests.
func newTestClient(t *testing.T, srv *httptest.Server) *LiveClient {
	t.Helper()
	return New("test-token").WithBaseURL(srv.URL).WithAfterFunc(noWaitAfter)
}

func TestListOrgRepos(t *testing.T) {
	page := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		assert.Equal(t, "application/vnd.github+json", r.Header.Get("Accept"))
		assert.Equal(t, "2022-11-28", r.Header.Get("X-GitHub-Api-Version"))

		page++
		if page == 1 {
			// First page: 4 repos (one archived, one fork, one private)
			json.NewEncoder(w).Encode([]map[string]any{
				{"name": "repo1", "full_name": "org/repo1", "default_branch": "main", "private": false, "archived": false, "fork": false},
				{"name": "archived-repo", "full_name": "org/archived-repo", "default_branch": "main", "private": false, "archived": true, "fork": false},
				{"name": "forked-repo", "full_name": "org/forked-repo", "default_branch": "main", "private": false, "archived": false, "fork": true},
				{"name": "private-repo", "full_name": "org/private-repo", "default_branch": "main", "private": true, "archived": false, "fork": false},
			})
		} else {
			// Second page: empty → stops pagination
			json.NewEncoder(w).Encode([]map[string]any{})
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	repos, err := client.ListOrgRepos(context.Background(), "org", false)
	require.NoError(t, err)
	require.Len(t, repos, 1)
	assert.Equal(t, "repo1", repos[0].Name)
	assert.Equal(t, "org/repo1", repos[0].FullName)
	assert.Equal(t, "main", repos[0].DefaultBranch)
}

func TestListOrgRepos_IncludePrivate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]map[string]any{
			{"name": "public-repo", "full_name": "org/public-repo", "default_branch": "main", "private": false, "archived": false, "fork": false},
			{"name": "private-repo", "full_name": "org/private-repo", "default_branch": "main", "private": true, "archived": false, "fork": false},
			{"name": "archived-repo", "full_name": "org/archived-repo", "default_branch": "main", "private": false, "archived": true, "fork": false},
			{"name": "forked-repo", "full_name": "org/forked-repo", "default_branch": "main", "private": false, "archived": false, "fork": true},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)

	// includePrivate=false excludes private repos.
	repos, err := client.ListOrgRepos(context.Background(), "org", false)
	require.NoError(t, err)
	require.Len(t, repos, 1)
	assert.Equal(t, "public-repo", repos[0].Name)

	// includePrivate=true includes private repos but still excludes archived/fork.
	repos, err = client.ListOrgRepos(context.Background(), "org", true)
	require.NoError(t, err)
	require.Len(t, repos, 2)
	assert.Equal(t, "public-repo", repos[0].Name)
	assert.Equal(t, "private-repo", repos[1].Name)
	assert.True(t, repos[1].Private)
}

func TestCreateRepo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "/orgs/myorg/repos", r.URL.Path)

		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		assert.Equal(t, "new-repo", body["name"])
		assert.Equal(t, "A repo", body["description"])
		assert.Equal(t, true, body["private"])
		assert.Equal(t, true, body["auto_init"])

		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{
			"id":             int64(4242),
			"name":           "new-repo",
			"full_name":      "myorg/new-repo",
			"description":    "A repo",
			"default_branch": "main",
			"private":        true,
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	repo, err := client.CreateRepo(context.Background(), "myorg", "new-repo", "A repo", true)
	require.NoError(t, err)
	assert.Equal(t, int64(4242), repo.ID)
	assert.Equal(t, "A repo", repo.Description)
	assert.Equal(t, "new-repo", repo.Name)
	assert.Equal(t, "myorg/new-repo", repo.FullName)
	assert.True(t, repo.Private)
}

func TestGetRepo_ReportsIDAndDescription(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/repos/myorg/slot", r.URL.Path)
		json.NewEncoder(w).Encode(map[string]any{
			"id":          int64(99),
			"name":        "slot",
			"full_name":   "myorg/slot",
			"description": "lease marker",
			"fork":        true,
			"parent":      map[string]string{"full_name": "upstream/slot"},
		})
	}))
	defer srv.Close()

	repo, err := newTestClient(t, srv).GetRepo(context.Background(), "myorg", "slot")
	require.NoError(t, err)
	assert.Equal(t, int64(99), repo.ID)
	assert.True(t, repo.Fork)
	assert.Equal(t, "upstream/slot", repo.ParentFullName)
	assert.Equal(t, "lease marker", repo.Description)
	assert.True(t, repo.CreatedAt.IsZero(), "created_at absent from the response")
}

func TestGetRepo_NonFork(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/repos/myorg/slot", r.URL.Path)
		fmt.Fprint(w, `{"full_name":"myorg/slot","fork":false}`)
	}))
	t.Cleanup(srv.Close)

	repo, err := newTestClient(t, srv).GetRepo(context.Background(), "myorg", "slot")
	require.NoError(t, err)
	assert.False(t, repo.Fork)
	assert.Empty(t, repo.ParentFullName)
}

func TestGetRepo_Visibility(t *testing.T) {
	for _, tc := range []struct {
		name       string
		visibility any
		private    bool
		want       string
	}{
		{"private", "private", true, "private"},
		{"internal", "internal", true, "internal"},
		{"public", "public", false, "public"},
		{"not reported", nil, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/repos/myorg/slot", r.URL.Path)
				json.NewEncoder(w).Encode(map[string]any{
					"id":         int64(99),
					"name":       "slot",
					"full_name":  "myorg/slot",
					"private":    tc.private,
					"visibility": tc.visibility,
				})
			}))
			defer srv.Close()

			repo, err := newTestClient(t, srv).GetRepo(context.Background(), "myorg", "slot")
			require.NoError(t, err)
			assert.Equal(t, tc.want, repo.Visibility)
			assert.Equal(t, tc.private, repo.Private)
		})
	}
}

func TestRepoCreatedAt(t *testing.T) {
	created := time.Date(2026, 10, 20, 11, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
		}
		json.NewEncoder(w).Encode(map[string]any{
			"id":         int64(7),
			"name":       "e2e-lock",
			"full_name":  "myorg/e2e-lock",
			"created_at": created.Format(time.RFC3339),
		})
	}))
	defer srv.Close()
	client := newTestClient(t, srv)

	repo, err := client.GetRepo(context.Background(), "myorg", "e2e-lock")
	require.NoError(t, err)
	assert.True(t, created.Equal(repo.CreatedAt), "GetRepo CreatedAt = %v", repo.CreatedAt)

	repo, err = client.CreateRepo(context.Background(), "myorg", "e2e-lock", "lock", false)
	require.NoError(t, err)
	assert.True(t, created.Equal(repo.CreatedAt), "CreateRepo CreatedAt = %v", repo.CreatedAt)
}

// contentsServer is a minimal Contents API for one file that enforces the
// "sha" precondition the way GitHub does.
type contentsServer struct {
	t       *testing.T
	mu      sync.Mutex
	content []byte
	exists  bool
	puts    int
	// failPut makes the next PUT answer with this status.
	failPut int
}

func (s *contentsServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	assert.Equal(s.t, "/repos/o/r/contents/state/holders.json", r.URL.Path)
	switch r.Method {
	case http.MethodGet:
		if !s.exists {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"content": base64.StdEncoding.EncodeToString(s.content),
			"sha":     forge.GitBlobSHA(s.content),
		})
	case http.MethodPut:
		s.puts++
		if s.failPut != 0 {
			w.WriteHeader(s.failPut)
			s.failPut = 0
			return
		}
		var body struct {
			Content string `json:"content"`
			SHA     string `json:"sha"`
		}
		require.NoError(s.t, json.NewDecoder(r.Body).Decode(&body))
		switch {
		case s.exists && body.SHA == "":
			w.WriteHeader(http.StatusUnprocessableEntity)
			json.NewEncoder(w).Encode(map[string]any{"message": "Invalid request.\n\n\"sha\" wasn't supplied."})
			return
		case s.exists && body.SHA != forge.GitBlobSHA(s.content):
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]any{"message": "state/holders.json does not match " + body.SHA})
			return
		}
		data, err := base64.StdEncoding.DecodeString(body.Content)
		require.NoError(s.t, err)
		status := http.StatusOK
		if !s.exists {
			status = http.StatusCreated
		}
		s.content, s.exists = data, true
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]any{})
	default:
		s.t.Errorf("unexpected %s", r.Method)
	}
}

func (s *contentsServer) state() ([]byte, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.content, s.puts
}

func TestUpdateFileIfMatch(t *testing.T) {
	ctx := context.Background()
	cs := &contentsServer{t: t}
	srv := httptest.NewServer(cs)
	defer srv.Close()
	client := newTestClient(t, srv)
	const path = "state/holders.json"

	// Create only if absent.
	require.NoError(t, client.UpdateFileIfMatch(ctx, "o", "r", path, "create", []byte("v1"), ""))
	err := client.UpdateFileIfMatch(ctx, "o", "r", path, "create again", []byte("other"), "")
	require.True(t, forge.IsConflict(err), "create over an existing file: %v", err)

	// Update at the SHA of the content just read.
	read, err := client.GetFileContent(ctx, "o", "r", path)
	require.NoError(t, err)
	staleSHA := forge.GitBlobSHA(read)
	require.NoError(t, client.UpdateFileIfMatch(ctx, "o", "r", path, "update", []byte("v2"), staleSHA))

	// A stale SHA is a conflict, sent exactly once, and leaves the file.
	_, putsBefore := cs.state()
	err = client.UpdateFileIfMatch(ctx, "o", "r", path, "stale", []byte("v3"), staleSHA)
	require.True(t, forge.IsConflict(err), "stale SHA: %v", err)
	content, puts := cs.state()
	assert.Equal(t, putsBefore+1, puts, "a conflicting write must not be retried")
	assert.Equal(t, "v2", string(content))

	// A server error is not a conflict and is not replayed either.
	cs.mu.Lock()
	cs.failPut = http.StatusBadGateway
	cs.mu.Unlock()
	err = client.UpdateFileIfMatch(ctx, "o", "r", path, "ambiguous", []byte("v4"), forge.GitBlobSHA([]byte("v2")))
	require.Error(t, err)
	assert.False(t, forge.IsConflict(err))
	content, after := cs.state()
	assert.Equal(t, puts+1, after, "an ambiguous failure must not be replayed")
	assert.Equal(t, "v2", string(content))
}

func TestIsFileConflict(t *testing.T) {
	assert.True(t, isFileConflict(&APIError{StatusCode: http.StatusConflict}))
	assert.True(t, isFileConflict(&APIError{StatusCode: http.StatusUnprocessableEntity, Message: `"sha" wasn't supplied.`}))
	assert.False(t, isFileConflict(&APIError{StatusCode: http.StatusUnprocessableEntity, Message: "Validation Failed"}))
	assert.False(t, isFileConflict(&APIError{StatusCode: http.StatusNotFound}))
}

func TestDeleteRepo(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "DELETE", r.Method)
		assert.Equal(t, "/repos/owner/repo", r.URL.Path)
		called = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.DeleteRepo(context.Background(), "owner", "repo")
	require.NoError(t, err)
	assert.True(t, called)
}

func TestDeleteRef(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		called := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "DELETE", r.Method)
			assert.Equal(t, "/repos/owner/repo/git/refs/heads/my-branch", r.URL.Path)
			called = true
			w.WriteHeader(http.StatusNoContent)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		err := client.DeleteRef(context.Background(), "owner", "repo", "heads/my-branch")
		require.NoError(t, err)
		assert.True(t, called)
	})

	t.Run("not found", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		err := client.DeleteRef(context.Background(), "owner", "repo", "heads/gone")
		require.Error(t, err)
		assert.True(t, forge.IsNotFound(err))
	})

	t.Run("reference does not exist (422)", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"Reference does not exist"}`))
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		err := client.DeleteRef(context.Background(), "owner", "repo", "heads/gone")
		require.Error(t, err)
		assert.True(t, forge.IsNotFound(err))
		var apiErr *APIError
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, http.StatusUnprocessableEntity, apiErr.StatusCode)
	})

	t.Run("422 unrelated message", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"Validation Failed"}`))
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		err := client.DeleteRef(context.Background(), "owner", "repo", "heads/protected")
		require.Error(t, err)
		assert.False(t, forge.IsNotFound(err))
	})
}

func TestDeleteBranch(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		called := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "DELETE", r.Method)
			assert.Equal(t, "/repos/owner/repo/git/refs/heads/fullsend/scaffold-install", r.URL.Path)
			called = true
			w.WriteHeader(http.StatusNoContent)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		err := client.DeleteBranch(context.Background(), "owner", "repo", "fullsend/scaffold-install")
		require.NoError(t, err)
		assert.True(t, called)
	})

	t.Run("not found", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		err := client.DeleteBranch(context.Background(), "owner", "repo", "gone")
		require.Error(t, err)
		assert.True(t, forge.IsNotFound(err))
	})
}

func TestFindExistingFork(t *testing.T) {
	t.Run("returns fork owner when fork exists", func(t *testing.T) {
		callNum := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callNum++
			switch callNum {
			case 1:
				assert.Equal(t, "/user", r.URL.Path)
				json.NewEncoder(w).Encode(map[string]any{"login": "contributor"})
			case 2:
				assert.Equal(t, "/repos/contributor/repo", r.URL.Path)
				json.NewEncoder(w).Encode(map[string]any{
					"fork": true,
					"name": "repo",
					"parent": map[string]any{
						"full_name": "upstream/repo",
					},
				})
			}
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		forkOwner, forkRepo, err := client.FindExistingFork(context.Background(), "upstream", "repo")
		require.NoError(t, err)
		assert.Equal(t, "contributor", forkOwner)
		assert.Equal(t, "repo", forkRepo)
	})

	t.Run("returns fork with renamed repo", func(t *testing.T) {
		callNum := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callNum++
			switch callNum {
			case 1:
				json.NewEncoder(w).Encode(map[string]any{"login": "contributor"})
			case 2:
				json.NewEncoder(w).Encode(map[string]any{
					"fork": true,
					"name": "repo-1",
					"parent": map[string]any{
						"full_name": "upstream/repo",
					},
				})
			}
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		forkOwner, forkRepo, err := client.FindExistingFork(context.Background(), "upstream", "repo")
		require.NoError(t, err)
		assert.Equal(t, "contributor", forkOwner)
		assert.Equal(t, "repo-1", forkRepo)
	})

	t.Run("returns empty when no fork exists", func(t *testing.T) {
		callNum := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callNum++
			switch callNum {
			case 1:
				json.NewEncoder(w).Encode(map[string]any{"login": "contributor"})
			case 2:
				w.WriteHeader(http.StatusNotFound)
				json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
			}
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		forkOwner, forkRepo, err := client.FindExistingFork(context.Background(), "upstream", "repo")
		require.NoError(t, err)
		assert.Empty(t, forkOwner)
		assert.Empty(t, forkRepo)
	})

	t.Run("returns empty when repo is not a fork of target", func(t *testing.T) {
		callNum := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callNum++
			switch callNum {
			case 1:
				json.NewEncoder(w).Encode(map[string]any{"login": "contributor"})
			case 2:
				json.NewEncoder(w).Encode(map[string]any{
					"fork":   false,
					"name":   "repo",
					"parent": nil,
				})
			}
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		forkOwner, forkRepo, err := client.FindExistingFork(context.Background(), "upstream", "repo")
		require.NoError(t, err)
		assert.Empty(t, forkOwner)
		assert.Empty(t, forkRepo)
	})
}

func TestCreateFork(t *testing.T) {
	t.Run("creates fork successfully", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "POST", r.Method)
			assert.Equal(t, "/repos/upstream/repo/forks", r.URL.Path)
			w.WriteHeader(http.StatusAccepted)
			json.NewEncoder(w).Encode(map[string]any{
				"name": "repo",
				"owner": map[string]any{
					"login": "contributor",
				},
			})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		forkOwner, forkRepo, err := client.CreateFork(context.Background(), "upstream", "repo")
		require.NoError(t, err)
		assert.Equal(t, "contributor", forkOwner)
		assert.Equal(t, "repo", forkRepo)
	})

	t.Run("returns renamed fork repo", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusAccepted)
			json.NewEncoder(w).Encode(map[string]any{
				"name": "repo-1",
				"owner": map[string]any{
					"login": "contributor",
				},
			})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		forkOwner, forkRepo, err := client.CreateFork(context.Background(), "upstream", "repo")
		require.NoError(t, err)
		assert.Equal(t, "contributor", forkOwner)
		assert.Equal(t, "repo-1", forkRepo)
	})

	t.Run("returns error on API failure", func(t *testing.T) {
		requests := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests++
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]any{
				"message": "Repository access blocked",
			})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		_, _, err := client.CreateFork(context.Background(), "upstream", "repo")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "create fork")
		assert.Equal(t, 1, requests, "a 403 that is not a rate limit must not be retried")
	})

	t.Run("retries submitted-too-quickly 403", func(t *testing.T) {
		requests := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests++
			assert.Equal(t, "POST", r.Method)
			assert.Equal(t, "/repos/upstream/repo/forks", r.URL.Path)
			if requests == 1 {
				// GitHub's content-creation throttle: no Retry-After
				// header and no "rate limit" wording.
				w.WriteHeader(http.StatusForbidden)
				json.NewEncoder(w).Encode(map[string]any{"message": "was submitted too quickly"})
				return
			}
			w.WriteHeader(http.StatusAccepted)
			json.NewEncoder(w).Encode(map[string]any{
				"name":  "repo",
				"owner": map[string]any{"login": "contributor"},
			})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		forkOwner, forkRepo, err := client.CreateFork(context.Background(), "upstream", "repo")
		require.NoError(t, err)
		assert.Equal(t, "contributor", forkOwner)
		assert.Equal(t, "repo", forkRepo)
		assert.Equal(t, 2, requests)
	})

	t.Run("retries submitted-too-quickly 403 with Retry-After", func(t *testing.T) {
		requests := 0
		var waits []time.Duration
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests++
			if requests == 1 {
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(http.StatusForbidden)
				json.NewEncoder(w).Encode(map[string]any{"message": "was submitted too quickly"})
				return
			}
			w.WriteHeader(http.StatusAccepted)
			json.NewEncoder(w).Encode(map[string]any{
				"name":  "repo",
				"owner": map[string]any{"login": "contributor"},
			})
		}))
		defer srv.Close()

		client := newTestClient(t, srv).WithAfterFunc(func(d time.Duration) <-chan time.Time {
			waits = append(waits, d)
			return noWaitAfter(d)
		})
		_, _, err := client.CreateFork(context.Background(), "upstream", "repo")
		require.NoError(t, err)
		assert.Equal(t, 2, requests)
		assert.Equal(t, []time.Duration{7 * time.Second}, waits, "Retry-After must be honoured")
	})

	t.Run("persistent submitted-too-quickly 403 stops at attempt cap", func(t *testing.T) {
		requests := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests++
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]any{"message": "was submitted too quickly"})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		_, _, err := client.CreateFork(context.Background(), "upstream", "repo")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "create fork")
		assert.True(t, IsRateLimitError(err))
		assert.False(t, forge.IsForbidden(err))
		assert.Equal(t, maxRetries, requests)
	})
}

func TestCreateFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "PUT", r.Method)
		assert.Equal(t, "/repos/owner/repo/contents/README.md", r.URL.Path)

		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		assert.Equal(t, "add readme", body["message"])

		// Verify content is base64-encoded
		decoded, err := base64.StdEncoding.DecodeString(body["content"].(string))
		require.NoError(t, err)
		assert.Equal(t, "hello world", string(decoded))

		// Should not have a branch field (empty branch = default)
		_, hasBranch := body["branch"]
		assert.False(t, hasBranch)

		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.CreateFile(context.Background(), "owner", "repo", "README.md", "add readme", []byte("hello world"))
	require.NoError(t, err)
}

func TestCreateOrUpdateFile_Update(t *testing.T) {
	callNum := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callNum++
		switch callNum {
		case 1:
			// GET existing file
			assert.Equal(t, "GET", r.Method)
			assert.Equal(t, "/repos/owner/repo/contents/existing.txt", r.URL.Path)
			json.NewEncoder(w).Encode(map[string]any{
				"sha": "abc123",
			})
		case 2:
			// PUT with SHA
			assert.Equal(t, "PUT", r.Method)
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			assert.Equal(t, "abc123", body["sha"])
			assert.Equal(t, "update file", body["message"])
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.CreateOrUpdateFile(context.Background(), "owner", "repo", "existing.txt", "update file", []byte("updated"))
	require.NoError(t, err)
}

func TestCreateOrUpdateFile_Create(t *testing.T) {
	callNum := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callNum++
		switch callNum {
		case 1:
			// GET returns 404 → file doesn't exist
			assert.Equal(t, "GET", r.Method)
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
		case 2:
			// PUT without SHA (create)
			assert.Equal(t, "PUT", r.Method)
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			_, hasSHA := body["sha"]
			assert.False(t, hasSHA)
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.CreateOrUpdateFile(context.Background(), "owner", "repo", "new.txt", "add file", []byte("new content"))
	require.NoError(t, err)
}

func TestGetFileContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/repos/owner/repo/contents/config.yaml", r.URL.Path)
		json.NewEncoder(w).Encode(map[string]any{
			"content":  base64.StdEncoding.EncodeToString([]byte("key: value")),
			"encoding": "base64",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	data, err := client.GetFileContent(context.Background(), "owner", "repo", "config.yaml")
	require.NoError(t, err)
	assert.Equal(t, "key: value", string(data))
}

func TestGetFileContent_EscapesPathSegments(t *testing.T) {
	var gotURI string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURI = r.RequestURI
		json.NewEncoder(w).Encode(map[string]any{
			"content":  base64.StdEncoding.EncodeToString([]byte("key: value")),
			"encoding": "base64",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	tests := []struct {
		path string
		want string
	}{
		{".github/workflows/custom#caller.yml", "/repos/owner/repo/contents/.github/workflows/custom%23caller.yml"},
		{".github/workflows/what?.yml", "/repos/owner/repo/contents/.github/workflows/what%3F.yml"},
		{".github/workflows/100%25.yml", "/repos/owner/repo/contents/.github/workflows/100%2525.yml"},
	}
	for _, tt := range tests {
		data, err := client.GetFileContent(context.Background(), "owner", "repo", tt.path)
		require.NoError(t, err, tt.path)
		assert.Equal(t, "key: value", string(data))
		assert.Equal(t, tt.want, gotURI, tt.path)
	}
}

func TestGetRef(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/repos/owner/repo/git/ref/tags/v0", r.URL.Path)
		json.NewEncoder(w).Encode(map[string]any{
			"object": map[string]any{
				"sha":  "abc123def456",
				"type": "commit",
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	sha, err := client.GetRef(context.Background(), "owner", "repo", "tags/v0")
	require.NoError(t, err)
	assert.Equal(t, "abc123def456", sha)
}

func TestGetRef_AnnotatedTag(t *testing.T) {
	callNum := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callNum++
		switch callNum {
		case 1:
			assert.Equal(t, "GET", r.Method)
			assert.Equal(t, "/repos/owner/repo/git/ref/tags/v0", r.URL.Path)
			json.NewEncoder(w).Encode(map[string]any{
				"object": map[string]any{
					"sha":  "tag-object-sha",
					"type": "tag",
				},
			})
		case 2:
			assert.Equal(t, "GET", r.Method)
			assert.Equal(t, "/repos/owner/repo/git/tags/tag-object-sha", r.URL.Path)
			json.NewEncoder(w).Encode(map[string]any{
				"object": map[string]any{
					"sha": "actual-commit-sha",
				},
			})
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	sha, err := client.GetRef(context.Background(), "owner", "repo", "tags/v0")
	require.NoError(t, err)
	assert.Equal(t, "actual-commit-sha", sha)
}

func TestGetRef_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]any{
			"message": "Not Found",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.GetRef(context.Background(), "owner", "repo", "tags/v99")
	require.Error(t, err)
	assert.True(t, forge.IsNotFound(err))
}

func TestGetRef_UnauthenticatedClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		// Unauthenticated client must not send an Authorization header.
		assert.Empty(t, r.Header.Get("Authorization"), "unauthenticated client should not send Authorization header")
		json.NewEncoder(w).Encode(map[string]any{
			"object": map[string]any{
				"sha":  "abc123def456",
				"type": "commit",
			},
		})
	}))
	defer srv.Close()

	client := New("").WithBaseURL(srv.URL)
	sha, err := client.GetRef(context.Background(), "owner", "repo", "tags/v0")
	require.NoError(t, err)
	assert.Equal(t, "abc123def456", sha)
}

func TestGetBranchRef_DelegatesToGetRef(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/repos/owner/repo/git/ref/heads/main", r.URL.Path)
		json.NewEncoder(w).Encode(map[string]any{
			"object": map[string]any{
				"sha":  "branch-sha-456",
				"type": "commit",
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	sha, err := client.GetBranchRef(context.Background(), "owner", "repo", "main")
	require.NoError(t, err)
	assert.Equal(t, "branch-sha-456", sha)
}

// TestGetBranchRef_EscapesBranchName: git allows "#" and "%" in a branch
// name. Unescaped, "#" would end the request path (feature/#123 would be
// looked up as heads/feature/), a "%" would fail to parse as a URL, and a
// "%" before two hex digits would be decoded into another name (rel%41x
// would be looked up as heads/relAx).
func TestGetBranchRef_EscapesBranchName(t *testing.T) {
	for _, branch := range []string{"feature/#123", "fix/100%", "rel%41x"} {
		t.Run(branch, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/repos/owner/repo/git/ref/heads/"+branch, r.URL.Path)
				json.NewEncoder(w).Encode(map[string]any{
					"object": map[string]any{"sha": "branch-sha-789", "type": "commit"},
				})
			}))
			defer srv.Close()

			sha, err := newTestClient(t, srv).GetBranchRef(context.Background(), "owner", "repo", branch)
			require.NoError(t, err)
			assert.Equal(t, "branch-sha-789", sha)
		})
	}
}

func TestCompareCommits(t *testing.T) {
	t.Run("returns status from response", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "GET", r.Method)
			assert.Equal(t, "/repos/owner/repo/compare/abc123...def456", r.URL.Path)
			json.NewEncoder(w).Encode(map[string]any{
				"status": "ahead",
			})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		status, err := client.CompareCommits(context.Background(), "owner", "repo", "abc123", "def456")
		require.NoError(t, err)
		assert.Equal(t, "ahead", status)
	})

	t.Run("returns error on API failure", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintln(w, `{"message":"Not Found"}`)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		_, err := client.CompareCommits(context.Background(), "owner", "repo", "abc", "def")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "compare commits")
	})
}

func TestCreateBranch(t *testing.T) {
	callNum := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callNum++
		switch callNum {
		case 1:
			// GET repo → default_branch
			assert.Equal(t, "GET", r.Method)
			assert.Equal(t, "/repos/owner/repo", r.URL.Path)
			json.NewEncoder(w).Encode(map[string]any{
				"default_branch": "main",
			})
		case 2:
			// GET ref → SHA
			assert.Equal(t, "GET", r.Method)
			assert.Equal(t, "/repos/owner/repo/git/ref/heads/main", r.URL.Path)
			json.NewEncoder(w).Encode(map[string]any{
				"object": map[string]any{
					"sha": "deadbeef1234567890",
				},
			})
		case 3:
			// POST create ref
			assert.Equal(t, "POST", r.Method)
			assert.Equal(t, "/repos/owner/repo/git/refs", r.URL.Path)
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			assert.Equal(t, "refs/heads/feature-branch", body["ref"])
			assert.Equal(t, "deadbeef1234567890", body["sha"])
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.CreateBranch(context.Background(), "owner", "repo", "feature-branch")
	require.NoError(t, err)
}

func TestCreateBranch_Forbidden(t *testing.T) {
	callNum := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callNum++
		switch callNum {
		case 1:
			json.NewEncoder(w).Encode(map[string]any{
				"default_branch": "main",
			})
		case 2:
			json.NewEncoder(w).Encode(map[string]any{
				"object": map[string]any{
					"sha": "deadbeef1234567890",
				},
			})
		case 3:
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]any{
				"message": "Resource not accessible by integration",
			})
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.CreateBranch(context.Background(), "owner", "repo", "feature-branch")
	require.Error(t, err)
	assert.True(t, forge.IsForbidden(err), "CreateBranch 403 should wrap ErrForbidden")
}

func TestCreateBranch_ForbiddenOnPreliminaryReads(t *testing.T) {
	tests := []struct {
		name      string
		failCall  int
		wantPath  string
		message   string
		forbidden bool
	}{
		{name: "repo read", failCall: 1, wantPath: "/repos/owner/repo", message: "Resource not accessible by integration", forbidden: true},
		{name: "ref read", failCall: 2, wantPath: "/repos/owner/repo/git/ref/heads/main", message: "Resource not accessible by integration", forbidden: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			callNum := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				callNum++
				if callNum == tt.failCall {
					assert.Equal(t, tt.wantPath, r.URL.Path)
					w.WriteHeader(http.StatusForbidden)
					json.NewEncoder(w).Encode(map[string]any{"message": tt.message})
					return
				}
				json.NewEncoder(w).Encode(map[string]any{
					"default_branch": "main",
					"object":         map[string]any{"sha": "deadbeef1234567890"},
				})
			}))
			defer srv.Close()

			client := newTestClient(t, srv)
			err := client.CreateBranch(context.Background(), "owner", "repo", "feature-branch")
			require.Error(t, err)
			assert.Equal(t, tt.forbidden, forge.IsForbidden(err))
			var apiErr *APIError
			assert.True(t, errors.As(err, &apiErr), "underlying APIError should be preserved")
		})
	}
}

func TestCreateBranchFromSHA(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "/repos/owner/repo/git/refs", r.URL.Path)
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		assert.Equal(t, "refs/heads/feature-branch", body["ref"])
		assert.Equal(t, "abc123sha", body["sha"])
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.CreateBranchFromSHA(context.Background(), "owner", "repo", "feature-branch", "abc123sha")
	require.NoError(t, err)
}

func TestCreateBranchFromSHA_Forbidden(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]any{
			"message": "Resource not accessible by integration",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.CreateBranchFromSHA(context.Background(), "owner", "repo", "feature-branch", "abc123sha")
	require.Error(t, err)
	assert.True(t, forge.IsForbidden(err), "CreateBranchFromSHA 403 should wrap ErrForbidden")
}

func TestCreateBranchFromSHA_GenericError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		json.NewEncoder(w).Encode(map[string]any{
			"message": "Reference already exists",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.CreateBranchFromSHA(context.Background(), "owner", "repo", "feature-branch", "abc123sha")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "create branch feature-branch from SHA")
	assert.False(t, forge.IsForbidden(err), "non-403 error should not be ErrForbidden")
}

func TestGetPullRequestInfo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/repos/owner/repo/pulls/42", r.URL.Path)
		json.NewEncoder(w).Encode(map[string]any{
			"number":   42,
			"html_url": "https://github.com/owner/repo/pull/42",
			"user":     map[string]any{"login": "alice"},
			"head": map[string]any{
				"ref":  "feature",
				"sha":  "deadbeef",
				"repo": map[string]any{"full_name": "owner/repo"},
			},
			"base": map[string]any{
				"ref":  "main",
				"sha":  "base-sha",
				"repo": map[string]any{"full_name": "owner/repo"},
			},
			"changed_files": 3,
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	info, err := client.GetPullRequestInfo(context.Background(), "owner", "repo", 42)
	require.NoError(t, err)
	assert.Equal(t, 42, info.Number)
	assert.Equal(t, "feature", info.HeadRef)
	assert.False(t, info.IsFork)
	assert.Equal(t, "deadbeef", info.HeadSHA)
	assert.Equal(t, "main", info.BaseRef)
	assert.Equal(t, "base-sha", info.BaseSHA)
	assert.Equal(t, 3, info.ChangedFiles)
}

func TestCreateChangeProposal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "/repos/owner/repo/pulls", r.URL.Path)

		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		assert.Equal(t, "Fix bug", body["title"])
		assert.Equal(t, "This fixes the bug", body["body"])
		assert.Equal(t, "fix-branch", body["head"])
		assert.Equal(t, "main", body["base"])

		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{
			"html_url": "https://github.com/owner/repo/pull/42",
			"title":    "Fix bug",
			"number":   42,
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	cp, err := client.CreateChangeProposal(context.Background(), "owner", "repo", "Fix bug", "This fixes the bug", "fix-branch", "main")
	require.NoError(t, err)
	assert.Equal(t, 42, cp.Number)
	assert.Equal(t, "Fix bug", cp.Title)
	assert.Equal(t, "https://github.com/owner/repo/pull/42", cp.URL)
}

func TestCreateChangeProposal_Forbidden(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]any{
			"message": "Resource not accessible by integration",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.CreateChangeProposal(context.Background(), "owner", "repo", "Fix bug", "body", "fix-branch", "main")
	require.Error(t, err)
	assert.True(t, forge.IsForbidden(err), "CreateChangeProposal 403 should wrap ErrForbidden")
}

func TestCreateCrossRepoChangeProposal_FullWidthID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, jsonID string
		want         int64
	}{
		{"number", "9007199254740993", 9007199254740993},
		{"string", `"9007199254740993"`, 9007199254740993},
		{"max int64", `"9223372036854775807"`, 9223372036854775807},
		{"null unresolved", "null", 0},
		{"missing unresolved", "", 0},
		{"overflow", `"9223372036854775808"`, 0},
		{"negative", "-1", 0},
		{"zero", "0", 0},
		{"fractional", "1.5", 0},
		{"nonnumeric", `"bad"`, 0},
		{"boolean", "true", 0},
		{"object", `{}`, 0},
		{"array", `[]`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			getCalls, calls := 0, 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/"):
					getCalls++
					json.NewEncoder(w).Encode(map[string]string{"node_id": "NODE_repo"})
				case r.Method == http.MethodPost && r.URL.Path == "/graphql":
					calls++
					id := ""
					if tc.jsonID != "" {
						id = `"fullDatabaseId":` + tc.jsonID + ","
					}
					fmt.Fprintf(w, `{"data":{"createPullRequest":{"pullRequest":{%s"number":99,"title":"title","url":"https://github.com/org/repo/pull/99"}}}}`, id)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			cp, err := newTestClient(t, srv).CreateCrossRepoChangeProposal(context.Background(), "org", "repo", "org", "fork", "title", "body", "feature", "main")
			assert.Equal(t, 2, getCalls)
			assert.Equal(t, 1, calls)
			require.NoError(t, err)
			assert.Equal(t, tc.want, cp.ID)
			assert.Equal(t, 99, cp.Number)
			assert.Equal(t, "title", cp.Title)
			assert.Equal(t, "https://github.com/org/repo/pull/99", cp.URL)
		})
	}
}

func TestCreateCrossRepoChangeProposal(t *testing.T) {
	t.Run("same-org fork uses GraphQL", func(t *testing.T) {
		var getRepoCalls []string
		var graphqlCalled bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/"):
				getRepoCalls = append(getRepoCalls, r.URL.Path)
				// Return node_id for the repo.
				repoName := strings.TrimPrefix(r.URL.Path, "/repos/")
				json.NewEncoder(w).Encode(map[string]any{
					"node_id":   "NODE_" + strings.ReplaceAll(repoName, "/", "_"),
					"full_name": repoName,
				})
			case r.Method == "POST" && r.URL.Path == "/graphql":
				graphqlCalled = true
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)

				assert.Contains(t, body["query"], "fullDatabaseId")
				assert.NotContains(t, body["query"], "\n\t\t\t\tdatabaseId")
				vars, _ := body["variables"].(map[string]any)
				input, _ := vars["input"].(map[string]any)
				assert.Equal(t, "NODE_org_repo", input["repositoryId"])
				assert.Equal(t, "NODE_org_repo-fork", input["headRepositoryId"])
				assert.NotContains(t, input, "maintainerCanModify", "organization forks cannot grant maintainer edits")
				assert.Equal(t, "feature-branch", input["headRefName"])
				assert.Equal(t, "main", input["baseRefName"])
				assert.Equal(t, "PR title", input["title"])

				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"createPullRequest": map[string]any{
							"pullRequest": map[string]any{
								"fullDatabaseId": "9007199254740993",
								"number":         99,
								"title":          "PR title",
								"url":            "https://github.com/org/repo/pull/99",
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		cp, err := client.CreateCrossRepoChangeProposal(
			context.Background(),
			"org", "repo", "org", "repo-fork",
			"PR title", "PR body", "feature-branch", "main",
		)
		require.NoError(t, err)
		assert.True(t, graphqlCalled, "should use GraphQL createPullRequest")
		require.Len(t, getRepoCalls, 2, "should fetch node IDs for both repos")
		assert.Equal(t, 99, cp.Number)
		assert.Equal(t, int64(9007199254740993), cp.ID, "BigInt must survive without float64 rounding")
		assert.Equal(t, "PR title", cp.Title)
		assert.Equal(t, "https://github.com/org/repo/pull/99", cp.URL)
	})

	t.Run("graphql error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/"):
				json.NewEncoder(w).Encode(map[string]any{
					"node_id": "NODE_test",
				})
			case r.Method == "POST" && r.URL.Path == "/graphql":
				json.NewEncoder(w).Encode(map[string]any{
					"errors": []map[string]any{
						{"message": "head ref must be a branch in the head repository"},
					},
				})
			}
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		_, err := client.CreateCrossRepoChangeProposal(
			context.Background(),
			"org", "repo", "org", "repo-fork",
			"title", "body", "branch", "main",
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "head ref must be a branch")
		assert.False(t, forge.IsAlreadyExists(err))
		assert.False(t, forge.IsNoChanges(err))
	})

	for _, tc := range []struct {
		name    string
		message string
		check   func(error) bool
	}{
		{"graphql already exists maps to ErrAlreadyExists", "A pull request already exists for org:branch.", forge.IsAlreadyExists},
		{"graphql no commits maps to ErrNoChanges", "No commits between main and branch", forge.IsNoChanges},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/"):
					json.NewEncoder(w).Encode(map[string]any{"node_id": "NODE_test"})
				case r.Method == "POST" && r.URL.Path == "/graphql":
					json.NewEncoder(w).Encode(map[string]any{
						"errors": []map[string]any{{"message": tc.message}},
					})
				}
			}))
			defer srv.Close()

			client := newTestClient(t, srv)
			_, err := client.CreateCrossRepoChangeProposal(
				context.Background(),
				"org", "repo", "contributor", "repo",
				"title", "body", "branch", "main",
			)
			require.Error(t, err)
			assert.True(t, tc.check(err), "unexpected error mapping: %v", err)
			assert.Contains(t, err.Error(), tc.message)
		})
	}

	t.Run("base repo not found", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		_, err := client.CreateCrossRepoChangeProposal(
			context.Background(),
			"org", "missing", "org", "repo-fork",
			"title", "body", "branch", "main",
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "get repo node ID")
	})

	t.Run("head repo not found", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/") {
				callCount++
				if callCount == 1 {
					// Base repo succeeds.
					json.NewEncoder(w).Encode(map[string]any{
						"node_id": "NODE_base",
					})
					return
				}
				// Head repo fails.
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		_, err := client.CreateCrossRepoChangeProposal(
			context.Background(),
			"org", "repo", "org", "missing-fork",
			"title", "body", "branch", "main",
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "get repo node ID")
	})

	t.Run("empty node ID", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/") {
				// Return valid JSON but with empty node_id.
				json.NewEncoder(w).Encode(map[string]any{
					"node_id": "",
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		_, err := client.CreateCrossRepoChangeProposal(
			context.Background(),
			"org", "repo", "org", "repo-fork",
			"title", "body", "branch", "main",
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty node ID")
	})

	t.Run("graphql post error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/"):
				json.NewEncoder(w).Encode(map[string]any{
					"node_id": "NODE_test",
				})
			case r.Method == "POST" && r.URL.Path == "/graphql":
				w.WriteHeader(http.StatusInternalServerError)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		_, err := client.CreateCrossRepoChangeProposal(
			context.Background(),
			"org", "repo", "org", "repo-fork",
			"title", "body", "branch", "main",
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cross-repo pull request via graphql")
	})

	t.Run("graphql decode error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/"):
				json.NewEncoder(w).Encode(map[string]any{
					"node_id": "NODE_test",
				})
			case r.Method == "POST" && r.URL.Path == "/graphql":
				// Return invalid JSON body.
				w.WriteHeader(http.StatusOK)
				w.Write([]byte("not json"))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		_, err := client.CreateCrossRepoChangeProposal(
			context.Background(),
			"org", "repo", "org", "repo-fork",
			"title", "body", "branch", "main",
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "decode cross-repo pull request response")
	})

	t.Run("repo node ID decode error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/") {
				// Return invalid JSON for repo lookup.
				w.WriteHeader(http.StatusOK)
				w.Write([]byte("not json"))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		_, err := client.CreateCrossRepoChangeProposal(
			context.Background(),
			"org", "repo", "org", "repo-fork",
			"title", "body", "branch", "main",
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "decode repo node ID")
	})
}

func TestAPIError_FieldCode(t *testing.T) {
	// When a GitHub 422 has empty detail messages but provides field/code,
	// the error string should include them for debuggability.
	err := &APIError{
		StatusCode: 422,
		Message:    "Validation Failed",
		Errors: []APIErrorDetail{
			{Field: "head", Code: "invalid"},
		},
	}
	assert.Contains(t, err.Error(), "field=head")
	assert.Contains(t, err.Error(), "code=invalid")

	// When the detail message is present, it should still use that.
	err2 := &APIError{
		StatusCode: 422,
		Message:    "Validation Failed",
		Errors: []APIErrorDetail{
			{Message: "Branch not found", Field: "head", Code: "invalid"},
		},
	}
	assert.Contains(t, err2.Error(), "Branch not found")
	assert.NotContains(t, err2.Error(), "field=head")
}

func TestCheckStatus_EmptyMessageWithErrors(t *testing.T) {
	// When GitHub returns 422 with an empty top-level message but
	// populated errors, checkStatus should preserve the error details.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		json.NewEncoder(w).Encode(map[string]any{
			"message": "",
			"errors": []map[string]any{
				{"resource": "PullRequestReviewComment", "field": "line", "code": "invalid"},
			},
		})
	}))
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	require.NoError(t, err)

	csErr := checkStatus(resp, http.StatusOK)
	require.Error(t, csErr)

	var apiErr *APIError
	require.ErrorAs(t, csErr, &apiErr)
	assert.Equal(t, http.StatusUnprocessableEntity, apiErr.StatusCode)
	assert.Equal(t, "Unprocessable Entity", apiErr.Message)
	require.Len(t, apiErr.Errors, 1)
	assert.Equal(t, "PullRequestReviewComment", apiErr.Errors[0].Resource)
	assert.Equal(t, "line", apiErr.Errors[0].Field)
	assert.Equal(t, "invalid", apiErr.Errors[0].Code)
}

func TestCheckStatus_NoMessageNoErrors_UsesRawBody(t *testing.T) {
	// When GitHub returns a non-standard JSON body without a message
	// or errors array, checkStatus should include the raw body.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, `{"error":"something unexpected"}`)
	}))
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	require.NoError(t, err)

	csErr := checkStatus(resp, http.StatusOK)
	require.Error(t, csErr)

	var apiErr *APIError
	require.ErrorAs(t, csErr, &apiErr)
	assert.Equal(t, http.StatusUnprocessableEntity, apiErr.StatusCode)
	assert.Contains(t, apiErr.Message, "something unexpected")
}

func TestCheckStatus_NonJSONBody(t *testing.T) {
	// When GitHub returns a non-JSON body, checkStatus should use
	// the raw body as the error message.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprint(w, "Bad Gateway: upstream timeout")
	}))
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	require.NoError(t, err)

	csErr := checkStatus(resp, http.StatusOK)
	require.Error(t, csErr)

	var apiErr *APIError
	require.ErrorAs(t, csErr, &apiErr)
	assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
	assert.Contains(t, apiErr.Message, "Bad Gateway: upstream timeout")
}

func TestCheckStatus_EmptyBody(t *testing.T) {
	// When the response body is empty, fall back to http.StatusText.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
	}))
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	require.NoError(t, err)

	csErr := checkStatus(resp, http.StatusOK)
	require.Error(t, csErr)

	var apiErr *APIError
	require.ErrorAs(t, csErr, &apiErr)
	assert.Equal(t, http.StatusUnprocessableEntity, apiErr.StatusCode)
	assert.Equal(t, "Unprocessable Entity", apiErr.Message)
}

func TestCheckStatus_MultiByteTruncation(t *testing.T) {
	// When the raw body contains multi-byte UTF-8 characters and
	// exceeds the truncation limit, the result should not split a
	// character — truncation operates on runes, not bytes.
	// Build a body that is >200 runes, using multi-byte chars.
	body := strings.Repeat("日", 201) // 201 three-byte runes = 603 bytes
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprint(w, body)
	}))
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	require.NoError(t, err)

	csErr := checkStatus(resp, http.StatusOK)
	require.Error(t, csErr)

	var apiErr *APIError
	require.ErrorAs(t, csErr, &apiErr)
	assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)

	// Should be exactly 200 runes + "..." — no invalid byte sequences.
	assert.True(t, strings.HasSuffix(apiErr.Message, "..."), "should end with ellipsis")
	// The message without "..." should be exactly 200 runes of "日".
	withoutEllipsis := strings.TrimSuffix(apiErr.Message, "...")
	assert.Equal(t, 200, len([]rune(withoutEllipsis)), "should truncate at 200 runes")
	assert.True(t, utf8.ValidString(apiErr.Message), "truncated message must be valid UTF-8")
}

func TestListRepoPullRequests(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Contains(t, r.URL.Path, "/repos/owner/repo/pulls")
		assert.Equal(t, "open", r.URL.Query().Get("state"))
		assert.Equal(t, "100", r.URL.Query().Get("per_page"))

		json.NewEncoder(w).Encode([]map[string]any{
			{
				"html_url": "https://github.com/owner/repo/pull/1",
				"title":    "PR 1",
				"number":   1,
				"head":     map[string]any{"ref": "feature-branch", "repo": map[string]any{"full_name": "owner/repo"}},
				"base":     map[string]any{"ref": "main"},
				"user":     map[string]any{"login": "alice"},
			},
			{
				"html_url": "https://github.com/owner/repo/pull/2",
				"title":    "PR 2",
				"number":   2,
				"head":     map[string]any{"ref": "fix-branch", "repo": map[string]any{"full_name": "contributor/repo"}},
				"base":     map[string]any{"ref": "main"},
				"user":     map[string]any{"login": "bob"},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	prs, err := client.ListRepoPullRequests(context.Background(), "owner", "repo")
	require.NoError(t, err)
	require.Len(t, prs, 2)
	assert.Equal(t, "PR 1", prs[0].Title)
	assert.Equal(t, "feature-branch", prs[0].Head)
	assert.Equal(t, "owner/repo", prs[0].HeadRepo)
	assert.Equal(t, "main", prs[0].Base)
	assert.Equal(t, "alice", prs[0].Author)
	assert.Equal(t, 2, prs[1].Number)
	assert.Equal(t, "fix-branch", prs[1].Head)
	assert.Equal(t, "contributor/repo", prs[1].HeadRepo)
	assert.Equal(t, "bob", prs[1].Author)
}

func TestCloseChangeProposal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "PATCH", r.Method)
		assert.Equal(t, "/repos/owner/repo/pulls/42", r.URL.Path)

		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		assert.Equal(t, "closed", body["state"])

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{"number": 42, "state": "closed"})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.CloseChangeProposal(context.Background(), "owner", "repo", 42)
	require.NoError(t, err)
}

func TestGetAuthenticatedUser(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/user", r.URL.Path)
		json.NewEncoder(w).Encode(map[string]any{
			"login": "test-bot",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	user, err := client.GetAuthenticatedUser(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "test-bot", user)
}

func TestGetAuthenticatedUser_FallbackToApp(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			// Simulate GitHub App installation token: /user returns 403.
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]any{
				"message": "Resource not accessible by integration",
			})
		case "/app":
			json.NewEncoder(w).Encode(map[string]any{
				"slug": "fullsend-ai-review",
			})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	user, err := client.GetAuthenticatedUser(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "fullsend-ai-review[bot]", user)
}

func TestGetAuthenticatedUser_FallbackToGraphQL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]any{
				"message": "Resource not accessible by integration",
			})
		case "/app":
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]any{
				"message": "A JSON web token could not be decoded",
			})
		case "/graphql":
			assert.Equal(t, http.MethodPost, r.Method)
			json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"viewer": map[string]any{
						"login": "fullsend-e2e[bot]",
					},
				},
			})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	user, err := client.GetAuthenticatedUser(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "fullsend-e2e[bot]", user)
}

func TestGraphQLViewerLogin_GraphQLErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/graphql", r.URL.Path)
		json.NewEncoder(w).Encode(map[string]any{
			"errors": []map[string]string{{"message": "insufficient permissions"}},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.graphqlViewerLogin(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "insufficient permissions")
}

func TestGraphQLViewerLogin_HTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"message": "nope"})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.graphqlViewerLogin(context.Background())
	require.Error(t, err)
}

func TestGetAuthenticatedUser_BothFail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]any{
			"message": "forbidden",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.GetAuthenticatedUser(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "get authenticated user")
	assert.Contains(t, err.Error(), "graphql fallback")
}

func TestGetAuthenticatedUserIdentity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/user", r.URL.Path)
		json.NewEncoder(w).Encode(map[string]any{
			"login": "octocat",
			"name":  "The Octocat",
			"email": "octocat@github.com",
			"id":    1,
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	id, err := client.GetAuthenticatedUserIdentity(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "The Octocat", id.Name)
	assert.Equal(t, "octocat@github.com", id.Email)
}

func TestGetAuthenticatedUserIdentity_FallbackNameAndEmail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"login": "octocat",
			"name":  nil,
			"email": nil,
			"id":    42,
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	id, err := client.GetAuthenticatedUserIdentity(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "octocat", id.Name, "should fall back to login when name is empty")
	assert.Equal(t, "42+octocat@users.noreply.github.com", id.Email, "should construct noreply email")
}

func TestGetAuthenticatedUserIdentity_AppTokenFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]any{
			"message": "Resource not accessible by integration",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.GetAuthenticatedUserIdentity(context.Background())
	require.Error(t, err)
	assert.True(t, forge.IsNotFound(err), "should wrap ErrNotFound for App tokens")
}

func TestGetAuthenticatedUserIdentity_NonPermissionError_NotErrNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]any{
			"message": "Bad Request",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.GetAuthenticatedUserIdentity(context.Background())
	require.Error(t, err)
	assert.False(t, forge.IsNotFound(err), "should NOT wrap ErrNotFound for non-permission errors")
}

func TestGetAuthenticatedUser_AppEmptySlug(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]any{
				"message": "forbidden",
			})
		case "/app":
			json.NewEncoder(w).Encode(map[string]any{
				"slug": "",
			})
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.GetAuthenticatedUser(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty slug")
}

func TestCreateRepoSecret(t *testing.T) {
	callNum := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callNum++
		switch callNum {
		case 1:
			// GET public key
			assert.Equal(t, "GET", r.Method)
			assert.Equal(t, "/repos/owner/repo/actions/secrets/public-key", r.URL.Path)

			// Generate a real NaCl public key for testing
			// Use a fixed key (32 bytes) encoded as base64
			pubKey := make([]byte, 32)
			for i := range pubKey {
				pubKey[i] = byte(i + 1)
			}

			json.NewEncoder(w).Encode(map[string]any{
				"key_id": "key-123",
				"key":    base64.StdEncoding.EncodeToString(pubKey),
			})
		case 2:
			// PUT secret
			assert.Equal(t, "PUT", r.Method)
			assert.Equal(t, "/repos/owner/repo/actions/secrets/MY_SECRET", r.URL.Path)

			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			assert.Equal(t, "key-123", body["key_id"])
			assert.NotEmpty(t, body["encrypted_value"])

			w.WriteHeader(http.StatusCreated)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.CreateRepoSecret(context.Background(), "owner", "repo", "MY_SECRET", "super-secret-value")
	require.NoError(t, err)
}

func TestRepoSecretCreationAndMetadata(t *testing.T) {
	for _, status := range []int{http.StatusCreated, http.StatusNoContent} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/public-key"):
					_ = json.NewEncoder(w).Encode(map[string]string{
						"key_id": "test-key", "key": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))),
					})
				case r.Method == http.MethodPut:
					w.WriteHeader(status)
				default:
					_, _ = io.WriteString(w, `{"created_at":"2026-12-14T13:11:02Z","updated_at":"2026-12-14T13:11:02Z"}`)
				}
			}))
			defer srv.Close()
			client := newTestClient(t, srv)
			ctx := context.Background()
			created, err := client.CreateOrUpdateRepoSecret(ctx, "owner", "repo", "KEY", "fixture")
			require.NoError(t, err)
			assert.Equal(t, status == http.StatusCreated, created)
			info, err := client.GetRepoSecretProtection(ctx, "owner", "repo", "KEY")
			require.NoError(t, err)
			assert.True(t, info.Exists)
			assert.Equal(t, time.Date(2026, 12, 14, 13, 11, 2, 0, time.UTC), info.CreatedAt)
			assert.Equal(t, info.CreatedAt, info.UpdatedAt)
		})
	}
}

func TestRepoSecretMetadataErrors(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var called atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/repos/owner/repo/actions/secrets/KEY", r.URL.Path)
				called.Store(true)
				w.WriteHeader(status)
			}))
			t.Cleanup(srv.Close)
			info, err := newTestClient(t, srv).GetRepoSecretProtection(context.Background(), "owner", "repo", "KEY")
			require.True(t, called.Load())
			assert.False(t, info.Exists)
			if status == http.StatusNotFound {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "Secrets: read")
			assert.True(t, forge.IsForbidden(err))
			if status == http.StatusUnauthorized {
				assert.ErrorContains(t, err, "token is valid")
			}
		})
	}
}

func TestRepoSecretExists(t *testing.T) {
	t.Run("exists", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "GET", r.Method)
			assert.Equal(t, "/repos/owner/repo/actions/secrets/TOKEN", r.URL.Path)
			json.NewEncoder(w).Encode(map[string]any{"name": "TOKEN"})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		exists, err := client.RepoSecretExists(context.Background(), "owner", "repo", "TOKEN")
		require.NoError(t, err)
		assert.True(t, exists)
	})

	t.Run("not exists", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		exists, err := client.RepoSecretExists(context.Background(), "owner", "repo", "MISSING")
		require.NoError(t, err)
		assert.False(t, exists)
	})
}

func TestGetRepoVariableAccess(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/repos/acme/api/actions/variables/VAR", r.URL.Path)
				w.WriteHeader(status)
			}))
			t.Cleanup(srv.Close)
			_, exists, err := newTestClient(t, srv).GetRepoVariable(context.Background(), "acme", "api", "VAR")
			assert.False(t, exists)
			if status == http.StatusForbidden {
				require.ErrorIs(t, err, forge.ErrForbidden)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestCreateOrUpdateRepoVariable_Patch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// PATCH succeeds → variable updated
		assert.Equal(t, "PATCH", r.Method)
		assert.Equal(t, "/repos/owner/repo/actions/variables/MY_VAR", r.URL.Path)
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		assert.Equal(t, "new-value", body["value"])
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.CreateOrUpdateRepoVariable(context.Background(), "owner", "repo", "MY_VAR", "new-value")
	require.NoError(t, err)
}

func TestCreateOrUpdateRepoVariable_FallbackToPost(t *testing.T) {
	callNum := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callNum++
		switch callNum {
		case 1:
			// PATCH returns 404 → variable doesn't exist
			assert.Equal(t, "PATCH", r.Method)
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
		case 2:
			// POST creates variable
			assert.Equal(t, "POST", r.Method)
			assert.Equal(t, "/repos/owner/repo/actions/variables", r.URL.Path)
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			assert.Equal(t, "MY_VAR", body["name"])
			assert.Equal(t, "new-value", body["value"])
			w.WriteHeader(http.StatusCreated)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.CreateOrUpdateRepoVariable(context.Background(), "owner", "repo", "MY_VAR", "new-value")
	require.NoError(t, err)
}

func TestGetWorkflow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/repos/owner/repo/actions/workflows/repo-maintenance.yml", r.URL.Path)

		json.NewEncoder(w).Encode(map[string]any{
			"id":    42,
			"name":  "Repo Maintenance",
			"path":  ".github/workflows/repo-maintenance.yml",
			"state": "active",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	wf, err := client.GetWorkflow(context.Background(), "owner", "repo", "repo-maintenance.yml")
	require.NoError(t, err)
	assert.Equal(t, 42, wf.ID)
	assert.Equal(t, "Repo Maintenance", wf.Name)
	assert.Equal(t, ".github/workflows/repo-maintenance.yml", wf.Path)
	assert.Equal(t, "active", wf.State)
}

func TestGetLatestWorkflowRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/repos/owner/repo/actions/workflows/ci.yml/runs", r.URL.Path)
		assert.Equal(t, "1", r.URL.Query().Get("per_page"))

		json.NewEncoder(w).Encode(map[string]any{
			"workflow_runs": []map[string]any{
				{
					"id":         100,
					"name":       "CI",
					"status":     "completed",
					"conclusion": "success",
					"html_url":   "https://github.com/owner/repo/actions/runs/100",
					"created_at": "2024-01-01T00:00:00Z",
				},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	run, err := client.GetLatestWorkflowRun(context.Background(), "owner", "repo", "ci.yml")
	require.NoError(t, err)
	assert.Equal(t, 100, run.ID)
	assert.Equal(t, "CI", run.Name)
	assert.Equal(t, "completed", run.Status)
	assert.Equal(t, "success", run.Conclusion)
	assert.Equal(t, "https://github.com/owner/repo/actions/runs/100", run.HTMLURL)
}

func TestGetLatestWorkflowRun_NoRuns(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"workflow_runs": []map[string]any{},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.GetLatestWorkflowRun(context.Background(), "owner", "repo", "ci.yml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no workflow runs")
}

func TestGetWorkflowRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/repos/owner/repo/actions/runs/42", r.URL.Path)

		json.NewEncoder(w).Encode(map[string]any{
			"id":         42,
			"name":       "Deploy",
			"event":      "workflow_dispatch",
			"status":     "in_progress",
			"conclusion": "",
			"html_url":   "https://github.com/owner/repo/actions/runs/42",
			"created_at": "2024-01-01T00:00:00Z",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	run, err := client.GetWorkflowRun(context.Background(), "owner", "repo", 42)
	require.NoError(t, err)
	assert.Equal(t, 42, run.ID)
	assert.Equal(t, "Deploy", run.Name)
	assert.Equal(t, "workflow_dispatch", run.Event)
	assert.Equal(t, "in_progress", run.Status)
}

func TestListOrgInstallations(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Contains(t, r.URL.Path, "/orgs/myorg/installations")
		assert.Equal(t, "100", r.URL.Query().Get("per_page"))

		json.NewEncoder(w).Encode(map[string]any{
			"installations": []map[string]any{
				{
					"id": 1, "app_id": 100, "app_slug": "myorg-fullsend",
					"app": map[string]any{"owner": map[string]any{"login": "myorg"}},
				},
				{
					"id": 2, "app_id": 200, "app_slug": "myorg-triage",
					"app": map[string]any{"owner": map[string]any{"login": "other-org"}},
				},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	installs, err := client.ListOrgInstallations(context.Background(), "myorg")
	require.NoError(t, err)
	require.Len(t, installs, 2)
	assert.Equal(t, 1, installs[0].ID)
	assert.Equal(t, "myorg-fullsend", installs[0].AppSlug)
	assert.Equal(t, "myorg", installs[0].AppOwnerLogin)
	assert.Equal(t, 200, installs[1].AppID)
	assert.Equal(t, "other-org", installs[1].AppOwnerLogin)
}

func TestAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]any{
			"message": "Resource not accessible by integration",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.GetAuthenticatedUser(context.Background())
	require.Error(t, err)

	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
	assert.Contains(t, apiErr.Message, "Resource not accessible")
}

func TestAPIError_ErrorString(t *testing.T) {
	err := &APIError{
		StatusCode: 404,
		Message:    "Not Found",
	}
	assert.Contains(t, err.Error(), "404")
	assert.Contains(t, err.Error(), "Not Found")
}

func TestAPIError_ErrorStringWithDetails(t *testing.T) {
	err := &APIError{
		StatusCode: 422,
		Message:    "Validation Failed",
		Errors: []APIErrorDetail{
			{Resource: "Repository", Field: "name", Code: "custom", Message: "name already exists on this account"},
		},
	}
	assert.Contains(t, err.Error(), "422")
	assert.Contains(t, err.Error(), "Validation Failed")
	assert.Contains(t, err.Error(), "name already exists on this account")
}

func TestIsPATForbiddenError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "classic PAT forbidden by org",
			err: &APIError{
				StatusCode: 403,
				Message:    `"test-org" forbids access via a personal access token (classic). Please use a GitHub App, OAuth App, or a personal access token with fine-grained permissions.`,
			},
			want: true,
		},
		{
			name: "wrapped error",
			err: fmt.Errorf("get repo: %w", &APIError{
				StatusCode: 403,
				Message:    `"test-org" forbids access via a personal access token (classic)`,
			}),
			want: true,
		},
		{
			name: "generic 403",
			err:  &APIError{StatusCode: 403, Message: "Resource not accessible by integration"},
			want: false,
		},
		{
			name: "non-API error",
			err:  fmt.Errorf("network error"),
			want: false,
		},
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsPATForbiddenError(tt.err))
		})
	}
}

func TestIsBranchProtectionError(t *testing.T) {
	tests := []struct {
		name   string
		apiErr *APIError
		want   bool
	}{
		{
			name: "protected branch push rejected",
			apiErr: &APIError{
				StatusCode: 422,
				Message:    "Update is not a fast forward",
				Errors: []APIErrorDetail{
					{Message: "Protected branch update failed for refs/heads/main."},
				},
			},
			want: true,
		},
		{
			name: "required status check failing",
			apiErr: &APIError{
				StatusCode: 422,
				Message:    "Update is not a fast forward",
				Errors: []APIErrorDetail{
					{Message: "Required status check 'ci-build' is failing"},
				},
			},
			want: true,
		},
		{
			name: "required review",
			apiErr: &APIError{
				StatusCode: 422,
				Message:    "Validation Failed",
				Errors: []APIErrorDetail{
					{Message: "Required review from a code owner is not satisfied"},
				},
			},
			want: true,
		},
		{
			name:   "protection in top-level message",
			apiErr: &APIError{StatusCode: 422, Message: "Protected branch 'main' does not allow direct pushes"},
			want:   true,
		},
		{
			name:   "non-fast-forward without protection",
			apiErr: &APIError{StatusCode: 422, Message: "Update is not a fast forward"},
			want:   false,
		},
		{
			name:   "reference already exists",
			apiErr: &APIError{StatusCode: 422, Message: "Reference already exists"},
			want:   false,
		},
		{
			name: "repository ruleset violation",
			apiErr: &APIError{
				StatusCode: 422,
				Message:    "Update is not a fast forward",
				Errors: []APIErrorDetail{
					{Message: "Repository rule violations found for refs/heads/main."},
				},
			},
			want: true,
		},
		{
			name: "validation failed for unrelated reason",
			apiErr: &APIError{
				StatusCode: 422,
				Message:    "Validation Failed",
				Errors: []APIErrorDetail{
					{Resource: "PullRequest", Code: "custom", Message: "No commits between main and main"},
				},
			},
			want: false,
		},
		{
			name:   "bare protected wording on a ref update",
			apiErr: &APIError{StatusCode: 422, Message: "Cannot update this protected ref."},
			want:   true,
		},
		// Classic protection on PATCH /git/refs returns the failed checks
		// alone as the top-level message.
		{
			name:   "classic require pull request and status check",
			apiErr: &APIError{StatusCode: 422, Message: `Changes must be made through a pull request. Required status check "probe-check" is expected.`},
			want:   true,
		},
		{
			name:   "classic require pull request only",
			apiErr: &APIError{StatusCode: 422, Message: "Changes must be made through a pull request."},
			want:   true,
		},
		{
			name:   "classic locked branch",
			apiErr: &APIError{StatusCode: 422, Message: "Cannot change this locked branch"},
			want:   true,
		},
		{
			name:   "classic required signatures",
			apiErr: &APIError{StatusCode: 422, Message: "Commits must have verified signatures."},
			want:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isBranchProtectionError(tt.apiErr))
		})
	}
}

func TestIsNonFastForwardError(t *testing.T) {
	tests := []struct {
		name   string
		apiErr *APIError
		want   bool
	}{
		{
			name:   "not a fast forward (no hyphen)",
			apiErr: &APIError{StatusCode: 422, Message: "Update is not a fast forward"},
			want:   true,
		},
		{
			name: "not a fast-forward in detail (hyphenated)",
			apiErr: &APIError{
				StatusCode: 422,
				Message:    "Update is not a fast forward",
				Errors:     []APIErrorDetail{{Message: "Cannot update ref: not a fast-forward"}},
			},
			want: true,
		},
		{
			name:   "unrelated 422",
			apiErr: &APIError{StatusCode: 422, Message: "Reference already exists"},
			want:   false,
		},
		{
			name: "overlaps with branch protection (caller checks protection first)",
			apiErr: &APIError{
				StatusCode: 422,
				Message:    "Update is not a fast forward",
				Errors:     []APIErrorDetail{{Message: "Protected branch update failed for refs/heads/main."}},
			},
			want: true,
		},
		{
			name:   "validation failed",
			apiErr: &APIError{StatusCode: 422, Message: "Validation Failed"},
			want:   false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isNonFastForwardError(tt.apiErr))
		})
	}
}

func TestIsObjectNotYetVisibleError(t *testing.T) {
	tests := []struct {
		name   string
		apiErr *APIError
		want   bool
	}{
		{
			name:   "object does not exist in top-level message",
			apiErr: &APIError{StatusCode: 422, Message: "Object does not exist"},
			want:   true,
		},
		{
			name: "object does not exist in error detail",
			apiErr: &APIError{
				StatusCode: 422,
				Message:    "Validation Failed",
				Errors:     []APIErrorDetail{{Message: "Object does not exist"}},
			},
			want: true,
		},
		{
			name:   "non-fast-forward is not a missing object",
			apiErr: &APIError{StatusCode: 422, Message: "Update is not a fast forward"},
			want:   false,
		},
		{
			name:   "validation failed",
			apiErr: &APIError{StatusCode: 422, Message: "Validation Failed"},
			want:   false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isObjectNotYetVisibleError(tt.apiErr))
		})
	}
}

func TestIsStaleTreeSHAError(t *testing.T) {
	tests := []struct {
		name   string
		apiErr *APIError
		want   bool
	}{
		{
			name:   "tree SHA does not exist in top-level message",
			apiErr: &APIError{StatusCode: 422, Message: "Tree SHA does not exist"},
			want:   true,
		},
		{
			name: "tree SHA does not exist in error detail",
			apiErr: &APIError{
				StatusCode: 422,
				Message:    "Validation Failed",
				Errors:     []APIErrorDetail{{Message: "Tree SHA does not exist"}},
			},
			want: true,
		},
		{
			name:   "unrelated 422",
			apiErr: &APIError{StatusCode: 422, Message: "Reference already exists"},
			want:   false,
		},
		{
			name:   "non-fast-forward is not a stale tree SHA",
			apiErr: &APIError{StatusCode: 422, Message: "Update is not a fast forward"},
			want:   false,
		},
		{
			name:   "case insensitive match",
			apiErr: &APIError{StatusCode: 422, Message: "tree sha does not exist"},
			want:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isStaleTreeSHAError(tt.apiErr))
		})
	}
}

func TestIsTransientTreeError(t *testing.T) {
	tests := []struct {
		name   string
		apiErr *APIError
		want   bool
	}{
		{
			name:   "stale tree SHA",
			apiErr: &APIError{StatusCode: 422, Message: "Tree SHA does not exist"},
			want:   true,
		},
		{
			name:   "blob not yet visible",
			apiErr: &APIError{StatusCode: 422, Message: "tree.sha 62d317f8a1b2c3d4e5f60718293a4b5c6d7e8f90 is not a valid blob"},
			want:   true,
		},
		{
			name: "blob not yet visible in error detail",
			apiErr: &APIError{
				StatusCode: 422,
				Message:    "Validation Failed",
				Errors:     []APIErrorDetail{{Message: "tree.sha 3daff95c is not a valid blob"}},
			},
			want: true,
		},
		{
			name:   "GitHub-side request timeout",
			apiErr: &APIError{StatusCode: 422, Message: "Sorry, your request timed out. It's likely that your input was too large to process."},
			want:   true,
		},
		{
			name: "validation failure",
			apiErr: &APIError{
				StatusCode: 422,
				Message:    "Validation Failed",
				Errors:     []APIErrorDetail{{Message: "tree.mode is not a valid mode"}},
			},
			want: false,
		},
		{
			name:   "unrelated 422",
			apiErr: &APIError{StatusCode: 422, Message: "Reference already exists"},
			want:   false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isTransientTreeError(tt.apiErr))
		})
	}
}

func TestIsAlreadyExistsError(t *testing.T) {
	tests := []struct {
		name   string
		apiErr *APIError
		want   bool
	}{
		{
			name:   "reference already exists",
			apiErr: &APIError{StatusCode: 422, Message: "Reference already exists"},
			want:   true,
		},
		{
			name: "PR already exists via custom code",
			apiErr: &APIError{
				StatusCode: 422,
				Message:    "Validation Failed",
				Errors: []APIErrorDetail{
					{Resource: "PullRequest", Code: "custom", Message: "A pull request already exists for user:branch."},
				},
			},
			want: true,
		},
		{
			name: "repo name already exists on account",
			apiErr: &APIError{
				StatusCode: 422,
				Message:    "Validation Failed",
				Errors: []APIErrorDetail{
					{Resource: "Repository", Field: "name", Code: "custom", Message: "name already exists on this account"},
				},
			},
			want: true,
		},
		{
			name:   "non-fast-forward",
			apiErr: &APIError{StatusCode: 422, Message: "Update is not a fast forward"},
			want:   false,
		},
		{
			name: "branch protection",
			apiErr: &APIError{
				StatusCode: 422,
				Message:    "Update is not a fast forward",
				Errors: []APIErrorDetail{
					{Message: "Protected branch update failed for refs/heads/main."},
				},
			},
			want: false,
		},
		{
			name:   "not found",
			apiErr: &APIError{StatusCode: 404, Message: "Not Found"},
			want:   false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isAlreadyExistsError(tt.apiErr))
		})
	}
}

func TestIsNoChangesError(t *testing.T) {
	tests := []struct {
		name   string
		apiErr *APIError
		want   bool
	}{
		{
			name: "no commits between branches",
			apiErr: &APIError{
				StatusCode: 422,
				Message:    "Validation Failed",
				Errors: []APIErrorDetail{
					{Resource: "PullRequest", Code: "custom", Message: "No commits between main and main"},
				},
			},
			want: true,
		},
		{
			name: "no commits between different branches",
			apiErr: &APIError{
				StatusCode: 422,
				Message:    "Validation Failed",
				Errors: []APIErrorDetail{
					{Resource: "PullRequest", Code: "custom", Message: "No commits between main and fullsend/scaffold-install"},
				},
			},
			want: true,
		},
		{
			name:   "top-level message only",
			apiErr: &APIError{StatusCode: 422, Message: "No commits between main and fullsend/scaffold-install"},
			want:   true,
		},
		{
			name:   "already exists is not no-changes",
			apiErr: &APIError{StatusCode: 422, Message: "Reference already exists"},
			want:   false,
		},
		{
			name:   "unrelated 422",
			apiErr: &APIError{StatusCode: 422, Message: "Update is not a fast forward"},
			want:   false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isNoChangesError(tt.apiErr))
		})
	}
}

func TestAPIError_Unwrap(t *testing.T) {
	tests := []struct {
		name    string
		apiErr  *APIError
		wantErr error
		wantNil bool
	}{
		{
			name:    "404 unwraps to ErrNotFound",
			apiErr:  &APIError{StatusCode: 404, Message: "Not Found"},
			wantErr: forge.ErrNotFound,
		},
		{
			name:    "422 reference already exists unwraps to ErrAlreadyExists",
			apiErr:  &APIError{StatusCode: 422, Message: "Reference already exists"},
			wantErr: forge.ErrAlreadyExists,
		},
		{
			name: "422 PR already exists unwraps to ErrAlreadyExists",
			apiErr: &APIError{
				StatusCode: 422,
				Message:    "Validation Failed",
				Errors: []APIErrorDetail{
					{Resource: "PullRequest", Code: "custom", Message: "A pull request already exists for user:branch."},
				},
			},
			wantErr: forge.ErrAlreadyExists,
		},
		{
			name: "422 no commits between unwraps to ErrNoChanges",
			apiErr: &APIError{
				StatusCode: 422,
				Message:    "Validation Failed",
				Errors: []APIErrorDetail{
					{Resource: "PullRequest", Code: "custom", Message: "No commits between main and fullsend/scaffold-install"},
				},
			},
			wantErr: forge.ErrNoChanges,
		},
		{
			name:    "422 non-fast-forward does not unwrap",
			apiErr:  &APIError{StatusCode: 422, Message: "Update is not a fast forward"},
			wantNil: true,
		},
		{
			name:    "403 does not unwrap (context-dependent)",
			apiErr:  &APIError{StatusCode: 403, Message: "Resource not accessible by integration"},
			wantNil: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.apiErr.Unwrap()
			if tt.wantNil {
				assert.Nil(t, got)
			} else {
				assert.ErrorIs(t, got, tt.wantErr)
			}
		})
	}
}

func TestSecondaryRateLimit_RetriedWithoutRetryAfterHeader(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts <= 2 {
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]string{
				"message": "You have exceeded a secondary rate limit",
			})
			return
		}
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{
			"name":           "test-repo",
			"full_name":      "org/test-repo",
			"default_branch": "main",
			"private":        false,
		})
	}))
	defer srv.Close()

	client := &LiveClient{
		token:     "test-token",
		baseURL:   srv.URL,
		http:      srv.Client(),
		afterFunc: noWaitAfter,
	}

	// Override the backoff for testing — we don't want to wait 60s.
	origBackoff := secondaryRateLimitBackoff
	defer func() { secondaryRateLimitBackoff = origBackoff }()
	secondaryRateLimitBackoff = 10 * time.Millisecond

	repo, err := client.CreateRepo(context.Background(), "org", "test-repo", "desc", false)
	require.NoError(t, err)
	assert.Equal(t, "test-repo", repo.Name)
	assert.Equal(t, 3, attempts, "should have retried twice before succeeding")
}

func TestRateLimitError_CarriesUncappedRetryAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"message": "You have exceeded a secondary rate limit"})
	}))
	defer srv.Close()

	client := &LiveClient{
		token:     "test-token",
		baseURL:   srv.URL,
		http:      srv.Client(),
		afterFunc: noWaitAfter,
	}

	_, err := client.CreateRepo(context.Background(), "org", "test-repo", "desc", false)
	require.Error(t, err)
	assert.True(t, IsRateLimitError(err))
	d, ok := RetryAfterFromError(err)
	require.True(t, ok)
	assert.Equal(t, 600*time.Second, d, "Retry-After beyond the client's wait cap is still reported")
}

func TestCreateOperations_RateLimited403NotForbidden(t *testing.T) {
	calls := map[string]func(c *LiveClient) error{
		"CreateBranch": func(c *LiveClient) error {
			return c.CreateBranch(context.Background(), "owner", "repo", "feature-branch")
		},
		"CreateBranchFromSHA": func(c *LiveClient) error {
			return c.CreateBranchFromSHA(context.Background(), "owner", "repo", "feature-branch", "abc123sha")
		},
		"CreateChangeProposal": func(c *LiveClient) error {
			_, err := c.CreateChangeProposal(context.Background(), "owner", "repo", "Fix bug", "body", "fix-branch", "main")
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", "600")
				w.WriteHeader(http.StatusForbidden)
				json.NewEncoder(w).Encode(map[string]string{"message": "You have exceeded a secondary rate limit"})
			}))
			defer srv.Close()

			client := &LiveClient{
				token:     "test-token",
				baseURL:   srv.URL,
				http:      srv.Client(),
				afterFunc: noWaitAfter,
			}

			err := call(client)
			require.Error(t, err)
			assert.True(t, IsRateLimitError(err))
			assert.False(t, forge.IsForbidden(err), "rate-limited 403 must not be reported as ErrForbidden")
		})
	}
}

func TestRetryAfterFromError_Absent(t *testing.T) {
	_, ok := RetryAfterFromError(&APIError{StatusCode: http.StatusForbidden, Message: "rate limit"})
	assert.False(t, ok)
	_, ok = RetryAfterFromError(errors.New("other"))
	assert.False(t, ok)
	d, ok := RetryAfterFromError(fmt.Errorf("wrapped: %w", &APIError{StatusCode: http.StatusTooManyRequests, RetryAfter: 90 * time.Second}))
	assert.True(t, ok)
	assert.Equal(t, 90*time.Second, d)
}

func TestRateLimitBackoffInterrupted_KeepsRetryAfterAndContextError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
		json.NewEncoder(w).Encode(map[string]string{"message": "API rate limit exceeded"})
	}))
	defer srv.Close()

	client := &LiveClient{
		token:   "test-token",
		baseURL: srv.URL,
		http:    srv.Client(),
		// A wait that never fires, so only the context ends the backoff.
		afterFunc: func(time.Duration) <-chan time.Time { return nil },
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := client.CreateRepo(ctx, "org", "test-repo", "desc", false)
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.DeadlineExceeded))
	assert.True(t, IsRateLimitError(err))
	assert.False(t, forge.IsTransient(err))
	d, ok := RetryAfterFromError(err)
	require.True(t, ok)
	assert.Equal(t, 600*time.Second, d)
}

func TestRateLimitBackoffInterrupted_HeaderlessLeavesRetryAfterUnset(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		json.NewEncoder(w).Encode(map[string]string{"message": "API rate limit exceeded"})
	}))
	defer srv.Close()

	client := &LiveClient{
		token:   "test-token",
		baseURL: srv.URL,
		http:    srv.Client(),
		// A wait that never fires, so only the context ends the backoff.
		afterFunc: func(time.Duration) <-chan time.Time { return nil },
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := client.CreateRepo(ctx, "org", "test-repo", "desc", false)
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.DeadlineExceeded))
	assert.True(t, IsRateLimitError(err))
	// The client's own backoff delay is not a server deadline, so callers
	// must see no Retry-After and apply their own default window.
	_, ok := RetryAfterFromError(err)
	assert.False(t, ok)
}

func TestWithoutAmbiguousRetry_DoesNotRetryServerError(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	client := &LiveClient{
		token:     "test-token",
		baseURL:   srv.URL,
		http:      srv.Client(),
		afterFunc: noWaitAfter,
	}

	err := client.DeleteRepo(forge.WithoutAmbiguousRetry(context.Background()), "org", "repo")
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
	assert.Equal(t, int32(1), attempts.Load())

	// Without the option the same failure is retried.
	attempts.Store(0)
	err = client.DeleteRepo(context.Background(), "org", "repo")
	require.Error(t, err)
	assert.Equal(t, int32(maxRetries), attempts.Load())
}

// TestServerErrorGiveUpMessages pins the wording of do()'s two 5xx
// give-up errors. The behaviour harness builds its `github setup`
// server-error signature from these prefixes and the "github api:
// <status> " rendering (pkg/behaviourtest/drivers/install/common).
func TestServerErrorGiveUpMessages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	client := newTestClient(t, srv)

	tests := []struct {
		name   string
		ctx    context.Context
		prefix string
	}{
		{"retries used up", context.Background(), RetryGiveUpPrefix},
		{"not retried", forge.WithoutAmbiguousRetry(context.Background()), ServerErrorNotRetriedPrefix},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := client.DeleteRepo(tt.ctx, "org", "repo")
			var apiErr *APIError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, http.StatusInternalServerError, apiErr.StatusCode)
			assert.True(t, strings.HasPrefix(apiErr.Message, tt.prefix), "message %q", apiErr.Message)
			assert.Contains(t, err.Error(), "github api: 500 "+tt.prefix)
		})
	}
}

func TestWithoutAmbiguousRetry_DoesNotRetryTimeout(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		time.Sleep(200 * time.Millisecond)
	}))
	defer srv.Close()

	httpClient := srv.Client()
	httpClient.Timeout = 50 * time.Millisecond
	client := &LiveClient{
		token:     "test-token",
		baseURL:   srv.URL,
		http:      httpClient,
		afterFunc: noWaitAfter,
	}

	err := client.DeleteRepo(forge.WithoutAmbiguousRetry(context.Background()), "org", "repo")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not retried")
	var nre *NotRetriedError
	require.ErrorAs(t, err, &nre, "the not-retried write timeout is typed so failclass can classify it")
	assert.Contains(t, nre.Err.Error(), "not retried", "the give-up message is the typed error's message, unchanged")
	// The handler sleeps past the client's timeout, so it may still be
	// in flight when DeleteRepo returns: join its start before reading
	// the count, so the assertion does not race the scheduler.
	require.Eventually(t, func() bool { return attempts.Load() >= 1 }, 5*time.Second, 5*time.Millisecond, "the timed-out write reached the server")
	assert.Equal(t, int32(1), attempts.Load())
}

func TestWithoutAmbiguousRetry_RetriesReplaySafeReads(t *testing.T) {
	// Under WithoutAmbiguousRetry a GET or HEAD keeps its retries after
	// an ambiguous failure: a replayed read cannot change server state,
	// so the reads inside a guarded operation keep their backoff.
	tests := []struct {
		name   string
		method string
	}{
		{name: "GET", method: http.MethodGet},
		{name: "HEAD", method: http.MethodHead},
	}
	for _, tt := range tests {
		t.Run(tt.name+" 5xx", func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.WriteHeader(http.StatusBadGateway)
			}))
			defer srv.Close()

			client := &LiveClient{
				token:     "test-token",
				baseURL:   srv.URL,
				http:      srv.Client(),
				afterFunc: noWaitAfter,
			}

			_, err := client.do(forge.WithoutAmbiguousRetry(context.Background()), tt.method, "/repos/org/repo", nil)
			require.Error(t, err)
			assert.Equal(t, int32(maxRetries), attempts.Load(), "a replayed read is safe, so it keeps its retries")
		})
		t.Run(tt.name+" timeout", func(t *testing.T) {
			// The handler sleeps past the client's timeout, so the last
			// one may still be in flight when do returns: join the
			// starts before reading the count, so the assertion does
			// not race the scheduler.
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				time.Sleep(200 * time.Millisecond)
			}))
			defer srv.Close()

			httpClient := srv.Client()
			httpClient.Timeout = 50 * time.Millisecond
			client := &LiveClient{
				token:     "test-token",
				baseURL:   srv.URL,
				http:      httpClient,
				afterFunc: noWaitAfter,
			}

			_, err := client.do(forge.WithoutAmbiguousRetry(context.Background()), tt.method, "/repos/org/repo", nil)
			require.Error(t, err)
			require.Eventually(t, func() bool { return attempts.Load() >= maxRetries }, 5*time.Second, 5*time.Millisecond, "a replayed read is safe, so it keeps its retries")
			assert.Equal(t, int32(maxRetries), attempts.Load(), "a replayed read is safe, so it keeps its retries")
		})
	}
}

func TestWithoutAmbiguousRetry_DoesNotRetryMutatingRequests(t *testing.T) {
	tests := []struct {
		name   string
		method string
	}{
		{name: "POST", method: http.MethodPost},
		{name: "PUT", method: http.MethodPut},
		{name: "PATCH", method: http.MethodPatch},
		{name: "DELETE", method: http.MethodDelete},
	}
	for _, tt := range tests {
		t.Run(tt.name+" 5xx", func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.WriteHeader(http.StatusBadGateway)
			}))
			defer srv.Close()

			client := &LiveClient{
				token:     "test-token",
				baseURL:   srv.URL,
				http:      srv.Client(),
				afterFunc: noWaitAfter,
			}

			_, err := client.do(forge.WithoutAmbiguousRetry(context.Background()), tt.method, "/repos/org/repo", nil)
			var apiErr *APIError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
			assert.Contains(t, apiErr.Message, "not retried")
			assert.Equal(t, int32(1), attempts.Load())
		})
		t.Run(tt.name+" timeout", func(t *testing.T) {
			// Same join as the read-timeout subtests above: the single
			// handler goroutine may still be in flight when do returns,
			// and the count must stay exact so a resend still fails.
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				time.Sleep(200 * time.Millisecond)
			}))
			defer srv.Close()

			httpClient := srv.Client()
			httpClient.Timeout = 50 * time.Millisecond
			client := &LiveClient{
				token:     "test-token",
				baseURL:   srv.URL,
				http:      httpClient,
				afterFunc: noWaitAfter,
			}

			_, err := client.do(forge.WithoutAmbiguousRetry(context.Background()), tt.method, "/repos/org/repo", nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "not retried")
			var nre *NotRetriedError
			require.ErrorAs(t, err, &nre, "the not-retried write timeout is typed so failclass can classify it")
			require.Eventually(t, func() bool { return attempts.Load() >= 1 }, 5*time.Second, 5*time.Millisecond, "the timed-out write reached the server")
			assert.Equal(t, int32(1), attempts.Load())
		})
	}
}

func TestWithRetryGuard_RunsBeforeEachResend(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) < 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	client := &LiveClient{
		token:     "test-token",
		baseURL:   srv.URL,
		http:      srv.Client(),
		afterFunc: noWaitAfter,
	}

	var guardCalls int
	ctx := forge.WithRetryGuard(context.Background(), func(context.Context) error {
		guardCalls++
		return nil
	})
	require.NoError(t, client.DeleteRepo(ctx, "org", "repo"))
	assert.Equal(t, int32(3), attempts.Load())
	assert.Equal(t, 2, guardCalls, "the guard runs before each resend, not before the first attempt")
}

func TestWithRetryGuard_ErrorStopsResend(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{name: "429", status: http.StatusTooManyRequests},
		{name: "rate-limit 403", status: http.StatusForbidden, body: `{"message":"You have exceeded a secondary rate limit"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			client := &LiveClient{
				token:     "test-token",
				baseURL:   srv.URL,
				http:      srv.Client(),
				afterFunc: noWaitAfter,
			}

			stop := errors.New("target changed")
			ctx := forge.WithRetryGuard(context.Background(), func(context.Context) error { return stop })
			err := client.DeleteRepo(ctx, "org", "repo")
			require.ErrorIs(t, err, stop)
			assert.Contains(t, err.Error(), "not retried")
			assert.Equal(t, int32(1), attempts.Load(), "the request is not resent after the guard refuses")
		})
	}
}

func TestWithRetryGuard_StopsCommitFilesRetryWaits(t *testing.T) {
	// Every request after the repo read answers 404 (init race), so
	// CommitFiles waits and would retry the branch-ref read.
	var refReads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/org/repo":
			_, _ = w.Write([]byte(`{"default_branch":"main"}`))
		default:
			refReads.Add(1)
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		}
	}))
	defer srv.Close()

	client := &LiveClient{token: "test-token", baseURL: srv.URL, http: srv.Client(), afterFunc: noWaitAfter}

	var guardCalls int
	stop := errors.New("target replaced")
	ctx := forge.WithRetryGuard(context.Background(), func(context.Context) error {
		guardCalls++
		return stop
	})
	_, err := client.CommitFiles(ctx, "org", "repo", "msg", []forge.TreeFile{{Path: "a", Content: []byte("a")}})
	require.ErrorIs(t, err, stop)
	assert.Equal(t, 1, guardCalls, "the guard runs after the first repo-race wait")
	assert.Equal(t, int32(1), refReads.Load(), "no branch-ref read follows a refused guard")
}

func TestWithRetryGuard_RunsBeforeFirstCommitMutation(t *testing.T) {
	// The slot is replaced while CommitFiles reads the repo, ref, commit
	// and tree. The guard must refuse the commit on the first attempt,
	// before any write, not only after a retry wait.
	var reads, writes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		reads.Add(1)
		switch r.URL.Path {
		case "/repos/org/repo":
			_ = json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case "/repos/org/repo/git/ref/heads/main":
			_ = json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "abc123"}})
		case "/repos/org/repo/git/commits/abc123":
			_ = json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree000"}})
		case "/repos/org/repo/git/trees/tree000":
			_ = json.NewEncoder(w).Encode(map[string]any{"tree": []any{}, "truncated": false})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := &LiveClient{token: "test-token", baseURL: srv.URL, http: srv.Client(), afterFunc: noWaitAfter}

	var guardCalls int
	stop := errors.New("target replaced")
	ctx := forge.WithRetryGuard(context.Background(), func(context.Context) error {
		guardCalls++
		return stop
	})
	_, err := client.CommitFiles(ctx, "org", "repo", "msg", []forge.TreeFile{{Path: "a", Content: []byte("a"), Mode: "100644"}})
	require.ErrorIs(t, err, stop)
	assert.Equal(t, 1, guardCalls, "the guard runs once, before the first write")
	assert.Equal(t, int32(4), reads.Load(), "the preparatory reads all happened first")
	assert.Zero(t, writes.Load(), "no write is sent after the guard refuses")
}

func TestWithRetryGuard_RunsBeforeEachDistinctWrite(t *testing.T) {
	// A slot replaced between two requests of one operation must not
	// receive the later write: the guard runs before every distinct
	// mutating request, not only before retries.
	stop := errors.New("target replaced")
	// refuseAfter lets the first n guard calls pass, then refuses.
	guardCtx := func(refuseAfter int, calls *int) context.Context {
		return forge.WithRetryGuard(context.Background(), func(context.Context) error {
			*calls++
			if *calls > refuseAfter {
				return stop
			}
			return nil
		})
	}

	tests := []struct {
		name        string
		refuseAfter int
		wantGuard   int
		wantMethods []string
		run         func(ctx context.Context, c *LiveClient) error
	}{
		{
			name:        "variable POST fallback after PATCH",
			refuseAfter: 1,
			wantGuard:   2,
			wantMethods: []string{http.MethodPatch},
			run: func(ctx context.Context, c *LiveClient) error {
				return c.CreateOrUpdateRepoVariable(ctx, "org", "repo", "V", "x")
			},
		},
		{
			name:        "variable PATCH",
			refuseAfter: 0,
			wantGuard:   1,
			run: func(ctx context.Context, c *LiveClient) error {
				return c.CreateOrUpdateRepoVariable(ctx, "org", "repo", "V", "x")
			},
		},
		{
			name:        "secret upload after public-key lookup",
			refuseAfter: 0,
			wantGuard:   1,
			wantMethods: []string{http.MethodGet},
			run: func(ctx context.Context, c *LiveClient) error {
				return c.CreateRepoSecret(ctx, "org", "repo", "S", "x")
			},
		},
		{
			name:        "issue",
			refuseAfter: 0,
			wantGuard:   1,
			run: func(ctx context.Context, c *LiveClient) error {
				_, err := c.CreateIssue(ctx, "org", "repo", "t", "b")
				return err
			},
		},
		{
			name:        "issue comment",
			refuseAfter: 0,
			wantGuard:   1,
			run: func(ctx context.Context, c *LiveClient) error {
				_, err := c.CreateIssueComment(ctx, "org", "repo", 1, "b")
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var methods []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				methods = append(methods, r.Method)
				mu.Unlock()
				switch {
				case strings.HasSuffix(r.URL.Path, "/actions/secrets/public-key"):
					key := base64.StdEncoding.EncodeToString(make([]byte, 32))
					_ = json.NewEncoder(w).Encode(map[string]string{"key_id": "k", "key": key})
				default:
					// Every write the guard lets through is not found, so the
					// variable path would fall back from PATCH to POST.
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			client := newTestClient(t, srv)

			var calls int
			err := tt.run(guardCtx(tt.refuseAfter, &calls), client)
			require.ErrorIs(t, err, stop)
			assert.Equal(t, tt.wantGuard, calls)
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, tt.wantMethods, methods, "no request follows the one the guard refused")
		})
	}
}

func TestWithRetryGuard_StopsCommitRetryDelay(t *testing.T) {
	c := &LiveClient{afterFunc: noWaitAfter}
	stop := errors.New("target replaced")
	ctx := forge.WithRetryGuard(context.Background(), func(context.Context) error { return stop })

	var runs int
	_, err := retryCommitOp(ctx, c, "commit", func() (bool, error) {
		runs++
		return false, forge.ErrNonFastForward
	})
	require.ErrorIs(t, err, stop)
	assert.Equal(t, 1, runs, "the op is not rerun after the guard refuses")
}

func TestCreateFileOnBranch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "PUT", r.Method)
		assert.Equal(t, "/repos/owner/repo/contents/path/to/file.txt", r.URL.Path)

		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		assert.Equal(t, "feature-branch", body["branch"])
		assert.Equal(t, "add file", body["message"])

		decoded, err := base64.StdEncoding.DecodeString(body["content"].(string))
		require.NoError(t, err)
		assert.Equal(t, "file contents", string(decoded))

		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.CreateFileOnBranch(context.Background(), "owner", "repo", "feature-branch", "path/to/file.txt", "add file", []byte("file contents"))
	require.NoError(t, err)
}

func TestNew(t *testing.T) {
	client := New("my-token")
	assert.Equal(t, "https://api.github.com", client.baseURL)
	assert.Equal(t, "my-token", client.token)
	assert.NotNil(t, client.http)
}

func TestWithBaseURL(t *testing.T) {
	client := New("token").WithBaseURL("https://custom.api.com/")
	// Trailing slash should be trimmed
	assert.Equal(t, "https://custom.api.com", client.baseURL)
}

func TestOrgSecretExists(t *testing.T) {
	t.Run("exists", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "GET", r.Method)
			assert.Equal(t, "/orgs/myorg/actions/secrets/TOKEN", r.URL.Path)
			json.NewEncoder(w).Encode(map[string]any{"name": "TOKEN"})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		exists, err := client.OrgSecretExists(context.Background(), "myorg", "TOKEN")
		require.NoError(t, err)
		assert.True(t, exists)
	})

	t.Run("not exists", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		exists, err := client.OrgSecretExists(context.Background(), "myorg", "MISSING")
		require.NoError(t, err)
		assert.False(t, exists)
	})
}

func TestDeleteOrgSecret(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "DELETE", r.Method)
			assert.Equal(t, "/orgs/myorg/actions/secrets/TOKEN", r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		err := client.DeleteOrgSecret(context.Background(), "myorg", "TOKEN")
		require.NoError(t, err)
	})

	t.Run("idempotent 404", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "DELETE", r.Method)
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		err := client.DeleteOrgSecret(context.Background(), "myorg", "ALREADY_GONE")
		require.NoError(t, err)
	})
}

func TestCreateOrUpdateOrgVariableAll_Create(t *testing.T) {
	callNum := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callNum++
		switch callNum {
		case 1:
			assert.Equal(t, "PATCH", r.Method)
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
		case 2:
			assert.Equal(t, "POST", r.Method)
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			assert.Equal(t, "FULLSEND_FOREIGN_E2E_REPOS", body["name"])
			assert.Equal(t, "fullsend-ai/fullsend", body["value"])
			assert.Equal(t, "all", body["visibility"])
			_, hasRepoIDs := body["selected_repository_ids"]
			assert.False(t, hasRepoIDs)
			w.WriteHeader(http.StatusCreated)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.CreateOrUpdateOrgVariableAll(context.Background(), "myorg", "FULLSEND_FOREIGN_E2E_REPOS", "fullsend-ai/fullsend")
	require.NoError(t, err)
}

func TestCreateOrUpdateOrgVariableAll_Update(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "PATCH", r.Method)
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		assert.Equal(t, "fullsend-ai/fullsend", body["value"])
		assert.Equal(t, "all", body["visibility"])
		_, hasRepoIDs := body["selected_repository_ids"]
		assert.False(t, hasRepoIDs)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.CreateOrUpdateOrgVariableAll(context.Background(), "myorg", "FULLSEND_FOREIGN_E2E_REPOS", "fullsend-ai/fullsend")
	require.NoError(t, err)
}

func TestGetOrgVariable(t *testing.T) {
	t.Run("exists", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "GET", r.Method)
			assert.Equal(t, "/orgs/myorg/actions/variables/DISPATCH_URL", r.URL.Path)
			json.NewEncoder(w).Encode(map[string]any{"name": "DISPATCH_URL", "value": "https://func.example.com"})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		value, exists, err := client.GetOrgVariable(context.Background(), "myorg", "DISPATCH_URL")
		require.NoError(t, err)
		assert.True(t, exists)
		assert.Equal(t, "https://func.example.com", value)
	})

	t.Run("not exists", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		value, exists, err := client.GetOrgVariable(context.Background(), "myorg", "MISSING")
		require.NoError(t, err)
		assert.False(t, exists)
		assert.Empty(t, value)
	})
}

func TestDeleteOrgVariable(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "DELETE", r.Method)
			assert.Equal(t, "/orgs/myorg/actions/variables/DISPATCH_URL", r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		err := client.DeleteOrgVariable(context.Background(), "myorg", "DISPATCH_URL")
		require.NoError(t, err)
	})

	t.Run("idempotent 404", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "DELETE", r.Method)
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		err := client.DeleteOrgVariable(context.Background(), "myorg", "ALREADY_GONE")
		require.NoError(t, err)
	})
}

func TestDeleteRepoVariable(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "DELETE", r.Method)
			assert.Equal(t, "/repos/myorg/myrepo/actions/variables/FULLSEND_PER_REPO_INSTALL", r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		err := client.DeleteRepoVariable(context.Background(), "myorg", "myrepo", "FULLSEND_PER_REPO_INSTALL")
		require.NoError(t, err)
	})

	t.Run("idempotent 404", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "DELETE", r.Method)
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		err := client.DeleteRepoVariable(context.Background(), "myorg", "myrepo", "ALREADY_GONE")
		require.NoError(t, err)
	})

	t.Run("unexpected status", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "DELETE", r.Method)
			w.WriteHeader(http.StatusForbidden)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		err := client.DeleteRepoVariable(context.Background(), "myorg", "myrepo", "VAR")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status")
	})
}

func TestListOrgRepos_Pagination(t *testing.T) {
	page := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page++
		switch page {
		case 1:
			// Return 100 repos (full page)
			repos := make([]map[string]any, 100)
			for i := range repos {
				repos[i] = map[string]any{
					"name":           fmt.Sprintf("repo-%d", i),
					"full_name":      fmt.Sprintf("org/repo-%d", i),
					"default_branch": "main",
					"private":        false,
					"archived":       false,
					"fork":           false,
				}
			}
			json.NewEncoder(w).Encode(repos)
		case 2:
			// Return 1 repo (partial page → stops pagination)
			json.NewEncoder(w).Encode([]map[string]any{
				{"name": "repo-100", "full_name": "org/repo-100", "default_branch": "main", "private": false, "archived": false, "fork": false},
			})
		default:
			t.Error("unexpected page request")
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	repos, err := client.ListOrgRepos(context.Background(), "org", false)
	require.NoError(t, err)
	assert.Len(t, repos, 101)
	assert.Equal(t, 2, page) // Should have made exactly 2 requests
}

func TestCreateOrUpdateFile_RetriesOn504(t *testing.T) {
	// 5xx is now retried at the do() level, so the PUT is retried
	// internally without re-running the GET.
	callNum := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callNum++
		switch {
		case callNum == 1:
			// GET for existing file — return 404 (file doesn't exist)
			assert.Equal(t, "GET", r.Method)
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
		case callNum == 2:
			// PUT — return 504 Gateway Timeout (do() will retry)
			assert.Equal(t, "PUT", r.Method)
			w.WriteHeader(http.StatusGatewayTimeout)
			json.NewEncoder(w).Encode(map[string]any{"message": "Gateway Timeout"})
		case callNum == 3:
			// do() retry: PUT — succeeds
			assert.Equal(t, "PUT", r.Method)
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{})
		default:
			t.Errorf("unexpected call %d", callNum)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.CreateOrUpdateFile(context.Background(), "owner", "repo", "test.txt", "add file", []byte("content"))
	require.NoError(t, err)
	assert.Equal(t, 3, callNum, "expected exactly 3 calls (GET, PUT fail, PUT retry succeed)")
}

func TestCreateOrUpdateFile_RetriesOnAll5xxCodes(t *testing.T) {
	// 5xx is retried at the do() level. The PUT fails once, do() retries,
	// and succeeds — without re-running the GET.
	for _, statusCode := range []int{
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
	} {
		t.Run(fmt.Sprintf("status_%d", statusCode), func(t *testing.T) {
			callNum := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				callNum++
				switch {
				case callNum == 1:
					// GET existing file — 404
					w.WriteHeader(http.StatusNotFound)
					json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
				case callNum == 2:
					// PUT — return 5xx (do() will retry)
					w.WriteHeader(statusCode)
					json.NewEncoder(w).Encode(map[string]any{"message": http.StatusText(statusCode)})
				case callNum == 3:
					// do() retry: PUT — succeeds
					w.WriteHeader(http.StatusCreated)
					json.NewEncoder(w).Encode(map[string]any{})
				}
			}))
			defer srv.Close()

			client := newTestClient(t, srv)
			err := client.CreateOrUpdateFile(context.Background(), "owner", "repo", "test.txt", "add", []byte("data"))
			require.NoError(t, err)
			assert.Equal(t, 3, callNum, "expected 3 calls (GET, PUT fail, PUT retry succeed) for %d", statusCode)
		})
	}
}

func TestCreateOrUpdateFile_NoRetryOnNon5xx(t *testing.T) {
	callNum := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callNum++
		switch {
		case callNum == 1:
			// GET existing file — 404
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
		case callNum == 2:
			// PUT — return 422 Unprocessable Entity (not retryable)
			w.WriteHeader(http.StatusUnprocessableEntity)
			json.NewEncoder(w).Encode(map[string]any{"message": "Validation Failed"})
		default:
			t.Errorf("unexpected call %d — should not have retried", callNum)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.CreateOrUpdateFile(context.Background(), "owner", "repo", "test.txt", "add", []byte("data"))
	require.Error(t, err)
	assert.Equal(t, 2, callNum, "should not retry on 422")
}

func TestCreateOrUpdateFile_MaxRetriesExceeded(t *testing.T) {
	// 5xx errors are retried at the do() level, not retryOnRepoRace.
	// With a persistent 504 on PUT, do() exhausts its 5 attempts and
	// returns immediately — retryOnRepoRace does not retry 5xx.
	callNum := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callNum++
		if r.Method == "GET" {
			// Always return 404 for the GET (file doesn't exist)
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
			return
		}
		// PUT always returns 504
		w.WriteHeader(http.StatusGatewayTimeout)
		json.NewEncoder(w).Encode(map[string]any{"message": "Gateway Timeout"})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.CreateOrUpdateFile(context.Background(), "owner", "repo", "test.txt", "add", []byte("data"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "retryable error after 5 attempts")
}

func TestIsTransientStatus(t *testing.T) {
	// After moving 5xx retry to isRetryable in do(), isTransientStatus
	// only covers race-condition statuses (404 async repo init, 409 ref conflict).
	transient := []int{404, 409}
	for _, code := range transient {
		assert.True(t, isTransientStatus(code), "expected %d to be transient", code)
	}

	nonTransient := []int{200, 201, 400, 401, 403, 422, 500, 502, 503, 504}
	for _, code := range nonTransient {
		assert.False(t, isTransientStatus(code), "expected %d to not be transient", code)
	}
}

func TestAPIError_IsTransient(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		code  int
		cause error
		want  bool
	}{
		{name: "429 rate limit", code: 429, want: true},
		{name: "429 backoff interrupted by cancellation", code: 429, cause: context.Canceled, want: false},
		{name: "429 backoff interrupted by deadline", code: 429, cause: context.DeadlineExceeded, want: false},
		{name: "500 internal server error", code: 500, want: true},
		{name: "502 bad gateway", code: 502, want: true},
		{name: "503 service unavailable", code: 503, want: true},
		{name: "504 gateway timeout", code: 504, want: true},
		{name: "200 OK", code: 200, want: false},
		{name: "401 unauthorized", code: 401, want: false},
		{name: "403 forbidden", code: 403, want: false},
		{name: "404 not found", code: 404, want: false},
		{name: "422 unprocessable entity", code: 422, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := &APIError{StatusCode: tt.code, Message: http.StatusText(tt.code), cause: tt.cause}
			assert.Equal(t, tt.want, err.IsTransient())
			assert.Equal(t, tt.want, forge.IsTransient(err))
		})
	}
}

func TestIsRetryable_PrimaryRateLimitAs403(t *testing.T) {
	// GitHub sometimes returns primary rate limits as 403 with body
	// containing "API rate limit exceeded" instead of 429. This must
	// be detected as retryable.
	body := `{"message":"API rate limit exceeded for user ID 12345."}`
	resp := &http.Response{
		StatusCode: http.StatusForbidden,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
	retryable, _ := isRetryable(resp)
	assert.True(t, retryable, "403 with 'API rate limit exceeded' should be retryable")
}

func TestIsRetryable_SubmittedTooQuickly403(t *testing.T) {
	// GitHub's content-creation throttle (e.g. on fork creation) is a 403
	// with neither a Retry-After header nor "rate limit" in the body.
	body := `{"message":"was submitted too quickly"}`
	resp := &http.Response{
		StatusCode: http.StatusForbidden,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
	retryable, _ := isRetryable(resp)
	assert.True(t, retryable, "403 with 'was submitted too quickly' should be retryable")
}

func TestIsRateLimitError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{
			name:     "primary rate limit as 403",
			err:      &APIError{StatusCode: 403, Message: "API rate limit exceeded for user ID 12345"},
			expected: true,
		},
		{
			name:     "secondary rate limit as 403",
			err:      &APIError{StatusCode: 403, Message: "You have exceeded a secondary rate limit"},
			expected: true,
		},
		{
			name:     "content-creation throttle as 403",
			err:      &APIError{StatusCode: 403, Message: "was submitted too quickly"},
			expected: true,
		},
		{
			name:     "429 too many requests",
			err:      &APIError{StatusCode: 429, Message: "rate limit exceeded"},
			expected: true,
		},
		{
			name:     "403 not rate limit",
			err:      &APIError{StatusCode: 403, Message: "Resource not accessible by integration"},
			expected: false,
		},
		{
			name:     "wrapped rate limit",
			err:      fmt.Errorf("create repo: %w", &APIError{StatusCode: 403, Message: "API rate limit exceeded"}),
			expected: true,
		},
		{
			name:     "non-API error",
			err:      fmt.Errorf("network error"),
			expected: false,
		},
		{
			name:     "nil error",
			err:      nil,
			expected: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, IsRateLimitError(tt.err))
		})
	}
}

func TestIsServerError(t *testing.T) {
	t.Parallel()

	serverGraphQL := &graphQLError{Message: "Something went wrong while executing your query on 2026-11-13T17:32:20Z. Please include `04B1:1E1739:4F83F3:FCF283:6AF7499B` when reporting this issue."}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "500 internal server error", err: &APIError{StatusCode: 500, Message: "boom"}, want: true},
		{name: "502 bad gateway", err: &APIError{StatusCode: 502, Message: "Bad Gateway"}, want: true},
		{name: "504 gateway timeout", err: &APIError{StatusCode: 504, Message: "Gateway Timeout"}, want: true},
		{name: "505 not in transient range", err: &APIError{StatusCode: 505, Message: "HTTP Version Not Supported"}, want: false},
		{name: "500 with context cause", err: &APIError{StatusCode: 500, Message: "boom", cause: context.DeadlineExceeded}, want: false},
		{name: "429 rate limit", err: &APIError{StatusCode: 429, Message: "too many requests"}, want: false},
		{name: "404 not found", err: &APIError{StatusCode: 404, Message: "Not Found"}, want: false},
		{name: "nil APIError", err: (*APIError)(nil), want: false},
		{name: "graphql generic server error", err: serverGraphQL, want: true},
		{name: "graphql generic server error with leading space", err: &graphQLError{Message: " " + serverGraphQL.Message}, want: true},
		{name: "graphql typed error with server message", err: &graphQLError{Type: "INTERNAL", Message: serverGraphQL.Message}, want: false},
		{name: "graphql forbidden", err: &graphQLError{Type: "FORBIDDEN", Message: "Resource not accessible by integration"}, want: false},
		{name: "graphql stale head", err: &graphQLError{Type: "STALE_DATA", Message: "Expected branch to point to \"abc123\" but it did not."}, want: false},
		{name: "graphql untyped other message", err: &graphQLError{Message: "Could not resolve to a Repository"}, want: false},
		{name: "nil graphQLError", err: (*graphQLError)(nil), want: false},
		{name: "wrapped 502 is not unwrapped", err: fmt.Errorf("get repo: %w", &APIError{StatusCode: 502}), want: false},
		{name: "wrapped graphql server error is not unwrapped", err: fmt.Errorf("create commit on branch: %w", serverGraphQL), want: false},
		{name: "plain error", err: errors.New("network error"), want: false},
		{name: "nil", err: nil, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, IsServerError(tt.err))
		})
	}
}

func TestIsRetryable_403NotRateLimit(t *testing.T) {
	// A 403 that is NOT a rate limit (e.g. insufficient permissions)
	// should not be retryable.
	body := `{"message":"Resource not accessible by integration"}`
	resp := &http.Response{
		StatusCode: http.StatusForbidden,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
	retryable, returnedBody := isRetryable(resp)
	assert.False(t, retryable, "403 without rate limit text should not be retryable")
	assert.NotNil(t, returnedBody, "body should be returned for non-rate-limit 403")
}

func TestIsRetryable_ServerErrors(t *testing.T) {
	for _, code := range []int{500, 502, 503, 504} {
		resp := &http.Response{
			StatusCode: code,
			Body:       http.NoBody,
		}
		retryable, _ := isRetryable(resp)
		assert.True(t, retryable, "expected %d to be retryable", code)
	}
}

func TestClientTimeoutIs60s(t *testing.T) {
	c := New("test-token")
	assert.Equal(t, 60*time.Second, c.http.Timeout)
}

func TestDoRetriesOnTimeout(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n <= 2 {
			// Sleep longer than the client timeout to trigger a timeout error.
			time.Sleep(200 * time.Millisecond)
			return
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, `{"ok":true}`)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	client.http.Timeout = 50 * time.Millisecond

	resp, err := client.do(context.Background(), http.MethodGet, "/test", nil)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, int32(3), attempts.Load(), "expected 3 attempts (2 timeouts + 1 success)")
}

func TestDoRetriesOnTimeout_Exhausted(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		// Always sleep longer than the client timeout.
		time.Sleep(200 * time.Millisecond)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	client.http.Timeout = 50 * time.Millisecond

	_, err := client.do(context.Background(), http.MethodGet, "/test", nil)
	require.Error(t, err)
	assert.Equal(t, int32(maxRetries), attempts.Load(), "expected all retry attempts to be used")
	// The behaviour suite matches this text to classify a failed
	// `github setup` (githubSetupTransientSignatures).
	assert.Regexp(t, `^http GET /test: .*\(Client\.Timeout exceeded while awaiting headers\) \(after 5 attempts\)$`, err.Error())
}

// The behaviour suite matches these texts to classify a failed `github setup`
// (githubSetupTransientSignatures), and its tests use copies of them.
func TestSetupErrorTexts(t *testing.T) {
	t.Run("graphql timeout names the full URL", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			time.Sleep(200 * time.Millisecond)
		}))
		defer srv.Close()
		client := newTestClient(t, srv)
		client.http.Timeout = 50 * time.Millisecond

		_, err := client.createCommitOnBranch(context.Background(), "org", "repo", "main", "abc123", "msg", regularFile, nil)
		require.Error(t, err)
		assert.Regexp(t, `^create commit on branch: http POST http://[^ ]+/graphql: .*\(Client\.Timeout exceeded while awaiting headers\) \(after 5 attempts\)$`, err.Error())
	})

	t.Run("404 on a new repository", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":"Not Found"}`)
		}))
		defer srv.Close()
		client := newTestClient(t, srv)

		err := client.CreateOrUpdateRepoVariable(context.Background(), "org", "repo", "MY_VAR", "v")
		assert.EqualError(t, err, "create variable MY_VAR: github api: 404 Not Found")
		err = client.CreateRepoSecret(context.Background(), "org", "repo", "MY_SECRET", "v")
		assert.EqualError(t, err, "get public key: github api: 404 Not Found")
	})
}

func TestDoDoesNotRetryOnCallerContextCancel(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		// Sleep longer than the client timeout.
		time.Sleep(200 * time.Millisecond)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	client.http.Timeout = 50 * time.Millisecond

	// Use a context that will be cancelled before the client timeout fires.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	_, err := client.do(ctx, http.MethodGet, "/test", nil)
	require.Error(t, err)
	// Should not retry — the caller's context was cancelled.
	assert.Equal(t, int32(1), attempts.Load(), "should not retry when caller context is cancelled")
}

func TestIsTimeoutError(t *testing.T) {
	// Create an already-cancelled context for testing the context guard.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{
			name: "nil error",
			ctx:  context.Background(),
			err:  nil,
			want: false,
		},
		{
			name: "generic error",
			ctx:  context.Background(),
			err:  fmt.Errorf("connection refused"),
			want: false,
		},
		{
			name: "context.DeadlineExceeded with active context",
			ctx:  context.Background(),
			err:  context.DeadlineExceeded,
			want: true,
		},
		{
			name: "context.DeadlineExceeded with cancelled context",
			ctx:  cancelledCtx,
			err:  context.DeadlineExceeded,
			want: false,
		},
		{
			name: "wrapped context.DeadlineExceeded with cancelled context",
			ctx:  cancelledCtx,
			err:  fmt.Errorf("request failed: %w", context.DeadlineExceeded),
			want: false,
		},
		{
			name: "context.Canceled with active context",
			ctx:  context.Background(),
			err:  context.Canceled,
			want: false,
		},
		{
			name: "context.Canceled with cancelled context",
			ctx:  cancelledCtx,
			err:  context.Canceled,
			want: false,
		},
		{
			name: "timeout error with cancelled context returns false",
			ctx:  cancelledCtx,
			err:  context.DeadlineExceeded,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isTimeoutError(tt.ctx, tt.err))
		})
	}
}

func TestDo_RetriesOnServerError(t *testing.T) {
	attempt := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt++
		if attempt == 1 {
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprintln(w, `{"message":"Bad Gateway"}`)
			return
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, `{"ok":true}`)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	resp, err := client.get(context.Background(), "/test")
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, 2, attempt, "expected exactly 2 attempts (1 retry)")
}

func TestDo_MaxRetries5(t *testing.T) {
	// do() should attempt up to 5 times before giving up on retryable errors.
	attempt := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt++
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprintln(w, `{"message":"Bad Gateway"}`)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.get(context.Background(), "/test")
	require.Error(t, err)
	assert.Equal(t, 5, attempt, "expected 5 attempts total")
	assert.Contains(t, err.Error(), "retryable error after 5 attempts")
}

func TestRetryDelay_HasJitter(t *testing.T) {
	// retryDelay should add jitter so that repeated calls with the same
	// inputs produce varying delays, preventing thundering-herd effects.
	resp := &http.Response{
		StatusCode: http.StatusBadGateway,
		Header:     http.Header{},
	}

	seen := make(map[time.Duration]bool)
	for range 50 {
		d := retryDelay(resp, 2) // attempt 2 → base 4s
		seen[d] = true
	}
	assert.Greater(t, len(seen), 1, "retryDelay should produce varying results due to jitter")
}

func TestRetryDelay_SecondaryRateLimit_HasJitter(t *testing.T) {
	origBackoff := secondaryRateLimitBackoff
	defer func() { secondaryRateLimitBackoff = origBackoff }()
	secondaryRateLimitBackoff = 100 * time.Millisecond

	resp := &http.Response{
		StatusCode: http.StatusForbidden,
		Header:     http.Header{},
	}

	seen := make(map[time.Duration]bool)
	for range 50 {
		d := retryDelay(resp, 1)
		seen[d] = true
	}
	assert.Greater(t, len(seen), 1, "secondary rate limit retryDelay should have jitter")
}

func TestRetryDelay_RespectsRetryAfterHeader(t *testing.T) {
	// When Retry-After header is present, jitter should NOT apply —
	// the server told us exactly how long to wait.
	resp := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Retry-After": []string{"30"}},
	}

	for range 10 {
		d := retryDelay(resp, 0)
		assert.Equal(t, 30*time.Second, d, "Retry-After should be used exactly, no jitter")
	}
}

func TestBlobSHA(t *testing.T) {
	// printf "blob 5\0hello" | sha1sum
	got := blobSHA([]byte("hello"))
	assert.Equal(t, "b6fc4c620b67d95f953a5c1c1230aaab5db5a1b0", got)

	// echo -n "" | git hash-object --stdin
	got = blobSHA([]byte{})
	assert.Equal(t, "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391", got)
}

func TestBlobSHAFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hello")
	require.NoError(t, os.WriteFile(path, []byte("hello"), 0o644))
	got, err := blobSHAFile(path)
	require.NoError(t, err)
	assert.Equal(t, blobSHA([]byte("hello")), got)

	_, err = blobSHAFile(filepath.Join(dir, "missing"))
	require.Error(t, err)
}

func TestCommitFiles_AllNew(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)

		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})

		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{
				"object": map[string]string{"sha": "abc123"},
			})

		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/abc123":
			json.NewEncoder(w).Encode(map[string]any{
				"tree": map[string]string{"sha": "tree000"},
			})

		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/trees/tree000":
			json.NewEncoder(w).Encode(map[string]any{
				"tree":      []any{},
				"truncated": false,
			})

		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/trees":
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			assert.Equal(t, "tree000", body["base_tree"])
			entries := body["tree"].([]any)
			assert.Len(t, entries, 2)
			for _, raw := range entries {
				entry := raw.(map[string]any)
				assert.NotContains(t, entry, "encoding")
				assert.IsType(t, "", entry["content"])
			}

			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newtree"})

		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/commits":
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			assert.Equal(t, "newtree", body["tree"])
			assert.Equal(t, []any{"abc123"}, body["parents"])

			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newcommit"})

		case r.Method == "PATCH" && r.URL.Path == "/repos/org/repo/git/refs/heads/main":
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			assert.Equal(t, "newcommit", body["sha"])
			json.NewEncoder(w).Encode(map[string]any{})

		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	files := []forge.TreeFile{
		{Path: "file1.txt", Content: []byte("content1"), Mode: "100644"},
		{Path: "scripts/run.sh", Content: []byte("#!/bin/bash"), Mode: "100755"},
	}
	committed, err := client.CommitFiles(context.Background(), "org", "repo", "test commit", files)
	require.NoError(t, err)
	assert.True(t, committed)
}

func TestCommitFiles_BinaryUsesBlobAPI(t *testing.T) {
	binaryContent := []byte{0x7f, 0x45, 0x4c, 0x46, 0xff, 0xfe, 0x00}
	blobSHAValue := blobSHA(binaryContent)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "abc123"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/abc123":
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree000"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/trees/tree000":
			json.NewEncoder(w).Encode(map[string]any{"tree": []any{}, "truncated": false})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/blobs":
			var body map[string]string
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, "base64", body["encoding"])
			decoded, err := base64.StdEncoding.DecodeString(body["content"])
			require.NoError(t, err)
			assert.Equal(t, binaryContent, decoded)
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": blobSHAValue})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/trees":
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			entries := body["tree"].([]any)
			require.Len(t, entries, 1)
			entry := entries[0].(map[string]any)
			assert.Equal(t, blobSHAValue, entry["sha"])
			assert.NotContains(t, entry, "content")
			assert.NotContains(t, entry, "encoding")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newtree"})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/commits":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newcommit"})
		case r.Method == "PATCH" && r.URL.Path == "/repos/org/repo/git/refs/heads/main":
			json.NewEncoder(w).Encode(map[string]any{})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	committed, err := client.CommitFiles(context.Background(), "org", "repo", "vendor binary", []forge.TreeFile{
		{Path: "bin/fullsend", Content: binaryContent, Mode: "100755"},
	})
	require.NoError(t, err)
	assert.True(t, committed)
}

func TestCommitFiles_LocalPathUsesBlobAPI(t *testing.T) {
	binaryContent := []byte{0x7f, 0x45, 0x4c, 0x46, 0xff, 0xfe, 0x00}
	blobSHAValue := blobSHA(binaryContent)
	dir := t.TempDir()
	binPath := filepath.Join(dir, "fullsend")
	require.NoError(t, os.WriteFile(binPath, binaryContent, 0o755))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "abc123"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/abc123":
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree000"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/trees/tree000":
			json.NewEncoder(w).Encode(map[string]any{"tree": []any{}, "truncated": false})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/blobs":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode blob body: %v", err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			assert.Equal(t, "base64", body["encoding"])
			decoded, err := base64.StdEncoding.DecodeString(body["content"])
			if err != nil {
				t.Errorf("decode blob content: %v", err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			assert.Equal(t, binaryContent, decoded)
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": blobSHAValue})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/trees":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode tree body: %v", err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			entries, _ := body["tree"].([]any)
			if len(entries) != 1 {
				t.Errorf("expected 1 tree entry, got %d", len(entries))
				http.Error(w, "unexpected tree entries", http.StatusBadRequest)
				return
			}
			entry, _ := entries[0].(map[string]any)
			assert.Equal(t, blobSHAValue, entry["sha"])
			assert.NotContains(t, entry, "content")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newtree"})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/commits":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newcommit"})
		case r.Method == "PATCH" && r.URL.Path == "/repos/org/repo/git/refs/heads/main":
			json.NewEncoder(w).Encode(map[string]any{})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	committed, err := client.CommitFiles(context.Background(), "org", "repo", "vendor binary", []forge.TreeFile{
		{Path: "bin/fullsend", LocalPath: binPath, Mode: "100755"},
	})
	require.NoError(t, err)
	assert.True(t, committed)
}

func TestCommitFiles_LocalPathUnchanged(t *testing.T) {
	content := []byte{0x7f, 0x45, 0x4c, 0x46, 0x00}
	existingSHA := blobSHA(content)
	dir := t.TempDir()
	binPath := filepath.Join(dir, "fullsend")
	require.NoError(t, os.WriteFile(binPath, content, 0o755))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "abc123"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/abc123":
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree000"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/trees/tree000":
			json.NewEncoder(w).Encode(map[string]any{
				"tree": []map[string]string{
					{"path": "bin/fullsend", "mode": "100755", "sha": existingSHA},
				},
				"truncated": false,
			})
		default:
			t.Errorf("unexpected request: %s %s (should not create blob/tree/commit)", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	committed, err := client.CommitFiles(context.Background(), "org", "repo", "no-op", []forge.TreeFile{
		{Path: "bin/fullsend", LocalPath: binPath, Mode: "100755"},
	})
	require.NoError(t, err)
	assert.False(t, committed)
}

func TestCommitFiles_LocalPathMissing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "abc123"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/abc123":
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree000"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/trees/tree000":
			json.NewEncoder(w).Encode(map[string]any{"tree": []any{}, "truncated": false})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.CommitFiles(context.Background(), "org", "repo", "msg", []forge.TreeFile{
		{Path: "bin/fullsend", LocalPath: filepath.Join(t.TempDir(), "missing"), Mode: "100755"},
	})
	require.Error(t, err)
}

func TestCommitFiles_LocalPathBlobError(t *testing.T) {
	content := []byte{0x7f, 0x45, 0x4c, 0x46, 0xff}
	dir := t.TempDir()
	binPath := filepath.Join(dir, "fullsend")
	require.NoError(t, os.WriteFile(binPath, content, 0o755))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "abc123"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/abc123":
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree000"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/trees/tree000":
			json.NewEncoder(w).Encode(map[string]any{"tree": []any{}, "truncated": false})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/blobs":
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"message": "blob failed"})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.CommitFiles(context.Background(), "org", "repo", "vendor binary", []forge.TreeFile{
		{Path: "bin/fullsend", LocalPath: binPath, Mode: "100755"},
	})
	require.Error(t, err)
}

func TestCommitFiles_LocalPathBlobDecodeError(t *testing.T) {
	content := []byte{0x7f, 0x45, 0x4c, 0x46, 0xff}
	dir := t.TempDir()
	binPath := filepath.Join(dir, "fullsend")
	require.NoError(t, os.WriteFile(binPath, content, 0o755))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "abc123"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/abc123":
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree000"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/trees/tree000":
			json.NewEncoder(w).Encode(map[string]any{"tree": []any{}, "truncated": false})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/blobs":
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte("not-json"))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.CommitFiles(context.Background(), "org", "repo", "vendor binary", []forge.TreeFile{
		{Path: "bin/fullsend", LocalPath: binPath, Mode: "100755"},
	})
	require.Error(t, err)
}

func TestCommitFiles_AllUnchanged(t *testing.T) {
	content := []byte("existing content")
	existingSHA := blobSHA(content)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})

		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{
				"object": map[string]string{"sha": "abc123"},
			})

		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/abc123":
			json.NewEncoder(w).Encode(map[string]any{
				"tree": map[string]string{"sha": "tree000"},
			})

		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/trees/tree000":
			json.NewEncoder(w).Encode(map[string]any{
				"tree": []map[string]string{
					{"path": "file.txt", "mode": "100644", "sha": existingSHA},
				},
				"truncated": false,
			})

		default:
			t.Errorf("unexpected request: %s %s (should not create tree/commit)", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	files := []forge.TreeFile{
		{Path: "file.txt", Content: content, Mode: "100644"},
	}
	committed, err := client.CommitFiles(context.Background(), "org", "repo", "no-op", files)
	require.NoError(t, err)
	assert.False(t, committed)
}

func TestCommitFiles_ModeChange(t *testing.T) {
	content := []byte("#!/bin/bash\necho hello")
	existingSHA := blobSHA(content)

	var treeCreated bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})

		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{
				"object": map[string]string{"sha": "abc123"},
			})

		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/abc123":
			json.NewEncoder(w).Encode(map[string]any{
				"tree": map[string]string{"sha": "tree000"},
			})

		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/trees/tree000":
			json.NewEncoder(w).Encode(map[string]any{
				"tree": []map[string]string{
					{"path": "scripts/run.sh", "mode": "100644", "sha": existingSHA},
				},
				"truncated": false,
			})

		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/trees":
			treeCreated = true
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			entries := body["tree"].([]any)
			require.Len(t, entries, 1)
			entry := entries[0].(map[string]any)
			assert.Equal(t, "100755", entry["mode"])

			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newtree"})

		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/commits":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newcommit"})

		case r.Method == "PATCH" && r.URL.Path == "/repos/org/repo/git/refs/heads/main":
			json.NewEncoder(w).Encode(map[string]any{})

		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	files := []forge.TreeFile{
		{Path: "scripts/run.sh", Content: content, Mode: "100755"},
	}
	committed, err := client.CommitFiles(context.Background(), "org", "repo", "fix modes", files)
	require.NoError(t, err)
	assert.True(t, committed)
	assert.True(t, treeCreated, "should create tree for mode change")
}

func TestCommitFiles_Empty(t *testing.T) {
	client := New("token")
	committed, err := client.CommitFiles(context.Background(), "org", "repo", "msg", nil)
	require.NoError(t, err)
	assert.False(t, committed)
}

func TestCommitFiles_RetriesTransientGetCommit404(t *testing.T) {
	const failCount = 2
	commitGets := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{
				"object": map[string]string{"sha": "abc123"},
			})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/abc123":
			commitGets++
			if commitGets <= failCount {
				w.WriteHeader(http.StatusNotFound)
				json.NewEncoder(w).Encode(map[string]string{"message": "Not Found"})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"tree": map[string]string{"sha": "tree000"},
			})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/trees/tree000":
			json.NewEncoder(w).Encode(map[string]any{
				"tree":      []any{},
				"truncated": false,
			})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/trees":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newtree"})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/commits":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newcommit"})
		case r.Method == "PATCH" && r.URL.Path == "/repos/org/repo/git/refs/heads/main":
			json.NewEncoder(w).Encode(map[string]any{})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	committed, err := client.CommitFiles(context.Background(), "org", "repo", "msg", []forge.TreeFile{
		// Mode 100755 pins the Git Data REST path (see usesGitDataPath).
		{Path: "file.sh", Content: []byte("content"), Mode: "100755"},
	})
	require.NoError(t, err)
	assert.True(t, committed)
	assert.Equal(t, failCount+1, commitGets, "get commit should retry the transient 404s then succeed")
}

func TestCommitFiles_NoRetryOnNonTransientGetCommitError(t *testing.T) {
	commitGets := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{
				"object": map[string]string{"sha": "abc123"},
			})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/abc123":
			commitGets++
			w.WriteHeader(http.StatusUnprocessableEntity)
			json.NewEncoder(w).Encode(map[string]string{"message": "Validation Failed"})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.CommitFiles(context.Background(), "org", "repo", "msg", []forge.TreeFile{
		{Path: "file.txt", Content: []byte("content"), Mode: "100644"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "get commit")
	assert.Equal(t, 1, commitGets, "non-transient get commit errors must not retry")
}

func TestListRepositoryFiles_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "commit-sha"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/commit-sha":
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree-sha"}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/org/repo/git/trees/tree-sha"):
			assert.Contains(t, r.URL.RawQuery, "recursive=1")
			json.NewEncoder(w).Encode(map[string]any{
				"tree": []map[string]string{
					{"path": "cmd/main.go", "type": "blob"},
					{"path": "internal", "type": "tree"},
					{"path": "internal/handler.go", "type": "blob"},
					{"path": "README.md", "type": "blob"},
				},
				"truncated": false,
			})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	paths, err := client.ListRepositoryFiles(context.Background(), "org", "repo")
	require.NoError(t, err)
	assert.Equal(t, []string{"cmd/main.go", "internal/handler.go", "README.md"}, paths)
}

func TestListRepositoryFiles_Truncated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "commit-sha"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/commit-sha":
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree-sha"}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/org/repo/git/trees/tree-sha"):
			json.NewEncoder(w).Encode(map[string]any{
				"tree":      []map[string]string{{"path": "a.go", "type": "blob"}},
				"truncated": true,
			})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListRepositoryFiles(context.Background(), "org", "repo")
	require.Error(t, err)
	assert.ErrorIs(t, err, forge.ErrTreeTruncated)
}

func TestListRepositoryFiles_RepoNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"message": "Not Found"})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListRepositoryFiles(context.Background(), "org", "missing")
	require.Error(t, err)
	assert.ErrorIs(t, err, forge.ErrNotFound)
}

func TestListRepositoryFiles_EmptyRepo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/empty":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/empty/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "commit-sha"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/empty/git/commits/commit-sha":
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree-sha"}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/org/empty/git/trees/tree-sha"):
			json.NewEncoder(w).Encode(map[string]any{
				"tree":      []map[string]string{},
				"truncated": false,
			})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	paths, err := client.ListRepositoryFiles(context.Background(), "org", "empty")
	require.NoError(t, err)
	assert.Empty(t, paths)
}

func TestListRepositoryFiles_RefError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]string{"message": "Not Found"})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListRepositoryFiles(context.Background(), "org", "repo")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "get branch ref")
}

func TestListRepositoryFiles_CommitError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "commit-sha"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/commit-sha":
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"message": "Internal Server Error"})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListRepositoryFiles(context.Background(), "org", "repo")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "get commit")
}

func TestListRepositoryFiles_TreeFetchError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "commit-sha"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/commit-sha":
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree-sha"}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/org/repo/git/trees/tree-sha"):
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"message": "Internal Server Error"})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListRepositoryFiles(context.Background(), "org", "repo")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "get tree")
}

func TestDeleteFiles_Empty(t *testing.T) {
	client := New("token")
	deleted, err := client.DeleteFiles(context.Background(), "org", "repo", "msg", nil)
	require.NoError(t, err)
	assert.Equal(t, 0, deleted)
}

func TestDeleteFiles_Atomic(t *testing.T) {
	var mutationSeen bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "commit"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/commit":
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree"}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/org/repo/git/trees/tree"):
			json.NewEncoder(w).Encode(map[string]any{
				"tree": []map[string]string{
					{"path": "bin/fullsend", "sha": "abc", "mode": "100755"},
					{"path": ".defaults/action.yml", "sha": "def", "mode": "100644"},
				},
				"truncated": false,
			})
		case r.Method == "POST" && r.URL.Path == "/graphql":
			// Deletions always take the signed createCommitOnBranch path;
			// the missing path must have been filtered out beforehand.
			mutationSeen = true
			var body struct {
				Variables struct {
					Input struct {
						ExpectedHeadOid string `json:"expectedHeadOid"`
						FileChanges     struct {
							Additions []map[string]string `json:"additions"`
							Deletions []map[string]string `json:"deletions"`
						} `json:"fileChanges"`
					} `json:"input"`
				} `json:"variables"`
			}
			// assert, not require: this runs on the server goroutine.
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			assert.Equal(t, "commit", body.Variables.Input.ExpectedHeadOid)
			assert.Empty(t, body.Variables.Input.FileChanges.Additions)
			assert.Equal(t, []map[string]string{{"path": "bin/fullsend"}, {"path": ".defaults/action.yml"}},
				body.Variables.Input.FileChanges.Deletions)
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"createCommitOnBranch": map[string]any{"commit": map[string]string{"oid": "newcommit"}},
			}})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	deleted, err := client.DeleteFiles(context.Background(), "org", "repo", "remove stale", []string{
		"bin/fullsend",
		".defaults/action.yml",
		"missing.yml",
	})
	require.NoError(t, err)
	assert.Equal(t, 2, deleted)
	assert.True(t, mutationSeen)
}

func TestGetIssueComment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/repos/org/repo/issues/comments/42", r.URL.Path)
		json.NewEncoder(w).Encode(map[string]any{
			"id":         42,
			"node_id":    "IC_42",
			"html_url":   "https://github.com/org/repo/issues/1#issuecomment-42",
			"issue_url":  "https://api.github.com/repos/org/repo/issues/7",
			"body":       "playback-current: 3",
			"user":       map[string]string{"login": "fullsend-bot"},
			"created_at": "2026-01-01T00:00:00Z",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	comment, err := client.GetIssueComment(context.Background(), "org", "repo", 42)
	require.NoError(t, err)
	assert.Equal(t, 42, comment.ID)
	assert.Equal(t, "IC_42", comment.NodeID)
	assert.Equal(t, "playback-current: 3", comment.Body)
	assert.Equal(t, "fullsend-bot", comment.Author)
	assert.Equal(t, 7, comment.IssueNumber)
}

func TestGetIssueComment_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"message": "Not Found"})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.GetIssueComment(context.Background(), "org", "repo", 42)
	require.Error(t, err)
	assert.True(t, forge.IsNotFound(err))
}

func TestGetIssueComment_DecodeError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("{not valid json"))
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.GetIssueComment(context.Background(), "org", "repo", 42)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "decode issue comment")
}

// TestGetIssueComment_EscapesOwnerAndRepo guards against a crafted owner
// or repo value redirecting the request to a different path or smuggling
// query data (e.g. an unescaped "?" terminating the path early). Both
// fields are exercised independently.
func TestGetIssueComment_EscapesOwnerAndRepo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/repos/org%3Fevil/repo/issues/comments/42", r.URL.EscapedPath())
		assert.Empty(t, r.URL.RawQuery, "a stray delimiter in owner must not start a query string")
		json.NewEncoder(w).Encode(map[string]any{"id": 42, "body": "ok"})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.GetIssueComment(context.Background(), "org?evil", "repo", 42)
	require.NoError(t, err)
}

func TestGetIssueComment_EscapesRepoField(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/repos/org/repo%3Fx=/issues/comments/42", r.URL.EscapedPath())
		assert.Empty(t, r.URL.RawQuery, "a stray delimiter in repo must not start a query string")
		json.NewEncoder(w).Encode(map[string]any{"id": 42, "body": "ok"})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.GetIssueComment(context.Background(), "org", "repo?x=", 42)
	require.NoError(t, err)
}

// TestUpdateIssueComment_EscapesOwnerAndRepo is UpdateIssueComment's
// counterpart to TestGetIssueComment_EscapesOwnerAndRepo.
func TestUpdateIssueComment_EscapesOwnerAndRepo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "PATCH", r.Method)
		assert.Equal(t, "/repos/org%3Fevil/repo%3Fx=/issues/comments/42", r.URL.EscapedPath())
		assert.Empty(t, r.URL.RawQuery, "a stray delimiter in owner/repo must not start a query string")
		json.NewEncoder(w).Encode(map[string]any{"id": 42, "body": "updated"})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.UpdateIssueComment(context.Background(), "org?evil", "repo?x=", 42, "updated")
	require.NoError(t, err)
}

func TestDeleteIssueComment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "DELETE", r.Method)
		assert.Equal(t, "/repos/org/repo/issues/comments/42", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	err := client.DeleteIssueComment(context.Background(), "org", "repo", 42)
	require.NoError(t, err)
}

func TestListOrgVariables(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/orgs/myorg/actions/variables", r.URL.Path)
		json.NewEncoder(w).Encode(map[string]any{
			"total_count": 2,
			"variables": []map[string]string{
				{"name": "FULLSEND_FOREIGN_E2E_REPOS", "value": "fullsend-ai"},
				{"name": "OTHER", "value": "x"},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	vars, err := client.ListOrgVariables(context.Background(), "myorg")
	require.NoError(t, err)
	require.Len(t, vars, 2)
}

func TestListInheritedRepoVariables(t *testing.T) {
	pages := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/repos/myorg/myrepo/actions/organization-variables", r.URL.Path)
		pages++
		vars := []map[string]string{{"name": "A", "value": "1"}}
		if r.URL.Query().Get("page") == "2" {
			vars = []map[string]string{{"name": "B", "value": "2"}}
		}
		json.NewEncoder(w).Encode(map[string]any{"total_count": 2, "variables": vars})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	vars, err := client.ListInheritedRepoVariables(context.Background(), "myorg", "myrepo")
	require.NoError(t, err)
	nonblank := true
	assert.Equal(t, []forge.OrgVariable{{Name: "A", Value: "1", NonBlank: &nonblank}, {Name: "B", Value: "2", NonBlank: &nonblank}}, vars)
	assert.Equal(t, 2, pages)
}

func TestListInheritedRepoVariables_Error(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	_, err := newTestClient(t, srv).ListInheritedRepoVariables(context.Background(), "myorg", "myrepo")
	require.Error(t, err)
	assert.True(t, forge.IsForbidden(err))
}

func TestListInheritedRepoVariables_PersonalRepository(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		ownerBody  string
		ownerError int
		wantEmpty  bool
	}{
		{name: "personal owner", status: 422, ownerBody: `{"owner":{"login":"alice","type":"User"}}`, wantEmpty: true},
		{name: "organization owner", status: 422, ownerBody: `{"owner":{"login":"alice","type":"Organization"}}`},
		{name: "unknown owner", status: 422, ownerBody: `{"owner":{"login":"alice"}}`},
		{name: "different owner", status: 422, ownerBody: `{"owner":{"login":"other","type":"User"}}`},
		{name: "malformed metadata", status: 422, ownerBody: `{`},
		{name: "metadata unavailable", status: 422, ownerError: http.StatusForbidden},
		{name: "forbidden is not empty", status: http.StatusForbidden},
		{name: "not found is not empty", status: http.StatusNotFound},
		{name: "server error is not empty", status: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var variableCalls, ownerCalls int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/alice/repo/actions/organization-variables":
					variableCalls++
					w.WriteHeader(tc.status)
				case "/repos/alice/repo":
					ownerCalls++
					if tc.ownerError != 0 {
						w.WriteHeader(tc.ownerError)
						return
					}
					fmt.Fprint(w, tc.ownerBody)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			vars, err := newTestClient(t, srv).ListInheritedRepoVariables(context.Background(), "alice", "repo")
			assert.Positive(t, variableCalls)
			if tc.status == http.StatusUnprocessableEntity {
				assert.Equal(t, 1, ownerCalls)
			} else {
				assert.Zero(t, ownerCalls)
			}
			if tc.wantEmpty {
				require.NoError(t, err)
				assert.Empty(t, vars)
			} else {
				require.Error(t, err)
				assert.Nil(t, vars)
			}
		})
	}
}

func TestListInheritedRepoVariables_LaterPage422(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		assert.Equal(t, "/repos/org/repo/actions/organization-variables", r.URL.Path)
		if r.URL.Query().Get("page") == "1" {
			fmt.Fprint(w, `{"total_count":2,"variables":[{"name":"A","value":"1"}]}`)
			return
		}
		w.WriteHeader(http.StatusUnprocessableEntity)
	}))
	defer srv.Close()

	vars, err := newTestClient(t, srv).ListInheritedRepoVariables(context.Background(), "org", "repo")
	require.Error(t, err)
	assert.Nil(t, vars)
	assert.Equal(t, 2, calls)
}

func TestGetIssue(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/repos/org/repo/issues/7", r.URL.Path)
		json.NewEncoder(w).Encode(map[string]any{
			"number":       7,
			"title":        "Bug",
			"body":         "details",
			"html_url":     "https://github.com/org/repo/issues/7",
			"labels":       []map[string]string{{"name": "ready-to-code"}},
			"state":        "closed",
			"state_reason": "not_planned",
			"created_at":   "2026-11-14T00:05:58Z",
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	issue, err := client.GetIssue(context.Background(), "org", "repo", 7)
	require.NoError(t, err)
	assert.Equal(t, 7, issue.Number)
	assert.Equal(t, []string{"ready-to-code"}, issue.Labels)
	assert.Equal(t, "closed", issue.State)
	assert.Equal(t, "not_planned", issue.StateReason)
	assert.Equal(t, "2026-11-14T00:05:58Z", issue.CreatedAt)
}

func TestListRecentWorkflowRuns(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/repos/org/repo/actions/runs", r.URL.Path)
		assert.Equal(t, "20", r.URL.Query().Get("per_page"))
		json.NewEncoder(w).Encode(map[string]any{
			"workflow_runs": []map[string]any{
				{
					"id": 99, "name": "Triage Agent", "event": "issue_comment",
					"status": "completed", "conclusion": "success", "html_url": "https://example/run/99",
					"created_at": "2024-01-01T00:00:00Z", "path": ".github/workflows/triage.yml",
				},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	runs, err := client.ListRecentWorkflowRuns(context.Background(), "org", "repo", 20)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, "Triage Agent", runs[0].Name)
	assert.Equal(t, "issue_comment", runs[0].Event)
	assert.Equal(t, ".github/workflows/triage.yml", runs[0].Path)
}

func TestListWorkflowRuns_IncludesEvent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/repos/org/repo/actions/workflows/fullsend.yaml/runs", r.URL.Path)
		json.NewEncoder(w).Encode(map[string]any{
			"workflow_runs": []map[string]any{
				{
					"id": 7, "name": "fullsend", "event": "issues",
					"status": "completed", "conclusion": "success",
					"html_url": "https://example/run/7", "created_at": "2024-01-01T00:00:00Z",
				},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	runs, err := client.ListWorkflowRuns(context.Background(), "org", "repo", "fullsend.yaml")
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, "issues", runs[0].Event)
}

// TestListWorkflowRunsSince_PaginatesBeyondFirstPage is a regression test
// (#7996 review): ListWorkflowRuns's live implementation requests only
// per_page=10 with no pagination, so an eligible run older than the ten
// newest runs would never be seen — e.g. by harnessRoundPollOnce's
// earliest-round selection. ListWorkflowRunsSince must instead keep
// paginating (ordered newest-first) until it reaches a run older than the
// since boundary, so a run far older than a single page is still returned.
func TestListWorkflowRunsSince_PaginatesBeyondFirstPage(t *testing.T) {
	since := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	var pageRequests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pageRequests = append(pageRequests, r.URL.RawQuery)
		switch r.URL.Query().Get("page") {
		case "1":
			// A full page of 100 runs, all newer than the boundary — this
			// is more than ListWorkflowRuns's old per_page=10 cap ever saw.
			runs := make([]map[string]any, 100)
			for i := range runs {
				runs[i] = map[string]any{
					"id": 300 - i, "name": "fullsend", "event": "issues",
					"status": "completed", "conclusion": "success",
					"html_url": "https://example/run", "created_at": "2024-01-03T00:00:00Z",
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"workflow_runs": runs})
		case "2":
			// The earliest eligible run (id 100, at the boundary) plus one
			// older run (id 99) that signals pagination can stop.
			json.NewEncoder(w).Encode(map[string]any{
				"workflow_runs": []map[string]any{
					{
						"id": 100, "name": "fullsend", "event": "issues",
						"status": "completed", "conclusion": "success",
						"html_url": "https://example/run/100", "created_at": "2024-01-02T00:00:00Z",
					},
					{
						"id": 99, "name": "fullsend", "event": "issues",
						"status": "completed", "conclusion": "success",
						"html_url": "https://example/run/99", "created_at": "2024-01-01T00:00:00Z",
					},
				},
			})
		default:
			t.Errorf("unexpected page request %q", r.URL.RawQuery)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	runs, err := client.ListWorkflowRunsSince(context.Background(), "org", "repo", "fullsend.yaml", since)
	require.NoError(t, err)
	require.Len(t, runs, 101, "should include the 100 newer runs plus the earliest eligible run at the boundary")
	assert.Equal(t, 100, runs[len(runs)-1].ID, "the earliest eligible run beyond the first page must be included")
	for _, r := range runs {
		assert.NotEqual(t, 99, r.ID, "a run older than the since boundary must not be included")
	}
	assert.Len(t, pageRequests, 2, "pagination must stop once a run older than since is seen")
}

// TestListWorkflowRunsSince_EscapesPathComponents is a regression test
// (#7996 review): owner, repo, and workflowFile were interpolated
// directly into the request path. A "#" or "?" delimiter character in one
// of them would be parsed by url.Parse as the start of the fragment or
// query component instead of literal path content, silently truncating
// the request (observed: everything from "#" onward, including the
// "runs" path suffix and the per_page/page query, was dropped). Escaping
// each component keeps the delimiter inert so the intended path and
// query survive intact.
func TestListWorkflowRunsSince_EscapesPathComponents(t *testing.T) {
	var gotPath, gotRawQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotRawQuery = r.URL.RawQuery
		json.NewEncoder(w).Encode(map[string]any{"workflow_runs": []map[string]any{}})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListWorkflowRunsSince(context.Background(), "org/evil", "repo#frag", "file?.yml", time.Now())
	require.NoError(t, err)
	assert.Equal(t, "/repos/org/evil/repo#frag/actions/workflows/file?.yml/runs", gotPath,
		"the full path must survive intact instead of being truncated at an unescaped '#' or '?'")
	assert.Equal(t, "per_page=100&page=1", gotRawQuery,
		"the per_page/page query must not be dropped by an unescaped delimiter earlier in the path")
}

func TestListWorkflowRunsSince_APIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListWorkflowRunsSince(context.Background(), "org", "repo", "fullsend.yaml", time.Now())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "list workflow runs since")
}

func TestListWorkflowRunsSince_EmptyFirstPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"workflow_runs": []map[string]any{}})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	runs, err := client.ListWorkflowRunsSince(context.Background(), "org", "repo", "fullsend.yaml", time.Now())
	require.NoError(t, err)
	assert.Empty(t, runs)
}

// TestListWorkflowRunsSince_PaginationExceeded guards the maxPages safety
// valve: if every page is full and since is never reached, pagination must
// stop with an error instead of looping indefinitely.
func TestListWorkflowRunsSince_PaginationExceeded(t *testing.T) {
	page := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page++
		runs := make([]map[string]any, 100)
		for i := range runs {
			runs[i] = map[string]any{
				"id": page*1000 + i, "name": "fullsend", "event": "issues",
				"status": "completed", "conclusion": "success",
				"html_url": "https://example/run", "created_at": "2024-01-03T00:00:00Z",
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"workflow_runs": runs})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	since := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	_, err := client.ListWorkflowRunsSince(context.Background(), "org", "repo", "fullsend.yaml", since)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pagination exceeded")
	assert.Equal(t, 100, page)
}

// TestGetCached_ConditionalRequestReuses304 exercises the #6702 fix
// through ListWorkflowRuns: the first request has no If-None-Match, the
// server returns 200 with an ETag; the second request must send that
// exact ETag back, and on 304 the client must decode the cached body
// rather than an empty one.
func TestGetCached_ConditionalRequestReuses304(t *testing.T) {
	const etag = `W/"abc123"`
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch calls {
		case 1:
			assert.Empty(t, r.Header.Get("If-None-Match"), "first request must not send If-None-Match")
			w.Header().Set("ETag", etag)
			json.NewEncoder(w).Encode(map[string]any{
				"workflow_runs": []map[string]any{
					{"id": 1, "status": "in_progress", "created_at": "2024-01-01T00:00:00Z"},
				},
			})
		case 2:
			assert.Equal(t, etag, r.Header.Get("If-None-Match"), "second request must echo the weak ETag verbatim")
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusNotModified)
		default:
			t.Errorf("unexpected call %d", calls)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	first, err := client.ListWorkflowRuns(context.Background(), "org", "repo", "fullsend.yaml")
	require.NoError(t, err)
	require.Len(t, first, 1)

	second, err := client.ListWorkflowRuns(context.Background(), "org", "repo", "fullsend.yaml")
	require.NoError(t, err)
	require.Len(t, second, 1, "304 must decode to the cached body, not an empty one")
	assert.Equal(t, first[0].ID, second[0].ID)
	assert.Equal(t, "in_progress", second[0].Status)
	assert.Equal(t, 2, calls)
}

// TestGetCached_ChangedETagRefetchesBody guards against the flake class
// this fix could reintroduce if done wrong: a status change must always
// come with a new ETag from the (real) server, and the client must not
// keep serving a stale cached body once the ETag changes.
func TestGetCached_ChangedETagRefetchesBody(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		status := "in_progress"
		etag := `"v1"`
		if calls > 1 {
			status = "completed"
			etag = `"v2"`
		}
		w.Header().Set("ETag", etag)
		json.NewEncoder(w).Encode(map[string]any{
			"workflow_runs": []map[string]any{
				{"id": 1, "status": status, "created_at": "2024-01-01T00:00:00Z"},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	first, err := client.ListWorkflowRuns(context.Background(), "org", "repo", "fullsend.yaml")
	require.NoError(t, err)
	require.Equal(t, "in_progress", first[0].Status)

	second, err := client.ListWorkflowRuns(context.Background(), "org", "repo", "fullsend.yaml")
	require.NoError(t, err)
	require.Equal(t, "completed", second[0].Status)
}

// TestGetCached_NoETagNotCached ensures a response without an ETag
// header is decoded normally and never triggers a conditional request
// on the next call — there is nothing to send.
func TestGetCached_NoETagNotCached(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		assert.Empty(t, r.Header.Get("If-None-Match"))
		json.NewEncoder(w).Encode(map[string]any{
			"workflow_runs": []map[string]any{
				{"id": 1, "status": "in_progress", "created_at": "2024-01-01T00:00:00Z"},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListWorkflowRuns(context.Background(), "org", "repo", "fullsend.yaml")
	require.NoError(t, err)
	_, err = client.ListWorkflowRuns(context.Background(), "org", "repo", "fullsend.yaml")
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
}

// TestEtagCache_Bounded ensures a long-lived client polling many
// distinct URLs (one per workflow run, in the behaviour suite) does not
// grow etagCache without bound.
func TestEtagCache_Bounded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"`+r.URL.Path+`"`)
		json.NewEncoder(w).Encode(map[string]any{"jobs": []map[string]any{}})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	for i := range etagCacheLimit * 2 {
		_, err := client.ListWorkflowRunJobs(context.Background(), "org", "repo", i)
		require.NoError(t, err)
	}
	client.etagMu.Lock()
	size := len(client.etagCache)
	client.etagMu.Unlock()
	assert.LessOrEqual(t, size, etagCacheLimit)
}

func TestListWorkflowRunJobs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/repos/org/repo/actions/runs/42/jobs", r.URL.Path)
		assert.Equal(t, "100", r.URL.Query().Get("per_page"))
		json.NewEncoder(w).Encode(map[string]any{
			"jobs": []map[string]any{
				{
					"id":         1,
					"name":       "dispatch / Route",
					"status":     "completed",
					"conclusion": "success",
				},
				{
					"id":         2,
					"name":       "dispatch / Harness run (triage)",
					"status":     "completed",
					"conclusion": "success",
				},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	jobs, err := client.ListWorkflowRunJobs(context.Background(), "org", "repo", 42)
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	assert.Equal(t, 1, jobs[0].ID)
	assert.Equal(t, "dispatch / Route", jobs[0].Name)
	assert.Equal(t, "completed", jobs[0].Status)
	assert.Equal(t, "success", jobs[0].Conclusion)
	assert.Equal(t, 2, jobs[1].ID)
	assert.Equal(t, "dispatch / Harness run (triage)", jobs[1].Name)
}

// TestGetWorkflowRunLogs_TruncationIsMarked verifies that an oversized job
// log and a jobs listing that omits jobs are each reported in the returned
// text, so callers can tell the snapshot is incomplete.
func TestGetWorkflowRunLogs_TruncationIsMarked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/org/repo/actions/runs/42/jobs":
			assert.Equal(t, "100", r.URL.Query().Get("per_page"))
			json.NewEncoder(w).Encode(map[string]any{
				"total_count": 3,
				"jobs": []map[string]any{
					{"id": 1, "name": "big", "status": "completed", "conclusion": "success"},
					{"id": 2, "name": "small", "status": "completed", "conclusion": "success"},
				},
			})
		case "/repos/org/repo/actions/jobs/1/logs":
			_, _ = w.Write([]byte(strings.Repeat("x", maxJobLogBytes+5)))
		case "/repos/org/repo/actions/jobs/2/logs":
			_, _ = w.Write([]byte("small log"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	logs, err := client.GetWorkflowRunLogs(context.Background(), "org", "repo", 42)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(logs, "[log truncated:"), "only the oversized log is marked")
	assert.Contains(t, logs, "[log truncated: job 1 exceeds 1048576 bytes]")
	assert.Contains(t, logs, "small log")
	assert.Contains(t, logs, "[job list truncated: 2 of 3 jobs included]")
}

// TestGetWorkflowRunLogs_CompleteHasNoTruncationMarkers verifies that a
// complete snapshot carries no truncation note.
func TestGetWorkflowRunLogs_CompleteHasNoTruncationMarkers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/org/repo/actions/runs/42/jobs":
			json.NewEncoder(w).Encode(map[string]any{
				"total_count": 1,
				"jobs":        []map[string]any{{"id": 1, "name": "build", "status": "completed", "conclusion": "success"}},
			})
		case "/repos/org/repo/actions/jobs/1/logs":
			_, _ = w.Write([]byte(strings.Repeat("x", maxJobLogBytes)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	logs, err := client.GetWorkflowRunLogs(context.Background(), "org", "repo", 42)
	require.NoError(t, err)
	assert.NotContains(t, logs, "truncated")
}

// TestGetWorkflowRunLogs_SkippedJobHasNoFetchNote verifies that a skipped
// job, which has no log, is listed without a log request, so its 404 does
// not read as a fetch that failed.
func TestGetWorkflowRunLogs_SkippedJobHasNoFetchNote(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/org/repo/actions/runs/42/jobs":
			json.NewEncoder(w).Encode(map[string]any{
				"total_count": 2,
				"jobs": []map[string]any{
					{"id": 1, "name": "build", "status": "completed", "conclusion": "failure"},
					{"id": 2, "name": "deploy", "status": "completed", "conclusion": "skipped"},
				},
			})
		case "/repos/org/repo/actions/jobs/1/logs":
			_, _ = w.Write([]byte("build log"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	logs, err := client.GetWorkflowRunLogs(context.Background(), "org", "repo", 42)
	require.NoError(t, err)
	assert.Contains(t, logs, "=== deploy (job 2) [completed/skipped] ===")
	assert.Contains(t, logs, "build log")
	assert.NotContains(t, logs, "[logs unavailable:")
}

// TestGetWorkflowRunLogs_FetchErrorIsMarked verifies that a job whose log
// request fails at the transport level is reported with the shared
// failed-to-fetch note, so callers can tell the snapshot is incomplete.
func TestGetWorkflowRunLogs_FetchErrorIsMarked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/org/repo/actions/runs/42/jobs":
			json.NewEncoder(w).Encode(map[string]any{
				"total_count": 1,
				"jobs":        []map[string]any{{"id": 1, "name": "build", "status": "completed", "conclusion": "failure"}},
			})
		case "/repos/org/repo/actions/jobs/1/logs":
			// Kill the connection mid-request so c.do itself errors.
			hj, ok := w.(http.Hijacker)
			if !assert.True(t, ok) {
				return
			}
			conn, _, err := hj.Hijack()
			if !assert.NoError(t, err) {
				return
			}
			conn.Close()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	logs, err := client.GetWorkflowRunLogs(context.Background(), "org", "repo", 42)
	require.NoError(t, err)
	assert.Contains(t, logs, "[failed to fetch logs:")
}

// TestGetWorkflowRunLogs_UnavailableIsMarked verifies that a job log
// endpoint answering non-200 is reported with the shared
// logs-unavailable note rather than an empty log.
func TestGetWorkflowRunLogs_UnavailableIsMarked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/org/repo/actions/runs/42/jobs":
			json.NewEncoder(w).Encode(map[string]any{
				"total_count": 1,
				"jobs":        []map[string]any{{"id": 1, "name": "build", "status": "completed", "conclusion": "failure"}},
			})
		case "/repos/org/repo/actions/jobs/1/logs":
			w.WriteHeader(http.StatusNotFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	logs, err := client.GetWorkflowRunLogs(context.Background(), "org", "repo", 42)
	require.NoError(t, err)
	assert.Contains(t, logs, "[logs unavailable: HTTP 404]")
}

// TestGetWorkflowRunLogs_ReadErrorIsMarked verifies that a job log body
// that cannot be read in full is reported with the shared
// failed-to-read note, so callers can tell the snapshot is incomplete.
func TestGetWorkflowRunLogs_ReadErrorIsMarked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/org/repo/actions/runs/42/jobs":
			json.NewEncoder(w).Encode(map[string]any{
				"total_count": 1,
				"jobs":        []map[string]any{{"id": 1, "name": "build", "status": "completed", "conclusion": "failure"}},
			})
		case "/repos/org/repo/actions/jobs/1/logs":
			// Promise more body than is written, then close, so the
			// client's read fails (the TestGetCached_ReadErrorNamesPath
			// pattern).
			w.Header().Set("Content-Length", "1000")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("partial log"))
			hj, ok := w.(http.Hijacker)
			if !assert.True(t, ok) {
				return
			}
			conn, _, err := hj.Hijack()
			if !assert.NoError(t, err) {
				return
			}
			conn.Close()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	logs, err := client.GetWorkflowRunLogs(context.Background(), "org", "repo", 42)
	require.NoError(t, err)
	assert.Contains(t, logs, "[failed to read logs:")
}

// TestListWorkflowRunJobs_EscapesPathComponents is a regression test
// (#7996 review): owner and repo were interpolated into the request URL
// without escaping, so a delimiter-containing value (e.g. "#") could alter
// the requested path or turn the jobs suffix and pagination query into a
// URL fragment instead of part of the request.
func TestListWorkflowRunJobs_EscapesPathComponents(t *testing.T) {
	var gotPath, gotRawQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotRawQuery = r.URL.RawQuery
		json.NewEncoder(w).Encode(map[string]any{"jobs": []map[string]any{}})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListWorkflowRunJobs(context.Background(), "org/evil", "repo#frag", 42)
	require.NoError(t, err)
	assert.Equal(t, "/repos/org/evil/repo#frag/actions/runs/42/jobs", gotPath,
		"the full path must survive intact instead of being truncated at an unescaped '#'")
	assert.Equal(t, "per_page=100&page=1", gotRawQuery,
		"the per_page/page query must not be dropped by an unescaped delimiter earlier in the path")
}

func TestListWorkflowRunJobs_APIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListWorkflowRunJobs(context.Background(), "org", "repo", 42)
	require.Error(t, err)
}

func TestListWorkflowRunJobs_NotFound(t *testing.T) {
	for _, tt := range []struct {
		name     string
		status   int
		failures int
	}{
		{name: "404 is not presumed transient", status: http.StatusNotFound, failures: 1},
		{name: "persistent 404 fails immediately", status: http.StatusNotFound, failures: 5},
		{name: "permission failure is not retried", status: http.StatusForbidden, failures: 5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				assert.Equal(t, "/repos/org/repo/actions/runs/42/jobs", r.URL.Path)
				assert.Equal(t, "1", r.URL.Query().Get("page"))
				if calls <= tt.failures {
					w.WriteHeader(tt.status)
					return
				}
				_, _ = io.WriteString(w, `{"jobs":[{"id":1,"name":"dispatch / Fix","status":"completed","conclusion":"success"}]}`)
			}))
			defer srv.Close()

			waits := 0
			client := newTestClient(t, srv).WithAfterFunc(func(time.Duration) <-chan time.Time {
				waits++
				ch := make(chan time.Time, 1)
				ch <- time.Now()
				return ch
			})
			jobs, err := client.ListWorkflowRunJobs(context.Background(), "org", "repo", 42)
			assert.Equal(t, 1, calls)
			assert.Zero(t, waits, "jobs errors must not add retry delays")
			require.Error(t, err)
			assert.Nil(t, jobs)
			assert.Contains(t, err.Error(), "org/repo")
			assert.Contains(t, err.Error(), "run 42")
			assert.Contains(t, err.Error(), "page 1")
			var apiErr *APIError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, tt.status, apiErr.StatusCode)
			assert.Equal(t, tt.status == http.StatusNotFound, forge.IsNotFound(err))
			if tt.status == http.StatusNotFound {
				assert.ErrorIs(t, err, forge.ErrJobsListingNotFoundFirstPage)
			} else {
				assert.NotErrorIs(t, err, forge.ErrJobsListingNotFoundFirstPage)
			}
		})
	}
}

// TestListWorkflowRunJobs_LaterPageNotFoundDoesNotCarrySentinel is a
// regression test: a 404 on a later pagination page means the listing was
// partially readable — page 1 may already hold jobs — so it must not carry
// ErrJobsListingNotFoundFirstPage, which callers tolerate only when the run
// status independently shows the run has not started.
func TestListWorkflowRunJobs_LaterPageNotFoundDoesNotCarrySentinel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "1":
			jobs := make([]map[string]any, 100) // full page forces page 2
			for i := range jobs {
				jobs[i] = map[string]any{"id": i + 1, "name": "dispatch / Harness run (fix)", "status": "completed", "conclusion": "success"}
			}
			json.NewEncoder(w).Encode(map[string]any{"jobs": jobs})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	jobs, err := client.ListWorkflowRunJobs(context.Background(), "org", "repo", 42)
	require.Error(t, err)
	assert.Nil(t, jobs)
	assert.True(t, forge.IsNotFound(err), "the 404 stays classified as not found")
	assert.NotErrorIs(t, err, forge.ErrJobsListingNotFoundFirstPage, "a partially readable listing never carries the sentinel")
	assert.Contains(t, err.Error(), "page 2")
}

func TestListWorkflowRunJobs_CancelledContext(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client := newTestClient(t, srv)

	jobs, err := client.ListWorkflowRunJobs(ctx, "org", "repo", 42)
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, jobs)
	assert.Zero(t, calls)
}

// TestListWorkflowRunJobs_PaginatesBeyondFirstPage is a regression test
// (#7996 review): ListWorkflowRunJobs previously issued a single
// per_page=100 request with no pagination, so a run with more than 100
// jobs (e.g. a large matrix build) would silently drop jobs beyond that
// page — including, for earliest-round selection
// (harnessRoundPollOnce), the earliest eligible run's matching agent job,
// which could make the scan fall through to a later run whose matching
// job had already succeeded. ListWorkflowRunJobs must instead keep
// paginating until a short page signals the end of the listing, so a job
// far beyond a single page is still returned.
func TestListWorkflowRunJobs_PaginatesBeyondFirstPage(t *testing.T) {
	var pageRequests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pageRequests = append(pageRequests, r.URL.RawQuery)
		switch r.URL.Query().Get("page") {
		case "1":
			// A full page of 100 unrelated jobs — more than the matching
			// agent job ever needed to share a run with on the old,
			// unpaginated per_page=100 request.
			jobs := make([]map[string]any, 100)
			for i := range jobs {
				jobs[i] = map[string]any{
					"id": i + 10, "name": "dispatch / Other", "status": "completed", "conclusion": "success",
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"jobs": jobs})
		case "2":
			// The earliest eligible run's matching agent job, beyond the
			// first page.
			json.NewEncoder(w).Encode(map[string]any{
				"jobs": []map[string]any{
					{"id": 1, "name": "dispatch / Harness run (review)", "status": "completed", "conclusion": "success"},
				},
			})
		default:
			t.Errorf("unexpected page request %q", r.URL.RawQuery)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	jobs, err := client.ListWorkflowRunJobs(context.Background(), "org", "repo", 100)
	require.NoError(t, err)
	require.Len(t, jobs, 101, "should include the 100 jobs on the first page plus the matching job beyond it")
	assert.Equal(t, "dispatch / Harness run (review)", jobs[len(jobs)-1].Name, "the matching job beyond the first page must be included")
	assert.Len(t, pageRequests, 2, "pagination must stop once a short page is seen")
}

func TestListWorkflowRunJobs_MissingPageFailsWithoutPartialResults(t *testing.T) {
	var pages []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		pages = append(pages, page)
		assert.Equal(t, "/repos/org/repo/actions/runs/42/jobs", r.URL.Path)
		if page == "1" {
			jobs := make([]forge.WorkflowJob, 100)
			for i := range jobs {
				jobs[i].ID = i + 1
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jobs": jobs})
			return
		}
		assert.Equal(t, "2", page)
		if len(pages) == 2 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, `{"jobs":[{"id":101,"name":"dispatch / Fix"}]}`)
	}))
	defer srv.Close()

	jobs, err := newTestClient(t, srv).ListWorkflowRunJobs(context.Background(), "org", "repo", 42)
	require.Error(t, err)
	assert.True(t, forge.IsNotFound(err))
	assert.Contains(t, err.Error(), "org/repo run 42 page 2")
	assert.Equal(t, []string{"1", "2"}, pages)
	assert.Nil(t, jobs, "an incomplete listing must not look like absence of an agent")
}

// TestListWorkflowRunJobs_PaginationExceeded guards the maxPages safety
// valve: if every page is full, pagination must stop with an error instead
// of looping indefinitely.
func TestListWorkflowRunJobs_PaginationExceeded(t *testing.T) {
	page := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page++
		jobs := make([]map[string]any, 100)
		for i := range jobs {
			jobs[i] = map[string]any{
				"id": page*1000 + i, "name": "dispatch / Other", "status": "completed", "conclusion": "success",
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"jobs": jobs})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListWorkflowRunJobs(context.Background(), "org", "repo", 100)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pagination exceeded")
	assert.Equal(t, 100, page)
}

func TestListWorkflowRunArtifacts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/repos/org/repo/actions/runs/42/artifacts", r.URL.Path)
		json.NewEncoder(w).Encode(map[string]any{
			"artifacts": []map[string]any{
				{"id": 5, "name": "fullsend-triage"},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	arts, err := client.ListWorkflowRunArtifacts(context.Background(), "org", "repo", 42)
	require.NoError(t, err)
	require.Len(t, arts, 1)
	assert.Equal(t, 5, arts[0].ID)
}

func TestListWorkflowRunArtifactsPaginates(t *testing.T) {
	var pages []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/repos/org/repo/actions/runs/42/artifacts", r.URL.Path)
		assert.Equal(t, "100", r.URL.Query().Get("per_page"))
		page := r.URL.Query().Get("page")
		pages = append(pages, page)
		n := 100
		if page == "2" {
			n = 3
		}
		arts := make([]map[string]any, n)
		for i := range arts {
			arts[i] = map[string]any{"id": len(pages)*1000 + i, "name": fmt.Sprintf("fullsend-p%s-%d", page, i)}
		}
		json.NewEncoder(w).Encode(map[string]any{"artifacts": arts})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	arts, err := client.ListWorkflowRunArtifacts(context.Background(), "org", "repo", 42)
	require.NoError(t, err)
	assert.Equal(t, []string{"1", "2"}, pages)
	require.Len(t, arts, 103)
	assert.Equal(t, "fullsend-p2-2", arts[102].Name)
}

func TestListRepositoryArtifacts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/repos/org/repo/actions/artifacts", r.URL.Path)
		json.NewEncoder(w).Encode(map[string]any{
			"artifacts": []map[string]any{
				{
					"id": 9, "name": "fullsend-triage", "created_at": "2024-01-01T00:00:00Z",
					"expired": false, "workflow_run": map[string]any{"id": 42},
				},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	arts, err := client.ListRepositoryArtifacts(context.Background(), "org", "repo", 100)
	require.NoError(t, err)
	require.Len(t, arts, 1)
	assert.Equal(t, 42, arts[0].WorkflowRunID)
}

func TestAddIssueLabels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "/repos/org/repo/issues/7/labels", r.URL.Path)
		var body struct {
			Labels []string `json:"labels"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, []string{"ready-for-triage"}, body.Labels)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	require.NoError(t, client.AddIssueLabels(context.Background(), "org", "repo", 7, "ready-for-triage"))
}

func TestAddIssueLabels_Empty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("unexpected HTTP request for empty labels")
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	require.NoError(t, client.AddIssueLabels(context.Background(), "org", "repo", 7))
}

func TestAddMergeRequestLabels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "/repos/org/repo/issues/7/labels", r.URL.Path)
		var body struct {
			Labels []string `json:"labels"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, []string{"fullsend-no-fix"}, body.Labels)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	require.NoError(t, client.AddMergeRequestLabels(context.Background(), "org", "repo", 7, "fullsend-no-fix"))
}

func TestEnsureLabel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/repos/org/repo/labels", r.URL.Path)
		var body map[string]string
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, map[string]string{"name": "do-it", "color": "ededed"}, body)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"name":"do-it"}`))
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	require.NoError(t, client.EnsureLabel(context.Background(), "org", "repo", "do-it"))
}

func TestEnsureLabel_AlreadyExists(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"message":"Validation Failed","errors":[{"resource":"Label","code":"already_exists","field":"name"}]}`))
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	require.NoError(t, client.EnsureLabel(context.Background(), "org", "repo", "do-it"))
}

func TestEnsureLabel_Errors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{"other validation error", http.StatusUnprocessableEntity, `{"message":"Validation Failed","errors":[{"resource":"Label","code":"invalid","field":"color"}]}`},
		{"not found", http.StatusNotFound, `{"message":"Not Found"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			client := newTestClient(t, srv)
			err := client.EnsureLabel(context.Background(), "org", "repo", "do-it")
			require.ErrorContains(t, err, `create label "do-it"`)
		})
	}
}

func TestDownloadWorkflowRunArtifact(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/repos/org/repo/actions/artifacts/9/zip", r.URL.Path)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("PK\x03\x04fake-zip"))
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	data, err := client.DownloadWorkflowRunArtifact(context.Background(), "org", "repo", 9)
	require.NoError(t, err)
	assert.Equal(t, []byte("PK\x03\x04fake-zip"), data)
}

func TestListRepositoryArtifacts_SkipsExpired(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"artifacts": []map[string]any{
				{"id": 1, "name": "expired", "expired": true, "workflow_run": map[string]any{"id": 1}},
				{"id": 2, "name": "fresh", "expired": false, "created_at": "2024-01-01T00:00:00Z", "workflow_run": map[string]any{"id": 42}},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	arts, err := client.ListRepositoryArtifacts(context.Background(), "org", "repo", 100)
	require.NoError(t, err)
	require.Len(t, arts, 1)
	assert.Equal(t, "fresh", arts[0].Name)
}

func TestDownloadWorkflowRunArtifact_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.DownloadWorkflowRunArtifact(context.Background(), "org", "repo", 9)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "download workflow artifact")
}

func TestCommitFiles_NonFastForwardRetry(t *testing.T) {
	patchCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			sha := "abc123"
			if patchCount > 0 {
				sha = "def456"
			}
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": sha}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/org/repo/git/commits/"):
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree000"}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/org/repo/git/trees/"):
			json.NewEncoder(w).Encode(map[string]any{"tree": []any{}, "truncated": false})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/trees":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newtree"})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/commits":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newcommit"})
		case r.Method == "PATCH" && r.URL.Path == "/repos/org/repo/git/refs/heads/main":
			patchCount++
			if patchCount == 1 {
				w.WriteHeader(http.StatusUnprocessableEntity)
				json.NewEncoder(w).Encode(map[string]string{"message": "Update is not a fast forward"})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	committed, err := client.CommitFiles(context.Background(), "org", "repo", "msg", []forge.TreeFile{
		// Mode 100755 pins the Git Data REST path (see usesGitDataPath).
		{Path: "f.sh", Content: []byte("x"), Mode: "100755"},
	})
	require.NoError(t, err)
	assert.True(t, committed)
	assert.Equal(t, 2, patchCount)
}

func TestCommitFiles_StaleTreeSHARetry(t *testing.T) {
	treePostCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			sha := "abc123"
			if treePostCount > 0 {
				sha = "def456"
			}
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": sha}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/org/repo/git/commits/"):
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree000"}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/org/repo/git/trees/"):
			json.NewEncoder(w).Encode(map[string]any{"tree": []any{}, "truncated": false})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/trees":
			treePostCount++
			if treePostCount == 1 {
				w.WriteHeader(http.StatusUnprocessableEntity)
				json.NewEncoder(w).Encode(map[string]any{
					"message": "Validation Failed",
					"errors":  []map[string]string{{"message": "Tree SHA does not exist"}},
				})
				return
			}
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newtree"})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/commits":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newcommit"})
		case r.Method == "PATCH" && r.URL.Path == "/repos/org/repo/git/refs/heads/main":
			json.NewEncoder(w).Encode(map[string]any{})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	committed, err := client.CommitFiles(context.Background(), "org", "repo", "msg", []forge.TreeFile{
		// Mode 100755 pins the Git Data REST path (see usesGitDataPath).
		{Path: "f.sh", Content: []byte("x"), Mode: "100755"},
	})
	require.NoError(t, err)
	assert.True(t, committed)
	assert.Equal(t, 2, treePostCount)
}

func TestCommitFiles_StaleTreeSHAOnCommitRetry(t *testing.T) {
	commitPostCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			sha := "abc123"
			if commitPostCount > 0 {
				sha = "def456"
			}
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": sha}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/org/repo/git/commits/"):
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree000"}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/org/repo/git/trees/"):
			json.NewEncoder(w).Encode(map[string]any{"tree": []any{}, "truncated": false})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/trees":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newtree"})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/commits":
			commitPostCount++
			if commitPostCount == 1 {
				w.WriteHeader(http.StatusUnprocessableEntity)
				json.NewEncoder(w).Encode(map[string]any{
					"message": "Validation Failed",
					"errors":  []map[string]string{{"message": "Tree SHA does not exist"}},
				})
				return
			}
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newcommit"})
		case r.Method == "PATCH" && r.URL.Path == "/repos/org/repo/git/refs/heads/main":
			json.NewEncoder(w).Encode(map[string]any{})
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	committed, err := client.CommitFiles(context.Background(), "org", "repo", "msg", []forge.TreeFile{
		// Mode 100755 pins the Git Data REST path (see usesGitDataPath).
		{Path: "f.sh", Content: []byte("x"), Mode: "100755"},
	})
	require.NoError(t, err)
	assert.True(t, committed)
	assert.Equal(t, 2, commitPostCount)
}

// transientTree422Messages are the transient 422 bodies GitHub returns from
// the create-tree endpoint that CommitFiles retries from scratch.
var transientTree422Messages = map[string]map[string]any{
	"blob not yet visible": {
		"message": "tree.sha 62d317f8a1b2c3d4e5f60718293a4b5c6d7e8f90 is not a valid blob",
	},
	"request timed out": {
		"message": "Sorry, your request timed out. It's likely that your input was too large to process.",
	},
}

// transientTreeServer serves the Git Data commit path, answering the first
// failTreePosts POST /git/trees calls with body and 422.
func transientTreeServer(t *testing.T, body map[string]any, failTreePosts int, treePosts *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "abc123"}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/org/repo/git/commits/"):
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree000"}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/org/repo/git/trees/"):
			json.NewEncoder(w).Encode(map[string]any{"tree": []any{}, "truncated": false})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/trees":
			*treePosts++
			if *treePosts <= failTreePosts {
				w.WriteHeader(http.StatusUnprocessableEntity)
				json.NewEncoder(w).Encode(body)
				return
			}
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newtree"})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/commits":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newcommit"})
		case r.Method == "PATCH" && r.URL.Path == "/repos/org/repo/git/refs/heads/main":
			json.NewEncoder(w).Encode(map[string]any{})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
}

func TestCommitFiles_TransientTree422Retry(t *testing.T) {
	for name, body := range transientTree422Messages {
		t.Run(name, func(t *testing.T) {
			treePosts := 0
			srv := transientTreeServer(t, body, 1, &treePosts)
			defer srv.Close()

			client := newTestClient(t, srv)
			committed, err := client.CommitFiles(context.Background(), "org", "repo", "msg", []forge.TreeFile{
				// Mode 100755 pins the Git Data REST path (see usesGitDataPath).
				{Path: "f.sh", Content: []byte("x"), Mode: "100755"},
			})
			require.NoError(t, err)
			assert.True(t, committed)
			assert.Equal(t, 2, treePosts)
		})
	}
}

func TestCommitFiles_TransientTree422Exhausted(t *testing.T) {
	for name, body := range transientTree422Messages {
		t.Run(name, func(t *testing.T) {
			treePosts := 0
			srv := transientTreeServer(t, body, 1000, &treePosts)
			defer srv.Close()

			after, delays := recordingAfter()
			client := New("test-token").WithBaseURL(srv.URL).WithAfterFunc(after)
			_, err := client.CommitFiles(context.Background(), "org", "repo", "msg", []forge.TreeFile{
				// Mode 100755 pins the Git Data REST path (see usesGitDataPath).
				{Path: "f.sh", Content: []byte("x"), Mode: "100755"},
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "create tree: ")
			assert.Equal(t, 3, treePosts, "bounded at three attempts")

			// The delay between attempts grows: 100-500ms, then 200-1000ms.
			got := delays()
			if assert.Len(t, got, 2) {
				assert.GreaterOrEqual(t, got[0], 100*time.Millisecond)
				assert.Less(t, got[0], 500*time.Millisecond)
				assert.GreaterOrEqual(t, got[1], 200*time.Millisecond)
				assert.Less(t, got[1], 1000*time.Millisecond)
			}
		})
	}
}

func TestCommitFiles_TransientCommit422Retry(t *testing.T) {
	commitPosts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "abc123"}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/org/repo/git/commits/"):
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree000"}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/org/repo/git/trees/"):
			json.NewEncoder(w).Encode(map[string]any{"tree": []any{}, "truncated": false})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/trees":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newtree"})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/commits":
			commitPosts++
			if commitPosts == 1 {
				w.WriteHeader(http.StatusUnprocessableEntity)
				json.NewEncoder(w).Encode(transientTree422Messages["request timed out"])
				return
			}
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newcommit"})
		case r.Method == "PATCH" && r.URL.Path == "/repos/org/repo/git/refs/heads/main":
			json.NewEncoder(w).Encode(map[string]any{})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	committed, err := client.CommitFiles(context.Background(), "org", "repo", "msg", []forge.TreeFile{
		// Mode 100755 pins the Git Data REST path (see usesGitDataPath).
		{Path: "f.sh", Content: []byte("x"), Mode: "100755"},
	})
	require.NoError(t, err)
	assert.True(t, committed)
	assert.Equal(t, 2, commitPosts)
}

func TestCommitFiles_ValidationTree422NotRetried(t *testing.T) {
	treePosts := 0
	srv := transientTreeServer(t, map[string]any{
		"message": "Validation Failed",
		"errors":  []map[string]string{{"message": "tree.mode is not a valid mode"}},
	}, 1000, &treePosts)
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.CommitFiles(context.Background(), "org", "repo", "msg", []forge.TreeFile{
		// Mode 100755 pins the Git Data REST path (see usesGitDataPath).
		{Path: "f.sh", Content: []byte("x"), Mode: "100755"},
	})
	require.Error(t, err)
	assert.False(t, forge.IsNonFastForward(err))
	assert.Equal(t, 1, treePosts)
}

func TestCommitFiles_NonFastForward(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "commit"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/commit":
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree"}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/org/repo/git/trees/tree"):
			json.NewEncoder(w).Encode(map[string]any{"tree": []any{}, "truncated": false})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/trees":
			json.NewEncoder(w).Encode(map[string]string{"sha": "newtree"})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/commits":
			json.NewEncoder(w).Encode(map[string]string{"sha": "newcommit"})
		case r.Method == "PATCH" && r.URL.Path == "/repos/org/repo/git/refs/heads/main":
			w.WriteHeader(http.StatusUnprocessableEntity)
			json.NewEncoder(w).Encode(map[string]any{
				"message": "Update is not a fast forward",
				"errors":  []map[string]string{{"message": "Cannot update ref: not a fast-forward"}},
			})
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.CommitFiles(context.Background(), "org", "repo", "msg", []forge.TreeFile{
		// Mode 100755 pins the Git Data REST path (see usesGitDataPath).
		{Path: "file.sh", Content: []byte("content"), Mode: "100755"},
	})
	require.Error(t, err)
	assert.True(t, forge.IsNonFastForward(err))
}

// updateRef422Server serves the Git Data commit path, answering the first
// failRefPatches PATCH /git/refs calls with body and 422. It counts tree
// posts too, to show a retry reruns the commit from scratch.
func updateRef422Server(t *testing.T, body map[string]any, failRefPatches int, treePosts, refPatches *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "abc123"}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/org/repo/git/commits/"):
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree000"}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/org/repo/git/trees/"):
			json.NewEncoder(w).Encode(map[string]any{"tree": []any{}, "truncated": false})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/trees":
			*treePosts++
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newtree"})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/commits":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newcommit"})
		case r.Method == "PATCH" && r.URL.Path == "/repos/org/repo/git/refs/heads/main":
			*refPatches++
			if *refPatches <= failRefPatches {
				w.WriteHeader(http.StatusUnprocessableEntity)
				json.NewEncoder(w).Encode(body)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
}

var objectDoesNotExist422 = map[string]any{"message": "Object does not exist"}

func TestCommitFiles_UpdateRefObjectNotYetVisibleRetry(t *testing.T) {
	treePosts, refPatches := 0, 0
	srv := updateRef422Server(t, objectDoesNotExist422, 1, &treePosts, &refPatches)
	defer srv.Close()

	client := newTestClient(t, srv)
	committed, err := client.CommitFiles(context.Background(), "org", "repo", "msg", []forge.TreeFile{
		// Mode 100755 pins the Git Data REST path (see usesGitDataPath).
		{Path: "f.sh", Content: []byte("x"), Mode: "100755"},
	})
	require.NoError(t, err)
	assert.True(t, committed)
	assert.Equal(t, 2, refPatches)
	assert.Equal(t, 2, treePosts, "the retry reruns the commit from scratch")
}

func TestCommitFiles_UpdateRefObjectNotYetVisibleExhausted(t *testing.T) {
	treePosts, refPatches := 0, 0
	srv := updateRef422Server(t, objectDoesNotExist422, 1000, &treePosts, &refPatches)
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.CommitFiles(context.Background(), "org", "repo", "msg", []forge.TreeFile{
		// Mode 100755 pins the Git Data REST path (see usesGitDataPath).
		{Path: "f.sh", Content: []byte("x"), Mode: "100755"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "update ref: ")
	assert.Contains(t, err.Error(), "Object does not exist")
	assert.Equal(t, 3, refPatches, "bounded at three attempts")
}

func TestCommitFiles_UpdateRef422NotRetried(t *testing.T) {
	tests := map[string]struct {
		body          map[string]any
		wantProtected bool
	}{
		"branch protection": {
			body:          map[string]any{"message": "Protected branch update failed: Object does not exist"},
			wantProtected: true,
		},
		"unrelated validation failure": {
			body: map[string]any{"message": "Validation Failed"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			treePosts, refPatches := 0, 0
			srv := updateRef422Server(t, tt.body, 1000, &treePosts, &refPatches)
			defer srv.Close()

			client := newTestClient(t, srv)
			_, err := client.CommitFiles(context.Background(), "org", "repo", "msg", []forge.TreeFile{
				// Mode 100755 pins the Git Data REST path (see usesGitDataPath).
				{Path: "f.sh", Content: []byte("x"), Mode: "100755"},
			})
			require.Error(t, err)
			assert.Equal(t, tt.wantProtected, forge.IsBranchProtected(err))
			assert.False(t, forge.IsNonFastForward(err))
			assert.Equal(t, 1, refPatches)
		})
	}
}

func TestCommitFiles_BranchProtected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "commit"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/commit":
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree"}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/org/repo/git/trees/tree"):
			json.NewEncoder(w).Encode(map[string]any{"tree": []any{}, "truncated": false})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/trees":
			json.NewEncoder(w).Encode(map[string]string{"sha": "newtree"})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/commits":
			json.NewEncoder(w).Encode(map[string]string{"sha": "newcommit"})
		case r.Method == "PATCH" && r.URL.Path == "/repos/org/repo/git/refs/heads/main":
			// Classic "require a pull request" rejection, as GitHub returns it.
			w.WriteHeader(http.StatusUnprocessableEntity)
			json.NewEncoder(w).Encode(map[string]any{
				"message":           "Changes must be made through a pull request.",
				"documentation_url": "https://docs.github.com/articles/about-protected-branches",
				"status":            "422",
			})
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.CommitFiles(context.Background(), "org", "repo", "msg", []forge.TreeFile{
		// Mode 100755 pins the Git Data REST path (see usesGitDataPath).
		{Path: "file.sh", Content: []byte("content"), Mode: "100755"},
	})
	require.Error(t, err)
	assert.True(t, forge.IsBranchProtected(err))
	assert.False(t, forge.IsNonFastForward(err), "should not match non-fast-forward")
	assert.False(t, forge.IsSignedCommitsRequired(err), "a plain protection rejection is not a signature requirement")
}

// TestCommitFiles_RESTStepForbidden pins that a 403 from each Git Data REST
// write step is reported as forge.ErrForbidden, unless it is a rate-limit
// response.
func TestCommitFiles_RESTStepForbidden(t *testing.T) {
	steps := map[string]struct{ method, path string }{
		"create tree":   {"POST", "/repos/org/repo/git/trees"},
		"create commit": {"POST", "/repos/org/repo/git/commits"},
		"update ref":    {"PATCH", "/repos/org/repo/git/refs/heads/main"},
	}
	for name, step := range steps {
		for _, rateLimited := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/rateLimited=%t", name, rateLimited), func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
						json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
					case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
						json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "commit"}})
					case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/commit":
						json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree"}})
					case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/org/repo/git/trees/tree"):
						json.NewEncoder(w).Encode(map[string]any{"tree": []any{}, "truncated": false})
					case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/trees" && step.path != r.URL.Path:
						json.NewEncoder(w).Encode(map[string]string{"sha": "newtree"})
					case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/commits" && step.path != r.URL.Path:
						json.NewEncoder(w).Encode(map[string]string{"sha": "newcommit"})
					case r.Method == step.method && r.URL.Path == step.path:
						msg := "Resource not accessible by integration"
						if rateLimited {
							w.Header().Set("Retry-After", "600")
							msg = "You have exceeded a secondary rate limit"
						}
						w.WriteHeader(http.StatusForbidden)
						json.NewEncoder(w).Encode(map[string]string{"message": msg})
					default:
						json.NewEncoder(w).Encode(map[string]any{})
					}
				}))
				defer srv.Close()

				client := newTestClient(t, srv)
				client.afterFunc = noWaitAfter
				_, err := client.CommitFilesToBranch(context.Background(), "org", "repo", "main", "msg", []forge.TreeFile{
					// Mode 100755 pins the Git Data REST path (see usesGitDataPath).
					{Path: ".github/workflows/x.yml", Content: []byte("content"), Mode: "100755"},
				})
				require.Error(t, err)
				assert.Equal(t, !rateLimited, forge.IsForbidden(err))
				var apiErr *APIError
				assert.True(t, errors.As(err, &apiErr), "underlying APIError stays in the chain")
			})
		}
	}
}

func TestListRepoVariables_SinglePage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/repos/owner/repo/actions/variables", r.URL.Path)
		assert.Equal(t, "100", r.URL.Query().Get("per_page"))

		json.NewEncoder(w).Encode(map[string]any{
			"total_count": 2,
			"variables": []map[string]string{
				{"name": "FOO", "value": "bar"},
				{"name": "BAZ", "value": "qux"},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	vars, err := client.ListRepoVariables(context.Background(), "owner", "repo")
	require.NoError(t, err)
	require.Len(t, vars, 2)
	assert.Equal(t, "bar", vars["FOO"])
	assert.Equal(t, "qux", vars["BAZ"])
}

func TestListRepoVariables_Paginated(t *testing.T) {
	page := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page++
		switch page {
		case 1:
			// Return a full page with total_count indicating more pages
			vars := make([]map[string]string, 100)
			for i := range vars {
				vars[i] = map[string]string{
					"name":  fmt.Sprintf("VAR_%d", i),
					"value": fmt.Sprintf("val_%d", i),
				}
			}
			json.NewEncoder(w).Encode(map[string]any{
				"total_count": 101,
				"variables":   vars,
			})
		case 2:
			// Second page: 1 variable
			json.NewEncoder(w).Encode(map[string]any{
				"total_count": 101,
				"variables": []map[string]string{
					{"name": "VAR_100", "value": "val_100"},
				},
			})
		default:
			t.Errorf("unexpected page %d", page)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	vars, err := client.ListRepoVariables(context.Background(), "owner", "repo")
	require.NoError(t, err)
	assert.Len(t, vars, 101)
	assert.Equal(t, "val_0", vars["VAR_0"])
	assert.Equal(t, "val_100", vars["VAR_100"])
	assert.Equal(t, 2, page, "should have made exactly 2 requests")
}

func TestListRepoVariables_Empty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"total_count": 0,
			"variables":   []map[string]string{},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	vars, err := client.ListRepoVariables(context.Background(), "owner", "repo")
	require.NoError(t, err)
	assert.Empty(t, vars)
}

func TestListRepoVariables_APIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]any{"message": "Internal Server Error"})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListRepoVariables(context.Background(), "owner", "repo")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "list repo variables")
}

func TestListRepoVariables_PaginationTruncation(t *testing.T) {
	page := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page++
		// Always return 1 variable but claim there are 20000, so pagination never completes.
		json.NewEncoder(w).Encode(map[string]any{
			"total_count": 20000,
			"variables": []map[string]string{
				{"name": fmt.Sprintf("VAR_%d", page), "value": "v"},
			},
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListRepoVariables(context.Background(), "owner", "repo")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pagination exceeded")
	assert.Equal(t, 100, page)
}

func TestDeleteRepoSecret(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "DELETE", r.Method)
			assert.Equal(t, "/repos/owner/repo/actions/secrets/MY_SECRET", r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		err := client.DeleteRepoSecret(context.Background(), "owner", "repo", "MY_SECRET")
		require.NoError(t, err)
	})

	t.Run("idempotent 404", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "DELETE", r.Method)
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		err := client.DeleteRepoSecret(context.Background(), "owner", "repo", "ALREADY_GONE")
		require.NoError(t, err)
	})

	t.Run("unexpected status", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "DELETE", r.Method)
			w.WriteHeader(http.StatusForbidden)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		err := client.DeleteRepoSecret(context.Background(), "owner", "repo", "SECRET")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status")
	})
}

func TestGetCollaboratorPermission(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/repos/o/r/collaborators/alice/permission", r.URL.Path)
			json.NewEncoder(w).Encode(map[string]string{"role_name": "write"})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		role, err := client.GetCollaboratorPermission(context.Background(), "o", "r", "alice")
		require.NoError(t, err)
		assert.Equal(t, "write", role)
	})

	t.Run("custom roles", func(t *testing.T) {
		cases := []struct {
			name, body, want string
		}{
			{"maintain flags", `{"permission":"write","user":{"login":"custom-role-maintainer","type":"User","permissions":{"admin":false,"maintain":true,"push":true,"triage":true,"pull":true},"role_name":"Repo Maintainer"},"role_name":"Repo Maintainer"}`, "maintain"},
			{"admin flags", `{"permission":"admin","role_name":"Org Admin","user":{"permissions":{"admin":true,"maintain":true,"push":true,"triage":true,"pull":true}}}`, "admin"},
			{"push flags", `{"permission":"write","role_name":"Dev","user":{"permissions":{"push":true,"pull":true}}}`, "write"},
			{"triage flags", `{"permission":"read","role_name":"Helper","user":{"permissions":{"triage":true,"pull":true}}}`, "triage"},
			{"pull flags", `{"permission":"read","role_name":"Viewer","user":{"permissions":{"pull":true}}}`, "read"},
			{"legacy write only", `{"permission":"write","role_name":"Dev"}`, "write"},
			{"legacy read only stays read", `{"permission":"read","role_name":"Helper"}`, "read"},
			{"no signals", `{"role_name":"Mystery"}`, "none"},
			{"all flags false ignores legacy", `{"permission":"write","role_name":"Dev","user":{"permissions":{"admin":false,"maintain":false,"push":false,"triage":false,"pull":false}}}`, "none"},
			{"null flags fall back to legacy", `{"permission":"write","role_name":"Dev","user":{"permissions":null}}`, "write"},
			{"built-in role wins over flags", `{"permission":"read","role_name":"triage","user":{"permissions":{"pull":true}}}`, "triage"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = w.Write([]byte(tc.body))
				}))
				defer srv.Close()

				role, err := newTestClient(t, srv).GetCollaboratorPermission(context.Background(), "o", "r", "alice")
				require.NoError(t, err)
				assert.Equal(t, tc.want, role)
			})
		}
	})

	t.Run("malformed flags fail", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"role_name":"Dev","user":{"permissions":{"push":"true"}}}`))
		}))
		defer srv.Close()

		_, err := newTestClient(t, srv).GetCollaboratorPermission(context.Background(), "o", "r", "alice")
		require.Error(t, err)
	})

	t.Run("not found", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		_, err := client.GetCollaboratorPermission(context.Background(), "o", "r", "nobody")
		require.Error(t, err)
		assert.True(t, forge.IsNotFound(err))
	})

	t.Run("missing role name is not found", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"permission":"write"}`))
		}))
		defer srv.Close()

		_, err := newTestClient(t, srv).GetCollaboratorPermission(context.Background(), "o", "r", "alice")
		require.Error(t, err)
		assert.True(t, forge.IsNotFound(err))
	})
}

func TestAddCollaborator(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPut, r.Method)
			assert.Equal(t, "/repos/o/r/collaborators/alice", r.URL.Path)
			var body map[string]string
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, "push", body["permission"])
			w.WriteHeader(http.StatusNoContent)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		require.NoError(t, client.AddCollaborator(context.Background(), "o", "r", "alice", "push"))
	})

	t.Run("invitation pending", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		err := client.AddCollaborator(context.Background(), "o", "r", "alice", "push")
		require.ErrorContains(t, err, "invitation pending")
	})

	t.Run("forbidden", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		err := client.AddCollaborator(context.Background(), "o", "r", "alice", "push")
		require.ErrorContains(t, err, "add collaborator alice")
	})
}

func TestGetOrgMembership(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "/orgs/halfsend-01/memberships/fstest-write", r.URL.Path)
			json.NewEncoder(w).Encode(map[string]string{"state": "active", "role": "member"})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		got, err := client.GetOrgMembership(context.Background(), "halfsend-01", "fstest-write")
		require.NoError(t, err)
		assert.Equal(t, forge.OrgMembership{State: "active", Role: "member"}, got)
	})

	t.Run("not found", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		_, err := client.GetOrgMembership(context.Background(), "org", "nobody")
		require.Error(t, err)
		assert.True(t, forge.IsNotFound(err))
	})

	t.Run("decode error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "not-json")
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		_, err := client.GetOrgMembership(context.Background(), "org", "alice")
		require.ErrorContains(t, err, "decode org membership")
	})
}

func TestIsProtectedBranch(t *testing.T) {
	t.Run("protected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "GET", r.Method)
			assert.Equal(t, "/repos/owner/repo/branches/main/protection", r.URL.Path)
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"url":"https://api.github.com/repos/owner/repo/branches/main/protection"}`)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		protected, err := client.IsProtectedBranch(context.Background(), "owner", "repo", "main")
		require.NoError(t, err)
		assert.True(t, protected)
	})

	t.Run("not protected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":"Branch not protected"}`)
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		protected, err := client.IsProtectedBranch(context.Background(), "owner", "repo", "dev")
		require.NoError(t, err)
		assert.False(t, protected)
	})
}

func TestIsProtectedBranch_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"Not Found"}`)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.IsProtectedBranch(context.Background(), "owner", "repo", "nonexistent")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "check branch protection")
}

func TestIsProtectedBranch_SlashInBranch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/repos/owner/repo/branches/release%2F1.2/protection", r.URL.RawPath)
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"url":"https://api.github.com/repos/owner/repo/branches/release%2F1.2/protection"}`)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	protected, err := client.IsProtectedBranch(context.Background(), "owner", "repo", "release/1.2")
	require.NoError(t, err)
	assert.True(t, protected)
}

func TestCreateForkInOrg(t *testing.T) {
	t.Run("creates fork in org successfully", func(t *testing.T) {
		callNum := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callNum++
			switch callNum {
			case 1:
				// Pre-check GET returns 404 (no existing repo)
				assert.Equal(t, "GET", r.Method)
				assert.Equal(t, "/repos/target-org/my-fork", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
				json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
			case 2:
				// Fork creation POST
				assert.Equal(t, "POST", r.Method)
				assert.Equal(t, "/repos/upstream/repo/forks", r.URL.Path)
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				assert.Equal(t, "target-org", body["organization"])
				assert.Equal(t, "my-fork", body["name"])
				w.WriteHeader(http.StatusAccepted)
				json.NewEncoder(w).Encode(map[string]any{
					"name": "my-fork",
				})
			}
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		forkRepo, err := client.CreateForkInOrg(context.Background(), "upstream", "repo", "target-org", "my-fork")
		require.NoError(t, err)
		assert.Equal(t, "my-fork", forkRepo)
	})

	t.Run("existing non-fork repo returns ErrNotFork", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "GET", r.Method)
			assert.Equal(t, "/repos/target-org/my-fork", r.URL.Path)
			json.NewEncoder(w).Encode(map[string]any{
				"fork": false,
				"name": "my-fork",
			})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		_, err := client.CreateForkInOrg(context.Background(), "upstream", "repo", "target-org", "my-fork")
		require.Error(t, err)
		assert.ErrorIs(t, err, forge.ErrNotFork)
		assert.Contains(t, err.Error(), "not a fork")
	})

	t.Run("existing fork of different source returns ErrNotFork", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "GET", r.Method)
			json.NewEncoder(w).Encode(map[string]any{
				"fork": true,
				"name": "my-fork",
				"parent": map[string]any{
					"full_name": "other-owner/other-repo",
				},
			})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		_, err := client.CreateForkInOrg(context.Background(), "upstream", "repo", "target-org", "my-fork")
		require.Error(t, err)
		assert.ErrorIs(t, err, forge.ErrNotFork)
		assert.Contains(t, err.Error(), "other-owner/other-repo")
	})

	t.Run("existing fork of same source is idempotent", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "GET", r.Method)
			json.NewEncoder(w).Encode(map[string]any{
				"fork": true,
				"name": "my-fork",
				"parent": map[string]any{
					"full_name": "upstream/repo",
				},
			})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		forkRepo, err := client.CreateForkInOrg(context.Background(), "upstream", "repo", "target-org", "my-fork")
		require.NoError(t, err)
		assert.Equal(t, "my-fork", forkRepo)
	})

	t.Run("pre-check non-200 falls through to fork creation", func(t *testing.T) {
		callNum := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callNum++
			switch callNum {
			case 1:
				// Pre-check returns 403 (not 200, not an error from do())
				w.WriteHeader(http.StatusForbidden)
				json.NewEncoder(w).Encode(map[string]any{"message": "Resource not accessible"})
			case 2:
				// Fork creation
				w.WriteHeader(http.StatusAccepted)
				json.NewEncoder(w).Encode(map[string]any{"name": "my-fork"})
			}
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		forkRepo, err := client.CreateForkInOrg(context.Background(), "upstream", "repo", "target-org", "my-fork")
		require.NoError(t, err)
		assert.Equal(t, "my-fork", forkRepo)
	})

	t.Run("fork creation API error", func(t *testing.T) {
		callNum := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callNum++
			switch callNum {
			case 1:
				// Pre-check returns 404
				w.WriteHeader(http.StatusNotFound)
				json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
			case 2:
				// Fork creation fails
				w.WriteHeader(http.StatusUnprocessableEntity)
				json.NewEncoder(w).Encode(map[string]any{
					"message": "Validation Failed",
				})
			}
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		_, err := client.CreateForkInOrg(context.Background(), "upstream", "repo", "target-org", "my-fork")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "create fork")
	})

	t.Run("retries submitted-too-quickly 403", func(t *testing.T) {
		posts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				w.WriteHeader(http.StatusNotFound)
				json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
				return
			}
			posts++
			if posts == 1 {
				w.WriteHeader(http.StatusForbidden)
				json.NewEncoder(w).Encode(map[string]any{"message": "was submitted too quickly"})
				return
			}
			w.WriteHeader(http.StatusAccepted)
			json.NewEncoder(w).Encode(map[string]any{"name": "my-fork"})
		}))
		defer srv.Close()

		client := newTestClient(t, srv)
		forkRepo, err := client.CreateForkInOrg(context.Background(), "upstream", "repo", "target-org", "my-fork")
		require.NoError(t, err)
		assert.Equal(t, "my-fork", forkRepo)
		assert.Equal(t, 2, posts)
	})
}

func TestUnsupportedMethods(t *testing.T) {
	client := New("test-token")
	ctx := context.Background()

	t.Run("GetProtectedBranch", func(t *testing.T) {
		_, err := client.GetProtectedBranch(ctx, "o", "r", "main")
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("GrantProtectedBranchMergeUser", func(t *testing.T) {
		err := client.GrantProtectedBranchMergeUser(ctx, "o", "r", "main", 1)
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("RevokeProtectedBranchMergeUserEntry", func(t *testing.T) {
		err := client.RevokeProtectedBranchMergeUserEntry(ctx, "o", "r", "main", 5, 1)
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("CreatePipeline", func(t *testing.T) {
		_, err := client.CreatePipeline(ctx, "o", "r", "main", nil)
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("CreatePipelineWithInputs", func(t *testing.T) {
		_, err := client.CreatePipelineWithInputs(ctx, "o", "r", "main", map[string]forge.PipelineInputValue{
			"STAGE": forge.StringInput("triage"),
		})
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("CreatePipelineSchedule", func(t *testing.T) {
		_, err := client.CreatePipelineSchedule(ctx, "o", "r", "main", "desc", "0 * * * *", nil)
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("CreatePipelineScheduleWithActive", func(t *testing.T) {
		_, err := client.CreatePipelineScheduleWithActive(ctx, "o", "r", "main", "desc", "0 * * * *", nil, false)
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("DeletePipelineSchedule", func(t *testing.T) {
		err := client.DeletePipelineSchedule(ctx, "o", "r", 1)
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("ListPipelineSchedules", func(t *testing.T) {
		_, err := client.ListPipelineSchedules(ctx, "o", "r")
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("UpdatePipelineSchedule", func(t *testing.T) {
		err := client.UpdatePipelineSchedule(ctx, "o", "r", 1, true)
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("UpdateCIVariable", func(t *testing.T) {
		err := client.UpdateCIVariable(ctx, "o", "r", "KEY", "val", false)
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("CreateProtectedCIVariable", func(t *testing.T) {
		err := client.CreateProtectedCIVariable(ctx, "o", "r", "KEY", "val")
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("CreatePipelineTriggerToken", func(t *testing.T) {
		_, err := client.CreatePipelineTriggerToken(ctx, "o", "r", "desc")
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("ListPipelineTriggerTokens", func(t *testing.T) {
		_, err := client.ListPipelineTriggerTokens(ctx, "o", "r")
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("RevokePipelineTriggerToken", func(t *testing.T) {
		err := client.RevokePipelineTriggerToken(ctx, "o", "r", 1)
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("CreateProjectHook", func(t *testing.T) {
		_, err := client.CreateProjectHook(ctx, "o", "r", forge.ProjectHook{})
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("ListProjectHooks", func(t *testing.T) {
		_, err := client.ListProjectHooks(ctx, "o", "r")
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("UpdateProjectHook", func(t *testing.T) {
		_, err := client.UpdateProjectHook(ctx, "o", "r", 1, forge.ProjectHook{})
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("DeleteProjectHook", func(t *testing.T) {
		err := client.DeleteProjectHook(ctx, "o", "r", 1)
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("GetPipelineVariablesMinimumOverrideRole", func(t *testing.T) {
		_, err := client.GetPipelineVariablesMinimumOverrideRole(ctx, "o", "r")
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("SetPipelineVariablesMinimumOverrideRole", func(t *testing.T) {
		err := client.SetPipelineVariablesMinimumOverrideRole(ctx, "o", "r", forge.PipelineVarOverrideOwner)
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("GetJobTokenRepositoryPushAllowed", func(t *testing.T) {
		_, err := client.GetJobTokenRepositoryPushAllowed(ctx, "o", "r")
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("GetPushRuleBranchNameRegex", func(t *testing.T) {
		_, err := client.GetPushRuleBranchNameRegex(ctx, "o", "r")
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("ForceCommitFileToBranch", func(t *testing.T) {
		err := client.ForceCommitFileToBranch(ctx, "o", "r", "b", "p", "m", []byte("c"))
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
	t.Run("DeleteProjectServiceAccount", func(t *testing.T) {
		err := client.DeleteProjectServiceAccount(ctx, "g", "p", 77)
		assert.ErrorIs(t, err, forge.ErrNotSupported)
	})
}

func TestDo_ObservesRateLimitHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "4321")
		w.Header().Set("X-RateLimit-Reset", "1767225600") // 2026-01-01T00:00:00Z
		w.Header().Set("X-RateLimit-Resource", "core")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{"name": "test-repo", "full_name": "org/test-repo", "default_branch": "main"})
	}))
	defer srv.Close()
	client := &LiveClient{token: "test-token", baseURL: srv.URL, http: srv.Client(), afterFunc: noWaitAfter}

	_, seen := client.RateLimit()
	assert.False(t, seen, "nothing observed before the first response")

	_, err := client.GetRepo(context.Background(), "org", "test-repo")
	require.NoError(t, err)

	rl, seen := client.RateLimit()
	require.True(t, seen)
	assert.Equal(t, 5000, rl.Limit)
	assert.Equal(t, 4321, rl.Remaining)
	assert.Equal(t, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), rl.Reset.UTC())
	assert.Equal(t, "core", rl.Resource)
	assert.False(t, rl.Observed.IsZero())
	assert.Equal(t, "remaining=4321/5000 reset=2026-01-01T00:00:00Z resource=core", rl.String())
}

func TestDo_ResponseWithoutRateLimitHeadersKeepsPreviousObservation(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("X-RateLimit-Limit", "5000")
			w.Header().Set("X-RateLimit-Remaining", "10")
		}
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{"name": "test-repo", "full_name": "org/test-repo", "default_branch": "main"})
	}))
	defer srv.Close()
	client := &LiveClient{token: "test-token", baseURL: srv.URL, http: srv.Client(), afterFunc: noWaitAfter}
	for i := 0; i < 2; i++ {
		_, err := client.GetRepo(context.Background(), "org", "test-repo")
		require.NoError(t, err)
	}
	rl, seen := client.RateLimit()
	require.True(t, seen)
	assert.Equal(t, 10, rl.Remaining)
}

func TestDo_RateLimitExhaustedErrorSelfIdentifies(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", "1767225600")
		w.Header().Set("X-RateLimit-Resource", "core")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"message": "API rate limit exceeded for installation ID 1."})
	}))
	defer srv.Close()
	client := &LiveClient{token: "test-token", baseURL: srv.URL, http: srv.Client(), afterFunc: noWaitAfter}
	origBackoff := secondaryRateLimitBackoff
	defer func() { secondaryRateLimitBackoff = origBackoff }()
	secondaryRateLimitBackoff = time.Millisecond

	_, err := client.GetRepo(context.Background(), "org", "test-repo")
	require.Error(t, err)
	assert.Equal(t, maxRetries, attempts)
	assert.True(t, IsRateLimitError(err), "an exhausted-retry 403 must be recognised as a rate limit: %v", err)
	assert.Contains(t, err.Error(), "rate limit: retryable error after 5 attempts on GET /repos/org/test-repo")
	assert.Contains(t, err.Error(), "[remaining=0/5000 reset=2026-01-01T00:00:00Z resource=core]")
}

func TestDo_RateLimitExhaustedWithoutHeadersNamesLastObservation(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			// A healthy response establishes the last observation.
			w.Header().Set("X-RateLimit-Limit", "5000")
			w.Header().Set("X-RateLimit-Remaining", "4000")
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]any{"name": "test-repo", "full_name": "org/test-repo", "default_branch": "main"})
			return
		}
		// Secondary-limit shape: Retry-After, no X-RateLimit-* headers.
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"message": "You have exceeded a secondary rate limit"})
	}))
	defer srv.Close()
	client := &LiveClient{token: "test-token", baseURL: srv.URL, http: srv.Client(), afterFunc: noWaitAfter}
	_, err := client.GetRepo(context.Background(), "org", "test-repo")
	require.NoError(t, err)

	_, err = client.GetRepo(context.Background(), "org", "test-repo")
	require.Error(t, err)
	assert.True(t, IsRateLimitError(err))
	assert.Contains(t, err.Error(), "rate limit: retryable error after 5 attempts")
	assert.Contains(t, err.Error(), "[rate-limit headers absent; last seen remaining=4000/5000 reset=unknown resource=unknown, ")
	assert.NotContains(t, err.Error(), "[remaining=4000", "a stale observation must not be presented as the failing response's budget")
}

func TestDo_RateLimitExhaustedWithoutAnyObservationSaysSo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"message": "You have exceeded a secondary rate limit"})
	}))
	defer srv.Close()
	client := &LiveClient{token: "test-token", baseURL: srv.URL, http: srv.Client(), afterFunc: noWaitAfter}

	_, err := client.GetRepo(context.Background(), "org", "test-repo")
	require.Error(t, err)
	assert.True(t, IsRateLimitError(err))
	assert.Contains(t, err.Error(), "[rate-limit headers absent; no prior observation]")
}

func TestRateLimitString_UnknownFields(t *testing.T) {
	assert.Equal(t, "remaining=7 reset=unknown resource=unknown", forge.RateLimit{Remaining: 7}.String())
}

func TestDo_ServerErrorExhaustedIsNotARateLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	client := &LiveClient{token: "test-token", baseURL: srv.URL, http: srv.Client(), afterFunc: noWaitAfter}

	_, err := client.GetRepo(context.Background(), "org", "test-repo")
	require.Error(t, err)
	assert.False(t, IsRateLimitError(err))
	assert.NotContains(t, err.Error(), "rate limit:")
	assert.Contains(t, err.Error(), "retryable error after 5 attempts")
}

// gitDataRaceServer serves the read side of the Git Data API for org/repo
// and returns 404 for the first commitFails commit reads and the first
// treeFails tree reads, the replica lag seen on a freshly auto_init'd
// repo (#7861). Write endpoints used by CommitFiles succeed.
func gitDataRaceServer(t *testing.T, commitFails, treeFails int, commitGets, treeGets *int) *httptest.Server {
	t.Helper()
	var repoGets int
	return gitDataRaceServerWithRepo(t, 0, &repoGets, commitFails, treeFails, commitGets, treeGets)
}

// gitDataRaceServerWithRepo is gitDataRaceServer that also 404s the first
// repoFails repo reads.
func gitDataRaceServerWithRepo(t *testing.T, repoFails int, repoGets *int, commitFails, treeFails int, commitGets, treeGets *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			*repoGets++
			if *repoGets <= repoFails {
				w.WriteHeader(http.StatusNotFound)
				json.NewEncoder(w).Encode(map[string]string{"message": "Not Found"})
				return
			}
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "abc123"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/abc123":
			*commitGets++
			if *commitGets <= commitFails {
				w.WriteHeader(http.StatusNotFound)
				json.NewEncoder(w).Encode(map[string]string{"message": "Not Found"})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree000"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/trees/tree000":
			*treeGets++
			if *treeGets <= treeFails {
				w.WriteHeader(http.StatusNotFound)
				json.NewEncoder(w).Encode(map[string]string{"message": "Not Found"})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"tree":      []map[string]string{{"path": "README.md", "mode": "100644", "type": "blob", "sha": "r1"}},
				"truncated": false,
			})
		case r.Method == "POST" && r.URL.Path == "/graphql":
			// Regular inline files take the signed createCommitOnBranch path.
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"createCommitOnBranch": map[string]any{"commit": map[string]string{"oid": "newcommit"}},
			}})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/trees":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newtree"})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/commits":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newcommit"})
		case r.Method == "PATCH" && r.URL.Path == "/repos/org/repo/git/refs/heads/main":
			json.NewEncoder(w).Encode(map[string]any{})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func TestCommitFiles_GetCommit404ExhaustsRetryBudget(t *testing.T) {
	var commitGets, treeGets int
	srv := gitDataRaceServer(t, 100, 0, &commitGets, &treeGets)
	defer srv.Close()

	_, err := newTestClient(t, srv).CommitFiles(context.Background(), "org", "repo", "msg", []forge.TreeFile{
		{Path: "file.txt", Content: []byte("content"), Mode: "100644"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "after 5 attempts")
	assert.Equal(t, 5, commitGets, "a persistent 404 stops after the retry budget")
	assert.Zero(t, treeGets)
}

func TestCommitFiles_RetriesTransientGetTree404(t *testing.T) {
	var commitGets, treeGets int
	srv := gitDataRaceServer(t, 0, 2, &commitGets, &treeGets)
	defer srv.Close()

	committed, err := newTestClient(t, srv).CommitFiles(context.Background(), "org", "repo", "msg", []forge.TreeFile{
		{Path: "file.txt", Content: []byte("content"), Mode: "100644"},
	})
	require.NoError(t, err)
	assert.True(t, committed)
	assert.Equal(t, 3, treeGets, "get tree should retry the transient 404s then succeed")
}

func TestDeleteFiles_RetriesTransientGitData404(t *testing.T) {
	var commitGets, treeGets int
	srv := gitDataRaceServer(t, 1, 1, &commitGets, &treeGets)
	defer srv.Close()

	// No listed path exists in the tree, so DeleteFiles returns after the reads.
	deleted, err := newTestClient(t, srv).DeleteFiles(context.Background(), "org", "repo", "msg", []string{"missing.txt"})
	require.NoError(t, err)
	assert.Zero(t, deleted)
	assert.Equal(t, 2, commitGets)
	assert.Equal(t, 2, treeGets)
}

func TestListRepositoryFiles_RetriesTransientGitData404(t *testing.T) {
	var commitGets, treeGets int
	srv := gitDataRaceServer(t, 1, 1, &commitGets, &treeGets)
	defer srv.Close()

	files, err := newTestClient(t, srv).ListRepositoryFiles(context.Background(), "org", "repo")
	require.NoError(t, err)
	assert.Equal(t, []string{"README.md"}, files)
	assert.Equal(t, 2, commitGets)
	assert.Equal(t, 2, treeGets)
}

func TestDeleteFiles_GetTree404ExhaustsRetryBudget(t *testing.T) {
	var commitGets, treeGets int
	srv := gitDataRaceServer(t, 0, 100, &commitGets, &treeGets)
	defer srv.Close()

	_, err := newTestClient(t, srv).DeleteFiles(context.Background(), "org", "repo", "msg", []string{"missing.txt"})
	require.Error(t, err)
	assert.Equal(t, 5, treeGets, "a persistent tree 404 stops after the retry budget")
	assert.Contains(t, err.Error(), "after 5 attempts")
	assert.NotContains(t, err.Error(), "decode tree", "a GET failure must not be reported as a decode error")
}

func TestGetCommitTreeSHA_DecodeErrorIsNotRetried(t *testing.T) {
	commitGets := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/org/repo/git/commits/abc123" {
			commitGets++
			w.Write([]byte("not-json"))
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
	}))
	defer srv.Close()

	_, err := newTestClient(t, srv).getCommitTreeSHA(context.Background(), "org", "repo", "abc123")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "decode commit")
	assert.NotContains(t, err.Error(), "after 5 attempts")
	assert.Equal(t, 1, commitGets, "a decode error is not a replica-lag race")
}

// TestGitDataReads_RetryTransientGetRepo404 covers the repo read that
// starts CommitFiles, DeleteFiles and ListRepositoryFiles: the "get repo:
// 404" seen when committing to a just-created harness-hosting repo.
func TestGitDataReads_RetryTransientGetRepo404(t *testing.T) {
	calls := map[string]func(*LiveClient) error{
		"CommitFiles": func(c *LiveClient) error {
			_, err := c.CommitFiles(context.Background(), "org", "repo", "msg", []forge.TreeFile{
				{Path: "file.txt", Content: []byte("content"), Mode: "100644"},
			})
			return err
		},
		"DeleteFiles": func(c *LiveClient) error {
			_, err := c.DeleteFiles(context.Background(), "org", "repo", "msg", []string{"missing.txt"})
			return err
		},
		"ListRepositoryFiles": func(c *LiveClient) error {
			_, err := c.ListRepositoryFiles(context.Background(), "org", "repo")
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			var repoGets, commitGets, treeGets int
			srv := gitDataRaceServerWithRepo(t, 2, &repoGets, 0, 0, &commitGets, &treeGets)
			defer srv.Close()

			require.NoError(t, call(newTestClient(t, srv)))
			assert.Equal(t, 3, repoGets, "get repo should retry the transient 404s then succeed")
		})
	}
}

// treeStatusServer serves the Git Data reads and writes for org/repo;
// the first tree read answers with status and message, later reads
// succeed.
func treeStatusServer(t *testing.T, status int, message string, treeGets *int) *httptest.Server {
	t.Helper()
	return treeStatusServerBody(t, status, map[string]any{"message": message}, treeGets)
}

// treeStatusServerBody is treeStatusServer with a caller-supplied error
// body for the first tree read.
func treeStatusServerBody(t *testing.T, status int, body map[string]any, treeGets *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/main":
			json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "abc123"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/abc123":
			json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree000"}})
		case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/trees/tree000":
			*treeGets++
			if *treeGets == 1 {
				w.WriteHeader(status)
				json.NewEncoder(w).Encode(body)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"tree":      []map[string]string{{"path": "README.md", "mode": "100644", "type": "blob", "sha": "r1"}},
				"truncated": false,
			})
		case r.Method == "POST" && r.URL.Path == "/graphql":
			// Regular inline files take the signed createCommitOnBranch path.
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"createCommitOnBranch": map[string]any{"commit": map[string]string{"oid": "newcommit"}},
			}})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/trees":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newtree"})
		case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/commits":
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "newcommit"})
		case r.Method == "PATCH" && r.URL.Path == "/repos/org/repo/git/refs/heads/main":
			json.NewEncoder(w).Encode(map[string]any{})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func TestListRepositoryFiles_RetriesInvalidObject422(t *testing.T) {
	treeGets := 0
	srv := treeStatusServer(t, http.StatusUnprocessableEntity,
		"Invalid object requested. SHA must identify a commit or a tree.", &treeGets)
	defer srv.Close()

	files, err := newTestClient(t, srv).ListRepositoryFiles(context.Background(), "org", "repo")
	require.NoError(t, err)
	assert.Equal(t, []string{"README.md"}, files)
	assert.Equal(t, 2, treeGets, "a replica-lag 422 on a just-returned SHA is retried")
}

func TestListRepositoryFiles_OtherValidation422NotRetried(t *testing.T) {
	treeGets := 0
	srv := treeStatusServer(t, http.StatusUnprocessableEntity, "Validation Failed", &treeGets)
	defer srv.Close()

	_, err := newTestClient(t, srv).ListRepositoryFiles(context.Background(), "org", "repo")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Validation Failed")
	assert.Equal(t, 1, treeGets, "any other 422 is a real error")
}

// TestCommitFiles_RetriesInvalidObject422 pins the production path: the
// scaffold commit in github setup failed with this 422 on the tree read.
func TestCommitFiles_RetriesInvalidObject422(t *testing.T) {
	treeGets := 0
	srv := treeStatusServer(t, http.StatusUnprocessableEntity,
		"Invalid object requested. SHA must identify a commit or a tree.", &treeGets)
	defer srv.Close()

	committed, err := newTestClient(t, srv).CommitFiles(context.Background(), "org", "repo", "msg", []forge.TreeFile{
		{Path: "file.txt", Content: []byte("content"), Mode: "100644"},
	})
	require.NoError(t, err)
	assert.True(t, committed)
	assert.Equal(t, 2, treeGets)
}

func TestIsGitDataReadLag(t *testing.T) {
	tests := []struct {
		name string
		err  *APIError
		want bool
	}{
		{"404", &APIError{StatusCode: http.StatusNotFound}, true},
		{"409", &APIError{StatusCode: http.StatusConflict}, true},
		{"422 invalid object", &APIError{StatusCode: 422, Message: "Invalid object requested. SHA must identify a commit or a tree."}, true},
		{"422 other case", &APIError{StatusCode: 422, Message: "invalid OBJECT requested"}, true},
		{"422 in errors envelope", &APIError{StatusCode: 422, Message: "Validation Failed",
			Errors: []APIErrorDetail{{Message: "Invalid object requested. SHA must identify a commit or a tree."}}}, true},
		{"422 validation", &APIError{StatusCode: 422, Message: "Validation Failed"}, false},
		{"invalid object on 400", &APIError{StatusCode: http.StatusBadRequest, Message: "Invalid object requested"}, false},
		{"403", &APIError{StatusCode: http.StatusForbidden}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isGitDataReadLag(tc.err))
		})
	}
}

// runsBody is a minimal valid ListWorkflowRuns payload.
func runsBody(status string) map[string]any {
	return map[string]any{"workflow_runs": []map[string]any{
		{"id": 1, "status": status, "created_at": "2024-01-01T00:00:00Z"},
	}}
}

// TestGetCached_ConcurrentCallersShareOneRequest: concurrent pollers of
// one URL share a single conditional GET, so they cannot race each
// other's cache writes (and spend one request, not N).
func TestGetCached_ConcurrentCallersShareOneRequest(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		<-release
		w.Header().Set("ETag", `"v1"`)
		json.NewEncoder(w).Encode(runsBody("in_progress"))
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	const callers = 8
	var wg sync.WaitGroup
	errs := make([]error, callers)
	for i := range callers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = client.ListWorkflowRuns(context.Background(), "org", "repo", "fullsend.yaml")
		}(i)
	}
	// Let every caller join the in-flight request before it completes.
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	for i, err := range errs {
		require.NoError(t, err, "caller %d", i)
	}
	// Callers that joined before the response share it; a straggler that
	// arrives after close(release) may start a second request.
	assert.Less(t, calls.Load(), int32(callers), "concurrent callers of one URL share requests")
}

// TestGetCached_OlderResponseNeverOverwritesNewer: a later poll always
// sees the newest state once a newer response has been cached.
func TestGetCached_OlderResponseNeverOverwritesNewer(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			w.Header().Set("ETag", `"v1"`)
			json.NewEncoder(w).Encode(runsBody("in_progress"))
			return
		}
		if r.Header.Get("If-None-Match") == `"v2"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v2"`)
		json.NewEncoder(w).Encode(runsBody("completed"))
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	ctx := context.Background()
	for i, want := range []string{"in_progress", "completed", "completed", "completed"} {
		runs, err := client.ListWorkflowRuns(ctx, "org", "repo", "fullsend.yaml")
		require.NoError(t, err)
		assert.Equal(t, want, runs[0].Status, "poll %d", i)
	}
}

// TestGetCached_InvalidJSONNotCached: a malformed ETagged body is not
// cached, so the next poll is a plain GET rather than a replay.
func TestGetCached_InvalidJSONNotCached(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("ETag", `"bad"`)
			w.Write([]byte("{not json"))
			return
		}
		assert.Empty(t, r.Header.Get("If-None-Match"), "a malformed body must not be cached")
		w.Header().Set("ETag", `"good"`)
		json.NewEncoder(w).Encode(runsBody("in_progress"))
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListWorkflowRuns(context.Background(), "org", "repo", "fullsend.yaml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "list workflow runs: decode /repos/org/repo/actions/workflows/fullsend.yaml/runs")
	runs, err := client.ListWorkflowRuns(context.Background(), "org", "repo", "fullsend.yaml")
	require.NoError(t, err)
	assert.Equal(t, "in_progress", runs[0].Status)
}

// TestGetCached_UndecodableCachedBodyEvicted: valid JSON that the caller
// cannot decode is dropped from the cache instead of replayed on 304.
func TestGetCached_UndecodableCachedBodyEvicted(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("ETag", `"odd"`)
			w.Write([]byte(`{"workflow_runs":"not-a-list"}`))
			return
		}
		assert.Empty(t, r.Header.Get("If-None-Match"), "an undecodable body must be evicted")
		w.Header().Set("ETag", `"good"`)
		json.NewEncoder(w).Encode(runsBody("in_progress"))
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListWorkflowRuns(context.Background(), "org", "repo", "fullsend.yaml")
	require.Error(t, err)
	_, err = client.ListWorkflowRuns(context.Background(), "org", "repo", "fullsend.yaml")
	require.NoError(t, err)
}

// TestGetCached_OversizeBodyReturnedNotRetained: a body larger than
// etagMaxBodyBytes is returned intact but not cached.
func TestGetCached_OversizeBodyReturnedNotRetained(t *testing.T) {
	name := strings.Repeat("x", etagMaxBodyBytes)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Empty(t, r.Header.Get("If-None-Match"), "an oversize body must not be cached")
		w.Header().Set("ETag", `"big"`)
		json.NewEncoder(w).Encode(map[string]any{"workflow_runs": []map[string]any{
			{"id": 7, "name": name, "status": "queued", "created_at": "2024-01-01T00:00:00Z"},
		}})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	for range 2 {
		runs, err := client.ListWorkflowRuns(context.Background(), "org", "repo", "fullsend.yaml")
		require.NoError(t, err)
		require.Len(t, runs, 1)
		assert.Equal(t, name, runs[0].Name, "the oversize body is returned intact")
	}
	assert.Equal(t, int32(2), calls.Load())
	client.etagMu.Lock()
	defer client.etagMu.Unlock()
	assert.Empty(t, client.etagCache)
	assert.Zero(t, client.etagBytes)
}

// cachedKeys returns the cached keys, most recently used first.
func cachedKeys(c *LiveClient) []string {
	c.etagMu.Lock()
	defer c.etagMu.Unlock()
	var keys []string
	if c.etagLRU == nil {
		return keys
	}
	for el := c.etagLRU.Front(); el != nil; el = el.Next() {
		keys = append(keys, el.Value.(*etagEntry).key)
	}
	return keys
}

// TestEtagCache_EvictsLeastRecentlyUsed: a key that keeps being looked up
// survives, and the least recently used one is evicted first.
func TestEtagCache_EvictsLeastRecentlyUsed(t *testing.T) {
	client := New("tok")
	for i := range etagCacheLimit {
		client.storeCachedETag(fmt.Sprintf("k%d", i), "e", []byte("1"))
	}
	// k0 is the oldest store, but it is hot: a lookup marks it recent.
	_, ok := client.lookupCachedETag("k0")
	require.True(t, ok)

	client.storeCachedETag("new", "e", []byte("1"))
	keys := cachedKeys(client)
	assert.Len(t, keys, etagCacheLimit)
	assert.Contains(t, keys, "k0", "a recently used entry survives eviction")
	assert.NotContains(t, keys, "k1", "the least recently used entry is evicted first")
	assert.Equal(t, "new", keys[0])
}

// TestEtagCache_EntryBoundEvicts: exceeding etagCacheLimit evicts only as
// many entries as needed, not the whole cache.
func TestEtagCache_EntryBoundEvicts(t *testing.T) {
	client := New("tok")
	for i := range etagCacheLimit + 3 {
		client.storeCachedETag(fmt.Sprintf("k%d", i), "e", []byte("1"))
	}
	keys := cachedKeys(client)
	assert.Len(t, keys, etagCacheLimit)
	for i := range 3 {
		assert.NotContains(t, keys, fmt.Sprintf("k%d", i))
	}
	assert.Contains(t, keys, "k3")
	client.etagMu.Lock()
	assert.Equal(t, etagCacheLimit, client.etagBytes)
	client.etagMu.Unlock()
}

// TestEtagCache_ByteBoundEvicts: exceeding etagMaxTotalBytes evicts the
// least recently used entries until the total fits.
func TestEtagCache_ByteBoundEvicts(t *testing.T) {
	client := New("tok")
	body := make([]byte, etagMaxBodyBytes)
	n := etagMaxTotalBytes / etagMaxBodyBytes
	for i := range n {
		client.storeCachedETag(fmt.Sprintf("k%d", i), "e", body)
	}
	require.Len(t, cachedKeys(client), n)

	client.storeCachedETag("one-more", "e", []byte("x"))
	keys := cachedKeys(client)
	assert.NotContains(t, keys, "k0", "the least recently used entry makes room")
	assert.Contains(t, keys, "k1")
	assert.Contains(t, keys, "one-more")
	client.etagMu.Lock()
	defer client.etagMu.Unlock()
	assert.LessOrEqual(t, client.etagBytes, etagMaxTotalBytes)
	assert.Equal(t, (n-1)*etagMaxBodyBytes+1, client.etagBytes)
}

// TestEtagCache_ReplaceAdjustsBytes: storing over an existing key replaces
// its byte count instead of adding to it.
func TestEtagCache_ReplaceAdjustsBytes(t *testing.T) {
	client := New("tok")
	client.storeCachedETag("k", "e1", []byte("1"))
	client.storeCachedETag("k", "e2", []byte("123"))
	client.etagMu.Lock()
	defer client.etagMu.Unlock()
	assert.Equal(t, 3, client.etagBytes)
	assert.Len(t, client.etagCache, 1)
}

// TestGetCached_CachedBodyNotAliased: the cache keeps its own copy of the
// body, so mutating a fetched body cannot corrupt it.
func TestGetCached_CachedBodyNotAliased(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		json.NewEncoder(w).Encode(runsBody("in_progress"))
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	path := "/repos/org/repo/actions/runs?per_page=1"
	res, err := client.fetchConditional(context.Background(), client.baseURL+path, path)
	require.NoError(t, err)
	for i := range res.body {
		res.body[i] = 'X'
	}
	client.etagMu.Lock()
	cached := client.etagCache[client.baseURL+path].Value.(*etagEntry).body
	client.etagMu.Unlock()
	assert.True(t, json.Valid(cached), "the cached body must not alias the returned one")

	// A 304 returns the cached body; mutating that result must not reach
	// the cache either.
	notModified, err := client.fetchConditional(context.Background(), client.baseURL+path, path)
	require.NoError(t, err)
	for i := range notModified.body {
		notModified.body[i] = 'X'
	}
	client.etagMu.Lock()
	cached = client.etagCache[client.baseURL+path].Value.(*etagEntry).body
	client.etagMu.Unlock()
	assert.True(t, json.Valid(cached), "the 304 result must not alias the cache")
}

// TestGetCached_ReadErrorNamesPath: a body read failure says which
// request failed.
func TestGetCached_ReadErrorNamesPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"workflow_runs":`))
		// Close with the body short of Content-Length.
		hj, ok := w.(http.Hijacker)
		if !assert.True(t, ok) {
			return
		}
		conn, _, err := hj.Hijack()
		if !assert.NoError(t, err) {
			return
		}
		conn.Close()
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListWorkflowRuns(context.Background(), "org", "repo", "fullsend.yaml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read response /repos/org/repo/actions/workflows/fullsend.yaml/runs")
}

// TestGetCached_304AfterRetry: a retried conditional GET keeps its
// If-None-Match, and a 304 after a 5xx retry serves the cached body.
func TestGetCached_304AfterRetry(t *testing.T) {
	var calls atomic.Int32
	var inm []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		mu.Lock()
		inm = append(inm, r.Header.Get("If-None-Match"))
		mu.Unlock()
		switch n {
		case 1:
			w.Header().Set("ETag", `"v1"`)
			json.NewEncoder(w).Encode(runsBody("in_progress"))
		case 2:
			w.WriteHeader(http.StatusBadGateway)
		default:
			w.WriteHeader(http.StatusNotModified)
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	ctx := context.Background()
	_, err := client.ListWorkflowRuns(ctx, "org", "repo", "fullsend.yaml")
	require.NoError(t, err)
	runs, err := client.ListWorkflowRuns(ctx, "org", "repo", "fullsend.yaml")
	require.NoError(t, err)
	assert.Equal(t, "in_progress", runs[0].Status, "the 304 after a retried 502 serves the cached body")
	assert.Equal(t, int32(3), calls.Load())
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"", `"v1"`, `"v1"`}, inm, "the retry keeps If-None-Match")
}

// TestFetchConditional_InvalidJSONNotStored: the cache gate itself
// rejects a malformed ETagged body, before any caller decodes it.
func TestFetchConditional_InvalidJSONNotStored(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"bad"`)
		w.Write([]byte("{not json"))
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	path := "/repos/org/repo/actions/runs?per_page=1"
	res, err := client.fetchConditional(context.Background(), client.baseURL+path, path)
	require.NoError(t, err)
	assert.Equal(t, "{not json", string(res.body), "the body is still returned to the caller")
	client.etagMu.Lock()
	defer client.etagMu.Unlock()
	assert.Empty(t, client.etagCache)
}

// TestGetCached_LeaderCancelDoesNotFailWaiter: when the caller whose
// request is shared gives up, a waiter with its own live context still
// gets the result rather than the other caller's cancellation (#6797
// review).
func TestGetCached_LeaderCancelDoesNotFailWaiter(t *testing.T) {
	received := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- struct{}{}
		<-release
		w.Header().Set("ETag", `"v1"`)
		json.NewEncoder(w).Encode(runsBody("in_progress"))
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderErr := make(chan error, 1)
	go func() {
		_, err := client.ListWorkflowRuns(leaderCtx, "org", "repo", "fullsend.yaml")
		leaderErr <- err
	}()
	<-received // the leader's request is in flight

	waiterErr := make(chan error, 1)
	var waiterRuns []forge.WorkflowRun
	go func() {
		runs, err := client.ListWorkflowRuns(context.Background(), "org", "repo", "fullsend.yaml")
		waiterRuns = runs
		waiterErr <- err
	}()
	time.Sleep(50 * time.Millisecond) // let the waiter join the flight
	cancelLeader()
	select {
	case err := <-leaderErr:
		require.ErrorIs(t, err, context.Canceled, "the leader stops on its own context")
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("the leader did not stop on its own cancelled context")
	}

	close(release)
	select {
	case err := <-waiterErr:
		require.NoError(t, err, "the waiter must not inherit the leader's cancellation")
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter did not get the shared result")
	}
	require.Len(t, waiterRuns, 1)
}

// TestGetCached_WaiterHonoursOwnDeadline: a caller waiting on another
// caller's in-flight request stops at its own deadline.
func TestGetCached_WaiterHonoursOwnDeadline(t *testing.T) {
	received := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- struct{}{}
		<-release
		w.Header().Set("ETag", `"v1"`)
		json.NewEncoder(w).Encode(runsBody("in_progress"))
	}))
	defer srv.Close()
	defer close(release)

	client := newTestClient(t, srv)
	go client.ListWorkflowRuns(context.Background(), "org", "repo", "fullsend.yaml") //nolint:errcheck
	<-received

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := client.ListWorkflowRuns(ctx, "org", "repo", "fullsend.yaml")
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter did not return at its own deadline")
	}
}

// TestFetchConditional_304WithoutEntryIsAnError: a 304 for a request sent
// without If-None-Match is reported, not decoded as an empty body.
func TestFetchConditional_304WithoutEntryIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotModified)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.ListWorkflowRuns(context.Background(), "org", "repo", "fullsend.yaml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "304 Not Modified without a cached entry")
}

// TestGetCached_CancelledCallerStartsNoFetch: a caller whose context
// is already done returns at once without starting a request.
func TestGetCached_CancelledCallerStartsNoFetch(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := client.ListWorkflowRuns(ctx, "org", "repo", "fullsend.yaml")
	require.ErrorIs(t, err, context.Canceled)
	time.Sleep(50 * time.Millisecond)
	assert.Zero(t, calls.Load(), "no request is started for a caller that already gave up")
}

// TestGetCached_UncacheableResponseDropsStaleEntry: when a new 200 cannot
// be cached (here: no ETag), the previous entry is dropped instead of
// being sent as If-None-Match forever.
func TestGetCached_UncacheableResponseDropsStaleEntry(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.Header().Set("ETag", `"v1"`)
			json.NewEncoder(w).Encode(runsBody("in_progress"))
		case 2:
			assert.Equal(t, `"v1"`, r.Header.Get("If-None-Match"))
			json.NewEncoder(w).Encode(runsBody("completed")) // no ETag
		default:
			assert.Empty(t, r.Header.Get("If-None-Match"), "the stale entry must be dropped")
			json.NewEncoder(w).Encode(runsBody("completed"))
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	ctx := context.Background()
	for i, want := range []string{"in_progress", "completed", "completed"} {
		runs, err := client.ListWorkflowRuns(ctx, "org", "repo", "fullsend.yaml")
		require.NoError(t, err)
		assert.Equal(t, want, runs[0].Status, "poll %d", i)
	}
	assert.Empty(t, cachedKeys(client))
}

// TestGetCached_AbandonedFetchStillFillsCache: when every caller leaves,
// the detached fetch completes and caches its result for the next caller.
func TestGetCached_AbandonedFetchStillFillsCache(t *testing.T) {
	received := make(chan struct{}, 1)
	release := make(chan struct{})
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			received <- struct{}{}
			<-release
			w.Header().Set("ETag", `"v1"`)
			json.NewEncoder(w).Encode(runsBody("in_progress"))
			return
		}
		assert.Equal(t, `"v1"`, r.Header.Get("If-None-Match"), "the abandoned fetch filled the cache")
		w.WriteHeader(http.StatusNotModified)
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := client.ListWorkflowRuns(ctx, "org", "repo", "fullsend.yaml")
		errc <- err
	}()
	<-received
	cancel()
	require.ErrorIs(t, <-errc, context.Canceled)
	close(release)

	require.Eventually(t, func() bool { return len(cachedKeys(client)) == 1 }, 5*time.Second, 10*time.Millisecond)
	runs, err := client.ListWorkflowRuns(context.Background(), "org", "repo", "fullsend.yaml")
	require.NoError(t, err)
	assert.Equal(t, "in_progress", runs[0].Status)
}

func writeBlobTestFile(t *testing.T, size int) (string, []byte) {
	t.Helper()
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i * 7)
	}
	path := filepath.Join(t.TempDir(), "blob.bin")
	require.NoError(t, os.WriteFile(path, content, 0o644))
	return path, content
}

// assertBlobUpload validates a blob upload request. It is called from httptest
// handler goroutines, so it uses nonfatal assertions and reports whether the
// upload was valid so the handler can respond with an explicit error.
func assertBlobUpload(t *testing.T, r *http.Request, want []byte) bool {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	if !assert.NoError(t, err) {
		return false
	}
	ok := assert.Equal(t, int64(len(body)), r.ContentLength, "uploaded bytes must match ContentLength")
	ok = assert.Equal(t, blobJSONLength(int64(len(want))), int64(len(body))) && ok
	var parsed map[string]string
	if !assert.NoError(t, json.Unmarshal(body, &parsed)) {
		return false
	}
	ok = assert.Equal(t, "base64", parsed["encoding"]) && ok
	decoded, err := base64.StdEncoding.DecodeString(parsed["content"])
	if !assert.NoError(t, err) {
		return false
	}
	return assert.Equal(t, want, decoded) && ok
}

func TestCreateBlobFromFile_RetryReplaysFullFile(t *testing.T) {
	path, content := writeBlobTestFile(t, 200*1024+1)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/repos/org/repo/git/blobs", r.URL.Path)
		if attempts.Add(1) == 1 {
			// Consume the first body fully, then ask for a retry.
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if !assertBlobUpload(t, r, content) {
			http.Error(w, "invalid blob upload", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]string{"sha": "blobsha"})
	}))
	defer srv.Close()

	sha, err := newTestClient(t, srv).createBlobFromFile(context.Background(), "org", "repo", path)
	require.NoError(t, err)
	assert.Equal(t, "blobsha", sha)
	assert.Equal(t, int32(2), attempts.Load())
}

func TestCreateBlobFromFile_RedirectReplaysBody(t *testing.T) {
	path, content := writeBlobTestFile(t, 50*1024+2)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/org/repo/git/blobs":
			_, _ = io.Copy(io.Discard, r.Body)
			http.Redirect(w, r, "/redirected/blobs", http.StatusTemporaryRedirect)
		case "/redirected/blobs":
			hits.Add(1)
			assert.Equal(t, http.MethodPost, r.Method)
			if !assertBlobUpload(t, r, content) {
				http.Error(w, "invalid blob upload", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"sha": "blobsha"})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	sha, err := newTestClient(t, srv).createBlobFromFile(context.Background(), "org", "repo", path)
	require.NoError(t, err)
	assert.Equal(t, "blobsha", sha)
	assert.Equal(t, int32(1), hits.Load())
}

func TestCreateBlobFromFile_TooLargeNamesSizeAndLimit(t *testing.T) {
	path, _ := writeBlobTestFile(t, 1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusUnprocessableEntity)
		json.NewEncoder(w).Encode(map[string]string{"message": "Sorry, your input was too large to process"})
	}))
	defer srv.Close()

	_, err := newTestClient(t, srv).createBlobFromFile(context.Background(), "org", "repo", path)
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "file is 1024 bytes")
	assert.Contains(t, msg, fmt.Sprintf("a %d-byte base64 request body", blobJSONLength(1024)))
	assert.Contains(t, msg, "single-request limit")
	assert.Contains(t, msg, "issues/10287")
	assert.Contains(t, msg, "too large to process", "GitHub's message is kept")
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusUnprocessableEntity, apiErr.StatusCode)
}

func TestBlobTooLargeError_DetailMessageOnly(t *testing.T) {
	apiErr := &APIError{
		StatusCode: http.StatusUnprocessableEntity,
		Message:    "Validation Failed",
		Errors:     []APIErrorDetail{{Message: "Input was too large to process"}},
	}
	err := blobTooLargeError(apiErr, 1024, 2048)
	assert.Contains(t, err.Error(), "single-request limit")
	assert.ErrorIs(t, err, apiErr)
}

func TestCreateBlobFromFile_Other422Unchanged(t *testing.T) {
	path, _ := writeBlobTestFile(t, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusUnprocessableEntity)
		json.NewEncoder(w).Encode(map[string]string{"message": "Validation Failed"})
	}))
	defer srv.Close()

	_, err := newTestClient(t, srv).createBlobFromFile(context.Background(), "org", "repo", path)
	require.Error(t, err)
	assert.Equal(t, "github api: 422 Validation Failed", err.Error())
}

func TestListInheritedRepoVariables_BlankValuePresence(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"total_count": 3, "variables": []map[string]string{{"name": "EMPTY", "value": ""}, {"name": "SPACE", "value": " \t"}, {"name": "SET", "value": "identifier"}}})
	}))
	defer srv.Close()
	vars, err := newTestClient(t, srv).ListInheritedRepoVariables(context.Background(), "myorg", "myrepo")
	require.NoError(t, err)
	require.Len(t, vars, 3)
	for i, expected := range []bool{false, false, true} {
		require.NotNil(t, vars[i].NonBlank)
		assert.Equal(t, expected, *vars[i].NonBlank)
	}
}

func TestListInheritedRepoVariables_RateLimitIsNotForbidden(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"message": "API rate limit exceeded"})
	}))
	defer srv.Close()
	client := newTestClient(t, srv)
	client.afterFunc = noWaitAfter
	_, err := client.ListInheritedRepoVariables(context.Background(), "myorg", "myrepo")
	require.Error(t, err)
	assert.True(t, IsRateLimitError(err))
	assert.False(t, forge.IsForbidden(err))
}

func TestGetRepoVariableInfo(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusNotFound, http.StatusForbidden} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/repos/acme/api/actions/variables/IDENTIFIER", r.URL.Path)
				w.WriteHeader(status)
				json.NewEncoder(w).Encode(map[string]string{"value": "identifier"})
			}))
			defer srv.Close()
			v, exists, err := newTestClient(t, srv).GetRepoVariableInfo(context.Background(), "acme", "api", "IDENTIFIER")
			assert.False(t, v.FileType)
			assert.False(t, v.Masked)
			if status == http.StatusForbidden {
				require.Error(t, err)
				assert.False(t, exists)
			} else {
				require.NoError(t, err)
				assert.Equal(t, status == http.StatusOK, exists)
			}
			if exists {
				assert.Equal(t, "identifier", v.Value)
			}
		})
	}
}

func TestGetIssuePullRequestMarker(t *testing.T) {
	for _, tt := range []struct {
		name, payload string
		want          bool
	}{
		{"issue", `{"number":1,"state":"open"}`, false},
		{"null", `{"number":1,"state":"open","pull_request":null}`, false},
		{"pull request", `{"number":1,"state":"open","pull_request":{"url":"https://api.github.com/repos/o/r/pulls/1"}}`, true},
		{"empty marker", `{"number":1,"state":"closed","pull_request":{}}`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/repos/o/r/issues/1", r.URL.Path)
				_, _ = w.Write([]byte(tt.payload))
			}))
			defer srv.Close()
			issue, err := newTestClient(t, srv).GetIssue(context.Background(), "o", "r", 1)
			require.NoError(t, err)
			assert.Equal(t, tt.want, issue.IsPullRequest)
		})
	}
}

func TestGetRawFileContentAtRef_RawMediaType(t *testing.T) {
	var gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/repos/acme/widgets/contents/harness/triage.yaml", r.URL.Path)
		require.Equal(t, "deadbeef", r.URL.Query().Get("ref"))
		gotAccept = r.Header.Get("Accept")
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte("role: triage\n"))
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	data, err := client.GetRawFileContentAtRef(context.Background(), "acme", "widgets", "harness/triage.yaml", "deadbeef")
	require.NoError(t, err)
	assert.Equal(t, "application/vnd.github.raw", gotAccept,
		"the raw media type is requested so files over the 1 MiB JSON limit are served")
	assert.Equal(t, "role: triage\n", string(data))
}

func TestGetRawFileContentAtRef_JSONFallback(t *testing.T) {
	// A server that ignores the raw media type and answers with the JSON
	// representation (the GitHub API-compatible emulators do) still works.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"type":     "file",
			"content":  base64.StdEncoding.EncodeToString([]byte("role: triage\n")),
			"encoding": "base64",
			"size":     len("role: triage\n"),
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	data, err := client.GetRawFileContentAtRef(context.Background(), "acme", "widgets", "harness/triage.yaml", "deadbeef")
	require.NoError(t, err)
	assert.Equal(t, "role: triage\n", string(data))
}

func TestGetRawFileContentAtRef_EmptyContentForNonEmptyFileFails(t *testing.T) {
	// The over-1-MiB JSON representation: GitHub returns encoding "none"
	// and empty content. That must fail explicitly, not decode to empty
	// bytes that then get cached as an empty file.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"type":     "file",
			"content":  "",
			"encoding": "none",
			"size":     2 << 20,
		})
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	_, err := client.GetRawFileContentAtRef(context.Background(), "acme", "widgets", "big.bin", "deadbeef")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "raw media type")
	assert.Contains(t, err.Error(), "encoding \"none\"")
}

func TestGetRawFileContentAtRef_RawJSONFileIsNotAnEnvelope(t *testing.T) {
	// With the raw media type requested, a JSON Content-Type can also be a
	// raw JSON file served with its own type. It must be returned as the
	// file's bytes, not decoded as a (field-less) contents envelope that
	// silently yields empty content.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"labels":["bug","documentation"],"count":2}`))
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	data, err := client.GetRawFileContentAtRef(context.Background(), "acme", "widgets", "config/labels.json", "deadbeef")
	require.NoError(t, err)
	assert.Equal(t, `{"labels":["bug","documentation"],"count":2}`, string(data))
}

func TestGetRawFileContentAtRef_JSONWithCommonKeysIsNotAnEnvelope(t *testing.T) {
	// A top-level "type" or "size" key is common in ordinary JSON files
	// (JSON schemas say "type":"object"; manifests carry sizes). With the
	// raw media type requested such a file can be served as
	// application/json; it must be returned verbatim, not decoded as a
	// contents envelope that silently yields empty content.
	body := `{"type":"object","properties":{"labels":{"type":"array"}},"size":3}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	data, err := client.GetRawFileContentAtRef(context.Background(), "acme", "widgets", "schemas/labels.schema.json", "deadbeef")
	require.NoError(t, err)
	assert.Equal(t, body, string(data))
}

func TestGetRawFileContentAtRef_JSONNonFileOrRawFile(t *testing.T) {
	// A server that ignores the raw media type answers a directory with a
	// JSON array of entries, and a symlink or submodule with an object of
	// that type and no content. Those must error, as they did before the
	// raw media type, not come back as the file's bytes. Any other JSON
	// body — arrays that are not entry listings, objects that are not
	// type "file" envelopes — is a raw JSON file and returned verbatim.
	tests := []struct {
		name    string
		body    string
		wantErr string
	}{
		{
			name:    "directory listing",
			body:    `[{"type":"file","name":"a.md","path":"skills/a.md","sha":"abc"},{"type":"dir","name":"checks","path":"skills/checks","sha":"def"}]`,
			wantErr: "is a directory",
		},
		{
			name:    "symlink object",
			body:    `{"type":"symlink","target":"../other","size":8,"name":"link","path":"skills/link","sha":"abc"}`,
			wantErr: "is a symlink",
		},
		{
			name:    "submodule object",
			body:    `{"type":"submodule","submodule_git_url":"https://github.com/o/r.git","size":0,"name":"sub","path":"sub","sha":"abc"}`,
			wantErr: "is a submodule",
		},
		{
			name: "raw JSON file with an encoding key",
			body: `{"encoding":"utf-8","labels":["bug"]}`,
		},
		{
			name: "raw JSON file with encoding and content keys",
			body: `{"encoding":"base64","content":"aGVsbG8=","note":"not a contents entry"}`,
		},
		{
			name: "raw JSON array file",
			body: `["bug","documentation"]`,
		},
		{
			name: "raw JSON array of objects that are not entries",
			body: `[{"type":"object","path":"x"}]`,
		},
		{
			name: "empty raw JSON array file",
			body: `[]`,
		},
		{
			name: "raw JSON object typed as a dir without path and sha",
			body: `{"type":"dir","name":"docs"}`,
		},
		{
			name: "raw JSON array-like text that is not JSON",
			body: `[not json`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			client := newTestClient(t, srv)
			data, err := client.GetRawFileContentAtRef(context.Background(), "acme", "widgets", "skills/x", "deadbeef")
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Nil(t, data)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.body, string(data))
		})
	}
}

func TestSameOriginRedirect(t *testing.T) {
	req := func(t *testing.T, raw string) *http.Request {
		t.Helper()
		r, err := http.NewRequest(http.MethodGet, raw, nil)
		require.NoError(t, err)
		return r
	}
	const from = "https://ghe.example.com/api/v3/repos/o/r/contents/a"
	tests := []struct {
		name string
		to   string
		ok   bool
	}{
		{name: "same origin, other path", to: "https://ghe.example.com/api/v3/repos/o/renamed/contents/a", ok: true},
		{name: "host in another case", to: "https://GHE.Example.com/api/v3/x", ok: true},
		{name: "explicit default port", to: "https://ghe.example.com:443/api/v3/x", ok: true},
		{name: "another host", to: "https://evil.example.net/api/v3/x"},
		{name: "subdomain", to: "https://cdn.ghe.example.com/x"},
		{name: "parent domain", to: "https://example.com/x"},
		{name: "http downgrade", to: "http://ghe.example.com/api/v3/x"},
		{name: "other port", to: "https://ghe.example.com:8443/api/v3/x"},
		{name: "internal address", to: "https://169.254.169.254/latest/meta-data"},
		{name: "loopback IP literal", to: "https://127.0.0.1/api/v3/x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := sameOriginRedirect(req(t, tt.to), []*http.Request{req(t, from)})
			if tt.ok {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "not the same origin")
		})
	}

	t.Run("each hop is checked", func(t *testing.T) {
		via := []*http.Request{req(t, from), req(t, "https://ghe.example.com/api/v3/hop")}
		assert.Error(t, sameOriginRedirect(req(t, "https://evil.example.net/x"), via))
	})
	t.Run("hop limit", func(t *testing.T) {
		via := make([]*http.Request, maxSameOriginRedirects)
		for i := range via {
			via[i] = req(t, from)
		}
		assert.ErrorContains(t, sameOriginRedirect(req(t, from), via), "stopped after")
	})
}

// TestWithSameOriginRedirects checks the policy on a live client: a
// same-origin redirect (GitHub's renamed-repository 301) is followed with
// the token, while a redirect to another host is refused before any request
// reaches it, so the token never leaves the configured host.
func TestWithSameOriginRedirects(t *testing.T) {
	var otherHits []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHits = append(otherHits, r.Header.Get("Authorization"))
		_, _ = io.WriteString(w, "stolen")
	}))
	defer other.Close()
	otherURL, err := url.Parse(other.URL)
	require.NoError(t, err)

	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		switch {
		case strings.Contains(r.URL.Path, "/repos/o/old/"):
			http.Redirect(w, r, strings.Replace(r.URL.RequestURI(), "/repos/o/old/", "/repos/o/new/", 1), http.StatusMovedPermanently)
		case strings.Contains(r.URL.Path, "/repos/o/away/"):
			// Same port, another host name: Go would keep the token on a
			// same-host or subdomain hop, never on this one, but it must
			// be refused outright either way.
			http.Redirect(w, r, "http://localhost:"+otherURL.Port()+"/x", http.StatusFound)
		default:
			w.Header().Set("Content-Type", "application/vnd.github.raw")
			_, _ = io.WriteString(w, "content")
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv).WithSameOriginRedirects()

	data, err := client.GetRawFileContentAtRef(context.Background(), "o", "old", "a.md", "main")
	require.NoError(t, err)
	assert.Equal(t, "content", string(data))
	assert.Equal(t, []string{"Bearer test-token", "Bearer test-token"}, auth)

	_, err = client.GetRawFileContentAtRef(context.Background(), "o", "away", "a.md", "main")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not the same origin")
	assert.Empty(t, otherHits, "a cross-origin redirect target must get no request")

	// Without the policy the same redirect is followed (Go's default).
	plain := newTestClient(t, srv)
	_, err = plain.GetRawFileContentAtRef(context.Background(), "o", "away", "a.md", "main")
	require.NoError(t, err)
	assert.Len(t, otherHits, 1)
}
