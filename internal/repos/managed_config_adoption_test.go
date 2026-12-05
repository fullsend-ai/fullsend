package repos

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/preset"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func adoptionCfg() ResolvedConfig {
	return ResolvedConfig{Owner: "acme", Repo: "api", Forge: ForgeGitHub}
}

func desiredFor(t *testing.T, m *Manifest) []byte {
	t.Helper()
	return mustDesiredManaged(t, m, "acme", "api")
}

func TestAdoptionProposal_ShowsEntryAndDifference(t *testing.T) {
	m := newConvergeManifest("acme/api")
	m.Defaults.Config = mustManagedConfig(t, "kill_switch: true\n")
	existing := []byte("# hand-authored\n" +
		"version: \"1\"\n" +
		"roles:\n  - triage\n" +
		"runtime: pi\n" +
		"allowed_remote_resources:\n  - https://example.com/\n" +
		"kill_switch: false\n")

	got := adoptionProposal(adoptionCfg(), existing, desiredFor(t, m), nil, nil)

	// Every explicit setting, including values equal to code defaults,
	// moves into the proposed entry; shorthands stay top-level.
	for _, want := range []string{
		"proposed repos.yaml entry for acme/api",
		"- name: acme/api",
		"runtime: pi",
		"allowed_remote_resources:",
		"- https://example.com/",
		"config:",
		"version: \"1\"",
		"kill_switch: false",
	} {
		assert.Contains(t, got, want)
	}
	// The effective difference lists changed and removed settings.
	assert.Contains(t, got, "- kill_switch: false")
	assert.Contains(t, got, "+ kill_switch: true")
	assert.Contains(t, got, "- version: \"1\"   # removed: falls back to the base layer or code default")
	assert.Contains(t, got, "comments in the existing file are not carried")
	assert.Contains(t, got, "remove or replace "+preset.OverlayPath)
}

func TestAdoptionProposal_NoDifference(t *testing.T) {
	m := newConvergeManifest("acme/api")
	m.Defaults.Config = mustManagedConfig(t, "kill_switch: true\n")
	got := adoptionProposal(adoptionCfg(), []byte("kill_switch: true\n"), desiredFor(t, m), nil, nil)
	assert.Contains(t, got, "adoption only adds the ownership marker")
	assert.NotContains(t, got, "comments in the existing file")
}

func TestAdoptionProposal_BaseGatewayChangeIsShown(t *testing.T) {
	m := newConvergeManifest("acme/api")
	m.Defaults.Config = mustManagedConfig(t, "kill_switch: true\n")
	existing := []byte("kill_switch: true\n")
	currentBase := []byte("inference:\n  gateway:\n    url: https://old.example.com\n    audience: aud\n")
	proposedBase := []byte("inference:\n  gateway:\n    url: https://new.example.com\n    audience: aud\n")

	got := adoptionProposal(adoptionCfg(), existing, desiredFor(t, m), currentBase, proposedBase)

	// The file itself is unchanged, but the effective configuration is not.
	assert.Contains(t, got, "effective layered configuration change")
	assert.NotContains(t, got, "the effective configuration does not change")
	assert.Contains(t, got, "url: https://old.example.com")
	assert.Contains(t, got, "url: https://new.example.com")
}

func TestAdoptionProposal_EmptyFileAddsEverythingDesired(t *testing.T) {
	m := newConvergeManifest("acme/api")
	m.Defaults.Config = mustManagedConfig(t, "kill_switch: true\n")
	for _, existing := range [][]byte{{}, []byte("\n"), []byte("# only a comment\n"), []byte("~\n")} {
		got := adoptionProposal(adoptionCfg(), existing, desiredFor(t, m), nil, nil)
		assert.Contains(t, got, "- name: acme/api")
		assert.NotContains(t, got, "config:", "an empty file declares nothing to move")
		assert.Contains(t, got, "+ kill_switch: true")
	}
}

