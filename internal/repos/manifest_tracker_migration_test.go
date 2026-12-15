package repos

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/preset"
)

const trackerMigrationSafeManifest = `# Fleet manifest — keep this header.
version: 1

defaults:
  inference:
    auth: vertex-wif
  config:
    runtime: claude # fleet runtime
    connections:
      vault:
        kind: vault
        vault_address: https://vault.example.com

github:
  config:
    tracker:
      github: {}
  repos:
    # The API service.
    - name: acme/api
      app_set: acme
      config:
        tracker:
          github:
            allowed_targets: {}
    - name: "acme/*"

gitlab:
  url: https://gitlab.example.com
  config:
    tracker:
      gitlab: {}
  repos:
    - name: group/project
`

// migrateTracker runs the migration on a manifest written to a temporary
// directory and returns its result, the manifest path, and the bytes
// before the run.
func migrateTracker(t *testing.T, content string, opts TrackerMigrationOptions) (*TrackerMigration, string, error) {
	t.Helper()
	path := writeSetManifest(t, content)
	if opts.LoadPreset == nil {
		opts.LoadPreset = func(context.Context, string, string) ([]byte, error) {
			t.Fatal("no preset is expected to be loaded")
			return nil, nil
		}
	}
	res, err := MigrateManifestTracker(context.Background(), path, opts)
	return res, path, err
}

func blockersText(res *TrackerMigration) string {
	return strings.Join(res.Blockers, "\n")
}

func TestMigrateManifestTracker_PreviewLeavesManifestByteIdentical(t *testing.T) {
	res, path, err := migrateTracker(t, trackerMigrationSafeManifest, TrackerMigrationOptions{})
	require.NoError(t, err)
	assert.Empty(t, res.Blockers)
	assert.False(t, res.Written)
	assert.Equal(t, trackerMigrationSafeManifest, readFile(t, path))

	var paths []string
	for _, l := range res.Layers {
		paths = append(paths, l.Path)
		require.NotNil(t, l.Replacement, l.Path)
	}
	assert.Equal(t, []string{"github.config", `github.repos["acme/api"].config`, "gitlab.config"}, paths)
	assert.Equal(t, "gitlab", res.Layers[2].Replacement.Provider)
}

func TestMigrateManifestTracker_WriteMigratesAndIsIdempotent(t *testing.T) {
	res, path, err := migrateTracker(t, trackerMigrationSafeManifest, TrackerMigrationOptions{Write: true})
	require.NoError(t, err)
	require.Empty(t, res.Blockers)
	assert.True(t, res.Written)

	got := readFile(t, path)
	assert.NotContains(t, got, "tracker")
	// Unrelated content, comments, and ordering are kept.
	for _, keep := range []string{"# Fleet manifest — keep this header.", "runtime: claude # fleet runtime", "# The API service.", "app_set: acme", "vault_address: https://vault.example.com", "url: https://gitlab.example.com"} {
		assert.Contains(t, got, keep)
	}

	m := loadSetManifest(t, path)
	for _, layer := range manifestLayers(m) {
		if layer.cfg.IsSet() {
			assert.Nil(t, layer.cfg.Writer().IssueTracking(), layer.path)
		}
	}
	assert.Contains(t, m.Defaults.Config.Writer().ConfigConnections(), "vault")
	assert.Contains(t, m.GitHub.Config.Writer().ConfigConnections(), "github")
	assert.Contains(t, m.GitHub.Repos[0].Config.Writer().ConfigConnections(), "github")
	assert.Contains(t, m.GitLab.Config.Writer().ConfigConnections(), "gitlab")
	assert.Empty(t, m.GitHub.Repos[0].Config.Writer().ConfigEntitySources())

	// A second run finds nothing to migrate and leaves the file alone.
	again, err := MigrateManifestTracker(context.Background(), path, TrackerMigrationOptions{Write: true})
	require.NoError(t, err)
	assert.Empty(t, again.Layers)
	assert.Empty(t, again.Blockers)
	assert.False(t, again.Written)
	assert.Equal(t, got, readFile(t, path))
}

