package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
	defer srv.Close()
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
		{"incomplete", 200, `{"total_count":1,"secrets":[]}`, "", "incomplete"},
		{"missing name", 200, `{"total_count":1,"secrets":[{}]}`, "", "missing organization secret name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/repos/alice/repo" {
					assert.NotEmpty(t, tc.owner)
					_, _ = io.WriteString(w, tc.owner)
					return
				}
				assert.Equal(t, "/repos/alice/repo/actions/organization-secrets", r.URL.Path)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			client := newTestClient(t, srv)
			client.afterFunc = noWaitAfter
			found, err := client.InheritedRepoSecretExists(context.Background(), "alice", "repo", forge.SecretOpenAIAPIKey)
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
