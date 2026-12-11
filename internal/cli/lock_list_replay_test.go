package cli

import (
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/lock"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// Acceptance tests: lock replay runs the locked revision of list URLs.
//
// `fullsend lock` composes a harness without an event, so an overlay whose
// trigger matches only with an event is invisible to it: the lock records
// the skills, providers and openshell.profiles URL entries under the pins
// the harness has without the overlay. At `fullsend run` time the overlay
// matches, and the harness handed to resolveFromLock holds either the same
// URL pinned to another revision or a list URL the lock has no entry
// for. Replay must fail in both cases naming the field and URL —
// never silently run the locked revision or drop the entry — and leave the
// harness unchanged so the caller falls back to normal resolution. An
// overlay that keeps the locked pins must keep replaying from the locked
// content, diamond dependencies included.

// Re-pin: an event-keyed overlay re-pins a skills URL the lock holds to
// another revision; replay fails naming the field and URL instead of
// running the locked revision.
func TestResolveFromLock_OverlayRepinsSkillURL(t *testing.T) {
	lockedContent := []byte("v1 body")
	lockedHash := fetch.ComputeSHA256(lockedContent)
	repinnedHash := fetch.ComputeSHA256([]byte("v2 body"))
	const skillURL = "https://example.com/skills/shared.md"

	root := t.TempDir()
	// The locked revision is in cache, so a pin mismatch is the only reason
	// this replay can fail.
	require.NoError(t, fetch.CachePut(root, skillURL, lockedContent))

	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "skills[0]", URL: skillURL, SHA256: lockedHash},
	}}

	newHarness := func() *harness.Harness {
		return &harness.Harness{
			Agent:                  "agents/code.md",
			Skills:                 []harness.SkillEntry{{Source: skillURL + "#sha256=" + repinnedHash}},
			AllowedRemoteResources: []string{"https://example.com/"},
		}
	}
	h := newHarness()
	// An independent copy: no slice, map or pointer is shared with h.
	want := newHarness()

	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "skills[0]")
	assert.Contains(t, err.Error(), skillURL)
	assert.Equal(t, want, h, "the harness is unchanged so run falls back to normal resolution")
}

// Re-pin: a file-type skill that holds its own lock entry and is also the
// parent of a skills[<parentURL>:dep<N>] transitive field — an overlay that
// matched only at run time inserted another skill before it (shifting its
// slot) and re-pinned it — must fail replay naming the field and URL, not
// escape the check as a parent and be dropped silently: the parent
// exemption covers only URLs with no lock entry of their own.
func TestResolveFromLock_OverlayRepinsTransitiveParentSkillURL(t *testing.T) {
	parentContent := []byte("v1 parent body")
	parentHash := fetch.ComputeSHA256(parentContent)
	repinnedHash := fetch.ComputeSHA256([]byte("v2 parent body"))
	depContent := []byte("dep skill body")
	depHash := fetch.ComputeSHA256(depContent)
	const parentURL = "https://example.com/skills/parent.md"
	const depURL = "https://example.com/skills/dep.md"

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, parentURL, parentContent))
	require.NoError(t, fetch.CachePut(root, depURL, depContent))

	// The lock's no-event composition held the parent at skills[0]; its
	// transitive dependency is recorded under the parent's URL.
	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "skills[0]", URL: parentURL, SHA256: parentHash},
		{Field: "skills[https://example.com/skills/parent.md:dep0]", URL: depURL, SHA256: depHash},
	}}

	newHarness := func() *harness.Harness {
		return &harness.Harness{
			Agent: "agents/code.md",
			Skills: []harness.SkillEntry{
				// The overlay inserted the dependency as a direct skill
				// before the parent, keeping the locked pin.
				{Source: depURL + "#sha256=" + depHash},
				// It shifted the parent to skills[1] and re-pinned it.
				{Source: parentURL + "#sha256=" + repinnedHash},
			},
			AllowedRemoteResources: []string{"https://example.com/"},
		}
	}
	h := newHarness()
	want := newHarness()

	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "skills[1]")
	assert.Contains(t, err.Error(), parentURL)
	assert.Equal(t, want, h, "the harness is unchanged so run falls back to normal resolution")
}

// Re-pin: the same on a providers URL.
func TestResolveFromLock_OverlayRepinsProviderURL(t *testing.T) {
	lockedContent := []byte("name: my-provider\ntype: anthropic\n")
	lockedHash := fetch.ComputeSHA256(lockedContent)
	repinnedHash := fetch.ComputeSHA256([]byte("name: my-provider\ntype: anthropic\n# v2\n"))
	const providerURL = "https://example.com/providers/my.yaml"

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, providerURL, lockedContent))

	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "providers[0]", URL: providerURL, SHA256: lockedHash},
	}}

	newHarness := func() *harness.Harness {
		return &harness.Harness{
			Agent:                  "agents/code.md",
			Providers:              []string{providerURL + "#sha256=" + repinnedHash},
			AllowedRemoteResources: []string{"https://example.com/"},
		}
	}
	h := newHarness()
	want := newHarness()

	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "providers[0]")
	assert.Contains(t, err.Error(), providerURL)
	assert.Equal(t, want, h, "the harness is unchanged so run falls back to normal resolution")
}