func TestAdoptionProposal_UnparseableAndNonMapping(t *testing.T) {
	m := newConvergeManifest("acme/api")
	desired := desiredFor(t, m)
	got := adoptionProposal(adoptionCfg(), []byte("roles: [unterminated\n"), desired, nil, nil)
	assert.Contains(t, got, "cannot be parsed")
	got = adoptionProposal(adoptionCfg(), []byte("- a\n- b\n"), desired, nil, nil)
	assert.Contains(t, got, "must be a YAML mapping")
	got = adoptionProposal(adoptionCfg(), []byte("kill_switch: false\n"), []byte("roles: [unterminated\n"), nil, nil)
	assert.Contains(t, got, "rendering the managed")
}

func TestAdoptionProposalDropsSettingsTheManifestCannotHold(t *testing.T) {
	m := newConvergeManifest("acme/api")
	m.Defaults.Config = mustManagedConfig(t, "kill_switch: true\n")
	got := adoptionProposal(adoptionCfg(), []byte("not_a_real_setting: true\n"), desiredFor(t, m), nil, nil)
	assert.Contains(t, got, "not_a_real_setting", "the dropped setting is named in the note")
	assert.Contains(t, got, "repos.yaml holds no such setting")
	assert.NotContains(t, got, "config:", "nothing the manifest cannot hold is suggested under config")

	// A key an older configuration shipped and this one removed gets the
	// same treatment, and the difference no longer points at a base layer
	// or code default that no longer exists for it.
	existing := []byte("keep_history: true\nkill_switch: false\n")
	got = adoptionProposal(adoptionCfg(), existing, desiredFor(t, m), nil, nil)
	current, err := overlayMapping(existing)
	require.NoError(t, err)
	entry := proposedManifestEntry(adoptionCfg(), current)
	var parsed []map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(entry), &parsed))
	require.Len(t, parsed, 1)
	cfg, hasConfig := parsed[0]["config"].(map[string]any)
	require.True(t, hasConfig, "a live setting still moves under config")
	assert.Equal(t, false, cfg["kill_switch"])
	assert.NotContains(t, cfg, "keep_history", "a setting repos.yaml no longer holds is not suggested")
	assert.Contains(t, got, "keep_history", "the dropped key is named in the note")
	assert.Contains(t, got, "- kill_switch: false")
	assert.Contains(t, got, "+ kill_switch: true")
	assert.Contains(t, got, "- keep_history: true   # removed: no longer a setting")

	// A live setting whose value the strict decode rejects is not a
	// removed setting: the proposal keeps the pair and the combined-block
	// note reports the actual error instead of claiming the setting does
	// not exist.
	existing = []byte("tracker:\n  github:\n    allowed_targetz: []\n")
	got = adoptionProposal(adoptionCfg(), existing, desiredFor(t, m), nil, nil)
	assert.Contains(t, got, "config:", "a live setting is still suggested under config")
	assert.Contains(t, got, "tracker:", "the live setting is not dropped from the entry")
	assert.Contains(t, got, "repos.yaml cannot hold these settings as written")
	assert.Contains(t, got, "field allowed_targetz not found", "the note names the real problem")
	assert.NotContains(t, got, "repos.yaml holds no such setting", "a live setting is not called removed")
	assert.Contains(t, got, "# removed: falls back to the base layer or code default")

	// A live setting is judged by the schema, not by a decode error that
	// happens to name it: an agent entry with an unknown field sharing a
	// top-level key's name must not drop the whole agents setting.
	existing = []byte("agents:\n  - name: code\n    roles: x\n")
	got = adoptionProposal(adoptionCfg(), existing, desiredFor(t, m), nil, nil)
	assert.Contains(t, got, "config:", "a live setting is still suggested under config")
	assert.Contains(t, got, "agents:", "the live agents setting is not dropped from the entry")
	assert.Contains(t, got, "repos.yaml cannot hold these settings as written")
	assert.Contains(t, got, `agents[0]: unknown field "roles"`, "the note names the real problem")
	assert.NotContains(t, got, "repos.yaml holds no such setting", "a live setting is not called removed")

	// A `<<` merge key is YAML plumbing, not a removed setting: its
	// pairs are flattened into the proposed entry as plain top-level
	// settings (so the proposal never carries a key the managed
	// validator rejects as unknown), and the settings difference says
	// its merged settings fall back, never that the key is no longer a
	// setting.
	existing = []byte("defaults: &d\n  kill_switch: false\n<<: *d\n")
	got = adoptionProposal(adoptionCfg(), existing, desiredFor(t, m), nil, nil)
	assert.NotContains(t, got, `unknown field "<<"`,
		"the merge key must not make the proposal fail managed validation")
	current, err = overlayMapping(existing)
	require.NoError(t, err)
	entry = proposedManifestEntry(adoptionCfg(), current)
	var mergedParse []map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(entry), &mergedParse))
	require.Len(t, mergedParse, 1)
	merged, hasConfig := mergedParse[0]["config"].(map[string]any)
	require.True(t, hasConfig, "a merge key's settings still move under config")
	assert.Equal(t, false, merged["kill_switch"], "the merged setting is carried, not dropped with its anchor key")
	assert.NotContains(t, merged, "<<", "the merge key itself is never carried into the entry")
	assert.Contains(t, got, "# removed: falls back to the base layer or code default")

	// Explicit keys win over merged ones: the merge key cannot override
	// a setting the file sets directly, and the first merge of a
	// sequence to name a key wins over a later one.
	existing = []byte("first: &f\n  kill_switch: true\n  roles: [triage]\nsecond: &s\n  kill_switch: false\n<<: [*f, *s]\nkill_switch: false\n")
	got = adoptionProposal(adoptionCfg(), existing, desiredFor(t, m), nil, nil)
	assert.NotContains(t, got, `unknown field "<<"`)
	current, err = overlayMapping(existing)
	require.NoError(t, err)
	entry = proposedManifestEntry(adoptionCfg(), current)
	mergedParse = nil
	require.NoError(t, yaml.Unmarshal([]byte(entry), &mergedParse))
	require.Len(t, mergedParse, 1)
	merged, hasConfig = mergedParse[0]["config"].(map[string]any)
	require.True(t, hasConfig, "the flattened settings still move under config")
	assert.Equal(t, false, merged["kill_switch"], "an explicit key beats the merged ones")
	assert.Equal(t, []any{"triage"}, merged["roles"], "a merged setting the file does not set is carried")
	assert.NotContains(t, merged, "<<")

	// Without an explicit key, the first merge of the sequence to name
	// a key wins.
	existing = []byte("first: &f\n  kill_switch: true\nsecond: &s\n  kill_switch: false\n<<: [*f, *s]\n")
	got = adoptionProposal(adoptionCfg(), existing, desiredFor(t, m), nil, nil)
	assert.NotContains(t, got, `unknown field "<<"`)
	current, err = overlayMapping(existing)
	require.NoError(t, err)
	entry = proposedManifestEntry(adoptionCfg(), current)
	mergedParse = nil
	require.NoError(t, yaml.Unmarshal([]byte(entry), &mergedParse))
	require.Len(t, mergedParse, 1)
	merged, hasConfig = mergedParse[0]["config"].(map[string]any)
	require.True(t, hasConfig)
	assert.Equal(t, true, merged["kill_switch"], "the first merge to name a key wins")
	assert.NotContains(t, merged, "<<")

	// A merge key nested inside an anchor that is itself merged is
	// flattened too: go-yaml resolves the doubly-merged setting as live,
	// so the proposal carries it as a plain top-level setting and never
	// leaves a literal `<<` pair behind to be dropped with a bogus
	// "no such setting" note.
	existing = []byte("inner: &i\n  kill_switch: false\nouter: &o\n  <<: *i\n<<: *o\n")
	got = adoptionProposal(adoptionCfg(), existing, desiredFor(t, m), nil, nil)
	assert.NotContains(t, got, `unknown field "<<"`,
		"a nested merge key must not make the proposal fail managed validation")
	assert.NotContains(t, got, `repos.yaml holds no such setting: "<<"`,
		"a nested merge key is plumbing, not a dropped setting")
	current, err = overlayMapping(existing)
	require.NoError(t, err)
	entry = proposedManifestEntry(adoptionCfg(), current)
	mergedParse = nil
	require.NoError(t, yaml.Unmarshal([]byte(entry), &mergedParse))
	require.Len(t, mergedParse, 1)
	merged, hasConfig = mergedParse[0]["config"].(map[string]any)
	require.True(t, hasConfig, "the doubly-merged settings still move under config")
	assert.Equal(t, false, merged["kill_switch"], "a setting merged through a nested merge key is carried")
	assert.NotContains(t, merged, "<<")

	// A key with a dedicated migration error is not dropped like an
	// unknown key: the proposal keeps the pair so the combined-block
	// probe reports where the setting moved, and the settings difference
	// carries the same migration text instead of a bare "no longer a
	// setting" that loses the migration path.
	existing = []byte("create_issues:\n  allow_targets:\n    orgs:\n      - acme\nkill_switch: false\n")
	got = adoptionProposal(adoptionCfg(), existing, desiredFor(t, m), nil, nil)
	assert.Contains(t, got, "create_issues:", "a migration-error key stays in the proposed config")
	assert.Contains(t, got, "create_issues is no longer supported: move create_issues.allow_targets to tracker.<provider>.allowed_targets",
		"the probe note carries the migration message")
	assert.NotContains(t, got, "repos.yaml holds no such setting: create_issues", "a migration-error key is not called dropped")
	assert.Contains(t, got, "# removed: no longer a setting: create_issues is no longer supported: move create_issues.allow_targets to tracker.<provider>.allowed_targets",
		"the settings difference says where the setting moved")

	// A dropped key is quoted: a YAML key can carry a decoded newline,
	// and a raw one would end the comment early and add text that looks
	// like an active repos.yaml entry to the advisory snippet.
	existing = []byte("\"not-a-setting\\nroles: [triage]\": true\n")
	got = adoptionProposal(adoptionCfg(), existing, desiredFor(t, m), nil, nil)
	assert.Contains(t, got, "dropped (repos.yaml holds no such setting): "+strconv.Quote("not-a-setting\nroles: [triage]"),
		"the dropped key is quoted with its newline escaped")
	for _, line := range strings.Split(got, "\n") {
		assert.NotEqual(t, "roles: [triage]", strings.TrimSpace(line),
			"the injected text never becomes an active line")
	}
}

