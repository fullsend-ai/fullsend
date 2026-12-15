package cli

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

func TestNewForgeTrackerClient_UnsupportedTracker(t *testing.T) {
	_, err := newForgeTrackerClient("servicenow", "", "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported tracker")
	assert.Contains(t, err.Error(), "servicenow")
}

func TestNewForgeTrackerClient_GitHub_NoToken(t *testing.T) {
	// With no token and no env var, GitHub falls back to `gh auth token`
	// which may or may not be available. We just verify it doesn't panic.
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	_, err := newForgeTrackerClient(trackerGitHub, "", "")
	// Error is acceptable (no token available in CI) — we're testing
	// that the code path runs without panicking.
	if err != nil {
		assert.Contains(t, err.Error(), "token")
	}
}

func TestNewForgeTrackerClient_GitHub_ExplicitToken(t *testing.T) {
	tc, err := newForgeTrackerClient(trackerGitHub, "ghp_test123", "")
	assert.NoError(t, err)
	assert.NotNil(t, tc)
}

func TestNewGitHubTrackerForgeClient_BaseURL(t *testing.T) {
	t.Setenv("GITHUB_API_URL", "https://ghes.example.com/api/v3")

	fc, err := newGitHubTrackerForgeClient("tok", "https://github.com")
	require.NoError(t, err)
	assert.Equal(t, "https://api.github.com", fc.BaseURL(), "explicit github.com must not follow GITHUB_API_URL")

	fc, err = newGitHubTrackerForgeClient("tok", "https://GitHub.com/")
	require.NoError(t, err)
	assert.Equal(t, "https://api.github.com", fc.BaseURL())

	fc, err = newGitHubTrackerForgeClient("tok", "https://other.example.com")
	require.NoError(t, err)
	assert.Equal(t, "https://other.example.com/api/v3", fc.BaseURL())

	fc, err = newGitHubTrackerForgeClient("tok", "")
	require.NoError(t, err)
	assert.Equal(t, "https://ghes.example.com/api/v3", fc.BaseURL(), "omitted base_url keeps the GITHUB_API_URL fallback")
}

