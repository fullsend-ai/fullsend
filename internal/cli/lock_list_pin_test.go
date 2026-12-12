package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/lock"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// Tests for #10367: lock replay must refuse a skills, providers or
// openshell.profiles URL entry that has no lock entry under its own pin.
//
// `fullsend lock` composes the harness without an event, so an overlay that
// matches only with one can re-pin a list URL the lock holds or add one the
// lock lacks. Replay matches entries by URL with the pin dropped and strips
// any URL entry left over, so it used to run the locked revision or drop the
// entry silently and report success.

// lockListPinCase is one list field replay checks: setup caches revision v1
// of the field's URL, returns the lock entry for it, and sets the field's
// values on h.
type lockListPinCase struct {
	field string
	url   string
	v1    []byte
	// put caches content for url under root and returns its lock hash.
	put func(t *testing.T, root string, content []byte) string
	// dep returns the lock entry recording url at hash.
	dep func(hash string) lock.DependencyEntry
	// set sets the field's values on h.
	set func(h *harness.Harness, values []string)
	// get returns the field's values on h.
	get func(h *harness.Harness) []string
}

func lockListPinCases() []lockListPinCase {
	const skillURL = "https://github.com/org/repo/tree/main/skills/s"
	const providerURL = "https://example.com/providers/p.yaml"
	const profileURL = "https://example.com/profiles/p.yaml"
	putFile := func(u string) func(t *testing.T, root string, content []byte) string {
		return func(t *testing.T, root string, content []byte) string {
			t.Helper()
			require.NoError(t, fetch.CachePut(root, u, content))
			return fetch.ComputeSHA256(content)
		}
	}
	return []lockListPinCase{
		{
			field: "skills",
			url:   skillURL,
			v1:    []byte("v1 body"),
			put: func(t *testing.T, root string, content []byte) string {
				t.Helper()
				files := map[string][]byte{"SKILL.md": content}
				_, err := fetch.CachePutDir(root, skillURL, files)
				require.NoError(t, err)
				return fetch.ComputeTreeHash(files)
			},
			dep: func(hash string) lock.DependencyEntry {
				return lock.DependencyEntry{Field: "skills[0]", URL: skillURL, SHA256: hash, Type: "directory"}
			},
			set: func(h *harness.Harness, values []string) {
				h.Skills = nil
				for _, v := range values {
					h.Skills = append(h.Skills, harness.SkillEntry{Source: v})
				}
			},
			get: func(h *harness.Harness) []string {
				var out []string
				for _, s := range h.Skills {
					out = append(out, s.Source)
				}
				return out
			},
		},
		{
			field: "providers",
			url:   providerURL,
			v1:    []byte("name: p\ntype: openai\n"),
			put:   putFile(providerURL),
			dep: func(hash string) lock.DependencyEntry {
				return lock.DependencyEntry{Field: "providers[0]", URL: providerURL, SHA256: hash, Type: "file"}
			},
			set: func(h *harness.Harness, values []string) { h.Providers = values },
			get: func(h *harness.Harness) []string { return h.Providers },
		},
		{
			field: "openshell.profiles",
			url:   profileURL,
			v1:    []byte("id: p\nshell: bash\n"),
			put:   putFile(profileURL),
			dep: func(hash string) lock.DependencyEntry {
				return lock.DependencyEntry{Field: "openshell.profiles[0]", URL: profileURL, SHA256: hash, Type: "file"}
			},
			set: func(h *harness.Harness, values []string) {
				h.OpenShell = &harness.OpenShellConfig{Profiles: values}
			},
			get: func(h *harness.Harness) []string { return h.OpenShellProfiles() },
		},
	}
}

// setupLockListPin caches v1 of tc's URL, returns the lock entry recording it,
// and a harness whose tc field holds values.
func setupLockListPin(t *testing.T, tc lockListPinCase, root string, values func(v1Pin string) []string) (*lock.HarnessLock, *harness.Harness, string) {
	t.Helper()
	v1Pin := tc.put(t, root, tc.v1)
	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{tc.dep(v1Pin)}}
	h := &harness.Harness{
		Agent:                  "agents/code.md",
		AllowedRemoteResources: []string{"https://example.com/", "https://github.com/"},
	}
	tc.set(h, values(v1Pin))
	return entry, h, v1Pin
}

// An overlay that pins a list URL the lock holds to another revision fails
// replay naming the field and URL, and leaves the harness as it was so the
// run falls back to normal resolution.
func TestResolveFromLock_ListURLRepinnedFailsReplay(t *testing.T) {
	v2Pin := fetch.ComputeSHA256([]byte("v2 body"))
	for _, tc := range lockListPinCases() {
		t.Run(tc.field, func(t *testing.T) {
			root := t.TempDir()
			entry, h, v1Pin := setupLockListPin(t, tc, root, func(v1Pin string) []string {
				return []string{tc.url + "#sha256=" + v1Pin, tc.url + "#sha256=" + v2Pin}
			})
			before := append([]string(nil), tc.get(h)...)

			_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
			require.Error(t, err, "replay must refuse a list URL re-pinned to another revision")
			assert.Contains(t, err.Error(), tc.field+"[1] "+tc.url+"#sha256="+v2Pin)
			assert.Contains(t, err.Error(), "is pinned to another revision than the lock file records (the lock records sha256="+v1Pin)
			assert.Contains(t, err.Error(), "resolving without the lock")
			assert.Equal(t, before, tc.get(h), "the harness must be left unchanged for the fallback")
		})
	}
}

