package repos

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConditionDependsOnTracker(t *testing.T) {
	for expr, want := range map[string]bool{
		`runtime.forge == "github"`:                                               false,
		`event.source.system == "jira"`:                                           false,
		`config.forge == "github"`:                                                false,
		`has(config.connections) && has(config.connections.jira)`:                 false,
		`config.connections.jira.kind == "jira"`:                                  false,
		`has(config.entity_sources.jira) && config.entity_sources.jira.discovery`: false,
		`has(config.tracker)`:                                                     true,
		`has(config.tracker.jira)`:                                                true,
		`config['tracker'].github != null`:                                        true,
		`'tracker' in config`:                                                     true,
		`config['tra' + 'cker'] != null`:                                          true,
		`config[key] == 1`:                                                        true,
		`has(config)`:                                                             true,
		`config.connections.jira.origin == "translated"`:                          true,
		`config.entity_sources.jira.origin == "explicit"`:                         true,
		`config.unknown_field`:                                                    true,
		// Indirect reads of origin: a computed key, an index, an aggregate
		// read, or a macro over the map cannot be shown independent of it.
		`config.connections.github["ori" + "gin"] == "translated"`:        true,
		`config.connections["github"]["ori" + "gin"] == "translated"`:     true,
		`config.entity_sources.jira['ori' + 'gin'] == 'explicit'`:         true,
		`config.connections.github == null`:                               true,
		`config.connections.size() > 0`:                                   true,
		`config.connections.exists(k, config.connections[k].a == "b")`:    true,
		`config.connections.github.url.startsWith("https://")`:            false,
		`has(config.connections.github) && has(config.entity_sources)`:    false,
		`config.connections.github.kind == "github" && has(config.forge)`: false,
		// Text inside a string literal and fields of other variables are not
		// reads of config or origin.
		`event.title == "config.tracker"`:                                   false,
		`event.title.contains("config") && runtime.forge == "github"`:       false,
		`event.config.tracker == "x"`:                                       false,
		`event.origin == "translated"`:                                      false,
		`event.labels.exists(config, config == "tracker")`:                  false,
		`config.connections.github.kind == "origin"`:                        false,
		`has(config.connections.github) && event.origin == "explicit"`:      false,
		`event.body.contains("config['tracker']") && has(config.forge)`:     false,
		`config.forge == "config.tracker"`:                                  false,
		`has(config.connections.github.origin)`:                             true,
		`has(config.tracker) && event.title == "config.forge"`:              true,
		`config.connections.github.allowed_targets.orgs[0] == "acme"`:       true,
		`[config].size() > 0`:                                               true,
		`event.labels.exists(l, config[l] == 1)`:                            true,
		`event.labels.exists(config, true) || has(config.tracker)`:          true,
		`has(config.roles) ? config.connections : null`:                     true,
		`config.connections.github.kind == "x" ? config : null`:             true,
		`config.connections.github.allowed_targets.orgs.exists(o, o == "")`: false,
		`config.connections.exists(k, k == "github")`:                       true,
		`this is not valid CEL about config`:                                true,
		`this is not valid CEL`:                                             false,
	} {
		assert.Equal(t, want, conditionDependsOnTracker(expr), expr)
	}
}

func TestMigrateManifestTracker_UnrelatedHarnessTextDoesNotRefuse(t *testing.T) {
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
              env:
                sandbox:
                  NOTE: "the config tracker docs describe origin handling"
              overlays:
                - when: 'runtime.forge == "github" && has(config.connections.github)'
                  env:
                    sandbox:
                      X: y
`
	res, _, err := migrateTracker(t, manifest, TrackerMigrationOptions{})
	require.NoError(t, err)
	assert.Empty(t, res.Blockers)
	assert.NotEmpty(t, res.Layers)
}

func TestMigrateManifestTracker_StringLiteralsAndEventFieldsDoNotRefuse(t *testing.T) {
	for name, when := range map[string]string{
		"string literal":    `'event.title == "config.tracker origin"'`,
		"event config":      `'event.config.tracker == "x" && event.origin == "y"'`,
		"literal in method": `'event.body.contains("config[\"tracker\"]")'`,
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
                - when: ` + when + `
                  env:
                    sandbox:
                      X: y
`
			res, _, err := migrateTracker(t, manifest, TrackerMigrationOptions{})
			require.NoError(t, err)
			assert.Empty(t, res.Blockers)
			assert.NotEmpty(t, res.Layers)
		})
	}
}

