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

func TestLoadJiraPollSettings_TrackerURLValidation(t *testing.T) {
	dir := writeJiraPollConfig(t, `tracker:
  jira:
    base_url: http://127.0.0.1:8080
    project: PROJ
    poll:
      enabled: true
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
		sources:  []string{config.ConnectionKindJira},

		maxDispatches:  40,
		backfillWindow: 72 * time.Hour,
	}, got)

	// The poller gets the project as a one-item set and the query before
	// scoping, and scopes it to exactly the JQL PollJQL builds.
	opts := jiraPollOptions(jiraPollArgs{jira: got}, &celMatcher{}, noJiraEnv)
	assert.Equal(t, []string{"PROJ"}, opts.JiraProjects)
	assert.Equal(t, `project = "PROJ" AND (labels = "fullsend") ORDER BY updated DESC`,
		config.ScopeJQLToProjects(opts.JiraProjects, opts.JQL))
	assert.Equal(t, 40, opts.MaxDispatchesPerCycle, "the configured limit reaches the poller")
	assert.Equal(t, 72*time.Hour, opts.FirstPollBackfillWindow, "and so does the window")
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
		"limit too high":   {"tracker:\n  jira:\n    base_url: https://example.atlassian.net\n    project: PROJ\n    poll:\n      max_dispatches_per_cycle: 9999\n", "poll.max_dispatches_per_cycle must be a whole number from 1 to 250 (got 9999)"},
		"negative window":  {"tracker:\n  jira:\n    base_url: https://example.atlassian.net\n    project: PROJ\n    poll:\n      backfill_window_hours: -3\n", "poll.backfill_window_hours must be a whole number of hours from 1 to 2562047 (got -3)"},
		"connection limit too high": {"connections:\n  jira:\n    kind: jira\n    base_url: https://example.atlassian.net\n    poll:\n      max_dispatches_per_cycle: 9999\nentity_sources:\n  jira:\n    projects: [PROJ]\n    query: ''\n",
			"connections.jira: poll.max_dispatches_per_cycle must be a whole number from 1 to 250 (got 9999)"},
		"connection negative window": {"connections:\n  jira:\n    kind: jira\n    base_url: https://example.atlassian.net\n    poll:\n      backfill_window_hours: -3\nentity_sources:\n  jira:\n    projects: [PROJ]\n    query: ''\n",
			"connections.jira: poll.backfill_window_hours must be a whole number of hours from 1 to 2562047 (got -3)"},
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
	err := runJiraPoll(nil, "", "PROJ", "", "acme/repo", "out.json", dir, "", defaultJiraPollClients())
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
		"explicit discovery false": "connections:\n  jira:\n    kind: jira\n    base_url: https://example.atlassian.net\n" +
			"entity_sources:\n  jira:\n    projects: [PROJ]\n    query: ''\n    discovery: false\n" +
			"agents:\n  - name: triage\n    entities:\n      source: [jira]\n",
	} {
		t.Run(name, func(t *testing.T) {
			clearPollEnv(t)
			dir := writeJiraPollConfig(t, body)

			var stderr strings.Builder
			cmd := &cobra.Command{}
			cmd.SetErr(&stderr)
			out := filepath.Join(t.TempDir(), "dispatches.json")
			require.NoError(t, runJiraPoll(cmd, "", "", "", "acme/repo", out, dir, "", defaultJiraPollClients()))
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
	conn, _, err := loadJiraConnection(dir, nil)
	require.NoError(t, err)
	require.Equal(t, "my label", conn.JiraAgentStartLabel)
}

func TestLoadJiraPollSettings_TranslatedSourceBinding(t *testing.T) {
	// The source translated from tracker.jira is named jira and keeps the
	// existing credential lookup, so binding it still polls the one project.
	dir := writeJiraPollConfig(t, enabledJiraPollConfig+`agents:
  - name: triage
    entities:
      source: [jira]
`)
	got, err := loadJiraPollSettings(dir, "", "", "")
	require.NoError(t, err)
	assert.True(t, got.enabled)
	assert.Equal(t, []string{"PROJ"}, got.projects)
	assert.Equal(t, []string{"jira"}, got.sources)
}

func TestLoadJiraPollSettings_RejectsMixedTrackerAndEntitySources(t *testing.T) {
	dir := writeJiraPollConfig(t, enabledJiraPollConfig+`entity_sources:
  work:
    connection: jira
    projects: [PROJ1, PROJ2]
    query: ''
`)
	_, err := loadJiraPollSettings(dir, "", "", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tracker.jira cannot be combined with entity-source configuration (entity_sources.work)")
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
	namedConnection := `connections:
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
	// Without bindings, the same sources are selected.
	unboundNamedConnection, _, _ := strings.Cut(namedConnection, "agents:")
	for name, tc := range map[string]struct{ body, wantErr string }{
		"unknown binding":          {"agents:\n  - name: triage\n    entities:\n      source: [missing]\n", "invalid entity-source configuration"},
		"two connections":          {twoConnections, "one Jira connection per cycle"},
		"named connection":         {namedConnection, `entity source "sa" uses Jira connection "ja"`},
		"unbound named connection": {unboundNamedConnection, `entity source "sa" uses Jira connection "ja"`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadJiraPollSettings(writeJiraPollConfig(t, tc.body), "", "", "")
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

// A connections.jira without a poll mapping polls with the default
// per-cycle limit and backfill window.
func TestLoadJiraPollSettings_NoTrackerBlock(t *testing.T) {
	got, err := loadJiraPollSettings(writeJiraPollConfig(t,
		explicitDefaultJiraConnection("https://example.atlassian.net", "")), "", "", "")
	require.NoError(t, err)
	assert.True(t, got.enabled)
	assert.Equal(t, config.DefaultJiraPollMaxDispatchesPerCycle, got.maxDispatches)
	assert.Equal(t, 24*time.Hour, got.backfillWindow)
}

// connections.jira.poll sets the per-cycle limit and the backfill window
// the way tracker.jira.poll does (#10192), at both ends of each range and
// with one key left to its default.
func TestLoadJiraPollSettings_ExplicitConnectionLimits(t *testing.T) {
	for name, tc := range map[string]struct {
		poll         string
		limit, hours int
	}{
		"both":        {"      max_dispatches_per_cycle: 40\n      backfill_window_hours: 72\n", 40, 72},
		"lowest":      {"      max_dispatches_per_cycle: 1\n      backfill_window_hours: 1\n", 1, 1},
		"highest":     {"      max_dispatches_per_cycle: 250\n      backfill_window_hours: 2562047\n", 250, 2562047},
		"limit only":  {"      max_dispatches_per_cycle: 40\n", 40, config.DefaultJiraPollBackfillWindowHours},
		"window only": {"      backfill_window_hours: 72\n", config.DefaultJiraPollMaxDispatchesPerCycle, 72},
	} {
		t.Run(name, func(t *testing.T) {
			legacy, err := loadJiraPollSettings(writeJiraPollConfig(t, enabledJiraPollConfig+tc.poll), "", "", "")
			require.NoError(t, err)

			got, err := loadJiraPollSettings(writeJiraPollConfig(t, "connections:\n  jira:\n    kind: jira\n    base_url: https://example.atlassian.net\n    poll:\n"+
				tc.poll+"entity_sources:\n  jira:\n    projects: [PROJ]\n    query: 'statusCategory != Done'\n"), "", "", "")
			require.NoError(t, err)
			assert.Equal(t, legacy, got)
			assert.Equal(t, tc.limit, got.maxDispatches)
			assert.Equal(t, time.Duration(tc.hours)*time.Hour, got.backfillWindow)
		})
	}
}

// A tracker block with two provider mappings selects no provider, so it is
// neither translated nor validated. Its poll limits must not reach the
// poller: the config polls with the defaults, even when the values are out
// of range.
func TestLoadJiraPollSettings_IgnoresAnUntranslatedTrackerBlock(t *testing.T) {
	got, err := loadJiraPollSettings(writeJiraPollConfig(t,
		explicitDefaultJiraConnection("https://example.atlassian.net", "")+`tracker:
  github: {}
  jira:
    poll:
      max_dispatches_per_cycle: 1000
      backfill_window_hours: 6000000
`), "", "", "")
	require.NoError(t, err)
	assert.True(t, got.enabled)
	assert.Equal(t, config.DefaultJiraPollMaxDispatchesPerCycle, got.maxDispatches)
	assert.Equal(t, 24*time.Hour, got.backfillWindow)
}

// explicitDefaultJiraConnection is the canonical equivalent of a
// tracker.jira block with polling enabled: connections.jira and a Jira
// entity source with discovery enabled (the default), without any agent
// binding, as a migrated configuration has.
func explicitDefaultJiraConnection(baseURL, apiURL string) string {
	body := "connections:\n  jira:\n    kind: jira\n    base_url: " + baseURL + "\n"
	if apiURL != "" {
		body += "    api_url: " + apiURL + "\n"
	}
	return body + `entity_sources:
  jira:
    projects: [PROJ]
    query: 'labels = "fullsend" ORDER BY updated DESC'
`
}

// TestLoadJiraPollSettings_IgnoresAgentBindings checks that the jira-poll
// event driver's scope does not depend on agents[].entities: unbound,
// partly bound, and differently bound configurations poll the same
// discovery-enabled sources.
func TestLoadJiraPollSettings_IgnoresAgentBindings(t *testing.T) {
	base := explicitDefaultJiraConnection("https://example.atlassian.net", "") + `  other:
    connection: jira
    projects: [OTHER, MORE]
    query: 'labels = "fullsend" ORDER BY updated DESC'
  lookup:
    connection: jira
    projects: [LOOKUP]
    query: ''
    discovery: false
`
	for name, agents := range map[string]string{
		"no agents":               "",
		"agents without bindings": "agents:\n  - name: triage\n    runtime: claude\n",
		"mixed bound and unbound": "agents:\n  - name: triage\n    entities:\n      source: [jira]\n",
		"differing bindings":      "agents:\n  - name: triage\n    entities:\n      source: [jira]\n  - name: code\n    entities:\n      source: []\n",
		"lookup source bound":     "agents:\n  - name: triage\n    entities:\n      source: [lookup]\n",
	} {
		t.Run(name, func(t *testing.T) {
			got, err := loadJiraPollSettings(writeJiraPollConfig(t, base+agents), "", "", "")
			require.NoError(t, err)
			assert.True(t, got.enabled)
			assert.Equal(t, []string{"jira", "other"}, got.sources)
			assert.Equal(t, []string{"PROJ", "OTHER", "MORE"}, got.projects)
		})
	}
}

func TestLoadJiraPollSettings_ExplicitDefaultConnection(t *testing.T) {
	// An explicit connections.jira is the default Jira connection, so it
	// polls with the same settings as the equivalent tracker.jira block.
	legacy, err := loadJiraPollSettings(writeJiraPollConfig(t, `tracker:
  jira:
    base_url: https://example.atlassian.net
    api_url: https://gateway.example.com
    project: PROJ
    poll:
      enabled: true
      query: 'labels = "fullsend" ORDER BY updated DESC'
`), "", "", "")
	require.NoError(t, err)

	got, err := loadJiraPollSettings(writeJiraPollConfig(t,
		explicitDefaultJiraConnection("https://example.atlassian.net", "https://gateway.example.com")), "", "", "")
	require.NoError(t, err)
	assert.Equal(t, legacy, got)
	assert.True(t, got.enabled)
	assert.Equal(t, []string{"jira"}, got.sources)
}

func TestLoadJiraPollSettings_ExplicitDefaultConnectionRejectsUnsafeEndpoints(t *testing.T) {
	// The explicit default connection's endpoints are checked before any
	// credential is read, and the error never repeats the raw URL.
	for name, tc := range map[string]struct{ baseURL, apiURL string }{
		"plain http base_url":  {"http://example.atlassian.net", ""},
		"embedded credentials": {"https://example.atlassian.net", "https://user:pass@gateway.example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadJiraPollSettings(writeJiraPollConfig(t,
				explicitDefaultJiraConnection(tc.baseURL, tc.apiURL)), "", "", "")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "connections.jira")
			assert.NotContains(t, err.Error(), "pass@")
		})
	}
}

