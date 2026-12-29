package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestInheritedRepoSecretExists_VisibilityAndLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "100", r.URL.Query().Get("per_page"))
		if r.URL.Path == "/repos/acme/web/actions/organization-secrets" {
			_, _ = io.WriteString(w, `{"total_count":0,"secrets":[]}`)
			return
		}
		assert.Equal(t, "/repos/acme/api/actions/organization-secrets", r.URL.Path)
		// Out-of-order pages: the last page displaces Z from the first 100.
		var secrets []map[string]string
		switch r.URL.Query().Get("page") {
		case "1":
			for i := range 99 {
				secrets = append(secrets, map[string]string{"name": fmt.Sprintf("A_%02d", i)})
			}
			secrets = append(secrets, map[string]string{"name": "Z"})
		case "2":
			secrets = append(secrets, map[string]string{"name": forge.SecretOpenAIAPIKey})
		default:
			t.Errorf("unexpected request: %s", r.URL)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 101, "secrets": secrets})
	}))
	t.Cleanup(srv.Close)
	client := newTestClient(t, srv)
	for _, tc := range []struct {
		repo, name string
		want       bool
	}{
		{"api", forge.SecretOpenAIAPIKey, true},
		{"web", forge.SecretOpenAIAPIKey, false},
		{"api", "Z", false},
		{"api", "a_00", true},
	} {
		found, err := client.InheritedRepoSecretExists(context.Background(), "acme", tc.repo, tc.name)
		require.NoError(t, err)
		assert.Equal(t, tc.want, found, "%s/%s", tc.repo, tc.name)
	}
}

func TestInheritedRepoSecretExists_Errors(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body, owner string
		want        string
	}{
		{"forbidden", 403, "", "", "Secrets: read"},
		{"unauthorized", 401, "", "", "Secrets: read"},
		{"rate limited", 403, `{"message":"API rate limit exceeded"}`, "", "rate limit"},
		{"personal", 422, "", `{"owner":{"type":"User","login":"Alice"}}`, ""},
		{"inaccessible", 404, "", `{"owner":{"type":"Organization","login":"alice"}}`, "404"},
		{"owner unknown", 422, "", "{", "verify repository owner"},
		{"invalid JSON", 200, "{", "", "decode"},
		{"missing total", 200, `{"secrets":[]}`, "", "incomplete"},
		{"missing list", 200, `{"total_count":0}`, "", "incomplete"},
		{"over count", 200, `{"total_count":1,"secrets":[{"name":"A"},{"name":"B"}]}`, "", "incomplete"},
		{"incomplete", 200, `{"total_count":1,"secrets":[]}`, "", "incomplete"},
		{"missing name", 200, `{"total_count":1,"secrets":[{}]}`, "", "missing organization secret name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var called atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/repos/alice/repo" {
					assert.NotEmpty(t, tc.owner)
					_, _ = io.WriteString(w, tc.owner)
					return
				}
				assert.Equal(t, "/repos/alice/repo/actions/organization-secrets", r.URL.Path)
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "1", r.URL.Query().Get("page"))
				called.Store(true)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(srv.Close)
			client := newTestClient(t, srv)
			client.afterFunc = noWaitAfter
			found, err := client.InheritedRepoSecretExists(context.Background(), "alice", "repo", forge.SecretOpenAIAPIKey)
			require.True(t, called.Load())
			assert.False(t, found)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
			assert.Equal(t, tc.want == "Secrets: read", forge.IsForbidden(err))
		})
	}
}

func TestInheritedRepoSecretExists_PaginationErrors(t *testing.T) {
	page := `{"total_count":10001,"secrets":[` + strings.Repeat(`{"name":"KEY"},`, 99) + `{"name":"LAST"}]}`
	for _, tc := range []struct {
		name   string
		status int
		pages  int32
		want   string
	}{
		{"limit", http.StatusOK, 100, "pagination exceeded 100 pages"},
		{"page two not found", http.StatusNotFound, 2, "page 2"},
		{"page two unprocessable", http.StatusUnprocessableEntity, 2, "page 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				assert.Equal(t, "/repos/acme/api/actions/organization-secrets", r.URL.Path, "no owner fallback after page one")
				assert.Equal(t, fmt.Sprint(n), r.URL.Query().Get("page"))
				if n == 2 && tc.status != http.StatusOK {
					w.WriteHeader(tc.status)
					return
				}
				_, _ = io.WriteString(w, page)
			}))
			t.Cleanup(srv.Close)
			found, err := newTestClient(t, srv).InheritedRepoSecretExists(context.Background(), "acme", "api", "KEY")
			require.Equal(t, tc.pages, calls.Load())
			require.ErrorContains(t, err, tc.want)
			assert.False(t, found)
			if tc.status != http.StatusOK {
				var apiErr *APIError
				require.ErrorAs(t, err, &apiErr)
				assert.Equal(t, tc.status, apiErr.StatusCode)
			}
		})
	}
}
