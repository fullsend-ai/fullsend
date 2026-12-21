package tracker_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/internal/tracker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Exercise the real decoder and tracker together: GitHub's issue endpoint
// returns PRs too, but this command must never close or comment on one.
func TestGitHubTransitionRejectsPRWithoutWrites(t *testing.T) {
	for _, state := range []string{"open", "closed"} {
		for _, comment := range []tracker.Body{"", "Completed"} {
			t.Run(state+"/"+string(comment), func(t *testing.T) {
				var methods []string
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					methods = append(methods, r.Method)
					if r.Method == http.MethodGet {
						assert.Equal(t, "/repos/owner/repo/issues/42", r.URL.Path)
						_, _ = fmt.Fprintf(w, `{"number":42,"state":%q,"pull_request":{"url":"https://api.github.com/repos/owner/repo/pulls/42"}}`, state)
						return
					}
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{}`))
				}))
				defer srv.Close()
				client := tracker.NewForgeClient(github.New("test-token").WithBaseURL(srv.URL))
				result, err := client.TransitionIssue(context.Background(), "owner/repo", 42, tracker.TransitionOptions{State: "closed", Comment: comment})
				require.ErrorContains(t, err, "pull request, not an issue")
				assert.Nil(t, result)
				assert.Equal(t, []string{http.MethodGet}, methods)
			})
		}
	}
}

// Each accepted close reason reaches GitHub as its native state_reason, and
// the comment is posted after the close.
func TestGitHubTransitionCloseReasons(t *testing.T) {
	for reason, want := range map[string]string{"completed": "completed", "not-planned": "not_planned", "duplicate": "duplicate"} {
		t.Run(reason, func(t *testing.T) {
			var requests []string
			var patch map[string]string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.Method+" "+r.URL.Path)
				switch r.Method {
				case http.MethodGet:
					_, _ = w.Write([]byte(`{"number":42,"state":"open"}`))
				case http.MethodPatch:
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&patch))
					_, _ = w.Write([]byte(`{}`))
				default:
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"id":1}`))
				}
			}))
			defer srv.Close()
			client := tracker.NewForgeClient(github.New("test-token").WithBaseURL(srv.URL))
			result, err := client.TransitionIssue(context.Background(), "owner/repo", 42, tracker.TransitionOptions{State: "closed", CloseReason: reason, Comment: "Closing"})
			require.NoError(t, err)
			assert.True(t, result.Changed)
			assert.Equal(t, map[string]string{"state": "closed", "state_reason": want}, patch)
			assert.Equal(t, []string{
				"GET /repos/owner/repo/issues/42",
				"PATCH /repos/owner/repo/issues/42",
				"POST /repos/owner/repo/issues/42/comments",
			}, requests)
		})
	}
}