func TestMigrateManifestTracker_WriteIsAtomicAndTouchesOnlyTheManifest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "repos.yaml")
	require.NoError(t, os.WriteFile(path, []byte(trackerMigrationSafeManifest), 0o600))
	workflow := filepath.Join(dir, ".github", "workflows", "fullsend.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(workflow), 0o755))
	require.NoError(t, os.WriteFile(workflow, []byte("on: push\n"), 0o644))
	link := filepath.Join(dir, "link.yaml")
	require.NoError(t, os.Symlink("repos.yaml", link))

	res, err := MigrateManifestTracker(context.Background(), link, TrackerMigrationOptions{Write: true})
	require.NoError(t, err)
	require.True(t, res.Written)

	// The symlink target is replaced in place, keeping its permissions.
	info, err := os.Lstat(link)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&os.ModeSymlink)
	info, err = os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	assert.NotContains(t, readFile(t, path), "tracker")

	// No temporary file is left behind and no other file is changed.
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.ElementsMatch(t, []string{".github", "link.yaml", "repos.yaml"}, names)
	assert.Equal(t, "on: push\n", readFile(t, workflow))
}

func TestMigrateManifestTracker_NoTrackerIsNoOp(t *testing.T) {
	const manifest = "version: 1\ndefaults:\n  inference:\n    auth: vertex-wif\ngithub:\n  repos:\n    - name: acme/api\n"
	res, path, err := migrateTracker(t, manifest, TrackerMigrationOptions{Write: true})
	require.NoError(t, err)
	assert.Empty(t, res.Layers)
	assert.Empty(t, res.Blockers)
	assert.False(t, res.Written)
	assert.Equal(t, manifest, readFile(t, path))
}

// assertRefused checks that a migration with --write was refused with a
// blocker containing want and that the manifest was not changed.
func assertRefused(t *testing.T, content string, opts TrackerMigrationOptions, want ...string) *TrackerMigration {
	t.Helper()
	opts.Write = true
	res, path, err := migrateTracker(t, content, opts)
	require.NoError(t, err)
	assert.False(t, res.Written)
	require.NotEmpty(t, res.Blockers)
	for _, w := range want {
		assert.Contains(t, blockersText(res), w)
	}
	assert.Equal(t, content, readFile(t, path), "a refused migration leaves the manifest byte-identical")
	return res
}

// effectiveTrackerBehaviors resolves the tracker-dependent behavior of every
// GitHub and GitLab repository entry of the manifest at path, keyed by
// forge and entry name.
func effectiveTrackerBehaviors(t *testing.T, path string) map[string]*trackerBehavior {
	t.Helper()
	m := loadSetManifest(t, path)
	out := map[string]*trackerBehavior{}
	for _, forgeName := range []string{ForgeGitHub, ForgeGitLab} {
		p := m.PlatformFor(forgeName)
		if p == nil {
			continue
		}
		for _, e := range p.Repos {
			owner, repo, _ := strings.Cut(e.Name, "/")
			b, err := trackerBehaviorOf(m.ResolveConfigForEntry(owner, repo, forgeName, e), nil)
			require.NoError(t, err, "%s %s", forgeName, e.Name)
			out[forgeName+" "+e.Name] = b
		}
	}
	return out
}

