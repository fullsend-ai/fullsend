package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// --- PerRepoConfig getter tests ---

func TestPerRepoConfig_AgentEntries(t *testing.T) {
	agents := []AgentEntry{{Source: "harness/triage.yaml"}}
	cfg := &perRepoConfig{Agents: agents}
	assert.Equal(t, agents, cfg.AgentEntries())
}

func TestPerRepoConfig_AgentEntries_RefSurvivesLayeredMerge(t *testing.T) {
	// Parent defines an agent without a Ref (pre-existing entry).
	parent := &perRepoConfig{
		Agents: []AgentEntry{{
			Source: "https://raw.githubusercontent.com/org/repo/abc123/harness/triage.yaml#sha256=aaa",
			Name:   "triage",
		}},
	}
	// Overlay re-declares the same agent with a Ref from adoption.
	overlay := &perRepoConfig{
		parent: parent,
		Agents: []AgentEntry{{
			Name: "triage",
			Ref:  "release-1.0",
		}},
	}
	merged := overlay.AgentEntries()
	require.Len(t, merged, 1)
	assert.Equal(t, "release-1.0", merged[0].Ref, "Ref from overlay must survive layered merge")
	// Source should still come from parent since overlay didn't set it.
	assert.Contains(t, merged[0].Source, "raw.githubusercontent.com")
}

func TestPerRepoConfig_AgentEntries_TriggerLayeredMerge(t *testing.T) {
	const parentTrigger = `event.transition.kind == "opened"`
	const overlayTrigger = `event.transition.kind == "comment_added"`
	parent := &perRepoConfig{
		Agents: []AgentEntry{{Name: "review", Trigger: parentTrigger}},
	}

	inherit := &perRepoConfig{parent: parent, Agents: []AgentEntry{{Name: "review", Model: "sonnet"}}}
	merged := inherit.AgentEntries()
	require.Len(t, merged, 1)
	assert.Equal(t, parentTrigger, merged[0].Trigger, "an omitted trigger inherits the parent's")
	assert.Equal(t, "sonnet", merged[0].Model)

	override := &perRepoConfig{parent: parent, Agents: []AgentEntry{
		{Name: "review", Trigger: `event.transition.kind == "synchronized"`},
		{Name: "review", Trigger: overlayTrigger},
	}}
	merged = override.AgentEntries()
	require.Len(t, merged, 1)
	assert.Equal(t, overlayTrigger, merged[0].Trigger, "the last overlay trigger wins")
	assert.Equal(t, parentTrigger, parent.Agents[0].Trigger, "the merge must not write to the parent layer")

	blank := &perRepoConfig{parent: parent, Agents: []AgentEntry{{Name: "review", Trigger: "  \n"}}}
	merged = blank.AgentEntries()
	require.Len(t, merged, 1)
	assert.Equal(t, parentTrigger, merged[0].Trigger, "a blank trigger inherits the parent's")
}

func TestPerRepoConfig_AgentEntries_TriggerModesLayeredMerge(t *testing.T) {
	parentBot := false
	parent := &perRepoConfig{
		Agents: []AgentEntry{{Name: "code", TriggerModes: TriggerModes{Bot: &parentBot}}},
	}

	inherit := &perRepoConfig{parent: parent, Agents: []AgentEntry{{Name: "code", Model: "sonnet"}}}
	merged := inherit.AgentEntries()
	require.Len(t, merged, 1)
	require.NotNil(t, merged[0].TriggerModes.Bot)
	assert.False(t, *merged[0].TriggerModes.Bot, "an omitted mode inherits the parent's")
	assert.Nil(t, merged[0].TriggerModes.Human)
	assert.True(t, merged[0].HasSettings())

	overlayManual := false
	overlayHuman := false
	overlayBot := true
	override := &perRepoConfig{parent: parent, Agents: []AgentEntry{{
		Name:         "code",
		TriggerModes: TriggerModes{Manual: &overlayManual, Human: &overlayHuman, Bot: &overlayBot},
	}}}
	merged = override.AgentEntries()
	require.Len(t, merged, 1)
	require.NotNil(t, merged[0].TriggerModes.Manual)
	require.NotNil(t, merged[0].TriggerModes.Human)
	require.NotNil(t, merged[0].TriggerModes.Bot)
	assert.False(t, *merged[0].TriggerModes.Manual)
	assert.False(t, *merged[0].TriggerModes.Human, "an overlay mode replaces that field only")
	assert.True(t, *merged[0].TriggerModes.Bot)

	// Mutating the merged value must reach neither the parent layer nor the
	// overlay layer.
	*merged[0].TriggerModes.Bot = false
	*merged[0].TriggerModes.Manual = true
	assert.False(t, parentBot, "the merge must not write to the parent layer")
	assert.True(t, overlayBot, "the merge must not write to the overlay layer")
	assert.False(t, overlayManual, "the merge must not write to the overlay layer")
}