func TestOverlayDifference_MultilineAndAdded(t *testing.T) {
	cur, err := overlayMapping([]byte("roles:\n  - triage\n  - fix\n"))
	require.NoError(t, err)
	next, err := overlayMapping([]byte("roles:\n  - triage\ntracker:\n  github:\n    allowed_targets:\n      repos:\n        - fullsend-ai/fullsend\n"))
	require.NoError(t, err)
	got := overlayDifference(cur, next)
	assert.Contains(t, got, "- roles:")
	assert.Contains(t, got, "- fix")
	assert.Contains(t, got, "-     - fix", "removed list items keep their indentation")
	assert.Contains(t, got, "+ roles:")
	assert.Contains(t, got, "+ tracker:")
	assert.Equal(t, "", overlayDifference(cur, cur))
}

func TestReadExistingFile(t *testing.T) {
	ctx := context.Background()
	fc := forge.NewFakeClient()
	path := "acme/api/" + preset.OverlayPath

	data, found, err := readExistingFile(ctx, fc, "acme", "api", preset.OverlayPath)
	require.NoError(t, err)
	assert.False(t, found)
	assert.Nil(t, data)

	fc.FileContents[path] = []byte{}
	data, found, err = readExistingFile(ctx, fc, "acme", "api", preset.OverlayPath)
	require.NoError(t, err)
	assert.True(t, found, "a zero-byte file exists")
	assert.NotNil(t, data)
	assert.True(t, overlayNeedsAdoption(found, data))

	fc.FileContents[path] = nil
	_, found, err = readExistingFile(ctx, fc, "acme", "api", preset.OverlayPath)
	require.NoError(t, err)
	assert.True(t, found, "a nil-content file still exists")

	fc.FileContents[path] = []byte(managedConfigMarker)
	data, found, _ = readExistingFile(ctx, fc, "acme", "api", preset.OverlayPath)
	assert.False(t, overlayNeedsAdoption(found, data))
	assert.False(t, overlayNeedsAdoption(false, nil))

	fc.GetFileContentErrors = map[string]error{path: fmt.Errorf("boom")}
	_, _, err = readExistingFile(ctx, fc, "acme", "api", preset.OverlayPath)
	require.Error(t, err)
}