// assertMigrationPreservesBehavior migrates manifest and checks that: a
// preview reports the layers without writing; the written manifest keeps
// every repository's effective tracker behavior; and a second run changes
// nothing. It returns the effective behavior of each repository before the
// migration and the migrated manifest path.
func assertMigrationPreservesBehavior(t *testing.T, manifest string) (map[string]*trackerBehavior, string) {
	t.Helper()
	path := writeSetManifest(t, manifest)
	noPreset := func(context.Context, string, string) ([]byte, error) {
		t.Fatal("no preset is expected to be loaded")
		return nil, nil
	}
	before := effectiveTrackerBehaviors(t, path)

	preview, err := MigrateManifestTracker(context.Background(), path, TrackerMigrationOptions{LoadPreset: noPreset})
	require.NoError(t, err)
	require.Empty(t, preview.Blockers)
	require.NotEmpty(t, preview.Layers)
	assert.False(t, preview.Written)
	assert.Equal(t, manifest, readFile(t, path), "a preview does not write")

	res, err := MigrateManifestTracker(context.Background(), path, TrackerMigrationOptions{Write: true, LoadPreset: noPreset})
	require.NoError(t, err)
	require.Empty(t, res.Blockers)
	require.True(t, res.Written)
	migrated := readFile(t, path)
	assert.NotContains(t, migrated, "tracker")

	after := effectiveTrackerBehaviors(t, path)
	require.Len(t, after, len(before))
	for name, want := range before {
		assert.Empty(t, want.diff(after[name]), name)
	}

	again, err := MigrateManifestTracker(context.Background(), path, TrackerMigrationOptions{Write: true, LoadPreset: noPreset})
	require.NoError(t, err)
	assert.Empty(t, again.Layers)
	assert.Empty(t, again.Blockers)
	assert.False(t, again.Written)
	assert.Equal(t, migrated, readFile(t, path), "a rerun leaves the migrated manifest byte-identical")
	return before, path
}

func TestMigrateManifestTracker_MigratesGitHubCreationGrants(t *testing.T) {
	// Defaults, a forge-level override, repository overrides, and a glob.
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
  config:
    runtime: claude
    tracker:
      github:
        allowed_targets:
          orgs: [acme]
github:
  repos:
    - name: acme/inherits
    - name: acme/api
      config:
        tracker:
          github:
            allowed_targets:
              orgs: [acme-labs]
              repos: [other/repo, acme/tools]
    - name: "acme-labs/*"
      config:
        tracker:
          github:
            allowed_targets:
              repos: [acme-labs/shared]
    - name: acme/no-grants
      config:
        tracker:
          github: {}
`
	before, path := assertMigrationPreservesBehavior(t, manifest)
	grants := func(name string) config.ConnectionAllowedTargets {
		return before["github "+name].connections["github"].AllowedTargets
	}
	assert.Equal(t, config.ConnectionAllowedTargets{Orgs: []string{"acme"}}, grants("acme/inherits"))
	assert.Equal(t, config.ConnectionAllowedTargets{Orgs: []string{"acme-labs"}, Repos: []string{"other/repo", "acme/tools"}}, grants("acme/api"))
	assert.Equal(t, config.ConnectionAllowedTargets{Repos: []string{"acme-labs/shared"}}, grants("acme-labs/*"))
	assert.Equal(t, config.ConnectionAllowedTargets{}, grants("acme/no-grants"), "an empty override drops the inherited grants")

	m := loadSetManifest(t, path)
	assert.Contains(t, m.Defaults.Config.Writer().ConfigConnections(), "github")
	assert.Contains(t, m.GitHub.Repos[1].Config.Writer().ConfigConnections(), "github")
	assert.Equal(t, "claude", m.Defaults.Config.Writer().ConfigRuntime())
}

func TestMigrateManifestTracker_MigratesGitLabCreationGrants(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
gitlab:
  url: https://gitlab.example.com
  config:
    tracker:
      gitlab:
        allowed_targets:
          groups: [platform/tools]
          repos: [platform/shared]
  repos:
    - name: platform/inherits
    - name: platform/api
      config:
        tracker:
          gitlab:
            allowed_targets:
              groups: [platform/other]
    - name: "platform/*"
`
	before, _ := assertMigrationPreservesBehavior(t, manifest)
	assert.Equal(t, config.ConnectionAllowedTargets{Groups: []string{"platform/tools"}, Repos: []string{"platform/shared"}},
		before["gitlab platform/inherits"].connections["gitlab"].AllowedTargets)
	assert.Equal(t, config.ConnectionAllowedTargets{Groups: []string{"platform/other"}},
		before["gitlab platform/api"].connections["gitlab"].AllowedTargets)
}

const trackerMigrationJiraManifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  config:
    tracker:
      jira:
        base_url: https://acme.atlassian.net
        project: PROJ
        run_label: fullsend
        poll:
          enabled: true
          query: 'labels = fullsend'
  repos:
    - name: acme/api
`

func TestMigrateManifestTracker_MigratesJiraPollingWithoutBindings(t *testing.T) {
	before, path := assertMigrationPreservesBehavior(t, trackerMigrationJiraManifest)
	b := before["github acme/api"]
	assert.True(t, b.jiraPollingEnabled)
	assert.Equal(t, []string{"PROJ"}, b.connections["jira"].AllowedTargets.Projects, "the primary project stays an implicit grant")
	assert.Equal(t, "fullsend", b.connections["jira"].JiraAgentStartLabel)
	assert.Equal(t, "PROJ", b.commandProject)

	m := loadSetManifest(t, path)
	w := m.GitHub.Config.Writer()
	assert.Nil(t, w.IssueTracking())
	conn := w.ConfigConnections()["jira"]
	assert.Equal(t, "https://acme.atlassian.net", conn.BaseURL)
	assert.Equal(t, "fullsend", conn.JiraAgentStartLabel)
	src := w.ConfigEntitySources()["jira"]
	assert.Equal(t, []string{"PROJ"}, src.Projects)
	require.NotNil(t, src.Query)
	assert.Equal(t, "labels = fullsend", *src.Query)
	assert.True(t, src.DiscoveryEnabled())
	assert.Empty(t, w.AgentEntries(), "no agent entity bindings are created")
	assert.NotContains(t, readFile(t, path), "entities")
}

func TestMigrateManifestTracker_KeepsJiraPollLimits(t *testing.T) {
	const layer = `    tracker:
      jira:
        base_url: https://acme.atlassian.net
        project: PROJ
        poll:
          enabled: true
          max_dispatches_per_cycle: 25
          backfill_window_hours: 48
`
	check := func(t *testing.T, path string) {
		t.Helper()
		poll := loadSetManifest(t, path).GitHub.Config.Writer().ConfigConnections()["jira"].Poll
		require.NotNil(t, poll)
		require.NotNil(t, poll.MaxDispatchesPerCycle)
		require.NotNil(t, poll.BackfillWindowHours)
		assert.Equal(t, 25, *poll.MaxDispatchesPerCycle)
		assert.Equal(t, 48, *poll.BackfillWindowHours)
	}

	t.Run("with a repository entry", func(t *testing.T) {
		before, path := assertMigrationPreservesBehavior(t, `version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  config:
`+layer+`  repos:
    - name: acme/api
`)
		maxDispatches, backfill := before["github acme/api"].connections["jira"].JiraPollLimits()
		assert.Equal(t, 25, maxDispatches)
		assert.Equal(t, 48, backfill)
		check(t, path)
	})

	t.Run("without repository entries", func(t *testing.T) {
		path := writeSetManifest(t, `version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  config:
`+layer)
		res, err := MigrateManifestTracker(context.Background(), path, TrackerMigrationOptions{Write: true})
		require.NoError(t, err)
		require.Empty(t, res.Blockers)
		require.True(t, res.Written)
		check(t, path)
	})
}

func TestMigrateManifestTracker_KeepsJiraPollingDisabled(t *testing.T) {
	for name, poll := range map[string]string{
		"omitted":  "",
		"empty":    "        poll: {}\n",
		"disabled": "        poll:\n          enabled: false\n",
	} {
		t.Run(name, func(t *testing.T) {
			manifest := `version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  config:
    tracker:
      jira:
        base_url: https://acme.atlassian.net
        project: PROJ
