package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureLegacyTrackerWarnings routes legacy tracker warnings to a buffer
// for the rest of the test. The output is process-wide, so tests that use
// it must not run in parallel.
func captureLegacyTrackerWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	SetLegacyTrackerWarningOutput(&buf)
	t.Cleanup(func() { SetLegacyTrackerWarningOutput(nil) })
	return &buf
}

// writeConfigDir writes the non-empty layers to a new per-repo config
// directory and returns it.
func writeConfigDir(t *testing.T, overlay, base string) string {
	t.Helper()
	dir := t.TempDir()
	if overlay != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, OverlayConfigFile), []byte(overlay), 0o600))
	}
	if base != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, BaseConfigFile), []byte(base), 0o600))
	}
	return dir
}

const (
	canonicalJira = "connections:\n  jira:\n    kind: jira\n    base_url: https://example.atlassian.net\n" +
		"entity_sources:\n  jira:\n    connection: jira\n    projects: [PROJ]\n    query: ''\n"
	vaultOnly = "connections:\n  vault:\n    kind: vault\n    vault_address: https://vault.example.com\n"
)

func TestLoadConfig_WarnsAboutLegacyTracker(t *testing.T) {
	buf := captureLegacyTrackerWarnings(t)
	dir := writeConfigDir(t, enabledLegacyJira, "")
	before, err := os.ReadFile(filepath.Join(dir, OverlayConfigFile))
	require.NoError(t, err)

	cfg, err := LoadConfig(dir, LoadOpts{})
	require.NoError(t, err)

	out := buf.String()
	assert.Equal(t, 1, strings.Count(out, "warning:"), "one warning for one legacy definition: %s", out)
	assert.Contains(t, out, filepath.Join(dir, OverlayConfigFile)+" sets tracker.jira, the deprecated legacy tracker configuration")
	assert.Contains(t, out, "move it to connections.jira (and entity_sources.jira for its project)")
	assert.Contains(t, out, `"fullsend repos migrate-tracker"`, "the warning names the migration command")

	// The legacy setting keeps working and nothing is rewritten.
	pr, ok := cfg.(PerRepoConfigReader)
	require.True(t, ok)
	assert.Equal(t, TrackingProviderJira, pr.IssueTracking().Provider())
	ec, err := ResolveEntityConfig(pr, nil)
	require.NoError(t, err)
	assert.Equal(t, EntryTranslated, ec.Connections[ConnectionKindJira].Origin)
	after, err := os.ReadFile(filepath.Join(dir, OverlayConfigFile))
	require.NoError(t, err)
	assert.Equal(t, before, after, "loading never rewrites the file")

	// A later load in the same process does not repeat the warning.
	_, err = LoadConfigWriter(dir, LoadOpts{})
	require.NoError(t, err)
	assert.Equal(t, out, buf.String(), "the warning is written once per process")
}

func TestLoadConfig_LegacyTrackerLayers(t *testing.T) {
	githubTracker := "tracker:\n  github:\n    allowed_targets:\n      repos: [acme/api]\n"
	for name, tc := range map[string]struct {
		overlay, base string
		want          []string
		notWant       []string
	}{
		"base only": {
			base: enabledLegacyJira,
			want: []string{BaseConfigFile + " sets tracker.jira", "does not rewrite presets"},
			notWant: []string{
				OverlayConfigFile + " sets",
			},
		},
		"overlay replaces the base block": {
			overlay: githubTracker, base: enabledLegacyJira,
			want: []string{
				OverlayConfigFile + " sets tracker.github", "move it to connections.github:",
				BaseConfigFile + " sets tracker.jira",
			},
		},
		"canonical configuration":    {overlay: canonicalJira, notWant: []string{"warning:"}},
		"vault-only connections":     {overlay: vaultOnly, notWant: []string{"warning:"}},
		"no configuration file":      {notWant: []string{"warning:"}},
		"vault next to legacy block": {overlay: githubTracker + vaultOnly, want: []string{OverlayConfigFile + " sets tracker.github"}},
	} {
		t.Run(name, func(t *testing.T) {
			buf := captureLegacyTrackerWarnings(t)
			dir := writeConfigDir(t, tc.overlay, tc.base)
			cfg, err := LoadConfig(dir, LoadOpts{MissingOK: true})
			require.NoError(t, err)
			for _, w := range tc.want {
				assert.Contains(t, buf.String(), w)
			}
			for _, w := range tc.notWant {
				assert.NotContains(t, buf.String(), w)
			}
			// Vault-only connections do not conflict with tracker.
			if pr, ok := cfg.(PerRepoConfigReader); ok {
				_, err := ResolveEntityConfig(pr, nil)
				assert.NoError(t, err)
			}
		})
	}
}