// An existing zero-byte .fullsend/config.yaml is an existing, markerless
// file that requires adoption, not an absent one (#8218).
func TestZeroByteOverlayRequiresAdoption(t *testing.T) {
	ctx := context.Background()
	path := "acme/api/" + preset.OverlayPath

	t.Run("preflight", func(t *testing.T) {
		m := newConvergeManifest("acme/api")
		fc := newFakeClientForBatch("acme/api")
		fc.FileContents[path] = []byte{}
		adoption, err := PreflightManagedConfig(ctx, m, newTestClientFactory(fc), nil)
		require.NoError(t, err)
		require.Len(t, adoption, 1)
		assert.Contains(t, adoption[0].Guidance, "adoption required")
	})
	t.Run("writeback leaves manifest alone", func(t *testing.T) {
		m := newConvergeManifest("acme/api")
		fc := newFakeClientForBatch("acme/api")
		fc.FileContents[path] = []byte{}
		names, err := EnsureManagedConfigDefaults(ctx, ManagedConfigWritebackConfig{Manifest: m}, newTestClientFactory(fc), nil)
		require.NoError(t, err)
		assert.Empty(t, names, "an existing overlay is not a first install")
	})
	t.Run("converge on an installed repo", func(t *testing.T) {
		m := newConvergeManifest("acme/api")
		fc := forge.NewFakeClient()
		fc.FileContents[path] = []byte{}
		resolved := managedResolved(t, fc, m, "acme", "api")
		files, actions := convergeManagedConfigFiles(ctx, resolved, desiredFor(t, m), false, noopProgress)
		assert.Empty(t, files, "the zero-byte file must not be overwritten")
		require.Len(t, actions, 1)
		assert.Equal(t, ActionAdoptionRequired, actions[0].Action)
	})
	t.Run("converge read error", func(t *testing.T) {
		m := newConvergeManifest("acme/api")
		fc := forge.NewFakeClient()
		fc.GetFileContentErrors = map[string]error{path: fmt.Errorf("boom")}
		resolved := managedResolved(t, fc, m, "acme", "api")
		files, actions := convergeManagedConfigFiles(ctx, resolved, desiredFor(t, m), false, noopProgress)
		assert.Empty(t, files)
		require.Len(t, actions, 1)
		assert.Equal(t, "error", actions[0].Action)
	})
	t.Run("fresh install", func(t *testing.T) {
		fc := newFakeClientForBatch("acme/api")
		fc.FileContents[path] = []byte{}
		m := newConvergeManifest("acme/api")
		sc := &spyScaffoldCommit{}
		result, err := Converge(ctx, convergeCfgWithDefaults(m), newTestClientFactory(fc), sc.fn(), noopProgress)
		require.NoError(t, err)
		require.Error(t, result.Results[0].Error, "a fresh install blocked on adoption fails")
		assert.Contains(t, result.Results[0].Error.Error(), "adoption required")
		assert.False(t, result.Results[0].Installed)
		assert.Empty(t, sc.files, "adoption-required install must not commit any scaffold")
		assertNoForgeWrites(t, fc)
		var sawAdoption bool
		for _, a := range result.Results[0].Actions {
			if a.Component == preset.OverlayPath && strings.Contains(a.Detail, "adoption required") {
				sawAdoption = true
			}
		}
		assert.True(t, sawAdoption, "actions: %v", result.Results[0].Actions)
	})
	t.Run("status without components", func(t *testing.T) {
		m := newConvergeManifest("acme/api")
		fc := forge.NewFakeClient()
		fc.FileContents[path] = []byte{}
		result, err := Status(ctx, m, newTestClientFactory(fc), 2, []string{"acme/api"})
		require.NoError(t, err)
		r := result.Repos[0]
		require.False(t, r.Installed)
		require.Len(t, r.Drifts, 1)
		assert.Equal(t, preset.OverlayPath, r.Drifts[0].Field)
		assert.Contains(t, r.Drifts[0].Expected, "adoption required")
		assert.NotEmpty(t, r.Drifts[0].Detail)
	})
	t.Run("effective overlay keeps the existing file", func(t *testing.T) {
		m := newConvergeManifest("acme/api")
		fc := forge.NewFakeClient()
		fc.FileContents[path] = []byte{}
		resolved := managedResolved(t, fc, m, "acme", "api")
		d := convergeDiscovery{resolved: resolved, repo: ResolvedRepo{Owner: "acme", Repo: "api"}, managedConfig: desiredFor(t, m)}
		got, err := effectiveConfigOverlay(ctx, d)
		require.NoError(t, err)
		assert.Equal(t, []byte{}, got)

		fc.GetFileContentErrors = map[string]error{path: fmt.Errorf("boom")}
		_, err = effectiveConfigOverlay(ctx, d)
		require.Error(t, err)
	})
}

