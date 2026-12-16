package repos

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
)

// captureRepoLegacyTrackerWarnings routes legacy tracker warnings to a
// buffer for the rest of the test. The output is process-wide, so tests
// that use it must not run in parallel.
func captureRepoLegacyTrackerWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	config.SetLegacyTrackerWarningOutput(&buf)
	t.Cleanup(func() { config.SetLegacyTrackerWarningOutput(nil) })
	return &buf
}

func TestLoadManifest_WarnsAboutLegacyTrackerLayers(t *testing.T) {
	const manifest = `version: 1
defaults:
  config:
    tracker:
      github:
        allowed_targets:
          orgs: [acme]
github:
  config:
    connections:
      vault:
        kind: vault
        vault_address: https://vault.example.com
  repos:
    - name: acme/api
      config:
        tracker:
          jira:
            base_url: https://example.atlassian.net
            project: PROJ
    - name: "acme/*"
      config:
        runtime: claude
`
	buf := captureRepoLegacyTrackerWarnings(t)
	path := filepath.Join(t.TempDir(), "repos.yaml")
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0o600))

	m, err := LoadManifest(context.Background(), path)
	require.NoError(t, err)

	out := buf.String()
	assert.Equal(t, 2, strings.Count(out, "warning:"), "one warning per legacy layer: %s", out)
	assert.Contains(t, out, path+" (defaults.config) sets tracker.github")
	assert.Contains(t, out, path+` (github.repos["acme/api"].config) sets tracker.jira`)
	assert.Contains(t, out, `run "fullsend repos migrate-tracker -f `+path+`" to preview the migration, then add --write to apply it`)
	assert.NotContains(t, out, "github.config)", "a Vault-only layer is not legacy configuration")
	assert.NotContains(t, out, `"acme/*"`, "a layer without tracker is not reported")

	// Loading does not change the manifest or its legacy settings.
	assert.Equal(t, config.TrackingProviderGitHub, m.Defaults.Config.Writer().IssueTracking().Provider())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, manifest, string(data))

	// A second load in the same process does not repeat the warnings.
	_, err = LoadManifest(context.Background(), path)
	require.NoError(t, err)
	assert.Equal(t, out, buf.String())
}

func TestLoadManifest_CanonicalConfigDoesNotWarn(t *testing.T) {
	const manifest = `version: 1
defaults:
  config:
    connections:
      jira:
        kind: jira
        base_url: https://example.atlassian.net
    entity_sources:
      jira:
        connection: jira
        projects: [PROJ]
        query: ''
github:
  repos:
    - name: acme/api
`
	buf := captureRepoLegacyTrackerWarnings(t)
	path := filepath.Join(t.TempDir(), "repos.yaml")
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0o600))
	_, err := LoadManifest(context.Background(), path)
	require.NoError(t, err)
	assert.Empty(t, buf.String())
}

func TestLoadManifest_RemoteLegacyTrackerWarning(t *testing.T) {
	const manifest = "version: 1\ndefaults:\n  config:\n    tracker:\n      github: {}\n"
	orig := manifestFetcher
	manifestFetcher = func(context.Context, string, bool) ([]byte, error) { return []byte(manifest), nil }
	t.Cleanup(func() { manifestFetcher = orig })

	buf := captureRepoLegacyTrackerWarnings(t)
	_, err := LoadManifest(context.Background(), "https://user:secret@example.com/repos.yaml?token=secret")
	require.NoError(t, err)

	out := buf.String()
	assert.Contains(t, out, "https://example.com/repos.yaml (defaults.config) sets tracker.github")
	assert.Contains(t, out, "run it on a local copy of the manifest source")
	assert.NotContains(t, out, "secret", "credentials in the URL are not echoed")
}

func TestPresetCache_WarnsAboutLegacyTracker(t *testing.T) {
	const presetYAML = "version: \"1\"\ntracker:\n  jira:\n    base_url: https://example.atlassian.net\n    project: PROJ\n"
	buf := captureRepoLegacyTrackerWarnings(t)
	path := writePresetFile(t, presetYAML)
	store := newPresetCache()

	_, err := store.Load(context.Background(), path, sha256Hex(presetYAML))
	require.NoError(t, err)
	_, err = newPresetCache().Load(context.Background(), path, sha256Hex(presetYAML))
	require.NoError(t, err)

	out := buf.String()
	assert.Equal(t, 1, strings.Count(out, "warning:"), "one warning per preset: %s", out)
	assert.Contains(t, out, "config_base preset "+path+" sets tracker.jira")
	assert.Contains(t, out, "does not rewrite presets")
}

func TestPresetCache_PresetWithoutTrackerDoesNotWarn(t *testing.T) {
	buf := captureRepoLegacyTrackerWarnings(t)
	path := writePresetFile(t, testPresetYAML)
	_, err := newPresetCache().Load(context.Background(), path, sha256Hex(testPresetYAML))
	require.NoError(t, err)
	assert.Empty(t, buf.String())
}

func TestValidateInstalled_WarnsAboutLegacyTracker(t *testing.T) {
	const legacy = "tracker:\n  jira:\n    base_url: https://example.atlassian.net\n    project: PROJ\n"
	const canonical = "connections:\n  vault:\n    kind: vault\n    vault_address: https://vault.example.com\n"

	t.Run("installed overlay and base", func(t *testing.T) {
		buf := captureRepoLegacyTrackerWarnings(t)
		require.NoError(t, validateInstalledOverlay("acme", "api", []byte(legacy), "github"))
		require.NoError(t, validateInstalledBase("acme", "api", []byte(legacy)))

		out := buf.String()
		assert.Contains(t, out, "acme/api:.fullsend/config.yaml sets tracker.jira")
		assert.Contains(t, out, "acme/api:.fullsend/config.base.yaml sets tracker.jira")
		assert.Contains(t, out, "does not rewrite presets")
		assert.Equal(t, 2, strings.Count(out, "warning:"), out)

		// The same installed files are not reported again in this process.
		require.NoError(t, validateInstalledOverlay("acme", "api", []byte(legacy), "github"))
		require.NoError(t, validateInstalledBase("acme", "api", []byte(legacy)))
		assert.Equal(t, out, buf.String())
	})

	t.Run("canonical and empty files", func(t *testing.T) {
		buf := captureRepoLegacyTrackerWarnings(t)
		require.NoError(t, validateInstalledOverlay("acme", "api", []byte(canonical), "github"))
		require.NoError(t, validateInstalledBase("acme", "api", []byte(canonical)))
		require.NoError(t, validateInstalledOverlay("acme", "api", nil, "github"))
		require.NoError(t, validateInstalledBase("acme", "api", nil))
		assert.Empty(t, buf.String())
	})

	t.Run("invalid files fail without a warning", func(t *testing.T) {
		buf := captureRepoLegacyTrackerWarnings(t)
		assert.Error(t, validateInstalledOverlay("acme", "api", []byte("not: [valid"), "github"))
		assert.Empty(t, buf.String())
	})
}