// Re-pin: the same on an openshell.profiles URL.
func TestResolveFromLock_OverlayRepinsProfileURL(t *testing.T) {
	lockedContent := []byte("id: anthropic\nname: Anthropic\n")
	lockedHash := fetch.ComputeSHA256(lockedContent)
	repinnedHash := fetch.ComputeSHA256([]byte("id: anthropic\nname: Anthropic v2\n"))
	const profileURL = "https://example.com/profiles/anthropic.yaml"

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, profileURL, lockedContent))

	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "openshell.profiles[0]", URL: profileURL, SHA256: lockedHash},
	}}

	newHarness := func() *harness.Harness {
		return &harness.Harness{
			Agent: "agents/code.md",
			OpenShell: &harness.OpenShellConfig{
				Profiles: []string{profileURL + "#sha256=" + repinnedHash},
			},
			AllowedRemoteResources: []string{"https://example.com/"},
		}
	}
	h := newHarness()
	want := newHarness()

	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "openshell.profiles[0]")
	assert.Contains(t, err.Error(), profileURL)
	assert.Equal(t, want, h, "the harness is unchanged so run falls back to normal resolution")
}

// Added URL: an event-keyed overlay adds a skills URL the lock has no entry for;
// replay fails naming it instead of silently dropping it.
func TestResolveFromLock_OverlayAddedSkillURLFails(t *testing.T) {
	lockedContent := []byte("locked skill body")
	lockedHash := fetch.ComputeSHA256(lockedContent)
	const lockedURL = "https://example.com/skills/locked.md"
	const addedURL = "https://example.com/skills/added.md"
	addedHash := fetch.ComputeSHA256([]byte("added skill body"))

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, lockedURL, lockedContent))

	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "skills[0]", URL: lockedURL, SHA256: lockedHash},
	}}

	newHarness := func() *harness.Harness {
		return &harness.Harness{
			Agent: "agents/code.md",
			Skills: []harness.SkillEntry{
				{Source: lockedURL + "#sha256=" + lockedHash},
				{Source: addedURL + "#sha256=" + addedHash},
			},
			AllowedRemoteResources: []string{"https://example.com/"},
		}
	}
	h := newHarness()
	want := newHarness()

	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "skills[1]")
	assert.Contains(t, err.Error(), addedURL)
	assert.Equal(t, want, h, "the harness is unchanged so run falls back to normal resolution")
}

// Added URL: an overlay adds a providers URL the lock has no entry for.
func TestResolveFromLock_OverlayAddedProviderURLFails(t *testing.T) {
	lockedContent := []byte("name: my-provider\ntype: anthropic\n")
	lockedHash := fetch.ComputeSHA256(lockedContent)
	const lockedURL = "https://example.com/providers/locked.yaml"
	const addedURL = "https://example.com/providers/added.yaml"
	addedHash := fetch.ComputeSHA256([]byte("name: added-provider\ntype: anthropic\n"))

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, lockedURL, lockedContent))

	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "providers[0]", URL: lockedURL, SHA256: lockedHash},
	}}

	newHarness := func() *harness.Harness {
		return &harness.Harness{
			Agent:                  "agents/code.md",
			Providers:              []string{lockedURL + "#sha256=" + lockedHash, addedURL + "#sha256=" + addedHash},
			AllowedRemoteResources: []string{"https://example.com/"},
		}
	}
	h := newHarness()
	want := newHarness()

	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "providers[1]")
	assert.Contains(t, err.Error(), addedURL)
	assert.Equal(t, want, h, "the harness is unchanged so run falls back to normal resolution")
}

// Added URL: an overlay adds an openshell.profiles URL the lock has no entry for.
func TestResolveFromLock_OverlayAddedProfileURLFails(t *testing.T) {
	lockedContent := []byte("id: anthropic\nname: Anthropic\n")
	lockedHash := fetch.ComputeSHA256(lockedContent)
	const lockedURL = "https://example.com/profiles/locked.yaml"
	const addedURL = "https://example.com/profiles/added.yaml"
	addedHash := fetch.ComputeSHA256([]byte("id: added\nname: Added\n"))

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, lockedURL, lockedContent))

	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "openshell.profiles[0]", URL: lockedURL, SHA256: lockedHash},
	}}

	newHarness := func() *harness.Harness {
		return &harness.Harness{
			Agent: "agents/code.md",
			OpenShell: &harness.OpenShellConfig{
				Profiles: []string{lockedURL + "#sha256=" + lockedHash, addedURL + "#sha256=" + addedHash},
			},
			AllowedRemoteResources: []string{"https://example.com/"},
		}
	}
	h := newHarness()
	want := newHarness()

	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "openshell.profiles[1]")
	assert.Contains(t, err.Error(), addedURL)
	assert.Equal(t, want, h, "the harness is unchanged so run falls back to normal resolution")
}