` + poll + `  repos:
    - name: acme/api
`
			before, path := assertMigrationPreservesBehavior(t, manifest)
			assert.False(t, before["github acme/api"].jiraPollingEnabled)

			src := loadSetManifest(t, path).GitHub.Config.Writer().ConfigEntitySources()["jira"]
			require.NotNil(t, src.Discovery, "disabled polling is written as explicit discovery: false")
			assert.False(t, *src.Discovery)
			assert.False(t, src.DiscoveryEnabled())
		})
	}
}

func TestMigrateManifestTracker_MigratesJiraProjectPermissions(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
  config:
    tracker:
      jira:
        base_url: https://acme.atlassian.net
        project: PROJ
github:
  repos:
    - name: acme/primary-only
    - name: acme/explicit
      config:
        tracker:
          jira:
            base_url: https://acme.atlassian.net
            project: PROJ
            allowed_targets:
              projects: [OTHER, PROJ]
    - name: acme/other-primary
      config:
        tracker:
          jira:
            base_url: https://acme.atlassian.net
            project: SECOND
            allowed_targets:
              projects: [OTHER]
`
	before, _ := assertMigrationPreservesBehavior(t, manifest)
	assert.Equal(t, []string{"PROJ"}, before["github acme/primary-only"].connections["jira"].AllowedTargets.Projects)
	assert.ElementsMatch(t, []string{"OTHER", "PROJ"}, before["github acme/explicit"].connections["jira"].AllowedTargets.Projects)
	assert.ElementsMatch(t, []string{"OTHER", "SECOND"}, before["github acme/other-primary"].connections["jira"].AllowedTargets.Projects)
}

func TestMigrateManifestTracker_RefusesTrackerReferences(t *testing.T) {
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
      config:
        agents:
          - name: triage
            harness:
              overlays:
                - when: 'has(config.tracker) && has(config.tracker.github)'
                  env:
                    sandbox:
                      X: y
`
	res := assertRefused(t, manifest, TrackerMigrationOptions{}, `github.repos["acme/api"].config: agents "triage" reference config.tracker`,
		`event.source.system == "jira"`)
	assert.NotContains(t, blockersText(res), "does not expose connections", "harness CEL now exposes the canonical configuration")
}

func TestMigrateManifestTracker_RefusesOtherTrackerExpressions(t *testing.T) {
	for name, when := range map[string]string{
		"bracket access": `config['tracker'].github != null`,
		"membership":     `'tracker' in config`,
	} {
		t.Run(name, func(t *testing.T) {
			manifest := `version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  config:
    tracker:
      github: {}
  repos:
    - name: acme/api
      config:
        agents:
          - name: triage
            harness:
              overlays:
                - when: "` + strings.ReplaceAll(when, `"`, `\"`) + `"
                  env:
                    sandbox:
                      X: y
`
			assertRefused(t, manifest, TrackerMigrationOptions{}, `github.repos["acme/api"].config: agents "triage" reference config.tracker`)
		})
	}
}

func TestMigrateManifestTracker_RefusesForgejoDefaultsTrackerReference(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
  config:
    tracker:
      github: {}
    agents:
      - name: triage
        harness:
          overlays:
            - when: 'has(config.tracker)'
              env:
                sandbox:
                  X: y
forgejo:
  instances:
    - alias: home
      url: https://git.example.com/forgejo
      repos:
        - name: org/app
`
	assertRefused(t, manifest, TrackerMigrationOptions{}, `defaults.config: agents "triage" reference config.tracker`)
}

