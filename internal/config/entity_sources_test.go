package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// parseEntityConfig parses one config.yaml layer.
func parseEntityConfig(t *testing.T, body string) PerRepoConfigReader {
	t.Helper()
	r, err := ParsePerRepoConfig([]byte(body))
	require.NoError(t, err)
	return r
}

var githubOrigin = &ConfigOrigin{Provider: ConnectionKindGitHub, Host: "github.com", Repository: "example/project"}

const contractExample = `
connections:
  jira1:
    kind: jira
    base_url: https://example.atlassian.net
    api_url: https://api.atlassian.com
entity_sources:
  github:
    query: 'is:open -label:blocked'
  jira_work:
    connection: jira1
    projects: [PROJ1]
    query: 'statusCategory != Done'
    discovery: true
  jira_related:
    connection: jira1
    projects: [PROJ1, PROJ2]
    query: ''
    discovery: false
agents:
  - name: code
    entities:
      source: [jira_work]
      target: [native]
      related_work: [jira_related]
  - name: triage
    entities:
      source: [native, jira_work]
`

func TestResolveEntityConfig_ContractExample(t *testing.T) {
	r := parseEntityConfig(t, contractExample)
	require.NoError(t, r.(interface{ Validate() error }).Validate())
	ec, err := ResolveEntityConfig(r, githubOrigin)
	require.NoError(t, err)

	native := ec.Sources["github"]
	assert.Equal(t, EntryExplicit, native.Origin)
	assert.Equal(t, "https://github.com", native.Connection.BaseURL, "the origin host fills the provider-default connection")
	assert.Equal(t, EntrySynthesized, native.Connection.Origin)
	assert.Equal(t, []string{"example/project"}, native.Repositories, "the clone path is the default scope")

	code, err := ec.AgentBindings("code", map[string]string{"source": EntityKindWorkItem, "target": EntityKindChangeProposal, "related_work": EntityKindWorkItem})
	require.NoError(t, err)
	assert.Equal(t, "jira_work", code["source"].Sources[0].Name)
	assert.Equal(t, "github", code["target"].Sources[0].Name)
	assert.Equal(t, []string{"PROJ1", "PROJ2"}, code["related_work"].Sources[0].Projects)

	kinds, err := ResolveEntityKinds(map[string]string{})
	require.NoError(t, err)
	triage, err := ec.AgentBindings("triage", kinds)
	require.NoError(t, err)
	require.Len(t, triage["target"].Sources, 2, "an omitted target copies the source list")
	assert.Equal(t, "github", triage["target"].Sources[0].Name)
	assert.Equal(t, "jira_work", triage["target"].Sources[1].Name)

	// The jira-poll event driver selects every Jira source with discovery
	// enabled, bound or not. The lookup-only jira_related source sets
	// discovery: false, so only jira_work is polled.
	scope, err := ec.JiraDiscoveryScope()
	require.NoError(t, err)
	assert.True(t, scope.Enabled)
	assert.Equal(t, []string{"jira_work"}, scope.Sources)
	assert.Equal(t, []string{"PROJ1"}, scope.Projects)
	assert.Equal(t, "statusCategory != Done", scope.Query)
	assert.Equal(t, "https://example.atlassian.net", scope.Connection.BaseURL)

	// Omitting discovery on the lookup-only source defaults it to true. Its
	// empty query differs from jira_work's, so the one-query driver refuses
	// the scope until discovery: false is set (the upgrade step).
	omitted := strings.Replace(contractExample, "    discovery: false\n", "", 1)
	require.NotEqual(t, contractExample, omitted)
	ec, err = ResolveEntityConfig(parseEntityConfig(t, omitted), githubOrigin)
	require.NoError(t, err)
	_, err = ec.JiraDiscoveryScope()
	require.ErrorIs(t, err, ErrEntityUnsupported)
	assert.Contains(t, err.Error(), "set discovery: false on the sources it must not poll")
}

func TestAgentBindings_Defaults(t *testing.T) {
	r := parseEntityConfig(t, "agents:\n  - name: triage\n    entities:\n      source: [native, github]\n")
	ec, err := ResolveEntityConfig(r, githubOrigin)
	require.NoError(t, err)
	kinds, _ := ResolveEntityKinds(map[string]string{})
	got, err := ec.AgentBindings("triage", kinds)
	require.NoError(t, err)
	assert.Len(t, got["source"].Sources, 1, "native and its provider name deduplicate")
	assert.Equal(t, "", got["source"].Sources[0].Query, "the synthesized GitHub native source is all-state")

	// An agent without bindings defaults to [native] for both slots.
	got, err = ec.AgentBindings("review", kinds)
	require.NoError(t, err)
	assert.Equal(t, "github", got["source"].Sources[0].Name)
	assert.Equal(t, "github", got["target"].Sources[0].Name)

	// An explicit empty source suppresses defaults, and the target copies it.
	r = parseEntityConfig(t, "agents:\n  - name: triage\n    entities:\n      source: []\n")
	ec, err = ResolveEntityConfig(r, githubOrigin)
	require.NoError(t, err)
	got, err = ec.AgentBindings("triage", kinds)
	require.NoError(t, err)
	assert.Empty(t, got["source"].Sources)
	assert.Empty(t, got["target"].Sources)

	_, err = ec.AgentBindings("triage", nil)
	require.Error(t, err, "a legacy harness without entity_kinds has no bindings")
}

func TestAgentBindings_GitLabOrigin(t *testing.T) {
	r := parseEntityConfig(t, "agents:\n  - name: triage\n")
	ec, err := ResolveEntityConfig(r, &ConfigOrigin{Provider: ConnectionKindGitLab, Host: "gitlab.example.com", Repository: "group/sub/project"})
	require.NoError(t, err)
	src := ec.Sources["gitlab"]
	assert.Equal(t, "all", src.Query)
	assert.Equal(t, "https://gitlab.example.com", src.Connection.BaseURL)
	assert.Equal(t, []string{"group/sub/project"}, src.Repositories)
}

func TestAgentBindings_Errors(t *testing.T) {
	jiraConn := "connections:\n  jira1:\n    kind: jira\n    base_url: https://example.atlassian.net\n" +
		"entity_sources:\n  jira_work:\n    connection: jira1\n    projects: [PROJ]\n    query: ''\n"
	for name, tc := range map[string]struct {
		body        string
		kinds       map[string]string
		origin      *ConfigOrigin
		wantErr     string
		unsupported bool
	}{
		"jira target needs explicit change-proposal target": {
			body:        jiraConn + "agents:\n  - name: code\n    entities:\n      source: [jira_work]\n",
			kinds:       map[string]string{"source": EntityKindWorkItem, "target": EntityKindChangeProposal},
			wantErr:     "does not support the change_proposal kind",
			unsupported: true,
		},
		"unknown slot": {
			body:    "agents:\n  - name: code\n    entities:\n      extra: [native]\n",
			kinds:   map[string]string{"source": EntityKindWorkItem, "target": EntityKindWorkItem},
			wantErr: "unknown slot",
		},
		"additional slot needs a binding": {
			body:    "agents:\n  - name: code\n",
			kinds:   map[string]string{"source": EntityKindWorkItem, "target": EntityKindWorkItem, "related": EntityKindWorkItem},
			wantErr: "explicit, nonempty binding list",
		},
		"native without origin": {
			body:    "agents:\n  - name: code\n",
			kinds:   map[string]string{"source": EntityKindWorkItem, "target": EntityKindWorkItem},
			origin:  nil,
			wantErr: "no trusted configuration origin",
		},
		"unbound cross-provider preset": {
			body:    "entity_sources:\n  gitlab:\n    query: open\nagents:\n  - name: code\n    entities:\n      source: [gitlab]\n",
			kinds:   map[string]string{"source": EntityKindWorkItem, "target": EntityKindWorkItem},
			wantErr: "preset for another provider",
		},
		"undeclared provider name": {
			body:    "agents:\n  - name: code\n    entities:\n      source: [gitlab]\n",
			kinds:   map[string]string{"source": EntityKindWorkItem, "target": EntityKindWorkItem},
			wantErr: "needs connections.gitlab",
		},
		"query kind assertion disagrees": {
			body:    "entity_sources:\n  github:\n    query: 'is:pr is:open'\n",
			kinds:   map[string]string{"source": EntityKindWorkItem, "target": EntityKindWorkItem},
			wantErr: "applies to change_proposal entities",
		},
	} {
		t.Run(name, func(t *testing.T) {
			origin := githubOrigin
			if name == "native without origin" {
				origin = tc.origin
			}
			ec, err := ResolveEntityConfig(parseEntityConfig(t, tc.body), origin)
			require.NoError(t, err)
			_, err = ec.AgentBindings("code", tc.kinds)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Equal(t, tc.unsupported, errors.Is(err, ErrEntityUnsupported))
		})
	}
}

