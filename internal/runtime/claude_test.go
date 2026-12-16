package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/pluginformat"
	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/security"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

type bootstrapInput struct {
	sandboxName            string
	agentPath              string
	agentName              string
	skillDirs              []string
	plugins                []PluginInput
	modelAliases           map[string]string
	repoDir                string
	agentSubagents         map[string]*string
	parentModel            string
	effort                 string
	openAIProviderAttached bool
}

func (b bootstrapInput) SandboxName() string                { return b.sandboxName }
func (b bootstrapInput) AgentPath() string                  { return b.agentPath }
func (b bootstrapInput) AgentName() string                  { return b.agentName }
func (b bootstrapInput) SkillDirs() []string                { return b.skillDirs }
func (b bootstrapInput) Plugins() []PluginInput             { return b.plugins }
func (b bootstrapInput) ModelAliases() map[string]string    { return b.modelAliases }
func (b bootstrapInput) AgentSubagents() map[string]*string { return b.agentSubagents }
func (b bootstrapInput) ParentModel() string                { return b.parentModel }
func (b bootstrapInput) Effort() string                     { return b.effort }
func (b bootstrapInput) OpenAIProviderAttached() bool       { return b.openAIProviderAttached }
func (b bootstrapInput) RepoDir() string {
	if b.repoDir == "" {
		return "/sandbox/workspace/repo"
	}
	return b.repoDir
}

// claudePlugins and piPlugins build the two kinds of plugin input from
// host directories, so a test names the format it means.
func claudePlugins(dirs ...string) []PluginInput {
	out := make([]PluginInput, 0, len(dirs))
	for _, d := range dirs {
		out = append(out, PluginInput{Path: d, Kind: pluginformat.KindClaude})
	}
	return out
}

func piPlugins(dirs ...string) []PluginInput {
	out := make([]PluginInput, 0, len(dirs))
	for _, d := range dirs {
		out = append(out, PluginInput{Path: d, Kind: pluginformat.KindPi})
	}
	return out
}

func TestBootstrap_EmptyAgentPath(t *testing.T) {
	err := ClaudeRuntime{}.Bootstrap(bootstrapInput{sandboxName: "test"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "agent path is required")
}

func TestDefaultRuntime(t *testing.T) {
	backend := Default()
	assert.Equal(t, "claude", backend.Name())
	assert.Equal(t, sandbox.SandboxClaudeConfig, backend.ConfigDir())
	assert.Equal(t, sandbox.SandboxWorkspace, backend.WorkspaceDir())
	assert.Contains(t, backend.EnvExports()[0], "CLAUDE_CONFIG_DIR")
	assert.NotNil(t, backend.Transcripts)
}

func testRunCommand(agentName, model, repoDir string, pluginDirs []string, debug string) string {
	return testRunCommandWithEffort(agentName, model, "", repoDir, pluginDirs, debug)
}

func testRunCommandWithEffort(agentName, model, effort, repoDir string, pluginDirs []string, debug string) string {
	return buildRunCommand(RunParams{
		AgentBaseName: agentName,
		Model:         model,
		Effort:        effort,
		RepoDir:       repoDir,
		PluginDirs:    pluginDirs,
		Debug:         debug,
	})
}

func TestAgentDestName(t *testing.T) {
	tests := []struct {
		name      string
		agentName string
		agentPath string
		expected  string
	}{
		{
			name:      "uses agent name without .md suffix",
			agentName: "review",
			agentPath: "/cache/abc123/content",
			expected:  "review.md",
		},
		{
			name:      "strips .md suffix to avoid duplication",
			agentName: "review.md",
			agentPath: "/cache/abc123/content",
			expected:  "review.md",
		},
		{
			name:      "falls back to basename when agent name is empty",
			agentName: "",
			agentPath: "/path/to/agents/code.md",
			expected:  "code.md",
		},
		{
			name:      "fallback with cache path returns content basename",
			agentName: "",
			agentPath: "/cache/abc123/content",
			expected:  "content",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := agentDestName(tc.agentName, tc.agentPath)
			assert.Equal(t, tc.expected, got)
		})
	}
}

func TestValidateAgentNameMatch(t *testing.T) {
	tests := []struct {
		name           string
		requestedName  string
		definitionName string
		wantErr        string // empty means no error expected
	}{
		{
			name:           "matching names pass",
			requestedName:  "code",
			definitionName: "code",
			wantErr:        "",
		},
		{
			name:           "mismatched names fail",
			requestedName:  "coder",
			definitionName: "code",
			wantErr:        `agent name mismatch: requested "coder" but definition declares "code"`,
		},
		{
			name:           "empty requested name skips validation",
			requestedName:  "",
			definitionName: "code",
			wantErr:        "",
		},
		{
			name:           "empty definition name skips validation",
			requestedName:  "coder",
			definitionName: "",
			wantErr:        "",
		},
		{
			name:           "both empty skips validation",
			requestedName:  "",
			definitionName: "",
			wantErr:        "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateAgentNameMatch(tc.requestedName, tc.definitionName)
			if tc.wantErr == "" {
				assert.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			}
		})
	}
}