// Locked pins kept: an overlay that keeps the locked pins — the no-event composition
// the lock recorded — replays successfully with the locked content for every
// list field.
func TestResolveFromLock_OverlayKeepsLockedListPins(t *testing.T) {
	skillContent := []byte("locked skill body")
	skillHash := fetch.ComputeSHA256(skillContent)
	providerContent := []byte("name: my-provider\ntype: anthropic\n")
	providerHash := fetch.ComputeSHA256(providerContent)
	profileContent := []byte("id: anthropic\nname: Anthropic\n")
	profileHash := fetch.ComputeSHA256(profileContent)
	const skillURL = "https://example.com/skills/locked.md"
	const providerURL = "https://example.com/providers/locked.yaml"
	const profileURL = "https://example.com/profiles/locked.yaml"

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, skillURL, skillContent))
	require.NoError(t, fetch.CachePut(root, providerURL, providerContent))
	require.NoError(t, fetch.CachePut(root, profileURL, profileContent))

	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "skills[0]", URL: skillURL, SHA256: skillHash},
		{Field: "providers[0]", URL: providerURL, SHA256: providerHash},
		{Field: "openshell.profiles[0]", URL: profileURL, SHA256: profileHash},
	}}

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Skills:                 []harness.SkillEntry{{Source: skillURL + "#sha256=" + skillHash}},
		Providers:              []string{providerURL + "#sha256=" + providerHash},
		OpenShell:              &harness.OpenShellConfig{Profiles: []string{profileURL + "#sha256=" + profileHash}},
		AllowedRemoteResources: []string{"https://example.com/"},
	}

	result, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.NoError(t, err)

	require.Len(t, h.Skills, 1)
	require.False(t, harness.IsURL(h.Skills[0].Source), "the skill resolves to the cache path")
	got, err := os.ReadFile(h.Skills[0].Source)
	require.NoError(t, err)
	assert.Equal(t, skillContent, got, "the locked revision is used")

	require.Len(t, result.Providers, 1)
	assert.Equal(t, "my-provider", result.Providers[0].Def.Name)
	assert.Empty(t, h.Providers, "provider URL entries are consumed via the resolved list")

	require.Len(t, result.Profiles, 1)
	assert.Equal(t, "anthropic", result.Profiles[0].ID)
	require.NotNil(t, h.OpenShell)
	assert.Empty(t, h.OpenShell.Profiles, "profile URL entries are consumed via the resolved list")
}

// Locked pins kept: the diamond-dependency filter keeps working — a URL skill the lock
// deduplicated under another field (recorded as a transitive dep, so there
// is no skills[N] entry for it) still replays from the locked content when
// the direct reference keeps the locked pin.
func TestResolveFromLock_DiamondDependencyPinnedDirectRef(t *testing.T) {
	sharedContent := []byte("shared skill content")
	sharedHash := fetch.ComputeSHA256(sharedContent)
	const sharedURL = "https://example.com/skills/shared.md"

	root := t.TempDir()
	require.NoError(t, fetch.CachePut(root, sharedURL, sharedContent))

	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "skills[https://example.com/parent:dep0]", URL: sharedURL, SHA256: sharedHash},
	}}

	h := &harness.Harness{
		Agent: "agents/code.md",
		Skills: []harness.SkillEntry{
			{Source: sharedURL + "#sha256=" + sharedHash},
		},
		AllowedRemoteResources: []string{"https://example.com/"},
	}

	_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
	require.NoError(t, err)

	require.Len(t, h.Skills, 1)
	require.False(t, harness.IsURL(h.Skills[0].Source), "the direct reference resolves to the cache path")
	got, err := os.ReadFile(h.Skills[0].Source)
	require.NoError(t, err)
	assert.Equal(t, sharedContent, got)
}

// Docs: the running-agents guide's lock-files section describes the
// fallback for list fields — that an overlay that matched only at run time
// can re-pin or add skills, providers and openshell.profiles URLs the lock
// does not hold, and that run then falls back to normal resolution.
func TestRunningAgentsGuideDescribesListFieldLockFallback(t *testing.T) {
	const docPath = "../../docs/guides/user/running-agents-locally.md"
	data, err := os.ReadFile(docPath)
	require.NoError(t, err)

	const heading = "#### Lock files"
	start := strings.Index(string(data), heading)
	require.GreaterOrEqual(t, start, 0, "could not find the Lock files section in %s", docPath)
	rest := string(data)[start:]
	section := rest
	if end := strings.Index(rest, "\n###"); end >= 0 {
		section = rest[:end]
	}

	for _, token := range []string{"overlay", "skills", "providers", "openshell", "fall"} {
		assert.Contains(t, section, token,
			"the Lock files section must describe the list-field lock fallback (missing %q)", token)
	}
}