func TestResolveEntityConfig_ExternalGitLabSource(t *testing.T) {
	body := `
connections:
  github:
    kind: github
    base_url: https://github.example.com
  gitlab:
    kind: gitlab
    base_url: https://gitlab.example.com
entity_sources:
  github:
    query: 'is:open -label:blocked'
  gitlab:
    repositories: [example/related-work]
    query: open
agents:
  - name: triage
    entities:
      source: [native, gitlab]
      target: [github]
`
	r := parseEntityConfig(t, body)
	require.NoError(t, r.(interface{ Validate() error }).Validate())
	ec, err := ResolveEntityConfig(r, githubOrigin)
	require.NoError(t, err)
	assert.Equal(t, "https://github.example.com", ec.Sources["github"].Connection.BaseURL, "an explicit endpoint wins over the clone host")
	assert.Equal(t, []string{"example/project"}, ec.Sources["github"].Repositories, "the clone path carries over to the enterprise endpoint")
	got, err := ec.AgentBindings("triage", map[string]string{"source": EntityKindWorkItem, "target": EntityKindWorkItem})
	require.NoError(t, err)
	require.Len(t, got["source"].Sources, 2)
	assert.Equal(t, []string{"example/related-work"}, got["source"].Sources[1].Repositories)
}

func TestResolveEntityConfig_ValidationErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		body        string
		wantErr     string
		unsupported bool
	}{
		"native source name": {
			body: "entity_sources:\n  native:\n    query: ''\n", wantErr: "reserved native binding selector",
		},
		"source declares kind": {
			body: "entity_sources:\n  s:\n    kind: work_item\n    query: ''\n", wantErr: "must not declare kind",
		},
		"unknown source field": {
			body: "entity_sources:\n  s:\n    connection: jira1\n    queries: ''\n", wantErr: "queries",
		},
		"missing query": {
			body: "connections:\n  jira1:\n    kind: jira\n    base_url: https://example.atlassian.net\nentity_sources:\n  s:\n    connection: jira1\n    projects: [A]\n", wantErr: "query is required",
		},
		"missing connection": {
			body: "entity_sources:\n  s:\n    projects: [A]\n    query: ''\n", wantErr: `connection "s" is not declared`,
		},
		"reserved source with other connection": {
			body: "connections:\n  enterprise:\n    kind: github\n    base_url: https://github.example.com\nentity_sources:\n  github:\n    connection: enterprise\n    query: ''\n", wantErr: "uses only its same-named connection",
		},
		"jira empty projects": {
			body: "connections:\n  jira1:\n    kind: jira\n    base_url: https://example.atlassian.net\nentity_sources:\n  s:\n    connection: jira1\n    projects: []\n    query: ''\n", wantErr: "nonempty projects",
		},
		"jira duplicate projects": {
			body: "connections:\n  jira1:\n    kind: jira\n    base_url: https://example.atlassian.net\nentity_sources:\n  s:\n    connection: jira1\n    projects: [A, A]\n    query: ''\n", wantErr: "duplicate entry",
		},
		"jira bad project key": {
			body: "connections:\n  jira1:\n    kind: jira\n    base_url: https://example.atlassian.net\nentity_sources:\n  s:\n    connection: jira1\n    projects: [lower]\n    query: ''\n", wantErr: "must be a Jira project key",
		},
		"jira unbalanced query": {
			body: "connections:\n  jira1:\n    kind: jira\n    base_url: https://example.atlassian.net\nentity_sources:\n  s:\n    connection: jira1\n    projects: [A]\n    query: 'a = b) OR (c = d'\n", wantErr: "unbalanced parentheses",
		},
		"vault connection for entities": {
			body: "connections:\n  v:\n    kind: vault\n    vault_address: https://vault.example.com\nentity_sources:\n  s:\n    connection: v\n    repositories: [a/b]\n    query: ''\n", wantErr: "not an entity connection kind",
		},
		"forgejo adapter": {
			body: "connections:\n  forgejo:\n    base_url: https://forgejo.example.com\nentity_sources:\n  forgejo:\n    repositories: [a/b]\n    query: ''\n", wantErr: "no enabled entity adapter", unsupported: true,
		},
		"named forge connection needs repositories": {
			body: "connections:\n  ghe:\n    kind: github\n    base_url: https://github.example.com\nentity_sources:\n  s:\n    connection: ghe\n    query: ''\n", wantErr: "repositories is required",
		},
		"github nested repository path": {
			body: "connections:\n  ghe:\n    kind: github\n    base_url: https://github.example.com\nentity_sources:\n  s:\n    connection: ghe\n    repositories: [owner/repo/extra]\n    query: ''\n", wantErr: "must be owner/repo for a github connection",
		},
		"gitlab bad query": {
			body: "connections:\n  gitlab:\n    base_url: https://gitlab.example.com\nentity_sources:\n  s:\n    connection: gitlab\n    repositories: [a/b]\n    query: opened\n", wantErr: "use open, closed, or all",
		},
		"forge source with projects": {
			body: "entity_sources:\n  github:\n    projects: [A]\n    query: ''\n", wantErr: "projects is valid only for Jira",
		},
		"unknown binding name": {
			body: "agents:\n  - name: code\n    entities:\n      source: [nowhere]\n", wantErr: `"nowhere" is not an entity source`,
		},
		"binding not a list": {
			body: "agents:\n  - name: code\n    entities:\n      source: native\n", wantErr: "must be a list of scope names",
		},
		"duplicate binding": {
			body: "agents:\n  - name: code\n    entities:\n      source: [native, native]\n", wantErr: "duplicate scope",
		},
		"explicit connection non-https base_url": {
			body: "connections:\n  ghe:\n    kind: github\n    base_url: http://github.example.com\nentity_sources:\n  s:\n    connection: ghe\n    repositories: [a/b]\n    query: ''\n", wantErr: "must be an https URL",
		},
		"explicit connection embedded credentials": {
			body: "connections:\n  jira1:\n    kind: jira\n    base_url: https://user:pw@example.atlassian.net\n", wantErr: "without credentials",
		},
		"explicit connection reserved name kind mismatch": {
			body: "connections:\n  github:\n    kind: gitlab\n", wantErr: "reserved provider-default connection",
		},
		"explicit connection invalid allowed_targets": {
			body: "connections:\n  ghe:\n    kind: github\n    base_url: https://github.example.com\n    allowed_targets:\n      groups: [g]\n", wantErr: "accepts only orgs and repos",
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, err := ParsePerRepoConfig([]byte(tc.body))
			if err == nil {
				_, err = ResolveEntityConfig(r, githubOrigin)
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Equal(t, tc.unsupported, errors.Is(err, ErrEntityUnsupported))
		})
	}
}

