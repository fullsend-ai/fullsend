package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const legacyCommandJira = `
tracker:
  jira:
    base_url: https://example.atlassian.net
    api_url: https://gateway.example.com
    project: PROJ
    run_label: ai-agent
    allowed_targets:
      projects: [OPS]
`

const canonicalCommandJira = `
connections:
  jira:
    kind: jira
    base_url: https://example.atlassian.net
    api_url: https://gateway.example.com
    jira_agent_start_label: ai-agent
    allowed_targets:
      projects: [PROJ, OPS]
entity_sources:
  jira:
    projects: [PROJ]
    query: 'statusCategory != Done'
`

func resolveCommandConfig(t *testing.T, body string) *EntityConfig {
	t.Helper()
	ec, err := ResolveEntityConfig(parseEntityConfig(t, body), nil)
	require.NoError(t, err)
	return ec
}

// TestJiraConnection_LegacyAndCanonicalEquivalent checks that a legacy
// tracker.jira block and its connections.jira replacement give consumers
// the same endpoints, start label, creation grants, and command defaults.
func TestJiraConnection_LegacyAndCanonicalEquivalent(t *testing.T) {
	for name, body := range map[string]string{"legacy": legacyCommandJira, "canonical": canonicalCommandJira} {
		t.Run(name, func(t *testing.T) {
			ec := resolveCommandConfig(t, body)
			conn, err := ec.JiraConnection()
			require.NoError(t, err)
			assert.Equal(t, "https://example.atlassian.net", conn.BaseURL)
			assert.Equal(t, "https://gateway.example.com", conn.EffectiveAPIURL())
			assert.Equal(t, "ai-agent", conn.JiraAgentStartLabel)
			assert.ElementsMatch(t, []string{"PROJ", "OPS"}, conn.AllowedTargets.Projects)
			require.NoError(t, conn.ValidateJiraEndpoints())
			require.NoError(t, conn.ValidateJiraAgentStartLabel())

			project, err := ec.JiraCommandProject()
			require.NoError(t, err)
			assert.Equal(t, "PROJ", project)

			tracker, err := ec.CommandDefaultTracker()
			require.NoError(t, err)
			assert.Equal(t, "jira", tracker)
		})
	}
}

func TestJiraConnection_Errors(t *testing.T) {
	var nilEC *EntityConfig
	_, err := nilEC.JiraConnection()
	require.ErrorIs(t, err, ErrJiraConnectionNotConfigured)

	_, err = resolveCommandConfig(t, "kill_switch: false\n").JiraConnection()
	require.ErrorIs(t, err, ErrJiraConnectionNotConfigured)
	assert.Contains(t, err.Error(), "tracker.jira.base_url")

	_, err = resolveCommandConfig(t, "tracker:\n  jira: {}\n").JiraConnection()
	require.ErrorIs(t, err, ErrJiraConnectionNotConfigured, "a provider-only tracker.jira has no site")

	_, err = resolveCommandConfig(t, "tracker:\n  jira:\n    base_url: https://example.atlassian.net\n").JiraConnection()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "project is required", "an incomplete tracker.jira keeps its use-time error")

	_, err = resolveCommandConfig(t, "connections:\n  work:\n    kind: jira\n    base_url: https://example.atlassian.net\n").JiraConnection()
	require.ErrorIs(t, err, ErrJiraConnectionNotConfigured)
	assert.Contains(t, err.Error(), "connections.work has no credential binding")
}

func TestJiraCommandProject(t *testing.T) {
	var nilEC *EntityConfig
	_, err := nilEC.JiraCommandProject()
	require.ErrorIs(t, err, ErrJiraConnectionNotConfigured)

	_, err = resolveCommandConfig(t, "connections:\n  jira:\n    kind: jira\n    base_url: https://example.atlassian.net\n").JiraCommandProject()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no Jira project is configured")

	twoSourcesOneProject := canonicalCommandJira + `  jira_more:
    connection: jira
    projects: [PROJ]
    query: ''
`
	project, err := resolveCommandConfig(t, twoSourcesOneProject).JiraCommandProject()
	require.NoError(t, err)
	assert.Equal(t, "PROJ", project, "sources scoping the same project are not ambiguous")

	ambiguous := canonicalCommandJira + `  jira_ops:
    connection: jira
    projects: [OPS]
    query: ''
`
	_, err = resolveCommandConfig(t, ambiguous).JiraCommandProject()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "several projects (PROJ, OPS): select one explicitly")
}

func TestCommandDefaultTracker(t *testing.T) {
	var nilEC *EntityConfig
	got, err := nilEC.CommandDefaultTracker()
	require.NoError(t, err)
	assert.Empty(t, got)

	for body, want := range map[string]string{
		"kill_switch: false\n":                        "",
		"tracker:\n  github: {}\n":                    "github",
		"tracker:\n  gitlab: {}\n":                    "gitlab",
		"connections:\n  github:\n    kind: github\n": "github",
		"connections:\n  gitlab:\n    kind: gitlab\n    base_url: https://gitlab.example.com\n":    "gitlab",
		"connections:\n  vault1:\n    kind: vault\n    vault_address: https://vault.example.com\n": "",
	} {
		got, err := resolveCommandConfig(t, body).CommandDefaultTracker()
		require.NoError(t, err, body)
		assert.Equal(t, want, got, body)
	}

	_, err = resolveCommandConfig(t, canonicalCommandJira+"  github:\n    query: ''\n    repositories: [a/b]\n").CommandDefaultTracker()
	require.NoError(t, err, "a source does not make a connection ambiguous")

	ambiguous := "connections:\n  github:\n    kind: github\n  jira:\n    kind: jira\n    base_url: https://example.atlassian.net\n"
	_, err = resolveCommandConfig(t, ambiguous).CommandDefaultTracker()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "connections.github, connections.jira")
}

func TestResolvedConnection_ValidateJiraEndpoints(t *testing.T) {
	for _, tc := range []struct {
		name string
		conn ResolvedConnection
		want string
	}{
		{name: "no base_url", conn: ResolvedConnection{Name: "jira"}, want: "tracker.jira.base_url"},
		{name: "translated http", conn: ResolvedConnection{Name: "jira", BaseURL: "http://example.atlassian.net", Origin: EntryTranslated}, want: "tracker.jira: base_url must be an https URL"},
		{name: "explicit credentials", conn: ResolvedConnection{Name: "jira", BaseURL: "https://user:s3cret@example.atlassian.net", Origin: EntryExplicit}, want: "connections.jira: base_url must be an https URL"},
		{name: "explicit api_url", conn: ResolvedConnection{Name: "jira", BaseURL: "https://example.atlassian.net", APIURL: "http://gw.example.com", Origin: EntryExplicit}, want: "connections.jira: api_url must be an https URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.conn.ValidateJiraEndpoints()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, err.Error(), "s3cret")
		})
	}
}

func TestResolvedConnection_JiraAgentStartLabel(t *testing.T) {
	translated := ResolvedConnection{Name: "jira", JiraAgentStartLabel: "bad label", Origin: EntryTranslated}
	require.EqualError(t, translated.ValidateJiraAgentStartLabel(), "tracker.jira.run_label must not contain whitespace or control characters")

	explicit := ResolvedConnection{Name: "jira", JiraAgentStartLabel: "bad\tlabel", Origin: EntryExplicit}
	require.EqualError(t, explicit.ValidateJiraAgentStartLabel(), "connections.jira: jira_agent_start_label must not contain whitespace or control characters")

	require.NoError(t, ResolvedConnection{JiraAgentStartLabel: "ok-label"}.ValidateJiraAgentStartLabel())
}
