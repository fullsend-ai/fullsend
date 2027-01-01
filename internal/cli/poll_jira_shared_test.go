package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/jiradispatch"
	"github.com/fullsend-ai/fullsend/internal/jirapoll"
	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// poll.shared_jira and poll.repository_url_field reach the poller from
// either config shape (ADR 0186).
func TestLoadJiraPollSettings_SharedJira(t *testing.T) {
	for name, body := range map[string]string{
		"tracker.jira": "tracker:\n  jira:\n    base_url: https://example.atlassian.net\n    project: PROJ\n    poll:\n      enabled: true\n" +
			"      shared_jira: true\n      repository_url_field: customfield_10100\n",
		"connections.jira": "connections:\n  jira:\n    kind: jira\n    base_url: https://example.atlassian.net\n" +
			"    poll:\n      shared_jira: true\n      repository_url_field: customfield_10100\n" +
			"entity_sources:\n  jira:\n    projects: [PROJ]\n    query: ''\n    discovery: true\n" +
			"agents:\n  - name: triage\n    entities:\n      source: [jira]\n",
	} {
		t.Run(name, func(t *testing.T) {
			got, err := loadJiraPollSettings(writeJiraPollConfig(t, body), "", "", "")
			require.NoError(t, err)
			assert.True(t, got.sharedJira)
			assert.Equal(t, "customfield_10100", got.repositoryURLField)
			opts := jiraPollOptions(jiraPollArgs{jira: got}, &celMatcher{}, noJiraEnv)
			assert.True(t, opts.SharedJira)
			assert.Equal(t, "customfield_10100", opts.RepositoryURLField)
		})
	}
	got, err := loadJiraPollSettings(writeJiraPollConfig(t, "tracker:\n  jira:\n    base_url: https://example.atlassian.net\n    project: PROJ\n"), "", "", "")
	require.NoError(t, err)
	assert.False(t, jiraPollOptions(jiraPollArgs{jira: got}, &celMatcher{}, noJiraEnv).SharedJira, "off unless set")
}

// The run side reads shared_jira from the run's Jira connection, and fails
// closed when that connection did not resolve.
func TestSharedJiraEnabled(t *testing.T) {
	shared := config.ResolvedConnection{Poll: &config.JiraConnectionPoll{SharedJira: true}}
	assert.True(t, sharedJiraEnabled(jiraConn{conn: shared}))
	assert.False(t, sharedJiraEnabled(jiraConn{conn: config.ResolvedConnection{}}))
	assert.False(t, sharedJiraEnabled(jiraConn{conn: config.ResolvedConnection{Poll: &config.JiraConnectionPoll{}}}))
	assert.True(t, sharedJiraEnabled(jiraConn{err: errors.New("config did not load")}), "an unresolved connection fails closed")
	assert.False(t, sharedJiraEnabled(jiraConn{err: config.ErrJiraConnectionNotConfigured}), "no Jira connection, no shared project")
	assert.False(t, sharedJiraEnabled(jiraConn{err: fmt.Errorf("%w: rename it", config.ErrJiraConnectionNotConfigured)}))
}

// A run names its GitLab instance as its poller does: the pinned job
// identity's URL first, else the client URL without an API suffix, else
// gitlab.com.
func TestJiraGitLabInstanceURL(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{name: "default", want: gitLabDefaultURL},
		{name: "pinned wins", env: map[string]string{"FULLSEND_PINNED_GITLAB_URL": "https://gitlab.example.com/sub", "CI_SERVER_URL": "https://other.example.com"}, want: "https://gitlab.example.com/sub"},
		{name: "API URL loses its suffix", env: map[string]string{"GITLAB_API_URL": "https://gitlab.example.com/api/v4/"}, want: "https://gitlab.example.com"},
		{name: "API path in any case, under a prefix", env: map[string]string{"GITLAB_API_URL": "https://gitlab.example.com/sub/API/V4/projects"}, want: "https://gitlab.example.com/sub"},
		{name: "a path that only starts like the API stays", env: map[string]string{"CI_SERVER_URL": "https://gitlab.example.com/api/v40"}, want: "https://gitlab.example.com/api/v40"},
		{name: "unparsable", env: map[string]string{"CI_SERVER_URL": "https://bad host/%zz"}, want: "https://bad host/%zz"},
		{name: "server URL", env: map[string]string{"CI_SERVER_URL": "https://gitlab.example.com/"}, want: "https://gitlab.example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, jiraGitLabInstanceURL(func(k string) string { return tc.env[k] }))
		})
	}
}