func TestValidateSecretConnection_EntityKinds(t *testing.T) {
	for name, tc := range map[string]struct {
		conn    SecretConnection
		connKey string
		wantErr string
	}{
		"reserved implied kind":   {conn: SecretConnection{BaseURL: "https://github.example.com"}, connKey: "github"},
		"reserved kind mismatch":  {conn: SecretConnection{Kind: "gitlab"}, connKey: "github", wantErr: "reserved provider-default connection"},
		"jira needs base_url":     {conn: SecretConnection{Kind: "jira"}, connKey: "j", wantErr: "base_url is required"},
		"credentials in base_url": {conn: SecretConnection{Kind: "jira", BaseURL: "https://user:pw@example.atlassian.net"}, connKey: "j", wantErr: "without credentials"},
		"api_url only jira":       {conn: SecretConnection{Kind: "github", APIURL: "https://api.example.com"}, connKey: "g", wantErr: "api_url is valid only with kind: jira"},
		"vault fields on entity":  {conn: SecretConnection{Kind: "gitlab", VaultRole: "r"}, connKey: "g", wantErr: "vault_* fields"},
		"entity fields on vault":  {conn: SecretConnection{Kind: "vault", VaultAddress: "https://vault.example.com", BaseURL: "https://x.example.com"}, connKey: "v", wantErr: "valid only with an entity connection kind"},
		"jira targets":            {conn: SecretConnection{Kind: "jira", BaseURL: "https://example.atlassian.net", AllowedTargets: &ConnectionAllowedTargets{Projects: []string{"A"}}}, connKey: "j"},
		"jira targets repos":      {conn: SecretConnection{Kind: "jira", BaseURL: "https://example.atlassian.net", AllowedTargets: &ConnectionAllowedTargets{Repos: []string{"a/b"}}}, connKey: "j", wantErr: "accepts only projects"},
		"github targets groups":   {conn: SecretConnection{Kind: "github", AllowedTargets: &ConnectionAllowedTargets{Groups: []string{"g"}}}, connKey: "g", wantErr: "accepts only orgs and repos"},
		"github bad repo":         {conn: SecretConnection{Kind: "github", AllowedTargets: &ConnectionAllowedTargets{Repos: []string{"a"}}}, connKey: "g", wantErr: "must be owner/repo"},
		"gitlab targets":          {conn: SecretConnection{Kind: "gitlab", AllowedTargets: &ConnectionAllowedTargets{Groups: []string{"g/s"}, Repos: []string{"g/s/p"}}}, connKey: "g"},
		"gitlab targets orgs":     {conn: SecretConnection{Kind: "gitlab", AllowedTargets: &ConnectionAllowedTargets{Orgs: []string{"o"}}}, connKey: "g", wantErr: "accepts only groups and repos"},
		"unknown kind":            {conn: SecretConnection{Kind: "bitbucket"}, connKey: "b", wantErr: "unknown kind"},
		"jira start label":        {conn: SecretConnection{Kind: "jira", BaseURL: "https://example.atlassian.net", JiraAgentStartLabel: "fullsend-run"}, connKey: "jira"},
		"start label with space":  {conn: SecretConnection{Kind: "jira", BaseURL: "https://example.atlassian.net", JiraAgentStartLabel: "my label"}, connKey: "jira", wantErr: "jira_agent_start_label must not contain whitespace"},
		"start label only jira":   {conn: SecretConnection{Kind: "github", JiraAgentStartLabel: "x"}, connKey: "github", wantErr: "jira_agent_start_label is valid only with kind: jira"},
		"start label on vault":    {conn: SecretConnection{Kind: "vault", VaultAddress: "https://vault.example.com", JiraAgentStartLabel: "x"}, connKey: "v", wantErr: "valid only with an entity connection kind"},
		"jira poll limits":        {conn: SecretConnection{Kind: "jira", BaseURL: "https://example.atlassian.net", Poll: &JiraConnectionPoll{MaxDispatchesPerCycle: intPtr(250), BackfillWindowHours: intPtr(MaxJiraPollBackfillWindowHours)}}, connKey: "jira"},
		"poll limit too low":      {conn: SecretConnection{Kind: "jira", BaseURL: "https://example.atlassian.net", Poll: &JiraConnectionPoll{MaxDispatchesPerCycle: intPtr(0)}}, connKey: "jira", wantErr: "connections.jira: poll.max_dispatches_per_cycle must be a whole number from 1 to 250 (got 0)"},
		"poll limit too high":     {conn: SecretConnection{Kind: "jira", BaseURL: "https://example.atlassian.net", Poll: &JiraConnectionPoll{MaxDispatchesPerCycle: intPtr(251)}}, connKey: "jira", wantErr: "(got 251)"},
		"poll window too short":   {conn: SecretConnection{Kind: "jira", BaseURL: "https://example.atlassian.net", Poll: &JiraConnectionPoll{BackfillWindowHours: intPtr(0)}}, connKey: "jira", wantErr: "connections.jira: poll.backfill_window_hours must be a whole number of hours from 1 to 2562047 (got 0)"},
		"poll window too long":    {conn: SecretConnection{Kind: "jira", BaseURL: "https://example.atlassian.net", Poll: &JiraConnectionPoll{BackfillWindowHours: intPtr(MaxJiraPollBackfillWindowHours + 1)}}, connKey: "jira", wantErr: "(got 2562048)"},
		"poll only jira":          {conn: SecretConnection{Kind: "github", Poll: &JiraConnectionPoll{}}, connKey: "github", wantErr: "connections.github: poll is valid only with kind: jira"},
		"poll on vault":           {conn: SecretConnection{Kind: "vault", VaultAddress: "https://vault.example.com", Poll: &JiraConnectionPoll{}}, connKey: "v", wantErr: "valid only with an entity connection kind"},
	} {
		t.Run(name, func(t *testing.T) {
			err := validateSecretConnection(tc.connKey, tc.conn)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
	err := validateSecretSources(map[string]SecretConnection{"j": {Kind: "jira", BaseURL: "https://example.atlassian.net"}},
		map[string]SecretSource{"JIRA_TOKEN": {Connection: "j"}}, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a secret service")
}

func intPtr(v int) *int { return &v }

// connections.<name>.poll sets the Jira poller's per-cycle limit and
// backfill window, with the defaults and bounds of tracker.jira.poll (ADR
// 0085, Decision items 2 to 4).
func TestJiraConnectionPoll(t *testing.T) {
	const jira = "connections:\n  jira:\n    kind: jira\n    base_url: https://example.atlassian.net\n"
	t.Run("set and default", func(t *testing.T) {
		ec, err := ResolveEntityConfig(parseEntityConfig(t, jira+"    poll:\n      max_dispatches_per_cycle: 40\n      backfill_window_hours: 72\n"), nil)
		require.NoError(t, err)
		limit, hours := ec.Connections[ConnectionKindJira].JiraPollLimits()
		assert.Equal(t, [2]int{40, 72}, [2]int{limit, hours})

		ec, err = ResolveEntityConfig(parseEntityConfig(t, jira), nil)
		require.NoError(t, err)
		limit, hours = ec.Connections[ConnectionKindJira].JiraPollLimits()
		assert.Equal(t, [2]int{DefaultJiraPollMaxDispatchesPerCycle, DefaultJiraPollBackfillWindowHours}, [2]int{limit, hours})

		for _, empty := range []string{"~", ""} {
			ec, err = ResolveEntityConfig(parseEntityConfig(t, jira+"    poll:\n      max_dispatches_per_cycle: "+empty+"\n      backfill_window_hours: "+empty+"\n"), nil)
			require.NoError(t, err, empty)
			limit, hours = ec.Connections[ConnectionKindJira].JiraPollLimits()
			assert.Equal(t, [2]int{DefaultJiraPollMaxDispatchesPerCycle, DefaultJiraPollBackfillWindowHours}, [2]int{limit, hours}, empty)
		}
	})
	t.Run("out of range", func(t *testing.T) {
		cfg, err := ParsePerRepoConfigWriter([]byte(jira + "    poll:\n      max_dispatches_per_cycle: 251\n"))
		require.NoError(t, err)
		const want = "connections.jira: poll.max_dispatches_per_cycle must be a whole number from 1 to 250 (got 251)"
		require.ErrorContains(t, cfg.Validate(), want)
		require.ErrorContains(t, ValidateManagedLayer(cfg), want)
		require.ErrorContains(t, ValidateRuntimeSecretSources(cfg), want)
		_, err = ResolveEntityConfig(cfg, nil)
		require.ErrorContains(t, err, want)
	})
	t.Run("whole numbers only", func(t *testing.T) {
		for _, key := range []string{"max_dispatches_per_cycle", "backfill_window_hours"} {
			for _, value := range []string{"2.5", "3.0", "1e2", "many", `"7"`} {
				_, err := ParsePerRepoConfig([]byte(jira + "    poll:\n      " + key + ": " + value + "\n"))
				require.Error(t, err, value)
				assert.Contains(t, err.Error(), "connections: poll."+key+" must be a whole number", value)
			}
		}
	})
	t.Run("unknown key", func(t *testing.T) {
		body := jira + "    poll:\n      enabled: true\n"
		_, err := ParsePerRepoConfig([]byte(body))
		require.ErrorContains(t, err, `connections: poll: unknown field "enabled"`)
		var managed ManagedConfig
		require.ErrorContains(t, yaml.Unmarshal([]byte(body), &managed), `connections: poll: unknown field "enabled"`)
	})
	t.Run("shapes", func(t *testing.T) {
		defaults := [2]int{DefaultJiraPollMaxDispatchesPerCycle, DefaultJiraPollBackfillWindowHours}
		limit, hours := (*JiraConnectionPoll)(nil).limits()
		assert.Equal(t, defaults, [2]int{limit, hours})
		assert.Nil(t, (*JiraConnectionPoll)(nil).clone())
		assert.Equal(t, &JiraConnectionPoll{}, (&JiraConnectionPoll{}).clone())

		// yaml.v3 does not call UnmarshalYAML for a null node, so a null
		// poll stays nil and is accepted on any connection.
		const github = "connections:\n  github:\n    kind: github\n"
		for _, body := range []string{jira + "    poll: ~\n", jira + "    poll:\n", github + "    poll: ~\n"} {
			ec, err := ResolveEntityConfig(parseEntityConfig(t, body), nil)
			require.NoError(t, err, body)
			for _, c := range ec.Connections {
				assert.Nil(t, c.Poll, body)
			}
		}

		// An empty mapping is a poll with both defaults: it shows in the
		// effective view and is refused on a connection that is not kind: jira.
		r := parseEntityConfig(t, jira+"    poll: {}\n")
		ec, err := ResolveEntityConfig(r, nil)
		require.NoError(t, err)
		assert.Equal(t, &JiraConnectionPoll{}, ec.Connections[ConnectionKindJira].Poll)
		limit, hours = ec.Connections[ConnectionKindJira].JiraPollLimits()
		assert.Equal(t, defaults, [2]int{limit, hours})
		out, err := EffectiveYAML(r)
		require.NoError(t, err)
		assert.Contains(t, string(out), "        poll: {}\n")
		_, err = ResolveEntityConfig(parseEntityConfig(t, github+"    poll: {}\n"), nil)
		require.ErrorContains(t, err, "connections.github: poll is valid only with kind: jira")

		// A scalar or a list fails yaml's own type check, which names the line.
		for _, value := range []string{"5", "true", "[1]"} {
			_, err := ParsePerRepoConfig([]byte(jira + "    poll: " + value + "\n"))
			require.ErrorContains(t, err, "line 5: cannot unmarshal", value)
		}
	})
	t.Run("clone", func(t *testing.T) {
		in := map[string]SecretConnection{"jira": {Kind: "jira", Poll: &JiraConnectionPoll{MaxDispatchesPerCycle: intPtr(40), BackfillWindowHours: intPtr(72)}}}
		out := cloneSecretConnections(in)
		require.Equal(t, in, out)
		*out["jira"].Poll.MaxDispatchesPerCycle, *out["jira"].Poll.BackfillWindowHours = 1, 1
		assert.Equal(t, 40, *in["jira"].Poll.MaxDispatchesPerCycle)
		assert.Equal(t, 72, *in["jira"].Poll.BackfillWindowHours)
	})
}

func TestResolveEntityConfig_LegacyTracker(t *testing.T) {
	t.Run("jira becomes a one-project scope", func(t *testing.T) {
		r := parseEntityConfig(t, `tracker:
  jira:
    base_url: https://example.atlassian.net
    api_url: https://gateway.example.com
    project: PROJ
    allowed_targets:
      projects: [OTHER]
    poll:
      enabled: true
      query: 'labels = x ORDER BY created ASC'
`)
		ec, err := ResolveEntityConfig(r, nil)
		require.NoError(t, err)
		require.Len(t, ec.Connections, 1)
		conn := ec.Connections[ConnectionKindJira]
		assert.Equal(t, EntryTranslated, conn.Origin)
		assert.Equal(t, ConnectionKindJira, conn.Kind)
		assert.Equal(t, "https://example.atlassian.net", conn.BaseURL)
		assert.Equal(t, "https://gateway.example.com", conn.APIURL)
		assert.Equal(t, []string{"OTHER", "PROJ"}, conn.AllowedTargets.Projects, "the primary project keeps its implicit grant")
		require.Len(t, ec.Sources, 1)
		src := ec.Sources[ConnectionKindJira]
		assert.Equal(t, EntryTranslated, src.Origin)
		assert.Equal(t, ConnectionKindJira, src.Connection.Name)
		assert.Equal(t, []string{"PROJ"}, src.Projects)
		assert.Equal(t, &LegacyCommandDefault{Connection: ConnectionKindJira, Project: "PROJ"}, ec.LegacyCommandDefault)
		assert.Equal(t, 0, ec.LegacyTrackerLayer)
		assert.True(t, src.Discovery)
		assert.Equal(t, "labels = x ORDER BY created ASC", src.Query)

		scope, err := ec.JiraDiscoveryScope()
		require.NoError(t, err)
		assert.True(t, scope.Enabled)
		assert.Equal(t, []string{"PROJ"}, scope.Projects)
		assert.Equal(t, "https://gateway.example.com", scope.Connection.EffectiveAPIURL())

		// Normalization creates no entity bindings.
		for _, a := range r.AgentEntries() {
			assert.Empty(t, a.Entities)
		}
	})
	t.Run("poll disabled", func(t *testing.T) {
		r := parseEntityConfig(t, "tracker:\n  jira:\n    base_url: https://example.atlassian.net\n    project: PROJ\n")
		ec, err := ResolveEntityConfig(r, nil)
		require.NoError(t, err)
		scope, err := ec.JiraDiscoveryScope()
		require.NoError(t, err)
		assert.False(t, scope.Enabled)
		assert.Equal(t, []string{"PROJ"}, scope.Projects)
		assert.Equal(t, DefaultJiraPollQuery, scope.Query)
	})
	t.Run("poll limits move to the connection", func(t *testing.T) {
		for _, tc := range []struct {
			poll string
			want [2]int
		}{
			{"      max_dispatches_per_cycle: 40\n      backfill_window_hours: 72\n", [2]int{40, 72}},
			{"      max_dispatches_per_cycle: 40\n", [2]int{40, DefaultJiraPollBackfillWindowHours}},
			{"      backfill_window_hours: 72\n", [2]int{DefaultJiraPollMaxDispatchesPerCycle, 72}},
		} {
			ec, err := ResolveEntityConfig(parseEntityConfig(t, enabledLegacyJira+tc.poll), nil)
			require.NoError(t, err, tc.poll)
			scope, err := ec.JiraDiscoveryScope()
			require.NoError(t, err, tc.poll)
			limit, hours := scope.Connection.JiraPollLimits()
			assert.Equal(t, tc.want, [2]int{limit, hours}, tc.poll)
		}
	})
	t.Run("run_label becomes jira_agent_start_label", func(t *testing.T) {
		r := parseEntityConfig(t, "tracker:\n  jira:\n    base_url: https://example.atlassian.net\n    project: PROJ\n    run_label: fullsend-run\n")
		ec, err := ResolveEntityConfig(r, nil)
		require.NoError(t, err)
		assert.Equal(t, "fullsend-run", ec.Connections[ConnectionKindJira].JiraAgentStartLabel)
	})
	t.Run("provider-only blocks attach allowed_targets to the provider connection", func(t *testing.T) {
		for _, tc := range []struct {
			body, provider string
			want           ConnectionAllowedTargets
		}{
			{"tracker:\n  github:\n    allowed_targets:\n      orgs: [o]\n      repos: [a/b]\n", "github", ConnectionAllowedTargets{Orgs: []string{"o"}, Repos: []string{"a/b"}}},
			{"tracker:\n  gitlab:\n    allowed_targets:\n      groups: [g]\n", "gitlab", ConnectionAllowedTargets{Groups: []string{"g"}}},
			{"tracker:\n  jira:\n    allowed_targets:\n      projects: [P]\n", "jira", ConnectionAllowedTargets{Projects: []string{"P"}}},
		} {
			ec, err := ResolveEntityConfig(parseEntityConfig(t, tc.body), nil)
			require.NoError(t, err)
			require.Len(t, ec.Connections, 1, tc.provider)
			conn := ec.Connections[tc.provider]
			assert.Equal(t, tc.want, conn.AllowedTargets)
			assert.Equal(t, tc.provider, conn.Kind)
			assert.Equal(t, EntryTranslated, conn.Origin)
			assert.Empty(t, ec.Sources, "a provider-only block creates no discovery scope")
			assert.Equal(t, &LegacyCommandDefault{Connection: tc.provider}, ec.LegacyCommandDefault)
		}
	})
	t.Run("origin fills the host of the translated provider connection", func(t *testing.T) {
		ec, err := ResolveEntityConfig(parseEntityConfig(t, "tracker:\n  github:\n    allowed_targets:\n      repos: [a/b]\n"), githubOrigin)
		require.NoError(t, err)
		conn := ec.Connections[ConnectionKindGitHub]
		assert.Equal(t, EntryTranslated, conn.Origin)
		assert.Equal(t, "https://github.com", conn.BaseURL)
		assert.Equal(t, []string{"a/b"}, conn.AllowedTargets.Repos)
		assert.Equal(t, EntrySynthesized, ec.Sources[ConnectionKindGitHub].Origin, "the native source is the origin default, not a translated scope")
	})
	t.Run("tracker on another provider leaves the origin connection without grants", func(t *testing.T) {
		ec, err := ResolveEntityConfig(parseEntityConfig(t, "tracker:\n  gitlab:\n    allowed_targets:\n      groups: [g]\n"), githubOrigin)
		require.NoError(t, err)
		assert.Empty(t, ec.Connections[ConnectionKindGitHub].AllowedTargets, "grants are not copied to another provider-default connection")
		assert.Equal(t, []string{"g"}, ec.Connections[ConnectionKindGitLab].AllowedTargets.Groups)
	})
	t.Run("incomplete jira keeps its use-time failure", func(t *testing.T) {
		ec, err := ResolveEntityConfig(parseEntityConfig(t, "tracker:\n  jira:\n    project: PROJ\n"), nil)
		require.NoError(t, err)
		_, err = ec.JiraDiscoveryScope()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "base_url is required")
	})
	t.Run("an endpoint that cannot be preserved fails translation", func(t *testing.T) {
		for _, jira := range []string{
			"base_url: http://127.0.0.1:8080\n    project: PROJ",
			"base_url: https://example.atlassian.net\n    api_url: http://localhost:8080\n    project: PROJ",
			"allowed_targets:\n      projects: [P]\n    base_url: http://example.atlassian.net",
		} {
			_, err := ResolveEntityConfig(parseEntityConfig(t, "tracker:\n  jira:\n    "+jira+"\n"), nil)
			require.Error(t, err, jira)
			assert.Contains(t, err.Error(), "cannot translate tracker.jira to connections.jira")
			assert.Contains(t, err.Error(), "must be an https URL")
		}
	})
	t.Run("translated entries are bindable by provider name", func(t *testing.T) {
		r := parseEntityConfig(t, enabledLegacyJira+"agents:\n  - name: triage\n    entities:\n      source: [jira]\n")
		ec, err := ResolveEntityConfig(r, nil)
		require.NoError(t, err)
		slots, err := ec.AgentBindings("triage", map[string]string{EntitySlotSource: EntityKindWorkItem, EntitySlotTarget: EntityKindWorkItem})
		require.NoError(t, err)
		require.Len(t, slots[EntitySlotSource].Sources, 1)
		assert.Equal(t, ConnectionKindJira, slots[EntitySlotSource].Sources[0].Name)
	})
}

// enabledLegacyJira is a complete tracker.jira block with polling enabled.
const enabledLegacyJira = `tracker:
  jira:
    base_url: https://example.atlassian.net
    project: PROJ
    poll:
      enabled: true
`

// layeredEntityConfig parses overlay over base over code defaults.
func layeredEntityConfig(t *testing.T, overlay, base string) PerRepoConfigReader {
	t.Helper()
	r, err := ParsePerRepoConfigWriterLayered([]byte(overlay), []byte(base))
	require.NoError(t, err)
	return r.(PerRepoConfigReader)
}

func TestResolveEntityConfig_LegacyTrackerLayers(t *testing.T) {
	t.Run("a provider switch replaces the whole block", func(t *testing.T) {
		base := enabledLegacyJira + "    allowed_targets:\n      projects: [OTHER]\n"
		r := layeredEntityConfig(t, "tracker:\n  github:\n    allowed_targets:\n      repos: [a/b]\n", base)
		ec, err := ResolveEntityConfig(r, nil)
		require.NoError(t, err)
		_, hasJira := ec.Connections[ConnectionKindJira]
		assert.False(t, hasJira, "no grants from the replaced provider remain")
		assert.Empty(t, ec.Sources)
		require.Len(t, ec.Connections, 1)
		assert.Equal(t, []string{"a/b"}, ec.Connections[ConnectionKindGitHub].AllowedTargets.Repos)
		assert.Equal(t, 0, ec.LegacyTrackerLayer)
		_, err = ec.JiraDiscoveryScope()
		require.Error(t, err, "the replaced Jira block leaves no Jira scope")
	})
	t.Run("an inherited block reports its layer", func(t *testing.T) {
		ec, err := ResolveEntityConfig(layeredEntityConfig(t, "kill_switch: false\n", enabledLegacyJira), nil)
		require.NoError(t, err)
		assert.Equal(t, 1, ec.LegacyTrackerLayer)
		assert.Equal(t, EntryTranslated, ec.Sources[ConnectionKindJira].Origin)
	})
	t.Run("a more-specific block replaces jira settings without merging", func(t *testing.T) {
		base := enabledLegacyJira + "    run_label: base-label\n"
		overlay := "tracker:\n  jira:\n    base_url: https://overlay.atlassian.net\n    project: OVR\n"
		ec, err := ResolveEntityConfig(layeredEntityConfig(t, overlay, base), nil)
		require.NoError(t, err)
		conn := ec.Connections[ConnectionKindJira]
		assert.Equal(t, "https://overlay.atlassian.net", conn.BaseURL)
		assert.Empty(t, conn.JiraAgentStartLabel, "the overlay block does not inherit run_label")
		assert.False(t, ec.Sources[ConnectionKindJira].Discovery, "the overlay block does not inherit poll.enabled")
		assert.Equal(t, []string{"OVR"}, ec.Sources[ConnectionKindJira].Projects)
	})
}

func TestResolveEntityConfig_LegacyTrackerMix(t *testing.T) {
	jiraConn := "connections:\n  jira1:\n    kind: jira\n    base_url: https://example.atlassian.net\n"
	source := "entity_sources:\n  work:\n    connection: jira1\n    projects: [A]\n    query: ''\n"
	vault := "connections:\n  vault:\n    kind: vault\n    vault_address: https://vault.example.com\n"
	for name, tc := range map[string]struct {
		overlay, base, want string
	}{
		"entity connection":          {enabledLegacyJira + jiraConn, "", "(connections.jira1)"},
		"reserved provider name":     {"tracker:\n  github: {}\nconnections:\n  github:\n    base_url: https://github.example.com\n", "", "tracker.github cannot be combined with entity-source configuration (connections.github)"},
		"entity source":              {enabledLegacyJira + jiraConn + source, "", "(connections.jira1, entity_sources.work)"},
		"tracker in the base layer":  {jiraConn + source, enabledLegacyJira, "even when they are set in different layers"},
		"entities in the base layer": {enabledLegacyJira, jiraConn + source, "tracker.jira cannot be combined"},
		"vault named like the translated connection": {
			enabledLegacyJira + "connections:\n  jira:\n    kind: vault\n    vault_address: https://vault.example.com\n", "",
			"connections.jira is not an entity connection but uses the name of the connection translated from tracker.jira",
		},
		"vault only": {enabledLegacyJira + vault, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			r := layeredEntityConfig(t, tc.overlay, tc.base)
			ec, err := ResolveEntityConfig(r, nil)
			if tc.want == "" {
				require.NoError(t, err)
				assert.Equal(t, EntryTranslated, ec.Connections[ConnectionKindJira].Origin)
				assert.Equal(t, SecretConnectionKindVault, r.ConfigConnections()["vault"].Kind)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			if strings.Contains(err.Error(), "cannot be combined") {
				assert.Contains(t, err.Error(), "connections of kind vault may stay alongside tracker", "the diagnostic names the remediation")
			}
		})
	}
}

func TestEffectiveYAML_NormalizedTracker(t *testing.T) {
	r := layeredEntityConfig(t, "kill_switch: false\n", enabledLegacyJira+"    api_url: https://gateway.example.com\n    run_label: fullsend-run\n")
	out, err := EffectiveYAML(r)
	require.NoError(t, err)
	assert.Contains(t, string(out), `normalized_tracker:
    from: tracker.jira
    layer: 1
    connections:
        jira:
            kind: jira
            base_url: https://example.atlassian.net
            api_url: https://gateway.example.com
            allowed_targets:
                projects:
                    - PROJ
            jira_agent_start_label: fullsend-run
            origin: translated
    entity_sources:
        jira:
            connection: jira
            projects:
                - PROJ
            query: statusCategory != Done
            discovery: true
            origin: translated
    command_default:
        connection: jira
        project: PROJ
`)

	t.Run("poll limits", func(t *testing.T) {
		out, err := EffectiveYAML(parseEntityConfig(t, enabledLegacyJira+"      max_dispatches_per_cycle: 40\n      backfill_window_hours: 72\n"))
		require.NoError(t, err)
		assert.Contains(t, string(out), `
            poll:
                max_dispatches_per_cycle: 40
                backfill_window_hours: 72
            origin: translated
`)
	})
	t.Run("policy-only github", func(t *testing.T) {
		out, err := EffectiveYAML(parseEntityConfig(t, "tracker:\n  github:\n    allowed_targets:\n      repos: [a/b]\n"))
		require.NoError(t, err)
		assert.Contains(t, string(out), "normalized_tracker:")
		assert.Contains(t, string(out), "from: tracker.github")
		assert.NotContains(t, string(out), "entity_sources:", "a policy-only block creates no source")
	})
	t.Run("mixed configuration shows only raw settings", func(t *testing.T) {
		out, err := EffectiveYAML(parseEntityConfig(t, enabledLegacyJira+"connections:\n  jira1:\n    kind: jira\n    base_url: https://example.atlassian.net\n"))
		require.NoError(t, err)
		assert.Contains(t, string(out), "tracker:")
		assert.NotContains(t, string(out), "normalized_tracker:")
	})
}

func TestEffectiveYAML_ExplicitEntryProvenance(t *testing.T) {
	base := `connections:
  jira:
    kind: jira
    base_url: https://base.atlassian.net
    api_url: https://gateway.example.com
  vault:
    kind: vault
    vault_address: https://vault.example.com
entity_sources:
  inherited:
    connection: jira
    projects: [BASE]
    query: ''
  replaced:
    connection: jira
    projects: [OLD]
    query: ''
`
	overlay := `entity_sources:
  replaced:
    connection: jira
    projects: [NEW]
    query: ''
    discovery: false
  local:
    connection: jira
    projects: [LOCAL]
    query: ''
    discovery: false
`
	out, err := EffectiveYAML(layeredEntityConfig(t, overlay, base))
	require.NoError(t, err)
	assert.Contains(t, string(out), `provenance:
    connections:
        jira: 1
        vault: 1
    entity_sources:
        inherited: 1
        local: 0
        replaced: 0
`)
	assert.Contains(t, string(out), "- NEW", "the more-specific entry replaces the inherited one")
	assert.NotContains(t, string(out), "normalized_tracker:")

	t.Run("legacy tracker reports its layer under normalized_tracker only", func(t *testing.T) {
		out, err := EffectiveYAML(layeredEntityConfig(t, "kill_switch: false\n", enabledLegacyJira))
		require.NoError(t, err)
		assert.NotContains(t, string(out), "provenance:")
		assert.Contains(t, string(out), "layer: 1")
	})
	t.Run("no explicit entries", func(t *testing.T) {
		assert.Nil(t, explicitEntryLayers(parseEntityConfig(t, "kill_switch: false\n")))
		assert.Nil(t, explicitEntryLayers(&perRepoDefaults{}), "code defaults are not a layered configuration")
	})
}

// jiraScopeTestConnections declares two Jira connections for the
// JiraDiscoveryScope selection tests.
const jiraScopeTestConnections = `connections:
  jira1:
    kind: jira
    base_url: https://example.atlassian.net
  jira2:
    kind: jira
    base_url: https://other.atlassian.net
entity_sources:
`

// jiraScopeTestSource returns one entity_sources entry on conn. discovery
// is "true", "false", or "" to omit it.
func jiraScopeTestSource(name, conn, projects, query, discovery string) string {
	s := "  " + name + ":\n    connection: " + conn + "\n    projects: [" + projects + "]\n    query: '" + query + "'\n"
	if discovery != "" {
		s += "    discovery: " + discovery + "\n"
	}
	return s
}

func TestJiraDiscoveryScope_Selection(t *testing.T) {
	const q = "statusCategory != Done"
	scopeFor := func(t *testing.T, body string) (*JiraDiscoveryScope, error) {
		t.Helper()
		ec, err := ResolveEntityConfig(parseEntityConfig(t, jiraScopeTestConnections+body), nil)
		require.NoError(t, err)
		return ec.JiraDiscoveryScope()
	}
	a := jiraScopeTestSource("a", "jira1", "A, B", q, "")
	b := jiraScopeTestSource("b", "jira1", "B, C", q, "true")
	quiet := jiraScopeTestSource("quiet", "jira1", "F", q, "false")

	// The jira-poll driver is an event poller: agent entity bindings never
	// select or exclude a source, whatever the agents bind.
	for name, agents := range map[string]string{
		"no agents":                      "",
		"agents without bindings":        "agents:\n  - name: triage\n  - name: code\n",
		"mixed bound and unbound":        "agents:\n  - name: triage\n    entities:\n      source: [a]\n",
		"bindings on another source":     "agents:\n  - name: triage\n    entities:\n      source: [native]\n",
		"differing agent bindings":       "agents:\n  - name: triage\n    entities:\n      source: [a]\n  - name: code\n    entities:\n      source: [b]\n  - name: review\n    entities:\n      source: []\n",
		"binding only in another slot":   "agents:\n  - name: code\n    entities:\n      related: [a]\n",
		"bound only by a disabled agent": "agents:\n  - name: code\n    enabled: false\n    entities:\n      source: [a]\n",
		"discovery-false source bound":   "agents:\n  - name: triage\n    entities:\n      source: [quiet]\n",
	} {
		t.Run(name, func(t *testing.T) {
			scope, err := scopeFor(t, a+b+quiet+agents)
			require.NoError(t, err)
			assert.True(t, scope.Enabled)
			assert.Equal(t, []string{"a", "b"}, scope.Sources, "discovery omitted (default true) and true are selected; false is not")
			assert.Equal(t, []string{"A", "B", "C"}, scope.Projects, "projects union across sources")
			assert.Equal(t, q, scope.Query)
			assert.Equal(t, "https://example.atlassian.net", scope.Connection.BaseURL)
		})
	}
	t.Run("one unbound source with one project", func(t *testing.T) {
		scope, err := scopeFor(t, jiraScopeTestSource("only", "jira1", "PROJ", q, ""))
		require.NoError(t, err)
		assert.True(t, scope.Enabled)
		assert.Equal(t, []string{"only"}, scope.Sources)
		assert.Equal(t, []string{"PROJ"}, scope.Projects)
	})
	t.Run("one unbound source with several projects", func(t *testing.T) {
		scope, err := scopeFor(t, jiraScopeTestSource("only", "jira1", "P1, P2, P3", q, "true"))
		require.NoError(t, err)
		assert.True(t, scope.Enabled)
		assert.Equal(t, []string{"P1", "P2", "P3"}, scope.Projects)
	})
	t.Run("every source discovery false", func(t *testing.T) {
		scope, err := scopeFor(t, quiet+"agents:\n  - name: triage\n    entities:\n      source: [quiet]\n")
		require.NoError(t, err)
		assert.False(t, scope.Enabled)
		assert.Empty(t, scope.Sources)
	})
	t.Run("different connections are unsupported", func(t *testing.T) {
		_, err := scopeFor(t, a+jiraScopeTestSource("c", "jira2", "D", q, ""))
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrEntityUnsupported)
		assert.Contains(t, err.Error(), "one Jira connection")
		assert.Contains(t, err.Error(), "set discovery: false")
	})
	t.Run("different queries are unsupported", func(t *testing.T) {
		_, err := scopeFor(t, a+jiraScopeTestSource("d", "jira1", "E", "labels = x", ""))
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrEntityUnsupported)
		assert.Contains(t, err.Error(), "one query")
	})
	t.Run("a discovery-false source with another query or connection is ignored", func(t *testing.T) {
		scope, err := scopeFor(t, a+jiraScopeTestSource("d", "jira1", "E", "labels = x", "false")+jiraScopeTestSource("c", "jira2", "D", q, "false"))
		require.NoError(t, err)
		assert.Equal(t, []string{"a"}, scope.Sources)
	})
	t.Run("no jira scope", func(t *testing.T) {
		ec, err := ResolveEntityConfig(parseEntityConfig(t, ""), nil)
		require.NoError(t, err)
		_, err = ec.JiraDiscoveryScope()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "requires tracker.jira in config.yaml or a Jira entity source")
	})
}

