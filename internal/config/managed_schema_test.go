package config

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestManagedConfigSchemaDeclarationMatchesVersion(t *testing.T) {
	data, err := os.ReadFile("managed-config-schema")
	require.NoError(t, err)
	v, err := ParseManagedConfigSchemaDeclaration(data)
	require.NoError(t, err)
	assert.Equal(t, ManagedConfigSchemaVersion, v)
}

func TestParseManagedConfigSchemaDeclaration(t *testing.T) {
	v, err := ParseManagedConfigSchemaDeclaration([]byte("# comment\n\n 3 \n"))
	require.NoError(t, err)
	assert.Equal(t, 3, v)

	for _, bad := range []string{"", "# only\n", "1\n2\n", "two\n", "0\n", "-1\n"} {
		_, err := ParseManagedConfigSchemaDeclaration([]byte(bad))
		assert.Error(t, err, "%q", bad)
	}
}

func TestRenderManagedConfigSchemaCurrentUnchanged(t *testing.T) {
	in := []byte("tracker:\n    github:\n        allowed_targets:\n            orgs: [a]\n")
	out, err := RenderManagedConfigSchema(in, ManagedConfigSchemaVersion)
	require.NoError(t, err)
	assert.Equal(t, in, out)
}

// A schema before the harness: block fails on an entry that carries one.
func TestRenderManagedConfigSchemaHarnessBlock(t *testing.T) {
	block := []byte("agents:\n  - name: review\n    harness:\n      timeout_minutes: 30\n")
	plain := []byte("agents:\n  - name: review\n    model: opus\n    harness: {}\n")
	for _, v := range []int{ManagedConfigSchemaTrackerMapping, ManagedConfigSchemaLegacy} {
		_, err := RenderManagedConfigSchema(block, v)
		require.ErrorContains(t, err, `agents entry "review": a harness: block cannot be expressed`)
		out, err := RenderManagedConfigSchema(plain, v)
		require.NoError(t, err)
		assert.Equal(t, plain, out, "an empty block sets nothing")
	}
}

func TestRenderManagedConfigSchemaUnknownVersion(t *testing.T) {
	_, err := RenderManagedConfigSchema([]byte("runtime: claude\n"), ManagedConfigSchemaVersion+1)
	require.ErrorContains(t, err, "unknown managed configuration schema version")
}

func TestRenderManagedConfigSchemaLegacy(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "no tracker",
			in:   "runtime: claude\n",
			want: "runtime: claude\n",
		},
		{
			name: "blank",
			in:   "",
			want: "",
		},
		{
			name: "github targets",
			in:   "runtime: claude\ntracker:\n    github:\n        allowed_targets:\n            orgs: [a]\n            repos: [b/c]\nkill_switch: false\n",
			want: "runtime: claude\ntracker: github\ncreate_issues:\n    allow_targets:\n        orgs: [a]\n        repos: [b/c]\nkill_switch: false\n",
		},
		{
			name: "github without targets",
			in:   "tracker:\n    github:\n        allowed_targets: {}\n",
			want: "tracker: github\ncreate_issues:\n    allow_targets: {}\n",
		},
		{
			name: "gitlab repos",
			in:   "tracker:\n    gitlab:\n        allowed_targets:\n            repos: [g/p]\n",
			want: "tracker: gitlab\ncreate_issues:\n    allow_targets:\n        repos: [g/p]\n",
		},
		{
			name: "jira without settings",
			in:   "tracker:\n    jira:\n        allowed_targets: {}\n",
			want: "tracker: jira\ncreate_issues:\n    allow_targets: {}\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := RenderManagedConfigSchema([]byte(tt.in), ManagedConfigSchemaLegacy)
			require.NoError(t, err)
			assert.Equal(t, tt.want, normalizeFlow(string(out)))
		})
	}
}