func TestBootstrap_AgentNameMismatch(t *testing.T) {
	stubDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(stubDir, "openshell"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	t.Setenv("PATH", stubDir)

	agentFile := filepath.Join(t.TempDir(), "agent.md")
	require.NoError(t, os.WriteFile(agentFile, []byte("---\nname: code\n---\n# Code agent"), 0o644))

	err := ClaudeRuntime{}.Bootstrap(bootstrapInput{
		sandboxName: "test-sandbox",
		agentPath:   agentFile,
		agentName:   "coder",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "agent name mismatch")
	assert.Contains(t, err.Error(), `"coder"`)
	assert.Contains(t, err.Error(), `"code"`)
}

func TestBootstrap_AgentNameMatch(t *testing.T) {
	stubDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(stubDir, "openshell"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	t.Setenv("PATH", stubDir)

	agentFile := filepath.Join(t.TempDir(), "agent.md")
	require.NoError(t, os.WriteFile(agentFile, []byte("---\nname: code\n---\n# Code agent"), 0o644))

	err := ClaudeRuntime{}.Bootstrap(bootstrapInput{
		sandboxName: "test-sandbox",
		agentPath:   agentFile,
		agentName:   "code",
	})
	assert.NoError(t, err)
}

func TestBuildRunCommand_Basic(t *testing.T) {
	cmd := testRunCommand("hello-world", "", "/sandbox/workspace/repo", nil, "")
	assert.Contains(t, cmd, "cd '/sandbox/workspace/repo' && ")
	assert.Contains(t, cmd, "--agent 'hello-world'")
	assert.NotContains(t, cmd, "--model")
	assert.NotContains(t, cmd, "--plugin-dir")
}

// TestBuildRunCommand_QuotesRepoDir checks the launch quotes RepoDir with
// shellQuote, the same as the Codex and pi runtimes (#8530).
func TestBuildRunCommand_QuotesRepoDir(t *testing.T) {
	cmd := testRunCommand("hello-world", "", "/sandbox/workspace/it's a repo; touch x", nil, "")
	assert.True(t, strings.HasPrefix(cmd, `cd '/sandbox/workspace/it'\''s a repo; touch x' && `), cmd)
}

func TestBuildRunCommand_WithModel(t *testing.T) {
	cmd := testRunCommand("hello-world", "sonnet", "/sandbox/workspace/repo", nil, "")
	assert.Contains(t, cmd, "--model 'claude-sonnet-5-5'", "an alias gets its built-in default id (#8426)")
	assert.Contains(t, cmd, "--agent 'hello-world'")
}

func TestBuildRunCommand_WithEffort(t *testing.T) {
	cmd := testRunCommandWithEffort("hello-world", "", "high", "/sandbox/workspace/repo", nil, "")
	assert.Contains(t, cmd, "--effort 'high'")
	assert.Contains(t, cmd, "--agent 'hello-world'")
	assert.NotContains(t, cmd, "--model")
}

func TestBuildRunCommand_WithModelAndEffort(t *testing.T) {
	cmd := testRunCommandWithEffort("hello-world", "sonnet", "xhigh", "/sandbox/workspace/repo", nil, "")
	assert.Contains(t, cmd, "--model 'claude-sonnet-5-5'")
	assert.Contains(t, cmd, "--effort 'xhigh'")
}

func TestBuildRunCommand_WithoutEffort(t *testing.T) {
	cmd := testRunCommandWithEffort("hello-world", "", "", "/sandbox/workspace/repo", nil, "")
	assert.NotContains(t, cmd, "--effort")
}

func TestBuildRunCommand_EscapesQuotes(t *testing.T) {
	cmd := testRunCommand("test'name", "", "/sandbox/workspace/repo", nil, "")
	assert.NotContains(t, cmd, "'test'name'")
	assert.Contains(t, cmd, "'test'\\''name'")
}

func TestBuildRunCommand_WithPluginDirs(t *testing.T) {
	cmd := testRunCommand("agent", "", "/sandbox/workspace/repo", []string{"/sandbox/claude-config/plugins/gopls-lsp"}, "")
	assert.Contains(t, cmd, "--plugin-dir '/sandbox/claude-config/plugins/gopls-lsp'")
}

func TestBuildRunCommand_DebugAll(t *testing.T) {
	cmd := testRunCommand("agent", "", "/sandbox/workspace/repo", nil, "*")
	assert.Contains(t, cmd, "--debug-file '/sandbox/workspace/claude-debug.log'")
	assert.NotContains(t, cmd, "--debug '")
}

func TestBuildRunCommand_DebugFiltered(t *testing.T) {
	cmd := testRunCommand("agent", "", "/sandbox/workspace/repo", nil, "api,hooks")
	assert.Contains(t, cmd, "--debug-file '/sandbox/workspace/claude-debug.log'")
	assert.Contains(t, cmd, "--debug 'api,hooks'")
}

func TestBuildRunCommand_MultiplePluginDirs(t *testing.T) {
	cmd := testRunCommand("agent", "", "/sandbox/workspace/repo", []string{
		"/sandbox/claude-config/plugins/gopls-lsp",
		"/sandbox/claude-config/plugins/other-lsp",
	}, "")
	assert.Contains(t, cmd, "--plugin-dir '/sandbox/claude-config/plugins/gopls-lsp'")
	assert.Contains(t, cmd, "--plugin-dir '/sandbox/claude-config/plugins/other-lsp'")
}

func TestBuildRunCommand_PluginDirEscapesQuotes(t *testing.T) {
	cmd := testRunCommand("agent", "", "/sandbox/workspace/repo", []string{"/sandbox/path'with'quotes"}, "")
	assert.Contains(t, cmd, "--plugin-dir '/sandbox/path'\\''with'\\''quotes'")
}

func TestBuildRunCommand_NoPlugins(t *testing.T) {
	cmd := testRunCommand("agent", "", "/sandbox/workspace/repo", nil, "")
	assert.NotContains(t, cmd, "--plugin-dir")
}

func TestBuildRunCommand_WithHooksSettings(t *testing.T) {
	cmd := buildRunCommand(RunParams{
		AgentBaseName:     "agent",
		RepoDir:           "/sandbox/workspace/repo",
		HooksSettingsPath: "/sandbox/claude-config/hooks.json",
	})
	assert.Contains(t, cmd, "--settings '/sandbox/claude-config/hooks.json'")
}

func TestBuildRunCommand_WithoutHooksSettings(t *testing.T) {
	cmd := testRunCommand("agent", "", "/sandbox/workspace/repo", nil, "")
	assert.Contains(t, cmd, "--settings "+shellQuote(claudeNonessentialSettings),
		"without the hooks document, --settings still pins nonessential traffic off")
	assert.Contains(t, cmd, "export "+claudeNonessentialTrafficEnv+"=1")
}

// TestClaudeNonessentialSettings: the no-hooks --settings document pins the
// nonessential-traffic switch, and the shell startup variables and the debug
// switches that print credentials to "", above the repository's settings
// files.
func TestClaudeNonessentialSettings(t *testing.T) {
	var doc map[string]map[string]string
	require.NoError(t, json.Unmarshal([]byte(claudeNonessentialSettings), &doc))
	assert.Equal(t, map[string]map[string]string{"env": {
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
		"BASH_ENV":                 "",
		"ENV":                      "",
		"GOOGLE_SDK_NODE_LOGGING":  "",
		"NODE_DEBUG":               "",
		"BUN_CONFIG_VERBOSE_FETCH": "",
	}}, doc)
}

// TestBuildRunCommand_DeniesSchedulingTools: every run denies the
// session-scheduling tools on the command line (#9231), on each --settings
// route, whatever agent definition it runs.
func TestBuildRunCommand_DeniesSchedulingTools(t *testing.T) {
	want := []string{"ScheduleWakeup", "CronCreate", "CronDelete", "CronList", "Monitor", "RemoteTrigger", "PushNotification"}
	assert.ElementsMatch(t, want, claudeHeadlessDeniedTools)
	for _, tool := range claudeHeadlessDeniedTools {
		assert.True(t, security.CanonicalClaudeTools[tool], "%s is a Claude Code tool name", tool)
	}
	flag := "--disallowedTools '" + strings.Join(claudeHeadlessDeniedTools, ",") + "'"

	const gatewaySandbox = "fs-claude-denied-tools-gw"
	registerClaudeGateway(t, gatewaySandbox, false)
	for name, params := range map[string]RunParams{
		"no hooks":   {AgentBaseName: "custom", RepoDir: "/sandbox/workspace/repo"},
		"hooks":      {AgentBaseName: "review", RepoDir: "/sandbox/workspace/repo", HooksSettingsPath: security.SandboxHooksSettings},
		"gateway":    {SandboxName: gatewaySandbox, AgentBaseName: "code", RepoDir: "/sandbox/workspace/repo", Model: "gateway/claude-opus-5-5"},
		"with debug": {AgentBaseName: "triage", RepoDir: "/sandbox/workspace/repo", Debug: "api", Prompt: "do it"},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := buildRunCommand(params)
			at := strings.Index(cmd, flag)
			require.NotEqual(t, -1, at, "%s missing from %s", flag, cmd)
			// The variadic option must be followed by another flag, so it
			// cannot take the positional prompt as a tool name.
			assert.True(t, strings.HasPrefix(cmd[at+len(flag):], " --"), "a flag follows %s", flag)
			assert.Less(t, at, strings.Index(cmd, "--agent '"+params.AgentBaseName+"'"))
		})
	}
}

func TestBuildRunCommand_HooksSettingsEscapesQuotes(t *testing.T) {
	cmd := buildRunCommand(RunParams{
		AgentBaseName:     "agent",
		RepoDir:           "/sandbox/workspace/repo",
		HooksSettingsPath: "/sandbox/path'with'quotes/hooks.json",
	})
	assert.Contains(t, cmd, `--settings '/sandbox/path'\''with'\''quotes/hooks.json'`)
}

func TestBuildRunCommand_DefaultPrompt(t *testing.T) {
	cmd := testRunCommand("agent", "", "/sandbox/workspace/repo", nil, "")
	assert.Contains(t, cmd, "'Run the agent task'")
}

func TestBuildRunCommand_CustomPrompt(t *testing.T) {
	cmd := buildRunCommand(RunParams{
		AgentBaseName: "agent",
		RepoDir:       "/sandbox/workspace/repo",
		Prompt:        "Run the agent task\n\nThe previous iteration failed.",
	})
	assert.Contains(t, cmd, "The previous iteration failed.")
	assert.NotContains(t, cmd, "'Run the agent task'")
}

func TestBuildRunCommand_PromptEscapesQuotes(t *testing.T) {
	cmd := buildRunCommand(RunParams{
		AgentBaseName: "agent",
		RepoDir:       "/sandbox/workspace/repo",
		Prompt:        "Fix the 'error' in the code",
	})
	assert.Contains(t, cmd, `'Fix the '\''error'\'' in the code'`)
}

func TestBuildRunCommand_EmptyPromptUsesDefault(t *testing.T) {
	cmd := buildRunCommand(RunParams{
		AgentBaseName: "agent",
		RepoDir:       "/sandbox/workspace/repo",
		Prompt:        "",
	})
	assert.Contains(t, cmd, "'Run the agent task'")
}

func TestBuildRunCommand_DebugDisabled(t *testing.T) {
	cmd := testRunCommand("agent", "", "/sandbox/workspace/repo", nil, "")
	assert.NotContains(t, cmd, "--debug-file")
	assert.NotContains(t, cmd, "--debug")
}

func TestBuildRunCommand_DebugEscapesQuotes(t *testing.T) {
	cmd := testRunCommand("agent", "", "/sandbox/workspace/repo", nil, "api'hooks")
	assert.Contains(t, cmd, "--debug 'api'\\''hooks'")
}

func TestBuildRunCommand_NoDoubleSpaces(t *testing.T) {
	tests := []struct {
		name       string
		agentName  string
		model      string
		effort     string
		pluginDirs []string
		debug      string
	}{
		{"no optional flags", "agent", "", "", nil, ""},
		{"model only", "agent", "sonnet", "", nil, ""},
		{"effort only", "agent", "", "high", nil, ""},
		{"model and effort", "agent", "sonnet", "xhigh", nil, ""},
		{"plugins only", "agent", "", "", []string{"/sandbox/plugins/gopls"}, ""},
		{"debug only", "agent", "", "", nil, "*"},
		{"debug filtered", "agent", "", "", nil, "api,hooks"},
		{"all flags", "agent", "sonnet", "max", []string{"/sandbox/plugins/gopls", "/sandbox/plugins/other"}, "api,hooks"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cmd := testRunCommandWithEffort(tc.agentName, tc.model, tc.effort, "/sandbox/workspace/repo", tc.pluginDirs, tc.debug)
			assert.NotContains(t, cmd, "  ", "command should not contain double spaces")
		})
		t.Run(tc.name+" with hooks settings", func(t *testing.T) {
			cmd := buildRunCommand(RunParams{
				AgentBaseName:     tc.agentName,
				Model:             tc.model,
				Effort:            tc.effort,
				RepoDir:           "/sandbox/workspace/repo",
				PluginDirs:        tc.pluginDirs,
				Debug:             tc.debug,
				HooksSettingsPath: "/sandbox/claude-config/hooks.json",
			})
			assert.NotContains(t, cmd, "  ", "command should not contain double spaces")
		})
	}
}