func TestResolveEntityConfig_DefaultConnectionWithoutOrigin(t *testing.T) {
	body := "entity_sources:\n  actionable_work:\n    connection: github\n    query: 'is:open'\n" +
		"agents:\n  - name: triage\n    entities:\n      source: [actionable_work]\n"
	r := parseEntityConfig(t, body)
	require.NoError(t, r.(interface{ Validate() error }).Validate(),
		"a provider-default connection needs no connections entry")

	ec, err := ResolveEntityConfig(r, nil)
	require.NoError(t, err)
	src := ec.Sources["actionable_work"]
	assert.True(t, src.NeedsOrigin)
	assert.Equal(t, ConnectionKindGitHub, src.Connection.Kind)
	_, err = ec.AgentBindings("triage", map[string]string{"source": EntityKindWorkItem, "target": EntityKindWorkItem})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no trusted configuration origin")

	ec, err = ResolveEntityConfig(r, githubOrigin)
	require.NoError(t, err)
	assert.Equal(t, "https://github.com", ec.Sources["actionable_work"].Connection.BaseURL)

	// An unknown non-provider connection name is still undeclared.
	_, err = ResolveEntityConfig(parseEntityConfig(t, "entity_sources:\n  x:\n    connection: nope\n    repositories: [a/b]\n    query: ''\n"), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not declared under connections")
}

func TestResolveEntityConfig_ForgeConnectionWithoutBaseURL(t *testing.T) {
	// An ordinary named forge connection needs its own base_url, with or
	// without a configuration origin.
	named := "connections:\n  other:\n    kind: github\n" +
		"entity_sources:\n  s:\n    connection: other\n    repositories: [owner/repo]\n    query: 'is:open'\n"
	for _, origin := range []*ConfigOrigin{nil, githubOrigin} {
		_, err := ResolveEntityConfig(parseEntityConfig(t, named), origin)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "needs an explicit base_url")
	}

	// A provider-default connection with explicit repositories takes its
	// host from the origin, so without one the source is not usable.
	defaults := "entity_sources:\n  s:\n    connection: github\n    repositories: [owner/repo]\n    query: 'is:open'\n" +
		"agents:\n  - name: triage\n    entities:\n      source: [s]\n"
	r := parseEntityConfig(t, defaults)
	ec, err := ResolveEntityConfig(r, nil)
	require.NoError(t, err)
	assert.True(t, ec.Sources["s"].NeedsOrigin)
	_, err = ec.AgentBindings("triage", map[string]string{"source": EntityKindWorkItem, "target": EntityKindWorkItem})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no trusted configuration origin")

	declared := "connections:\n  github:\n    kind: github\n" + defaults
	ec, err = ResolveEntityConfig(parseEntityConfig(t, declared), nil)
	require.NoError(t, err)
	assert.True(t, ec.Sources["s"].NeedsOrigin)
	_, err = ec.AgentBindings("triage", map[string]string{"source": EntityKindWorkItem, "target": EntityKindWorkItem})
	require.Error(t, err)

	ec, err = ResolveEntityConfig(parseEntityConfig(t, declared), githubOrigin)
	require.NoError(t, err)
	assert.Equal(t, "https://github.com", ec.Sources["s"].Connection.BaseURL)
}