// An overlay that adds a list URL the lock has no entry for fails replay
// naming it instead of dropping it.
func TestResolveFromLock_ListURLMissingFromLockFailsReplay(t *testing.T) {
	for _, tc := range lockListPinCases() {
		t.Run(tc.field, func(t *testing.T) {
			root := t.TempDir()
			added := tc.url + "-added"
			entry, h, _ := setupLockListPin(t, tc, root, func(v1Pin string) []string {
				return []string{tc.url + "#sha256=" + v1Pin, added}
			})
			before := append([]string(nil), tc.get(h)...)

			_, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
			require.Error(t, err, "replay must not drop a list URL the lock lacks")
			assert.Contains(t, err.Error(), tc.field+"[1] "+added+" has no entry in the lock file")
			assert.Contains(t, err.Error(), "resolving without the lock")
			assert.Equal(t, before, tc.get(h), "the harness must be left unchanged for the fallback")
		})
	}
}

// An overlay that keeps the locked pin replays the locked content, pinned or
// not.
func TestResolveFromLock_ListURLLockedPinReplays(t *testing.T) {
	for _, tc := range lockListPinCases() {
		for _, pinned := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/pinned=%v", tc.field, pinned), func(t *testing.T) {
				root := t.TempDir()
				entry, h, _ := setupLockListPin(t, tc, root, func(v1Pin string) []string {
					if pinned {
						return []string{tc.url + "#sha256=" + v1Pin}
					}
					return []string{tc.url}
				})

				result, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, true, ui.New(io.Discard))
				require.NoError(t, err)
				for _, v := range tc.get(h) {
					assert.False(t, harness.IsURL(v), "no URL entry may remain after replay: %s", v)
				}
				switch tc.field {
				case "skills":
					require.Len(t, h.Skills, 1)
					got, err := os.ReadFile(filepath.Join(h.Skills[0].Source, "SKILL.md"))
					require.NoError(t, err)
					assert.Equal(t, tc.v1, got)
				case "providers":
					require.Len(t, result.Providers, 1)
					assert.Equal(t, "p", result.Providers[0].Def.Name)
				case "openshell.profiles":
					require.Len(t, result.Profiles, 1)
					assert.Equal(t, "p", result.Profiles[0].ID)
				}
			})
		}
	}
}

// TestResolveFromLock_OverlayProviderRepinEndToEnd locks a harness whose
// top-level providers pin U to the served revision and whose event-only
// overlay adds U at another pin. The lock records only the top-level pin, so
// replaying a run with an event must fail rather than attach the locked
// revision and strip the overlay's entry.
func TestResolveFromLock_OverlayProviderRepinEndToEnd(t *testing.T) {
	providerContent := []byte("name: p\ntype: openai\n")
	srv, policy := newLockTestServer(t, map[string][]byte{"/providers/p.yaml": providerContent})
	providerURL := srv.URL + "/providers/p.yaml"
	lockedPin := fetch.ComputeSHA256(providerContent)
	otherPin := fetch.ComputeSHA256([]byte("name: p\ntype: anthropic\n"))

	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		"agents/code.md": "# code agent\n",
		"harness/code.yaml": fmt.Sprintf(`agent: agents/code.md
role: test
allowed_remote_resources:
  - "%s/"
providers:
  - "%s#sha256=%s"
overlays:
  - when: '"source" in event && event.source.system == "github"'
    providers:
      - "%s#sha256=%s"
`, srv.URL, providerURL, lockedPin, providerURL, otherPin),
		"config.yaml": fmt.Sprintf("allowed_remote_resources:\n  - %q\n", srv.URL+"/"),
	})

	fetch.DefaultPolicy = policy
	t.Cleanup(func() { fetch.DefaultPolicy = fetch.FetchPolicy{} })
	require.NoError(t, runLock(context.Background(), "code", dir, "", false, resolveFlags{}, ui.New(io.Discard)))

	lf, err := lock.Load(filepath.Join(dir, "lock.yaml"))
	require.NoError(t, err)
	entry := lf.Lookup("code")
	require.NotNil(t, entry)
	allowlist := []string{srv.URL + "/"}

	load := func(event map[string]any) *harness.Harness {
		t.Helper()
		h, _, err := harness.LoadWithBase(context.Background(), filepath.Join(dir, "harness", "code.yaml"), harness.ComposeOpts{
			WorkspaceRoot: dir,
			FetchPolicy:   fetch.FetchPolicy{Offline: true},
			OrgAllowlist:  allowlist,
			Event:         event,
		})
		require.NoError(t, err)
		require.NoError(t, h.ResolveRelativeTo(dir))
		return h
	}

	h := load(map[string]any{"source": map[string]any{"system": "github"}})
	require.Equal(t, []string{providerURL + "#sha256=" + lockedPin, providerURL + "#sha256=" + otherPin}, h.Providers)
	_, err = resolveFromLock(h, entry, "fullsend lock --update", dir, allowlist, false, true, ui.New(io.Discard))
	require.Error(t, err, "replay must refuse the overlay's re-pinned provider")
	assert.Contains(t, err.Error(), "providers[1] "+providerURL+"#sha256="+otherPin+" is pinned to another revision")
	assert.Len(t, h.Providers, 2, "the harness must keep both entries for the fallback")

	// Without an event the harness matches the lock and replays as before.
	h = load(nil)
	result, err := resolveFromLock(h, entry, "fullsend lock --update", dir, allowlist, false, true, ui.New(io.Discard))
	require.NoError(t, err)
	assert.Empty(t, h.Providers)
	require.Len(t, result.Providers, 1)
	assert.Equal(t, "p", result.Providers[0].Def.Name)
}