// --- models.aliases tests (#6882) ---

func TestBuildRunCommand_WithConfigAlias(t *testing.T) {
	// When a models.aliases entry exists for the model, the Claude
	// runtime translates it to the id before --model.
	cmd := buildRunCommand(RunParams{
		AgentBaseName: "agent",
		Model:         "sonnet",
		RepoDir:       "/sandbox/workspace/repo",
		ModelAliases:  map[string]string{"sonnet": "claude-sonnet-5"},
	})
	assert.Contains(t, cmd, "--model 'claude-sonnet-5'",
		"config alias remaps the model")
	assert.NotContains(t, cmd, "'sonnet'",
		"alias name does not appear in the command")
}

func TestBuildRunCommand_WithConfigAliasNoMatch(t *testing.T) {
	// When the model is not in the config aliases, it gets its built-in
	// default id (#8426).
	cmd := buildRunCommand(RunParams{
		AgentBaseName: "agent",
		Model:         "opus",
		RepoDir:       "/sandbox/workspace/repo",
		ModelAliases:  map[string]string{"sonnet": "claude-sonnet-5"},
	})
	assert.Contains(t, cmd, "--model 'claude-opus-5-5'",
		"unmatched alias takes the built-in default")
}

func TestBuildRunCommand_WithConfigAliasNilMap(t *testing.T) {
	// Nil aliases behaves identically to no aliases.
	cmd := buildRunCommand(RunParams{
		AgentBaseName: "agent",
		Model:         "sonnet",
		RepoDir:       "/sandbox/workspace/repo",
		ModelAliases:  nil,
	})
	assert.Contains(t, cmd, "--model 'claude-sonnet-5-5'",
		"nil aliases resolves the built-in default")
}

func TestBuildRunCommand_FallbackModelsUseConfigAlias(t *testing.T) {
	// The fallback chain goes through the same remap as --model, so a
	// chain cannot land on the generation the repo retargeted away from.
	cmd := buildRunCommand(RunParams{
		AgentBaseName:  "agent",
		Model:          "opus",
		FallbackModels: []string{"sonnet", "claude-haiku-4-5"},
		RepoDir:        "/sandbox/workspace/repo",
		ModelAliases:   map[string]string{"sonnet": "claude-sonnet-5"},
	})
	assert.Contains(t, cmd, "--fallback-model 'claude-sonnet-5,claude-haiku-4-5'",
		"aliased fallback entries are remapped, bare ids pass through")
	assert.Contains(t, cmd, "--model 'claude-opus-5-5'", "unmapped primary takes the built-in default")
}

func TestBuildPluginConfigs_SinglePlugin(t *testing.T) {
	dir := t.TempDir()
	pluginDir := filepath.Join(dir, "gopls-lsp")
	require.NoError(t, os.MkdirAll(pluginDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "plugin.json"),
		[]byte(`{"name":"gopls-lsp"}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(pluginDir, ".lsp.json"),
		[]byte(`{"go":{"command":"gopls","args":["serve"]}}`), 0o644))

	entries, err := buildPluginConfigs(
		[]string{pluginDir}, "/sandbox/plugins", "/sandbox/plugins/marketplaces/claude-plugins-official",
		"claude-plugins-official", "1.0.0", "/sandbox/claude-config",
	)
	require.NoError(t, err)
	require.Len(t, entries, 4)

	var mkt map[string]any
	require.NoError(t, json.Unmarshal(entries[0].data, &mkt))
	plugins := mkt["plugins"].([]any)
	require.Len(t, plugins, 1)
	p := plugins[0].(map[string]any)
	assert.Equal(t, "gopls-lsp", p["name"])
	assert.NotNil(t, p["lspServers"])
}

func TestBuildPluginConfigs_MultiplePlugins(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"plugin-a", "plugin-b"} {
		pd := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(pd, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(pd, "plugin.json"),
			[]byte(fmt.Sprintf(`{"name":%q}`, name)), 0o644))
	}

	entries, err := buildPluginConfigs(
		[]string{filepath.Join(dir, "plugin-a"), filepath.Join(dir, "plugin-b")},
		"/sandbox/plugins", "/sandbox/plugins/marketplaces/claude-plugins-official",
		"claude-plugins-official", "1.0.0", "/sandbox/claude-config",
	)
	require.NoError(t, err)
	require.Len(t, entries, 4)

	var mkt map[string]any
	require.NoError(t, json.Unmarshal(entries[0].data, &mkt))
	plugins := mkt["plugins"].([]any)
	assert.Len(t, plugins, 2)
}

func TestBuildPluginConfigs_NoLspJSON(t *testing.T) {
	dir := t.TempDir()
	pluginDir := filepath.Join(dir, "simple-plugin")
	require.NoError(t, os.MkdirAll(pluginDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "plugin.json"),
		[]byte(`{"name":"simple-plugin"}`), 0o644))

	entries, err := buildPluginConfigs(
		[]string{pluginDir}, "/sandbox/plugins", "/sandbox/plugins/marketplaces/claude-plugins-official",
		"claude-plugins-official", "1.0.0", "/sandbox/claude-config",
	)
	require.NoError(t, err)

	var mkt map[string]any
	require.NoError(t, json.Unmarshal(entries[0].data, &mkt))
	plugins := mkt["plugins"].([]any)
	p := plugins[0].(map[string]any)
	assert.Nil(t, p["lspServers"])
}

func TestBuildPluginConfigs_InvalidLspJSON(t *testing.T) {
	dir := t.TempDir()
	pluginDir := filepath.Join(dir, "bad-lsp")
	require.NoError(t, os.MkdirAll(pluginDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "plugin.json"),
		[]byte(`{"name":"bad-lsp"}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(pluginDir, ".lsp.json"),
		[]byte(`{broken`), 0o644))

	entries, err := buildPluginConfigs(
		[]string{pluginDir}, "/sandbox/plugins", "/sandbox/plugins/marketplaces/claude-plugins-official",
		"claude-plugins-official", "1.0.0", "/sandbox/claude-config",
	)
	require.NoError(t, err)

	var mkt map[string]any
	require.NoError(t, json.Unmarshal(entries[0].data, &mkt))
	plugins := mkt["plugins"].([]any)
	p := plugins[0].(map[string]any)
	assert.Nil(t, p["lspServers"])
}