// Status reports overlay drift for every managed repo, including one with
// no Fullsend components, and shows how to adopt a markerless overlay.
func TestStatus_NoComponentsOverlayDrift(t *testing.T) {
	ctx := context.Background()
	path := "acme/api/" + preset.OverlayPath

	run := func(t *testing.T, m *Manifest, fc *forge.FakeClient) RepoStatus {
		t.Helper()
		result, err := Status(ctx, m, newTestClientFactory(fc), 2, []string{"acme/api"})
		require.NoError(t, err)
		require.Len(t, result.Repos, 1)
		require.Empty(t, result.Repos[0].Error)
		require.False(t, result.Repos[0].Installed)
		return result.Repos[0]
	}

	t.Run("markerless overlay shows entry and difference", func(t *testing.T) {
		m := newConvergeManifest("acme/api")
		m.Defaults.Config = mustManagedConfig(t, "kill_switch: true\n")
		fc := forge.NewFakeClient()
		fc.FileContents[path] = []byte("kill_switch: false\nversion: \"1\"\n")
		r := run(t, m, fc)
		require.Len(t, r.Drifts, 1)
		d := r.Drifts[0]
		assert.Equal(t, "managed configuration (adoption required)", d.Expected)
		assert.Contains(t, d.Detail, "proposed repos.yaml entry for acme/api")
		assert.Contains(t, d.Detail, "version: \"1\"")
		assert.Contains(t, d.Detail, "- kill_switch: false")
		assert.Contains(t, d.Detail, "+ kill_switch: true")
	})
	t.Run("marked overlay with different content", func(t *testing.T) {
		m := newConvergeManifest("acme/api")
		m.Defaults.Config = mustManagedConfig(t, "kill_switch: true\n")
		fc := forge.NewFakeClient()
		fc.FileContents[path] = []byte(managedConfigMarker + "kill_switch: false\n")
		r := run(t, m, fc)
		require.Len(t, r.Drifts, 1)
		assert.Equal(t, "installed content differs", r.Drifts[0].Actual)
		assert.Empty(t, r.Drifts[0].Detail)
	})
	t.Run("matching overlay", func(t *testing.T) {
		m := newConvergeManifest("acme/api")
		fc := forge.NewFakeClient()
		fc.FileContents[path] = desiredFor(t, m)
		assert.Empty(t, run(t, m, fc).Drifts)
	})
	t.Run("missing overlay is not drift before install", func(t *testing.T) {
		assert.Empty(t, run(t, newConvergeManifest("acme/api"), forge.NewFakeClient()).Drifts)
	})
	t.Run("overlay read error", func(t *testing.T) {
		m := newConvergeManifest("acme/api")
		fc := forge.NewFakeClient()
		fc.GetFileContentErrors = map[string]error{path: fmt.Errorf("boom")}
		result, err := Status(ctx, m, newTestClientFactory(fc), 2, []string{"acme/api"})
		require.NoError(t, err)
		assert.Contains(t, result.Repos[0].Error, "reading "+preset.OverlayPath)
	})
}

