package cli

import (
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/lock"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// The list-entry guard checks the recorded entry's role as well as its URL
// and pin: an overlay whose `when` matches only with an event can add a URL
// whose unchanged URL and pin the lock already records under a different
// list role — a provider URL the lock holds only as a profile, a skills URL
// it holds only as a plugin. A URL-and-pin check alone would pass the entry,
// and replay's cleanup would then strip the list entry without rebuilding it,
// returning success without the entry and without the caller's fallback: the
// same silent drop the no-entry and pin-mismatch arms refuse.
//
// The acceptance tests in lock_list_replay_test.go stay as they are; these
// rows pin the role arm on the same fixtures' pattern.

// Role mismatch: an event overlay adds a providers URL whose unchanged URL
// and pin the lock records only as an openshell profile. Replay must fail
// naming the field, the URL and the recorded role, not strip the provider
// from the list and report success.
func TestResolveFromLock_OverlayAddsProviderURLLockedOnlyAsProfile(t *testing.T) {
	// Parses as an openshell profile, which is what lock time recorded
	// before the event overlay reused the same URL as a provider.
	lockedContent := []byte("id: anthropic\nname: Anthropic\n")
	lockedHash := fetch.ComputeSHA256(lockedContent)
	const sharedURL = "https://example.com/shared/locked.yaml"

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, sharedURL, lockedContent))

	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "openshell.profiles[0]", URL: sharedURL, SHA256: lockedHash},
	}}

	newHarness := func() *harness.Harness {
		return &harness.Harness{
			Agent:                  "agents/code.md",
			Providers:              []string{sharedURL + "#sha256=" + lockedHash},
			AllowedRemoteResources: []string{"https://example.com/"},
		}
	}
	h := newHarness()
	// An independent copy: no slice, map or pointer is shared with h.
	want := newHarness()

	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "providers[0]")
	assert.Contains(t, err.Error(), sharedURL)
	assert.Contains(t, err.Error(), "openshell.profiles[0]",
		"the refusal names the role the lock recorded the entry under")
	assert.Equal(t, want, h, "the harness is unchanged so run falls back to normal resolution")
}

// Role mismatch: an event overlay also lists as a skill a plugin URL whose
// unchanged URL and pin the lock records only as a plugins entry. Replay
// must fail naming the field and URL, not drop the skill silently.
func TestResolveFromLock_OverlayAddsSkillURLLockedOnlyAsPlugin(t *testing.T) {
	manifestJSON := []byte(`{"name": "exec-plugin"}`)
	pluginFiles := map[string][]byte{"plugin.json": manifestJSON}
	treeHash := fetch.ComputeTreeHash(pluginFiles)
	const pluginURL = "https://github.com/org/repo/tree/main/plugins/exec-plugin"

	root := t.TempDir()
	_, err := fetch.CachePutDir(root, pluginURL, pluginFiles)
	require.NoError(t, err)

	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{
			Field:  "plugins[0]",
			URL:    pluginURL,
			SHA256: treeHash,
			Type:   "directory",
			Files:  []lock.FileEntry{{Path: "plugin.json", SHA256: fetch.ComputeSHA256(manifestJSON)}},
		},
	}}

	newHarness := func() *harness.Harness {
		return &harness.Harness{
			Agent: "agents/code.md",
			Plugins: []harness.PluginSpec{
				{Path: pluginURL + "#sha256=" + treeHash},
			},
			// What the event overlay added: the same URL as a skill.
			Skills: []harness.SkillEntry{
				{Source: pluginURL + "#sha256=" + treeHash},
			},
			AllowedRemoteResources: []string{"https://github.com/"},
		}
	}
	h := newHarness()
	want := newHarness()

	_, err = resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "skills[0]")
	assert.Contains(t, err.Error(), pluginURL)
	assert.Contains(t, err.Error(), "plugins[0]",
		"the refusal names the role the lock recorded the entry under")
	assert.Equal(t, want, h, "the harness is unchanged so run falls back to normal resolution")
}

// Role kind: an event overlay adds a skill whose unchanged URL and pin the
// lock records only as a skill file override (skills[0].overrides[...], a
// file pinned inside a skill, not a list slot). The override entry matches
// no list role — replay cannot rebuild a skills list entry from it — so the
// role arm must refuse instead of passing it as "skill" and letting the
// cleanup drop the skill on a successful replay.
func TestResolveFromLock_OverlayAddsSkillURLLockedOnlyAsOverride(t *testing.T) {
	overrideContent := []byte("# overridden skill file\n")
	overrideHash := fetch.ComputeSHA256(overrideContent)
	const overrideURL = "https://example.com/skills/override.md"

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, overrideURL, overrideContent))

	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "skills[0].overrides[sub-agents/x.md]", URL: overrideURL, SHA256: overrideHash},
	}}

	newHarness := func() *harness.Harness {
		return &harness.Harness{
			Agent: "agents/code.md",
			// What the event overlay added: the override's own URL as a skill.
			Skills: []harness.SkillEntry{
				{Source: overrideURL + "#sha256=" + overrideHash},
			},
			AllowedRemoteResources: []string{"https://example.com/"},
		}
	}
	h := newHarness()
	want := newHarness()

	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "skills[0]")
	assert.Contains(t, err.Error(), overrideURL)
	assert.Contains(t, err.Error(), "skills[0].overrides[",
		"the refusal names the override field the lock recorded the entry under")
	assert.Equal(t, want, h, "the harness is unchanged so run falls back to normal resolution")
}
