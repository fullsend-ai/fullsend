package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// TestLoadConfig_KeepHistoryKeyToleratedAfterRemoval pins #9517's third
// criterion for a repository's own config.yaml: the keep_history setting
// no longer exists, and a config.yaml that still sets the key keeps
// loading — the layered loader ignores keys it does not know, so
// upgrading does not break an existing file. The removal is stated in the
// changelog; managed configuration overlays are held to the stricter
// contract pinned below.
func TestLoadConfig_KeepHistoryKeyToleratedAfterRemoval(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"),
		[]byte("version: \"1\"\nkeep_history: false\n"), 0o644))

	reader, err := LoadConfig(dir, LoadOpts{})
	require.NoError(t, err,
		"a config.yaml that still sets the removed keep_history key must load; the key is ignored")
	assert.Equal(t, "1", reader.ConfigVersion(), "the rest of the file still applies")
}

// TestManagedConfig_KeepHistoryKeyRejectedAfterRemoval pins the managed
// side of #9517's third criterion: managed configuration layers are
// strictly validated against the per-repo config's fields, so an overlay
// that still sets the removed keep_history key is rejected with the
// unknown-field error naming it, instead of silently drifting apart from
// what fullsend writes back.
func TestManagedConfig_KeepHistoryKeyRejectedAfterRemoval(t *testing.T) {
	var overlay ManagedConfig
	err := yaml.Unmarshal([]byte("keep_history: false\n"), &overlay)
	require.Error(t, err, "a managed overlay that still sets keep_history must be rejected")
	assert.Contains(t, err.Error(), `unknown field "keep_history"`)
}