// TestJiraDiscoveryScope_LegacyExplicitParity checks that a legacy
// tracker.jira block (normalized in memory) and its explicit canonical
// equivalent, connections.jira plus entity_sources.jira without any agent
// binding, give the same poll scope for each poll setting.
func TestJiraDiscoveryScope_LegacyExplicitParity(t *testing.T) {
	const query = "labels = fullsend ORDER BY updated DESC"
	legacy := func(poll string) string {
		return "tracker:\n  jira:\n    base_url: https://example.atlassian.net\n    api_url: https://gateway.example.com\n    project: PROJ\n" +
			"    poll:\n      query: '" + query + "'\n" + poll
	}
	explicit := func(discovery string) string {
		return "connections:\n  jira:\n    kind: jira\n    base_url: https://example.atlassian.net\n    api_url: https://gateway.example.com\n" +
			"entity_sources:\n  jira:\n    projects: [PROJ]\n    query: '" + query + "'\n" + discovery
	}
	agents := "agents:\n  - name: triage\n    runtime: claude\n  - name: code\n    runtime: claude\n"
	for _, tc := range []struct {
		name, legacy, explicit string
		enabled                bool
	}{
		{name: "enabled", legacy: legacy("      enabled: true\n"), explicit: explicit("    discovery: true\n"), enabled: true},
		{name: "disabled", legacy: legacy("      enabled: false\n"), explicit: explicit("    discovery: false\n")},
		// Legacy poll.enabled defaults to false; discovery defaults to true.
		{name: "legacy omitted is explicit false", legacy: legacy(""), explicit: explicit("    discovery: false\n")},
		{name: "explicit omitted is legacy true", legacy: legacy("      enabled: true\n"), explicit: explicit(""), enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scopes := map[string]*JiraDiscoveryScope{}
			for form, body := range map[string]string{"legacy": tc.legacy + agents, "explicit": tc.explicit + agents} {
				r := parseEntityConfig(t, body)
				require.NoError(t, r.(interface{ Validate() error }).Validate(), form)
				ec, err := ResolveEntityConfig(r, nil)
				require.NoError(t, err, form)
				scope, err := ec.JiraDiscoveryScope()
				require.NoError(t, err, form)
				scopes[form] = scope
				for _, a := range r.AgentEntries() {
					assert.Empty(t, a.Entities, "%s: no agent bindings", form)
				}
			}
			l, e := scopes["legacy"], scopes["explicit"]
			assert.Equal(t, tc.enabled, l.Enabled)
			assert.Equal(t, tc.enabled, e.Enabled)
			if tc.enabled {
				assert.Equal(t, []string{"jira"}, e.Sources)
				assert.Equal(t, l.Sources, e.Sources)
				assert.Equal(t, l.Projects, e.Projects)
				assert.Equal(t, l.Query, e.Query)
				assert.Equal(t, l.Connection.Name, e.Connection.Name)
				assert.Equal(t, l.Connection.BaseURL, e.Connection.BaseURL)
				assert.Equal(t, l.Connection.EffectiveAPIURL(), e.Connection.EffectiveAPIURL())
			}
		})
	}
}

