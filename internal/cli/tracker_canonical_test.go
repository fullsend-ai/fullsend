package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/statuscomment"
	"github.com/fullsend-ai/fullsend/internal/tracker"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// Runtime and CLI consumers read connections.jira from the canonical
// entity-source model, so a legacy tracker.jira block and its
// connections.jira replacement behave the same.

const legacyAcmeJira = `tracker:
  jira:
    base_url: https://acme.atlassian.net
    project: PROJ
    run_label: ai-agent
    allowed_targets:
      projects: [OPS]
`

const canonicalAcmeJira = `connections:
  jira:
    kind: jira
    base_url: https://acme.atlassian.net
    jira_agent_start_label: ai-agent
    allowed_targets:
      projects: [PROJ, OPS]
entity_sources:
  jira:
    projects: [PROJ]
    query: 'statusCategory != Done'
`

func TestJiraConsumers_LegacyAndCanonicalEquivalent(t *testing.T) {
	for name, body := range map[string]string{"legacy": legacyAcmeJira, "canonical": canonicalAcmeJira} {
		t.Run(name, func(t *testing.T) {
			reader := parseTestConfig(t, body)

			jc := lookupJiraConn(reader)
			require.NoError(t, jc.err)
			assert.Equal(t, "ai-agent", jc.conn.JiraAgentStartLabel, "the start label comes from the connection")

			t.Setenv(jira.EmailEnvVar, "bot@example.com")
			var gotCfg jira.ScopedConfig
			env, err := resolveJiraRunEnv(context.Background(), "jira", jc, false, stubJiraGateway(&gotCfg))
			require.NoError(t, err)
			assert.Equal(t, map[string]string{
				envJiraBaseURL:   "https://acme.atlassian.net",
				envJiraAPIURL:    jira.DefaultAPIURL + "/ex/jira/" + testJiraCloudID,
				envJiraUserEmail: "bot@example.com",
			}, env, "the runtime variable names and values are unchanged")

			cloudID, err := resolveJiraMintCloudID(context.Background(), env[envJiraAPIURL], jc, true, noJiraLookup(t))
			require.NoError(t, err)
			assert.Equal(t, testJiraCloudID, cloudID)

			trackerName, err := resolveTracker("", "", reader)
			require.NoError(t, err)
			assert.Equal(t, trackerJira, trackerName)

			project, err := resolveIssueProject(trackerJira, "", "", reader)
			require.NoError(t, err)
			assert.Equal(t, "PROJ", project)

			tc, fake, err := tracker.NewFakeJiraClientWithFake("https://acme.atlassian.net")
			require.NoError(t, err)
			for _, target := range []string{"", "OPS"} {
				require.NoError(t, runIssuesCreate(context.Background(), &issuesCreateConfig{
					project: target, issueType: "Task", title: "t",
					testClient: tc, testWriter: &bytes.Buffer{}, testConfigReader: reader,
				}))
			}
			require.Len(t, fake.CreatedIssues, 2)
			assert.Equal(t, "PROJ", fake.CreatedIssues[0].ProjectKey)
			assert.Equal(t, "OPS", fake.CreatedIssues[1].ProjectKey)

			err = runIssuesCreate(context.Background(), &issuesCreateConfig{
				project: "SEC", issueType: "Task", title: "t",
				testClient: tc, testWriter: &bytes.Buffer{}, testConfigReader: reader,
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), `Jira project "SEC" is not allowed`)
			assert.Len(t, fake.CreatedIssues, 2, "nothing is created in a disallowed project")
		})
	}
}

func TestCheckJiraTargetProject_Explicit(t *testing.T) {
	conn := config.ResolvedConnection{Name: "jira", Kind: "jira", Origin: config.EntryExplicit,
		AllowedTargets: config.ConnectionAllowedTargets{Projects: []string{"OPS"}}}
	err := checkJiraTargetProject(conn, "SEC")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "connections.jira.allowed_targets.projects")

	err = checkJiraTargetProject(conn, "PROJ")
	require.Error(t, err, "only allowed_targets grants a destination")
	require.NoError(t, checkJiraTargetProject(conn, "ops"))
}

