package install

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers"
)

// fakeForgejoExtClient answers the forgejo-ext driver's reads.
type fakeForgejoExtClient struct {
	login     string
	userErr   error
	ref       string
	refErr    error
	refCalls  []string
	userCalls int
}

func (c *fakeForgejoExtClient) CurrentUser(context.Context) (string, error) {
	c.userCalls++
	return c.login, c.userErr
}

func (c *fakeForgejoExtClient) GetBranchRef(_ context.Context, owner, repo, branch string) (string, error) {
	c.refCalls = append(c.refCalls, owner+"/"+repo+"@"+branch)
	return c.ref, c.refErr
}

func extEnv(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

func extClient(c *fakeForgejoExtClient, gotURL, gotToken *string) forgejoExtClientFactory {
	return func(baseURL, token string) (forgejoExtClient, error) {
		*gotURL, *gotToken = baseURL, token
		return c, nil
	}
}

func TestNewForgejoExt_ConnectsAsClientOnly(t *testing.T) {
	t.Parallel()
	client := &fakeForgejoExtClient{login: "fullsend-admin", ref: "0123456789abcdef0123456789abcdef01234567"}
	var gotURL, gotToken string
	var logged []string
	pool := PoolConfig{Logf: func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }}

	d, err := newForgejoExt(pool, extEnv(map[string]string{
		"BEHAVIOUR_FORGEJO_URL":   " http://127.0.0.1:3917/ ",
		"BEHAVIOUR_FORGEJO_TOKEN": "secret-token",
	}), extClient(client, &gotURL, &gotToken))
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:3917/", gotURL)
	assert.Equal(t, "secret-token", gotToken)
	assert.Equal(t, 1, client.userCalls, "the token is checked once")
	assert.Equal(t, []string{"fullsend-ai/agents@main"}, client.refCalls)
	require.Len(t, logged, 1)
	assert.Contains(t, logged[0], "never starts, stops, or resets")
	assert.NotContains(t, logged[0], "secret-token")

	assert.Equal(t, map[string]string{
		"FULLSEND_FORGEJO_URL":         "http://127.0.0.1:3917",
		"FULLSEND_FORGEJO_AGENTS_REPO": "fullsend-ai/agents",
		"FULLSEND_FORGEJO_AGENTS_REF":  client.ref,
	}, d.(AgentSourceEnvReporter).AgentSourceEnv())
	assert.Equal(t, ForgejoExtCapacity, d.Capacity())
	assert.Equal(t, 2, d.Capacity())

	ctx := context.Background()
	_, err = d.AllocateRepo(ctx)
	require.ErrorIs(t, err, drivers.ErrNotImplemented)
	assert.ErrorContains(t, err, "forgejo-ext install")
	require.ErrorIs(t, d.DeallocateRepo(ctx, "o/r"), drivers.ErrNotImplemented)
	require.NoError(t, d.Finalize(ctx))
	require.NoError(t, d.Finalize(ctx))
	assert.Equal(t, 1, client.userCalls, "Finalize makes no calls to the instance")
}

func TestNewForgejoExt_PinnedAgentsRef(t *testing.T) {
	t.Parallel()
	client := &fakeForgejoExtClient{login: "dev"}
	var gotURL, gotToken string
	d, err := newForgejoExt(PoolConfig{}, extEnv(map[string]string{
		"BEHAVIOUR_FORGEJO_URL":        "https://git.example.com/forgejo",
		"BEHAVIOUR_FORGEJO_TOKEN":      "tok",
		"BEHAVIOUR_FORGEJO_AGENTS_REF": "abc123",
	}), extClient(client, &gotURL, &gotToken))
	require.NoError(t, err)
	assert.Empty(t, client.refCalls, "a pinned ref is not resolved")
	assert.Equal(t, "abc123", d.(AgentSourceEnvReporter).AgentSourceEnv()["FULLSEND_FORGEJO_AGENTS_REF"])
	assert.Equal(t, "https://git.example.com/forgejo", d.(AgentSourceEnvReporter).AgentSourceEnv()["FULLSEND_FORGEJO_URL"])
}

func TestNewForgejoExt_Failures(t *testing.T) {
	t.Parallel()
	full := map[string]string{"BEHAVIOUR_FORGEJO_URL": "http://127.0.0.1:3917/", "BEHAVIOUR_FORGEJO_TOKEN": "secret-token"}
	tests := []struct {
		name      string
		vars      map[string]string
		client    *fakeForgejoExtClient
		clientErr error
		wantErr   string
		wantInfra bool
	}{
		{name: "no URL", vars: map[string]string{"BEHAVIOUR_FORGEJO_TOKEN": "secret-token"}, wantErr: "BEHAVIOUR_FORGEJO_URL and BEHAVIOUR_FORGEJO_TOKEN are required"},
		{name: "no token", vars: map[string]string{"BEHAVIOUR_FORGEJO_URL": "http://x/"}, wantErr: "are required"},
		{name: "bad URL", vars: full, clientErr: errors.New("forgejo base URL has no host"), wantErr: "forgejo-ext: forgejo base URL has no host"},
		{
			name: "rejected token", vars: full, client: &fakeForgejoExtClient{userErr: errors.New("HTTP 401")},
			wantErr: "authenticating to http://127.0.0.1:3917/ with BEHAVIOUR_FORGEJO_TOKEN: HTTP 401", wantInfra: true,
		},
		{
			name: "no agents repository", vars: full, client: &fakeForgejoExtClient{login: "a", refErr: errors.New("not found")},
			wantErr: "resolving branch main of the agent-definition repository fullsend-ai/agents", wantInfra: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := newForgejoExt(PoolConfig{}, extEnv(tc.vars), func(string, string) (forgejoExtClient, error) {
				if tc.clientErr != nil {
					return nil, tc.clientErr
				}
				return tc.client, nil
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.NotContains(t, err.Error(), "secret-token")
			assert.Equal(t, tc.wantInfra, behaviourfail.Is(err))
		})
	}
}

// TestNewForgejoExt_LiveClientReadsOnly runs the production factory
// against a fake instance and checks that it only reads from it.
func TestNewForgejoExt_LiveClientReadsOnly(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if r.Header.Get("Authorization") != "token secret-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/prefix/api/v1/user":
			_, _ = w.Write([]byte(`{"login":"fullsend-admin"}`))
		case "/prefix/api/v1/repos/fullsend-ai/agents/branches/main":
			_, _ = w.Write([]byte(`{"commit":{"id":"0123456789abcdef0123456789abcdef01234567"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BEHAVIOUR_FORGEJO_URL", srv.URL+"/prefix/")
	t.Setenv("BEHAVIOUR_FORGEJO_TOKEN", "secret-token")
	t.Setenv("BEHAVIOUR_FORGEJO_AGENTS_REF", "")

	d, err := NewForgejoExt(PoolConfig{})
	require.NoError(t, err)
	require.NoError(t, d.Finalize(context.Background()))
	mu.Lock()
	defer mu.Unlock()
	for _, c := range calls {
		assert.True(t, strings.HasPrefix(c, "GET "), "forgejo-ext only reads from the instance, got %s", c)
	}
	assert.Equal(t, []string{"GET /prefix/api/v1/user", "GET /prefix/api/v1/repos/fullsend-ai/agents/branches/main"}, calls)
}
