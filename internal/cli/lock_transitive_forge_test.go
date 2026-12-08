package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/gitfetch"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/lock"
	"github.com/fullsend-ai/fullsend/internal/resolve"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// skillNames returns the sorted directory basenames of h's skills.
func skillNames(h *harness.Harness) []string {
	names := make([]string, 0, len(h.Skills))
	for _, s := range h.Skills {
		names = append(names, filepath.Base(s.Source))
	}
	sort.Strings(names)
	return names
}

// TestLockReplay_TransitiveSkillsScopedToRunForge locks a harness whose
// forge.github variant selects skill A and whose forge.gitlab variant selects
// skill B. A depends on N (which depends on N2) and on D; B depends on C and
// on D. The lock holds one entry for both variants, and the shared D is
// recorded under A's parent field only. A run on one platform must replay
// only the transitive skills of the skills it composes (#10163).
func TestLockReplay_TransitiveSkillsScopedToRunForge(t *testing.T) {
	leaf := func(name string) map[string][]byte {
		return map[string][]byte{"SKILL.md": []byte("# Skill " + name)}
	}
	withDeps := func(name string, deps ...string) map[string][]byte {
		fm := "---\ndependencies:\n"
		for _, d := range deps {
			fm += "  - " + d + "\n"
		}
		return map[string][]byte{"SKILL.md": []byte(fm + "---\n# Skill " + name)}
	}
	ref := func(name string, files map[string][]byte) string {
		return name + "#sha256=" + fetch.ComputeTreeHash(files)
	}

	n2 := leaf("n2")
	n := withDeps("n", ref("n2", n2))
	d := leaf("d")
	c := leaf("c")
	a := withDeps("a", ref("d", d), ref("n", n))
	b := withDeps("b", ref("c", c), ref("d", d))
	trees := map[string]map[string][]byte{
		"skills/a": a, "skills/b": b, "skills/c": c,
		"skills/d": d, "skills/n": n, "skills/n2": n2,
	}
	fetcher := func(_ context.Context, _, p, _, _ string) (map[string][]byte, error) {
		if f, ok := trees[p]; ok {
			return f, nil
		}
		return nil, fmt.Errorf("no tree %q", p)
	}

	const base = "https://github.com/test-org/test-repo/tree/main/skills/"
	harnessYAML := fmt.Sprintf(`agent: agents/code.md
role: test
allowed_remote_resources:
  - "https://github.com/test-org/"
forge:
  github:
    skills:
      - %q
  gitlab:
    skills:
      - %q
`, base+ref("a", a), base+ref("b", b))

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "agents", "code.md"), []byte("agent"), 0o644))
	harnessPath := filepath.Join(dir, "harness", "code.yaml")
	require.NoError(t, os.WriteFile(harnessPath, []byte(harnessYAML), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"),
		[]byte("allowed_remote_resources:\n  - \"https://github.com/test-org/\"\n"), 0o644))

	printer := ui.New(io.Discard)
	require.NoError(t, runLock(context.Background(), "code", dir, "", false,
		resolveFlags{treeFetcher: gitfetch.TreeFetchFunc(fetcher), maxDepth: resolve.DefaultMaxDepth}, printer))

	lf, err := lock.Load(filepath.Join(dir, "lock.yaml"))
	require.NoError(t, err)
	entry := lf.Lookup("code")
	require.NotNil(t, entry)
	for _, dep := range entry.Dependencies {
		if dep.URL == base+"d" {
			require.Equal(t, "skills["+base+"a:dep0]", dep.Field, "the shared dependency is recorded under the github variant's parent")
		}
	}

	tests := []struct {
		platform string
		want     []string
	}{
		{platform: "github", want: []string{"a", "d", "n", "n2"}},
		{platform: "gitlab", want: []string{"b", "c", "d"}},
	}
	for _, tt := range tests {
		t.Run(tt.platform, func(t *testing.T) {
			h, _, err := harness.LoadWithBase(context.Background(), harnessPath, harness.ComposeOpts{
				WorkspaceRoot: dir,
				ForgePlatform: tt.platform,
			})
			require.NoError(t, err)
			require.NoError(t, h.ResolveRelativeTo(dir))

			_, err = resolveFromLock(h, entry, "fullsend lock code --update", dir, nil, true, printer)
			require.NoError(t, err)
			assert.Equal(t, tt.want, skillNames(h))
		})
	}
}