func TestMigrateManifestTracker_PresetErrorsHideCredentials(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
  config_base:
    source: https://user:s3cret@presets.example.com/base.yaml?token=q7secret
  config:
    tracker:
      github: {}
github:
  repos:
    - name: acme/api
`
	res := assertRefused(t, manifest, TrackerMigrationOptions{LoadPreset: func(_ context.Context, source, _ string) ([]byte, error) {
		return nil, errors.New("fetching " + source + ": connection refused")
	}}, `config_base "https://presets.example.com/base.yaml" cannot be read`)
	assert.NotContains(t, blockersText(res), "s3cret")
	assert.NotContains(t, blockersText(res), "q7secret")
}

// The real preset loader rejects userinfo with an error built from
// u.Redacted(), which keeps the query and fragment; none of those secrets may
// reach the blockers.
func TestMigrateManifestTracker_RealLoaderUserinfoErrorHidesFragment(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
  config_base:
    source: https://user:s3cret@presets.example.com/base.yaml?token=q7secret#token=fragment-secret
  config:
    tracker:
      github: {}
github:
  repos:
    - name: acme/api
`
	res := assertRefused(t, manifest, TrackerMigrationOptions{LoadPreset: preset.Load}, `config_base "https://presets.example.com/base.yaml" cannot be read`)
	assert.Contains(t, blockersText(res), "must not contain userinfo")
	for _, secret := range []string{"s3cret", "q7secret", "fragment-secret"} {
		assert.NotContains(t, blockersText(res), secret)
	}
}

// A token supplied as the userinfo username (with or without a password) must
// not reach the blockers either.
func TestMigrateManifestTracker_PresetErrorsHideUserinfoUsername(t *testing.T) {
	for name, source := range map[string]string{
		"token only":             "https://tok3nvalue@presets.example.com/base.yaml",
		"token with password":    "https://tok3nvalue:pw9value@presets.example.com/base.yaml",
		"token with query token": "https://tok3nvalue@presets.example.com/base.yaml?token=q7secret",
	} {
		t.Run(name, func(t *testing.T) {
			manifest := `version: 1
defaults:
  inference:
    auth: vertex-wif
  config_base:
    source: ` + source + `
  config:
    tracker:
      github: {}
github:
  repos:
    - name: acme/api
`
			for loaderName, load := range map[string]func(context.Context, string, string) ([]byte, error){
				"real loader": preset.Load,
				"echoing loader": func(_ context.Context, source, _ string) ([]byte, error) {
					return nil, errors.New("fetching " + source + ": connection refused")
				},
			} {
				t.Run(loaderName, func(t *testing.T) {
					res := assertRefused(t, manifest, TrackerMigrationOptions{LoadPreset: load}, `config_base "https://presets.example.com/base.yaml" cannot be read`)
					for _, secret := range []string{"tok3nvalue", "pw9value", "q7secret"} {
						assert.NotContains(t, blockersText(res), secret)
					}
				})
			}
		})
	}
}

// A malformed credential-bearing config_base URL fails manifest validation
// before any preset is read; the validation error must not echo the source.
func TestMigrateManifestTracker_MalformedConfigBaseURLHidesCredentials(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
  config_base:
    source: https://user:s3cretpw@presets.example.com/%zz?token=private
  config:
    tracker:
      github: {}
github:
  repos:
    - name: acme/api
`
	_, _, err := migrateTracker(t, manifest, TrackerMigrationOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is invalid")
	for _, secret := range []string{"s3cretpw", "private", "user:"} {
		assert.NotContains(t, err.Error(), secret)
	}
}

// %q escapes quotes, backslashes, and control bytes, so a query containing
// them defeats substring filtering of loader errors; the blockers must not
// print loader error text at all.
func TestMigrateManifestTracker_LoaderErrorWithEscapedQueryHidesSecret(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
  config_base:
    source: 'https://user:pw9@presets.example.com/base.yaml?token=q7"secret\\x'
  config:
    tracker:
      github: {}
github:
  repos:
    - name: acme/api
`
	for name, load := range map[string]func(context.Context, string, string) ([]byte, error){
		// Rejects userinfo before any network access.
		"real loader": preset.Load,
		"quoting loader": func(_ context.Context, source, _ string) ([]byte, error) {
			return nil, fmt.Errorf("fetching preset from %q: connection refused", source)
		},
	} {
		t.Run(name, func(t *testing.T) {
			res := assertRefused(t, manifest, TrackerMigrationOptions{LoadPreset: load}, "cannot be read")
			assert.NotContains(t, blockersText(res), "q7")
			assert.NotContains(t, blockersText(res), "pw9")
			assert.NotContains(t, blockersText(res), "secret")
		})
	}
}