func TestPerRepoConfig_AgentEntries_TriggerModesNoAliasing(t *testing.T) {
	newParent := func() (*perRepoConfig, *bool) {
		bot := false
		return &perRepoConfig{Agents: []AgentEntry{{Name: "code", TriggerModes: TriggerModes{Bot: &bot}}}}, &bot
	}

	t.Run("inherited unchanged from parent", func(t *testing.T) {
		parent, bot := newParent()
		child := &perRepoConfig{parent: parent, Agents: []AgentEntry{{Name: "review", Model: "sonnet"}}}
		merged := child.AgentEntries()
		var code *AgentEntry
		for i := range merged {
			if merged[i].Name == "code" {
				code = &merged[i]
			}
		}
		require.NotNil(t, code)
		require.NotNil(t, code.TriggerModes.Bot)
		*code.TriggerModes.Bot = true
		assert.False(t, *bot, "an entry inherited without an overlay must not alias the parent")
	})

	t.Run("overlay-only entry", func(t *testing.T) {
		parent, _ := newParent()
		human := false
		child := &perRepoConfig{parent: parent, Agents: []AgentEntry{{Name: "fix", TriggerModes: TriggerModes{Human: &human}}}}
		merged := child.AgentEntries()
		var fix *AgentEntry
		for i := range merged {
			if merged[i].Name == "fix" {
				fix = &merged[i]
			}
		}
		require.NotNil(t, fix)
		require.NotNil(t, fix.TriggerModes.Human)
		*fix.TriggerModes.Human = true
		assert.False(t, human, "an overlay-only entry must not alias the overlay layer")
	})

	t.Run("cloneAgentEntries", func(t *testing.T) {
		manual := false
		in := []AgentEntry{{Name: "code", TriggerModes: TriggerModes{Manual: &manual}}}
		out := cloneAgentEntries(in)
		require.NotNil(t, out[0].TriggerModes.Manual)
		*out[0].TriggerModes.Manual = true
		assert.False(t, manual, "the clone must not alias the source entry")
	})
}

func TestTriggerModes_UnmarshalYAMLRejectsUnknownKeys(t *testing.T) {
	for _, doc := range []string{
		"name: review\ntrigger_modes:\n  humans: false\n",
		"name: review\ntrigger_modes:\n  bots: false\n",
		"name: review\ntrigger_modes:\n  manual: false\n  bot: true\n  extra: true\n",
	} {
		var entry AgentEntry
		err := yaml.Unmarshal([]byte(doc), &entry)
		require.Error(t, err, doc)
		assert.Contains(t, err.Error(), "trigger_modes")
		assert.Contains(t, err.Error(), "unknown key")
	}

	var entry AgentEntry
	err := yaml.Unmarshal([]byte("name: review\ntrigger_modes:\n  human: maybe\n"), &entry)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "human")

	err = yaml.Unmarshal([]byte("name: review\ntrigger_modes: yes\n"), &entry)
	require.Error(t, err)

	entry = AgentEntry{}
	require.NoError(t, yaml.Unmarshal([]byte("name: review\ntrigger_modes:\n"), &entry))
	assert.False(t, entry.TriggerModes.Set())

	entry = AgentEntry{}
	require.NoError(t, yaml.Unmarshal([]byte("name: review\ntrigger_modes: {}\n"), &entry))
	assert.False(t, entry.TriggerModes.Set())
}