func TestEntitySources_LayerPrecedence(t *testing.T) {
	dir := t.TempDir()
	base := `version: "1"
connections:
  jira1:
    kind: jira
    base_url: https://base.atlassian.net
entity_sources:
  work:
    connection: jira1
    projects: [BASE]
    query: 'labels = base'
  keep:
    connection: jira1
    projects: [KEEP]
    query: ''
agents:
  - name: code
    entities:
      source: [work]
      related: [keep]
`
	overlay := `connections:
  jira1:
    kind: jira
    base_url: https://overlay.atlassian.net
entity_sources:
  work:
    connection: jira1
    projects: [OVR1, OVR2]
    query: ''
agents:
  - name: code
    entities:
      source: [work, keep]
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, BaseConfigFile), []byte(base), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, OverlayConfigFile), []byte(overlay), 0o600))
	cfg, err := LoadConfig(dir, LoadOpts{})
	require.NoError(t, err)
	pr := cfg.(PerRepoConfigReader)
	require.NoError(t, pr.(interface{ Validate() error }).Validate())

	sources := pr.ConfigEntitySources()
	assert.Equal(t, []string{"OVR1", "OVR2"}, sources["work"].Projects, "a more-specific layer replaces the whole entry")
	assert.Nil(t, sources["work"].Discovery, "entries do not deep-merge")
	assert.Equal(t, []string{"KEEP"}, sources["keep"].Projects, "omitted entries inherit")

	entry, ok := AgentSettingsFor(pr.AgentEntries(), "code")
	require.True(t, ok)
	assert.Equal(t, []string{"work", "keep"}, entry.Entities["source"], "an explicit list replaces the slot")
	assert.Equal(t, []string{"keep"}, entry.Entities["related"], "omitted slots inherit")

	ec, err := ResolveEntityConfig(pr, githubOrigin)
	require.NoError(t, err)
	assert.Equal(t, "https://overlay.atlassian.net", ec.Sources["work"].Connection.BaseURL)
}

func TestManagedLayers_EntitySources(t *testing.T) {
	parent := &perRepoConfig{
		EntitySources: map[string]EntitySource{"a": {Connection: "c", Projects: []string{"A"}}},
		Connections:   map[string]SecretConnection{"c": {Kind: "jira", BaseURL: "https://example.atlassian.net", AllowedTargets: &ConnectionAllowedTargets{Projects: []string{"A"}}}},
		Agents:        []AgentEntry{{Name: "code", Entities: EntityBindings{"source": {"a"}}}},
	}
	child := &perRepoConfig{EntitySources: map[string]EntitySource{"b": {Connection: "c", Projects: []string{"B"}}}}
	out := clonePerRepo(parent)
	applyManagedLayer(out, child)
	assert.Len(t, out.EntitySources, 2)
	out.Connections["c"].AllowedTargets.Projects[0] = "MUTATED"
	out.Agents[0].Entities["source"][0] = "mutated"
	assert.Equal(t, "A", parent.Connections["c"].AllowedTargets.Projects[0], "connections are deep-cloned")
	assert.Equal(t, "a", parent.Agents[0].Entities["source"][0], "bindings are deep-cloned")
}

func TestResolveEntityKinds(t *testing.T) {
	got, err := ResolveEntityKinds(nil)
	require.NoError(t, err)
	assert.Nil(t, got, "a legacy harness stays on its compatibility path")

	got, err = ResolveEntityKinds(map[string]string{"source": EntityKindChangeProposal})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"source": EntityKindChangeProposal, "target": EntityKindChangeProposal}, got)

	got, err = ResolveEntityKinds(map[string]string{"target": EntityKindChangeProposal})
	require.NoError(t, err)
	assert.Equal(t, EntityKindWorkItem, got["source"])

	_, err = ResolveEntityKinds(map[string]string{"related": "issue"})
	require.ErrorContains(t, err, "must be one of")
	_, err = ResolveEntityKinds(map[string]string{"Bad-Slot": EntityKindWorkItem})
	require.ErrorContains(t, err, "invalid slot name")
}

func TestValidateEntityFilters(t *testing.T) {
	kinds := map[string]string{"source": EntityKindWorkItem, "target": EntityKindChangeProposal}
	require.NoError(t, ValidateEntityFilters(map[string]map[string]string{
		"source": {"github": `is:open label:"needs-code" no:assignee`, "gitlab": "open", "jira": "statusCategory != Done"},
		"target": {"github": "is:open draft:false base:main -label:blocked"},
	}, kinds))
	for name, tc := range map[string]struct {
		filters     map[string]map[string]string
		wantErr     string
		unsupported bool
	}{
		"unknown slot":       {filters: map[string]map[string]string{"other": {"github": ""}}, wantErr: "unknown slot"},
		"unknown provider":   {filters: map[string]map[string]string{"source": {"forgejo": ""}}, wantErr: "unknown provider"},
		"jira change target": {filters: map[string]map[string]string{"target": {"jira": ""}}, wantErr: "does not support", unsupported: true},
		"bad github":         {filters: map[string]map[string]string{"source": {"github": "open"}}, wantErr: "bare text"},
		"bad gitlab":         {filters: map[string]map[string]string{"source": {"gitlab": "is:open"}}, wantErr: "use open, closed, or all"},
	} {
		t.Run(name, func(t *testing.T) {
			err := ValidateEntityFilters(tc.filters, kinds)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Equal(t, tc.unsupported, errors.Is(err, ErrEntityUnsupported))
		})
	}
}

func TestValidateGitHubQuery(t *testing.T) {
	for _, q := range []string{
		"",
		"is:open -label:blocked",
		"is:open (label:bug OR label:enhancement) -label:blocked",
		`label:"needs code" AND no:milestone`,
		"label:bug,enhancement author:octocat assignee:hubot milestone:v1",
		"created:>=2024-01-01 updated:2024-01-01..2024-02-01 closed:<2024-03-01T10:00:00Z",
		"type:Bug state:closed",
		`label:"team@example.com" milestone:"release@v2"`,
		`label:"@backend" milestone:"@release" label:@triage`,
		`created:"2024-01-01" updated:">=2024-01-01" closed:"2024-01-01 10:00:00"`,
	} {
		assert.NoError(t, ValidateGitHubQuery(q, EntityKindWorkItem), q)
	}
	for _, q := range []string{"is:pr is:merged draft:true base:main head:feature merged:*..2024-01-01"} {
		assert.NoError(t, ValidateGitHubQuery(q, EntityKindChangeProposal), q)
		assert.NoError(t, ValidateGitHubQuery(q, ""), q)
	}
	for q, want := range map[string]string{
		"open":                   "bare text",
		"is:open NOT label:bug":  "NOT is not supported",
		"repo:a/b":               "set the source's repositories",
		"sort:updated":           "adapter-owned",
		"in:title foo":           "not supported",
		"assignee:@me":           "viewer-relative",
		`author:"@me"`:           "viewer-relative",
		"created:>=@today":       "viewer-relative",
		"created:>2024-01-01x":   "absolute date",
		"-no:label":              "-no: is not supported",
		"no:reviewer":            "no:reviewer is not supported",
		"is:draft":               "is:draft is not supported",
		"state:merged":           "state:merged is not supported",
		"state:issue":            "state:issue is not supported",
		"state:pr":               "state:pr is not supported",
		`created:"@today"`:       "viewer-relative",
		`created:">2024-01-01x"`: "absolute date",
		"draft:maybe":            "true or false",
		"(is:open":               "incomplete",
		"is:open)":               "unbalanced",
		"()":                     "empty parentheses",
		"is:open AND":            "incomplete",
		"OR is:open":             "must join",
		`label:"open`:            "unterminated",
		"label:":                 "needs a value",
		"draft:true":             "applies to change_proposal",
		"is:issue":               "applies to work_item",
	} {
		kind := EntityKindWorkItem
		if q == "is:issue" {
			kind = EntityKindChangeProposal
		}
		err := ValidateGitHubQuery(q, kind)
		if assert.Error(t, err, q) {
			assert.Contains(t, err.Error(), want, q)
		}
	}
}

