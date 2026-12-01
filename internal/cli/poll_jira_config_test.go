package cli

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

func TestLoadJiraPollSettings_ExplicitSourceKeepsURLValidation(t *testing.T) {
	dir := writeJiraPollConfig(t, `tracker:
  jira:
    base_url: http://127.0.0.1:8080
    project: PROJ
    poll:
      enabled: true
entity_sources:
  legacy_tracker:
    projects: [PROJ]
    query: ''
agents:
  - name: triage
    entities:
      source: [legacy_tracker]
`)
	_, err := loadJiraPollSettings(dir, "", "", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be an https URL")
}

func writeJiraPollConfig(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("version: \"1\"\n"+body), 0o600))
	return dir
}

// enabledJiraPollConfig is a minimal tracker.jira mapping with polling on.
const enabledJiraPollConfig = `tracker:
  jira:
    base_url: https://example.atlassian.net
    project: PROJ
    poll:
      enabled: true
`

func TestLoadJiraPollSettings_ReadsConfig(t *testing.T) {
	dir := writeJiraPollConfig(t, `tracker:
  jira:
    base_url: https://example.atlassian.net
    api_url: https://gateway.example.com
    project: PROJ
    poll:
      enabled: true
      query: 'labels = "fullsend" ORDER BY updated DESC'
      max_dispatches_per_cycle: 40
      backfill_window_hours: 72
`)
	got, err := loadJiraPollSettings(dir, "", "", "")
	require.NoError(t, err)
	assert.Equal(t, jiraPollSettings{
		baseURL:  "https://example.atlassian.net",
		apiURL:   "https://gateway.example.com",
		projects: []string{"PROJ"},
		query:    `labels = "fullsend" ORDER BY updated DESC`,
		enabled:  true,
		sources:  []string{config.LegacyTrackerName},

		maxDispatches:  40,
		backfillWindow: 72 * time.Hour,
	}, got)

	// The poller gets the project as a one-item set and the query before
	// scoping, and scopes it to exactly the JQL PollJQL builds.
	opts := jiraPollOptions(jiraPollArgs{jira: got}, &celMatcher{}, noJiraEnv)
	assert.Equal(t, []string{"PROJ"}, opts.JiraProjects)
	assert.Equal(t, `project = "PROJ" AND (labels = "fullsend") ORDER BY updated DESC`,
		config.ScopeJQLToProjects(opts.JiraProjects, opts.JQL))
	assert.Equal(t, 40, opts.MaxDispatchesPerCycle)
	assert.Equal(t, 72*time.Hour, opts.FirstPollBackfillWindow)
}

func TestLoadJiraPollSettings_Defaults(t *testing.T) {
	dir := writeJiraPollConfig(t, "tracker:\n  jira:\n    base_url: https://example.atlassian.net\n    project: PROJ\n")
	got, err := loadJiraPollSettings(dir, "", "", "")
	require.NoError(t, err)
	assert.Equal(t, config.DefaultJiraAPIURL, got.apiURL)
	assert.Equal(t, config.DefaultJiraPollQuery, got.query)
	assert.Equal(t, `project = "PROJ" AND (statusCategory != Done)`,
		config.ScopeJQLToProjects(got.projects, got.query))
	assert.False(t, got.enabled, "an omitted poll mapping leaves polling disabled")
	assert.Equal(t, 100, got.maxDispatches)
	assert.Equal(t, 24*time.Hour, got.backfillWindow)
}

func TestLoadJiraPollSettings_QueryWithoutOrderBy(t *testing.T) {
	dir := writeJiraPollConfig(t, "tracker:\n  jira:\n    base_url: https://example.atlassian.net\n    project: PROJ\n    poll:\n      enabled: false\n      query: 'labels = a OR labels = b'\n")
	got, err := loadJiraPollSettings(dir, "", "", "")
	require.NoError(t, err)
	assert.Equal(t, `labels = a OR labels = b`, got.query)
	assert.Equal(t, `project = "PROJ" AND (labels = a OR labels = b)`,
		config.ScopeJQLToProjects(got.projects, got.query),
		"an OR query stays inside the project scope")
	assert.False(t, got.enabled)
}