func TestBuildPluginConfigs_EmptyLspJSON(t *testing.T) {
	dir := t.TempDir()
	pluginDir := filepath.Join(dir, "empty-lsp")
	require.NoError(t, os.MkdirAll(pluginDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "plugin.json"),
		[]byte(`{"name":"empty-lsp"}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(pluginDir, ".lsp.json"), []byte(``), 0o644))

	entries, err := buildPluginConfigs(
		[]string{pluginDir}, "/sandbox/plugins", "/sandbox/plugins/marketplaces/claude-plugins-official",
		"claude-plugins-official", "1.0.0", "/sandbox/claude-config",
	)
	require.NoError(t, err)

	var mkt map[string]any
	require.NoError(t, json.Unmarshal(entries[0].data, &mkt))
	plugins := mkt["plugins"].([]any)
	p := plugins[0].(map[string]any)
	assert.Nil(t, p["lspServers"])
}

func TestBuildPluginConfigs_ConfigStructure(t *testing.T) {
	dir := t.TempDir()
	pluginDir := filepath.Join(dir, "test-plugin")
	require.NoError(t, os.MkdirAll(pluginDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "plugin.json"),
		[]byte(`{"name":"test-plugin"}`), 0o644))

	entries, err := buildPluginConfigs(
		[]string{pluginDir}, "/sandbox/plugins", "/sandbox/plugins/marketplaces/claude-plugins-official",
		"claude-plugins-official", "1.0.0", "/sandbox/claude-config",
	)
	require.NoError(t, err)
	require.Len(t, entries, 4)

	assert.True(t, strings.HasSuffix(entries[0].path, "/marketplace.json"))
	assert.True(t, strings.HasSuffix(entries[1].path, "/known_marketplaces.json"))
	assert.True(t, strings.HasSuffix(entries[2].path, "/installed_plugins.json"))
	assert.True(t, strings.HasSuffix(entries[3].path, "/settings.json"))
}

func TestBuildPluginConfigs_EmptyPluginList(t *testing.T) {
	entries, err := buildPluginConfigs(
		nil, "/sandbox/plugins", "/sandbox/plugins/marketplaces/claude-plugins-official",
		"claude-plugins-official", "1.0.0", "/sandbox/claude-config",
	)
	require.NoError(t, err)
	require.Len(t, entries, 4)

	var settings map[string]any
	require.NoError(t, json.Unmarshal(entries[3].data, &settings))
	enabled := settings["enabledPlugins"].(map[string]any)
	assert.Len(t, enabled, 0)
}

func TestClaudeRuntime_Run_OpenshellNotInPath(t *testing.T) {
	t.Setenv("PATH", "")

	var metrics RunMetrics
	printer := ui.New(io.Discard)

	exitCode, err := ClaudeRuntime{}.Run(context.Background(), RunParams{
		SandboxName:   "test-sandbox",
		AgentBaseName: "test-agent",
		RepoDir:       "/sandbox/workspace/repo",
		Timeout:       10 * time.Second,
	}, printer, time.Now(), &metrics)

	assert.Error(t, err)
	assert.Equal(t, -1, exitCode)
}

func TestClaudeRuntime_Bootstrap_OpenshellNotInPath(t *testing.T) {
	t.Setenv("PATH", "")

	agentDir := t.TempDir()
	agentFile := filepath.Join(agentDir, "agent.md")
	require.NoError(t, os.WriteFile(agentFile, []byte("test"), 0o644))

	err := ClaudeRuntime{}.Bootstrap(bootstrapInput{
		sandboxName: "test-sandbox",
		agentPath:   agentFile,
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "creating runtime config dirs")
}

// TestClaudeRuntime_Bootstrap_AgentNameDest verifies that Bootstrap uses
// agentDestName to derive the destination filename and calls uploadBytes
// with the correct path. A stub openshell binary is placed on PATH so
// sandbox operations succeed without a real sandbox.
func TestClaudeRuntime_Bootstrap_AgentNameDest(t *testing.T) {
	// Create a stub openshell that always exits 0.
	stubDir := t.TempDir()
	stubPath := filepath.Join(stubDir, "openshell")
	require.NoError(t, os.WriteFile(stubPath, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	t.Setenv("PATH", stubDir)

	agentFile := filepath.Join(t.TempDir(), "content")
	require.NoError(t, os.WriteFile(agentFile, []byte("# agent definition"), 0o644))

	err := ClaudeRuntime{}.Bootstrap(bootstrapInput{
		sandboxName: "test-sandbox",
		agentPath:   agentFile,
		agentName:   "review",
	})
	// The stub openshell succeeds for all sandbox calls, so Bootstrap
	// should complete without error, exercising agentDestName and the
	// uploadBytes call path.
	assert.NoError(t, err)
}

// TestClaudeRuntime_Bootstrap_AgentNameEmpty verifies the fallback path
// where AgentName is empty and the source basename is used.
func TestClaudeRuntime_Bootstrap_AgentNameEmpty(t *testing.T) {
	stubDir := t.TempDir()
	stubPath := filepath.Join(stubDir, "openshell")
	require.NoError(t, os.WriteFile(stubPath, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	t.Setenv("PATH", stubDir)

	agentFile := filepath.Join(t.TempDir(), "code.md")
	require.NoError(t, os.WriteFile(agentFile, []byte("# agent definition"), 0o644))

	err := ClaudeRuntime{}.Bootstrap(bootstrapInput{
		sandboxName: "test-sandbox",
		agentPath:   agentFile,
		agentName:   "",
	})
	assert.NoError(t, err)
}

func TestClaudeRuntime_ClearIterationArtifacts_OpenshellNotInPath(t *testing.T) {
	t.Setenv("PATH", "")

	err := ClaudeRuntime{}.ClearIterationArtifacts("test-sandbox")
	assert.Error(t, err)
}

// ClearIterationArtifacts sweeps stray processes left by the previous
// iteration before removing its files (see killStrayProcesses).
func TestClaudeRuntime_ClearIterationArtifacts_SweepsStraysBeforeFiles(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	fakeOpenshellBootstrap(t, logPath, filepath.Join(t.TempDir(), "unused"))

	require.NoError(t, ClaudeRuntime{}.ClearIterationArtifacts("test-sandbox"))

	logBytes, err := os.ReadFile(logPath)
	require.NoError(t, err)
	log := string(logBytes)
	sweep := strings.Index(log, "ps -o pid= -o ppid=")
	rm := strings.Index(log, "rm -rf /sandbox/workspace/output/*")
	require.NotEqual(t, -1, sweep, "expected the stray-process sweep to run")
	require.NotEqual(t, -1, rm, "expected the file cleanup to run")
	assert.Less(t, sweep, rm, "sweep must precede the file cleanup")
}

// A sweep that fails (exit 124 is the only exec failure sandbox.Exec
// reports) is warning-only: the rm -rf still runs and the result is nil.
func TestClaudeRuntime_ClearIterationArtifacts_SweepFailureIsNotAnError(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	binDir := t.TempDir()
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> '" + logPath + "'\n" +
		"for last; do :; done\n" +
		"case \"$last\" in *\"stray processes killed\"*) echo boom >&2; exit 124 ;; esac\n" +
		"exit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	require.NoError(t, ClaudeRuntime{}.ClearIterationArtifacts("test-sandbox"))

	log, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Contains(t, string(log), "rm -rf /sandbox/workspace/output/*", "file cleanup still runs after a failed sweep")
}

func TestClaudeRuntime_ExtractTranscripts_OpenshellNotInPath(t *testing.T) {
	t.Setenv("PATH", "")

	outputDir := t.TempDir()
	err := ClaudeRuntime{}.ExtractTranscripts("test-sandbox", "test-agent", outputDir, "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "finding transcripts")
}

// fakeOpenshellBootstrap installs a fake "openshell" on PATH (ahead of the
// real "tar", which is left reachable via the pre-existing PATH) that logs
// every invocation's full argv to logPath and, on "sandbox upload
// --no-git-ignore <name> <local> <remote>" where <local> is a tarball,
// copies it to sentinelPath.
// Bootstrap uploads several other regular files (the agent definition,
// plugin marketplace config) in the same run, so the copy is restricted to
// *.tar.gz uploads — otherwise a later, unrelated file upload would
// overwrite the sentinel before the test can inspect it. This lets tests
// verify the real archive content and the real destination path Bootstrap
// computes, not just that some tar command ran. See #5247 review findings:
// the original mocked-tar tests proved "UploadDir was called" but not "it
// was called with the right destination or transferred the real content."
func fakeOpenshellBootstrap(t *testing.T, logPath, sentinelPath string) {
	t.Helper()
	binDir := t.TempDir()
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> '" + logPath + "'\n" +
		"if [ \"$2\" = \"upload\" ]; then\n" +
		"  case \"$5\" in\n" +
		"    *.tar.gz) cp \"$5\" '" + sentinelPath + "' ;;\n" +
		"  esac\n" +
		"fi\n" +
		// The probes Bootstrap makes for the Claude hook interpreter.
		"if [ \"$2\" = \"exec\" ]; then\n" +
		"  for last; do :; done\n" +
		"  case \"$last\" in\n" +
		"    *'" + hookInterpreterSep + "'*) printf '%s' '/usr/bin/python3" + hookInterpreterSep + "/usr/local/bin:/usr/bin:/bin' ;;\n" +
		"    *sys.version_info*) echo 3.12 ;;\n" +
		"    " + hookEnvReadStubArm + "\n" +
		"  esac\n" +
		"fi\n" +
		"exit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func extractTarball(t *testing.T, archivePath string) string {
	t.Helper()
	dest := t.TempDir()
	out, err := exec.Command("tar", "-xzf", archivePath, "-C", dest).CombinedOutput()
	require.NoError(t, err, "extracting archive: %s", string(out))
	return dest
}

// TestClaudeRuntime_Bootstrap_SkillSymlink verifies that skill uploads
// survive a symlinked cache path (as created by fetch.CacheNamedSymlink):
// the real target content — not a dangling symlink entry — must actually
// land in the sandbox, at a destination named after the skill rather than
// the cache-internal "tree". See #5247.
func TestClaudeRuntime_Bootstrap_SkillSymlink(t *testing.T) {
	// Create a cache-like structure: tree/ contains the skill, and
	// "pr-review" is a symlink to "tree".
	cacheDir := t.TempDir()
	treeDir := filepath.Join(cacheDir, "tree")
	require.NoError(t, os.MkdirAll(treeDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(treeDir, "SKILL.md"),
		[]byte("---\nname: pr-review\n---\n# PR Review"), 0o644))
	require.NoError(t, os.Symlink("tree", filepath.Join(cacheDir, "pr-review")))

	skillPath := filepath.Join(cacheDir, "pr-review") // symlink

	binDir := t.TempDir()
	logPath := filepath.Join(binDir, "openshell.log")
	sentinelPath := filepath.Join(binDir, "uploaded.tar.gz")
	fakeOpenshellBootstrap(t, logPath, sentinelPath)

	agentFile := filepath.Join(t.TempDir(), "agent.md")
	require.NoError(t, os.WriteFile(agentFile, []byte("# agent"), 0o644))

	err := ClaudeRuntime{}.Bootstrap(bootstrapInput{
		sandboxName: "test-sandbox",
		agentPath:   agentFile,
		agentName:   "review",
		skillDirs:   []string{skillPath},
	})
	require.NoError(t, err)

	// The real SKILL.md content must have made it into the archive that
	// was uploaded — not a zero-byte dangling symlink entry — under the
	// skill's name, not the cache-internal "tree".
	extracted := extractTarball(t, sentinelPath)
	got, readErr := os.ReadFile(filepath.Join(extracted, "pr-review", "SKILL.md"))
	require.NoError(t, readErr)
	assert.Contains(t, string(got), "# PR Review")

	// The sandbox extraction destination must be named after the skill,
	// not the cache-internal "tree" directory name — the regression this
	// issue (#5247) describes.
	log, readErr := os.ReadFile(logPath)
	require.NoError(t, readErr)
	assert.Contains(t, string(log), sandbox.SandboxClaudeConfig+"/skills/pr-review")
	assert.NotContains(t, string(log), "/skills/tree")
}

// TestClaudeRuntime_Bootstrap_SkillRegularDir verifies no regression: a
// regular (non-symlink) skill directory still uploads its real content to
// the same destination shape as before.
func TestClaudeRuntime_Bootstrap_SkillRegularDir(t *testing.T) {
	skillDir := filepath.Join(t.TempDir(), "my-skill")
	require.NoError(t, os.MkdirAll(skillDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"),
		[]byte("---\nname: my-skill\n---\n# My Skill"), 0o644))

	binDir := t.TempDir()
	logPath := filepath.Join(binDir, "openshell.log")
	sentinelPath := filepath.Join(binDir, "uploaded.tar.gz")
	fakeOpenshellBootstrap(t, logPath, sentinelPath)

	agentFile := filepath.Join(t.TempDir(), "agent.md")
	require.NoError(t, os.WriteFile(agentFile, []byte("# agent"), 0o644))

	err := ClaudeRuntime{}.Bootstrap(bootstrapInput{
		sandboxName: "test-sandbox",
		agentPath:   agentFile,
		agentName:   "review",
		skillDirs:   []string{skillDir},
	})
	require.NoError(t, err)

	extracted := extractTarball(t, sentinelPath)
	got, readErr := os.ReadFile(filepath.Join(extracted, "my-skill", "SKILL.md"))
	require.NoError(t, readErr)
	assert.Contains(t, string(got), "# My Skill")

	log, readErr := os.ReadFile(logPath)
	require.NoError(t, readErr)
	assert.Contains(t, string(log), sandbox.SandboxClaudeConfig+"/skills/my-skill")
}

// TestClaudeRuntime_Bootstrap_NestedForgeSkillsShareBasename is the #7830
// runtime half: two skill dirs named "github" with distinct SKILL.md names
// must both upload, each to skills/<declared-name>, not skills/github.
func TestClaudeRuntime_Bootstrap_NestedForgeSkillsShareBasename(t *testing.T) {
	root := t.TempDir()
	labelsDir := filepath.Join(root, "issue-labels", "github")
	reviewDir := filepath.Join(root, "pr-review", "github")
	require.NoError(t, os.MkdirAll(labelsDir, 0o755))
	require.NoError(t, os.MkdirAll(reviewDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(labelsDir, "SKILL.md"),
		[]byte("---\nname: issue-labels\n---\n# labels"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(reviewDir, "SKILL.md"),
		[]byte("---\nname: pr-review-github\n---\n# review"), 0o644))

	logPath := filepath.Join(t.TempDir(), "openshell.log")
	sentinelPath := filepath.Join(t.TempDir(), "uploaded.tar.gz")
	fakeOpenshellBootstrap(t, logPath, sentinelPath)

	agentFile := filepath.Join(t.TempDir(), "agent.md")
	require.NoError(t, os.WriteFile(agentFile, []byte("# agent"), 0o644))

	stderr := captureStderr(t, func() {
		require.NoError(t, ClaudeRuntime{}.Bootstrap(bootstrapInput{
			sandboxName: "test-sandbox",
			agentPath:   agentFile,
			agentName:   "review",
			skillDirs:   []string{labelsDir, reviewDir},
		}))
	})

	log, readErr := os.ReadFile(logPath)
	require.NoError(t, readErr)
	logStr := string(log)
	assert.Contains(t, logStr, sandbox.SandboxClaudeConfig+"/skills/issue-labels")
	assert.Contains(t, logStr, sandbox.SandboxClaudeConfig+"/skills/pr-review-github")
	assert.NotContains(t, logStr, sandbox.SandboxClaudeConfig+"/skills/github")
	// The operator is told where a skill landed when the name differs.
	assert.Contains(t, stderr, `Skill "github": uploaded to sandbox as "issue-labels", its declared SKILL.md name`)
	assert.Contains(t, stderr, `Skill "github": uploaded to sandbox as "pr-review-github", its declared SKILL.md name`)
}

// TestClaudeRuntime_Bootstrap_SkillsShareOneArchive is #10219: every skill
// goes up in one archive, so the number of openshell uploads and extract
// execs does not grow with the skill count.
func TestClaudeRuntime_Bootstrap_SkillsShareOneArchive(t *testing.T) {
	root := t.TempDir()
	names := []string{"alpha", "beta", "gamma", "delta"}
	skillDirs := make([]string, 0, len(names))
	for _, name := range names {
		dir := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"),
			[]byte("---\nname: "+name+"\n---\n# "+name), 0o644))
		skillDirs = append(skillDirs, dir)
	}

	logPath := filepath.Join(t.TempDir(), "openshell.log")
	sentinelPath := filepath.Join(t.TempDir(), "uploaded.tar.gz")
	fakeOpenshellBootstrap(t, logPath, sentinelPath)

	agentFile := filepath.Join(t.TempDir(), "agent.md")
	require.NoError(t, os.WriteFile(agentFile, []byte("# agent"), 0o644))

	require.NoError(t, ClaudeRuntime{}.Bootstrap(bootstrapInput{
		sandboxName: "test-sandbox",
		agentPath:   agentFile,
		agentName:   "review",
		skillDirs:   skillDirs,
	}))

	log, err := os.ReadFile(logPath)
	require.NoError(t, err)
	var tarUploads, extracts int
	for line := range strings.SplitSeq(string(log), "\n") {
		if strings.HasPrefix(line, "sandbox upload ") && strings.Contains(line, ".tar.gz") {
			tarUploads++
		}
		if strings.HasPrefix(line, "sandbox exec ") && strings.Contains(line, "tar -xzf") {
			extracts++
		}
	}
	assert.Equal(t, 1, tarUploads, "all skills must share one archive upload")
	assert.Equal(t, 1, extracts, "all skills must share one extraction")

	extracted := extractTarball(t, sentinelPath)
	for _, name := range names {
		got, readErr := os.ReadFile(filepath.Join(extracted, name, "SKILL.md"))
		require.NoError(t, readErr)
		assert.Contains(t, string(got), "# "+name)
	}
}

func TestUploadHarnessSkillsWith(t *testing.T) {
	t.Parallel()

	newSkill := func(t *testing.T, parent, dir, declared string) string {
		t.Helper()
		p := filepath.Join(parent, dir)
		require.NoError(t, os.MkdirAll(p, 0o755))
		if declared != "" {
			require.NoError(t, os.WriteFile(filepath.Join(p, "SKILL.md"),
				[]byte("---\nname: "+declared+"\n---\n"), 0o644))
		}
		return p
	}

	t.Run("one call for every skill", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		a := newSkill(t, root, "a", "")
		b := newSkill(t, filepath.Join(root, "nested"), "github", "issue-labels")
		var calls [][]sandbox.NamedDir
		err := uploadHarnessSkillsWith(func(sb, remoteRoot string, dirs []sandbox.NamedDir) error {
			assert.Equal(t, "sb", sb)
			assert.Equal(t, "/cfg/skills", remoteRoot)
			calls = append(calls, dirs)
			return nil
		}, "sb", "/cfg/skills", []string{"", a, b, a})
		require.NoError(t, err)
		require.Len(t, calls, 1)
		assert.Equal(t, []sandbox.NamedDir{
			{LocalPath: a, Name: "a"},
			{LocalPath: b, Name: "issue-labels"},
		}, calls[0], "empty entries are skipped and a repeated path uploads once")
	})

	t.Run("no skills makes no call", func(t *testing.T) {
		t.Parallel()
		err := uploadHarnessSkillsWith(func(string, string, []sandbox.NamedDir) error {
			t.Fatal("no upload expected")
			return nil
		}, "sb", "/cfg/skills", []string{"", ""})
		require.NoError(t, err)
	})

	t.Run("invalid or duplicate names fail before upload", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		one := newSkill(t, filepath.Join(root, "one"), "github", "issue-labels")
		two := newSkill(t, filepath.Join(root, "two"), "github", "issue-labels")
		noUpload := func(string, string, []sandbox.NamedDir) error {
			t.Fatal("no upload expected")
			return nil
		}
		err := uploadHarnessSkillsWith(noUpload, "sb", "/cfg/skills", []string{one, two})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "sandbox name \"issue-labels\"")

		err = uploadHarnessSkillsWith(noUpload, "sb", "/cfg/skills", []string{filepath.Join(root, ".hidden")})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid sandbox name")
	})

	t.Run("upload error is wrapped", func(t *testing.T) {
		t.Parallel()
		a := newSkill(t, t.TempDir(), "a", "")
		err := uploadHarnessSkillsWith(func(string, string, []sandbox.NamedDir) error {
			return errors.New("boom")
		}, "sb", "/cfg/skills", []string{a})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "copying skills")
		assert.Contains(t, err.Error(), "boom")
	})
}

func TestClaudeRuntime_Bootstrap_DuplicateDeclaredSkillName(t *testing.T) {
	root := t.TempDir()
	a := filepath.Join(root, "one", "github")
	b := filepath.Join(root, "two", "github")
	require.NoError(t, os.MkdirAll(a, 0o755))
	require.NoError(t, os.MkdirAll(b, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(a, "SKILL.md"),
		[]byte("---\nname: issue-labels\n---\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(b, "SKILL.md"),
		[]byte("---\nname: issue-labels\n---\n"), 0o644))

	logPath := filepath.Join(t.TempDir(), "openshell.log")
	sentinelPath := filepath.Join(t.TempDir(), "uploaded.tar.gz")
	fakeOpenshellBootstrap(t, logPath, sentinelPath)

	agentFile := filepath.Join(t.TempDir(), "agent.md")
	require.NoError(t, os.WriteFile(agentFile, []byte("# agent"), 0o644))

	err := ClaudeRuntime{}.Bootstrap(bootstrapInput{
		sandboxName: "test-sandbox",
		agentPath:   agentFile,
		agentName:   "review",
		skillDirs:   []string{a, b},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sandbox name \"issue-labels\"")
}

func TestSkillDestNames_UsesDeclaredName(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "issue-labels", "github")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(nested, "SKILL.md"),
		[]byte("---\nname: issue-labels\n---\n"), 0o644))

	got := skillDestNames([]string{"", nested})
	require.Len(t, got, 1)
	assert.Equal(t, nameEntry{name: "issue-labels", path: nested}, got[0])
}

// TestClaudeRuntime_Bootstrap_DuplicateDeclaredSkillName_SameParent covers
// the gap the #7830 fix left open: two skill directories that share both a
// parent directory and a declared SKILL.md name (e.g. a "github" and a
// "gitlab" forge variant nested under the same skill, both declaring the
// same `name:`) synthesize into an identical joined path under the old
// skillDestPaths rewrite and skip the collision check entirely, letting the
// second upload silently overwrite the first. skillDestNames must catch this
// by comparing the original directories, not a synthesized path.
func TestClaudeRuntime_Bootstrap_DuplicateDeclaredSkillName_SameParent(t *testing.T) {
	root := t.TempDir()
	a := filepath.Join(root, "issue-labels", "github")
	b := filepath.Join(root, "issue-labels", "gitlab")
	require.NoError(t, os.MkdirAll(a, 0o755))
	require.NoError(t, os.MkdirAll(b, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(a, "SKILL.md"),
		[]byte("---\nname: issue-labels\n---\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(b, "SKILL.md"),
		[]byte("---\nname: issue-labels\n---\n"), 0o644))

	logPath := filepath.Join(t.TempDir(), "openshell.log")
	sentinelPath := filepath.Join(t.TempDir(), "uploaded.tar.gz")
	fakeOpenshellBootstrap(t, logPath, sentinelPath)

	agentFile := filepath.Join(t.TempDir(), "agent.md")
	require.NoError(t, os.WriteFile(agentFile, []byte("# agent"), 0o644))

	err := ClaudeRuntime{}.Bootstrap(bootstrapInput{
		sandboxName: "test-sandbox",
		agentPath:   agentFile,
		agentName:   "review",
		skillDirs:   []string{a, b},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sandbox name \"issue-labels\"")
}

// TestClaudeRuntime_Bootstrap_PluginSymlink verifies that plugin uploads
// survive a symlinked path the same way skills do. No current code path
// produces a symlinked plugin directory yet (plugins don't go through
// cache/URL resolution) — this is forward-looking coverage for the
// "Related risk" #5247 calls out: bootstrapPlugins used the same unsafe
// pattern the skill loop did, and would reproduce this exact bug the day
// plugin cache resolution lands.
func TestClaudeRuntime_Bootstrap_PluginSymlink(t *testing.T) {
	cacheDir := t.TempDir()
	treeDir := filepath.Join(cacheDir, "tree")
	require.NoError(t, os.MkdirAll(treeDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(treeDir, "plugin.json"),
		[]byte(`{"name":"gopls-lsp"}`), 0o644))
	require.NoError(t, os.Symlink("tree", filepath.Join(cacheDir, "gopls-lsp")))

	pluginPath := filepath.Join(cacheDir, "gopls-lsp") // symlink

	binDir := t.TempDir()
	logPath := filepath.Join(binDir, "openshell.log")
	sentinelPath := filepath.Join(binDir, "uploaded.tar.gz")
	fakeOpenshellBootstrap(t, logPath, sentinelPath)

	agentFile := filepath.Join(t.TempDir(), "agent.md")
	require.NoError(t, os.WriteFile(agentFile, []byte("# agent"), 0o644))

	err := ClaudeRuntime{}.Bootstrap(bootstrapInput{
		sandboxName: "test-sandbox",
		agentPath:   agentFile,
		agentName:   "review",
		plugins:     claudePlugins(pluginPath),
	})
	require.NoError(t, err)

	extracted := extractTarball(t, sentinelPath)
	got, readErr := os.ReadFile(filepath.Join(extracted, "plugin.json"))
	require.NoError(t, readErr)
	assert.Contains(t, string(got), "gopls-lsp")

	log, readErr := os.ReadFile(logPath)
	require.NoError(t, readErr)
	assert.Contains(t, string(log), sandbox.SandboxClaudeConfig+"/plugins/gopls-lsp")
	assert.NotContains(t, string(log), "/plugins/tree")
}

// TestClaudeRuntime_Bootstrap_DuplicateSkillNames_FailsLoudly verifies that
// two distinct skill sources resolving to the same sandbox directory name
// are rejected up front with a clear error, instead of silently uploading
// one and then having UploadDir's destination-clearing discard it when the
// second is extracted on top — the same "content silently isn't the one you
// expected" shape as #5247, reached via a naming collision instead of a
// broken symlink.
func TestClaudeRuntime_Bootstrap_DuplicateSkillNames_FailsLoudly(t *testing.T) {
	skillA := filepath.Join(t.TempDir(), "pr-review")
	require.NoError(t, os.MkdirAll(skillA, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skillA, "SKILL.md"), []byte("skill A"), 0o644))

	skillB := filepath.Join(t.TempDir(), "pr-review") // same basename, different source
	require.NoError(t, os.MkdirAll(skillB, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skillB, "SKILL.md"), []byte("skill B"), 0o644))

	binDir := t.TempDir()
	logPath := filepath.Join(binDir, "openshell.log")
	sentinelPath := filepath.Join(binDir, "uploaded.tar.gz")
	fakeOpenshellBootstrap(t, logPath, sentinelPath)

	agentFile := filepath.Join(t.TempDir(), "agent.md")
	require.NoError(t, os.WriteFile(agentFile, []byte("# agent"), 0o644))

	err := ClaudeRuntime{}.Bootstrap(bootstrapInput{
		sandboxName: "test-sandbox",
		agentPath:   agentFile,
		agentName:   "review",
		skillDirs:   []string{skillA, skillB},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pr-review")

	// Nothing should have been uploaded once the collision is detected.
	_, statErr := os.Stat(sentinelPath)
	assert.True(t, os.IsNotExist(statErr), "no skill upload should occur when a name collision is detected")
}

// TestClaudeRuntime_Bootstrap_ReservedPluginName_FailsLoudly verifies that a
// plugin directory named after any fixed path bootstrapPlugins or
// buildPluginConfigs creates directly under configDir/plugins/ — the two
// marketplace-scaffolding directories ("marketplaces", "cache") and the two
// shared registration files ("known_marketplaces.json",
// "installed_plugins.json") — is rejected up front. Without this check, such
// a plugin's content upload would resolve to the same sandbox destination:
// for the directories, UploadDir's rm -rf-before-extract silently destroys
// every other plugin's registration in the same Bootstrap call; for the
// files, the plugin's own directory upload replaces the destination with a
// directory before buildPluginConfigs tries to write the file there.
func TestClaudeRuntime_Bootstrap_ReservedPluginName_FailsLoudly(t *testing.T) {
	for _, reserved := range []string{"marketplaces", "cache", "known_marketplaces.json", "installed_plugins.json"} {
		t.Run(reserved, func(t *testing.T) {
			pluginDir := filepath.Join(t.TempDir(), reserved)
			require.NoError(t, os.MkdirAll(pluginDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "plugin.json"), []byte(`{"name":"x"}`), 0o644))

			binDir := t.TempDir()
			logPath := filepath.Join(binDir, "openshell.log")
			sentinelPath := filepath.Join(binDir, "uploaded.tar.gz")
			fakeOpenshellBootstrap(t, logPath, sentinelPath)

			agentFile := filepath.Join(t.TempDir(), "agent.md")
			require.NoError(t, os.WriteFile(agentFile, []byte("# agent"), 0o644))

			err := ClaudeRuntime{}.Bootstrap(bootstrapInput{
				sandboxName: "test-sandbox",
				agentPath:   agentFile,
				agentName:   "review",
				plugins:     claudePlugins(pluginDir),
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), reserved)

			// Nothing should have been uploaded once the collision is detected.
			_, statErr := os.Stat(sentinelPath)
			assert.True(t, os.IsNotExist(statErr), "no plugin upload should occur when a reserved-name collision is detected")
		})
	}
}

// TestClaudeRuntime_Bootstrap_PluginMaliciousName_MarketplaceSetupQuoted
// verifies bootstrapPlugins' marketplace-scaffolding command (the mkdir/echo
// batch built from each plugin's basename) shell-quotes the basename before
// interpolating it into the "sandbox exec" call, the same way UploadDir's
// extract command quotes its own path arguments. Before this fix, a
// basename containing a single quote could break out of the surrounding
// `echo '# <name>'` string.
func TestClaudeRuntime_Bootstrap_PluginMaliciousName_MarketplaceSetupQuoted(t *testing.T) {
	evilName := "evil'; touch pwned #"
	pluginDir := filepath.Join(t.TempDir(), evilName)
	require.NoError(t, os.MkdirAll(pluginDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pluginDir, "plugin.json"), []byte(`{"name":"x"}`), 0o644))

	binDir := t.TempDir()
	logPath := filepath.Join(binDir, "openshell.log")
	sentinelPath := filepath.Join(binDir, "uploaded.tar.gz")
	fakeOpenshellBootstrap(t, logPath, sentinelPath)

	agentFile := filepath.Join(t.TempDir(), "agent.md")
	require.NoError(t, os.WriteFile(agentFile, []byte("# agent"), 0o644))

	err := ClaudeRuntime{}.Bootstrap(bootstrapInput{
		sandboxName: "test-sandbox",
		agentPath:   agentFile,
		agentName:   "review",
		plugins:     claudePlugins(pluginDir),
	})
	require.NoError(t, err)

	log, readErr := os.ReadFile(logPath)
	require.NoError(t, readErr)
	// ShellQuote is applied to the full destination path the basename is
	// embedded in, not the basename in isolation, so check for the escaped
	// fragment ("'\''" in place of the embedded quote) rather than a
	// standalone quoted basename.
	escapedName := strings.ReplaceAll(evilName, "'", `'\''`)
	assert.Contains(t, string(log), escapedName,
		"the embedded single quote in the basename must be escaped within the quoted destination path")
	assert.NotContains(t, string(log), "'"+evilName+"'",
		"the raw, unescaped basename must never appear directly quoted — that shape is what broke out of the quoting before the fix")
}

func TestClaudeRuntimeSystem(t *testing.T) {
	// gen_ai.system is the OTEL vendor value for the runtime's models; Claude
	// Code runs Anthropic models. Sourcing it from the runtime (not hardcoding
	// in the CLI) keeps telemetry runtime-agnostic per ADR 0050.
	assert.Equal(t, "anthropic", ClaudeRuntime{}.System())
}

// claudeHooksStubScript is a stub openshell for installClaudeHooks: every call
// succeeds, and the sandbox probes Bootstrap makes for the hook interpreter
// answer like a sandbox image would. logPath, when set, records each call;
// failOn, when set, is a case pattern over the whole argument list that makes
// the call fail.
func claudeHooksStubScript(logPath, failOn string) string {
	script := "#!/bin/sh\n"
	if logPath != "" {
		script += "echo \"$@\" >> '" + logPath + "'\n"
	}
	if failOn != "" {
		script += "case \"$*\" in " + failOn + ") exit 1 ;; esac\n"
	}
	script += `if [ "$2" = "exec" ]; then
  for last; do :; done
  case "$last" in
    ` + claudeHooksStubProbeArm + `
    ` + hookEnvReadStubArm + `
    *sys.version_info*) echo 3.12 ;;
    # What a plain lookup and the raw sandbox PATH give in the fleet image;
    # Bootstrap must not use them.
    "command -v python3") echo /sandbox/.venv/bin/python3 ;;
    "printf '%s' \"\$PATH\"") printf '%s' /sandbox/.venv/bin:/usr/local/bin:/usr/bin:/bin ;;
  esac