// normalizeFlow rewrites block sequences of scalars to flow form so the
// expectations above stay readable regardless of the encoder's style.
func normalizeFlow(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if strings.HasSuffix(line, ":") && i+1 < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i+1]), "- ") {
			var items []string
			for i+1 < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i+1]), "- ") {
				items = append(items, strings.TrimPrefix(strings.TrimSpace(lines[i+1]), "- "))
				i++
			}
			line += " [" + strings.Join(items, ", ") + "]"
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func TestRenderManagedConfigSchemaLegacyRoundTrip(t *testing.T) {
	in := []byte("tracker:\n    github:\n        allowed_targets:\n            orgs: [a]\n            repos: [b/c]\n")
	legacy, err := RenderManagedConfigSchema(in, ManagedConfigSchemaLegacy)
	require.NoError(t, err)
	migrated, changed, err := MigrateLegacyTrackingYAML(legacy, TrackingProviderGitLab)
	require.NoError(t, err)
	require.True(t, changed)
	want, err := ParsePerRepoConfigWriter(in)
	require.NoError(t, err)
	got, err := ParsePerRepoConfigWriter(migrated)
	require.NoError(t, err)
	assert.Equal(t, want.IssueTracking(), got.IssueTracking())
}

// TestRenderManagedConfigSchemaLegacyEmptyTargetsResetInherited checks that
// an empty tracker mapping rendered for the legacy schema clears the
// create_issues targets a legacy base layer grants, rather than inheriting
// them.
func TestRenderManagedConfigSchemaLegacyEmptyTargetsResetInherited(t *testing.T) {
	var baseDoc yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte("tracker: github\ncreate_issues:\n  allow_targets:\n    orgs: [a]\n    repos: [b/c]\n"), &baseDoc))
	base, kind, err := ReadLegacyTracking(baseDoc.Content[0], LegacyTracking{})
	require.NoError(t, err)
	require.Equal(t, TrackingLayerLegacy, kind)

	overlay, err := RenderManagedConfigSchema([]byte("tracker:\n    github:\n        allowed_targets: {}\n"), ManagedConfigSchemaLegacy)
	require.NoError(t, err)
	var overlayDoc yaml.Node
	require.NoError(t, yaml.Unmarshal(overlay, &overlayDoc))
	effective, _, err := ReadLegacyTracking(overlayDoc.Content[0], base)
	require.NoError(t, err)
	got, err := effective.Resolve(TrackingProviderGitHub)
	require.NoError(t, err)
	assert.Empty(t, got.GitHub.AllowedTargets.Orgs)
	assert.Empty(t, got.GitHub.AllowedTargets.Repos)
}

func TestRenderManagedConfigSchemaLegacyUnsupported(t *testing.T) {
	for name, in := range map[string]string{
		"gitlab groups": "tracker:\n    gitlab:\n        allowed_targets:\n            groups: [g]\n",
		"jira settings": "tracker:\n    jira:\n        base_url: https://example.atlassian.net\n        project: P\n        allowed_targets: {}\n",
		"no provider":   "tracker: {}\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := RenderManagedConfigSchema([]byte(in), ManagedConfigSchemaLegacy)
			require.Error(t, err)
			if name == "jira settings" {
				assert.ErrorContains(t, err, "tracker.jira cannot be expressed")
			}
		})
	}
	_, err := RenderManagedConfigSchema([]byte("- a\n"), ManagedConfigSchemaLegacy)
	require.ErrorContains(t, err, "YAML mapping")
	_, err = RenderManagedConfigSchema([]byte("a: [\n"), ManagedConfigSchemaLegacy)
	require.ErrorContains(t, err, "parsing configuration")
}

func TestManagedConfigSchemaDependent(t *testing.T) {
	assert.True(t, ManagedConfigSchemaDependent([]byte("tracker:\n  github: {}\n")))
	assert.True(t, ManagedConfigSchemaDependent([]byte("tracker: github\n")))
	assert.True(t, ManagedConfigSchemaDependent([]byte("create_issues:\n  allow_targets: {}\n")))
	assert.True(t, ManagedConfigSchemaDependent([]byte("agents:\n  - name: review\n    harness: { timeout_minutes: 30 }\n")))
	assert.False(t, ManagedConfigSchemaDependent([]byte("agents:\n  - name: review\n    model: opus\n    harness: {}\n")))
	assert.False(t, ManagedConfigSchemaDependent([]byte("runtime: claude\n")))
	assert.False(t, ManagedConfigSchemaDependent(nil))
	assert.False(t, ManagedConfigSchemaDependent([]byte("a: [\n")))
}