func TestTriggerModes_UnknownKeyFailsConfigLoad(t *testing.T) {
	// .fullsend/config.yaml
	_, err := ParsePerRepoConfigWriter([]byte("agents:\n  - name: review\n    trigger_modes:\n      humans: false\n"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown key")

	_, err = ParsePerRepoConfigWriterLayered([]byte("agents:\n  - name: review\n    trigger_modes:\n      bots: false\n"), nil)
	require.Error(t, err)

	// repos.yaml config: block (ManagedConfig)
	var managed ManagedConfig
	err = yaml.Unmarshal([]byte("agents:\n  - name: review\n    trigger_modes:\n      bots: false\n"), &managed)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown key")

	require.NoError(t, yaml.Unmarshal([]byte("agents:\n  - name: review\n    trigger_modes:\n      bot: false\n"), &managed))
}

func TestTriggerModes_RejectDuplicateKeys(t *testing.T) {
	for _, key := range []string{"manual", "human", "bot"} {
		for _, values := range [][2]string{{"false", "true"}, {"false", "null"}, {"null", "false"}} {
			t.Run(key+"/"+values[0]+"-"+values[1], func(t *testing.T) {
				data := []byte("agents:\n  - name: review\n    trigger_modes: {" +
					key + ": " + values[0] + ", " + key + ": " + values[1] + "}\n")
				want := `trigger_modes: duplicate key "` + key + `"`
				_, err := ParsePerRepoConfigWriter(data)
				require.ErrorContains(t, err, want)
				_, err = ParsePerRepoConfigWriterLayered(data, nil)
				require.ErrorContains(t, err, want)
				var managed ManagedConfig
				require.ErrorContains(t, yaml.Unmarshal(data, &managed), want)
			})
		}
	}
}

func TestAgentEntry_TriggerModesYAML(t *testing.T) {
	var entry AgentEntry
	require.NoError(t, yaml.Unmarshal([]byte("name: review\ntrigger_modes:\n  manual: false\n  human: true\n"), &entry))
	require.NotNil(t, entry.TriggerModes.Manual)
	require.NotNil(t, entry.TriggerModes.Human)
	assert.Nil(t, entry.TriggerModes.Bot)
	assert.False(t, *entry.TriggerModes.Manual)
	assert.True(t, *entry.TriggerModes.Human)
	assert.True(t, entry.TriggerModes.Set())
	assert.True(t, entry.HasSettings())
}

func TestPerRepoConfig_AgentEntries_HarnessLayeredMerge(t *testing.T) {
	w, err := ParsePerRepoConfigWriterLayered([]byte(`
agents:
  - name: review
    harness: { env: { sandbox: { REVIEW_FINDING_SEVERITY_THRESHOLD: high } } }
  - name: code
    model: opus
  - name: retro
    harness: {}
`), []byte(`
agents:
  - name: review
    harness: { timeout_minutes: 30 }
  - name: code
    harness: { timeout_minutes: 90 }
  - name: triage
    harness: { timeout_minutes: 10 }
  - name: retro
    harness: { timeout_minutes: 20 }
`))
	require.NoError(t, err)

	byName := map[string]AgentEntry{}
	for _, a := range w.AgentEntries() {
		byName[a.DerivedName()] = a
	}
	review := byName["review"].HarnessBlocks()
	require.Len(t, review, 2, "each config layer's block stays a layer of its own")
	assert.True(t, review[0].Sets("timeout_minutes"), "config.base.yaml's block comes first")
	assert.True(t, review[1].Sets("env"), "config.yaml's block comes last")

	code := byName["code"].HarnessBlocks()
	require.Len(t, code, 1, "an overlay entry without a block keeps the parent's")
	assert.True(t, code[0].Sets("timeout_minutes"))
	assert.Equal(t, "opus", byName["code"].Model)

	assert.Len(t, byName["triage"].HarnessBlocks(), 1)
	assert.True(t, byName["retro"].Harness.Sets("timeout_minutes"), "an empty overlay block keeps the parent's, like no block")
	assert.Empty(t, asPerRepo(w).Agents[0].inheritedHarness, "the merge must not write to a layer's own entries")
}

func TestPerRepoConfig_IsKillSwitchActive(t *testing.T) {
	tr := true
	cfg := &perRepoConfig{KillSwitch: &tr}
	assert.True(t, cfg.IsKillSwitchActive())
	f := false
	cfg.KillSwitch = &f
	assert.False(t, cfg.IsKillSwitchActive())
}

func TestPerRepoConfig_ConfigResolveFixedThreads(t *testing.T) {
	f := false
	cfg := &perRepoConfig{ResolveFixedThreads: &f}
	assert.False(t, cfg.ConfigResolveFixedThreads())
	tr := true
	cfg.ResolveFixedThreads = &tr
	assert.True(t, cfg.ConfigResolveFixedThreads())
}
func TestPerRepoConfig_AllowedResources(t *testing.T) {
	resources := []string{"https://example.com/"}
	cfg := &perRepoConfig{AllowedRemoteResources: resources}
	assert.Equal(t, resources, cfg.AllowedResources())
}

func TestPerRepoConfig_IssueTracking(t *testing.T) {
	tracking := &TrackingConfig{GitHub: &GitHubTrackingConfig{AllowedTargets: GitHubAllowedTargets{Repos: []string{"org/repo"}}}}
	cfg := &perRepoConfig{Tracker: tracking}
	assert.Equal(t, tracking, cfg.IssueTracking())
}

func TestPerRepoConfig_IssueTracking_Nil(t *testing.T) {
	cfg := &perRepoConfig{}
	assert.Nil(t, cfg.IssueTracking())
	var nilTracking *TrackingConfig
	assert.Empty(t, nilTracking.Provider())
}

func TestPerRepoConfig_ConfigVersion(t *testing.T) {
	cfg := &perRepoConfig{Version: "1"}
	assert.Equal(t, "1", cfg.ConfigVersion())
}

func TestPerRepoConfig_ConfigRoles(t *testing.T) {
	roles := []string{"triage", "coder"}
	cfg := &perRepoConfig{Roles: roles}
	assert.Equal(t, roles, cfg.ConfigRoles())
}

func TestPerRepoConfig_ConfigRuntime(t *testing.T) {
	cfg := &perRepoConfig{Runtime: "claude"}
	assert.Equal(t, "claude", cfg.ConfigRuntime())
}

func TestPerRepoConfig_StatusNotifications(t *testing.T) {
	t.Run("returns local value when set", func(t *testing.T) {
		sn := &StatusNotificationConfig{Comment: CommentNotificationConfig{Start: "enabled"}}
		cfg := &perRepoConfig{Notifications: sn}
		assert.Equal(t, sn, cfg.StatusNotifications())
	})

	t.Run("falls through to parent", func(t *testing.T) {
		sn := &StatusNotificationConfig{Comment: CommentNotificationConfig{Start: "enabled"}}
		parent := &perRepoConfig{Notifications: sn}
		child := &perRepoConfig{parent: parent}
		assert.Equal(t, sn, child.StatusNotifications())
	})

	t.Run("returns nil when unset", func(t *testing.T) {
		cfg := &perRepoConfig{}
		assert.Nil(t, cfg.StatusNotifications())
	})
}

// --- PerRepoConfig setter tests ---

func TestPerRepoConfig_SetKillSwitch(t *testing.T) {
	cfg := &perRepoConfig{}
	cfg.SetKillSwitch(true)
	require.NotNil(t, cfg.KillSwitch)
	assert.True(t, *cfg.KillSwitch)
	cfg.SetKillSwitch(false)
	require.NotNil(t, cfg.KillSwitch)
	assert.False(t, *cfg.KillSwitch)
}

func TestPerRepoConfig_SetResolveFixedThreads(t *testing.T) {
	cfg := &perRepoConfig{}
	cfg.SetResolveFixedThreads(false)
	require.NotNil(t, cfg.ResolveFixedThreads)
	assert.False(t, *cfg.ResolveFixedThreads)
	cfg.SetResolveFixedThreads(true)
	require.NotNil(t, cfg.ResolveFixedThreads)
	assert.True(t, *cfg.ResolveFixedThreads)
}
func TestPerRepoConfig_SetAgents(t *testing.T) {
	cfg := &perRepoConfig{}
	agents := []AgentEntry{{Source: "harness/code.yaml"}}
	cfg.SetAgents(agents)
	assert.Equal(t, agents, cfg.Agents)
}

func TestPerRepoConfig_SetAllowedRemoteResources(t *testing.T) {
	cfg := &perRepoConfig{}
	resources := []string{"https://example.com/"}
	cfg.SetAllowedRemoteResources(resources)
	assert.Equal(t, resources, cfg.AllowedRemoteResources)
}

// --- LoadConfig factory tests ---

func TestLoadConfig_PerOrgConfig_Rejected(t *testing.T) {
	dir := t.TempDir()
	data := []byte("version: \"1\"\ndispatch:\n  platform: github-actions\ndefaults:\n  roles: [triage]\nrepos: {}\n")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), data, 0o644))

	_, err := LoadConfig(dir, LoadOpts{})
	require.ErrorIs(t, err, errPerOrgConfig)
	assert.Contains(t, err.Error(), "per-org configuration format")
}