// The poller reads visibility on its own forge instance only; a failed
// read or another instance is unknown.
func TestJiraPollVisibility(t *testing.T) {
	stubAnonymousVisibility(t, "gitlab.com/acme/public")
	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{{FullName: "acme/open", Visibility: "public"}, {FullName: "acme/secret", Visibility: "private"}, {FullName: "acme/odd", Visibility: "internal"}}
	vis, err := jiraPollVisibility(jirapoll.RunTarget{Forge: jirapoll.TargetForgeGitHub, Repo: "acme/widgets"}, repos.ForgeGitHub, fc)
	require.NoError(t, err)
	for id, want := range map[string]struct {
		vis    jirapoll.Visibility
		failed bool // the read failed, and the poller logs why
	}{
		"github.com/acme/open":   {vis: jirapoll.VisibilityPublic},
		"github.com/acme/secret": {vis: jirapoll.VisibilityPrivate},
		"github.com/acme/odd":    {vis: jirapoll.VisibilityUnknown},
		"github.com/acme/gone":   {vis: jirapoll.VisibilityUnknown, failed: true},
		"gitlab.com/acme/open":   {vis: jirapoll.VisibilityUnknown, failed: true},
		// Another forge's repository that an anonymous read shows public.
		"gitlab.com/acme/public": {vis: jirapoll.VisibilityPublic},
	} {
		got, err := vis(context.Background(), id)
		assert.Equal(t, want.failed, err != nil, id)
		assert.Equal(t, want.vis, got, id)
	}
	_, err = jiraPollVisibility(jirapoll.RunTarget{Forge: jirapoll.TargetForgeGitHub, Repo: "not a repo"}, repos.ForgeGitHub, fc)
	assert.ErrorContains(t, err, "shared_jira")
}

// With shared_jira, runJiraPoll reads repository visibility through the
// GitHub client, and a cycle against jiramock registers this repository
// for a triage request instead of dispatching triage. Without a GitHub
// client it warns and reads every visibility as unknown.
func TestRunJiraPoll_SharedJira(t *testing.T) {
	clearPollEnv(t)
	t.Setenv("FULLSEND_JIRA_TOKEN", "jira-token")
	l := newJiraLifecycle(t, jirapoll.TargetForgeGitHub)
	setJiraPollTracker(t, l.configDir, true)
	setJiraPollShared(t, l.configDir)
	l.label(lifecycleDeveloper, "Dev One", "ready-for-triage")
	out := filepath.Join(t.TempDir(), "dispatches.json")
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())

	// Without a GitHub client the cycle still runs, with every visibility
	// unknown.
	logs := captureLog(t)
	failing := jiraPollClients{
		jira:  func(jiraPollSettings) (jirapoll.JiraClient, error) { return l.client, nil },
		forge: func() (forge.Client, error) { return nil, errors.New("no GitHub token") },
	}
	require.NoError(t, runJiraPoll(cmd, "", "", "", "acme/widgets", out, l.configDir, "", failing))
	assert.Contains(t, logs.String(), "shared_jira cannot read repository visibility from GitHub (no GitHub token)")

	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{{FullName: "acme/widgets", Visibility: "private"}}
	clients := jiraPollClients{
		jira:     func(jiraPollSettings) (jirapoll.JiraClient, error) { return l.client, nil },
		dispatch: func() (jiradispatch.WorkflowDispatcher, error) { return nil, errors.New("unused") },
		forge:    func() (forge.Client, error) { return fc, nil },
	}
	require.NoError(t, runJiraPoll(cmd, "", "", "", "acme/widgets", out, l.configDir, "", clients))
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.Equal(t, "[]\n", string(data), "triage waits for registration to close")
	assert.True(t, slices.Contains(l.state.Labels(lifecycleIssueKey), "candidate:github.com/acme/widgets"),
		"labels %v, want this repository registered", l.state.Labels(lifecycleIssueKey))
}

// setJiraPollShared turns on shared_jira in the tracker.jira settings that
// setJiraPollTracker wrote.
func setJiraPollShared(t *testing.T, dir string) {
	t.Helper()
	path := filepath.Join(dir, "config.yaml")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var cfg map[string]any
	require.NoError(t, yaml.Unmarshal(data, &cfg))
	poll := cfg["tracker"].(map[string]any)["jira"].(map[string]any)["poll"].(map[string]any)
	poll["shared_jira"] = true
	data, err = yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o644))
}