func TestLoadJiraPollSettings_RejectsRemovedFlags(t *testing.T) {
	for name, dir := range map[string]string{
		"with config":    writeJiraPollConfig(t, enabledJiraPollConfig),
		"without config": t.TempDir(),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadJiraPollSettings(dir, "https://other.atlassian.net", "", "project = X")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "--jira-url, --jql no longer supported")
			assert.Contains(t, err.Error(), "tracker.jira.poll.query")

			_, err = loadJiraPollSettings(dir, "", "PROJ", "")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "--jira-project no longer supported")
		})
	}
}

func TestLoadJiraPollSettings_RequiresTrackerJira(t *testing.T) {
	// JIRA_BASE_URL is not a fallback for the Jira site.
	t.Setenv("JIRA_BASE_URL", "https://env.atlassian.net")
	for name, body := range map[string]string{
		"no config tracker":    "",
		"selection only":       "tracker:\n  jira: {}\n",
		"allowed targets only": "tracker:\n  jira:\n    allowed_targets:\n      projects: [OTHER]\n",
		"github tracker":       "tracker:\n  github: {}\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadJiraPollSettings(writeJiraPollConfig(t, body), "", "", "")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "requires tracker.jira in config.yaml")
		})
	}
	t.Run("missing config dir", func(t *testing.T) {
		_, err := loadJiraPollSettings(t.TempDir(), "", "", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "requires tracker.jira in config.yaml")
	})
}