func TestCheckManagedConfigSchemaCompat(t *testing.T) {
	mapping := []byte("# header\ntracker:\n    github:\n        allowed_targets: {}\n")
	legacy := []byte("tracker: github\ncreate_issues:\n    allow_targets:\n        orgs: [a]\n")
	neutral := []byte("runtime: claude\n")

	require.Error(t, CheckManagedConfigSchemaCompat(mapping, ManagedConfigSchemaLegacy))
	require.NoError(t, CheckManagedConfigSchemaCompat(mapping, ManagedConfigSchemaVersion))
	require.NoError(t, CheckManagedConfigSchemaCompat(legacy, ManagedConfigSchemaLegacy))
	require.Error(t, CheckManagedConfigSchemaCompat(legacy, ManagedConfigSchemaVersion))
	require.NoError(t, CheckManagedConfigSchemaCompat(neutral, ManagedConfigSchemaLegacy))
	require.NoError(t, CheckManagedConfigSchemaCompat(neutral, ManagedConfigSchemaVersion))
	require.NoError(t, CheckManagedConfigSchemaCompat([]byte("a: [\n"), ManagedConfigSchemaLegacy))

	require.NoError(t, CheckManagedConfigSchemaCompat(mapping, ManagedConfigSchemaTrackerMapping))
	require.Error(t, CheckManagedConfigSchemaCompat(legacy, ManagedConfigSchemaTrackerMapping))
	block := []byte("agents:\n  - name: review\n    harness: { timeout_minutes: 30 }\n")
	require.NoError(t, CheckManagedConfigSchemaCompat(block, ManagedConfigSchemaVersion))
	require.ErrorContains(t, CheckManagedConfigSchemaCompat(block, ManagedConfigSchemaTrackerMapping), `harness: block on the agents entry "review"`)
	require.Error(t, CheckManagedConfigSchemaCompat(block, ManagedConfigSchemaLegacy))
}

// A schema before entity-source configuration fails on any entity key and
// still renders a harness: block for the agent-harness schema.
func TestRenderManagedConfigSchemaEntitySources(t *testing.T) {
	for in, key := range map[string]string{
		"entity_sources:\n  s:\n    connection: j\n    projects: [A]\n    query: ''\n":      "entity_sources",
		"connections:\n  j:\n    kind: jira\n    base_url: https://example.atlassian.net\n": "connections.j",
		"connections:\n  github:\n    base_url: https://github.example.com\n":               "connections.github",
		"agents:\n  - name: code\n    entities:\n      source: [native]\n":                  `agents entry "code" entities`,
	} {
		for _, v := range []int{ManagedConfigSchemaAgentHarness, ManagedConfigSchemaTrackerMapping, ManagedConfigSchemaLegacy} {
			_, err := RenderManagedConfigSchema([]byte(in), v)
			require.ErrorContains(t, err, key+" cannot be expressed", "schema %d", v)
			require.ErrorContains(t, CheckManagedConfigSchemaCompat([]byte(in), v), key, "schema %d", v)
		}
		out, err := RenderManagedConfigSchema([]byte(in), ManagedConfigSchemaVersion)
		require.NoError(t, err)
		assert.Equal(t, in, string(out))
		require.NoError(t, CheckManagedConfigSchemaCompat([]byte(in), ManagedConfigSchemaVersion))
		assert.True(t, ManagedConfigSchemaDependent([]byte(in)))
	}
	vault := []byte("connections:\n  v:\n    kind: vault\n    vault_address: https://vault.example.com\n")
	out, err := RenderManagedConfigSchema(vault, ManagedConfigSchemaAgentHarness)
	require.NoError(t, err)
	assert.Equal(t, vault, out, "a secret-service connection is readable by older schemas")
	block := []byte("agents:\n  - name: review\n    harness: { timeout_minutes: 30 }\n")
	out, err = RenderManagedConfigSchema(block, ManagedConfigSchemaAgentHarness)
	require.NoError(t, err)
	assert.Equal(t, block, out)
	require.NoError(t, CheckManagedConfigSchemaCompat(block, ManagedConfigSchemaAgentHarness))
}