func TestManagedConfigExplicitRoles(t *testing.T) {
	var zero = newConvergeManifest("acme/api").GitHub.Repos[0].Config
	_, ok := zero.ExplicitRoles()
	assert.False(t, ok, "an omitted config declares no roles")
	_, ok = mustManagedConfig(t, "kill_switch: true\n").ExplicitRoles()
	assert.False(t, ok, "a block without roles declares none")
	got, ok := mustManagedConfig(t, "roles: [fix]\n").ExplicitRoles()
	assert.True(t, ok)
	assert.Equal(t, []string{"fix"}, got)
}

func TestHasYAMLComments(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want bool
	}{
		{"empty", "", false},
		{"no comments", "kill_switch: true\n", false},
		{"whole-line comment", "# note\nkill_switch: true\n", true},
		{"inline comment", "kill_switch: true # maintenance restriction\n", true},
		{"nested inline comment", "inference:\n  gateway:\n    url: https://x # why\n", true},
		{"foot comment", "kill_switch: true\n# trailing\n", true},
		{"comment-only document", "# nothing else\n", true},
		{"hash inside block scalar", "description: |\n  line one\n  # not a comment\n", false},
		{"hash inside quoted scalar", "description: \"a # b\"\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, hasYAMLComments([]byte(tt.in)))
		})
	}
}