// A canonical Jira source's project is a lookup scope, not a creation grant:
// it only fills in an omitted --project, and the issue commands refuse it
// unless allowed_targets.projects lists it.
func TestJiraIssueTarget_CanonicalSourceProjectNeedsAllowlist(t *testing.T) {
	const base = `connections:
  jira:
    kind: jira
    base_url: https://acme.atlassian.net
%sentity_sources:
  jira:
    projects: [PROJ]
    query: 'statusCategory != Done'
`
	for name, targets := range map[string]string{
		"absent":   "",
		"empty":    "    allowed_targets:\n      projects: []\n",
		"excludes": "    allowed_targets:\n      projects: [OPS]\n",
	} {
		t.Run(name, func(t *testing.T) {
			reader := parseTestConfig(t, fmt.Sprintf(base, targets))

			project, err := resolveIssueProject(trackerJira, "", "", reader)
			require.NoError(t, err)
			assert.Equal(t, "PROJ", project, "the source project still fills in an omitted --project")

			err = checkJiraIssueTarget("PROJ", "", reader)
			require.Error(t, err)
			assert.Contains(t, err.Error(), `Jira project "PROJ" is not allowed`)

			tc, fake, err := tracker.NewFakeJiraClientWithFake("https://acme.atlassian.net")
			require.NoError(t, err)
			err = runIssuesCreate(context.Background(), &issuesCreateConfig{
				issueType: "Task", title: "t",
				testClient: tc, testWriter: &bytes.Buffer{}, testConfigReader: reader,
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), `Jira project "PROJ" is not allowed`)
			assert.Empty(t, fake.CreatedIssues)
		})
	}
}

func TestResolveIssueProject_AmbiguousJiraSources(t *testing.T) {
	reader := parseTestConfig(t, canonicalAcmeJira+`  jira_ops:
    connection: jira
    projects: [OPS]
    query: ''
`)
	_, err := resolveIssueProject(trackerJira, "", "", reader)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no default Jira project is configured")
	assert.Contains(t, err.Error(), "select one explicitly")

	got, err := resolveIssueProject(trackerJira, "OPS", "", reader)
	require.NoError(t, err)
	assert.Equal(t, "OPS", got, "an explicit --project selects among the sources")

	require.NoError(t, checkJiraIssueTarget("OPS", "", reader), "OPS is in allowed_targets")
}

func TestResolveTracker_CanonicalConnections(t *testing.T) {
	got, err := resolveTracker("", "", parseTestConfig(t, "connections:\n  github:\n    kind: github\n"))
	require.NoError(t, err)
	assert.Equal(t, trackerGitHub, got)

	ambiguous := parseTestConfig(t, strings.Replace(canonicalAcmeJira, "connections:\n", "connections:\n  github:\n    kind: github\n", 1))
	_, err = resolveTracker("", "", ambiguous)
	require.Error(t, err, "connections.github and connections.jira are both defaults")
	assert.Contains(t, err.Error(), "--tracker is required")
	assert.Contains(t, err.Error(), "select one explicitly")

	got, err = resolveTracker(trackerJira, "", ambiguous)
	require.NoError(t, err)
	assert.Equal(t, trackerJira, got, "--tracker selects explicitly")

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(canonicalAcmeJira), 0o644))
	got, err = resolveTracker("", dir, nil)
	require.NoError(t, err)
	assert.Equal(t, trackerJira, got)

	invalid := parseTestConfig(t, legacyAcmeJira+canonicalAcmeJira)
	_, err = resolveTracker("", "", invalid)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot be combined")
}

func TestLookupJiraConn_OtherJiraConnectionName(t *testing.T) {
	jc := lookupJiraConn(parseTestConfig(t, "connections:\n  work:\n    kind: jira\n    base_url: https://acme.atlassian.net\n"))
	_, err := jc.get()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rename it to jira")

	_, err = resolveJiraRunEnv(context.Background(), "jira", jc, false, noJiraLookup(t))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot be set")
}