func TestNewForgeTrackerClient_GitLab_NoToken(t *testing.T) {
	t.Setenv("GITLAB_TOKEN", "")
	_, err := newForgeTrackerClient(trackerGitLab, "", "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "GitLab token")
}

func TestNewForgeTrackerClient_GitLab_ExplicitToken(t *testing.T) {
	tc, err := newForgeTrackerClient(trackerGitLab, "glpat-test123", "")
	assert.NoError(t, err)
	assert.NotNil(t, tc)
}

func TestNewForgeTrackerClient_JiraNotForge(t *testing.T) {
	_, err := newForgeTrackerClient(trackerJira, "token", "")
	assert.Error(t, err)
}

const testJiraConfig = "tracker:\n  jira:\n    base_url: https://example.atlassian.net\n    project: PROJ\n"

func parseTestConfig(t *testing.T, body string) config.PerRepoConfigReader {
	t.Helper()
	reader, err := config.ParsePerRepoConfig([]byte(body))
	require.NoError(t, err)
	return reader
}

func TestNewConfiguredTrackerClient_Jira(t *testing.T) {
	t.Setenv(jira.TokenEnvVar, "jira-token")
	t.Setenv(jira.EmailEnvVar, "")

	t.Run("from fullsend dir", func(t *testing.T) {
		tc, err := newConfiguredTrackerClient(trackerJira, "", writeJiraPollConfig(t, testJiraConfig), nil)
		require.NoError(t, err)
		require.IsType(t, &tracker.JiraClient{}, tc)
	})
	t.Run("from config reader", func(t *testing.T) {
		tc, err := newConfiguredTrackerClient(trackerJira, "", "", parseTestConfig(t, testJiraConfig))
		require.NoError(t, err)
		assert.NotNil(t, tc)
	})
	t.Run("token flag rejected", func(t *testing.T) {
		_, err := newConfiguredTrackerClient(trackerJira, "flag-token", "", parseTestConfig(t, testJiraConfig))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--token is not supported with --tracker jira")
		assert.Contains(t, err.Error(), jira.TokenEnvVar)
		assert.NotContains(t, err.Error(), "flag-token")
	})
	t.Run("no config", func(t *testing.T) {
		_, err := newConfiguredTrackerClient(trackerJira, "", "", nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "tracker.jira.base_url")
		assert.Contains(t, err.Error(), "--fullsend-dir")
	})
	t.Run("selection only", func(t *testing.T) {
		_, err := newConfiguredTrackerClient(trackerJira, "", writeJiraPollConfig(t, "tracker:\n  jira: {}\n"), nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "tracker.jira.base_url")
	})
	t.Run("other provider", func(t *testing.T) {
		_, err := newConfiguredTrackerClient(trackerJira, "", "", parseTestConfig(t, "tracker:\n  github: {}\n"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "tracker.jira.base_url")
	})
	t.Run("invalid config", func(t *testing.T) {
		_, err := newConfiguredTrackerClient(trackerJira, "", writeJiraPollConfig(t, "tracker:\n  jira:\n    base_url: https://example.atlassian.net\n"), nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "project is required")
	})
	t.Run("malformed config", func(t *testing.T) {
		_, err := newConfiguredTrackerClient(trackerJira, "", writeJiraPollConfig(t, "tracker:\n  jira:\n    email: a@example.com\n"), nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "loading config for tracker settings")
	})
}

func TestNewConfiguredTrackerClient_JiraMissingToken(t *testing.T) {
	t.Setenv(jira.TokenEnvVar, "")
	_, err := newConfiguredTrackerClient(trackerJira, "", "", parseTestConfig(t, testJiraConfig))
	require.Error(t, err)
	assert.Contains(t, err.Error(), jira.TokenEnvVar)
}

func TestNewConfiguredTrackerClient_JiraLegacyTokenHint(t *testing.T) {
	t.Setenv(jira.TokenEnvVar, "")
	t.Setenv("JIRA_TOKEN", "legacy-token")
	_, err := newConfiguredTrackerClient(trackerJira, "", "", parseTestConfig(t, testJiraConfig))
	require.Error(t, err)
	assert.Contains(t, err.Error(), jira.TokenEnvVar+" is required")
	assert.Contains(t, err.Error(), "JIRA_TOKEN is no longer read; store the same token as "+
		jira.TokenEnvVar+" (and the email as "+jira.EmailEnvVar+"), or use "+
		jira.ClientIDEnvVar+" and "+jira.ClientSecretEnvVar)
	assert.Contains(t, err.Error(), "tracker.jira.base_url")
	assert.NotContains(t, err.Error(), "legacy-token")
}

func TestNewConfiguredTrackerClient_JiraLegacyTokenHintNotShownWithNewToken(t *testing.T) {
	t.Setenv(jira.TokenEnvVar, "new-token")
	t.Setenv(jira.ClientIDEnvVar, "client-id")
	t.Setenv("JIRA_TOKEN", "legacy-token")
	_, err := newConfiguredTrackerClient(trackerJira, "", "", parseTestConfig(t, testJiraConfig))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "JIRA_TOKEN is no longer read")
	assert.NotContains(t, err.Error(), "legacy-token")
}

func TestNewConfiguredTrackerClient_NonJiraIgnoresJiraConfig(t *testing.T) {
	tc, err := newConfiguredTrackerClient(trackerGitLab, "glpat-test123", writeJiraPollConfig(t, testJiraConfig), nil)
	require.NoError(t, err)
	assert.NotNil(t, tc)
}

func TestNewJiraTrackerClientFromConfig(t *testing.T) {
	t.Setenv(jira.TokenEnvVar, "jira-token")
	t.Setenv("GITHUB_ACTIONS", "")

	tc, err := newJiraTrackerClientFromConn(lookupJiraConn(parseTestConfig(t, testJiraConfig)))
	require.NoError(t, err)
	assert.NotNil(t, tc)

	_, err = newJiraTrackerClientFromConn(lookupJiraConn(nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tracker.jira.base_url")
}

func TestNewJiraTrackerClient_MasksTokenInGitHubActions(t *testing.T) {
	t.Setenv(jira.TokenEnvVar, "jira-token")
	t.Setenv("GITHUB_ACTIONS", "true")

	r, w, err := os.Pipe()
	require.NoError(t, err)
	origStderr := os.Stderr
	os.Stderr = w
	t.Cleanup(func() { os.Stderr = origStderr })

	tc, err := newJiraTrackerClientFromConn(lookupJiraConn(parseTestConfig(t, testJiraConfig)))
	os.Stderr = origStderr
	require.NoError(t, w.Close())
	require.NoError(t, err)
	assert.NotNil(t, tc)

	out, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Contains(t, string(out), "::add-mask::jira-token")
}

func TestNewJiraTrackerClient_MasksOAuthClientCredentials(t *testing.T) {
	t.Setenv(jira.TokenEnvVar, "")
	t.Setenv(jira.EmailEnvVar, "")
	t.Setenv(jira.ClientIDEnvVar, "oauth-client-id")
	t.Setenv(jira.ClientSecretEnvVar, "oauth-client-secret")
	t.Setenv("GITHUB_ACTIONS", "true")

	r, w, err := os.Pipe()
	require.NoError(t, err)
	origStderr := os.Stderr
	os.Stderr = w
	t.Cleanup(func() { os.Stderr = origStderr })

	tc, err := newJiraTrackerClientFromConn(lookupJiraConn(parseTestConfig(t, testJiraConfig)))
	os.Stderr = origStderr
	require.NoError(t, w.Close())
	require.NoError(t, err)
	assert.NotNil(t, tc)

	out, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Contains(t, string(out), "::add-mask::oauth-client-id\n")
	assert.Contains(t, string(out), "::add-mask::oauth-client-secret\n")
}

func TestNewJiraTrackerClient_EscapesMaskedToken(t *testing.T) {
	t.Setenv(jira.TokenEnvVar, "jira\n::error::x%token")
	t.Setenv("GITHUB_ACTIONS", "true")

	r, w, err := os.Pipe()
	require.NoError(t, err)
	origStderr := os.Stderr
	os.Stderr = w
	t.Cleanup(func() { os.Stderr = origStderr })

	_, err = newJiraTrackerClientFromConn(lookupJiraConn(parseTestConfig(t, testJiraConfig)))
	os.Stderr = origStderr
	require.NoError(t, w.Close())
	require.NoError(t, err)

	out, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Contains(t, string(out), "::add-mask::jira%0A::error::x%25token\n")
	assert.NotContains(t, string(out), "\n::error::")
}

// jiraGatewayServer is a TLS test server standing in for both the Jira site
// (cloud ID discovery) and the API gateway. It records the Authorization
// header of each gateway request.
type jiraGatewayServer struct {
	srv        *httptest.Server
	mu         sync.Mutex
	auth       []string
	tenantHits atomic.Int32
}

const testCloudID = "11111111-2222-3333-4444-555555555555"

func newJiraGatewayServer(t *testing.T) *jiraGatewayServer {
	t.Helper()
	g := &jiraGatewayServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/site/_edge/tenant_info", func(w http.ResponseWriter, r *http.Request) {
		g.tenantHits.Add(1)
		_, _ = w.Write([]byte(`{"cloudId":"` + testCloudID + `"}`))
	})
	mux.HandleFunc("/gw/ex/jira/"+testCloudID+"/rest/api/3/issue/PROJ-7", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.auth = append(g.auth, r.Header.Get("Authorization"))
		g.mu.Unlock()
		_, _ = w.Write([]byte(`{"key":"PROJ-7","fields":{"summary":"title"}}`))
	})
	mux.HandleFunc("/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"oauth-access","token_type":"Bearer","expires_in":3600}`))
	})
	g.srv = httptest.NewTLSServer(mux)
	t.Cleanup(g.srv.Close)
	orig := jiraScopedTestOptions
	jiraScopedTestOptions = []jira.Option{jira.WithHTTPClient(g.srv.Client()), jira.WithOAuthTokenURL(g.srv.URL + "/oauth/token")}
	t.Cleanup(func() { jiraScopedTestOptions = orig })
	return g
}

