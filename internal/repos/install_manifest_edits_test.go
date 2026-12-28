package repos

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// applyManifestEdits applies edits to the manifest file at path with
// `fullsend repos set` semantics, the syntax the edits promise.
func applyManifestEdits(t *testing.T, path string, edits []ManifestEdit) {
	t.Helper()
	for _, e := range edits {
		value, err := json.Marshal(e.Value)
		require.NoError(t, err)
		_, err = SetManifestValue(path, e.Path, string(value))
		require.NoError(t, err, "repos set %s %s", e.Path, value)
	}
}

// requireSameEntry asserts that the manifest at path holds name's entry as
// m does.
func requireSameEntry(t *testing.T, path string, m *Manifest, name string) {
	t.Helper()
	reloaded, err := LoadManifest(context.Background(), path)
	require.NoError(t, err)
	assert.Equal(t, entryYAML(t, m, name), entryYAML(t, reloaded, name))
}

// The install-defaults writeback reports, for an existing entry, the config
// key it set, and for a glob-covered repository the new entry. Applied with
// repos set to the original file, the edits give the same entries.
func TestEnsureManagedConfigDefaults_RecordsEdits(t *testing.T) {
	t.Run("existing entry", func(t *testing.T) {
		m := newConvergeManifest("acme/api", "acme/web")
		original := writebackManifestFile(t, m)
		fc := newFakeClientForBatch("acme/api", "acme/web")

		var edits []ManifestEdit
		_, err := EnsureManagedConfigDefaults(context.Background(), ManagedConfigWritebackConfig{
			Manifest: m, DryRun: true, RepoFilter: []string{"acme/api"},
			RecordEdit: func(e ManifestEdit) { edits = append(edits, e) },
		}, newTestClientFactory(fc), nil)
		require.NoError(t, err)
		require.Equal(t, []ManifestEdit{{
			Owner: "acme", Repo: "api",
			Path: `github.repos["acme/api"].config.tracker`,
			Value: map[string]any{"github": map[string]any{"allowed_targets": map[string]any{
				"repos": []any{"fullsend-ai/fullsend", "fullsend-ai/agents"},
			}}},
		}}, edits)

		applyManifestEdits(t, original, edits)
		requireSameEntry(t, original, m, "acme/api")
	})
	t.Run("new entry from a glob", func(t *testing.T) {
		m := &Manifest{Version: 1, Defaults: testInferenceDefaults(), GitHub: &PlatformConfig{
			Repos: []RepoEntry{{Name: "acme/*", FullsendRef: "v1.2.3"}},
		}}
		original := writebackManifestFile(t, m)
		fc := newFakeClientForBatch("acme/api", "acme/web")

		var edits []ManifestEdit
		_, err := EnsureManagedConfigDefaults(context.Background(), ManagedConfigWritebackConfig{
			Manifest: m, DryRun: true, RepoFilter: []string{"acme/api"},
			RecordEdit: func(e ManifestEdit) { edits = append(edits, e) },
		}, newTestClientFactory(fc), nil)
		require.NoError(t, err)
		require.Len(t, edits, 1)
		assert.Equal(t, `github.repos["acme/api"]`, edits[0].Path)
		value, ok := edits[0].Value.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "v1.2.3", value["fullsend_ref"], "the new entry keeps the glob's settings")
		assert.NotContains(t, value, "name", "the selector names the entry")
		assert.Contains(t, value, "config")

		applyManifestEdits(t, original, edits)
		requireSameEntry(t, original, m, "acme/api")
	})
}

// Trace-key planning reports the trace_context it records, or the new entry
// it carves from a glob, with public keys only: never the seed.
func TestEnsureTraceSigningKeys_RecordsEdits(t *testing.T) {
	t.Run("existing entry", func(t *testing.T) {
		fc, cfg := traceFixture(t, false, "acme/api")
		original := writebackManifestFile(t, cfg.Manifest)

		var edits []ManifestEdit
		plans, _, err := EnsureTraceSigningKeys(context.Background(), TraceKeysConfig{
			Manifest: cfg.Manifest, RecordEdit: func(e ManifestEdit) { edits = append(edits, e) },
		}, newTestClientFactory(fc), nil)
		require.NoError(t, err)
		p := requireTracePlan(t, plans, "acme/api")
		require.Len(t, edits, 1)
		assert.Equal(t, ManifestEdit{Owner: "acme", Repo: "api", Path: `github.repos["acme/api"].config.trace_context`, Value: edits[0].Value}, edits[0])
		value, ok := edits[0].Value.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, manifestTrace(t, cfg.Manifest, "acme/api").InstallationID, value["installation_id"])
		data, err := json.Marshal(edits)
		require.NoError(t, err)
		requireNoSeed(t, []string{string(data)}, p.Key.EncodeSeed())

		applyManifestEdits(t, original, edits)
		requireSameEntry(t, original, cfg.Manifest, "acme/api")
	})
	t.Run("new entry from a glob", func(t *testing.T) {
		m := &Manifest{Version: 1, Defaults: testInferenceDefaults(), GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com", Repos: []RepoEntry{{Name: "acme/*", FullsendRef: "v1.2.3"}},
		}}
		original := writebackManifestFile(t, m)
		fc := newFakeClientForBatch("acme/api", "acme/web")

		var edits []ManifestEdit
		plans, _, err := EnsureTraceSigningKeys(context.Background(), TraceKeysConfig{
			Manifest: m, RepoFilter: []string{"acme/api"}, RecordEdit: func(e ManifestEdit) { edits = append(edits, e) },
		}, newTestClientFactory(fc), nil)
		require.NoError(t, err)
		p := requireTracePlan(t, plans, "acme/api")
		require.Len(t, edits, 1)
		assert.Equal(t, `github.repos["acme/api"]`, edits[0].Path)
		data, err := json.Marshal(edits)
		require.NoError(t, err)
		requireNoSeed(t, []string{string(data)}, p.Key.EncodeSeed())
		assert.Contains(t, string(data), "trace_context")

		applyManifestEdits(t, original, edits)
		requireSameEntry(t, original, m, "acme/api")
	})
}

// With no recorder, nothing is computed.
func TestRecordEntryEdits_NilRecorder(t *testing.T) {
	require.NoError(t, recordEntryEdits(nil, ForgeGitHub, "acme", "api", true, RepoEntry{}, RepoEntry{Name: "acme/api"}))
}

// Unchanged config keys are not reported, and changed ones are reported in
// key order.
func TestRecordEntryEdits_OnlyChangedKeys(t *testing.T) {
	before := RepoEntry{Name: "acme/api", Config: mustManagedConfig(t, "roles: [triage]\n")}
	after := RepoEntry{Name: "acme/api", Config: mustManagedConfig(t, "roles: [triage]\ntracker:\n  github:\n    allowed_targets:\n      repos: [a/b]\n")}
	var edits []ManifestEdit
	require.NoError(t, recordEntryEdits(func(e ManifestEdit) { edits = append(edits, e) }, ForgeGitHub, "acme", "api", false, before, after))
	require.Len(t, edits, 1)
	assert.Equal(t, `github.repos["acme/api"].config.tracker`, edits[0].Path)

	edits = nil
	require.NoError(t, recordEntryEdits(func(e ManifestEdit) { edits = append(edits, e) }, ForgeGitHub, "acme", "api", false, after, after))
	assert.Empty(t, edits)
}