func TestLoadConfig_PerRepoConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := NewPerRepoConfig(nil, "o/r")
	data, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), data, 0o644))

	reader, err := LoadConfig(dir, LoadOpts{})
	require.NoError(t, err)
	_, ok := reader.(PerRepoConfigReader)
	assert.True(t, ok)
}

func TestLoadConfig_MissingOK(t *testing.T) {
	dir := t.TempDir()
	reader, err := LoadConfig(dir, LoadOpts{MissingOK: true})
	require.NoError(t, err)
	_, ok := reader.(PerRepoConfigReader)
	assert.True(t, ok)
}

func TestLoadConfig_MissingNotOK(t *testing.T) {
	dir := t.TempDir()
	_, err := LoadConfig(dir, LoadOpts{})
	require.Error(t, err)
}

func TestLoadConfig_InvalidYAML(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("not: valid: yaml: ["), 0o644))
	_, err := LoadConfig(dir, LoadOpts{})
	require.Error(t, err)
}

// --- LoadConfigWriter factory tests ---

func TestLoadConfigWriter_PerOrgConfig_Rejected(t *testing.T) {
	dir := t.TempDir()
	data := []byte("version: \"1\"\ndispatch:\n  platform: github-actions\ndefaults:\n  roles: [triage]\nrepos: {}\n")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), data, 0o644))

	_, err := LoadConfigWriter(dir, LoadOpts{})
	require.ErrorIs(t, err, errPerOrgConfig)
}

func TestLoadConfigWriter_PerRepoConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := NewPerRepoConfig(nil, "o/r")
	data, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), data, 0o644))

	writer, err := LoadConfigWriter(dir, LoadOpts{})
	require.NoError(t, err)
	_, ok := writer.(PerRepoConfigWriter)
	assert.True(t, ok)
}

func TestLoadConfigWriter_MissingOK(t *testing.T) {
	dir := t.TempDir()
	writer, err := LoadConfigWriter(dir, LoadOpts{MissingOK: true})
	require.NoError(t, err)
	_, ok := writer.(PerRepoConfigWriter)
	assert.True(t, ok)
}

func TestLoadConfigWriter_MissingNotOK(t *testing.T) {
	dir := t.TempDir()
	_, err := LoadConfigWriter(dir, LoadOpts{})
	require.Error(t, err)
}

func TestLoadConfigWriter_Mutate(t *testing.T) {
	dir := t.TempDir()
	cfg := NewPerRepoConfig(nil, "o/r")
	data, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), data, 0o644))

	writer, err := LoadConfigWriter(dir, LoadOpts{})
	require.NoError(t, err)

	writer.SetAgents([]AgentEntry{{Source: "harness/test.yaml"}})
	assert.Len(t, writer.AgentEntries(), 1)

	out, err := writer.Marshal()
	require.NoError(t, err)
	assert.Contains(t, string(out), "harness/test.yaml")
}

// --- Interface satisfaction tests ---

func TestPerRepoConfig_SatisfiesConfigReader(t *testing.T) {
	var _ ConfigReader = (*perRepoConfig)(nil)
}

func TestPerRepoConfig_SatisfiesPerRepoConfigReader(t *testing.T) {
	var _ PerRepoConfigReader = (*perRepoConfig)(nil)
}

func TestPerRepoConfig_SatisfiesConfigWriter(t *testing.T) {
	var _ ConfigWriter = (*perRepoConfig)(nil)
}

// --- ConfigWriter integration tests ---

func TestPerRepoConfig_ConfigWriter_RoundTrip(t *testing.T) {
	var w ConfigWriter = NewPerRepoConfig(nil, "o/r")
	w.SetKillSwitch(true)
	assert.True(t, w.IsKillSwitchActive())

	agents := []AgentEntry{{Source: "harness/code.yaml"}}
	w.SetAgents(agents)
	assert.Equal(t, agents, w.AgentEntries())

	data, err := w.Marshal()
	require.NoError(t, err)
	assert.Contains(t, string(data), "kill_switch: true")
}

func TestPerRepoConfig_ConfigForge(t *testing.T) {
	t.Run("returns forge when set", func(t *testing.T) {
		cfg := &perRepoConfig{Forge: "gitlab"}
		assert.Equal(t, "gitlab", cfg.ConfigForge())
	})

	t.Run("falls through to parent", func(t *testing.T) {
		parent := &perRepoConfig{Forge: "github"}
		child := &perRepoConfig{parent: parent}
		assert.Equal(t, "github", child.ConfigForge())
	})

	t.Run("returns empty when unset", func(t *testing.T) {
		cfg := &perRepoConfig{}
		assert.Equal(t, "", cfg.ConfigForge())
	})
}