func (g *jiraGatewayServer) config() string {
	return "tracker:\n  jira:\n    base_url: " + g.srv.URL + "/site\n    api_url: " + g.srv.URL + "/gw\n    project: PROJ\n"
}

func TestNewConfiguredTrackerClient_JiraUsesGatewayAuth(t *testing.T) {
	for _, tt := range []struct {
		name, email, wantPrefix string
	}{
		{name: "service account", wantPrefix: "Bearer "},
		{name: "bot user", email: "bot@example.com", wantPrefix: "Basic "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := newJiraGatewayServer(t)
			t.Setenv(jira.TokenEnvVar, "jira-token")
			t.Setenv(jira.EmailEnvVar, tt.email)

			tc, err := newConfiguredTrackerClient(trackerJira, "", "", parseTestConfig(t, g.config()))
			require.NoError(t, err)
			issue, err := tc.GetIssue(context.Background(), "PROJ", 7)
			require.NoError(t, err)
			assert.Equal(t, g.srv.URL+"/site/browse/PROJ-7", issue.URL, "browse links stay on the site URL")

			require.Len(t, g.auth, 1)
			assert.True(t, strings.HasPrefix(g.auth[0], tt.wantPrefix), "Authorization %q, want prefix %q", g.auth[0], tt.wantPrefix)
		})
	}
}