func TestMigrateManifestTracker_RefusesPresetTracker(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
  config_base:
    source: https://presets.example.com/base.yaml
  config:
    tracker:
      github: {}
github:
  repos:
    - name: acme/api
`
	preset := []byte("tracker:\n  gitlab: {}\nagents:\n  - name: code\n    harness:\n      overlays:\n        - when: has(config.tracker)\n          env:\n            sandbox:\n              X: y\n")
	var loaded []string
	assertRefused(t, manifest, TrackerMigrationOptions{LoadPreset: func(_ context.Context, source, _ string) ([]byte, error) {
		loaded = append(loaded, source)
		return preset, nil
	}}, `config_base "https://presets.example.com/base.yaml" declares tracker settings`, "move its tracker settings",
		`config_base "https://presets.example.com/base.yaml": agents "code" reference config.tracker`)
	assert.Equal(t, []string{"https://presets.example.com/base.yaml"}, loaded)

	assertRefused(t, manifest, TrackerMigrationOptions{LoadPreset: func(context.Context, string, string) ([]byte, error) {
		return []byte("tracker: [unterminated\n"), nil
	}}, `config_base "https://presets.example.com/base.yaml" cannot be parsed`)

	// A malformed scalar must not be echoed from the preset document.
	res := assertRefused(t, manifest, TrackerMigrationOptions{LoadPreset: func(context.Context, string, string) ([]byte, error) {
		return []byte("kill_switch: s3cr3t-value-xyz\n"), nil
	}}, `config_base "https://presets.example.com/base.yaml" cannot be parsed`)
	assert.NotContains(t, blockersText(res), "s3cr3t-value-xyz")
}

func TestMigrateManifestTracker_MigratesMixedConfiguration(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
  config:
    tracker:
      github: {}
github:
  repos:
    - name: acme/api
      config:
        connections:
          jira:
            kind: jira
            base_url: https://acme.atlassian.net
`
	res, path, err := migrateTracker(t, manifest, TrackerMigrationOptions{Write: true})
	require.NoError(t, err)
	require.Empty(t, res.Blockers)
	assert.True(t, res.Written)
	m := loadSetManifest(t, path)
	assert.Nil(t, m.Defaults.Config.Writer().IssueTracking())
	assert.Contains(t, m.Defaults.Config.Writer().ConfigConnections(), "github")
	assert.Contains(t, m.GitHub.Repos[0].Config.Writer().ConfigConnections(), "jira")
}

func TestMigrateManifestTracker_RefusesUnresolvableConfiguration(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
  config:
    tracker:
      github: {}
github:
  repos:
    - name: acme/api
      config:
        entity_sources:
          extra:
            connection: missing
            query: ""
`
	assertRefused(t, manifest, TrackerMigrationOptions{}, `github.repos["acme/api"]: the migrated configuration would not resolve`)
}

func TestMigrateManifestTracker_RefusesUnresolvableCurrentConfiguration(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
  config:
    tracker:
      github: {}
github:
  repos:
    - name: acme/api
      config:
        agents:
          - name: triage
            entities:
              source: [nope]
`
	assertRefused(t, manifest, TrackerMigrationOptions{}, `github.repos["acme/api"]: the current configuration does not resolve`)
}

