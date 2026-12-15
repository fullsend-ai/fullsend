package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
)

const legacyJiraTrackerYAML = `tracker:
  jira:
    base_url: https://example.atlassian.net
    project: PROJ
`

// TestRootCommand_LegacyTrackerWarningOnStderr runs a read-only command
// with machine-readable output (lint --format json) on a configuration
// with a legacy tracker block: the warning goes to stderr once, and stdout
// stays one JSON document.
func TestRootCommand_LegacyTrackerWarningOnStderr(t *testing.T) {
	t.Cleanup(func() { config.SetLegacyTrackerWarningOutput(nil) })
	stubLintGitHubToken(t, "test-token")
	dir := t.TempDir()
	cfg := `version: "1"
agents:
  - name: my-agent
    source: harness/my-agent.yaml
` + legacyJiraTrackerYAML
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfg), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	writeLintAgentFixture(t, dir, "my-agent")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "harness", "my-agent.yaml"),
		[]byte("role: triage\nagent: agents/my-agent.md\npolicy: policies/base.yaml\n"), 0o644))

	stdout, stderr, err := executeLintStreams(newRootCmd(), []string{"lint", "--fullsend-dir", dir, "--format", "json"})
	require.NoError(t, err)

	assert.Equal(t, 1, strings.Count(stderr, "warning:"), "one legacy tracker warning: %s", stderr)
	assert.Contains(t, stderr, filepath.Join(dir, "config.yaml")+" sets tracker.jira, the deprecated legacy tracker configuration")
	assert.Contains(t, stderr, `"fullsend repos migrate-tracker"`)
	assert.NotContains(t, stdout, "tracker.jira", "the warning never reaches stdout")
	report := parseLintJSON(t, stdout)
	assert.True(t, report.Success, "the legacy configuration still works")

	data, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	assert.Equal(t, cfg, string(data), "the command does not rewrite the configuration")
}

func TestWarnSetupLegacyTracker(t *testing.T) {
	githubTracker := "tracker:\n  github:\n    allowed_targets:\n      repos: [acme/api]\n"
	parse := func(t *testing.T, overlay, base string) config.PerRepoConfigReader {
		t.Helper()
		var baseData []byte
		if base != "" {
			baseData = []byte(base)
		}
		r, err := config.ParsePerRepoConfigWriterLayered([]byte(overlay), baseData)
		require.NoError(t, err)
		return r
	}
	for name, tc := range map[string]struct {
		presetData   string
		existing     func(t *testing.T) config.PerRepoConfigReader
		existingBase string
		source       string
		want         []string
		notWant      []string
		empty        bool
	}{
		"installed overlay and base": {
			existing:     func(t *testing.T) config.PerRepoConfigReader { return parse(t, githubTracker, legacyJiraTrackerYAML) },
			existingBase: legacyJiraTrackerYAML,
			want: []string{
				"acme/widget:.fullsend/config.yaml sets tracker.github",
				"acme/widget:.fullsend/config.base.yaml sets tracker.jira",
				"does not rewrite presets",
			},
		},
		"installed base without overlay": {
			existingBase: legacyJiraTrackerYAML,
			want:         []string{"acme/widget:.fullsend/config.base.yaml sets tracker.jira"},
		},
		"setup preset": {
			presetData: legacyJiraTrackerYAML,
			want:       []string{"preset ./preset.yaml sets tracker.jira"},
		},
		"canonical installed config": {
			existing: func(t *testing.T) config.PerRepoConfigReader {
				return parse(t, "connections:\n  vault:\n    kind: vault\n    vault_address: https://vault.example.com\n", "")
			},
			empty: true,
		},
		"first install": {empty: true},
		"setup preset URL hides credentials": {
			presetData: legacyJiraTrackerYAML,
			source:     "https://user:pw@example.com/preset.yaml?token=SECRET#frag",
			want:       []string{"preset https://example.com/preset.yaml sets tracker.jira"},
			notWant:    []string{"SECRET", "user", "pw@", "frag"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			config.SetLegacyTrackerWarningOutput(&buf)
			t.Cleanup(func() { config.SetLegacyTrackerWarningOutput(nil) })
			var existing config.PerRepoConfigReader
			if tc.existing != nil {
				existing = tc.existing(t)
			}
			var presetData, existingBase []byte
			if tc.presetData != "" {
				presetData = []byte(tc.presetData)
			}
			if tc.existingBase != "" {
				existingBase = []byte(tc.existingBase)
			}

			source := tc.source
			if source == "" {
				source = "./preset.yaml"
			}
			warnSetupLegacyTracker("acme", "widget", source, presetData, existing, existingBase)

			if tc.empty {
				assert.Empty(t, buf.String())
				return
			}
			for _, w := range tc.want {
				assert.Contains(t, buf.String(), w)
			}
			for _, w := range tc.notWant {
				assert.NotContains(t, buf.String(), w)
			}
		})
	}
}