func TestMigrateManifestTracker_RefusesOriginAndComputedConditions(t *testing.T) {
	for name, when := range map[string]string{
		"translated origin": `'config.connections.github.origin == "translated"'`,
		"explicit origin":   `'config.entity_sources.jira.origin == "explicit"'`,
		"computed key":      `"config['tra' + 'cker'] != null"`,
		"whole map":         `'size(config) > 0'`,
		"computed origin":   `'config.connections.github["ori" + "gin"] == "translated"'`,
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
                - when: ` + when + `
                  env:
                    sandbox:
                      X: y
`
			assertRefused(t, manifest, TrackerMigrationOptions{}, `github.repos["acme/api"].config: agents "triage" reference config.tracker`)
		})
	}
}

func TestMigrateManifestTracker_RefusesMultipleYAMLDocuments(t *testing.T) {
	manifest := trackerMigrationSafeManifest + "---\nnotes: a second document that a rewrite could lose\n"
	assertRefused(t, manifest, TrackerMigrationOptions{}, "contains 2 YAML documents")

	// A manifest that needs no migration is untouched even with more documents.
	const noTracker = "version: 1\ndefaults:\n  inference:\n    auth: vertex-wif\ngithub:\n  repos:\n    - name: acme/api\n---\nextra: 1\n"
	res, path, err := migrateTracker(t, noTracker, TrackerMigrationOptions{Write: true})
	require.NoError(t, err)
	assert.Empty(t, res.Blockers)
	assert.Equal(t, noTracker, readFile(t, path))
}

func TestMigrateManifestTracker_RefusesConcurrentManifestEdit(t *testing.T) {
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
	path := writeSetManifest(t, manifest)
	const concurrent = manifest + "# edited concurrently\n"
	_, err := MigrateManifestTracker(context.Background(), path, TrackerMigrationOptions{
		Write: true,
		LoadPreset: func(context.Context, string, string) ([]byte, error) {
			// Another writer changes the manifest after it was read.
			require.NoError(t, os.WriteFile(path, []byte(concurrent), 0o644))
			return []byte("kill_switch: false\n"), nil
		},
	})
	require.ErrorContains(t, err, "changed while the migration was running")
	assert.Equal(t, concurrent, readFile(t, path), "the concurrent edit is preserved")
}

func TestMigrateManifestTracker_VerifiesForgejoRepositories(t *testing.T) {
	const forgejo = `forgejo:
  instances:
    - alias: home
      url: https://git.example.com/forgejo
      repos:
        - name: org/app
`
	// Forgejo installs defaults.config only and never reads a config_base
	// preset, so the defaults preset is not loaded for a Forgejo-only fleet
	// and cannot block it, even when it is unreadable or declares tracker.
	const withPreset = `version: 1
defaults:
  inference:
    auth: vertex-wif
  config_base:
    source: https://presets.example.com/base.yaml
  config:
    tracker:
      github: {}
` + forgejo
	for name, load := range map[string]func(context.Context, string, string) ([]byte, error){
		"unreadable": func(context.Context, string, string) ([]byte, error) { return nil, context.DeadlineExceeded },
		"tracker":    func(context.Context, string, string) ([]byte, error) { return []byte("tracker:\n  gitlab: {}\n"), nil },
	} {
		t.Run(name, func(t *testing.T) {
			res, path, err := migrateTracker(t, withPreset, TrackerMigrationOptions{Write: true, LoadPreset: func(ctx context.Context, source, hash string) ([]byte, error) {
				t.Errorf("the config_base preset %q is not used by Forgejo and must not be loaded", source)
				return load(ctx, source, hash)
			}})
			require.NoError(t, err)
			assert.Empty(t, res.Blockers)
			assert.True(t, res.Written)
			assert.NotContains(t, readFile(t, path), "tracker:")
		})
	}

	// Without a preset the same defaults migrate and resolve identically.
	const plain = `version: 1
defaults:
  inference:
    auth: vertex-wif
  config:
    tracker:
      github: {}
` + forgejo
	res, path, err := migrateTracker(t, plain, TrackerMigrationOptions{Write: true})
	require.NoError(t, err)
	assert.Empty(t, res.Blockers)
	assert.True(t, res.Written)
	assert.NotContains(t, readFile(t, path), "tracker:")
}

// A mixed fleet whose GitHub and GitLab repositories do not use the defaults
// preset (it is disabled for them) must migrate its Forgejo repositories even
// though that preset is unavailable: Forgejo does not consume it.
func TestMigrateManifestTracker_MixedFleetUnusedPresetDoesNotBlockForgejo(t *testing.T) {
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
      config_base:
        source: none
gitlab:
  url: https://gitlab.example.com
  repos:
    - name: group/project
      config_base:
        source: none
forgejo:
  instances:
    - alias: home
      url: https://git.example.com/forgejo
      repos:
        - name: org/app
`
	res, path, err := migrateTracker(t, manifest, TrackerMigrationOptions{Write: true, LoadPreset: func(_ context.Context, source, _ string) ([]byte, error) {
		t.Errorf("preset %q must not be loaded: no repository that consumes it inherits a migrated layer", source)
		return nil, errors.New("unavailable")
	}})
	require.NoError(t, err)
	assert.Empty(t, res.Blockers)
	assert.True(t, res.Written)
	assert.NotContains(t, readFile(t, path), "tracker:")
}

// The preset is still checked for the repositories that consume it: only the
// Forgejo repository skips it.
func TestMigrateManifestTracker_MixedFleetStillChecksPresetForGitHub(t *testing.T) {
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
forgejo:
  instances:
    - alias: home
      url: https://git.example.com/forgejo
      repos:
        - name: org/app
`
	res := assertRefused(t, manifest, TrackerMigrationOptions{LoadPreset: func(context.Context, string, string) ([]byte, error) {
		return nil, context.DeadlineExceeded
	}}, `github.repos["acme/api"]: config_base "https://presets.example.com/base.yaml" cannot be read`)
	assert.NotContains(t, blockersText(res), "forgejo.instances")
}

func TestMigrateManifestTracker_URLManifestHidesCredentials(t *testing.T) {
	for _, u := range []string{
		"https://user:s3cret@example.com/repos.yaml?token=q7secret#frag-secret",
		"HTTP://tok3n@example.com/repos.yaml",
		"https://%zz:s3cret@example.com/repos.yaml?token=q7secret",
		"ftp://user:s3cret@example.com/repos.yaml?token=q7secret",
	} {
		_, err := MigrateManifestTracker(context.Background(), u, TrackerMigrationOptions{})
		require.ErrorContains(t, err, "is a URL", u)
		for _, secret := range []string{"s3cret", "q7secret", "frag-secret", "tok3n"} {
			assert.NotContains(t, err.Error(), secret, u)
		}
	}
}

func TestMigrateManifestTracker_RefusesMalformedLaterYAMLDocument(t *testing.T) {
	manifest := trackerMigrationSafeManifest + "---\nnotes: [unterminated\n"
	res := assertRefused(t, manifest, TrackerMigrationOptions{}, "cannot be parsed")
	assert.False(t, res.Written)
	assert.NotContains(t, blockersText(res), "unterminated")
}

func TestMigrateManifestTracker_InvalidManifestHidesCredentials(t *testing.T) {
	for name, content := range map[string]string{
		"credential-bearing github.url": "version: 1\ngithub:\n  url: https://user:s3cret@example.com\n  repos:\n    - name: acme/api\n",
		"parse error echoing a value":   "version: 1\ndefaults:\n  inference:\n    auth: [s3cret\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, path, err := migrateTracker(t, content, TrackerMigrationOptions{Write: true})
			require.ErrorContains(t, err, "is invalid")
			assert.NotContains(t, err.Error(), "s3cret")
			assert.Equal(t, content, readFile(t, path))
		})
	}
}