func TestAddJiraRunLabel_LookupError(t *testing.T) {
	var out bytes.Buffer
	addJiraRunLabel(context.Background(), lookupJiraConn(nil), statusOpts{trackerSource: "jira", trackerProject: "PROJ", statusNum: 7}, ui.New(&out))
	assert.Contains(t, out.String(), "Jira run label skipped")

	out.Reset()
	bad := lookupJiraConn(parseTestConfig(t, "connections:\n  jira:\n    kind: jira\n    base_url: https://acme.atlassian.net\n"))
	bad.conn.JiraAgentStartLabel = "bad label"
	addJiraRunLabel(context.Background(), bad, statusOpts{trackerSource: "jira", trackerProject: "PROJ", statusNum: 7}, ui.New(&out))
	assert.Contains(t, out.String(), "jira_agent_start_label must not contain")
}

// A malformed connections.jira.jira_agent_start_label loaded from YAML must
// skip only the best-effort label write, never stop the run.
func TestJiraStartLabel_MalformedFromYAMLSkipsOnlyLabel(t *testing.T) {
	cfg := parseTestConfig(t, `connections:
  jira:
    kind: jira
    base_url: https://acme.atlassian.net
    jira_agent_start_label: "bad label"
`)

	// runAgent resolves runner secrets before any Jira handling, and that
	// step validates every connection. It must accept this YAML too.
	vaultValues, err := resolveVaultRunnerSecrets(context.Background(), cfg, "github")
	require.NoError(t, err)
	assert.Nil(t, vaultValues)

	jc := lookupJiraConn(cfg)
	require.NoError(t, jc.err)

	t.Setenv(jira.EmailEnvVar, "bot@example.com")
	var gotCfg jira.ScopedConfig
	_, err = resolveJiraRunEnv(context.Background(), "jira", jc, false, stubJiraGateway(&gotCfg))
	require.NoError(t, err)

	var out bytes.Buffer
	addJiraRunLabel(context.Background(), jc, statusOpts{trackerSource: "jira", trackerProject: "PROJ", statusNum: 7}, ui.New(&out))
	assert.Contains(t, out.String(), "Jira run label skipped")
	assert.Contains(t, out.String(), "jira_agent_start_label must not contain")
}

func TestNewReconcileStatusCmd_JiraCanonicalConnection(t *testing.T) {
	var gotBaseURL string
	origReconcile := reconcileOrphaned
	origJira := reconcileNewJiraTrackerClient
	reconcileOrphaned = func(context.Context, tracker.Client, string, int, string, string, string, statuscomment.TerminationReason, string, string, bool, string, statuscomment.ReconcileOptions) error {
		return nil
	}
	reconcileNewJiraTrackerClient = func(jc jiraConn) (tracker.Client, error) {
		conn, err := jc.get()
		gotBaseURL = conn.BaseURL
		return tracker.NewForgeClient(gh.New("fake")), err
	}
	t.Cleanup(func() {
		reconcileOrphaned = origReconcile
		reconcileNewJiraTrackerClient = origJira
	})

	dir := t.TempDir()
	writeJiraDispatchEvent(t, dir, "PROJ-123")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("version: \"1\"\n"+canonicalAcmeJira), 0o600))

	cmd := newReconcileStatusCmd()
	cmd.SetArgs([]string{"--run-id", "run-1", "--fullsend-dir", dir})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, "https://acme.atlassian.net", gotBaseURL, "reconciliation routes to the host of connections.jira")
}

func TestSetupStatusNotifier_JiraCanonicalConnection(t *testing.T) {
	t.Setenv(jira.TokenEnvVar, "jira-token")
	t.Setenv("GITHUB_ACTIONS", "")
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("version: \"1\"\n"+canonicalAcmeJira), 0o600))

	n, err := setupStatusNotifier(dir, "code", "github", statusOpts{trackerSource: "jira", trackerProject: "PROJ", statusNum: 7}, ui.New(&bytes.Buffer{}))
	require.NoError(t, err)
	assert.NotNil(t, n)

	empty := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(empty, "config.yaml"), []byte("version: \"1\"\n"), 0o600))
	_, err = setupStatusNotifier(empty, "code", "github", statusOpts{trackerSource: "jira", trackerProject: "PROJ", statusNum: 7}, ui.New(&bytes.Buffer{}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "connections.jira")
}