// A GitLab poller with shared_jira reads visibility on its own instance,
// under its path prefix; another instance is unknown.
func TestJiraPollGitLabOptions(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{{FullName: "group/open", Visibility: "public"}}
	args := jiraPollArgs{targetRepo: "group/project", jira: jiraPollSettings{sharedJira: true}}
	opts, err := jiraPollGitLabOptions(args, &celMatcher{}, "https://gitlab.example.com/sub", nil, fc, noJiraEnv)
	require.NoError(t, err)
	assert.Equal(t, jirapoll.TargetForgeGitLab, opts.TargetForge)
	assert.Equal(t, "https://gitlab.example.com/sub", opts.GitLabURL)
	got, _ := opts.RepoVisibility(context.Background(), "gitlab.example.com/sub/group/open")
	assert.Equal(t, jirapoll.VisibilityPublic, got)
	got, _ = opts.RepoVisibility(context.Background(), "gitlab.com/group/open")
	assert.Equal(t, jirapoll.VisibilityUnknown, got)

	args.jira.sharedJira = false
	opts, err = jiraPollGitLabOptions(args, &celMatcher{}, "https://gitlab.example.com", nil, fc, noJiraEnv)
	require.NoError(t, err)
	assert.Nil(t, opts.RepoVisibility, "no visibility is read without shared_jira")

	args = jiraPollArgs{targetRepo: "", jira: jiraPollSettings{sharedJira: true}}
	_, err = jiraPollGitLabOptions(args, &celMatcher{}, "https://gitlab.example.com", nil, fc, noJiraEnv)
	assert.ErrorContains(t, err, "shared_jira")
}

// captureLog collects the standard logger's output for the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

// A lead agent with no post-script finishes its shared Jira step when it
// succeeds: its lease is released. A failed run, or one whose lease is not
// held, leaves the lease to run out.
func TestReleaseJiraLeaseWithoutPostScript(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	client := newFakeLeaseClient(now, "fullsend.poll.acme.platform.holds", "github.com/acme/platform")
	sharedLeaseSetup(t, client, nil)
	var out bytes.Buffer
	releaseJiraLeaseWithoutPostScript(context.Background(), leaseConn(), "triage", leaseRunOpts, repos.ForgeGitHub, leaseTurn(time.Now().Truncate(time.Second)), errors.New("agent failed"), ui.New(&out))
	assert.Empty(t, client.removed, "a failed run keeps its lease")

	releaseJiraLeaseWithoutPostScript(context.Background(), leaseConn(), "triage", leaseRunOpts, repos.ForgeGitHub, leaseTurn(time.Now().Truncate(time.Second)), nil, ui.New(&out))
	assert.Equal(t, []string{"PROJ-7 lead:github.com/acme/platform"}, client.removed)

	client.removed = nil
	delete(client.properties, client.holdsKey)
	out.Reset()
	releaseJiraLeaseWithoutPostScript(context.Background(), leaseConn(), "triage", leaseRunOpts, repos.ForgeGitHub, leaseTurn(time.Now().Truncate(time.Second)), nil, ui.New(&out))
	assert.Empty(t, client.removed)
	assert.Contains(t, out.String(), "The Jira lead lease is not released: the poller holds no step on PROJ-7")
}

// warnSharedJiraPoll ignores a repository field left set with shared_jira
// off, and warns when a shared poll query reads labels (ADR 0186).
func TestWarnSharedJiraPoll(t *testing.T) {
	for _, tt := range []struct {
		name         string
		shared       bool
		field, query string
		wantField    string
		wantLog      string
	}{
		{name: "off, no field", query: "statusCategory != Done"},
		{name: "off, field left set", field: "customfield_10100", query: "statusCategory != Done", wantLog: "repository_url_field is ignored while shared_jira is off"},
		{name: "on, a query without labels", shared: true, field: "customfield_10100", query: "statusCategory != Done", wantField: "customfield_10100"},
		{name: "on, a query that reads labels", shared: true, query: `component = API AND LABELS in ("ready-to-code")`, wantLog: "must find issues without the request label"},
		{name: "on, a word that only contains labels", shared: true, query: `summary ~ "relabelsomething"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLog(t)
			if got := warnSharedJiraPoll(tt.shared, tt.field, tt.query); got != tt.wantField {
				t.Errorf("field = %q, want %q", got, tt.wantField)
			}
			if tt.wantLog == "" && logs.Len() != 0 {
				t.Errorf("logged %q, want nothing", logs.String())
			}
			if !strings.Contains(logs.String(), tt.wantLog) {
				t.Errorf("log %q lacks %q", logs.String(), tt.wantLog)
			}
		})
	}
}
