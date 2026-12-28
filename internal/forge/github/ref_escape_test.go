package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// refNamesToEscape are branch names git allows that break a request path
// when put in it unescaped: "#" ends the path (feature/#123 is sent as
// heads/feature/), a bare "%" fails to parse as a URL, and a "%" before two
// hex digits is decoded into another name (rel%41x is read as relAx). The
// servers below match the decoded path, so a request only matches when it
// names the branch exactly.
var refNamesToEscape = []string{"feature/#123", "fix/100%", "rel%41x"}

// An executable file takes the Git Data path, which reads the branch head
// and then moves it with PATCH; both requests name the branch in the path.
func TestCommitFilesToBranch_EscapesBranchName(t *testing.T) {
	for _, branch := range refNamesToEscape {
		t.Run(branch, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/"+branch:
					json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "abc123"}})
				case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/commits/abc123":
					json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": "tree000"}})
				case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/trees/tree000":
					json.NewEncoder(w).Encode(map[string]any{"tree": []any{}, "truncated": false})
				case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/trees":
					w.WriteHeader(http.StatusCreated)
					json.NewEncoder(w).Encode(map[string]string{"sha": "newtree"})
				case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/commits":
					w.WriteHeader(http.StatusCreated)
					json.NewEncoder(w).Encode(map[string]string{"sha": "newcommit"})
				case r.Method == "PATCH" && r.URL.Path == "/repos/org/repo/git/refs/heads/"+branch:
					json.NewEncoder(w).Encode(map[string]any{})
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			committed, err := newTestClient(t, srv).CommitFilesToBranch(context.Background(), "org", "repo", branch, "msg",
				[]forge.TreeFile{{Path: "run.sh", Content: []byte("#!/bin/sh\n"), Mode: "100755"}})
			require.NoError(t, err)
			assert.True(t, committed)
		})
	}
}

// A stale-head answer makes branchHoldsChanges read the branch head again
// before the commit is retried.
func TestCommitFilesToBranch_StaleHeadCheckEscapesBranchName(t *testing.T) {
	for _, branch := range refNamesToEscape {
		t.Run(branch, func(t *testing.T) {
			var mutations int
			srv, calls := graphqlCommitServer(t, branch, nil, func(w http.ResponseWriter, input commitMutationInput) {
				mutations++
				assert.Equal(t, branch, input.Branch.BranchName)
				if mutations == 1 {
					graphqlCommitError(w, "STALE_DATA", staleHead)
					return
				}
				graphqlCommitOK(w, "newcommit")
			})

			committed, err := newTestClient(t, srv).CommitFilesToBranch(context.Background(), "org", "repo", branch, "msg", regularFile)
			require.NoError(t, err)
			assert.True(t, committed)
			assert.Equal(t, 2, mutations)
			var headReads int
			for _, call := range *calls {
				if call == "GET /repos/org/repo/git/ref/heads/"+branch {
					headReads++
				}
			}
			assert.Equal(t, 3, headReads, "commitFilesTo, then branchHoldsChanges, then the retried commitFilesTo")
		})
	}
}

func TestDeleteFiles_EscapesDefaultBranch(t *testing.T) {
	for _, branch := range refNamesToEscape {
		t.Run(branch, func(t *testing.T) {
			existing := []map[string]string{{"path": "stale.yml", "mode": "100644", "sha": "aaa"}}
			srv, _ := graphqlCommitServer(t, branch, existing, func(w http.ResponseWriter, input commitMutationInput) {
				assert.Equal(t, branch, input.Branch.BranchName)
				graphqlCommitOK(w, "newcommit")
			})

			deleted, err := newTestClient(t, srv).DeleteFiles(context.Background(), "org", "repo", "remove", []string{"stale.yml"})
			require.NoError(t, err)
			assert.Equal(t, 1, deleted)
		})
	}
}

func TestListRepositoryFiles_EscapesDefaultBranch(t *testing.T) {
	for _, branch := range refNamesToEscape {
		t.Run(branch, func(t *testing.T) {
			existing := []map[string]string{{"path": "README.md", "mode": "100644", "type": "blob", "sha": "aaa"}}
			srv, _ := graphqlCommitServer(t, branch, existing, nil)

			files, err := newTestClient(t, srv).ListRepositoryFiles(context.Background(), "org", "repo")
			require.NoError(t, err)
			assert.Equal(t, []string{"README.md"}, files)
		})
	}
}

func TestCreateBranch_EscapesDefaultBranch(t *testing.T) {
	for _, branch := range refNamesToEscape {
		t.Run(branch, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET" && r.URL.Path == "/repos/org/repo":
					json.NewEncoder(w).Encode(map[string]string{"default_branch": branch})
				case r.Method == "GET" && r.URL.Path == "/repos/org/repo/git/ref/heads/"+branch:
					json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": "abc123"}})
				case r.Method == "POST" && r.URL.Path == "/repos/org/repo/git/refs":
					var body map[string]string
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					assert.Equal(t, map[string]string{"ref": "refs/heads/new-branch", "sha": "abc123"}, body)
					w.WriteHeader(http.StatusCreated)
					json.NewEncoder(w).Encode(map[string]any{})
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			require.NoError(t, newTestClient(t, srv).CreateBranch(context.Background(), "org", "repo", "new-branch"))
		})
	}
}

func TestDeleteRef_EscapesRefPath(t *testing.T) {
	for _, branch := range refNamesToEscape {
		t.Run(branch, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "DELETE", r.Method)
				assert.Equal(t, "/repos/owner/repo/git/refs/heads/"+branch, r.URL.Path)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()

			require.NoError(t, newTestClient(t, srv).DeleteRef(context.Background(), "owner", "repo", "heads/"+branch))
		})
	}
}

// The existing file's SHA is read with ?ref=<branch>, so there the branch
// goes into the query string.
func TestCreateOrUpdateFileOnBranch_EscapesRefQuery(t *testing.T) {
	for _, branch := range refNamesToEscape {
		t.Run(branch, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/repos/org/repo/contents/f.txt", r.URL.Path)
				switch r.Method {
				case "GET":
					if ref := r.URL.Query().Get("ref"); ref != branch {
						t.Errorf("read the file at ref %q, want %q", ref, branch)
						w.WriteHeader(http.StatusNotFound)
						return
					}
					json.NewEncoder(w).Encode(map[string]string{"sha": "oldsha"})
				case "PUT":
					var body map[string]string
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					assert.Equal(t, branch, body["branch"])
					assert.Equal(t, "oldsha", body["sha"])
					json.NewEncoder(w).Encode(map[string]any{})
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			require.NoError(t, newTestClient(t, srv).CreateOrUpdateFileOnBranch(context.Background(), "org", "repo", branch, "f.txt", "msg", []byte("x")))
		})
	}
}

// The name is both base and head, so the test fails if either side is
// left unescaped.
func TestCompareCommits_EscapesBaseAndHead(t *testing.T) {
	for _, branch := range refNamesToEscape {
		t.Run(branch, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "GET", r.Method)
				assert.Equal(t, "/repos/owner/repo/compare/"+branch+"..."+branch, r.URL.Path)
				json.NewEncoder(w).Encode(map[string]any{"status": "identical"})
			}))
			defer srv.Close()

			status, err := newTestClient(t, srv).CompareCommits(context.Background(), "owner", "repo", branch, branch)
			require.NoError(t, err)
			assert.Equal(t, "identical", status)
		})
	}
}