// TestNewConfiguredTrackerClient_JiraReusesExportedAPIURL checks that a
// client started under fullsend run (a post-script) takes the cloud ID from
// the JIRA_API_URL the run exported for the same site and gateway, and
// makes no tenant_info request; any other value is ignored and the cloud
// ID is discovered.
func TestNewConfiguredTrackerClient_JiraReusesExportedAPIURL(t *testing.T) {
	tests := []struct {
		name           string
		baseURL        func(g *jiraGatewayServer) string
		apiURL         func(g *jiraGatewayServer) string
		wantTenantHits int32
	}{
		{
			name:           "exported for this site",
			baseURL:        func(g *jiraGatewayServer) string { return g.srv.URL + "/site" },
			apiURL:         func(g *jiraGatewayServer) string { return g.srv.URL + "/gw/ex/jira/" + testCloudID },
			wantTenantHits: 0,
		},
		{
			name:           "exported base URL with trailing slash",
			baseURL:        func(g *jiraGatewayServer) string { return g.srv.URL + "/site/" },
			apiURL:         func(g *jiraGatewayServer) string { return g.srv.URL + "/gw/ex/jira/" + testCloudID },
			wantTenantHits: 0,
		},
		{
			name:           "not exported",
			baseURL:        func(*jiraGatewayServer) string { return "" },
			apiURL:         func(*jiraGatewayServer) string { return "" },
			wantTenantHits: 1,
		},
		{
			name:           "exported for another site",
			baseURL:        func(*jiraGatewayServer) string { return "https://other.atlassian.net" },
			apiURL:         func(g *jiraGatewayServer) string { return g.srv.URL + "/gw/ex/jira/" + testCloudID },
			wantTenantHits: 1,
		},
		{
			name:           "exported under another gateway",
			baseURL:        func(g *jiraGatewayServer) string { return g.srv.URL + "/site" },
			apiURL:         func(*jiraGatewayServer) string { return "https://api.example.com/ex/jira/" + testCloudID },
			wantTenantHits: 1,
		},
		{
			name:           "invalid cloud ID",
			baseURL:        func(g *jiraGatewayServer) string { return g.srv.URL + "/site" },
			apiURL:         func(g *jiraGatewayServer) string { return g.srv.URL + "/gw/ex/jira/../../admin" },
			wantTenantHits: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newJiraGatewayServer(t)
			t.Setenv(jira.TokenEnvVar, "jira-token")
			t.Setenv(jira.EmailEnvVar, "")
			t.Setenv(envJiraBaseURL, tt.baseURL(g))
			t.Setenv(envJiraAPIURL, tt.apiURL(g))

			tc, err := newConfiguredTrackerClient(trackerJira, "", "", parseTestConfig(t, g.config()))
			require.NoError(t, err)
			_, err = tc.GetIssue(context.Background(), "PROJ", 7)
			require.NoError(t, err)
			assert.Equal(t, tt.wantTenantHits, g.tenantHits.Load())
			require.Len(t, g.auth, 1, "the request reaches the configured gateway")
		})
	}
}