func TestProposedManifestEntry_ExpandsAliasesBeforeRelocation(t *testing.T) {
	existing := []byte("agents:\n  - name: code\n    runtime: &rt pi\n" +
		"runtime: *rt\n")
	current, err := overlayMapping(existing)
	require.NoError(t, err)

	got := proposedManifestEntry(adoptionCfg(), current)

	// The anchor is dropped and the alias expanded, so the suggested
	// entry parses on its own with the aliased value intact.
	assert.NotContains(t, got, "*rt")
	assert.NotContains(t, got, "&rt")
	var parsed []map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(got), &parsed))
	require.Len(t, parsed, 1)
	cfg, hasConfig := parsed[0]["config"].(map[string]any)
	require.True(t, hasConfig)
	assert.Equal(t, "pi", cfg["runtime"], "runtime moves under config like every other setting")
	_, siblingRuntime := parsed[0]["runtime"]
	assert.False(t, siblingRuntime, "no sibling runtime key is suggested")
}

func TestProposedManifestEntry_CommentsEveryLineOfMultilineNote(t *testing.T) {
	noteLines := func(t *testing.T, existing string) []string {
		t.Helper()
		current, err := overlayMapping([]byte(existing))
		require.NoError(t, err)
		got := proposedManifestEntry(adoptionCfg(), current)

		// The snippet must stay valid YAML holding only the entry.
		var parsed []map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(got), &parsed))
		require.Len(t, parsed, 1)

		lines := strings.Split(got, "\n")
		start := -1
		for i, l := range lines {
			if strings.HasPrefix(l, "# note: repos.yaml cannot hold these settings as written") {
				start = i
				break
			}
		}
		require.GreaterOrEqual(t, start, 0, "snippet carries the note:\n%s", got)
		for _, l := range lines[start:] {
			assert.True(t, strings.HasPrefix(l, "#"), "note line %q is not commented out", l)
		}
		return lines[start:]
	}

	t.Run("two strict-decode failures", func(t *testing.T) {
		lines := noteLines(t, "tracker:\n  github:\n    allowed_targetz: []\n    also_not_real: 1\n")
		assert.GreaterOrEqual(t, len(lines), 2)
		note := strings.Join(lines, "\n")
		assert.Contains(t, note, "allowed_targetz")
		assert.Contains(t, note, "also_not_real")
	})

	t.Run("single strict-decode failure", func(t *testing.T) {
		lines := noteLines(t, "create_issues: true\n")
		assert.Len(t, lines, 1)
	})
}