func TestMigrateManifestTracker_RefusesUnreadablePreset(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
  config_base:
    source: https://presets.example.com/base.yaml
  config:
    tracker:
      github: {}
github:
  repos:
    - name: acme/api
`
	assertRefused(t, manifest, TrackerMigrationOptions{LoadPreset: func(context.Context, string, string) ([]byte, error) {
		return nil, errors.New("connection refused")
	}}, `config_base "https://presets.example.com/base.yaml" cannot be read (the loader's error text is withheld because it can echo credentials)`)
}

func TestPresetLoadDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{context.DeadlineExceeded, "canceled or timed out"},
		{fmt.Errorf("fetching: %w", context.Canceled), "canceled or timed out"},
		{errors.New(`preset URL must not contain userinfo, got "x"`), "must not contain userinfo"},
		{errors.New(`fetching preset from "https://h/p": HTTP 404`), "HTTP status 404"},
		{errors.New("preset hash mismatch: expected a, got b"), "does not match config_base.hash"},
		{errors.New("connection refused"), "withheld"},
	} {
		assert.Contains(t, presetLoadDiagnostic(tc.err), tc.want)
	}
}

func TestMigrateManifestTracker_RefusesProviderChangeAcrossLayers(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
  config:
    tracker:
      github: {}
gitlab:
  url: https://gitlab.example.com
  config:
    tracker:
      gitlab: {}
  repos:
    - name: group/project
`
	assertRefused(t, manifest, TrackerMigrationOptions{}, `gitlab.repos["group/project"]: the migration would change connections.github`)
}

func TestMigrateManifestTracker_RefusesConflictsInLayer(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
  config:
    tracker:
      jira:
        base_url: https://acme.atlassian.net
        project: PROJ
    connections:
      jira:
        kind: jira
        base_url: https://acme.atlassian.net
    entity_sources:
      jira:
        projects: [PROJ]
        query: ""
`
	assertRefused(t, manifest, TrackerMigrationOptions{},
		"defaults.config: connections.jira is already set next to tracker.jira",
		"defaults.config: entity_sources.jira is already set next to tracker.jira")
}

func TestMigrateManifestTracker_RefusesAliasedLayer(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  config: &shared
    tracker:
      github: {}
  repos:
    - name: acme/api
      config: *shared
`
	assertRefused(t, manifest, TrackerMigrationOptions{}, `github.repos["acme/api"].config`, "is not a mapping in the manifest")
}

func TestMigrateManifestTracker_RefusesScalarTrackerForm(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  repos:
    - name: acme/api
      config:
        tracker: github
`
	assertRefused(t, manifest, TrackerMigrationOptions{}, `github.repos[acme/api].config: uses the removed scalar tracker or create_issues form`)
}

func TestMigrateManifestTracker_Errors(t *testing.T) {
	_, err := MigrateManifestTracker(context.Background(), "https://example.com/repos.yaml", TrackerMigrationOptions{})
	assert.ErrorContains(t, err, "is a URL")

	_, err = MigrateManifestTracker(context.Background(), filepath.Join(t.TempDir(), "missing.yaml"), TrackerMigrationOptions{})
	assert.ErrorContains(t, err, "does not exist")

	const invalid = "version: 1\ndefaults:\n  config:\n    tracker:\n      jira:\n        base_url: https://acme.atlassian.net\n"
	_, path, err := migrateTracker(t, invalid, TrackerMigrationOptions{Write: true})
	assert.ErrorContains(t, err, "is invalid")
	assert.Equal(t, invalid, readFile(t, path))

	readOnly := writeSetManifest(t, trackerMigrationSafeManifest)
	require.NoError(t, os.Chmod(readOnly, 0o444))
	if os.Geteuid() != 0 {
		_, err = MigrateManifestTracker(context.Background(), readOnly, TrackerMigrationOptions{Write: true})
		assert.ErrorContains(t, err, "read-only")
	}
	// A preview of a read-only manifest still works.
	res, err := MigrateManifestTracker(context.Background(), readOnly, TrackerMigrationOptions{})
	require.NoError(t, err)
	assert.Len(t, res.Layers, 3)
}