// TestResolveFromLock_TransitiveSkillsWithoutForgeVariants: a harness that
// lists every parent skill directly still replays all transitive skills,
// nested ones included.
func TestResolveFromLock_TransitiveSkillsWithoutForgeVariants(t *testing.T) {
	const base = "https://github.com/test-org/test-repo/tree/main/skills/"
	n2 := map[string][]byte{"SKILL.md": []byte("# n2")}
	n := map[string][]byte{"SKILL.md": []byte("---\ndependencies:\n  - n2#sha256=" + fetch.ComputeTreeHash(n2) + "\n---\n# n")}
	c := map[string][]byte{"SKILL.md": []byte("# c")}
	a := map[string][]byte{"SKILL.md": []byte("---\ndependencies:\n  - n#sha256=" + fetch.ComputeTreeHash(n) + "\n---\n# a")}
	b := map[string][]byte{"SKILL.md": []byte("---\ndependencies:\n  - c#sha256=" + fetch.ComputeTreeHash(c) + "\n---\n# b")}

	root := t.TempDir()
	trees := []struct {
		name, field string
		files       map[string][]byte
	}{
		{"n2", "skills[" + base + "n:dep0]", n2},
		{"n", "skills[" + base + "a:dep0]", n},
		{"a", "skills[0]", a},
		{"c", "skills[" + base + "b:dep0]", c},
		{"b", "skills[1]", b},
	}
	var deps []lock.DependencyEntry
	for _, tr := range trees {
		hash, err := fetch.CachePutDir(root, base+tr.name, tr.files)
		require.NoError(t, err)
		deps = append(deps, lock.DependencyEntry{Field: tr.field, URL: base + tr.name, SHA256: hash, Type: "directory"})
	}

	h := &harness.Harness{
		Agent: "agents/code.md",
		Skills: []harness.SkillEntry{
			{Source: base + "a#sha256=" + fetch.ComputeTreeHash(a)},
			{Source: base + "b#sha256=" + fetch.ComputeTreeHash(b)},
		},
		AllowedRemoteResources: []string{"https://github.com/test-org/"},
	}
	_, err := resolveFromLock(h, &lock.HarnessLock{Dependencies: deps}, "fullsend lock --update", root, nil, false, ui.New(io.Discard))
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b", "c", "n", "n2"}, skillNames(h))
}

// TestResolveFromLock_TransitiveSkillOfUnselectedParent: a transitive entry
// whose parent the run does not compose is verified in the cache but not
// appended as a skill.
func TestResolveFromLock_TransitiveSkillOfUnselectedParent(t *testing.T) {
	const base = "https://github.com/test-org/test-repo/tree/main/skills/"
	c := map[string][]byte{"SKILL.md": []byte("# c")}
	a := map[string][]byte{"SKILL.md": []byte("# a")}

	root := t.TempDir()
	cHash, err := fetch.CachePutDir(root, base+"c", c)
	require.NoError(t, err)
	aHash, err := fetch.CachePutDir(root, base+"a", a)
	require.NoError(t, err)

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Skills:                 []harness.SkillEntry{{Source: base + "a#sha256=" + aHash}},
		AllowedRemoteResources: []string{"https://github.com/test-org/"},
	}
	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "skills[0]", URL: base + "a", SHA256: aHash, Type: "directory"},
		{Field: "skills[" + base + "b:dep0]", URL: base + "c", SHA256: cHash, Type: "directory"},
	}}
	res, err := resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, ui.New(io.Discard))
	require.NoError(t, err)
	assert.Len(t, res.Deps, 2)
	assert.Equal(t, []string{"a"}, skillNames(h))
}

// TestResolveFromLock_TransitiveWalkErrorsLeaveHarnessUnchanged: a selected
// skill whose cached SKILL.md cannot be read or parsed fails the replay with
// the harness unchanged, so the run can fall back to normal resolution.
func TestResolveFromLock_TransitiveWalkErrorsLeaveHarnessUnchanged(t *testing.T) {
	const skillURL = "https://github.com/test-org/test-repo/tree/main/skills/a"
	tests := []struct {
		name    string
		files   map[string][]byte
		wantErr string
	}{
		{
			name:    "malformed frontmatter",
			files:   map[string][]byte{"SKILL.md": []byte("---\ndependencies: [\n---\n# a")},
			wantErr: "cached SKILL.md of " + skillURL,
		},
		{
			name:    "bad dependency ref",
			files:   map[string][]byte{"SKILL.md": []byte("---\ndependencies:\n  - \"%zz\"\n---\n# a")},
			wantErr: `resolving dependency ref "%zz" from ` + skillURL,
		},
		{
			name:    "unreadable SKILL.md",
			files:   map[string][]byte{"SKILL.md/x": []byte("x")},
			wantErr: "reading cached SKILL.md of " + skillURL,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			hash, err := fetch.CachePutDir(root, skillURL, tt.files)
			require.NoError(t, err)

			newHarness := func() *harness.Harness {
				return &harness.Harness{
					Agent:                  "agents/code.md",
					Skills:                 []harness.SkillEntry{{Source: skillURL + "#sha256=" + hash}},
					AllowedRemoteResources: []string{"https://github.com/test-org/"},
				}
			}
			entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
				{Field: "skills[0]", URL: skillURL, SHA256: hash, Type: "directory"},
			}}
			h := newHarness()
			_, err = resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, ui.New(io.Discard))
			require.ErrorContains(t, err, tt.wantErr)
			assert.Equal(t, newHarness(), h)
		})
	}
}

// TestResolveFromLock_SelectedSkillWithoutSkillMD: a cached skill tree with
// no SKILL.md declares no dependencies, as in normal resolution.
func TestResolveFromLock_SelectedSkillWithoutSkillMD(t *testing.T) {
	const skillURL = "https://github.com/test-org/test-repo/tree/main/skills/a"
	root := t.TempDir()
	hash, err := fetch.CachePutDir(root, skillURL, map[string][]byte{"README.md": []byte("no marker")})
	require.NoError(t, err)

	h := &harness.Harness{
		Agent:                  "agents/code.md",
		Skills:                 []harness.SkillEntry{{Source: skillURL + "#sha256=" + hash}},
		AllowedRemoteResources: []string{"https://github.com/test-org/"},
	}
	entry := &lock.HarnessLock{Dependencies: []lock.DependencyEntry{
		{Field: "skills[0]", URL: skillURL, SHA256: hash, Type: "directory"},
	}}
	_, err = resolveFromLock(h, entry, "fullsend lock --update", root, nil, false, ui.New(io.Discard))
	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, skillNames(h))
}