func TestPerRepoConfig_ConfigTracker(t *testing.T) {
	jiraTracker := &TrackingConfig{Jira: &JiraTrackingConfig{}}
	gitlabTracker := &TrackingConfig{GitLab: &GitLabTrackingConfig{}}

	t.Run("returns the selected provider when set", func(t *testing.T) {
		cfg := &perRepoConfig{Tracker: jiraTracker}
		assert.Equal(t, "jira", cfg.ConfigTracker())
	})

	t.Run("falls through to parent", func(t *testing.T) {
		parent := &perRepoConfig{Tracker: gitlabTracker}
		child := &perRepoConfig{parent: parent}
		assert.Equal(t, "gitlab", child.ConfigTracker())
	})

	t.Run("a child tracker replaces the parent's whole mapping", func(t *testing.T) {
		parent := &perRepoConfig{Tracker: gitlabTracker}
		child := &perRepoConfig{Tracker: &TrackingConfig{}, parent: parent}
		assert.Equal(t, "", child.ConfigTracker(), "an empty child mapping selects no provider, not the parent's")
	})

	t.Run("a provider block selects the provider from YAML", func(t *testing.T) {
		cfg, err := ParsePerRepoConfig([]byte("tracker:\n  jira: {}\n"))
		require.NoError(t, err)
		assert.Equal(t, "jira", cfg.ConfigTracker())
	})

	t.Run("scalar tracker is rejected with a migration message", func(t *testing.T) {
		_, err := ParsePerRepoConfig([]byte("tracker: jira\n"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "scalar form")
		assert.Contains(t, err.Error(), "jira: {}")
	})

	t.Run("multiple provider blocks are rejected", func(t *testing.T) {
		cfg, err := ParsePerRepoConfigWriter([]byte("tracker:\n  github: {}\n  jira: {}\n"))
		require.NoError(t, err)
		err = cfg.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "at most one provider")
	})

	t.Run("returns empty when unset", func(t *testing.T) {
		cfg := &perRepoConfig{}
		assert.Equal(t, "", cfg.ConfigTracker())
	})

	t.Run("independent of forge", func(t *testing.T) {
		// A repo hosted on GitHub can still track issues in Jira.
		cfg := &perRepoConfig{Forge: "github", Tracker: jiraTracker}
		assert.Equal(t, "github", cfg.ConfigForge())
		assert.Equal(t, "jira", cfg.ConfigTracker())
	})
}

// --- MintURL fallback ---

func TestPerRepoConfig_MintURL_Fallback(t *testing.T) {
	t.Run("empty falls through to parent", func(t *testing.T) {
		parent := &perRepoConfig{
			MintURL: "https://mint.example.com",
			parent:  &perRepoDefaults{},
		}
		overlay := &perRepoConfig{parent: parent}
		assert.Equal(t, "https://mint.example.com", overlay.ConfigMintURL())
	})

	t.Run("local overrides parent", func(t *testing.T) {
		parent := &perRepoConfig{
			MintURL: "https://base-mint.example.com",
			parent:  &perRepoDefaults{},
		}
		overlay := &perRepoConfig{
			MintURL: "https://overlay-mint.example.com",
			parent:  parent,
		}
		assert.Equal(t, "https://overlay-mint.example.com", overlay.ConfigMintURL())
	})

	t.Run("falls through to defaults when unset", func(t *testing.T) {
		cfg := &perRepoConfig{parent: &perRepoDefaults{}}
		assert.Equal(t, DefaultPerRepoMintURL, cfg.ConfigMintURL())
	})
}

// TestPerRepoConfig_MintURLFromFile_Fallback checks that
// ConfigMintURLFromFile stops at "" instead of reaching the compiled
// default — it never asks the perRepoDefaults layer for a value.
func TestPerRepoConfig_MintURLFromFile_Fallback(t *testing.T) {
	t.Run("empty falls through to parent", func(t *testing.T) {
		parent := &perRepoConfig{
			MintURL: "https://mint.example.com",
			parent:  &perRepoDefaults{},
		}
		overlay := &perRepoConfig{parent: parent}
		assert.Equal(t, "https://mint.example.com", overlay.ConfigMintURLFromFile())
	})

	t.Run("local overrides parent", func(t *testing.T) {
		parent := &perRepoConfig{
			MintURL: "https://base-mint.example.com",
			parent:  &perRepoDefaults{},
		}
		overlay := &perRepoConfig{
			MintURL: "https://overlay-mint.example.com",
			parent:  parent,
		}
		assert.Equal(t, "https://overlay-mint.example.com", overlay.ConfigMintURLFromFile())
	})

	t.Run("empty when neither file sets it, unlike ConfigMintURL", func(t *testing.T) {
		cfg := &perRepoConfig{parent: &perRepoDefaults{}}
		assert.Empty(t, cfg.ConfigMintURLFromFile())
		// Sanity check that this genuinely differs from ConfigMintURL,
		// not just a copy-paste of the same assertion.
		assert.Equal(t, DefaultPerRepoMintURL, cfg.ConfigMintURL())
	})
}

// --- Inference provider fallback ---

func TestPerRepoConfig_InferenceProvider_Fallback(t *testing.T) {
	t.Run("empty falls through to parent", func(t *testing.T) {
		parent := &perRepoConfig{
			Inference: &PerRepoInferenceConfig{Provider: "vertex"},
			parent:    &perRepoDefaults{},
		}
		overlay := &perRepoConfig{parent: parent}
		assert.Equal(t, "vertex", overlay.ConfigInferenceProvider())
	})

	t.Run("local overrides parent", func(t *testing.T) {
		parent := &perRepoConfig{
			Inference: &PerRepoInferenceConfig{Provider: "vertex"},
			parent:    &perRepoDefaults{},
		}
		overlay := &perRepoConfig{
			Inference: &PerRepoInferenceConfig{Provider: "vertex"},
			parent:    parent,
		}
		assert.Equal(t, "vertex", overlay.ConfigInferenceProvider())
	})

	t.Run("falls through to defaults when unset", func(t *testing.T) {
		cfg := &perRepoConfig{parent: &perRepoDefaults{}}
		assert.Equal(t, DefaultPerRepoInferenceProvider, cfg.ConfigInferenceProvider())
	})
}