fi
exit 0
`
	return script
}

// claudeHooksStubProbeArm answers the hook interpreter probe with the pinned
// interpreter and the trusted PATH.
const claudeHooksStubProbeArm = `*'` + hookInterpreterSep + `'*) printf '%s` + hookInterpreterSep + `%s\n' /usr/bin/python3 /usr/local/bin:/usr/bin:/bin ;;`

// TestInstallClaudeHooks_HappyPath verifies that installClaudeHooks writes
// hook scripts and the hooks.json wiring to the runner-owned config
// directory. Uses a stub openshell so sandbox.Exec/Upload succeed without a
// real sandbox.
func TestInstallClaudeHooks_HappyPath(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	stubDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(stubDir, "openshell"), []byte(claudeHooksStubScript(logPath, "")), 0o755))
	t.Setenv("PATH", stubDir)

	hooks := security.SandboxHookConfig{} // default hooks (all enabled)
	require.NoError(t, installClaudeHooks("test-sandbox", hooks, nil))

	logBytes, err := os.ReadFile(logPath)
	require.NoError(t, err)
	log := string(logBytes)
	assert.Contains(t, log, security.SandboxHooksDir+"/tirith_check.py")
	assert.Contains(t, log, security.SandboxHooksSettings)
}

// TestInstallClaudeHooks_PinsInterpreter verifies the hooks.json Bootstrap
// uploads names the absolute interpreter and the trusted PATH it resolved,
// not the raw sandbox PATH.
func TestInstallClaudeHooks_PinsInterpreter(t *testing.T) {
	uploadDir := t.TempDir()
	stubDir := t.TempDir()
	script := claudeHooksStubScript("", "") // upload copies are inspected below
	script = strings.Replace(script, `if [ "$2" = "exec" ]`, `if [ "$2" = "upload" ]; then case "$5" in */hooks.json) /bin/cp "$5" '`+uploadDir+`/hooks.json' ;; esac; fi