func TestLoadJiraPollSettings_InvalidConfig(t *testing.T) {
	for name, tc := range map[string]struct{ body, wantErr string }{
		"missing project":  {"tracker:\n  jira:\n    base_url: https://example.atlassian.net\n", "project is required"},
		"missing base_url": {"tracker:\n  jira:\n    project: PROJ\n", "base_url is required"},
		"unbalanced query": {"tracker:\n  jira:\n    base_url: https://example.atlassian.net\n    project: PROJ\n    poll:\n      query: 'a = b)'\n", "unbalanced parentheses"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadJiraPollSettings(writeJiraPollConfig(t, tc.body), "", "", "")
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestLoadJiraPollSettings_MalformedConfig(t *testing.T) {
	dir := writeJiraPollConfig(t, "tracker:\n  jira:\n    token: abc\n")
	_, err := loadJiraPollSettings(dir, "", "", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "load config")
}

// jiraPollGatewayServer serves the Jira site's tenant_info and the API
// gateway's /myself, recording the Authorization header /myself received and
// whether tenant_info was called.
func jiraPollGatewayServer(t *testing.T, gotAuth *string, tenantCalled *bool) *httptest.Server {
	t.Helper()
	const cloudID = "11111111-2222-3333-4444-555555555555"
	mux := http.NewServeMux()
	mux.HandleFunc("/site/_edge/tenant_info", func(w http.ResponseWriter, _ *http.Request) {
		*tenantCalled = true
		_, _ = w.Write([]byte(`{"cloudId":"` + cloudID + `"}`))
	})
	mux.HandleFunc("/gw/ex/jira/"+cloudID+"/rest/api/3/myself", func(w http.ResponseWriter, r *http.Request) {
		*gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"accountId":"acct-1","active":true}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestBuildJiraClient_ScopedAuth(t *testing.T) {
	env := func(vars map[string]string) func(string) string {
		return func(k string) string { return vars[k] }
	}
	legacy := map[string]string{"JIRA_TOKEN": "legacy-token", "JIRA_USER_EMAIL": "legacy@example.com"}

	t.Run("missing token", func(t *testing.T) {
		_, err := buildJiraClient(jiraPollSettings{baseURL: "https://example.atlassian.net"}, env(legacy))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "FULLSEND_JIRA_TOKEN is required", "legacy JIRA_TOKEN is not a fallback")
	})

	for name, tc := range map[string]struct {
		vars     map[string]string
		wantAuth string
	}{
		"service account without email": {
			vars:     map[string]string{"FULLSEND_JIRA_TOKEN": "scoped-token", "JIRA_USER_EMAIL": "legacy@example.com"},
			wantAuth: "Bearer scoped-token",
		},
		"bot user with email": {
			vars:     map[string]string{"FULLSEND_JIRA_TOKEN": "scoped-token", "FULLSEND_JIRA_EMAIL": "bot@example.com"},
			wantAuth: "Basic " + base64.StdEncoding.EncodeToString([]byte("bot@example.com:scoped-token")),
		},
	} {
		t.Run(name, func(t *testing.T) {
			var gotAuth string
			var tenantCalled bool
			srv := jiraPollGatewayServer(t, &gotAuth, &tenantCalled)
			c, err := buildJiraClient(jiraPollSettings{baseURL: srv.URL + "/site", apiURL: srv.URL + "/gw"}, env(tc.vars))
			require.NoError(t, err)
			me, err := c.GetMyself(context.Background())
			require.NoError(t, err, "requests go through the configured API gateway")
			assert.Equal(t, "acct-1", me.AccountID)
			assert.Equal(t, tc.wantAuth, gotAuth)
			assert.True(t, tenantCalled, "tenant_info must be called")
		})
	}
}

func TestBuildJiraClient_OAuthClientCredentials(t *testing.T) {
	env := func(vars map[string]string) func(string) string {
		return func(k string) string { return vars[k] }
	}
	var gotAuth string
	var tenantCalled bool
	srv := jiraPollGatewayServer(t, &gotAuth, &tenantCalled)
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"oauth-access","token_type":"Bearer","expires_in":3600}`))
	}))
	t.Cleanup(tokenSrv.Close)

	c, err := buildJiraClient(jiraPollSettings{baseURL: srv.URL + "/site", apiURL: srv.URL + "/gw"},
		env(map[string]string{"FULLSEND_JIRA_CLIENT_ID": "client-id", "FULLSEND_JIRA_CLIENT_SECRET": "client-secret"}),
		jira.WithOAuthTokenURL(tokenSrv.URL))
	require.NoError(t, err)
	_, err = c.GetMyself(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "Bearer oauth-access", gotAuth)

	_, err = buildJiraClient(jiraPollSettings{baseURL: srv.URL + "/site"},
		env(map[string]string{"FULLSEND_JIRA_TOKEN": "scoped-token", "FULLSEND_JIRA_CLIENT_ID": "client-id", "FULLSEND_JIRA_CLIENT_SECRET": "client-secret"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not both")
	assert.NotContains(t, err.Error(), "client-secret")
}

func TestRunJiraPoll_RejectsRemovedFlags(t *testing.T) {
	dir := writeJiraPollConfig(t, enabledJiraPollConfig)
	err := runJiraPoll(nil, "", "PROJ", "", "acme/repo", "out.json", dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--jira-project no longer supported")

	err = runJiraPollGitLab(nil, jiraPollGitLabFlags{jiraProject: "PROJ", fullsendDir: dir})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--jira-project no longer supported")
}

// TestRunJiraPoll_DisabledSkipsCycle checks that poll.enabled other than
// true ends the run before any credential is read or Jira is contacted:
// no Jira or GitLab credentials are set, so reaching either would fail.
func TestRunJiraPoll_DisabledSkipsCycle(t *testing.T) {
	for name, body := range map[string]string{
		"poll omitted":  "tracker:\n  jira:\n    base_url: https://example.atlassian.net\n    project: PROJ\n",
		"enabled false": "tracker:\n  jira:\n    base_url: https://example.atlassian.net\n    project: PROJ\n    poll:\n      enabled: false\n",
	} {
		t.Run(name, func(t *testing.T) {
			clearPollEnv(t)
			dir := writeJiraPollConfig(t, body)

			var stderr strings.Builder
			cmd := &cobra.Command{}
			cmd.SetErr(&stderr)
			out := filepath.Join(t.TempDir(), "dispatches.json")
			require.NoError(t, runJiraPoll(cmd, "", "", "", "acme/repo", out, dir))
			data, err := os.ReadFile(out)
			require.NoError(t, err)
			assert.Equal(t, "[]\n", string(data), "a disabled cycle writes no dispatches")
			assert.Contains(t, stderr.String(), "Jira polling is disabled")

			stderr.Reset()
			require.NoError(t, runJiraPollGitLab(cmd, jiraPollGitLabFlags{
				projectPath: "group/project",
				gitlabURL:   "https://gitlab.com",
				fullsendDir: dir,
			}))
			assert.Contains(t, stderr.String(), "Jira polling is disabled")
		})
	}
}

func TestSkipDisabledJiraPoll_WriteError(t *testing.T) {
	cmd := &cobra.Command{}
	cmd.SetErr(&strings.Builder{})
	err := skipDisabledJiraPoll(cmd, filepath.Join(t.TempDir(), "missing", "dispatches.json"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "write dispatches")
}

func TestLoadJiraPollSettings_InvalidRunLabelDoesNotBlockPolling(t *testing.T) {
	dir := writeJiraPollConfig(t, `tracker:
  jira:
    base_url: https://example.atlassian.net
    project: PROJ
    run_label: "my label"
    poll:
      enabled: true
`)
	settings, err := loadJiraPollSettings(dir, "", "", "")
	require.NoError(t, err)
	require.True(t, settings.enabled)
	require.Equal(t, []string{"PROJ"}, settings.projects)
	tracking, err := loadJiraTrackingSettings(dir, nil)
	require.NoError(t, err)
	require.Equal(t, "my label", tracking.RunLabel)
}

func TestLoadJiraPollSettings_EntitySourceProjects(t *testing.T) {
	// An explicit source on the connection translated from tracker.jira keeps
	// the existing credential lookup, so it may poll.
	dir := writeJiraPollConfig(t, `tracker:
  jira:
    base_url: https://example.atlassian.net
    api_url: https://gateway.example.com
    project: PROJ
    poll:
      enabled: true
entity_sources:
  legacy_tracker:
    projects: [PROJ1, PROJ2]
    query: 'statusCategory != Done'
agents:
  - name: triage
    entities:
      source: [legacy_tracker]
`)
	got, err := loadJiraPollSettings(dir, "", "", "")
	require.NoError(t, err)
	assert.Equal(t, jiraPollSettings{
		baseURL:  "https://example.atlassian.net",
		apiURL:   "https://gateway.example.com",
		projects: []string{"PROJ1", "PROJ2"},
		query:    "statusCategory != Done",
		enabled:  true,
		sources:  []string{"legacy_tracker"},

		maxDispatches:  config.DefaultJiraPollMaxDispatchesPerCycle,
		backfillWindow: config.DefaultJiraPollBackfillWindowHours * time.Hour,
	}, got, "the entity source's projects list is the poller's whole set")
	opts := jiraPollOptions(jiraPollArgs{jira: got}, &celMatcher{}, noJiraEnv)
	assert.Equal(t, []string{"PROJ1", "PROJ2"}, opts.JiraProjects)
	assert.Equal(t, `project in ("PROJ1", "PROJ2") AND (statusCategory != Done)`,
		config.ScopeJQLToProjects(opts.JiraProjects, opts.JQL))
}

func TestLoadJiraPollSettings_EntitySourceErrors(t *testing.T) {
	twoConnections := `connections:
  ja:
    kind: jira
    base_url: https://example.atlassian.net
  jb:
    kind: jira
    base_url: https://other.example.com
entity_sources:
  sa:
    connection: ja
    projects: [A]
    query: ''
  sb:
    connection: jb
    projects: [B]
    query: ''
agents:
  - name: triage
    entities:
      source: [sa, sb]
`
	explicitConnection := `connections:
  ja:
    kind: jira
    base_url: https://example.atlassian.net
entity_sources:
  sa:
    connection: ja
    projects: [A]
    query: ''
agents:
  - name: triage
    entities:
      source: [sa]
`
	differingBindings := enabledJiraPollConfig + `entity_sources:
  legacy_tracker:
    projects: [PROJ, OTHER]
    query: ''
agents:
  - name: triage
    entities:
      source: [legacy_tracker]
  - name: code
    entities:
      source: []
`
	for name, tc := range map[string]struct{ body, wantErr string }{
		"unknown binding":     {"agents:\n  - name: triage\n    entities:\n      source: [missing]\n", "invalid entity-source configuration"},
		"two connections":     {twoConnections, "one Jira connection per cycle"},
		"explicit connection": {explicitConnection, "no separately provisioned credential binding"},
		"differing bindings":  {differingBindings, "does not yet apply per-agent source bindings"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadJiraPollSettings(writeJiraPollConfig(t, tc.body), "", "", "")
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

// With no tracker block at all, the per-cycle limit and the backfill window
// are their defaults: an explicit Jira source that no agent binds leaves
// polling disabled and is not an error.
func TestLoadJiraPollSettings_NoTrackerBlock(t *testing.T) {
	got, err := loadJiraPollSettings(writeJiraPollConfig(t, `connections:
  ja:
    kind: jira
    base_url: https://example.atlassian.net
entity_sources:
  sa:
    connection: ja
    projects: [A]
    query: ''
`), "", "", "")
	require.NoError(t, err)
	assert.False(t, got.enabled)
	assert.Equal(t, config.DefaultJiraPollMaxDispatchesPerCycle, got.maxDispatches)
	assert.Equal(t, 24*time.Hour, got.backfillWindow)
}

// The per-cycle limit comes from tracker.jira.poll whichever source the
// poller reads. An explicit source that replaces the one translated from
// tracker.jira is resolved without validating tracker.jira, so the loader
// checks the limit itself: out of range, it is an error on that path too.
func TestLoadJiraPollSettings_ExplicitSourceKeepsLimitValidation(t *testing.T) {
	_, err := loadJiraPollSettings(writeJiraPollConfig(t, `tracker:
  jira:
    base_url: https://example.atlassian.net
    project: PROJ
    poll:
      enabled: true
      max_dispatches_per_cycle: 9999
entity_sources:
  legacy_tracker:
    projects: [PROJ1, PROJ2]
    query: 'statusCategory != Done'
agents:
  - name: triage
    entities:
      source: [legacy_tracker]
`), "", "", "")
	require.ErrorContains(t, err, "poll.max_dispatches_per_cycle must be a whole number from 1 to 250 (got 9999)")
}

// The same holds for the backfill window: a negative length would put the
// window in the future.
func TestLoadJiraPollSettings_ExplicitSourceKeepsWindowValidation(t *testing.T) {
	_, err := loadJiraPollSettings(writeJiraPollConfig(t, `tracker:
  jira:
    base_url: https://example.atlassian.net
    project: PROJ
    poll:
      enabled: true
      backfill_window_hours: -3
entity_sources:
  legacy_tracker:
    projects: [PROJ1, PROJ2]
    query: 'statusCategory != Done'
agents:
  - name: triage
    entities:
      source: [legacy_tracker]
`), "", "", "")
	require.ErrorContains(t, err, "poll.backfill_window_hours must be a whole number of hours from 1 to 2562047 (got -3)")
}

// An explicit source replaces the lookup scope translated from tracker.jira,
// so the project and query errors of tracker.jira do not apply to it
// (config.translateLegacyTracker). The loader checks only the poller's own
// limits on that path, and such a config still polls.
func TestLoadJiraPollSettings_ExplicitSourceIgnoresTrackerScopeErrors(t *testing.T) {
	got, err := loadJiraPollSettings(writeJiraPollConfig(t, `tracker:
  jira:
    base_url: https://example.atlassian.net
    poll:
      enabled: true
      query: 'labels = a)'
entity_sources:
  legacy_tracker:
    projects: [PROJ1, PROJ2]
    query: 'statusCategory != Done'
agents:
  - name: triage
    entities:
      source: [legacy_tracker]
`), "", "", "")
	require.NoError(t, err)
	assert.True(t, got.enabled)
	assert.Equal(t, []string{"PROJ1", "PROJ2"}, got.projects)
	assert.Equal(t, config.DefaultJiraPollMaxDispatchesPerCycle, got.maxDispatches)
	assert.Equal(t, 24*time.Hour, got.backfillWindow)
}

func TestLoadJiraPollSettings_ShadowDiagnostics(t *testing.T) {
	dir := writeJiraPollConfig(t, enabledJiraPollConfig+`entity_sources:
  legacy_tracker:
    projects: [PROJ, OTHER]
    query: ''
agents:
  - name: triage
    entities:
      source: [legacy_tracker]
`)
	var diags []string
	got, err := loadJiraPollSettings(dir, "", "", "", func(s string) { diags = append(diags, s) })
	require.NoError(t, err)
	assert.Equal(t, []string{"PROJ", "OTHER"}, got.projects)
	require.Len(t, diags, 1)
	assert.Contains(t, diags[0], "entity_sources.legacy_tracker replaces")

	cmd := &cobra.Command{}
	var stderr strings.Builder
	cmd.SetErr(&stderr)
	stderrDiag(cmd)("hello")
	assert.Equal(t, "WARNING: hello\n", stderr.String())
}