// --- InferenceProject fallback ---

func TestPerRepoConfig_InferenceProject_Fallback(t *testing.T) {
	t.Run("empty falls through to parent", func(t *testing.T) {
		parent := &perRepoConfig{
			Inference: &PerRepoInferenceConfig{Project: "my-project"},
			parent:    &perRepoDefaults{},
		}
		overlay := &perRepoConfig{parent: parent}
		assert.Equal(t, "my-project", overlay.ConfigInferenceProject())
	})

	t.Run("local overrides parent", func(t *testing.T) {
		parent := &perRepoConfig{
			Inference: &PerRepoInferenceConfig{Project: "base-project"},
			parent:    &perRepoDefaults{},
		}
		overlay := &perRepoConfig{
			Inference: &PerRepoInferenceConfig{Project: "overlay-project"},
			parent:    parent,
		}
		assert.Equal(t, "overlay-project", overlay.ConfigInferenceProject())
	})

	t.Run("falls through to defaults when unset", func(t *testing.T) {
		cfg := &perRepoConfig{parent: &perRepoDefaults{}}
		assert.Equal(t, "", cfg.ConfigInferenceProject())
	})
}

// --- InferenceRegion fallback ---

func TestPerRepoConfig_InferenceRegion_Fallback(t *testing.T) {
	t.Run("empty falls through to parent", func(t *testing.T) {
		parent := &perRepoConfig{
			Inference: &PerRepoInferenceConfig{Region: "us-central1"},
			parent:    &perRepoDefaults{},
		}
		overlay := &perRepoConfig{parent: parent}
		assert.Equal(t, "us-central1", overlay.ConfigInferenceRegion())
	})

	t.Run("local overrides parent", func(t *testing.T) {
		parent := &perRepoConfig{
			Inference: &PerRepoInferenceConfig{Region: "us-central1"},
			parent:    &perRepoDefaults{},
		}
		overlay := &perRepoConfig{
			Inference: &PerRepoInferenceConfig{Region: "europe-west1"},
			parent:    parent,
		}
		assert.Equal(t, "europe-west1", overlay.ConfigInferenceRegion())
	})

	t.Run("falls through to defaults when unset", func(t *testing.T) {
		cfg := &perRepoConfig{parent: &perRepoDefaults{}}
		assert.Equal(t, DefaultPerRepoInferenceRegion, cfg.ConfigInferenceRegion())
	})
}

// --- InferenceWIFProvider fallback ---

func TestPerRepoConfig_InferenceWIFProvider_Fallback(t *testing.T) {
	t.Run("empty falls through to parent", func(t *testing.T) {
		parent := &perRepoConfig{
			Inference: &PerRepoInferenceConfig{WIFProvider: "projects/123/locations/global/workloadIdentityPools/pool/providers/prov"},
			parent:    &perRepoDefaults{},
		}
		overlay := &perRepoConfig{parent: parent}
		assert.Equal(t, "projects/123/locations/global/workloadIdentityPools/pool/providers/prov", overlay.ConfigInferenceWIFProvider())
	})

	t.Run("local overrides parent", func(t *testing.T) {
		parent := &perRepoConfig{
			Inference: &PerRepoInferenceConfig{WIFProvider: "projects/123/locations/global/workloadIdentityPools/pool/providers/prov-base"},
			parent:    &perRepoDefaults{},
		}
		overlay := &perRepoConfig{
			Inference: &PerRepoInferenceConfig{WIFProvider: "projects/456/locations/global/workloadIdentityPools/pool/providers/prov-overlay"},
			parent:    parent,
		}
		assert.Equal(t, "projects/456/locations/global/workloadIdentityPools/pool/providers/prov-overlay", overlay.ConfigInferenceWIFProvider())
	})

	t.Run("falls through to defaults when unset", func(t *testing.T) {
		cfg := &perRepoConfig{parent: &perRepoDefaults{}}
		assert.Equal(t, "", cfg.ConfigInferenceWIFProvider())
	})
}

// --- Chained fallback with mint/inference ---

func TestPerRepoConfig_MintInference_ChainedFallback(t *testing.T) {
	// defaults -> base -> overlay
	// base sets mint/inference; overlay sets only mint_url override.
	base := &perRepoConfig{
		MintURL: "https://base-mint.example.com",
		Inference: &PerRepoInferenceConfig{
			Provider:    "vertex",
			Project:     "base-project",
			Region:      "us-central1",
			WIFProvider: "projects/123/locations/global/workloadIdentityPools/pool/providers/prov",
		},
		parent: &perRepoDefaults{},
	}
	overlay := &perRepoConfig{
		MintURL: "https://overlay-mint.example.com",
		parent:  base,
	}

	// overlay overrides mint_url.
	assert.Equal(t, "https://overlay-mint.example.com", overlay.ConfigMintURL())
	// inference fields fall through overlay (nil) -> base.
	assert.Equal(t, "vertex", overlay.ConfigInferenceProvider())
	assert.Equal(t, "base-project", overlay.ConfigInferenceProject())
	assert.Equal(t, "us-central1", overlay.ConfigInferenceRegion())
	assert.Equal(t, "projects/123/locations/global/workloadIdentityPools/pool/providers/prov", overlay.ConfigInferenceWIFProvider())
}

// --- Setter tests for mint/inference ---

func TestPerRepoConfig_SetMintURL(t *testing.T) {
	cfg := &perRepoConfig{parent: &perRepoDefaults{}}
	cfg.SetMintURL("https://mint.example.com")
	assert.Equal(t, "https://mint.example.com", cfg.ConfigMintURL())
}