func TestResolveEntityConfig_RepositoryPathPerProvider(t *testing.T) {
	gitlab := "connections:\n  gl:\n    kind: gitlab\n    base_url: https://gitlab.example.com\n" +
		"entity_sources:\n  s:\n    connection: gl\n    repositories: [group/sub/project]\n    query: open\n"
	_, err := ResolveEntityConfig(parseEntityConfig(t, gitlab), nil)
	assert.NoError(t, err, "GitLab accepts nested group/project paths")

	github := "connections:\n  gh:\n    kind: github\n    base_url: https://github.example.com\n" +
		"entity_sources:\n  s:\n    connection: gh\n    repositories: [owner/repo]\n    query: ''\n"
	_, err = ResolveEntityConfig(parseEntityConfig(t, github), nil)
	assert.NoError(t, err)
}

func TestEffectiveYAML_EntitySources(t *testing.T) {
	r := parseEntityConfig(t, contractExample)
	out, err := EffectiveYAML(r)
	require.NoError(t, err)
	assert.Contains(t, string(out), "entity_sources:")
	assert.Contains(t, string(out), "jira_related:")
}

func TestDeclaresEntityConfig(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{name: "empty", body: "version: \"1\"\n"},
		{name: "legacy tracker", body: "tracker:\n  github: {}\n"},
		{name: "vault connection", body: "connections:\n  vault1:\n    kind: vault\n    vault_address: https://vault.example.com\n"},
		{name: "reserved provider name without kind", body: "connections:\n  github: {}\n", want: true},
		{name: "jira connection", body: "connections:\n  j:\n    kind: jira\n    base_url: https://example.atlassian.net\n", want: true},
		{name: "entity source", body: "entity_sources:\n  github:\n    query: ''\n", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, DeclaresEntityConfig(parseEntityConfig(t, tc.body)))
		})
	}
}

