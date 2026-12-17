package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func runReposMigrateTracker(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newReposCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(append([]string{"migrate-tracker"}, args...))
	err := cmd.Execute()
	return out.String(), err
}

func writeMigrateManifest(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "repos.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func TestReposMigrateTrackerCmd_PreviewThenWrite(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  config:
    tracker:
      github: {}
  repos:
    - name: acme/api
`
	path := writeMigrateManifest(t, manifest)

	out, err := runReposMigrateTracker(t, "-f", path)
	require.NoError(t, err)
	assert.Contains(t, out, "Tracker settings to migrate in "+path)
	assert.Contains(t, out, "  github.config\n    remove:\n      tracker:\n        github:\n")
	assert.Contains(t, out, "    add:\n      connections:\n        github: {}\n")
	assert.Contains(t, out, "Preview only")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, manifest, string(data))

	out, err = runReposMigrateTracker(t, "-f", path, "--write")
	require.NoError(t, err)
	assert.Contains(t, out, "Migrated 1 config layer(s) in "+path)
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, `version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  config:
    connections:
      github: {}
  repos:
    - name: acme/api
`, string(data))

	out, err = runReposMigrateTracker(t, "-f", path, "--write")
	require.NoError(t, err)
	assert.Contains(t, out, "has no legacy tracker settings; nothing to migrate")
}

func TestReposMigrateTrackerCmd_MigratesJiraPolling(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  config:
    tracker:
      jira:
        base_url: https://acme.atlassian.net
        project: PROJ
        poll:
          enabled: true
  repos:
    - name: acme/api
`
	path := writeMigrateManifest(t, manifest)
	out, err := runReposMigrateTracker(t, "-f", path)
	require.NoError(t, err)
	assert.Contains(t, out, "entity_sources:\n        jira:\n")
	assert.Contains(t, out, "Preview only")

	out, err = runReposMigrateTracker(t, "-f", path, "--write")
	require.NoError(t, err)
	assert.Contains(t, out, "Migrated 1 config layer(s) in "+path)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "tracker:")
	assert.Contains(t, string(data), "entity_sources:")
	assert.NotContains(t, string(data), "entities")
}

func TestReposMigrateTrackerCmd_RefusalExitsNonZero(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  config:
    tracker:
      jira:
        base_url: https://acme.atlassian.net
        project: PROJ
  repos:
    - name: acme/api
      config:
        agents:
          - name: triage
            harness:
              overlays:
                - when: 'has(config.tracker) && has(config.tracker.jira)'
                  env:
                    sandbox:
                      X: y
`
	path := writeMigrateManifest(t, manifest)
	out, err := runReposMigrateTracker(t, "-f", path, "--write")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tracker migration refused")
	assert.Contains(t, out, "entity_sources:\n        jira:\n")
	assert.Contains(t, out, "Migration refused; "+path+" was not changed:")
	assert.Contains(t, out, `agents "triage" reference config.tracker`)
	assert.Contains(t, out, `event.source.system == "jira"`)
	data, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	assert.Equal(t, manifest, string(data))
}

func TestReposMigrateTrackerCmd_UntranslatableLayerIsNotEchoed(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
  config:
    tracker:
      jira:
        allowed_targets:
          projects: [PROJ]
`
	path := writeMigrateManifest(t, manifest)
	out, err := runReposMigrateTracker(t, "-f", path)
	require.Error(t, err)
	assert.Contains(t, out, "  defaults.config\n    no explicit equivalent (see below)\n")
	assert.Contains(t, out, "defaults.config.tracker: tracker.jira sets no base_url or project")
}

func TestReposMigrateTrackerCmd_InvalidManifest(t *testing.T) {
	_, err := runReposMigrateTracker(t, "-f", filepath.Join(t.TempDir(), "missing.yaml"))
	assert.ErrorContains(t, err, "does not exist")
}