func TestPerRepoConfig_SetInferenceProvider_Setter(t *testing.T) {
	cfg := &perRepoConfig{parent: &perRepoDefaults{}}
	cfg.SetInferenceProvider("vertex")
	assert.Equal(t, "vertex", cfg.ConfigInferenceProvider())
}

func TestPerRepoConfig_SetInferenceProject(t *testing.T) {
	cfg := &perRepoConfig{parent: &perRepoDefaults{}}
	cfg.SetInferenceProject("my-project")
	assert.Equal(t, "my-project", cfg.ConfigInferenceProject())
}

func TestPerRepoConfig_SetInferenceRegion(t *testing.T) {
	cfg := &perRepoConfig{parent: &perRepoDefaults{}}
	cfg.SetInferenceRegion("us-central1")
	assert.Equal(t, "us-central1", cfg.ConfigInferenceRegion())
}

func TestPerRepoConfig_SetInferenceWIFProvider(t *testing.T) {
	cfg := &perRepoConfig{parent: &perRepoDefaults{}}
	cfg.SetInferenceWIFProvider("projects/123/locations/global/workloadIdentityPools/pool/providers/prov")
	assert.Equal(t, "projects/123/locations/global/workloadIdentityPools/pool/providers/prov", cfg.ConfigInferenceWIFProvider())
}

// --- Marshal emits mint/inference fields only when set ---

func TestPerRepoConfig_MarshalMintInference(t *testing.T) {
	t.Run("omits unset fields", func(t *testing.T) {
		cfg := &perRepoConfig{parent: &perRepoDefaults{}}
		data, err := cfg.Marshal()
		require.NoError(t, err)
		s := string(data)
		assert.NotContains(t, s, "mint_url:")
		assert.NotContains(t, s, "inference:")
	})

	t.Run("emits locally set fields", func(t *testing.T) {
		cfg := &perRepoConfig{
			MintURL: "https://mint.example.com",
			Inference: &PerRepoInferenceConfig{
				Provider:    "vertex",
				Project:     "my-project",
				Region:      "us-central1",
				WIFProvider: "projects/123/pool/prov",
			},
			parent: &perRepoDefaults{},
		}
		data, err := cfg.Marshal()
		require.NoError(t, err)
		s := string(data)
		assert.Contains(t, s, "mint_url: https://mint.example.com")
		assert.Contains(t, s, "inference:")
		assert.Contains(t, s, "provider: vertex")
		assert.Contains(t, s, "project: my-project")
		assert.Contains(t, s, "region: us-central1")
		assert.Contains(t, s, "wif_provider: projects/123/pool/prov")
	})
}

// --- YAML round-trip for mint/inference ---

func TestPerRepoConfig_MintInference_YAMLRoundTrip(t *testing.T) {
	yamlData := `version: "1"
mint_url: https://mint.example.com
inference:
  provider: vertex
  project: my-project
  region: us-central1
  wif_provider: projects/123/pool/prov
`
	cfg, err := ParsePerRepoConfig([]byte(yamlData))
	require.NoError(t, err)

	assert.Equal(t, "https://mint.example.com", cfg.ConfigMintURL())
	assert.Equal(t, "vertex", cfg.ConfigInferenceProvider())
	assert.Equal(t, "my-project", cfg.ConfigInferenceProject())
	assert.Equal(t, "us-central1", cfg.ConfigInferenceRegion())
	assert.Equal(t, "projects/123/pool/prov", cfg.ConfigInferenceWIFProvider())
}

// --- Validate inference provider ---

func TestPerRepoConfig_Validate_InferenceProvider(t *testing.T) {
	t.Run("valid provider passes", func(t *testing.T) {
		cfg := &perRepoConfig{
			Version:   "1",
			Roles:     []string{"triage"},
			Inference: &PerRepoInferenceConfig{Provider: "vertex"},
			parent:    &perRepoDefaults{},
		}
		assert.NoError(t, cfg.Validate())
	})

	t.Run("empty provider passes (inherits from parent)", func(t *testing.T) {
		cfg := &perRepoConfig{
			Version: "1",
			Roles:   []string{"triage"},
			parent:  &perRepoDefaults{},
		}
		assert.NoError(t, cfg.Validate())
	})

	t.Run("invalid provider fails", func(t *testing.T) {
		cfg := &perRepoConfig{
			Version:   "1",
			Roles:     []string{"triage"},
			Inference: &PerRepoInferenceConfig{Provider: "openai"},
			parent:    &perRepoDefaults{},
		}
		err := cfg.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid inference provider")
	})
}

// --- NewEmptyPerRepoOverlay ---

func TestNewEmptyPerRepoOverlay(t *testing.T) {
	o := NewEmptyPerRepoOverlay()
	// Should resolve defaults through parent.
	assert.Equal(t, "1", o.ConfigVersion())
	assert.Equal(t, "claude", o.ConfigRuntime())
	// Mint/inference resolve through parent to code defaults.
	assert.Equal(t, DefaultPerRepoMintURL, o.ConfigMintURL())
	assert.Equal(t, DefaultPerRepoInferenceProvider, o.ConfigInferenceProvider())
	assert.Equal(t, DefaultPerRepoInferenceRegion, o.ConfigInferenceRegion())

	// Marshal should be minimal — code defaults must NOT leak into
	// the serialized overlay.
	data, err := o.Marshal()
	require.NoError(t, err)
	s := string(data)
	assert.NotContains(t, s, "version:")
	assert.NotContains(t, s, "runtime:")
	assert.NotContains(t, s, "mint_url:")
	assert.NotContains(t, s, "inference:")
}

// --- IsPerRepoYAML with inference block ---