// poll.shared_jira and poll.repository_url_field (ADR 0186) are accepted in
// both config shapes, carried from tracker.jira to the connection, and
// validated alike: shared_jira needs a backfill window of at least a day,
// and repository_url_field is a custom field ID, which may stay set with
// shared_jira off so a rollback is one edit.
func TestJiraSharedPoll(t *testing.T) {
	const conn = "connections:\n  jira:\n    kind: jira\n    base_url: https://example.atlassian.net\n    poll:\n"
	const legacy = "tracker:\n  jira:\n    base_url: https://example.atlassian.net\n    project: PROJ\n    poll:\n      enabled: true\n"
	t.Run("set in either shape", func(t *testing.T) {
		for _, base := range []string{conn, legacy} {
			ec, err := ResolveEntityConfig(parseEntityConfig(t, base+"      shared_jira: true\n      repository_url_field: customfield_10100\n"), nil)
			require.NoError(t, err, base)
			shared, field := ec.Connections[ConnectionKindJira].JiraSharedPoll()
			assert.True(t, shared, base)
			assert.Equal(t, "customfield_10100", field, base)
		}
	})
	t.Run("off by default", func(t *testing.T) {
		ec, err := ResolveEntityConfig(parseEntityConfig(t, "connections:\n  jira:\n    kind: jira\n    base_url: https://example.atlassian.net\n"), nil)
		require.NoError(t, err)
		shared, field := ec.Connections[ConnectionKindJira].JiraSharedPoll()
		assert.False(t, shared)
		assert.Empty(t, field)
		ec, err = ResolveEntityConfig(parseEntityConfig(t, conn+"      backfill_window_hours: 48\n"), nil)
		require.NoError(t, err)
		shared, _ = ec.Connections[ConnectionKindJira].JiraSharedPoll()
		assert.False(t, shared)
	})
	for _, tc := range []struct {
		name, poll, want string
	}{
		{name: "window too short", poll: "      shared_jira: true\n      backfill_window_hours: 23\n",
			want: `poll.shared_jira needs backfill_window_hours of at least 24 (got 23): a shared step not done within one backfill window stops for a person; see "Shared Jira projects" in the Jira integration guide`},
		{name: "field that is not a custom field ID", poll: "      shared_jira: true\n      repository_url_field: Repository URL\n",
			want: `poll.repository_url_field must be a Jira custom field ID such as customfield_10100 (got "Repository URL")`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParsePerRepoConfigWriter([]byte(conn + tc.poll))
			require.NoError(t, err)
			require.ErrorContains(t, cfg.Validate(), "connections.jira: "+tc.want)
			_, err = ResolveEntityConfig(cfg, nil)
			require.ErrorContains(t, err, tc.want)

			cfg, err = ParsePerRepoConfigWriter([]byte("version: \"1\"\n" + legacy + tc.poll))
			require.NoError(t, err)
			require.ErrorContains(t, cfg.Validate(), "tracker.jira: "+tc.want)
		})
	}
	t.Run("the field may stay set with shared_jira off", func(t *testing.T) {
		for _, base := range []string{conn, legacy} {
			cfg, err := ParsePerRepoConfigWriter([]byte(base + "      repository_url_field: customfield_10100\n"))
			if base == legacy {
				cfg, err = ParsePerRepoConfigWriter([]byte("version: \"1\"\n" + base + "      repository_url_field: customfield_10100\n"))
			}
			require.NoError(t, err)
			require.NoError(t, cfg.Validate(), base)
			ec, err := ResolveEntityConfig(cfg, nil)
			require.NoError(t, err, base)
			shared, field := ec.Connections[ConnectionKindJira].JiraSharedPoll()
			assert.False(t, shared, base)
			assert.Equal(t, "customfield_10100", field, base)
		}
	})
	t.Run("a day is enough", func(t *testing.T) {
		cfg, err := ParsePerRepoConfigWriter([]byte(conn + "      shared_jira: true\n      backfill_window_hours: 24\n"))
		require.NoError(t, err)
		require.NoError(t, cfg.Validate())
	})
	t.Run("effective YAML shows the translated settings", func(t *testing.T) {
		out, err := EffectiveYAML(parseEntityConfig(t, legacy+"      shared_jira: true\n"))
		require.NoError(t, err)
		assert.Contains(t, string(out), "shared_jira: true")
	})
}