func TestLoadConfig_LegacyTrackerMixedWithEntityConfig(t *testing.T) {
	buf := captureLegacyTrackerWarnings(t)
	// The conflicting values come from different layers.
	dir := writeConfigDir(t, enabledLegacyJira, canonicalJira)

	cfg, err := LoadConfigWriter(dir, LoadOpts{})
	require.NoError(t, err, "loading reports the conflict through validation, not as a load failure")
	assert.Contains(t, buf.String(), OverlayConfigFile+" sets tracker.jira")

	err = cfg.(PerRepoConfigWriter).Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tracker.jira cannot be combined with entity-source configuration")
	assert.Contains(t, err.Error(), "move the tracker.jira settings to connections.jira")
	assert.Contains(t, err.Error(), `"fullsend repos migrate-tracker" previews the move`)
}

func TestLegacyTrackerWarning_DisabledByDefault(t *testing.T) {
	SetLegacyTrackerWarningOutput(nil)
	dir := writeConfigDir(t, enabledLegacyJira, "")
	_, err := LoadConfig(dir, LoadOpts{})
	require.NoError(t, err, "a load without a diagnostic stream still succeeds")

	// Setting the stream afterwards starts a fresh once-per-process set.
	buf := captureLegacyTrackerWarnings(t)
	_, err = LoadConfig(dir, LoadOpts{})
	require.NoError(t, err)
	assert.Contains(t, buf.String(), "sets tracker.jira")
}

func TestLegacyTrackerWarning_Message(t *testing.T) {
	gitlab := &TrackingConfig{GitLab: &GitLabTrackingConfig{}}
	assert.Equal(t,
		"warning: repos.yaml (defaults.config) sets tracker.gitlab, the deprecated legacy tracker configuration. "+
			"It still works, but move it to connections.gitlab: "+
			`run "fullsend repos migrate-tracker -f repos.yaml" to preview the migration, then add --write to apply it.`+"\n",
		LegacyTrackerWarning("repos.yaml (defaults.config)", gitlab, ManifestTrackerMigrationStep("repos.yaml")))

	assert.Contains(t, LegacyTrackerWarning("x", &TrackingConfig{}, "step"),
		"x sets tracker, the deprecated legacy tracker configuration. It still works, but move it to connections and entity_sources: step.")
}

func TestWarnLegacyTracker_IgnoresUnsetBlocks(t *testing.T) {
	buf := captureLegacyTrackerWarnings(t)
	WarnLegacyTracker("x", nil, "step")
	WarnLegacyTrackerLayers(nil, LegacyTrackerLayer{Location: "y", NextStep: "step"})
	WarnLegacyTrackerLayers(NewEmptyPerRepoOverlay(), PerRepoTrackerLayers("a", "b")...)
	assert.Empty(t, buf.String())
}

func TestLegacyTrackerWarning_EscapesControlCharacters(t *testing.T) {
	gitlab := &TrackingConfig{GitLab: &GitLabTrackingConfig{}}
	msg := LegacyTrackerWarning("dir\nwarning: fake\r\x1b[31m/repos.yaml", gitlab,
		ManifestTrackerMigrationStep("a\nb\x1b]0;title\x07.yaml"))

	assert.Equal(t, 1, strings.Count(msg, "\n"), "the warning is one line: %q", msg)
	assert.True(t, strings.HasSuffix(msg, ".\n"))
	assert.NotContains(t, msg, "\r")
	assert.NotContains(t, msg, "\x1b")
	assert.NotContains(t, msg, "\x07")
	assert.Contains(t, msg, `dir\x0awarning: fake\x0d\x1b[31m/repos.yaml`)
	assert.Contains(t, msg, `a\x0ab\x1b]0;title\x07.yaml`)
}