func TestIsPerRepoYAML_WithInferenceBlock(t *testing.T) {
	// Nested inference block must NOT trigger org-mode detection.
	yamlData := `version: "1"
mint_url: https://mint.example.com
inference:
  provider: vertex
  project: my-project
  region: us-central1
`
	assert.True(t, IsPerRepoYAML([]byte(yamlData)))
}

// --- InferenceOpenAI fallback ---

func TestPerRepoConfig_InferenceOpenAI_Fallback(t *testing.T) {
	base := &perRepoConfig{
		Inference: &PerRepoInferenceConfig{OpenAI: &OpenAIWIFConfig{
			Audience:           "fullsend://acme",
			IdentityProviderID: "idp_base",
			ServiceAccountID:   "sa_base",
		}},
		parent: &perRepoDefaults{},
	}
	t.Run("empty falls through to parent", func(t *testing.T) {
		overlay := &perRepoConfig{parent: base}
		assert.Equal(t, OpenAIWIFConfig{Audience: "fullsend://acme", IdentityProviderID: "idp_base", ServiceAccountID: "sa_base"}, overlay.ConfigInferenceOpenAI())
	})
	t.Run("each identifier overrides independently", func(t *testing.T) {
		overlay := &perRepoConfig{
			Inference: &PerRepoInferenceConfig{OpenAI: &OpenAIWIFConfig{ServiceAccountID: "sa_overlay"}},
			parent:    base,
		}
		assert.Equal(t, OpenAIWIFConfig{Audience: "fullsend://acme", IdentityProviderID: "idp_base", ServiceAccountID: "sa_overlay"}, overlay.ConfigInferenceOpenAI())
	})
	t.Run("falls through to defaults when unset", func(t *testing.T) {
		cfg := &perRepoConfig{parent: &perRepoDefaults{}}
		assert.True(t, cfg.ConfigInferenceOpenAI().IsZero())
	})
	t.Run("setter round-trips through YAML and a zero value removes the block", func(t *testing.T) {
		w := NewEmptyPerRepoOverlay()
		w.SetInferenceOpenAI(OpenAIWIFConfig{Audience: "fullsend://acme", IdentityProviderID: "idp_1", ServiceAccountID: "sa_1"})
		out, err := w.Marshal()
		require.NoError(t, err)
		assert.Contains(t, string(out), "openai:\n        audience: fullsend://acme\n        identity_provider_id: idp_1\n        service_account_id: sa_1")
		w.SetInferenceOpenAI(OpenAIWIFConfig{})
		out, err = w.Marshal()
		require.NoError(t, err)
		assert.NotContains(t, string(out), "openai:")
	})
	assert.Equal(t, []string{"identity_provider_id", "service_account_id"}, OpenAIWIFConfig{Audience: "a"}.Missing())
}

// --- IsOwnersFileAuthEnabled: intentionally no parent fallback ---

func TestPerRepoConfig_IsOwnersFileAuthEnabled_NoFallback(t *testing.T) {
	t.Run("returns false when unset", func(t *testing.T) {
		cfg := &perRepoConfig{}
		assert.False(t, cfg.IsOwnersFileAuthEnabled())
	})

	t.Run("does not fall through to parent", func(t *testing.T) {
		parent := &perRepoConfig{
			Authorization: []AuthorizationProvider{{Provider: "owners_file"}},
		}
		child := &perRepoConfig{parent: parent}
		assert.False(t, child.IsOwnersFileAuthEnabled())
	})

	t.Run("returns true when set locally", func(t *testing.T) {
		cfg := &perRepoConfig{
			Authorization: []AuthorizationProvider{{Provider: "owners_file"}},
		}
		assert.True(t, cfg.IsOwnersFileAuthEnabled())
	})
}

func TestPerRepoConfig_SetOwnersFileAuthEnabled(t *testing.T) {
	t.Run("enable adds provider", func(t *testing.T) {
		cfg := &perRepoConfig{}
		cfg.SetOwnersFileAuthEnabled(true)
		assert.True(t, cfg.IsOwnersFileAuthEnabled())
		assert.Len(t, cfg.Authorization, 1)
	})

	t.Run("enable is idempotent", func(t *testing.T) {
		cfg := &perRepoConfig{}
		cfg.SetOwnersFileAuthEnabled(true)
		cfg.SetOwnersFileAuthEnabled(true)
		assert.Len(t, cfg.Authorization, 1)
	})

	t.Run("disable removes provider", func(t *testing.T) {
		cfg := &perRepoConfig{
			Authorization: []AuthorizationProvider{{Provider: "owners_file"}},
		}
		cfg.SetOwnersFileAuthEnabled(false)
		assert.False(t, cfg.IsOwnersFileAuthEnabled())
		assert.Nil(t, cfg.Authorization)
	})

	t.Run("disable preserves other providers", func(t *testing.T) {
		cfg := &perRepoConfig{
			Authorization: []AuthorizationProvider{
				{Provider: "owners_file"},
				{Provider: "other"},
			},
		}
		cfg.SetOwnersFileAuthEnabled(false)
		assert.False(t, cfg.IsOwnersFileAuthEnabled())
		assert.Equal(t, []AuthorizationProvider{{Provider: "other"}}, cfg.Authorization)
	})

	t.Run("disable is no-op when not set", func(t *testing.T) {
		cfg := &perRepoConfig{}
		cfg.SetOwnersFileAuthEnabled(false)
		assert.Nil(t, cfg.Authorization)
	})
}

func TestPerRepoDefaults_AuthorizationOwnersFile(t *testing.T) {
	d := &perRepoDefaults{}
	assert.False(t, d.IsOwnersFileAuthEnabled())
}