func TestResolveIssueProject(t *testing.T) {
	reader := parseTestConfig(t, testJiraConfig)

	got, err := resolveIssueProject(trackerJira, "OTHER", "", reader)
	require.NoError(t, err)
	assert.Equal(t, "OTHER", got, "an explicit --project is kept")

	got, err = resolveIssueProject(trackerJira, "", "", reader)
	require.NoError(t, err)
	assert.Equal(t, "PROJ", got, "Jira defaults to tracker.jira.project")

	_, err = resolveIssueProject(trackerJira, "", "", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no default Jira project is configured")

	_, err = resolveIssueProject(trackerGitHub, " ", "", reader)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--project must not be empty for --tracker github")
}

func TestCheckJiraTargetProject(t *testing.T) {
	settings := config.ResolvedConnection{
		Name: "jira", Kind: "jira", Origin: config.EntryTranslated,
		AllowedTargets: config.ConnectionAllowedTargets{Projects: []string{"OPS"}},
	}
	assert.NoError(t, checkJiraTargetProject(settings, "OPS"))
	assert.NoError(t, checkJiraTargetProject(settings, "ops"), "project keys are case-insensitive")

	err := checkJiraTargetProject(settings, "SEC")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `Jira project "SEC" is not allowed`)
	assert.Contains(t, err.Error(), "tracker.jira.allowed_targets.projects")
}

func TestNewConfiguredTrackerClient_JiraOAuthClientCredentials(t *testing.T) {
	g := newJiraGatewayServer(t)
	t.Setenv(jira.TokenEnvVar, "")
	t.Setenv(jira.EmailEnvVar, "")
	t.Setenv(jira.ClientIDEnvVar, "oauth-client-id")
	t.Setenv(jira.ClientSecretEnvVar, "oauth-client-secret")
	t.Setenv("GITHUB_ACTIONS", "")

	tc, err := newConfiguredTrackerClient(trackerJira, "", "", parseTestConfig(t, g.config()))
	require.NoError(t, err)
	_, err = tc.GetIssue(context.Background(), "PROJ", 7)
	require.NoError(t, err)
	require.Len(t, g.auth, 1)
	assert.Equal(t, "Bearer oauth-access", g.auth[0])
}

// TestNewJiraLiveClient_IgnoresExportedCloudID checks that the raw client
// the jira grant commands build looks the cloud ID up for its own site,
// even when JIRA_BASE_URL and JIRA_API_URL in the environment name that
// site with another cloud ID. Only the tracker path reuses the exported
// value; a stale JIRA_API_URL must not send a grant to another site.
func TestNewJiraLiveClient_IgnoresExportedCloudID(t *testing.T) {
	g := newJiraGatewayServer(t)
	t.Setenv(jira.TokenEnvVar, "jira-token")
	t.Setenv(jira.EmailEnvVar, "admin@example.com")
	t.Setenv(envJiraBaseURL, g.srv.URL+"/site")
	t.Setenv(envJiraAPIURL, g.srv.URL+"/gw/ex/jira/99999999-8888-7777-6666-555555555555")

	conn := config.ResolvedConnection{
		Name:    config.ConnectionKindJira,
		Kind:    config.ConnectionKindJira,
		BaseURL: g.srv.URL + "/site",
		APIURL:  g.srv.URL + "/gw",
		Origin:  config.EntryExplicit,
	}
	require.NotEmpty(t, exportedJiraCloudID(conn), "the environment offers a cloud ID for this site")

	jc, err := newJiraLiveClient(conn)
	require.NoError(t, err)
	// The fake gateway serves no project property, so the call fails;
	// what matters is that the cloud ID was discovered, not taken from
	// the environment.
	_, _ = jc.GetProjectProperty(context.Background(), "PROJ", "fullsend.grants")
	assert.Equal(t, int32(1), g.tenantHits.Load(), "the cloud ID is looked up for the --jira-url site")
}