// A schema before trigger modes fails on an explicit trigger mode, as
// the harness (v3) and entities (v4) guards do for their own settings.
func TestRenderManagedConfigSchemaTriggerModes(t *testing.T) {
	block := []byte("agents:\n  - name: review\n    trigger_modes:\n      bot: false\n")
	for _, v := range []int{ManagedConfigSchemaEntities, ManagedConfigSchemaAgentHarness, ManagedConfigSchemaTrackerMapping, ManagedConfigSchemaLegacy} {
		_, err := RenderManagedConfigSchema(block, v)
		require.ErrorContains(t, err, `agents entry "review": a trigger_modes: block cannot be expressed`, "schema %d", v)
		require.ErrorContains(t, CheckManagedConfigSchemaCompat(block, v), `trigger_modes: block on the agents entry "review"`, "schema %d", v)
	}
	out, err := RenderManagedConfigSchema(block, ManagedConfigSchemaVersion)
	require.NoError(t, err)
	assert.Equal(t, block, out)
	require.NoError(t, CheckManagedConfigSchemaCompat(block, ManagedConfigSchemaVersion))
	assert.True(t, ManagedConfigSchemaDependent(block))

	// Shorthand entries, aliases and inherited switches must not hide an
	// explicit setting. Invalid blocks must not pass as inherited defaults.
	for _, in := range []string{
		"agents:\n  - harness/triage.yaml\n  - source: harness/review.yaml\n    trigger_modes: {bot: false}\n",
		"modes: &modes {manual: false}\nagents:\n  - name: review\n    trigger_modes: *modes\n",
		"agents:\n  - name: review\n    trigger_modes: {human: null, bot: true}\n",
		"agents:\n  - name: review\n    trigger_modes: {bot: null, manual: false}\n",
		"agents:\n  - name: review\n    trigger_modes: {bots: null}\n",
		"agents:\n  - name: review\n    trigger_modes: {bot: null, bot: null}\n",
		"agents:\n  - name: review\n    trigger_modes: {bot: 'null'}\n",
		"agents:\n  - name: review\n    trigger_modes: {<<: {bot: null}}\n",
		"agents:\n  - name: review\n    trigger_modes: false\n",
		"agents:\n  - name: triage\n    trigger_modes: {bot: null}\n  - name: review\n    trigger_modes: {human: false}\n",
	} {
		data := []byte(in)
		assert.True(t, ManagedConfigSchemaDependent(data), in)
		require.ErrorContains(t, CheckManagedConfigSchemaCompat(data, ManagedConfigSchemaEntities), `trigger_modes: block on the agents entry "review"`, in)
		_, err := RenderManagedConfigSchema(data, ManagedConfigSchemaEntities)
		require.ErrorContains(t, err, `agents entry "review": a trigger_modes: block cannot be expressed`, in)
	}

	// Empty, inherited and absent modes all have the same effect on older CLIs.
	for _, in := range []string{
		"agents:\n  - name: review\n    trigger_modes: {}\n",
		"agents:\n  - name: review\n    trigger_modes:\n",
		"agents:\n  - name: review\n    model: sonnet\n    trigger_modes: {human: null}\n",
		"agents:\n  - name: review\n    trigger_modes: {manual: ~, human: null, bot: }\n",
		"modes: &modes {manual: null}\nagents:\n  - name: review\n    trigger_modes: *modes\n",
		"inherit: &inherit null\nagents:\n  - name: review\n    trigger_modes: {bot: *inherit}\n",
		"agents:\n  - name: review\n    model: opus\n",
	} {
		out, err := RenderManagedConfigSchema([]byte(in), ManagedConfigSchemaEntities)
		require.NoError(t, err, in)
		assert.Equal(t, in, string(out))
		require.NoError(t, CheckManagedConfigSchemaCompat([]byte(in), ManagedConfigSchemaEntities), in)
		assert.False(t, ManagedConfigSchemaDependent([]byte(in)), in)
	}

	// Entity-source configuration stays readable by the entities schema.
	entities := []byte("agents:\n  - name: code\n    entities:\n      source: [native]\n")
	out, err = RenderManagedConfigSchema(entities, ManagedConfigSchemaEntities)
	require.NoError(t, err)
	assert.Equal(t, entities, out)
	require.NoError(t, CheckManagedConfigSchemaCompat(entities, ManagedConfigSchemaEntities))
	_, err = RenderManagedConfigSchema(entities, ManagedConfigSchemaAgentHarness)
	require.Error(t, err)
}