func TestLoadJiraPollSettings_ExplicitDefaultConnectionVerifiesTenant(t *testing.T) {
	// The default credentials reach only the gateway path of the tenant
	// that the explicit connection's own site reports; when that lookup
	// fails, no credential is sent anywhere.
	const cloudID = "11111111-2222-3333-4444-555555555555"
	newServer := func(t *testing.T, tenantStatus int, gotAuth *[]string) *httptest.Server {
		t.Helper()
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if auth := r.Header.Get("Authorization"); auth != "" {
				*gotAuth = append(*gotAuth, r.URL.Path+" "+auth)
			}
			switch r.URL.Path {
			case "/site/_edge/tenant_info":
				w.WriteHeader(tenantStatus)
				_, _ = w.Write([]byte(`{"cloudId":"` + cloudID + `"}`))
			case "/gw/ex/jira/" + cloudID + "/rest/api/3/myself":
				_, _ = w.Write([]byte(`{"accountId":"acct-1","active":true}`))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	env := func(k string) string {
		return map[string]string{"FULLSEND_JIRA_TOKEN": "scoped-token"}[k]
	}
	settingsFor := func(t *testing.T, srv *httptest.Server) jiraPollSettings {
		t.Helper()
		settings, err := loadJiraPollSettings(writeJiraPollConfig(t,
			explicitDefaultJiraConnection(srv.URL+"/site", srv.URL+"/gw")), "", "", "")
		require.NoError(t, err)
		return settings
	}

	t.Run("tenant resolved", func(t *testing.T) {
		var gotAuth []string
		srv := newServer(t, http.StatusOK, &gotAuth)
		c, err := buildJiraClient(settingsFor(t, srv), env, jira.WithHTTPClient(srv.Client()))
		require.NoError(t, err)
		_, err = c.GetMyself(context.Background())
		require.NoError(t, err)
		assert.Equal(t, []string{"/gw/ex/jira/" + cloudID + "/rest/api/3/myself Bearer scoped-token"}, gotAuth)
	})

	t.Run("tenant lookup fails closed", func(t *testing.T) {
		var gotAuth []string
		srv := newServer(t, http.StatusNotFound, &gotAuth)
		c, err := buildJiraClient(settingsFor(t, srv), env, jira.WithHTTPClient(srv.Client()))
		require.NoError(t, err)
		_, err = c.GetMyself(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "discover cloud ID")
		assert.Empty(t, gotAuth, "no credential is sent before the tenant is verified")
	})
}

func TestCheckJiraPollScope_ChecksEndpointsAtPointOfUse(t *testing.T) {
	// Config loading rejects unsafe URLs first, so a scope that reaches the
	// poller with one is built by hand: the poller still refuses it before
	// any credential is read.
	scope := &config.JiraDiscoveryScope{
		Connection: config.ResolvedConnection{
			Name:    config.ConnectionKindJira,
			Kind:    config.ConnectionKindJira,
			BaseURL: "http://example.atlassian.net",
		},
	}
	err := checkJiraPollScope(&config.EntityConfig{}, scope)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "https")

	scope.Connection.BaseURL = "https://example.atlassian.net"
	require.NoError(t, checkJiraPollScope(&config.EntityConfig{}, scope))
}