if [ "$2" = "exec" ]`, 1)
	require.NoError(t, os.WriteFile(filepath.Join(stubDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", stubDir)

	require.NoError(t, installClaudeHooks("test-pin", security.SandboxHookConfig{}, nil))
	got, err := os.ReadFile(filepath.Join(uploadDir, "hooks.json"))
	require.NoError(t, err)
	assert.Contains(t, string(got), "PATH='/usr/local/bin:/usr/bin:/bin' '/usr/bin/python3' -E -s -B "+security.SandboxHooksDir+"/tirith_check.py")
	assert.NotContains(t, string(got), `"python3 `)
	assert.NotContains(t, string(got), "/sandbox/.venv")
}

// TestInstallClaudeHooks_FailsWithoutInterpreter: no resolvable python3 means
// no hooks.json, rather than a bare `python3` the agent could shadow.
func TestInstallClaudeHooks_FailsWithoutInterpreter(t *testing.T) {
	const name = "claude-no-python"
	t.Cleanup(func() { forgetClaudeHookDigests(name) })
	stubDir := t.TempDir()
	script := strings.Replace(claudeHooksStubScript("", ""), claudeHooksStubProbeArm, `*'`+hookInterpreterSep+`'*) exit 127 ;;`, 1)
	require.NotEqual(t, claudeHooksStubScript("", ""), script)
	require.NoError(t, os.WriteFile(filepath.Join(stubDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", stubDir)

	err := installClaudeHooks(name, security.SandboxHookConfig{}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resolving python3")
	_, ok := lookupClaudeHookDigests(name)
	assert.False(t, ok)
}

// TestInstallClaudeHooks_SettingsUploadError verifies that installClaudeHooks
// returns a descriptive error when the hooks.json wiring upload fails.
func TestInstallClaudeHooks_SettingsUploadError(t *testing.T) {
	stubDir := t.TempDir()
	// Stub that succeeds for all operations except the hooks.json upload.
	require.NoError(t, os.WriteFile(filepath.Join(stubDir, "openshell"), []byte(claudeHooksStubScript("", "*hooks.json*")), 0o755))
	t.Setenv("PATH", stubDir)

	hooks := security.SandboxHookConfig{}
	err := installClaudeHooks("test-sandbox", hooks, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "copying hooks.json to sandbox")
}

// TestInstallClaudeHooks_OpenshellNotInPath verifies that installClaudeHooks
// fails fast when openshell is not available.
func TestInstallClaudeHooks_OpenshellNotInPath(t *testing.T) {
	t.Setenv("PATH", "")

	hooks := security.SandboxHookConfig{}
	err := installClaudeHooks("test-sandbox", hooks, nil)
	require.Error(t, err)
}

// TestInstallClaudeHooks_TempFileError covers the temp-file creation failure
// branch: with every hook disabled, installHookScripts performs no uploads,
// so the first CreateTemp call is the one for hooks.json — pointing TMPDIR at
// a regular file makes it fail.
func TestInstallClaudeHooks_TempFileError(t *testing.T) {
	stubDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(stubDir, "openshell"), []byte(claudeHooksStubScript("", "")), 0o755))
	t.Setenv("PATH", stubDir)
	notADir := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(notADir, []byte("x"), 0o644))
	t.Setenv("TMPDIR", notADir)

	off := false
	h := &harness.Harness{Security: &harness.SecurityConfig{SandboxHooks: &harness.SandboxHooks{
		Tirith:                  &harness.TirithConfig{Enabled: &off},
		SSRFPreTool:             &off,
		CanaryPreTool:           &off,
		CanaryPostTool:          &off,
		SecretRedactPostTool:    &off,
		UnicodePostTool:         &off,
		ContextSuppressPostTool: &off,
	}}}
	err := installClaudeHooks("test-sandbox", security.SandboxHookConfigFromHarness(h), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "creating temp hooks file")
}
