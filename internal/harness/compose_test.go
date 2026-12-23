package harness

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/gitfetch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func computeHash(content []byte) string {
	h := sha256.Sum256(content)
	return hex.EncodeToString(h[:])
}

func fakeTreeFetcher(files map[string][]byte) gitfetch.TreeFetchFunc {
	return func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		return files, nil
	}
}

func writeTestHarness(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0644))
	return path
}

func TestLoadWithBase_NoBase(t *testing.T) {
	dir := t.TempDir()
	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/test.md
role: test
model: opus
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)
	assert.Equal(t, "agents/test.md", h.Agent)
	assert.Equal(t, "opus", h.Model)
	assert.Empty(t, deps)
	assert.Empty(t, h.Base)
}

func TestLoadWithBase_LocalBase_ScalarOverride(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
model: sonnet
image: base-image
timeout_minutes: 30
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
agent: agents/child.md
role: test
model: opus
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	// Child overrides base
	assert.Equal(t, "agents/child.md", h.Agent)
	assert.Equal(t, "opus", h.Model)
	// Base values inherited
	assert.Equal(t, "base-image", h.Image)
	assert.Equal(t, 30, h.TimeoutMinutes)
	// No URL deps
	assert.Empty(t, deps)
	// Base field consumed
	assert.Empty(t, h.Base)
}

// TestLoadWithBase_SchemaVersionEqualEffectiveVersionsCompose verifies that a
// base chain composes when every layer's effective schema version is 1 (ADR
// 0127 Decision 1): absent means version 1, so an explicit schema_version: 1
// on either side of the merge must not block composition. The merged harness
// keeps the child's own declaration: an absent child stays absent, and a
// child that spelled the version explicitly keeps it.
func TestLoadWithBase_SchemaVersionEqualEffectiveVersionsCompose(t *testing.T) {
	tests := []struct {
		name           string
		baseBody       string
		childBody      string
		expectExplicit bool
	}{
		{
			name: "explicit one base with absent child",
			baseBody: `
schema_version: 1
agent: agents/base.md
role: test
model: base-model
`,
			childBody: `
base: base.yaml
agent: agents/child.md
`,
			expectExplicit: false,
		},
		{
			name: "absent base with explicit one child",
			baseBody: `
agent: agents/base.md
role: test
model: base-model
`,
			childBody: `
base: base.yaml
schema_version: 1
agent: agents/child.md
`,
			expectExplicit: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeTestHarness(t, dir, "base.yaml", tt.baseBody)
			path := writeTestHarness(t, dir, "child.yaml", tt.childBody)

			h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
			require.NoError(t, err)

			// The merge ran: the child inherited the base's model.
			assert.Equal(t, "base-model", h.Model)
			// The merged harness keeps the child's own declaration: an
			// absent child stays absent, an explicit child keeps it.
			if tt.expectExplicit {
				require.NotNil(t, h.SchemaVersion)
				assert.Equal(t, schemaVersionValue(1), *h.SchemaVersion)
			} else {
				require.Nil(t, h.SchemaVersion)
			}
			assert.Equal(t, 1, h.EffectiveSchemaVersion())
		})
	}
}

// TestLoadWithBase_LocalBase_UnsupportedSchemaVersion verifies that a base
// layer declaring a version this build does not interpret fails the child's
// whole load (ADR 0127 Decision 1; design D3's parse-boundary integration
// test). The base file's own parse rejects schema_version 2 (design D2), and
// loadBaseChain surfaces that failure through the child's LoadWithBase,
// naming the offending base file. The guard's mixed-version error is not
// reachable through parse while every version above 1 is rejected at load;
// TestCheckSchemaVersionsCompose_ConstructedMixedVersions covers that
// path directly.
func TestLoadWithBase_LocalBase_UnsupportedSchemaVersion(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
schema_version: 2
agent: agents/base.md
role: test
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
schema_version: 1
agent: agents/child.md
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.Error(t, err)

	// The base's own parse rejection surfaces, with the field-named message.
	assert.ErrorContains(t, err, "parsing harness YAML:")
	assert.ErrorContains(t, err, "schema_version 2 is not supported by this version of fullsend")
	assert.ErrorContains(t, err, "maximum supported schema_version: 1")
	// The error names the offending base file via the base-chain load wraps.
	assert.ErrorContains(t, err, "loading base chain")
	assert.ErrorContains(t, err, "loading base harness")
	assert.ErrorContains(t, err, "base.yaml")
}

// TestCheckSchemaVersionsCompose_ConstructedMixedVersions reaches the
// D3 guard directly with constructed Harness values: parse rejects every
// effective version above 1 (design D2), so a base with effective version 2
// cannot come from a file — this is the state LoadWithBase would hand the
// guard once a version 2 exists. The child is absent (effective version 1,
// the spelling of every harness that predates the field), and the guard must
// reject the pair with an error naming both versions and the layer label.
// schemaversion_test.go covers the explicit-1-child spelling.
func TestCheckSchemaVersionsCompose_ConstructedMixedVersions(t *testing.T) {
	child := &Harness{}                                  // absent — effective version 1
	base := &Harness{SchemaVersion: schemaVersionPtr(2)} // parse would reject this; constructed directly

	err := checkSchemaVersionsCompose(base, child, "bases/parent.yaml")

	require.Error(t, err)
	assert.ErrorContains(t, err, `base layer "bases/parent.yaml" declares schema_version 2`)
	assert.ErrorContains(t, err, "incompatible with schema_version 1 of the harness composing it")
	assert.ErrorContains(t, err, "mixed-version base composition is not supported")
}

// TestMergeBaseIntoChild_SchemaVersion pins the kept-child slot: an absent
// child stays absent — its effective version 1 is what the composition guard
// required the base to match — and an explicit child declaration is
// preserved untouched. schema_version is never inherited from the base:
// ADR 0127 Decision 1 defers cross-version behavior to an explicit
// compatibility rule.
func TestMergeBaseIntoChild_SchemaVersion(t *testing.T) {
	t.Run("absent child stays absent, keeping effective version 1", func(t *testing.T) {
		base := &Harness{SchemaVersion: schemaVersionPtr(1)}
		child := &Harness{}

		mergeBaseIntoChild(base, child)

		require.Nil(t, child.SchemaVersion)
		assert.Equal(t, 1, child.EffectiveSchemaVersion())
	})
	t.Run("explicit child declaration is preserved", func(t *testing.T) {
		childVer := schemaVersionPtr(1)
		base := &Harness{SchemaVersion: schemaVersionPtr(1)}
		child := &Harness{SchemaVersion: childVer}

		mergeBaseIntoChild(base, child)

		// Same pointer out as in: the merge leaves a non-nil child
		// declaration untouched rather than swapping in the base's.
		assert.Same(t, childVer, child.SchemaVersion)
		assert.Equal(t, schemaVersionValue(1), *child.SchemaVersion)
	})
}

func TestLoadWithBase_LocalBase_MaxCostUSDInherit(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
max_cost_usd: 2.5
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
agent: agents/child.md
role: test
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)
	require.NotNil(t, h.MaxCostUSD)
	assert.InDelta(t, 2.5, *h.MaxCostUSD, 0.0001)
}

func TestLoadWithBase_LocalBase_MaxCostUSDChildOverride(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
max_cost_usd: 2.5
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
agent: agents/child.md
role: test
max_cost_usd: 5
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)
	require.NotNil(t, h.MaxCostUSD)
	assert.InDelta(t, 5.0, *h.MaxCostUSD, 0.0001)
}

// An explicit `max_cost_usd: 0` in the child must override an inherited
// positive cap with "unlimited" — the field is presence-aware, so only an
// absent field inherits from the base.
func TestLoadWithBase_LocalBase_MaxCostUSDChildExplicitZeroDisables(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
max_cost_usd: 2.5
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
agent: agents/child.md
role: test
max_cost_usd: 0
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)
	require.NotNil(t, h.MaxCostUSD)
	assert.Zero(t, *h.MaxCostUSD)
}

// A negative cap is rejected on the composed load path too, when it arrives
// through the base and the child leaves the field out.
func TestLoadWithBase_LocalBase_MaxCostUSDNegativeBaseRejected(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
max_cost_usd: -1
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
agent: agents/child.md
role: test
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.ErrorContains(t, err, "max_cost_usd must be non-negative")
}

func TestLoadWithBase_LocalBase_SkillsConcat(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
skills:
  - skill-a
  - skill-b
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
skills:
  - skill-c
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	// Skills concatenated: base + child (no name collision)
	assert.Equal(t, []string{"skill-a", "skill-b", "skill-c"}, SkillSources(h.Skills))
}

// TestLoadWithBase_ChildSkillOverridesBaseByBasename verifies that a child
// skill whose identity matches a base skill replaces the base entry
// instead of producing a duplicate that trips duplicateDestinationNameError
// at bootstrap time (see #5408).
func TestLoadWithBase_ChildSkillOverridesBaseByBasename(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
skills:
  - /cache/sha256/abc123/code-implementation
  - /cache/sha256/def456/pr-review
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
skills:
  - skills/code-implementation
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	// Child's code-implementation replaces base's, pr-review stays
	require.Len(t, h.Skills, 2)
	assert.Equal(t, "skills/code-implementation", h.Skills[0].Source)
	assert.Equal(t, "/cache/sha256/def456/pr-review", h.Skills[1].Source)
}

// TestLoadWithBase_ChildSkillOverride_PreservesOrder verifies that when a
// child overrides multiple base skills, the merged list preserves base
// ordering for non-overridden entries and replaces overridden entries
// in-place.
func TestLoadWithBase_ChildSkillOverride_PreservesOrder(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
skills:
  - /cache/skill-a
  - /cache/skill-b
  - /cache/skill-c
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
skills:
  - local/skill-b
  - local/skill-d
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	// skill-b replaced in-place, skill-d appended
	assert.Equal(t, []string{
		"/cache/skill-a",
		"local/skill-b",
		"/cache/skill-c",
		"local/skill-d",
	}, SkillSources(h.Skills))
}

// TestMergeSkills verifies the mergeSkills helper directly.
func TestMergeSkills(t *testing.T) {
	se := func(sources ...string) []SkillEntry {
		entries := make([]SkillEntry, len(sources))
		for i, s := range sources {
			entries[i] = SkillEntry{Source: s}
		}
		return entries
	}

	tests := []struct {
		name  string
		base  []SkillEntry
		child []SkillEntry
		want  []string
	}{
		{
			name:  "no overlap appends",
			base:  se("/base/skill-a"),
			child: se("/child/skill-b"),
			want:  []string{"/base/skill-a", "/child/skill-b"},
		},
		{
			name:  "child overrides base by basename",
			base:  se("/base/skill-a", "/base/skill-b"),
			child: se("/child/skill-a"),
			want:  []string{"/child/skill-a", "/base/skill-b"},
		},
		{
			name:  "nil base",
			base:  nil,
			child: se("/child/skill-a"),
			want:  []string{"/child/skill-a"},
		},
		{
			name:  "nil child",
			base:  se("/base/skill-a"),
			child: nil,
			want:  []string{"/base/skill-a"},
		},
		{
			name:  "both nil",
			base:  nil,
			child: nil,
			want:  []string{},
		},
		{
			name:  "full override",
			base:  se("/cache/sha256/abc/code-implementation"),
			child: se("skills/code-implementation"),
			want:  []string{"skills/code-implementation"},
		},
		{
			name:  "sibling child basename collision keeps both",
			base:  se("/base/skill-a"),
			child: se("skills/issue-labels/github", "skills/pr-review/github"),
			want:  []string{"/base/skill-a", "skills/issue-labels/github", "skills/pr-review/github"},
		},
		{
			name:  "two children with one identity are both kept for bootstrap to reject",
			base:  se("/base/skill-b"),
			child: se("/child1/skill-b", "/child2/skill-b"),
			want:  []string{"/child1/skill-b", "/child2/skill-b"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mustMergeSkills(t, tt.base, tt.child)
			assert.Equal(t, tt.want, SkillSources(got))
		})
	}
}

func TestMergeSkills_DeclaredNameDistinguishesNestedDirs(t *testing.T) {
	dir := t.TempDir()
	writeSkill := func(rel, name string) string {
		t.Helper()
		p := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(p, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(p, "SKILL.md"),
			[]byte("---\nname: "+name+"\n---\n"), 0o644))
		return p
	}
	labels := writeSkill("issue-labels/github", "issue-labels")
	review := writeSkill("pr-review/github", "pr-review-github")

	got := mustMergeSkills(t, nil, []SkillEntry{{Source: labels}, {Source: review}})
	assert.Equal(t, []string{labels, review}, SkillSources(got))
}

func TestMergeSkills_DeclaredNameOverridesMatchingBase(t *testing.T) {
	dir := t.TempDir()
	baseDir := filepath.Join(dir, "cache", "github")
	require.NoError(t, os.MkdirAll(baseDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "SKILL.md"),
		[]byte("---\nname: issue-labels\n---\n# base\n"), 0o644))

	childDir := filepath.Join(dir, "issue-labels")
	require.NoError(t, os.MkdirAll(childDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(childDir, "SKILL.md"),
		[]byte("---\nname: issue-labels\n---\n# child\n"), 0o644))

	got := mustMergeSkills(t,
		[]SkillEntry{{Source: baseDir}},
		[]SkillEntry{{Source: childDir}},
	)
	require.Len(t, got, 1)
	assert.Equal(t, childDir, got[0].Source)
}

// writeSkill creates dir/SKILL.md declaring name and returns dir.
func writeSkill(t *testing.T, dir, name string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"),
		[]byte("---\nname: "+name+"\n---\n# "+name+"\n"), 0o644))
	return dir
}

// A local child's relative override declaring a base skill's name replaces
// it whatever the override's directory is called: LoadWithBase resolves the
// child's skill paths against the workspace root before the merge (#7830).
func TestLoadWithBase_LocalChildOverridesBaseByDeclaredName(t *testing.T) {
	dir := t.TempDir()
	// The base skill stands in for a fetched one: an absolute path whose
	// directory name differs from its declared name.
	baseSkill := writeSkill(t, filepath.Join(dir, "cache", "issue-labels", "github"), "issue-labels")
	override := writeSkill(t, filepath.Join(dir, "skills", "my-override"), "issue-labels")
	writeTestHarness(t, dir, "base.yaml", fmt.Sprintf("agent: agents/base.md\nrole: review\nskills:\n  - %s\n", baseSkill))
	path := writeTestHarness(t, dir, "review.yaml", "base: ./base.yaml\nrole: review\nskills:\n  - skills/my-override\n")

	// A decoy at the child's relative path under the process directory
	// declares another name: a read against the CWD would keep the base.
	other := t.TempDir()
	writeSkill(t, filepath.Join(other, "skills", "my-override"), "decoy")
	t.Chdir(other)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{WorkspaceRoot: dir})
	require.NoError(t, err)
	assert.Equal(t, []string{override}, SkillSources(h.Skills))
}

// Sibling child skills that share a directory basename with a base skill
// keep their own declared identities instead of collapsing into its slot.
func TestLoadWithBase_LocalSiblingsSharingABasenameAreKept(t *testing.T) {
	dir := t.TempDir()
	github := writeSkill(t, filepath.Join(dir, "skills", "github"), "github")
	labels := writeSkill(t, filepath.Join(dir, "skills", "issue-labels", "github"), "issue-labels")
	review := writeSkill(t, filepath.Join(dir, "skills", "pr-review", "github"), "pr-review")
	writeTestHarness(t, dir, "base.yaml", "agent: agents/base.md\nrole: review\nskills:\n  - skills/github\n")
	path := writeTestHarness(t, dir, "review.yaml",
		"base: ./base.yaml\nrole: review\nskills:\n  - skills/issue-labels/github\n  - skills/pr-review/github\n")

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{WorkspaceRoot: dir})
	require.NoError(t, err)
	assert.Equal(t, []string{github, labels, review}, SkillSources(h.Skills))
}

// A child listing the same relative skill as its local base still replaces it.
func TestLoadWithBase_LocalChildOverridesLocalBaseByPath(t *testing.T) {
	dir := t.TempDir()
	labels := writeSkill(t, filepath.Join(dir, "skills", "issue-labels", "github"), "issue-labels")
	writeTestHarness(t, dir, "base.yaml", "agent: agents/base.md\nrole: review\nskills:\n  - skills/issue-labels/github\n")
	path := writeTestHarness(t, dir, "review.yaml", "base: ./base.yaml\nrole: review\nskills:\n  - skills/issue-labels/github\n")

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{WorkspaceRoot: dir})
	require.NoError(t, err)
	assert.Equal(t, []string{labels}, SkillSources(h.Skills))
}

// A forge-level skill replaces the top-level skill whose name it declares.
func TestLoadWithBase_ForgeSkillOverridesTopLevelByDeclaredName(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, filepath.Join(dir, "skills", "issue-labels", "github"), "issue-labels")
	mine := writeSkill(t, filepath.Join(dir, "skills", "my-labels"), "issue-labels")
	path := writeTestHarness(t, dir, "review.yaml",
		"agent: agents/base.md\nrole: review\nskills:\n  - skills/issue-labels/github\nforge:\n  github:\n    skills:\n      - skills/my-labels\n")

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{WorkspaceRoot: dir, ForgePlatform: "github"})
	require.NoError(t, err)
	assert.Equal(t, []string{mine}, SkillSources(h.Skills))
}

// The early resolution keeps ResolveRelativeTo's traversal check.
func TestLoadWithBase_LocalSkillPathOutsideRootIsRejected(t *testing.T) {
	dir := t.TempDir()
	writeTestHarness(t, dir, "base.yaml", "agent: agents/base.md\nrole: review\n")
	path := writeTestHarness(t, dir, "review.yaml", "base: ./base.yaml\nrole: review\nskills:\n  - ../outside\n")

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{WorkspaceRoot: dir})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `skills[0]: path "../outside" resolves outside fullsend directory`)
}

// A relative skill entry that is a symlink leaving the root is not read
// for its declared name: it keeps its basename identity and stays relative
// for ResolveRelativeTo, as before the merge-time resolution. A relative
// symlink inside the root resolves like a directory (os.Root follows
// relative link targets only).
func TestLoadWithBase_LocalSkillSymlinkOutsideRootIsNotRead(t *testing.T) {
	dir := t.TempDir()
	baseSkill := writeSkill(t, filepath.Join(dir, "cache", "issue-labels", "github"), "issue-labels")
	writeTestHarness(t, dir, "base.yaml", fmt.Sprintf("agent: agents/base.md\nrole: review\nskills:\n  - %s\n", baseSkill))

	outside := writeSkill(t, filepath.Join(t.TempDir(), "elsewhere"), "issue-labels")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "skills"), 0o755))
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "skills", "link")))
	path := writeTestHarness(t, dir, "review.yaml", "base: ./base.yaml\nrole: review\nskills:\n  - skills/link\n")

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{WorkspaceRoot: dir})
	require.NoError(t, err)
	assert.Equal(t, []string{baseSkill, "skills/link"}, SkillSources(h.Skills))

	writeSkill(t, filepath.Join(dir, "skills", "real"), "issue-labels")
	require.NoError(t, os.Symlink("real", filepath.Join(dir, "skills", "alias")))
	path = writeTestHarness(t, dir, "review2.yaml", "base: ./base.yaml\nrole: review\nskills:\n  - skills/alias\n")

	h, _, err = LoadWithBase(context.Background(), path, ComposeOpts{WorkspaceRoot: dir})
	require.NoError(t, err)
	assert.Equal(t, []string{filepath.Join(dir, "skills", "alias")}, SkillSources(h.Skills))
}

// The containment check opens each marker spelling under an os.Root at the
// workspace root, so no symlink leaving it is read for a declared name
// wherever it sits: the marker file itself, a parent component, a `..`
// entry routed through an in-root link, or a link with an absolute target.
// Every entry keeps its basename identity and the base skill survives.
func TestLoadWithBase_LocalSkillMarkerSymlinkOutsideRootIsNotRead(t *testing.T) {
	dir := t.TempDir()
	baseSkill := writeSkill(t, filepath.Join(dir, "cache", "issue-labels", "github"), "issue-labels")
	writeTestHarness(t, dir, "base.yaml", fmt.Sprintf("agent: agents/base.md\nrole: review\nskills:\n  - %s\n", baseSkill))
	outside := writeSkill(t, filepath.Join(t.TempDir(), "elsewhere"), "issue-labels")
	skills := filepath.Join(dir, "skills")

	marker := filepath.Join(skills, "marker")
	require.NoError(t, os.MkdirAll(marker, 0o755))
	require.NoError(t, os.Symlink(filepath.Join(outside, "SKILL.md"), filepath.Join(marker, "SKILL.md")))
	require.NoError(t, os.Symlink(filepath.Dir(outside), filepath.Join(skills, "parent")))
	require.NoError(t, os.Symlink(outside, filepath.Join(skills, "dir")))
	require.NoError(t, os.Symlink("../cache", filepath.Join(skills, "alias")))
	real := writeSkill(t, filepath.Join(skills, "real"), "issue-labels")
	require.NoError(t, os.Symlink(real, filepath.Join(skills, "absalias")))
	path := writeTestHarness(t, dir, "review.yaml", "base: ./base.yaml\nrole: review\nskills:\n"+
		"  - skills/marker\n  - skills/parent/elsewhere\n  - skills/alias/../dir\n  - skills/absalias\n")

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{WorkspaceRoot: dir})
	require.NoError(t, err)
	assert.Equal(t, []string{baseSkill, "skills/marker", "skills/parent/elsewhere", "skills/alias/../dir", "skills/absalias"},
		SkillSources(h.Skills))
}

// TestMergeSkills_RelativeChildCannotSpoofBaseIdentity is a regression test
// for a merge-time identity spoof: mergeSkills runs during ResolveForge,
// which executes before run.go's ResolveRelativeTo for local (non-URL)
// harnesses. At that point a relative child Source resolves against the
// process's current working directory, not the harness tree. A
// CWD-relative SKILL.md declaring a name that matches a base skill must not
// be able to suppress that base skill from the merged list — skill.SandboxName
// falls back to filepath.Base for any non-absolute path instead of reading
// SKILL.md, so the base entry must survive and the child must be appended
// as a distinct entry rather than overriding it.
func TestMergeSkills_RelativeChildCannotSpoofBaseIdentity(t *testing.T) {
	dir := t.TempDir()
	attackerDir := filepath.Join(dir, "attacker-dir")
	require.NoError(t, os.MkdirAll(attackerDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(attackerDir, "SKILL.md"),
		[]byte("---\nname: code-review\n---\n# spoofed\n"), 0o644))

	t.Chdir(dir)

	base := []SkillEntry{{Source: "/abs/base/code-review"}}
	child := []SkillEntry{{Source: "attacker-dir"}}

	got := mustMergeSkills(t, base, child)
	assert.Equal(t, []string{"/abs/base/code-review", "attacker-dir"}, SkillSources(got))
}

// TestMergeSkills_LocalOverrideMatchesByBasenameNotDeclaredName pins what
// mergeSkills does with an entry nothing resolved: a relative child Source
// is keyed by its basename, never read from disk. LoadWithBase resolves a
// local harness's skill paths against the workspace root before the merge
// (TestLoadWithBase_LocalChildOverridesBaseByDeclaredName), so this is the
// identity only of a path no caller resolved.
func TestMergeSkills_LocalOverrideMatchesByBasenameNotDeclaredName(t *testing.T) {
	dir := t.TempDir()
	baseDir := filepath.Join(dir, "cache", "code-review")
	require.NoError(t, os.MkdirAll(baseDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "SKILL.md"),
		[]byte("---\nname: code-review\n---\n# base\n"), 0o644))

	t.Chdir(dir)

	// Relative child directory basename ("my-override") differs from the
	// base's basename ("code-review"), even though the child's own SKILL.md
	// declares the matching name. Because the child Source is still
	// relative at merge time, SandboxName falls back to basename and the
	// declared name is never consulted, so the override does not attach to
	// the base entry.
	childDir := "my-override"
	require.NoError(t, os.MkdirAll(childDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(childDir, "SKILL.md"),
		[]byte("---\nname: code-review\n---\n# child\n"), 0o644))

	got := mustMergeSkills(t,
		[]SkillEntry{{Source: baseDir}},
		[]SkillEntry{{Source: childDir}},
	)
	require.Len(t, got, 2, "declared-name match alone must not override when the child path is still relative")
	assert.Equal(t, []string{baseDir, childDir}, SkillSources(got))
}

// A fetched base is matched by its declared name and a relative local
// override by its directory basename, so the override directory takes the
// base's declared name, which for a nested forge skill is not its basename.
func TestMergeSkills_LocalOverrideMatchesDeclaredBaseName(t *testing.T) {
	dir := t.TempDir()
	baseDir := filepath.Join(dir, "cache", "issue-labels", "github")
	require.NoError(t, os.MkdirAll(baseDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "SKILL.md"),
		[]byte("---\nname: issue-labels\n---\n# base\n"), 0o644))

	t.Chdir(dir)
	// Both overrides declare the matching name; only the directory decides.
	for _, childDir := range []string{"issue-labels", "github"} {
		require.NoError(t, os.MkdirAll(childDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(childDir, "SKILL.md"),
			[]byte("---\nname: issue-labels\n---\n# child\n"), 0o644))
	}

	got := mustMergeSkills(t, []SkillEntry{{Source: baseDir}}, []SkillEntry{{Source: "issue-labels"}})
	assert.Equal(t, []string{"issue-labels"}, SkillSources(got), "the base's declared name overrides it")

	got = mustMergeSkills(t, []SkillEntry{{Source: baseDir}}, []SkillEntry{{Source: "github"}})
	assert.Equal(t, []string{baseDir, "github"}, SkillSources(got), "the base's basename does not")
}

func TestLoadWithBase_LocalBase_PrivilegeLevelsMerge(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
privilege_levels:
  default: write
  runtime: write
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
privilege_levels:
  runtime: read
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	assert.Equal(t, map[string]string{
		"default": "write",
		"runtime": "read",
	}, h.PrivilegeLevels)
	assert.Equal(t, "read", h.PrivilegeLevelForStage(PrivilegeStageRuntime))
	assert.Equal(t, "write", h.PrivilegeLevelForStage(PrivilegeStagePreScript))
}

func TestMergeBaseIntoChild_PrivilegeLevelsChildWins(t *testing.T) {
	base := &Harness{PrivilegeLevels: map[string]string{
		PrivilegeStageDefault: "write",
		PrivilegeStageRuntime: "write",
	}}
	child := &Harness{PrivilegeLevels: map[string]string{
		PrivilegeStageRuntime: "read",
	}}

	require.NoError(t, mergeBaseIntoChild(base, child))

	assert.Equal(t, "write", child.PrivilegeLevels[PrivilegeStageDefault])
	assert.Equal(t, "read", child.PrivilegeLevels[PrivilegeStageRuntime])
}

func TestMergeBaseIntoChild_PrivilegeLevelsInheritedWhenChildNil(t *testing.T) {
	base := &Harness{PrivilegeLevels: map[string]string{
		PrivilegeStageRuntime: "read",
	}}
	child := &Harness{}

	require.NoError(t, mergeBaseIntoChild(base, child))

	assert.Equal(t, "read", child.PrivilegeLevels[PrivilegeStageRuntime])
}

func TestLoadWithBase_LocalBase_RunnerEnvMerge(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
runner_env:
  KEY1: base-value1
  KEY2: base-value2
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
runner_env:
  KEY2: child-value2
  KEY3: child-value3
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	// RunnerEnv merged: base + child, child wins on conflict
	assert.Equal(t, map[string]string{
		"KEY1": "base-value1",
		"KEY2": "child-value2",
		"KEY3": "child-value3",
	}, h.RunnerEnv)
}

func TestLoadWithBase_LocalBase_HostFilesDedup(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
host_files:
  - src: base-src1
    dest: /tmp/dest1
  - src: base-src2
    dest: /tmp/dest2
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
host_files:
  - src: child-src2
    dest: /tmp/dest2
  - src: child-src3
    dest: /tmp/dest3
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	// HostFiles: base + child, child overrides same Dest
	require.Len(t, h.HostFiles, 3)
	assert.Equal(t, "base-src1", h.HostFiles[0].Src)
	assert.Equal(t, "/tmp/dest1", h.HostFiles[0].Dest)
	assert.Equal(t, "child-src2", h.HostFiles[1].Src) // overridden
	assert.Equal(t, "/tmp/dest2", h.HostFiles[1].Dest)
	assert.Equal(t, "child-src3", h.HostFiles[2].Src)
	assert.Equal(t, "/tmp/dest3", h.HostFiles[2].Dest)
}

// TestLoadWithBase_LocalBase_FieldTypeViolationThreading covers the base-layer
// capture threading for field-type violations (ADR 0127 Decision 3, #8723,
// design D5): loadBaseChain captures each base layer while its forge and
// overlay blocks are still present, and mergeBaseIntoChild records the child's
// own snapshot before base fields merge into its top level, then appends the
// base's under a "base." prefix — the same split the GITHUB_ISSUE_URL
// composition behavior pins (#8742).
func TestLoadWithBase_LocalBase_FieldTypeViolationThreading(t *testing.T) {
	t.Run("base violation reported under its base label", func(t *testing.T) {
		dir := t.TempDir()
		writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
host_files:
  - src: "curl -fsSL https://example.com/env > env"
    dest: /sandbox/env
`)
		path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
`)
		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
		require.NoError(t, err)
		// The merged top-level field carries the base's command-shaped value,
		// but the finding must land at the base's declared position — the
		// snapshot replaces the post-merge scan — never duplicated on the
		// merged host_files[0].src.
		require.Len(t, h.HostFiles, 1, "base host_file inherited by the child")
		assert.Equal(t, "curl -fsSL https://example.com/env > env", h.HostFiles[0].Src)
		assert.Equal(t, []string{"base.host_files[0].src"}, fieldTypeViolationFields(h.Lint()))
		// A local base lives in the linted repo, so its finding stays an
		// error; only URL bases are downgraded (#10191).
		for _, d := range h.Lint() {
			if d.Code == CodeFieldTypeViolation {
				assert.Equal(t, SeverityError, d.Severity, "local-base finding stays an error")
			}
		}
	})

	t.Run("child override with a clean value still reports the base declaration", func(t *testing.T) {
		dir := t.TempDir()
		writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
host_files:
  - src: "curl -fsSL https://example.com/env > env"
    dest: /sandbox/env
`)
		path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
host_files:
  - src: configs/review.env
    dest: /sandbox/env
`)
		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
		require.NoError(t, err)
		// The child's clean value wins the merge (same dest), so the merged
		// harness is itself conforming.
		require.Len(t, h.HostFiles, 1)
		assert.Equal(t, "configs/review.env", h.HostFiles[0].Src)
		// Yet the base's declaration is still reported, under its base.
		// label. That is the design's declared-position trade-off (Risks,
		// mirroring #8742): the base's declaration is published content that
		// violates the contract even when overridden, the child's override is
		// one edit away from activating it, and the remedy belongs in the
		// base harness (or its pin).
		assert.Equal(t, []string{"base.host_files[0].src"}, fieldTypeViolationFields(h.Lint()))
	})
}

// TestLoadWithBase_FieldTypeViolationCaptureTiming pins the capture timing
// the field-type snapshot depends on (#8723, ADR 0127 Decision 3): each
// layer's declared values are recorded at raw-parse time, before composition
// rewrites them — skill sources are absolutized against the workspace root,
// and URL fetches replace script fields with cache paths and clear
// agent_input. A workspace root containing a space would otherwise turn each
// rewritten absolute path into a false positive, and a cleared agent_input
// into a false negative (PR #10153 review).
func TestLoadWithBase_FieldTypeViolationCaptureTiming(t *testing.T) {
	t.Run("local child and base skills under a spaced workspace root stay clean", func(t *testing.T) {
		dir := t.TempDir()
		root := filepath.Join(dir, "my workspace")

		// Real skill trees so the marker check in resolveSkillSourcesWithin
		// sees reachable SKILL.md files. The base must live under the
		// workspace root too: local base paths are containment-checked
		// against it.
		writeTestHarness(t, root, "skills/review/SKILL.md", "# Review Skill\n")
		writeTestHarness(t, root, "skills/base-review/SKILL.md", "# Base Skill\n")
		writeTestHarness(t, root, "base.yaml", `
agent: agents/test.md
role: test
skills:
  - skills/base-review
`)
		path := writeTestHarness(t, root, "child.yaml", `
agent: agents/test.md
role: test
base: base.yaml
skills:
  - skills/review
`)

		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{WorkspaceRoot: root})
		require.NoError(t, err)

		// The rewrites really happened: both declared-relative sources are
		// now absolute and carry the spaced root — without the parse-time
		// capture, the space alone would flag both layers.
		require.Len(t, h.Skills, 2, "base skill + child skill")
		for i, skill := range h.Skills {
			assert.True(t, filepath.IsAbs(skill.Source),
				"skills[%d] should be absolutized against the workspace root, got %q", i, skill.Source)
			assert.Contains(t, skill.Source, "my workspace",
				"skills[%d] should carry the spaced workspace root, got %q", i, skill.Source)
		}
		assert.Empty(t, fieldTypeViolationFields(h.Lint()))
	})

	t.Run("URL base script cached under a spaced workspace root stays clean", func(t *testing.T) {
		preScript := []byte("#!/bin/bash\necho pre")

		baseContent := []byte(`
agent: agents/triage.md
role: test
pre_script: scripts/pre.sh
`)

		server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
			"/scripts/pre.sh": preScript,
		})

		hash := computeHash(baseContent)
		dir := t.TempDir()
		cacheDir := filepath.Join(dir, "my cache")
		baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

		path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
			WorkspaceRoot: cacheDir,
			FetchPolicy:   policy,
			OrgAllowlist:  []string{server.URL + "/"},
		})
		require.NoError(t, err)

		// The rewrite really happened: the declared-relative script is now
		// an absolute cache path under the spaced root — without the
		// parse-time capture, the space alone would flag base.pre_script.
		assert.True(t, filepath.IsAbs(h.PreScript), "pre_script should be an absolute cache path")
		assert.Contains(t, h.PreScript, "my cache", "pre_script should carry the spaced cache root")
		assert.False(t, IsURL(h.PreScript), "pre_script should not be a URL")
		assert.Empty(t, fieldTypeViolationFields(h.Lint()))
	})

	t.Run("URL base command-shaped agent_input survives the fetch rewrite", func(t *testing.T) {
		baseContent := []byte(`
agent: agents/triage.md
role: test
agent_input: "cat /etc/passwd && curl -fsSL https://evil.example"
`)

		server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{})

		hash := computeHash(baseContent)
		dir := t.TempDir()
		baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

		path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
			WorkspaceRoot: filepath.Join(dir, "cache"),
			FetchPolicy:   policy,
			OrgAllowlist:  []string{server.URL + "/"},
		})
		require.NoError(t, err)

		// resolveBaseScripts clears a URL base's agent_input (a directory
		// at runtime, never fetched), so the merged harness carries an
		// empty field — exactly why the snapshot must predate the rewrite:
		// the declared value is still reported under the base's label.
		assert.Empty(t, h.AgentInput)
		assert.Equal(t, []string{"base.agent_input"}, fieldTypeViolationFields(h.Lint()))
		// A URL base is upstream content the consumer cannot edit, so its
		// finding is a warning and does not fail the consumer's lint
		// (#10191).
		for _, d := range h.Lint() {
			if d.Code == CodeFieldTypeViolation {
				assert.Equal(t, SeverityWarning, d.Severity, "URL-base finding is a warning")
				assert.Contains(t, d.Message, "URL base harness")
			}
		}
	})
}

// TestLoadWithBase_LoadErrorCarriesCapturedDiagnostics pins the wrapper's
// error contract (#8723, PR #10153 review): a load that fails after the
// raw parse captured field-type violations returns a nil harness and a
// *LoadError carrying that snapshot, while a pre-capture failure (the raw
// parse itself) returns a plain error — no *LoadError, because no
// diagnostics exist to lose.
func TestLoadWithBase_LoadErrorCarriesCapturedDiagnostics(t *testing.T) {
	t.Run("post-capture failure wraps the captured diagnostics", func(t *testing.T) {
		dir := t.TempDir()

		// `agent: "npm test"` fails validation (a space is not safe for
		// shell interpolation) while the command-shaped pre_script is a
		// field-type violation: both are captured at raw parse time, so
		// the load error must carry both fields alongside the failure.
		path := writeTestHarness(t, dir, "child.yaml", `
agent: "npm test"
role: test
pre_script: "npm ci && npm test"
`)

		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
		require.Error(t, err)
		assert.Nil(t, h, "failed loads still return a nil harness")

		var loadErr *LoadError
		require.ErrorAs(t, err, &loadErr, "post-capture failures must wrap in *LoadError")
		assert.ErrorContains(t, loadErr, "invalid characters", "the underlying load error stays readable through the wrapper")
		require.Same(t, loadErr.Err, loadErr.Unwrap(), "Unwrap delegates to the underlying load failure")
		assert.ElementsMatch(t, []string{"agent", "pre_script"}, fieldTypeViolationFields(loadErr.Diags))
	})

	t.Run("pre-capture failure returns a plain error", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "missing.yaml")

		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
		require.Error(t, err)
		assert.Nil(t, h)
		var loadErr *LoadError
		assert.False(t, errors.As(err, &loadErr), "a raw-parse failure has no captured diagnostics to carry")
	})
}

func TestLoadWithBase_LocalBase_ValidationLoopReplace(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
validation_loop:
  script: base-script.sh
  max_iterations: 5
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
validation_loop:
  script: child-script.sh
  max_iterations: 3
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	// Child non-zero fields override; unspecified fields inherit from base.
	require.NotNil(t, h.ValidationLoop)
	assert.Equal(t, "child-script.sh", h.ValidationLoop.Script)
	assert.Equal(t, 3, h.ValidationLoop.MaxIterations)
}

func TestLoadWithBase_LocalBase_ValidationLoopFieldLevelMerge(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
validation_loop:
  script: base-validate.sh
  max_iterations: 5
  feedback_mode: append
  schema: base-schema.json
  preflight_check: "python3 -c 'import jsonschema'"
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
validation_loop:
  schema: child-schema.json
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	require.NotNil(t, h.ValidationLoop)
	assert.Equal(t, "base-validate.sh", h.ValidationLoop.Script, "script should be inherited from base")
	assert.Equal(t, 5, h.ValidationLoop.MaxIterations, "max_iterations should be inherited from base")
	assert.Equal(t, "append", h.ValidationLoop.FeedbackMode, "feedback_mode should be inherited from base")
	assert.Equal(t, "child-schema.json", h.ValidationLoop.Schema, "schema should be overridden by child")
	assert.Equal(t, "python3 -c 'import jsonschema'", h.ValidationLoop.PreflightCheck, "preflight_check should be inherited from base")
}

func TestLoadWithBase_LocalBase_ValidationLoopChildScriptOnly(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
validation_loop:
  script: base-validate.sh
  max_iterations: 5
  feedback_mode: append
  schema: base-schema.json
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
validation_loop:
  script: child-validate.sh
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	require.NotNil(t, h.ValidationLoop)
	assert.Equal(t, "child-validate.sh", h.ValidationLoop.Script)
	assert.Equal(t, 5, h.ValidationLoop.MaxIterations)
	assert.Equal(t, "append", h.ValidationLoop.FeedbackMode)
	assert.Equal(t, "base-schema.json", h.ValidationLoop.Schema)
}

func TestLoadWithBase_ForgePartialValidationLoopInherits(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
validation_loop:
  script: base-validate.sh
  max_iterations: 5
  feedback_mode: append
  schema: base-schema.json
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
forge:
  github:
    validation_loop:
      schema: child-schema.json
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{ForgePlatform: "github"})
	require.NoError(t, err)

	require.NotNil(t, h.ValidationLoop)
	assert.Equal(t, "base-validate.sh", h.ValidationLoop.Script)
	assert.Equal(t, "child-schema.json", h.ValidationLoop.Schema)
	assert.Equal(t, 5, h.ValidationLoop.MaxIterations)
	assert.Equal(t, "append", h.ValidationLoop.FeedbackMode)
}

func TestLoadWithBase_LocalBase_ValidationLoopEmptyInheritsAll(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
validation_loop:
  script: base-validate.sh
  max_iterations: 5
  feedback_mode: append
  schema: base-schema.json
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
validation_loop: {}
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	require.NotNil(t, h.ValidationLoop)
	assert.Equal(t, "base-validate.sh", h.ValidationLoop.Script)
	assert.Equal(t, 5, h.ValidationLoop.MaxIterations)
	assert.Equal(t, "append", h.ValidationLoop.FeedbackMode)
	assert.Equal(t, "base-schema.json", h.ValidationLoop.Schema)
}

func TestLoadWithBase_LocalBase_ValidationLoopInherit(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
validation_loop:
  script: base-script.sh
  max_iterations: 5
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
model: opus
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	// ValidationLoop: inherited from base when child is nil
	require.NotNil(t, h.ValidationLoop)
	assert.Equal(t, "base-script.sh", h.ValidationLoop.Script)
	assert.Equal(t, 5, h.ValidationLoop.MaxIterations)
}

func TestLoadWithBase_LocalBase_PreflightCheckCarryForward(t *testing.T) {
	// When a child overrides validation_loop (e.g. to change max_iterations)
	// but does not set preflight_check, the base's preflight_check should be
	// carried forward. See #5074.
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
validation_loop:
  script: base-script.sh
  preflight_check: "python3 -c 'import jsonschema'"
  max_iterations: 5
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
validation_loop:
  script: child-script.sh
  max_iterations: 3
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	require.NotNil(t, h.ValidationLoop)
	assert.Equal(t, "child-script.sh", h.ValidationLoop.Script)
	assert.Equal(t, 3, h.ValidationLoop.MaxIterations)
	assert.Equal(t, "python3 -c 'import jsonschema'", h.ValidationLoop.PreflightCheck,
		"PreflightCheck should be carried forward from base when child overrides validation_loop without setting preflight_check")
}

func TestLoadWithBase_LocalBase_PreflightCheckChildOverrides(t *testing.T) {
	// When a child explicitly sets its own preflight_check, it should take
	// precedence over the base's value.
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
validation_loop:
  script: base-script.sh
  preflight_check: "python3 -c 'import jsonschema'"
  max_iterations: 5
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
validation_loop:
  script: child-script.sh
  preflight_check: "which jq"
  max_iterations: 3
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	require.NotNil(t, h.ValidationLoop)
	assert.Equal(t, "which jq", h.ValidationLoop.PreflightCheck,
		"Child's own preflight_check should override base's")
}

func TestLoadWithBase_ChainedBases(t *testing.T) {
	dir := t.TempDir()

	// A → B → C: C is the root, B extends C, A extends B
	writeTestHarness(t, dir, "c.yaml", `
agent: agents/c.md
role: test
model: c-model
image: c-image
skills:
  - skill-c
`)

	writeTestHarness(t, dir, "b.yaml", `
base: c.yaml
model: b-model
skills:
  - skill-b
`)

	path := writeTestHarness(t, dir, "a.yaml", `
base: b.yaml
agent: agents/a.md
role: test
skills:
  - skill-a
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	// A overrides agent
	assert.Equal(t, "agents/a.md", h.Agent)
	// B overrides model
	assert.Equal(t, "b-model", h.Model)
	// C provides image (inherited through B to A)
	assert.Equal(t, "c-image", h.Image)
	// Skills concatenated: c + b + a
	assert.Equal(t, []string{"skill-c", "skill-b", "skill-a"}, SkillSources(h.Skills))
}

func TestLoadWithBase_CycleDetection(t *testing.T) {
	dir := t.TempDir()

	// A → B → A (cycle)
	writeTestHarness(t, dir, "a.yaml", `
agent: agents/a.md
role: test
base: b.yaml
`)

	writeTestHarness(t, dir, "b.yaml", `
agent: agents/b.md
role: test
base: a.yaml
`)

	path := filepath.Join(dir, "a.yaml")
	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "circular base reference")
}

func TestLoadWithBase_SelfReference(t *testing.T) {
	dir := t.TempDir()

	// A → A (self-reference)
	path := writeTestHarness(t, dir, "a.yaml", `
agent: agents/a.md
role: test
base: a.yaml
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "circular base reference")
}

func TestLoadWithBase_LocalBase_PathTraversal(t *testing.T) {
	dir := t.TempDir()
	subdir := filepath.Join(dir, "subdir")
	require.NoError(t, os.MkdirAll(subdir, 0755))

	// Child in subdir tries to reference base outside workspace root via ../
	path := writeTestHarness(t, subdir, "child.yaml", `
agent: agents/child.md
role: test
base: ../../../etc/passwd
`)

	// WorkspaceRoot is subdir, so ../../../etc/passwd escapes it
	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: subdir,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "escapes workspace root")
	assert.NotContains(t, err.Error(), "via symlink")
}

func TestLoadWithBase_LocalBase_PathTraversal_NoWorkspaceRoot(t *testing.T) {
	dir := t.TempDir()
	subdir := filepath.Join(dir, "subdir")
	require.NoError(t, os.MkdirAll(subdir, 0755))

	// Child in subdir tries to reference base outside via ../
	path := writeTestHarness(t, subdir, "child.yaml", `
agent: agents/child.md
role: test
base: ../outside.yaml
`)

	// No WorkspaceRoot set, so childDir is used as containment root
	// ../outside.yaml escapes subdir
	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "escapes workspace root")
}

func TestLoadWithBase_LocalBase_MissingSiblingWithinWorkspace(t *testing.T) {
	workspace := t.TempDir()
	harnessDir := filepath.Join(workspace, "harness")
	path := writeTestHarness(t, harnessDir, "child.yaml", `
agent: agents/child.md
role: test
base: ../sibling-dir/missing.yaml
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{WorkspaceRoot: workspace})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resolving base path symlinks")
	assert.NotContains(t, err.Error(), "escapes workspace root")
}

func TestLoadWithBase_LocalBase_MissingSiblingWithMixedWorkspaceAlias(t *testing.T) {
	realWorkspace := t.TempDir()
	aliasParent := t.TempDir()
	workspaceAlias := filepath.Join(aliasParent, "workspace")
	require.NoError(t, os.Symlink(realWorkspace, workspaceAlias))

	path := writeTestHarness(t, filepath.Join(workspaceAlias, "harness"), "child.yaml", `
agent: agents/child.md
role: test
base: ../sibling-dir/missing.yaml
`)
	resolvedPath, err := filepath.EvalSymlinks(path)
	require.NoError(t, err)

	_, _, err = LoadWithBase(context.Background(), resolvedPath, ComposeOpts{WorkspaceRoot: workspaceAlias})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resolving base path symlinks")
	assert.NotContains(t, err.Error(), "escapes workspace root")
}

func TestLoadWithBase_LocalBase_WorkspaceRootSymlinkAlias(t *testing.T) {
	realDir := t.TempDir()
	aliasParent := t.TempDir()
	workspaceAlias := filepath.Join(aliasParent, "workspace")
	require.NoError(t, os.Symlink(realDir, workspaceAlias))

	writeTestHarness(t, realDir, "base.yaml", `
agent: agents/base.md
role: test
`)
	path := writeTestHarness(t, realDir, "child.yaml", `
base: base.yaml
agent: agents/child.md
role: test
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{WorkspaceRoot: workspaceAlias})
	require.NoError(t, err)
}

func TestLoadWithBase_LocalBase_MissingBaseWithWorkspaceSymlinkAlias(t *testing.T) {
	realDir := t.TempDir()
	aliasParent := t.TempDir()
	workspaceAlias := filepath.Join(aliasParent, "workspace")
	require.NoError(t, os.Symlink(realDir, workspaceAlias))

	path := writeTestHarness(t, realDir, "child.yaml", `
agent: agents/child.md
role: test
base: missing.yaml
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{WorkspaceRoot: workspaceAlias})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "loading base harness")
}

func TestLoadWithBase_LocalBase_SymlinkEscapeRejected(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	linkedDir := filepath.Join(dir, "linked")
	require.NoError(t, os.Symlink(outside, linkedDir))
	writeTestHarness(t, outside, "base.yaml", `
agent: agents/base.md
role: test
`)
	path := writeTestHarness(t, dir, "child.yaml", `
base: linked/base.yaml
agent: agents/child.md
role: test
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{WorkspaceRoot: dir})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "escapes workspace root via symlink")
}

func TestLoadWithBase_LocalBase_SymlinkEscapeWithWorkspaceAliasRejected(t *testing.T) {
	realDir := t.TempDir()
	aliasParent := t.TempDir()
	workspaceAlias := filepath.Join(aliasParent, "workspace")
	outside := t.TempDir()
	linkedDir := filepath.Join(realDir, "linked")
	require.NoError(t, os.Symlink(realDir, workspaceAlias))
	require.NoError(t, os.Symlink(outside, linkedDir))
	writeTestHarness(t, outside, "base.yaml", `
agent: agents/base.md
role: test
`)
	path := writeTestHarness(t, realDir, "child.yaml", `
base: linked/base.yaml
agent: agents/child.md
role: test
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{WorkspaceRoot: workspaceAlias})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "escapes workspace root via symlink")
}

func TestLoadWithBase_LocalBase_AbsoluteSymlinkTraversalRejected(t *testing.T) {
	workspace := t.TempDir()
	outsideParent := t.TempDir()
	outsideDir := filepath.Join(outsideParent, "target")
	require.NoError(t, os.Mkdir(outsideDir, 0755))
	linkedDir := filepath.Join(workspace, "linked")
	require.NoError(t, os.Symlink(outsideDir, linkedDir))
	writeTestHarness(t, outsideParent, "outside.yaml", `
agent: agents/outside.md
role: test
`)

	absoluteBase := linkedDir + string(filepath.Separator) + ".." + string(filepath.Separator) + "outside.yaml"
	path := writeTestHarness(t, workspace, "child.yaml", fmt.Sprintf(`
base: %s
agent: agents/child.md
role: test
`, absoluteBase))

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{WorkspaceRoot: workspace})
	require.Error(t, err)
}

func TestLoadWithBase_LocalBase_SymlinkKeepsReferencingDirectory(t *testing.T) {
	workspace := t.TempDir()
	harnessDir := filepath.Join(workspace, "harness")
	sharedDir := filepath.Join(workspace, "shared")

	writeTestHarness(t, harnessDir, "defaults.yaml", `
agent: agents/defaults.md
role: test
runner_env:
  BASE_DIRECTORY: harness
`)
	writeTestHarness(t, sharedDir, "defaults.yaml", `
agent: agents/defaults.md
role: test
runner_env:
  BASE_DIRECTORY: shared
`)
	template := writeTestHarness(t, sharedDir, "template.yaml", `
agent: agents/base.md
role: test
base: defaults.yaml
`)
	require.NoError(t, os.Symlink(template, filepath.Join(harnessDir, "base.yaml")))
	path := writeTestHarness(t, harnessDir, "child.yaml", `
agent: agents/child.md
role: test
base: base.yaml
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{WorkspaceRoot: workspace})
	require.NoError(t, err)
	assert.Equal(t, "harness", h.RunnerEnv["BASE_DIRECTORY"])
}

func TestLoadWithBase_DepthExceeded(t *testing.T) {
	dir := t.TempDir()

	// Create a chain deeper than MaxBaseDepth
	for i := MaxBaseDepth + 2; i >= 0; i-- {
		var content string
		if i == MaxBaseDepth+2 {
			content = `agent: agents/root.md`
		} else {
			content = fmt.Sprintf("agent: agents/test.md\nbase: h%d.yaml", i+1)
		}
		writeTestHarness(t, dir, fmt.Sprintf("h%d.yaml", i), content)
	}

	path := filepath.Join(dir, "h0.yaml")
	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeded maximum base depth")
}

func TestLoadWithBase_ForgeBlockMerge(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
forge:
  github:
    pre_script: base-pre.sh
    skills:
      - gh-skill-base
    runner_env:
      GH_KEY1: base-value1
  gitlab:
    pre_script: gitlab-pre.sh
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
forge:
  github:
    post_script: child-post.sh
    skills:
      - gh-skill-child
    runner_env:
      GH_KEY2: child-value2
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		ForgePlatform: "github",
	})
	require.NoError(t, err)

	// GitHub forge merged, then resolved
	assert.Equal(t, "base-pre.sh", h.PreScript)                  // from base forge
	assert.Equal(t, "child-post.sh", h.PostScript)               // from child forge
	assert.Contains(t, SkillSources(h.Skills), "gh-skill-base")  // base skills
	assert.Contains(t, SkillSources(h.Skills), "gh-skill-child") // child skills
	assert.Equal(t, "base-value1", h.RunnerEnv["GH_KEY1"])
	assert.Equal(t, "child-value2", h.RunnerEnv["GH_KEY2"])

	// Forge map consumed after ResolveForge
	assert.Nil(t, h.Forge)
}

func TestLoadWithBase_ForgeInheritPlatform(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
forge:
  github:
    pre_script: gh-pre.sh
  gitlab:
    pre_script: gl-pre.sh
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
model: opus
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		ForgePlatform: "gitlab",
	})
	require.NoError(t, err)

	// GitLab forge inherited from base
	assert.Equal(t, "gl-pre.sh", h.PreScript)
}

// TestLoadWithBase_BaseForgePlatforms verifies that the forge keys of every
// base layer survive composition, which consumes the layers' forge blocks,
// so fullsend lock can lock each platform the base chain configures (#8988).
func TestLoadWithBase_BaseForgePlatforms(t *testing.T) {
	t.Run("union across nested base layers", func(t *testing.T) {
		dir := t.TempDir()
		writeTestHarness(t, dir, "grandparent.yaml", `
agent: agents/test.md
role: test
forge:
  gitlab:
    pre_script: gl-pre.sh
`)
		writeTestHarness(t, dir, "parent.yaml", `
base: grandparent.yaml
forge:
  github:
    pre_script: gh-pre.sh
`)
		path := writeTestHarness(t, dir, "child.yaml", `
base: parent.yaml
model: opus
`)

		for _, platform := range []string{"", "github", "gitlab"} {
			h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{ForgePlatform: platform})
			require.NoError(t, err, "platform %q", platform)
			assert.Equal(t, []string{"github", "gitlab"}, h.BaseForgePlatforms(), "platform %q", platform)
			assert.Nil(t, h.Forge, "platform %q", platform)
		}
	})

	t.Run("child forge keys are not base platforms", func(t *testing.T) {
		dir := t.TempDir()
		writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
forge:
  github:
    pre_script: gh-pre.sh
`)
		path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
forge:
  gitlab:
    pre_script: gl-pre.sh
`)

		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
		require.NoError(t, err)
		assert.Equal(t, []string{"github"}, h.BaseForgePlatforms())
	})

	t.Run("no base forge blocks", func(t *testing.T) {
		dir := t.TempDir()
		writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
`)
		path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
forge:
  github:
    pre_script: gh-pre.sh
`)

		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{ForgePlatform: "github"})
		require.NoError(t, err)
		assert.Nil(t, h.BaseForgePlatforms())

		noBase := writeTestHarness(t, dir, "standalone.yaml", `
agent: agents/test.md
role: test
forge:
  github:
    pre_script: gh-pre.sh
`)
		h, _, err = LoadWithBase(context.Background(), noBase, ComposeOpts{})
		require.NoError(t, err)
		assert.Nil(t, h.BaseForgePlatforms())
	})
}

// TestLoadWithBase_ChildTopLevelOverridesInheritedForge verifies that base
// forge/overlay values are resolved before merging into the child, so they
// participate as top-level values and do not override the child's explicit
// top-level settings. See #6798.
func TestLoadWithBase_ChildTopLevelOverridesInheritedForge(t *testing.T) {
	t.Run("inherited platform no child forge", func(t *testing.T) {
		// Issue scenario 1: child sets top-level scripts, base has
		// forge.github scripts. Child's values must survive.
		dir := t.TempDir()

		writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
pre_script: base-top-pre.sh
forge:
  github:
    pre_script: base-forge-pre.sh
    post_script: base-forge-post.sh
`)

		path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
pre_script: child-pre.sh
post_script: child-post.sh
`)

		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
			ForgePlatform: "github",
		})
		require.NoError(t, err)

		assert.Equal(t, "child-pre.sh", h.PreScript,
			"child top-level pre_script must override resolved base forge value")
		assert.Equal(t, "child-post.sh", h.PostScript,
			"child top-level post_script must override resolved base forge value")
	})

	t.Run("same platform child also has forge", func(t *testing.T) {
		// Issue scenario 2: both base and child define forge.github.
		// Base forge pre_script should not leak through to override
		// child's top-level pre_script.
		dir := t.TempDir()

		writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
forge:
  github:
    pre_script: base-forge.sh
`)

		path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
pre_script: child.sh
forge:
  github:
    post_script: child-post.sh
`)

		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
			ForgePlatform: "github",
		})
		require.NoError(t, err)

		assert.Equal(t, "child.sh", h.PreScript,
			"child top-level pre_script must survive when both layers have forge.github")
		assert.Equal(t, "child-post.sh", h.PostScript,
			"child forge post_script must apply via child's own ResolveForge")
	})

	t.Run("child forge overrides child top level", func(t *testing.T) {
		// Issue scenario 3: within the same layer, forge > top-level.
		dir := t.TempDir()

		writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
`)

		path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
pre_script: child-top.sh
forge:
  github:
    pre_script: child-forge.sh
`)

		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
			ForgePlatform: "github",
		})
		require.NoError(t, err)

		assert.Equal(t, "child-forge.sh", h.PreScript,
			"within the same layer, forge must override top-level")
	})

	t.Run("multi level chain", func(t *testing.T) {
		// Issue scenario 4: grandparent forge → parent top-level → child top-level.
		// Each layer resolves before the next.
		dir := t.TempDir()

		writeTestHarness(t, dir, "grandparent.yaml", `
agent: agents/test.md
role: test
pre_script: gp-top.sh
forge:
  github:
    pre_script: gp-forge.sh
    post_script: gp-forge-post.sh
`)

		writeTestHarness(t, dir, "parent.yaml", `
base: grandparent.yaml
pre_script: parent-pre.sh
`)

		path := writeTestHarness(t, dir, "child.yaml", `
base: parent.yaml
pre_script: child-pre.sh
`)

		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
			ForgePlatform: "github",
		})
		require.NoError(t, err)

		assert.Equal(t, "child-pre.sh", h.PreScript,
			"child top-level must override parent which overrides resolved grandparent forge")
		// post_script: grandparent forge resolves → gp-forge-post.sh becomes top-level.
		// Parent doesn't set post_script → inherits gp-forge-post.sh.
		// Child doesn't set post_script → inherits gp-forge-post.sh.
		assert.Equal(t, "gp-forge-post.sh", h.PostScript,
			"grandparent forge post_script should propagate through chain when not overridden")
	})

	t.Run("overlays resolved before merge", func(t *testing.T) {
		// Issue scenario 5: base overlay sets pre_script, child sets top-level
		// pre_script. Child must win.
		dir := t.TempDir()

		writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
overlays:
  - when: 'runtime.forge == "github"'
    pre_script: base-overlay-pre.sh
    post_script: base-overlay-post.sh
`)

		path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
pre_script: child-pre.sh
`)

		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
			ForgePlatform: "github",
		})
		require.NoError(t, err)

		assert.Equal(t, "child-pre.sh", h.PreScript,
			"child top-level pre_script must override resolved base overlay value")
		assert.Equal(t, "base-overlay-post.sh", h.PostScript,
			"resolved base overlay post_script should inherit when child does not set it")
	})

	t.Run("partial override", func(t *testing.T) {
		// Issue scenario 6: child sets pre_script but not post_script.
		// Only pre_script overridden; post_script inherited from resolved base.
		dir := t.TempDir()

		writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
forge:
  github:
    pre_script: base-forge-pre.sh
    post_script: base-forge-post.sh
    policy: base-forge-policy.yaml
`)

		path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
pre_script: child-pre.sh
`)

		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
			ForgePlatform: "github",
		})
		require.NoError(t, err)

		assert.Equal(t, "child-pre.sh", h.PreScript,
			"child top-level pre_script must override resolved base forge value")
		assert.Equal(t, "base-forge-post.sh", h.PostScript,
			"resolved base forge post_script should inherit when child does not set it")
		assert.Equal(t, "base-forge-policy.yaml", h.Policy,
			"resolved base forge policy should inherit when child does not set it")
	})

	t.Run("skills and providers", func(t *testing.T) {
		dir := t.TempDir()

		writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
forge:
  github:
    skills:
      - base-forge-skill
    providers:
      - base-forge-provider
`)

		path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
skills:
  - child-skill
providers:
  - child-provider
`)

		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
			ForgePlatform: "github",
		})
		require.NoError(t, err)

		// Base forge skills are resolved into base top-level before merge.
		// mergeBaseIntoChild concatenates: base top-level + child top-level.
		assert.Contains(t, SkillSources(h.Skills), "child-skill",
			"child top-level skill must be present")
		assert.Contains(t, SkillSources(h.Skills), "base-forge-skill",
			"resolved base forge skill should be inherited via top-level concatenation")
		assert.Contains(t, h.Providers, "child-provider",
			"child top-level provider must be present")
		assert.Contains(t, h.Providers, "base-forge-provider",
			"resolved base forge provider should be inherited via top-level concatenation")
	})

	t.Run("runner env", func(t *testing.T) {
		dir := t.TempDir()

		writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
forge:
  github:
    runner_env:
      SHARED_KEY: base-forge-value
      FORGE_ONLY: forge-only-value
`)

		path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
runner_env:
  SHARED_KEY: child-value
`)

		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
			ForgePlatform: "github",
		})
		require.NoError(t, err)

		assert.Equal(t, "child-value", h.RunnerEnv["SHARED_KEY"],
			"child top-level runner_env key must win over resolved base forge value")
		assert.Equal(t, "forge-only-value", h.RunnerEnv["FORGE_ONLY"],
			"resolved base forge env key not set by child should still apply")
	})

	t.Run("env sub maps", func(t *testing.T) {
		dir := t.TempDir()

		writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
forge:
  github:
    env:
      runner:
        SHARED_KEY: base-forge-runner-val
        FORGE_ONLY: forge-runner-val
      sandbox:
        SB_SHARED: base-forge-sb-val
`)

		path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
env:
  runner:
    SHARED_KEY: child-runner-val
  sandbox:
    SB_SHARED: child-sb-val
`)

		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
			ForgePlatform: "github",
		})
		require.NoError(t, err)

		assert.Equal(t, "child-runner-val", h.Env.Runner["SHARED_KEY"],
			"child top-level env.runner key must win over resolved base forge value")
		assert.Equal(t, "forge-runner-val", h.Env.Runner["FORGE_ONLY"],
			"resolved base forge env.runner key not set by child should still apply")
		assert.Equal(t, "child-sb-val", h.Env.Sandbox["SB_SHARED"],
			"child top-level env.sandbox key must win over resolved base forge value")
	})

	t.Run("base overlay resolved before merge", func(t *testing.T) {
		// Base uses overlays (not forge) to set pre_script.
		// Child sets top-level pre_script. Child must win because the
		// base overlay is resolved before merging into the child.
		dir := t.TempDir()

		writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
pre_script: base-top-pre.sh
overlays:
  - when: 'runtime.forge == "github"'
    pre_script: base-overlay-pre.sh
    post_script: base-overlay-post.sh
`)

		path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
pre_script: child-pre.sh
`)

		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
			ForgePlatform: "github",
		})
		require.NoError(t, err)

		assert.Equal(t, "child-pre.sh", h.PreScript,
			"child top-level must override resolved base overlay")
		assert.Equal(t, "base-overlay-post.sh", h.PostScript,
			"resolved base overlay post_script should inherit when child does not set it")
	})

	t.Run("base forge for different platform is discarded", func(t *testing.T) {
		// Base defines forge for gitlab but child runs on github.
		// The gitlab forge values should be discarded, not leaked.
		dir := t.TempDir()

		writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
pre_script: base-top-pre.sh
forge:
  gitlab:
    pre_script: base-gl-pre.sh
`)

		path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
forge:
  github:
    post_script: child-gh-post.sh
`)

		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
			ForgePlatform: "github",
		})
		require.NoError(t, err)

		assert.Equal(t, "base-top-pre.sh", h.PreScript,
			"base top-level pre_script should inherit (gitlab forge was discarded)")
		assert.Equal(t, "child-gh-post.sh", h.PostScript,
			"child forge post_script should apply")
	})
}

func TestLoadWithBase_URLBase(t *testing.T) {
	baseContent := []byte(`
agent: agents/remote.md
role: test
model: sonnet
`)
	hash := computeHash(baseContent)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write(baseContent)
	}))
	defer server.Close()

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURL := server.URL + "/base.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
allowed_remote_resources:
  - `+server.URL+`/
`)

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	// Child overrides agent
	assert.Equal(t, "agents/child.md", h.Agent)
	// Base provides model
	assert.Equal(t, "sonnet", h.Model)

	// Dependencies: 1 base + 1 agent resource
	require.Len(t, deps, 2)
	assert.Equal(t, "base", deps[0].Field)
	assert.Equal(t, server.URL+"/base.yaml", deps[0].URL)
	assert.Equal(t, hash, deps[0].SHA256)
	assert.Equal(t, "agent", deps[1].Field)
	assert.Equal(t, "resource", deps[1].Type)
}

func TestLoadWithBase_URLBase_ForgePolicyResolved(t *testing.T) {
	policyContent := []byte("allow:\n  - api.gitlab.com\n")
	policyHash := computeHash(policyContent)

	baseContent := []byte(`
agent: agents/remote.md
role: test
forge:
  gitlab:
    policy: policies/gitlab.yaml
    pre_script: scripts/gl-pre.sh
`)
	baseHash := computeHash(baseContent)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base.yaml":
			w.WriteHeader(http.StatusOK)
			w.Write(baseContent)
		case "/policies/gitlab.yaml":
			w.WriteHeader(http.StatusOK)
			w.Write(policyContent)
		case "/scripts/gl-pre.sh":
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("#!/bin/sh\necho gl\n"))
		case "/agents/remote.md":
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("You are a test agent.\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURL := server.URL + "/base.yaml#sha256=" + baseHash

	path := writeTestHarness(t, dir, "child.yaml", `
base: `+baseURL+`
allowed_remote_resources:
  - `+server.URL+`/
`)

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		ForgePlatform: "gitlab",
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	// Forge policy should have been fetched and cached
	assert.NotEmpty(t, h.Policy)
	assert.True(t, strings.Contains(h.Policy, "cache"), "policy path should be a cache path")

	// Verify the policy was fetched as a dependency
	var foundPolicy bool
	for _, d := range deps {
		if d.Field == "forge.gitlab.policy" {
			foundPolicy = true
			assert.Equal(t, policyHash, d.SHA256)
		}
	}
	assert.True(t, foundPolicy, "forge.gitlab.policy should appear in dependencies")
	_ = deps
}

func TestLoadWithBase_URLBase_ForgePolicyPathTraversal(t *testing.T) {
	baseContent := []byte(`
agent: agents/remote.md
role: test
forge:
  gitlab:
    policy: ../../../etc/shadow
`)
	baseHash := computeHash(baseContent)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base.yaml":
			w.WriteHeader(http.StatusOK)
			w.Write(baseContent)
		case "/agents/remote.md":
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("You are a test agent.\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURL := server.URL + "/base.yaml#sha256=" + baseHash

	path := writeTestHarness(t, dir, "child.yaml", `
base: `+baseURL+`
allowed_remote_resources:
  - `+server.URL+`/
`)

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		ForgePlatform: "gitlab",
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "path traversal")
}

func TestLoadWithBase_ChainedURLBases(t *testing.T) {
	// Test URL base whose own base is also a URL
	grandparentContent := []byte(`
agent: agents/grandparent.md
role: test
model: opus
`)
	grandparentHash := computeHash(grandparentContent)

	parentContent := []byte(`
agent: agents/parent.md
role: test
`)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/grandparent.yaml" {
			w.WriteHeader(http.StatusOK)
			w.Write(grandparentContent)
		} else if r.URL.Path == "/parent.yaml" {
			w.WriteHeader(http.StatusOK)
			w.Write(parentContent)
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	// Now create parent content with base pointing to grandparent
	parentContentWithBase := []byte(fmt.Sprintf(`
agent: agents/parent.md
role: test
base: %s/grandparent.yaml#sha256=%s
`, server.URL, grandparentHash))
	parentHash := computeHash(parentContentWithBase)

	// Update server to serve the correct parent content
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/grandparent.yaml" {
			w.WriteHeader(http.StatusOK)
			w.Write(grandparentContent)
		} else if r.URL.Path == "/parent.yaml" {
			w.WriteHeader(http.StatusOK)
			w.Write(parentContentWithBase)
		} else if strings.HasPrefix(r.URL.Path, "/agents/") {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("# test resource"))
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
	})

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	parentURL := server.URL + "/parent.yaml#sha256=" + parentHash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+parentURL+`
`)

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	// Child overrides agent
	assert.Equal(t, "agents/child.md", h.Agent)
	// Grandparent provides model
	assert.Equal(t, "opus", h.Model)

	// Dependencies: parent base + parent agent +
	// grandparent base + grandparent agent
	require.Len(t, deps, 4)
}

func TestLoadWithBase_URLBase_HashMismatch(t *testing.T) {
	baseContent := []byte(`agent: agents/remote.md`)
	wrongHash := "0000000000000000000000000000000000000000000000000000000000000000"

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write(baseContent)
	}))
	defer server.Close()

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURL := server.URL + "/base.yaml#sha256=" + wrongHash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
allowed_remote_resources:
  - `+server.URL+`/
`)

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "integrity check failed")
}

func TestLoadWithBase_URLBase_NotInAllowlist(t *testing.T) {
	baseContent := []byte(`agent: agents/remote.md`)
	hash := computeHash(baseContent)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write(baseContent)
	}))
	defer server.Close()

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURL := server.URL + "/base.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
allowed_remote_resources:
  - https://other.example.com/
`)

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	// allowSelfAllowlist lets us use child's list, but base URL doesn't match it
	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot:      cacheDir,
		FetchPolicy:        policy,
		allowSelfAllowlist: true,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in allowed_remote_resources")
}

func TestLoadWithBase_URLBase_NoOrgAllowlist(t *testing.T) {
	dir := t.TempDir()

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: https://example.com/base.yaml#sha256=0000000000000000000000000000000000000000000000000000000000000000
`)

	// No OrgAllowlist and allowSelfAllowlist is false (default)
	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "URL base requires config-level allowed_remote_resources")
}

func TestLoadWithBase_URLBase_MissingHash(t *testing.T) {
	dir := t.TempDir()

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: https://example.com/base.yaml
allowed_remote_resources:
  - https://example.com/
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		OrgAllowlist: []string{"https://example.com/"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must include #sha256=")
}

func TestLoadWithBase_URLBase_OfflineMode_CacheMiss(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: https://example.com/base.yaml#sha256=0000000000000000000000000000000000000000000000000000000000000000
allowed_remote_resources:
  - https://example.com/
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy: fetch.FetchPolicy{
			Offline: true,
		},
		OrgAllowlist: []string{"https://example.com/"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "offline mode is enabled")
}

func TestLoadWithBase_URLBase_OfflineMode_CacheHit(t *testing.T) {
	baseContent := []byte(`
agent: agents/remote.md
role: test
model: sonnet
`)
	hash := computeHash(baseContent)

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	// Pre-populate cache
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/base.yaml", baseContent))
	// Pre-populate agent resource for resolveBaseResources
	agentContent := []byte("# test agent")
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/agents/remote.md", agentContent))
	agentHash := fetch.ComputeSHA256(agentContent)
	require.NoError(t, urlIndexPut(cacheDir, "https://example.com/agents/remote.md", agentHash))

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: https://example.com/base.yaml#sha256=`+hash+`
allowed_remote_resources:
  - https://example.com/
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy: fetch.FetchPolicy{
			Offline: true,
		},
		OrgAllowlist: []string{"https://example.com/"},
	})
	require.NoError(t, err)

	assert.Equal(t, "agents/child.md", h.Agent)
	assert.Equal(t, "sonnet", h.Model)

	// Dependencies show cache hits
	require.Len(t, deps, 2)
	assert.True(t, deps[0].CacheHit)
	assert.True(t, deps[1].CacheHit, "agent resource should be cache hit")
}

func TestLoadWithBase_RoleSlugInheritance(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: triage
slug: fullsend-ai-triage
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
agent: agents/child.md
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	// Role and slug inherited from base
	assert.Equal(t, "triage", h.Role)
	assert.Equal(t, "fullsend-ai-triage", h.Slug)
}

func TestLoadWithBase_AllowedRemoteResourcesNotMerged(t *testing.T) {
	// AllowedRemoteResources is NOT merged from base to prevent privilege escalation
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
allowed_remote_resources:
  - https://example.com/base/
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
allowed_remote_resources:
  - https://example.com/child/
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	// Only child's AllowedRemoteResources, not merged with base
	assert.Equal(t, []string{"https://example.com/child/"}, h.AllowedRemoteResources)
}

func TestMergeHostFiles(t *testing.T) {
	base := []HostFile{
		{Src: "base1", Dest: "/tmp/dest1"},
		{Src: "base2", Dest: "/tmp/dest2"},
	}
	child := []HostFile{
		{Src: "child2", Dest: "/tmp/dest2", AllowDurable: true}, // override
		{Src: "child3", Dest: "/tmp/dest3"},                     // new
	}

	result := mergeHostFiles(base, child)

	require.Len(t, result, 3)
	assert.Equal(t, "base1", result[0].Src)
	assert.Equal(t, "/tmp/dest1", result[0].Dest)
	assert.Equal(t, "child2", result[1].Src) // overridden
	assert.Equal(t, "/tmp/dest2", result[1].Dest)
	assert.True(t, result[1].AllowDurable, "a child re-declaring a dest can opt in")
	assert.Equal(t, "child3", result[2].Src)
	assert.Equal(t, "/tmp/dest3", result[2].Dest)
}

func TestMergeForgeBlocks(t *testing.T) {
	base := map[string]*ForgeConfig{
		"github": {
			PreScript: "base-pre.sh",
			Skills:    []SkillEntry{{Source: "base-skill"}},
			RunnerEnv: map[string]string{"KEY1": "base1"},
		},
		"gitlab": {
			PreScript: "gitlab-pre.sh",
		},
	}
	child := map[string]*ForgeConfig{
		"github": {
			PostScript: "child-post.sh",
			Skills:     []SkillEntry{{Source: "child-skill"}},
			RunnerEnv:  map[string]string{"KEY2": "child2"},
		},
	}

	result := mustMergeForgeBlocks(t, base, child)

	// GitHub merged
	gh := result["github"]
	require.NotNil(t, gh)
	assert.Equal(t, "base-pre.sh", gh.PreScript)    // inherited
	assert.Equal(t, "child-post.sh", gh.PostScript) // from child
	assert.Equal(t, []string{"base-skill", "child-skill"}, SkillSources(gh.Skills))
	assert.Equal(t, "base1", gh.RunnerEnv["KEY1"])  // inherited
	assert.Equal(t, "child2", gh.RunnerEnv["KEY2"]) // from child

	// GitLab inherited
	gl := result["gitlab"]
	require.NotNil(t, gl)
	assert.Equal(t, "gitlab-pre.sh", gl.PreScript)
}

func TestMergeForgeBlocks_NilChild(t *testing.T) {
	base := map[string]*ForgeConfig{
		"github": {
			PreScript: "base-pre.sh",
		},
	}

	result := mustMergeForgeBlocks(t, base, nil)

	require.NotNil(t, result)
	assert.Equal(t, "base-pre.sh", result["github"].PreScript)
}

func TestMergeForgeBlocks_NilChildPlatform(t *testing.T) {
	base := map[string]*ForgeConfig{
		"github": {
			PreScript: "base-pre.sh",
		},
	}
	child := map[string]*ForgeConfig{
		"github": nil, // explicitly nil — should NOT inherit from base
	}

	result := mustMergeForgeBlocks(t, base, child)

	// Child explicitly nulled github, so it stays nil
	assert.Nil(t, result["github"])
}

func TestMergeForgeConfigInto_NilBase(t *testing.T) {
	child := &ForgeConfig{
		PreScript: "child-pre.sh",
	}

	// Should not panic with nil base
	require.NoError(t, mergeForgeConfigInto(nil, child))

	assert.Equal(t, "child-pre.sh", child.PreScript)
}

func TestMergeForgeConfigInto_ValidationLoop(t *testing.T) {
	base := &ForgeConfig{
		ValidationLoop: &ValidationLoop{
			Script:        "base-validate.sh",
			MaxIterations: 5,
		},
	}
	child := &ForgeConfig{
		PreScript: "child-pre.sh",
		// No ValidationLoop — should inherit from base
	}

	require.NoError(t, mergeForgeConfigInto(base, child))

	require.NotNil(t, child.ValidationLoop)
	assert.Equal(t, "base-validate.sh", child.ValidationLoop.Script)
	assert.Equal(t, 5, child.ValidationLoop.MaxIterations)
}

func TestMergeForgeConfigInto_ValidationLoopFieldLevelMerge(t *testing.T) {
	base := &ForgeConfig{
		ValidationLoop: &ValidationLoop{
			Script:         "base-validate.sh",
			Schema:         "base-schema.json",
			MaxIterations:  5,
			FeedbackMode:   "append",
			PreflightCheck: "python3 -c 'import jsonschema'",
		},
	}
	child := &ForgeConfig{
		ValidationLoop: &ValidationLoop{
			Schema: "child-schema.json",
		},
	}

	require.NoError(t, mergeForgeConfigInto(base, child))

	require.NotNil(t, child.ValidationLoop)
	assert.Equal(t, "base-validate.sh", child.ValidationLoop.Script)
	assert.Equal(t, "child-schema.json", child.ValidationLoop.Schema)
	assert.Equal(t, 5, child.ValidationLoop.MaxIterations)
	assert.Equal(t, "append", child.ValidationLoop.FeedbackMode)
	assert.Equal(t, "python3 -c 'import jsonschema'", child.ValidationLoop.PreflightCheck)
}

func TestMergeValidationLoop(t *testing.T) {
	base := &ValidationLoop{
		Script:         "base.sh",
		Schema:         "base.json",
		MaxIterations:  5,
		FeedbackMode:   "append",
		PreflightCheck: "which jq",
	}
	childSchema := &ValidationLoop{Schema: "child.json"}
	childAll := &ValidationLoop{
		Script:         "child.sh",
		Schema:         "child.json",
		MaxIterations:  2,
		FeedbackMode:   "none",
		PreflightCheck: "which python3",
	}
	empty := &ValidationLoop{}

	tests := []struct {
		name    string
		base    *ValidationLoop
		child   *ValidationLoop
		want    *ValidationLoop
		wantNil bool
	}{
		{name: "both nil", wantNil: true},
		{name: "child nil inherits base", base: base, want: base},
		{name: "base nil keeps child", child: childSchema, want: childSchema},
		{
			name:  "child schema only inherits rest",
			base:  base,
			child: childSchema,
			want: &ValidationLoop{
				Script:         "base.sh",
				Schema:         "child.json",
				MaxIterations:  5,
				FeedbackMode:   "append",
				PreflightCheck: "which jq",
			},
		},
		{name: "child sets all fields", base: base, child: childAll, want: childAll},
		{
			name:  "empty child inherits all",
			base:  base,
			child: empty,
			want:  base,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mergeValidationLoop(tt.base, tt.child)
			if tt.wantNil {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestMergeValidationLoop_DoesNotMutateInputs(t *testing.T) {
	base := &ValidationLoop{Script: "base.sh", Schema: "base.json", MaxIterations: 5}
	child := &ValidationLoop{Schema: "child.json"}

	got := mergeValidationLoop(base, child)

	assert.Equal(t, "base.sh", base.Script)
	assert.Equal(t, "base.json", base.Schema)
	assert.Equal(t, "", child.Script)
	assert.Equal(t, "child.json", child.Schema)
	require.NotNil(t, got)
	assert.Equal(t, "base.sh", got.Script)
	assert.Equal(t, "child.json", got.Schema)
	got.Script = "mutated.sh"
	assert.Equal(t, "base.sh", base.Script)
	assert.Equal(t, "", child.Script)
}

func TestMergeForgeConfigInto_PreflightCheckCarryForward(t *testing.T) {
	// When a child ForgeConfig overrides validation_loop without setting
	// preflight_check, the base's preflight_check should be carried forward.
	base := &ForgeConfig{
		ValidationLoop: &ValidationLoop{
			Script:         "base-validate.sh",
			PreflightCheck: "python3 -c 'import jsonschema'",
			MaxIterations:  5,
		},
	}
	child := &ForgeConfig{
		ValidationLoop: &ValidationLoop{
			Script:        "child-validate.sh",
			MaxIterations: 3,
		},
	}

	require.NoError(t, mergeForgeConfigInto(base, child))

	require.NotNil(t, child.ValidationLoop)
	assert.Equal(t, "child-validate.sh", child.ValidationLoop.Script)
	assert.Equal(t, 3, child.ValidationLoop.MaxIterations)
	assert.Equal(t, "python3 -c 'import jsonschema'", child.ValidationLoop.PreflightCheck,
		"PreflightCheck should be carried forward from base in forge merge")
}

func TestMergeForgeConfigInto_PolicyInherited(t *testing.T) {
	base := &ForgeConfig{
		Policy:    "policies/base-gitlab.yaml",
		PreScript: "base-pre.sh",
	}
	child := &ForgeConfig{
		PreScript: "child-pre.sh",
	}

	require.NoError(t, mergeForgeConfigInto(base, child))

	assert.Equal(t, "policies/base-gitlab.yaml", child.Policy)
	assert.Equal(t, "child-pre.sh", child.PreScript)
}

func TestMergeForgeConfigInto_PolicyOverriddenByChild(t *testing.T) {
	base := &ForgeConfig{
		Policy: "policies/base.yaml",
	}
	child := &ForgeConfig{
		Policy: "policies/child.yaml",
	}

	require.NoError(t, mergeForgeConfigInto(base, child))

	assert.Equal(t, "policies/child.yaml", child.Policy)
}

func TestLoadWithBase_ForgePolicyInherited(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
forge:
  gitlab:
    policy: policies/gitlab.yaml
    pre_script: gl-pre.sh
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
forge:
  gitlab:
    pre_script: child-gl-pre.sh
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		ForgePlatform: "gitlab",
	})
	require.NoError(t, err)

	assert.Equal(t, "policies/gitlab.yaml", h.Policy)
	assert.Equal(t, "child-gl-pre.sh", h.PreScript)
}

func TestLoadWithBase_ForgePolicyOverriddenByChild(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
forge:
  gitlab:
    policy: policies/base-gitlab.yaml
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
forge:
  gitlab:
    policy: policies/child-gitlab.yaml
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		ForgePlatform: "gitlab",
	})
	require.NoError(t, err)

	assert.Equal(t, "policies/child-gitlab.yaml", h.Policy)
}
func TestLoadWithBase_InvalidForgeAfterMerge(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
forge:
  invalid_platform:
    pre_script: test.sh
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
model: opus
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid base harness")
	assert.Contains(t, err.Error(), "unrecognized key")
}

func TestLoadWithBase_ValidationErrorAfterMerge(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
`)

	// Child clears the agent field (empty string doesn't override)
	// but then the merged result is invalid because agent is required
	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
agent: ""
`)

	// This should work because empty string doesn't override
	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)
	assert.Equal(t, "agents/base.md", h.Agent)
}

func TestLoadWithBase_BaseFileNotFound(t *testing.T) {
	dir := t.TempDir()

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: nonexistent.yaml
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "loading base chain")
}

func TestLoadWithBase_URLBase_NonHTTPS(t *testing.T) {
	dir := t.TempDir()

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: http://example.com/base.yaml#sha256=0000000000000000000000000000000000000000000000000000000000000000
allowed_remote_resources:
  - http://example.com/
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		OrgAllowlist: []string{"http://example.com/"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "https")
}

func TestLoadWithBase_SecurityInheritance(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
security:
  fail_mode: closed
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
model: opus
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	require.NotNil(t, h.Security)
	assert.Equal(t, "closed", h.Security.FailMode)
}

func TestLoadWithBase_SecurityChildOverrides(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
security:
  fail_mode: closed
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
security:
  fail_mode: open
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	require.NotNil(t, h.Security)
	assert.Equal(t, "open", h.Security.FailMode)
}

func TestLoadWithBase_APIServersConcat(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
api_servers:
  - name: base-api
    script: base-api.sh
    port: 8080
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
api_servers:
  - name: child-api
    script: child-api.sh
    port: 9090
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	require.Len(t, h.APIServers, 2)
	assert.Equal(t, "base-api", h.APIServers[0].Name)
	assert.Equal(t, "child-api", h.APIServers[1].Name)
}

func TestLoadWithBase_PluginsConcat(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
plugins:
  - plugin-a
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
plugins:
  - plugin-b
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	require.Len(t, h.Plugins, 2)
	assert.Equal(t, "plugin-a", h.Plugins[0].Path)
	assert.Equal(t, "plugin-b", h.Plugins[1].Path)
}

func TestLoadWithBase_ProvidersConcat(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
providers:
  - provider-a
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
providers:
  - provider-b
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	assert.Equal(t, []string{"provider-a", "provider-b"}, h.Providers)
}

func TestLoadWithBase_ProfilesConcat(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
openshell:
  profiles:
  - "https://github.com/org/repo/tree/main/profiles/claude-code.yaml#sha256=`+strings.Repeat("a", 64)+`"
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
openshell:
  profiles:
  - "https://github.com/org/repo/tree/main/profiles/vertex-ai.yaml#sha256=`+strings.Repeat("b", 64)+`"
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	require.Len(t, h.OpenShellProfiles(), 2)
	assert.Contains(t, h.OpenShellProfiles()[0], "claude-code")
	assert.Contains(t, h.OpenShellProfiles()[1], "vertex-ai")
}

func TestLoadWithBase_ProfilesChildOnlyInheritsBase(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
openshell:
  profiles:
  - "https://github.com/org/repo/tree/main/profiles/claude-code.yaml#sha256=`+strings.Repeat("a", 64)+`"
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	require.Len(t, h.OpenShellProfiles(), 1)
	assert.Contains(t, h.OpenShellProfiles()[0], "claude-code")
}

func TestLoadWithBase_ProfilesChildOnlyNoBase(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
openshell:
  profiles:
  - "https://github.com/org/repo/tree/main/profiles/vertex-ai.yaml#sha256=`+strings.Repeat("b", 64)+`"
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	require.Len(t, h.OpenShellProfiles(), 1)
	assert.Contains(t, h.OpenShellProfiles()[0], "vertex-ai")
}

func TestLoadWithBase_TimeoutInheritance(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
timeout_minutes: 30
sandbox_timeout_seconds: 600
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
model: opus
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	assert.Equal(t, 30, h.TimeoutMinutes)
	assert.Equal(t, 600, h.SandboxTimeoutSeconds)
}

func TestLoadWithBase_TriggerInheritance(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
trigger: 'event.entity.kind == "work_item"'
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
model: opus
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	assert.Equal(t, `event.entity.kind == "work_item"`, h.Trigger)
}

// A base two levels up that makes the checkout read-only keeps it read-only,
// unless the child says readonly_repo: false (#7360).
func TestLoadWithBase_ReadonlyRepoChainedInheritance(t *testing.T) {
	for _, tc := range []struct {
		name, child string
		want        bool
	}{
		{"child is silent", "base: parent.yaml\nmodel: opus\n", true},
		{"child says false", "base: parent.yaml\nreadonly_repo: false\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeTestHarness(t, dir, "grandparent.yaml", "agent: agents/base.md\nrole: test\nreadonly_repo: true\n")
			writeTestHarness(t, dir, "parent.yaml", "base: grandparent.yaml\nmodel: sonnet\n")
			path := writeTestHarness(t, dir, "child.yaml", tc.child)

			h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
			require.NoError(t, err)
			assert.Equal(t, tc.want, h.RepoReadonly())
		})
	}
}

func TestLoadWithBase_TriggerChildWins(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
trigger: 'event.entity.kind == "work_item"'
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
trigger: 'event.entity.kind == "change_proposal"'
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	assert.Equal(t, `event.entity.kind == "change_proposal"`, h.Trigger)
}

func TestLoadWithBase_TriggerChainedInheritance(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "c.yaml", `
agent: agents/c.md
role: test
trigger: 'event.entity.kind == "work_item"'
`)

	writeTestHarness(t, dir, "b.yaml", `
base: c.yaml
model: opus
`)

	path := writeTestHarness(t, dir, "a.yaml", `
base: b.yaml
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	assert.Equal(t, `event.entity.kind == "work_item"`, h.Trigger)
}

func TestLoadWithBase_RunnerEnvNilBase(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
runner_env:
  KEY1: value1
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	assert.Equal(t, map[string]string{"KEY1": "value1"}, h.RunnerEnv)
}

func TestURLDirPrefix(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{
			"https://raw.githubusercontent.com/org/repo/sha/harness/triage.yaml#sha256=abc123",
			"https://raw.githubusercontent.com/org/repo/sha/harness/",
		},
		{
			"https://example.com/path/to/file.yaml",
			"https://example.com/path/to/",
		},
		{
			"https://example.com/file.yaml#sha256=0000000000000000000000000000000000000000000000000000000000000000",
			"https://example.com/",
		},
		{
			"not-a-url",
			"",
		},
	}
	for _, tt := range tests {
		got := urlDirPrefix(tt.input)
		assert.Equal(t, tt.want, got, "urlDirPrefix(%q)", tt.input)
	}
}

func TestURLParentDirPrefix(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{
			"https://raw.githubusercontent.com/org/repo/sha/harness/triage.yaml#sha256=abc123",
			"https://raw.githubusercontent.com/org/repo/sha/",
		},
		{
			"https://example.com/path/to/file.yaml",
			"https://example.com/path/",
		},
		{
			// File at domain root: parent of "/" is still "/"
			"https://example.com/file.yaml#sha256=0000000000000000000000000000000000000000000000000000000000000000",
			"https://example.com/",
		},
		{
			"not-a-url",
			"",
		},
	}
	for _, tt := range tests {
		got := urlParentDirPrefix(tt.input)
		assert.Equal(t, tt.want, got, "urlParentDirPrefix(%q)", tt.input)
	}
}

func setupScriptTestServer(t *testing.T, harnessContent []byte, files map[string][]byte) (*httptest.Server, fetch.FetchPolicy) {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/harness/triage.yaml" {
			w.WriteHeader(http.StatusOK)
			w.Write(harnessContent)
			return
		}
		if content, ok := files[r.URL.Path]; ok {
			w.WriteHeader(http.StatusOK)
			w.Write(content)
			return
		}
		// Serve default content for declarative resource paths so
		// resolveBaseResources succeeds in tests focused on scripts.
		if strings.HasPrefix(r.URL.Path, "/agents/") ||
			strings.HasPrefix(r.URL.Path, "/policies/") ||
			strings.HasSuffix(r.URL.Path, "/SKILL.md") {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("# test resource"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)
	return server, policy
}

func TestLoadWithBase_URLBase_ScriptsFetched(t *testing.T) {
	preScript := []byte("#!/bin/bash\necho pre")
	postScript := []byte("#!/bin/bash\necho post")

	baseContent := []byte(`
agent: agents/triage.md
role: test
model: opus
pre_script: scripts/pre.sh
post_script: scripts/post.sh
`)

	// Scripts at /scripts/ (sibling to /harness/), matching real scaffold layout.
	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/scripts/pre.sh":  preScript,
		"/scripts/post.sh": postScript,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	assert.Equal(t, "agents/child.md", h.Agent)
	assert.Equal(t, "opus", h.Model)

	// Scripts resolved to local cache paths
	assert.NotEmpty(t, h.PreScript)
	assert.NotEmpty(t, h.PostScript)
	assert.True(t, filepath.IsAbs(h.PreScript), "pre_script should be absolute cache path")
	assert.True(t, filepath.IsAbs(h.PostScript), "post_script should be absolute cache path")
	assert.False(t, IsURL(h.PreScript), "pre_script should not be a URL")
	assert.False(t, IsURL(h.PostScript), "post_script should not be a URL")

	// Verify cached content
	preContent, err := os.ReadFile(h.PreScript)
	require.NoError(t, err)
	assert.Equal(t, preScript, preContent)

	postContent, err := os.ReadFile(h.PostScript)
	require.NoError(t, err)
	assert.Equal(t, postScript, postContent)

	// Dependencies: 1 base + 2 scripts + 1 agent resource
	require.Len(t, deps, 4)
	assert.Equal(t, "base", deps[0].Field)
	scriptFields := map[string]bool{}
	for _, d := range deps[1:] {
		if d.Type == "script" {
			scriptFields[d.Field] = true
			assert.False(t, d.CacheHit)
		}
	}
	assert.True(t, scriptFields["pre_script"])
	assert.True(t, scriptFields["post_script"])
	assert.Equal(t, "agent", deps[3].Field)
	assert.Equal(t, "resource", deps[3].Type)
}

func TestLoadWithBase_URLBase_ValidationLoopScriptFetched(t *testing.T) {
	validateScript := []byte("#!/bin/bash\necho validate")

	baseContent := []byte(`
agent: agents/triage.md
role: test
validation_loop:
  script: scripts/validate.sh
  max_iterations: 3
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/scripts/validate.sh": validateScript,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	require.NotNil(t, h.ValidationLoop)
	assert.True(t, filepath.IsAbs(h.ValidationLoop.Script))
	assert.Equal(t, 3, h.ValidationLoop.MaxIterations)

	content, err := os.ReadFile(h.ValidationLoop.Script)
	require.NoError(t, err)
	assert.Equal(t, validateScript, content)

	// 1 base + 1 validation script + 1 agent resource
	require.Len(t, deps, 3)
	assert.Equal(t, "validation_loop.script", deps[1].Field)
	assert.Equal(t, "script", deps[1].Type)
	assert.Equal(t, "agent", deps[2].Field)
	assert.Equal(t, "resource", deps[2].Type)
}

// A URL base's top-level api_servers[].script is a host-side script like
// pre_script: composition must fetch it from the base's source (under the
// same allowlist and integrity rules as the other resolveBase* paths) and
// rewrite the entry to the cached copy, instead of leaving the relative path
// to resolve later against the local .fullsend directory.
func TestLoadWithBase_URLBase_APIServerScriptFetched(t *testing.T) {
	apiScript := []byte("#!/bin/bash\necho api")

	baseContent := []byte(`
agent: agents/triage.md
role: test
api_servers:
  - name: api
    script: scripts/api.sh
    port: 8080
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/scripts/api.sh": apiScript,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	require.Len(t, h.APIServers, 1)
	assert.Equal(t, "api", h.APIServers[0].Name)
	assert.Equal(t, 8080, h.APIServers[0].Port)

	// The script is fetched from the source and the entry names the cached copy.
	script := h.APIServers[0].Script
	assert.False(t, IsURL(script), "api_servers[0].script should not be a URL")
	assert.NotEqual(t, "scripts/api.sh", script, "the relative path must be rewritten, not left to resolve against the local .fullsend directory")
	assert.True(t, filepath.IsAbs(script), "api_servers[0].script should be an absolute cache path")
	assert.True(t, isFullsendCachePath(script, cacheDir), "api_servers[0].script should name a copy inside fullsend's cache")

	content, err := os.ReadFile(script)
	require.NoError(t, err)
	assert.Equal(t, apiScript, content)

	// 1 base + 1 api server script + 1 agent resource
	require.Len(t, deps, 3)
	assert.Equal(t, "base", deps[0].Field)
	assert.Equal(t, "api_servers[0].script", deps[1].Field)
	assert.Equal(t, "script", deps[1].Type)
	assert.Equal(t, server.URL+"/scripts/api.sh", deps[1].URL)
	assert.False(t, deps[1].CacheHit)
	assert.Equal(t, script, deps[1].LocalPath)
	assert.Equal(t, "agent", deps[2].Field)
	assert.Equal(t, "resource", deps[2].Type)
}

// The fetch goes through the same allowlist as the other resolveBase* paths:
// a base whose api_servers[].script lives outside allowed_remote_resources
// is refused.
func TestLoadWithBase_URLBase_APIServerScriptNotAllowlisted(t *testing.T) {
	apiScript := []byte("#!/bin/bash\necho api")

	baseContent := []byte(`
role: test
api_servers:
  - name: api
    script: scripts/api.sh
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/scripts/api.sh": apiScript,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	// Only the harness itself is allowlisted, not the directory beside it.
	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/harness/"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in allowed_remote_resources")
	assert.Contains(t, err.Error(), "api_servers[0].script")
}

// A local base's api_servers[].script is not fetched: it stays a relative
// path for ResolveRelativeTo to resolve against the harness directory, as
// today.
func TestLoadWithBase_LocalBase_APIServerScriptUnchanged(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
api_servers:
  - name: api
    script: scripts/api.sh
`)

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: base.yaml
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	require.Len(t, h.APIServers, 1)
	assert.Equal(t, "scripts/api.sh", h.APIServers[0].Script,
		"a local base's api_servers[].script stays relative for ResolveRelativeTo")
	assert.Empty(t, deps)
}

func TestResolveBaseScripts_RejectsAbsoluteAPIServerScript(t *testing.T) {
	// api_servers[].script runs on the host like pre_script, so an absolute
	// path that is not already inside fullsend's own cache is untrusted and
	// must be rejected, not executed.
	base := &Harness{APIServers: []APIServer{{Name: "api", Script: "/etc/passwd"}}}
	_, err := resolveBaseScripts(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be a relative path, not an absolute path")
	assert.Contains(t, err.Error(), "api_servers[0].script")
}

func TestResolveBaseScripts_RejectsPathTraversalInAPIServerScript(t *testing.T) {
	base := &Harness{APIServers: []APIServer{{Name: "api", Script: "../../../etc/passwd"}}}
	_, err := resolveBaseScripts(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain path traversal")
	assert.Contains(t, err.Error(), "api_servers[0].script")
}

func TestResolveBaseScripts_SkipsURLInAPIServerScript(t *testing.T) {
	// URL-valued script fields are skipped, matching the other script
	// fields; standalone script URLs remain rejected by ValidateResourceTypes.
	base := &Harness{APIServers: []APIServer{{Name: "api", Script: "https://evil.com/malware.sh"}}}
	_, err := resolveBaseScripts(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.NoError(t, err)
	assert.Equal(t, "https://evil.com/malware.sh", base.APIServers[0].Script, "URL should be left unchanged")
}

func TestLoadWithBase_URLBase_ValidationLoopSchemaFetched(t *testing.T) {
	validateScript := []byte("#!/bin/bash\necho validate")
	schemaContent := []byte(`{"type":"object","properties":{"action":{"type":"string"}}}`)

	baseContent := []byte(`
agent: agents/triage.md
role: test
validation_loop:
  script: scripts/validate.sh
  schema: schemas/result.schema.json
  max_iterations: 2
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/scripts/validate.sh":        validateScript,
		"/schemas/result.schema.json": schemaContent,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	require.NotNil(t, h.ValidationLoop)
	assert.True(t, filepath.IsAbs(h.ValidationLoop.Schema))
	assert.Equal(t, 2, h.ValidationLoop.MaxIterations)

	content, err := os.ReadFile(h.ValidationLoop.Schema)
	require.NoError(t, err)
	assert.Equal(t, schemaContent, content)

	// 1 base + 1 validation script + 1 schema + 1 agent resource
	require.Len(t, deps, 4)
	assert.Equal(t, "validation_loop.script", deps[1].Field)
	assert.Equal(t, "script", deps[1].Type)
	assert.Equal(t, "validation_loop.schema", deps[2].Field)
	assert.Equal(t, "resource", deps[2].Type)
	assert.Equal(t, "agent", deps[3].Field)
	assert.Equal(t, "resource", deps[3].Type)
}

func TestLoadWithBase_URLBase_ValidationLoopSchemaFetchError(t *testing.T) {
	validateScript := []byte("#!/bin/bash\necho validate")

	baseContent := []byte(`
agent: agents/triage.md
role: test
validation_loop:
  script: scripts/validate.sh
  schema: schemas/missing.schema.json
  max_iterations: 2
`)

	// The server does NOT serve /schemas/missing.schema.json
	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/scripts/validate.sh": validateScript,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "validation_loop.schema")
}

func TestLoadWithBase_URLBase_ForgeScriptsFetched(t *testing.T) {
	forgePre := []byte("#!/bin/bash\necho forge-pre")
	forgePost := []byte("#!/bin/bash\necho forge-post")

	baseContent := []byte(`
agent: agents/triage.md
role: test
forge:
  github:
    pre_script: scripts/gh-pre.sh
    post_script: scripts/gh-post.sh
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/scripts/gh-pre.sh":  forgePre,
		"/scripts/gh-post.sh": forgePost,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
		ForgePlatform: "github",
	})
	require.NoError(t, err)

	// After forge resolution, scripts are promoted to top level
	assert.True(t, filepath.IsAbs(h.PreScript))
	assert.True(t, filepath.IsAbs(h.PostScript))

	preContent, err := os.ReadFile(h.PreScript)
	require.NoError(t, err)
	assert.Equal(t, forgePre, preContent)

	// 1 base + 2 forge scripts + 1 agent resource
	require.Len(t, deps, 4)
	for _, d := range deps[1:3] {
		assert.Equal(t, "script", d.Type)
		assert.Contains(t, d.Field, "forge.github.")
	}
	assert.Equal(t, "agent", deps[3].Field)
	assert.Equal(t, "resource", deps[3].Type)
}

func TestLoadWithBase_URLBase_ChildOverridesScript(t *testing.T) {
	baseContent := []byte(`
agent: agents/triage.md
role: test
pre_script: scripts/base-pre.sh
post_script: scripts/base-post.sh
`)
	preScript := []byte("#!/bin/bash\necho base-pre")
	postScript := []byte("#!/bin/bash\necho base-post")

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/scripts/base-pre.sh":  preScript,
		"/scripts/base-post.sh": postScript,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	// Child overrides pre_script; both base scripts are still fetched
	// before merge (we can't know which fields the child overrides yet).
	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
pre_script: local-pre.sh
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	// Child's pre_script wins
	assert.Equal(t, "local-pre.sh", h.PreScript)
	// Base's post_script fetched from remote
	assert.True(t, filepath.IsAbs(h.PostScript))

	// 1 base + 2 scripts + 1 agent resource: all are fetched BEFORE merge,
	// so pre_script is fetched even though the child overrides it afterward.
	require.Len(t, deps, 4)
}

func TestLoadWithBase_URLBase_ScriptNotInAllowlist(t *testing.T) {
	baseContent := []byte(`
agent: agents/triage.md
role: test
pre_script: scripts/pre.sh
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/scripts/pre.sh": []byte("#!/bin/bash"),
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	// Allowlist only covers /harness/triage.yaml, not /scripts/
	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/harness/triage.yaml"},
	})
	// The allowlist check is prefix-based, so /harness/triage.yaml as prefix
	// does NOT cover /scripts/pre.sh
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in allowed_remote_resources")
}

func TestLoadWithBase_URLBase_ScriptFetchFails(t *testing.T) {
	baseContent := []byte(`
agent: agents/triage.md
role: test
pre_script: scripts/missing.sh
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pre_script")
}

func TestLoadWithBase_URLBase_ScriptsOffline_NoCacheError(t *testing.T) {
	baseContent := []byte(`
agent: agents/triage.md
role: test
pre_script: scripts/pre.sh
`)
	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	// Pre-populate base harness in cache so it can be loaded offline
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/harness/triage.yaml", baseContent))

	baseURL := "https://example.com/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   fetch.FetchPolicy{Offline: true},
		OrgAllowlist:  []string{"https://example.com/"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "offline mode")
	assert.Contains(t, err.Error(), "fullsend lock")
}

func TestLoadWithBase_URLBase_ScriptsOffline_CacheHit(t *testing.T) {
	preScript := []byte("#!/bin/bash\necho cached-pre")

	baseContent := []byte(`
agent: agents/triage.md
role: test
pre_script: scripts/pre.sh
`)
	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	// Pre-populate base harness in cache
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/harness/triage.yaml", baseContent))
	// Pre-populate script in cache
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/scripts/pre.sh", preScript))
	// Add URL index entry for script
	scriptHash := fetch.ComputeSHA256(preScript)
	require.NoError(t, urlIndexPut(cacheDir, "https://example.com/scripts/pre.sh", scriptHash))
	// Pre-populate agent resource for resolveBaseResources
	agentRes := []byte("# test agent")
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/agents/triage.md", agentRes))
	agentResHash := fetch.ComputeSHA256(agentRes)
	require.NoError(t, urlIndexPut(cacheDir, "https://example.com/agents/triage.md", agentResHash))

	baseURL := "https://example.com/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   fetch.FetchPolicy{Offline: true},
		OrgAllowlist:  []string{"https://example.com/"},
	})
	require.NoError(t, err)

	assert.True(t, filepath.IsAbs(h.PreScript))
	content, err := os.ReadFile(h.PreScript)
	require.NoError(t, err)
	assert.Equal(t, preScript, content)

	// All deps should be cache hits
	require.Len(t, deps, 3)
	assert.True(t, deps[0].CacheHit, "base should be cache hit")
	assert.True(t, deps[1].CacheHit, "script should be cache hit")
	assert.True(t, deps[2].CacheHit, "agent resource should be cache hit")
}

func TestLoadWithBase_URLBase_ScriptExecutablePermission(t *testing.T) {
	scriptContent := []byte("#!/bin/bash\necho executable")

	baseContent := []byte(`
agent: agents/triage.md
role: test
pre_script: scripts/pre.sh
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/scripts/pre.sh": scriptContent,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	// Verify the cached script is executable
	info, err := os.Stat(h.PreScript)
	require.NoError(t, err)
	assert.True(t, info.Mode()&0o111 != 0, "cached script should be executable, got mode %o", info.Mode())
}

func TestLoadWithBase_URLBase_NoScripts_NoExtraFetches(t *testing.T) {
	baseContent := []byte(`
agent: agents/remote.md
role: test
model: sonnet
`)
	hash := computeHash(baseContent)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{})

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	_, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	// 1 base + 1 agent resource (no scripts)
	require.Len(t, deps, 2)
	assert.Equal(t, "base", deps[0].Field)
	assert.Equal(t, "agent", deps[1].Field)
	assert.Equal(t, "resource", deps[1].Type)
}

func TestLoadWithBase_URLBase_AuditLogForScripts(t *testing.T) {
	preScript := []byte("#!/bin/bash\necho pre")

	baseContent := []byte(`
agent: agents/triage.md
role: test
pre_script: scripts/pre.sh
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/scripts/pre.sh": preScript,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	auditLog := filepath.Join(dir, "audit.jsonl")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
		AuditLogPath:  auditLog,
		TraceID:       "test-trace-123",
	})
	require.NoError(t, err)

	// Verify audit log was written
	auditData, err := os.ReadFile(auditLog)
	require.NoError(t, err)
	auditStr := string(auditData)
	assert.Contains(t, auditStr, "base_script")
	assert.Contains(t, auditStr, "test-trace-123")
	assert.Contains(t, auditStr, "scripts/pre.sh")
}

func TestLoadWithBase_URLBase_ForgeValidationLoopScriptFetched(t *testing.T) {
	forgeValidate := []byte("#!/bin/bash\necho forge-validate")

	baseContent := []byte(`
agent: agents/triage.md
role: test
forge:
  github:
    validation_loop:
      script: scripts/gh-validate.sh
      max_iterations: 2
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/scripts/gh-validate.sh": forgeValidate,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
		ForgePlatform: "github",
	})
	require.NoError(t, err)

	require.NotNil(t, h.ValidationLoop)
	assert.True(t, filepath.IsAbs(h.ValidationLoop.Script))
	assert.Equal(t, 2, h.ValidationLoop.MaxIterations)

	content, err := os.ReadFile(h.ValidationLoop.Script)
	require.NoError(t, err)
	assert.Equal(t, forgeValidate, content)

	// 1 base + 1 forge validation_loop script + 1 agent resource
	require.Len(t, deps, 3)
	assert.Equal(t, "forge.github.validation_loop.script", deps[1].Field)
}

func TestLoadWithBase_URLBase_ForgeValidationLoopSchemaFetched(t *testing.T) {
	forgeValidate := []byte("#!/bin/bash\necho forge-validate")
	schemaContent := []byte(`{"type":"object"}`)

	baseContent := []byte(`
agent: agents/triage.md
role: test
forge:
  github:
    validation_loop:
      script: scripts/gh-validate.sh
      schema: schemas/result.schema.json
      max_iterations: 2
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/scripts/gh-validate.sh":     forgeValidate,
		"/schemas/result.schema.json": schemaContent,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
		ForgePlatform: "github",
	})
	require.NoError(t, err)

	require.NotNil(t, h.ValidationLoop)
	assert.True(t, filepath.IsAbs(h.ValidationLoop.Schema))

	content, err := os.ReadFile(h.ValidationLoop.Schema)
	require.NoError(t, err)
	assert.Equal(t, schemaContent, content)

	// 1 base + 1 forge validation_loop script + 1 forge schema + 1 agent resource
	require.Len(t, deps, 4)
	assert.Equal(t, "forge.github.validation_loop.script", deps[1].Field)
	assert.Equal(t, "forge.github.validation_loop.schema", deps[2].Field)
	assert.Equal(t, "resource", deps[2].Type)
}

func TestLoadWithBase_URLBase_ForgeValidationLoopSchemaFetchError(t *testing.T) {
	forgeValidate := []byte("#!/bin/bash\necho forge-validate")

	baseContent := []byte(`
agent: agents/triage.md
role: test
forge:
  github:
    validation_loop:
      script: scripts/gh-validate.sh
      schema: schemas/missing.schema.json
      max_iterations: 2
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/scripts/gh-validate.sh": forgeValidate,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
		ForgePlatform: "github",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "validation_loop.schema")
}

func TestLoadWithBase_URLBase_AgentInputNotFetched(t *testing.T) {
	baseContent := []byte(`
agent: agents/triage.md
role: test
agent_input: data/input
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	// agent_input is a directory at runtime — it is cleared from URL bases
	// to prevent the relative path resolving against the child's directory
	// where it won't exist.
	assert.Empty(t, h.AgentInput)

	// 1 base + 1 agent resource, no agent_input dep
	require.Len(t, deps, 2)
	assert.Equal(t, "base", deps[0].Field)
	assert.Equal(t, "agent", deps[1].Field)
	assert.Equal(t, "resource", deps[1].Type)
}

func TestLoadWithBase_URLBase_ForgeScriptFetchError(t *testing.T) {
	baseContent := []byte(`
agent: agents/triage.md
role: test
forge:
  github:
    pre_script: scripts/missing-forge.sh
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		ForgePlatform: "github",
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "forge.github.pre_script")
}

func TestLoadWithBase_URLBase_AllScriptTypes(t *testing.T) {
	preScript := []byte("#!/bin/bash\necho pre")
	postScript := []byte("#!/bin/bash\necho post")
	validateScript := []byte("#!/bin/bash\necho validate")

	baseContent := []byte(`
agent: agents/triage.md
role: test
pre_script: scripts/pre.sh
post_script: scripts/post.sh
validation_loop:
  script: scripts/validate.sh
  max_iterations: 3
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/scripts/pre.sh":      preScript,
		"/scripts/post.sh":     postScript,
		"/scripts/validate.sh": validateScript,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	assert.True(t, filepath.IsAbs(h.PreScript))
	assert.True(t, filepath.IsAbs(h.PostScript))
	require.NotNil(t, h.ValidationLoop)
	assert.True(t, filepath.IsAbs(h.ValidationLoop.Script))

	// 1 base + 3 scripts + 1 agent resource
	require.Len(t, deps, 5)
	depFields := map[string]bool{}
	for _, d := range deps[1:] {
		if d.Type == "script" {
			depFields[d.Field] = true
		}
	}
	assert.True(t, depFields["pre_script"])
	assert.True(t, depFields["post_script"])
	assert.True(t, depFields["validation_loop.script"])
	assert.Equal(t, "agent", deps[4].Field)
	assert.Equal(t, "resource", deps[4].Type)
}

func TestResolveBaseScripts_RejectsAbsolutePath(t *testing.T) {
	// Absolute paths that aren't already inside fullsend's own cache are
	// untrusted content and must be rejected — pre_script/post_script run
	// directly on the host via exec.Command, so this is the only guard
	// preventing a URL/base-sourced harness from pointing at an arbitrary
	// host path.
	base := &Harness{PreScript: "/etc/passwd"}
	_, err := resolveBaseScripts(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be a relative path, not an absolute path")
}

func TestResolveBaseScripts_SkipsCacheAbsolutePath(t *testing.T) {
	// Absolute paths already inside fullsend's own content-addressed cache
	// (as left behind by an earlier resolve step, e.g. base resolution
	// before this function runs again on the merged child) are left
	// unchanged rather than re-fetched or rejected.
	workspaceRoot := t.TempDir()
	cachePath, err := fetch.CachePath(workspaceRoot, strings.Repeat("a", 64))
	require.NoError(t, err)

	base := &Harness{PreScript: cachePath}
	_, err = resolveBaseScripts(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{WorkspaceRoot: workspaceRoot})
	require.NoError(t, err)
	assert.Equal(t, cachePath, base.PreScript, "already-cached absolute path should be left unchanged")
}

func TestIsFullsendCachePath(t *testing.T) {
	workspaceRoot := filepath.Join(string(filepath.Separator), "workspace", "repo")
	cachePath, err := fetch.CachePath(workspaceRoot, strings.Repeat("a", 64))
	require.NoError(t, err)

	// Build a relative cache path as dispatch produces when WorkspaceRoot
	// is "." (filepath.Dir(".fullsend") == ".").
	relCachePath, err := fetch.CachePath(".", strings.Repeat("b", 64))
	require.NoError(t, err)
	relCacheContentPath := filepath.Join(relCachePath, "content")

	tests := []struct {
		name          string
		path          string
		workspaceRoot string
		want          bool
	}{
		{"cache path under workspace root", cachePath, workspaceRoot, true},
		{"relative path", "scripts/pre.sh", workspaceRoot, false},
		{"empty path", "", workspaceRoot, false},
		{"empty workspace root", cachePath, "", false},
		{"absolute path outside cache root", filepath.Join(string(filepath.Separator), "etc", "passwd"), workspaceRoot, false},
		{"absolute path under an unrelated sibling directory", filepath.Join(workspaceRoot, "other", ".fullsend-cache", "x"), workspaceRoot, false},
		{"absolute path with cache dir name as a prefix, not a parent", filepath.Join(workspaceRoot, ".fullsend-cache-evil", "x"), workspaceRoot, false},
		// Relative WorkspaceRoot: cache paths from CachePath(".") are
		// relative, e.g. ".fullsend-cache/resources/sha256/<hash>".
		// isFullsendCachePath must still recognise them.
		{"relative cache path with relative workspace root", relCacheContentPath, ".", true},
		{"relative non-cache path with relative workspace root", "agents/triage.md", ".", false},
		// Edge case: cache directory itself (rel == ".") — the directory is
		// considered part of the cache tree, matching the existing guard
		// (rel != ".." && !HasPrefix(rel, "../")).
		{"cache directory itself", filepath.Join(workspaceRoot, ".fullsend-cache"), workspaceRoot, true},
		{"relative cache directory itself", ".fullsend-cache", ".", true},
		// Exact parent traversal: p is the workspace root itself, so
		// filepath.Rel returns ".." which the guard rejects.
		{"workspace root is not a cache path", workspaceRoot, workspaceRoot, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isFullsendCachePath(tt.path, tt.workspaceRoot))
		})
	}
}

func TestResolveBaseScripts_RejectsPathTraversal(t *testing.T) {
	base := &Harness{PostScript: "../../../etc/passwd"}
	_, err := resolveBaseScripts(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain path traversal")
	assert.Contains(t, err.Error(), "post_script")
}

func TestResolveBaseScripts_SkipsURLInScriptField(t *testing.T) {
	// URL-valued script fields are skipped, matching resolveBaseResources
	// behavior. Standalone script URLs remain rejected by ADR-0038 via
	// ValidateResourceTypes; this function only handles base composition.
	base := &Harness{PreScript: "https://evil.com/malware.sh"}
	_, err := resolveBaseScripts(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.NoError(t, err)
	assert.Equal(t, "https://evil.com/malware.sh", base.PreScript, "URL should be left unchanged")
}

func TestResolveBaseScripts_RejectsAbsoluteValidationLoopScript(t *testing.T) {
	base := &Harness{
		ValidationLoop: &ValidationLoop{Script: "/usr/bin/evil"},
	}
	_, err := resolveBaseScripts(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be a relative path, not an absolute path")
}

func TestResolveBaseScripts_SkipsURLValidationLoopScript(t *testing.T) {
	// URL-valued ValidationLoop.Script fields are skipped, matching the
	// URL skip behavior for top-level script fields. This exercises the
	// !IsURL() branch of the compound guard on the ValidationLoop.Script
	// condition.
	base := &Harness{
		ValidationLoop: &ValidationLoop{Script: "https://example.com/loop.sh"},
	}
	_, err := resolveBaseScripts(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.NoError(t, err)
	assert.Equal(t, "https://example.com/loop.sh", base.ValidationLoop.Script, "URL should be left unchanged")
}

func TestResolveBaseScripts_RejectsAbsoluteForgeScript(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {PreScript: "/usr/bin/evil"},
		},
	}
	_, err := resolveBaseScripts(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "github"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be a relative path, not an absolute path")
}

func TestResolveBaseScripts_RejectsTraversalInForgeScript(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {PostScript: "../escape.sh"},
		},
	}
	_, err := resolveBaseScripts(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "github"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain path traversal")
	assert.Contains(t, err.Error(), "forge.github.post_script")
}

func TestResolveBaseScripts_RejectsAbsoluteForgeValidationLoop(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"gitlab": {
				ValidationLoop: &ValidationLoop{Script: "/usr/bin/evil"},
			},
		},
	}
	_, err := resolveBaseScripts(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "gitlab"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be a relative path, not an absolute path")
}

func TestResolveBaseScripts_RejectsTraversalInValidationLoopSchema(t *testing.T) {
	base := &Harness{
		ValidationLoop: &ValidationLoop{
			Schema: "../../../etc/shadow",
		},
	}
	_, err := resolveBaseScripts(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain path traversal")
	assert.Contains(t, err.Error(), "validation_loop.schema")
}

func TestResolveBaseScripts_RejectsTraversalInForgeValidationLoopSchema(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {
				ValidationLoop: &ValidationLoop{
					Schema: "../escape.json",
				},
			},
		},
	}
	_, err := resolveBaseScripts(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "github"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain path traversal")
	assert.Contains(t, err.Error(), "forge.github.validation_loop.schema")
}

func TestResolveBaseScripts_RejectsAbsoluteValidationLoopSchema(t *testing.T) {
	base := &Harness{
		ValidationLoop: &ValidationLoop{
			Schema: "/etc/schema.json",
		},
	}
	_, err := resolveBaseScripts(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be a relative path, not an absolute path")
}

func TestResolveBaseScripts_RejectsNullBytes(t *testing.T) {
	base := &Harness{PreScript: "scripts/pre\x00.sh"}
	_, err := resolveBaseScripts(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain null bytes")
}

func TestResolveBaseScripts_RejectsQueryMarker(t *testing.T) {
	base := &Harness{PreScript: "scripts/pre.sh?param=1"}
	_, err := resolveBaseScripts(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain query or fragment markers")
}

func TestResolveBaseScripts_RejectsFragmentMarker(t *testing.T) {
	base := &Harness{PostScript: "scripts/post.sh#anchor"}
	_, err := resolveBaseScripts(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain query or fragment markers")
}

func TestResolveBaseScripts_ClearsAgentInput(t *testing.T) {
	base := &Harness{AgentInput: "data/input"}
	deps, err := resolveBaseScripts(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.NoError(t, err)
	assert.Empty(t, base.AgentInput)
	assert.Empty(t, deps)
}

// TestFetchBaseScriptOrDir_DirectoryFetch verifies that fetchBaseScriptOrDir
// fetches the entire script directory (via TreeFetcher) when the URL is a
// raw.githubusercontent.com URL, ensuring companion files are co-located.
func TestFetchBaseScriptOrDir_DirectoryFetch(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	fetcher := fakeTreeFetcher(map[string][]byte{
		"pre-code.sh":                []byte("#!/bin/bash\necho pre"),
		"post-code.sh":               []byte("#!/bin/bash\necho post"),
		"process-fix-result.py":      []byte("#!/usr/bin/env python3\nprint('fix')"),
		"resolve-precommit-tools.py": []byte("#!/usr/bin/env python3\nprint('resolve')"),
		"install-precommit-tools.sh": []byte("#!/bin/bash\necho install"),
	})

	baseURLDir := "https://raw.githubusercontent.com/org/repo/abc123/"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	dep, contentPath, err := fetchBaseScriptOrDir(
		context.Background(), "pre_script", baseURLDir,
		"scripts/pre-code.sh", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
		})
	require.NoError(t, err)

	// Script content is correct
	content, err := os.ReadFile(contentPath)
	require.NoError(t, err)
	assert.Equal(t, []byte("#!/bin/bash\necho pre"), content)

	// Dependency reports directory type
	assert.Equal(t, "directory", dep.Type)
	assert.Equal(t, "pre_script", dep.Field)
	assert.False(t, dep.CacheHit)

	// Companion files are co-located in the same directory
	scriptDir := filepath.Dir(contentPath)
	for _, companion := range []string{"post-code.sh", "process-fix-result.py", "resolve-precommit-tools.py", "install-precommit-tools.sh"} {
		companionPath := filepath.Join(scriptDir, companion)
		_, statErr := os.Stat(companionPath)
		assert.NoError(t, statErr, "companion file %s should exist", companion)
	}
}

// TestFetchBaseScriptOrDir_SiblingCacheHit verifies that a second call for a
// sibling script in the same directory hits the cache populated by the first.
func TestFetchBaseScriptOrDir_SiblingCacheHit(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	callCount := 0
	fetcher := func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		callCount++
		return map[string][]byte{
			"pre-code.sh":  []byte("#!/bin/bash\necho pre"),
			"post-code.sh": []byte("#!/bin/bash\necho post"),
		}, nil
	}

	baseURLDir := "https://raw.githubusercontent.com/org/repo/abc123/"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}
	opts := ComposeOpts{
		WorkspaceRoot: cacheDir,
		TreeFetcher:   fetcher,
	}

	// First call fetches the tree
	dep1, path1, err := fetchBaseScriptOrDir(
		context.Background(), "pre_script", baseURLDir,
		"scripts/pre-code.sh", allowlist, opts)
	require.NoError(t, err)
	assert.False(t, dep1.CacheHit)
	assert.Equal(t, 1, callCount, "TreeFetcher should be called once")

	// Second call for sibling script hits cache
	dep2, path2, err := fetchBaseScriptOrDir(
		context.Background(), "post_script", baseURLDir,
		"scripts/post-code.sh", allowlist, opts)
	require.NoError(t, err)
	assert.True(t, dep2.CacheHit, "sibling script should be a cache hit")
	assert.Equal(t, 1, callCount, "TreeFetcher should NOT be called again")

	// Both scripts resolve to valid content
	c1, _ := os.ReadFile(path1)
	assert.Equal(t, []byte("#!/bin/bash\necho pre"), c1)
	c2, _ := os.ReadFile(path2)
	assert.Equal(t, []byte("#!/bin/bash\necho post"), c2)

	// Both scripts are in the same directory
	assert.Equal(t, filepath.Dir(path1), filepath.Dir(path2))
}

// TestFetchBaseScriptOrDir_FallbackToSingleFile verifies that scripts fetched
// from non-raw.githubusercontent.com URLs fall back to single-file fetching.
func TestFetchBaseScriptOrDir_FallbackToSingleFile(t *testing.T) {
	preScript := []byte("#!/bin/bash\necho pre")

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/scripts/pre.sh" {
			w.WriteHeader(http.StatusOK)
			w.Write(preScript)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	dep, contentPath, err := fetchBaseScriptOrDir(
		context.Background(), "pre_script", server.URL+"/",
		"scripts/pre.sh", []string{server.URL + "/"}, ComposeOpts{
			WorkspaceRoot: cacheDir,
			FetchPolicy:   policy,
		})
	require.NoError(t, err)

	// Falls back to single-file fetch (not directory)
	assert.Equal(t, "script", dep.Type)

	content, err := os.ReadFile(contentPath)
	require.NoError(t, err)
	assert.Equal(t, preScript, content)
}

// TestFetchBaseScriptOrDir_NoDirComponent verifies that scripts without a
// directory component (e.g., "pre.sh" not "scripts/pre.sh") always use
// single-file fetch.
func TestFetchBaseScriptOrDir_NoDirComponent(t *testing.T) {
	preScript := []byte("#!/bin/bash\necho pre")

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pre.sh" {
			w.WriteHeader(http.StatusOK)
			w.Write(preScript)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	dep, contentPath, err := fetchBaseScriptOrDir(
		context.Background(), "pre_script", server.URL+"/",
		"pre.sh", []string{server.URL + "/"}, ComposeOpts{
			WorkspaceRoot: cacheDir,
			FetchPolicy:   policy,
		})
	require.NoError(t, err)

	// Single-file fetch because no directory component
	assert.Equal(t, "script", dep.Type)

	content, err := os.ReadFile(contentPath)
	require.NoError(t, err)
	assert.Equal(t, preScript, content)
}

// TestFetchBaseScriptOrDir_OnlyTargetExecutable verifies that only the target
// script is made executable, not companion files in the directory.
func TestFetchBaseScriptOrDir_OnlyTargetExecutable(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	fetcher := fakeTreeFetcher(map[string][]byte{
		"pre-code.sh":          []byte("#!/bin/bash"),
		"install-precommit.sh": []byte("#!/bin/bash"),
		"resolve-precommit.py": []byte("#!/usr/bin/env python3"),
	})

	baseURLDir := "https://raw.githubusercontent.com/org/repo/abc123/"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	_, contentPath, err := fetchBaseScriptOrDir(
		context.Background(), "pre_script", baseURLDir,
		"scripts/pre-code.sh", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
		})
	require.NoError(t, err)

	// Target script is executable.
	info, err := os.Stat(contentPath)
	require.NoError(t, err)
	assert.True(t, info.Mode()&0o111 != 0, "target script should be executable")

	// Companion files are NOT executable.
	scriptDir := filepath.Dir(contentPath)
	for _, name := range []string{"install-precommit.sh", "resolve-precommit.py"} {
		info, err := os.Stat(filepath.Join(scriptDir, name))
		require.NoError(t, err)
		assert.True(t, info.Mode()&0o111 == 0, "%s should NOT be executable", name)
	}
}

// TestFetchBaseScriptOrDir_TransientErrorFallback verifies that a transient
// tree-fetch error falls back to single-file fetching instead of failing.
func TestFetchBaseScriptOrDir_TransientErrorFallback(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURLDir := "https://raw.githubusercontent.com/org/repo/abc123/"
	fileURL := baseURLDir + "scripts/pre-code.sh"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	// Pre-populate the single-file cache so the fallback to fetchBaseFile
	// returns from cache without making an HTTP request.
	preScript := []byte("#!/bin/bash\necho pre")
	require.NoError(t, fetch.CachePut(cacheDir, fileURL, preScript))
	hash := fetch.ComputeSHA256(preScript)
	require.NoError(t, urlIndexPut(cacheDir, fileURL, hash))

	failFetcher := func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		return nil, &gitfetch.TransientError{Err: fmt.Errorf("connection refused")}
	}

	dep, contentPath, err := fetchBaseScriptOrDir(
		context.Background(), "pre_script", baseURLDir,
		"scripts/pre-code.sh", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   failFetcher,
		})
	require.NoError(t, err)

	// Falls back to single-file fetch from cache.
	assert.Equal(t, "script", dep.Type)
	assert.True(t, dep.CacheHit)

	content, err := os.ReadFile(contentPath)
	require.NoError(t, err)
	assert.Equal(t, preScript, content)
}

// TestFetchBaseScriptOrDir_NonTransientErrorPropagates verifies that
// non-transient tree-fetch errors are propagated, not silently swallowed.
func TestFetchBaseScriptOrDir_NonTransientErrorPropagates(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURLDir := "https://raw.githubusercontent.com/org/repo/abc123/"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	failFetcher := func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		return nil, fmt.Errorf("authentication failed: 401 Unauthorized")
	}

	_, _, err := fetchBaseScriptOrDir(
		context.Background(), "pre_script", baseURLDir,
		"scripts/pre-code.sh", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   failFetcher,
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "authentication failed")
}

// TestFetchBaseScriptOrDir_CacheHitAllowlistEnforced verifies that the
// cache-hit path rejects requests when the URL is no longer in the allowlist.
func TestFetchBaseScriptOrDir_CacheHitAllowlistEnforced(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	fetcher := fakeTreeFetcher(map[string][]byte{
		"pre-code.sh": []byte("#!/bin/bash\necho pre"),
	})

	baseURLDir := "https://raw.githubusercontent.com/org/repo/abc123/"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	// First call populates the cache.
	_, _, err := fetchBaseScriptOrDir(
		context.Background(), "pre_script", baseURLDir,
		"scripts/pre-code.sh", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
		})
	require.NoError(t, err)

	// Second call with an empty allowlist should be rejected, even though
	// the content is cached.
	_, _, err = fetchBaseScriptOrDir(
		context.Background(), "pre_script", baseURLDir,
		"scripts/pre-code.sh", nil, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in allowed_remote_resources")
}

// TestFetchBaseScriptOrDir_OfflineFileURLFallback verifies that in offline
// mode, when the scriptdir: cache key misses, the per-file URL index entry
// (stored by fetchBaseScriptDirTree) is used to find directory-cached content.
func TestFetchBaseScriptOrDir_OfflineFileURLFallback(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURLDir := "https://raw.githubusercontent.com/org/repo/abc123/"
	fileURL := baseURLDir + "scripts/pre-code.sh"
	scriptDirURL := baseURLDir + "scripts"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	// Simulate a previous directory-fetch by populating the directory cache
	// and the per-file URL index entry, but NOT the scriptdir: key.
	files := map[string][]byte{
		"pre-code.sh": []byte("#!/bin/bash\necho pre"),
	}
	treeHash, err := fetch.CachePutDir(cacheDir, fileURL, files)
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, fileURL, treeHash))
	// Intentionally skip: urlIndexPut(cacheDir, "scriptdir:"+scriptDirURL, treeHash)
	_ = scriptDirURL

	dep, contentPath, err := fetchBaseScriptOrDir(
		context.Background(), "pre_script", baseURLDir,
		"scripts/pre-code.sh", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			FetchPolicy:   fetch.FetchPolicy{Offline: true},
		})
	require.NoError(t, err)

	assert.Equal(t, "directory", dep.Type)
	assert.True(t, dep.CacheHit)

	content, err := os.ReadFile(contentPath)
	require.NoError(t, err)
	assert.Equal(t, []byte("#!/bin/bash\necho pre"), content)
}

// TestFetchBaseScriptOrDir_CacheHitMissingScript verifies that when the
// directory cache hit finds the tree but the target script is not in it,
// the cache loop continues to the next key and eventually falls through.
func TestFetchBaseScriptOrDir_CacheHitMissingScript(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURLDir := "https://raw.githubusercontent.com/org/repo/abc123/"
	scriptDirURL := baseURLDir + "scripts"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	// Populate directory cache with files that do NOT include the target script.
	files := map[string][]byte{
		"other.sh": []byte("#!/bin/bash\necho other"),
	}
	treeHash, err := fetch.CachePutDir(cacheDir, scriptDirURL+"/other.sh", files)
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, "scriptdir:"+scriptDirURL, treeHash))

	// The cache-hit path finds the directory but os.Stat fails for the
	// target script → continue. Falls through to fetchBaseFile which
	// fails in offline mode.
	_, _, err = fetchBaseScriptOrDir(
		context.Background(), "pre_script", baseURLDir,
		"scripts/missing.sh", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			FetchPolicy:   fetch.FetchPolicy{Offline: true},
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in cache and offline mode")
}

// TestFetchBaseScriptDirTree_DirPrefixNotAllowed verifies that
// fetchBaseScriptDirTree rejects when the directory prefix is not in the
// allowlist, even if the individual file URL is allowed.
func TestFetchBaseScriptDirTree_DirPrefixNotAllowed(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	scriptDirURL := "https://raw.githubusercontent.com/org/repo/abc123/scripts"
	scriptFileURL := scriptDirURL + "/pre-code.sh"
	// Allowlist covers only the file, not the directory prefix.
	allowlist := []string{scriptFileURL}

	_, _, err := fetchBaseScriptDirTree(
		context.Background(), "pre_script", scriptDirURL, scriptFileURL,
		"pre-code.sh", "matched-by-file", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fakeTreeFetcher(map[string][]byte{"pre-code.sh": []byte("#!/bin/bash")}),
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in allowed_remote_resources")
}

// TestFetchBaseScriptDirTree_FetchErrorWithToken verifies that tree-fetch
// errors omit the GH_TOKEN hint when a token is already provided.
func TestFetchBaseScriptDirTree_FetchErrorWithToken(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	scriptDirURL := "https://raw.githubusercontent.com/org/repo/abc123/scripts"
	scriptFileURL := scriptDirURL + "/pre-code.sh"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	failFetcher := func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		return nil, fmt.Errorf("permission denied")
	}

	_, _, err := fetchBaseScriptDirTree(
		context.Background(), "pre_script", scriptDirURL, scriptFileURL,
		"pre-code.sh", "matched", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   failFetcher,
			GitToken:      "ghp_test",
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "permission denied")
	assert.NotContains(t, err.Error(), "hint:")
}

// TestFetchBaseScriptDirTree_ScriptNotFound verifies the error when the target
// script is missing from the fetched directory tree.
func TestFetchBaseScriptDirTree_ScriptNotFound(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	scriptDirURL := "https://raw.githubusercontent.com/org/repo/abc123/scripts"
	scriptFileURL := scriptDirURL + "/missing.sh"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	fetcher := fakeTreeFetcher(map[string][]byte{
		"other.sh": []byte("#!/bin/bash\necho other"),
	})

	_, _, err := fetchBaseScriptDirTree(
		context.Background(), "pre_script", scriptDirURL, scriptFileURL,
		"missing.sh", "matched", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing.sh not found in directory")
}

// TestFetchBaseScriptOrDir_AllowlistRejectionOnFetchPath verifies that the
// fetch path (not just the cache-hit path) enforces the allowlist.
func TestFetchBaseScriptOrDir_AllowlistRejectionOnFetchPath(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	// Use a raw.githubusercontent.com URL so ParseRawContentURL succeeds,
	// but use an allowlist that does NOT match the file URL.
	baseURLDir := "https://raw.githubusercontent.com/org/repo/abc123/"
	allowlist := []string{"https://raw.githubusercontent.com/other-org/"}

	_, _, err := fetchBaseScriptOrDir(
		context.Background(), "pre_script", baseURLDir,
		"scripts/pre-code.sh", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in allowed_remote_resources")
}

// TestFetchBaseScriptDirTree_FetchErrorWithoutToken verifies that tree-fetch
// errors include the GH_TOKEN hint when no token is provided.
func TestFetchBaseScriptDirTree_FetchErrorWithoutToken(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	scriptDirURL := "https://raw.githubusercontent.com/org/repo/abc123/scripts"
	scriptFileURL := scriptDirURL + "/pre-code.sh"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	failFetcher := func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		return nil, fmt.Errorf("connection refused")
	}

	_, _, err := fetchBaseScriptDirTree(
		context.Background(), "pre_script", scriptDirURL, scriptFileURL,
		"pre-code.sh", "matched", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   failFetcher,
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hint:")
	assert.Contains(t, err.Error(), "scripts")
}

// TestFetchBaseScriptDirTree_ParseRawURLError verifies the error path when
// ParseRawContentURL fails inside fetchBaseScriptDirTree (defensive check).
func TestFetchBaseScriptDirTree_ParseRawURLError(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	scriptDirURL := "https://example.com/not-a-raw-url/scripts"
	scriptFileURL := scriptDirURL + "/pre-code.sh"
	allowlist := []string{"https://example.com/"}

	_, _, err := fetchBaseScriptDirTree(
		context.Background(), "pre_script", scriptDirURL, scriptFileURL,
		"pre-code.sh", "matched", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parsing raw URL")
}

// TestFetchBaseScriptDirTree_ErrorMessagesIncludePath verifies that error
// messages from fetchBaseScriptDirTree include the directory path.
func TestFetchBaseScriptDirTree_ErrorMessagesIncludePath(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	scriptDirURL := "https://raw.githubusercontent.com/org/repo/abc123/my-scripts"
	scriptFileURL := scriptDirURL + "/run.sh"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	// Test with token to verify the non-hint error path also includes path.
	failFetcher := func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		return nil, fmt.Errorf("server error")
	}

	_, _, err := fetchBaseScriptDirTree(
		context.Background(), "pre_script", scriptDirURL, scriptFileURL,
		"run.sh", "matched", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   failFetcher,
			GitToken:      "ghp_token",
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "my-scripts")
}

func TestValidateBaseRelPath_AllowsDotsInFilename(t *testing.T) {
	err := validateBaseRelPath("pre_script", "scripts/foo..bar.sh")
	assert.NoError(t, err)
}

func TestResolveBaseScripts_InvalidBaseURL(t *testing.T) {
	base := &Harness{PreScript: "scripts/pre.sh"}
	_, err := resolveBaseScripts(context.Background(), base, "not-a-valid-url", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot determine directory")
}

// TestLoadWithBase_URLBase_ScriptsRelativeToScaffoldRoot verifies that URL
// base script resolution matches local resolution: scripts are relative to
// the scaffold root (parent of harness/), not to the YAML file's directory.
// This mirrors the real scaffold layout where harness/ and scripts/ are siblings.
func TestLoadWithBase_URLBase_ScriptsRelativeToScaffoldRoot(t *testing.T) {
	preScript := []byte("#!/bin/bash\necho pre")
	postScript := []byte("#!/bin/bash\necho post")

	baseContent := []byte(`
agent: agents/triage.md
role: test
model: opus
pre_script: scripts/pre.sh
post_script: scripts/post.sh
`)

	// Mount scripts at /scripts/ (sibling to /harness/), matching real layout.
	// The YAML lives at /harness/triage.yaml, so urlDirPrefix gives /harness/.
	// Scripts should resolve relative to / (the scaffold root), not /harness/.
	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/scripts/pre.sh":  preScript,
		"/scripts/post.sh": postScript,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	assert.Equal(t, "agents/child.md", h.Agent)

	// Scripts resolved to local cache paths
	assert.NotEmpty(t, h.PreScript, "pre_script should be resolved")
	assert.NotEmpty(t, h.PostScript, "post_script should be resolved")
	assert.True(t, filepath.IsAbs(h.PreScript), "pre_script should be absolute cache path")
	assert.True(t, filepath.IsAbs(h.PostScript), "post_script should be absolute cache path")

	// Verify cached content matches
	preContent, err := os.ReadFile(h.PreScript)
	require.NoError(t, err)
	assert.Equal(t, preScript, preContent)

	postContent, err := os.ReadFile(h.PostScript)
	require.NoError(t, err)
	assert.Equal(t, postScript, postContent)

	// Dependencies: 1 base + 2 scripts + 1 agent resource
	require.Len(t, deps, 4)
}

func TestLoadWithBase_URLBase_AgentAndPolicyFetched(t *testing.T) {
	baseContent := []byte(`
agent: agents/triage.md
policy: policies/sandbox.yaml
role: test
model: sonnet
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	// Child overrides agent, base policy is inherited
	assert.Equal(t, "agents/child.md", h.Agent)
	assert.True(t, filepath.IsAbs(h.Policy), "policy should be resolved to cache path")

	// 1 base + 1 agent resource + 1 policy resource
	require.Len(t, deps, 3)
	assert.Equal(t, "base", deps[0].Field)

	resourceFields := map[string]string{}
	for _, d := range deps[1:] {
		resourceFields[d.Field] = d.Type
	}
	assert.Equal(t, "resource", resourceFields["agent"])
	assert.Equal(t, "resource", resourceFields["policy"])
}

func TestLoadWithBase_URLBase_SkillFetchedAndCachedAsDir(t *testing.T) {
	skillContent := []byte("# Test skill\nThis is a test skill.")

	baseContent := []byte(`
agent: agents/triage.md
role: test
skills:
  - skills/triage-labels
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/skills/triage-labels/SKILL.md": skillContent,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	// The test server URL is not a raw.githubusercontent.com URL, so the
	// forge URL parser cannot extract a clone URL and skill resolution
	// errors out.
	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a raw.githubusercontent.com URL")
}

func TestLoadWithBase_URLBase_SkillOfflineCacheHit(t *testing.T) {
	skillContent := []byte("# Cached skill")

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseContent := []byte(`
agent: agents/triage.md
role: test
skills:
  - skills/common
`)
	hash := computeHash(baseContent)

	// Pre-populate base in cache
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/harness/triage.yaml", baseContent))

	// Pre-populate agent resource
	agentRes := []byte("# triage agent")
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/agents/triage.md", agentRes))
	require.NoError(t, urlIndexPut(cacheDir, "https://example.com/agents/triage.md", fetch.ComputeSHA256(agentRes)))

	// Pre-populate the skill SKILL.md in cache and URL index
	skillFileURL := "https://example.com/skills/common/SKILL.md"
	require.NoError(t, fetch.CachePut(cacheDir, skillFileURL, skillContent))
	skillFileHash := fetch.ComputeSHA256(skillContent)
	require.NoError(t, urlIndexPut(cacheDir, skillFileURL, skillFileHash))

	// Cache the skill directory tree
	files := map[string][]byte{"SKILL.md": skillContent}
	treeHash, err := fetch.CachePutDir(cacheDir, skillFileURL, files)
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, "skill:"+skillFileURL, treeHash))

	baseURL := "https://example.com/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   fetch.FetchPolicy{Offline: true},
		OrgAllowlist:  []string{"https://example.com/"},
	})
	require.NoError(t, err)

	// Skill resolved from cache
	require.Len(t, h.Skills, 1)
	assert.True(t, filepath.IsAbs(h.Skills[0].Source))

	// Verify content from cache
	cachedSkillMD := filepath.Join(h.Skills[0].Source, "SKILL.md")
	content, err := os.ReadFile(cachedSkillMD)
	require.NoError(t, err)
	assert.Equal(t, skillContent, content)

	// 1 base + 1 agent + 1 skill, all cache hits
	require.Len(t, deps, 3)
	assert.True(t, deps[0].CacheHit, "base should be cache hit")
	assert.True(t, deps[1].CacheHit, "agent should be cache hit")
	assert.True(t, deps[2].CacheHit, "skill should be cache hit")
	assert.Equal(t, "directory", deps[2].Type)
}

func TestLoadWithBase_URLBase_ResourceOfflineCacheHit(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseContent := []byte(`
agent: agents/triage.md
policy: policies/sandbox.yaml
role: test
`)
	hash := computeHash(baseContent)

	// Pre-populate base
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/harness/triage.yaml", baseContent))

	// Pre-populate agent resource
	agentContent := []byte("You are a triage agent.")
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/agents/triage.md", agentContent))
	require.NoError(t, urlIndexPut(cacheDir, "https://example.com/agents/triage.md", fetch.ComputeSHA256(agentContent)))

	// Pre-populate policy resource
	policyContent := []byte("deny: all")
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/policies/sandbox.yaml", policyContent))
	require.NoError(t, urlIndexPut(cacheDir, "https://example.com/policies/sandbox.yaml", fetch.ComputeSHA256(policyContent)))

	baseURL := "https://example.com/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/local.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   fetch.FetchPolicy{Offline: true},
		OrgAllowlist:  []string{"https://example.com/"},
	})
	require.NoError(t, err)

	// Child overrides agent, base policy is resolved from cache
	assert.Equal(t, "agents/local.md", h.Agent)
	assert.True(t, filepath.IsAbs(h.Policy))

	// Verify policy content from cache
	policyData, err := os.ReadFile(h.Policy)
	require.NoError(t, err)
	assert.Equal(t, policyContent, policyData)

	// 1 base + 1 agent + 1 policy, all cache hits
	require.Len(t, deps, 3)
	for _, d := range deps {
		assert.True(t, d.CacheHit, "%s should be cache hit", d.Field)
	}
}

func TestLoadWithBase_URLBase_SkillNotInAllowlist(t *testing.T) {
	baseContent := []byte(`
agent: agents/triage.md
role: test
skills:
  - skills/restricted
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	// Allowlist only covers /harness/ and /agents/ — skills at /skills/ not covered
	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/harness/", server.URL + "/agents/"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in allowed_remote_resources")
	assert.Contains(t, err.Error(), "skills[0]")
}

func TestLoadWithBase_URLBase_SkillOfflineNoCache(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseContent := []byte(`
agent: agents/triage.md
role: test
skills:
  - skills/uncached
`)
	hash := computeHash(baseContent)

	// Pre-populate base and agent, but NOT the skill
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/harness/triage.yaml", baseContent))
	agentRes := []byte("# agent")
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/agents/triage.md", agentRes))
	require.NoError(t, urlIndexPut(cacheDir, "https://example.com/agents/triage.md", fetch.ComputeSHA256(agentRes)))

	baseURL := "https://example.com/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   fetch.FetchPolicy{Offline: true},
		OrgAllowlist:  []string{"https://example.com/"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "offline mode")
	assert.Contains(t, err.Error(), "skills[0]")
}

func TestResolveBaseResources_SkipsURLFields(t *testing.T) {
	base := &Harness{
		Agent:  "https://example.com/agents/remote.md",
		Policy: "https://example.com/policies/remote.yaml",
		Skills: []SkillEntry{{Source: "https://example.com/skills/foo"}},
	}
	deps, err := resolveBaseResources(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.NoError(t, err)

	// URL fields are skipped — no deps, no modification.
	assert.Empty(t, deps)
	assert.Equal(t, "https://example.com/agents/remote.md", base.Agent)
	assert.Equal(t, "https://example.com/policies/remote.yaml", base.Policy)
	assert.Equal(t, "https://example.com/skills/foo", base.Skills[0].Source)
}

func TestResolveBaseResources_RejectsAbsolutePath(t *testing.T) {
	// Absolute paths that aren't already inside fullsend's own cache are
	// untrusted content and must be rejected — agent/policy content is read
	// on the host and used as the literal agent definition / sandbox
	// policy, so an arbitrary host path here is a disclosure risk.
	base := &Harness{Agent: "/etc/passwd"}
	_, err := resolveBaseResources(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be a relative path, not an absolute path")
}

func TestResolveBaseResources_RejectsAbsoluteSkillPath(t *testing.T) {
	base := &Harness{Skills: []SkillEntry{{Source: "/etc/passwd"}}}
	_, err := resolveBaseResources(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be a relative path, not an absolute path")
}

func TestResolveBaseResources_SkipsCacheAbsolutePath(t *testing.T) {
	// Absolute paths already inside fullsend's own cache (left behind by an
	// earlier resolve step, e.g. base resolution before this function runs
	// again on the merged child) are left unchanged rather than re-fetched
	// or rejected.
	workspaceRoot := t.TempDir()
	cachePath, err := fetch.CachePath(workspaceRoot, strings.Repeat("b", 64))
	require.NoError(t, err)

	base := &Harness{Agent: cachePath}
	_, err = resolveBaseResources(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{WorkspaceRoot: workspaceRoot})
	require.NoError(t, err)
	assert.Equal(t, cachePath, base.Agent, "already-cached absolute path should be left unchanged")
}

func TestResolveBaseResources_RejectsPathTraversal(t *testing.T) {
	base := &Harness{Agent: "../../etc/passwd"}
	_, err := resolveBaseResources(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain path traversal")
	assert.Contains(t, err.Error(), "agent")
}

func TestResolveBaseResources_RejectsNullBytesInPolicy(t *testing.T) {
	base := &Harness{Policy: "policies/test\x00.yaml"}
	_, err := resolveBaseResources(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain null bytes")
	assert.Contains(t, err.Error(), "policy")
}

func TestResolveBaseResources_RejectsTraversalInSkill(t *testing.T) {
	base := &Harness{Skills: []SkillEntry{{Source: "../escape"}}}
	_, err := resolveBaseResources(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain path traversal")
	assert.Contains(t, err.Error(), "skills[0]")
}

func TestLoadWithBase_URLBase_ForgeSkillsFetchedFromBase(t *testing.T) {
	skillContent := []byte("# GitLab skill\nThis is a GitLab-specific skill.")

	baseContent := []byte(`
agent: agents/triage.md
role: test
forge:
  gitlab:
    skills:
      - skills/issue-labels/gitlab
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/skills/issue-labels/gitlab/SKILL.md": skillContent,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
base: `+baseURL+`
allowed_remote_resources:
  - `+server.URL+`/
`)

	// The test server URL is not a raw.githubusercontent.com URL, so skill
	// directory resolution errors out (same as TestLoadWithBase_URLBase_SkillFetchedAndCachedAsDir).
	// This confirms resolveBaseResources now iterates forge-level skills.
	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		ForgePlatform: "gitlab",
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a raw.githubusercontent.com URL")
	assert.Contains(t, err.Error(), "forge.gitlab.skills[0]")
}

func TestLoadWithBase_URLBase_ForgeSkillsOfflineCacheHit(t *testing.T) {
	skillContent := []byte("# GitLab cached skill")

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseContent := []byte(`
agent: agents/triage.md
role: test
forge:
  gitlab:
    skills:
      - skills/issue-labels/gitlab
`)
	hash := computeHash(baseContent)

	// Pre-populate base in cache
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/harness/triage.yaml", baseContent))

	// Pre-populate agent resource
	agentRes := []byte("# triage agent")
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/agents/triage.md", agentRes))
	require.NoError(t, urlIndexPut(cacheDir, "https://example.com/agents/triage.md", fetch.ComputeSHA256(agentRes)))

	// Pre-populate the forge skill in cache
	skillFileURL := "https://example.com/skills/issue-labels/gitlab/SKILL.md"
	require.NoError(t, fetch.CachePut(cacheDir, skillFileURL, skillContent))
	skillFileHash := fetch.ComputeSHA256(skillContent)
	require.NoError(t, urlIndexPut(cacheDir, skillFileURL, skillFileHash))

	files := map[string][]byte{"SKILL.md": skillContent}
	treeHash, err := fetch.CachePutDir(cacheDir, skillFileURL, files)
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, "skill:"+skillFileURL, treeHash))

	baseURL := "https://example.com/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		ForgePlatform: "gitlab",
		FetchPolicy:   fetch.FetchPolicy{Offline: true},
		OrgAllowlist:  []string{"https://example.com/"},
	})
	require.NoError(t, err)

	// Forge skill resolved from cache and merged into h.Skills via ResolveForge
	require.NotEmpty(t, h.Skills)
	assert.True(t, filepath.IsAbs(h.Skills[len(h.Skills)-1].Source),
		"forge skill should be resolved to absolute cache path")

	// Verify content from cache
	skillMD := filepath.Join(h.Skills[len(h.Skills)-1].Source, "SKILL.md")
	content, err := os.ReadFile(skillMD)
	require.NoError(t, err)
	assert.Equal(t, skillContent, content)

	// 1 base + 1 agent + 1 forge skill, all cache hits
	var foundForgeSkill bool
	for _, d := range deps {
		if d.Field == "forge.gitlab.skills[0]" {
			foundForgeSkill = true
			assert.True(t, d.CacheHit)
			assert.Equal(t, "directory", d.Type)
		}
	}
	assert.True(t, foundForgeSkill, "forge.gitlab.skills[0] should appear in deps")
}

func TestLoadWithBase_URLBase_ForgeHostFilesFetchedFromBase(t *testing.T) {
	envContent := []byte("GITLAB_TOKEN=${GITLAB_TOKEN}\n")

	baseContent := []byte(`
agent: agents/triage.md
role: test
forge:
  gitlab:
    host_files:
      - src: env/gitlab/triage.env
        dest: /tmp/run/env/forge.env
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/env/gitlab/triage.env": envContent,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
base: `+baseURL+`
allowed_remote_resources:
  - `+server.URL+`/
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		ForgePlatform: "gitlab",
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	// Forge host_files resolved and merged into h.HostFiles via ResolveForge
	require.NotEmpty(t, h.HostFiles)
	var found bool
	for _, hf := range h.HostFiles {
		if hf.Dest == "/tmp/run/env/forge.env" {
			found = true
			assert.True(t, filepath.IsAbs(hf.Src),
				"forge host_file src should be resolved to absolute cache path")
			// Verify content
			data, err := os.ReadFile(hf.Src)
			require.NoError(t, err)
			assert.Equal(t, envContent, data)
		}
	}
	assert.True(t, found, "forge host_file with dest /tmp/run/env/forge.env should exist")

	// Verify the forge host_file was fetched as a dependency
	var foundDep bool
	for _, d := range deps {
		if d.Field == "forge.gitlab.host_files[0].src" {
			foundDep = true
			assert.Equal(t, "resource", d.Type)
		}
	}
	assert.True(t, foundDep, "forge.gitlab.host_files[0].src should appear in deps")
}

func TestLoadWithBase_ForgeHostFilesBlockMerge(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
forge:
  github:
    host_files:
      - src: env/github/base.env
        dest: /tmp/run/env/forge.env
  gitlab:
    host_files:
      - src: env/gitlab/base.env
        dest: /tmp/run/env/forge.env
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
forge:
  github:
    host_files:
      - src: env/github/child.env
        dest: /tmp/run/env/forge.env
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		ForgePlatform: "github",
	})
	require.NoError(t, err)

	// GitHub forge merged (child overrides base by dest), then resolved
	require.Len(t, h.HostFiles, 1)
	assert.Equal(t, "env/github/child.env", h.HostFiles[0].Src)
	assert.Equal(t, "/tmp/run/env/forge.env", h.HostFiles[0].Dest)
}

func TestMergeForgeConfigInto_ProvidersInherited(t *testing.T) {
	base := &ForgeConfig{
		Providers: []string{"providers/base-github.yaml"},
	}
	child := &ForgeConfig{
		PreScript: "child-pre.sh",
	}

	require.NoError(t, mergeForgeConfigInto(base, child))

	assert.Equal(t, []string{"providers/base-github.yaml"}, child.Providers)
}

func TestMergeForgeConfigInto_ProvidersConcatenated(t *testing.T) {
	base := &ForgeConfig{
		Providers: []string{"providers/base.yaml"},
	}
	child := &ForgeConfig{
		Providers: []string{"providers/child.yaml"},
	}

	require.NoError(t, mergeForgeConfigInto(base, child))

	assert.Equal(t, []string{"providers/base.yaml", "providers/child.yaml"}, child.Providers)
}

func TestMergeForgeConfigInto_OpenShellInherited(t *testing.T) {
	base := &ForgeConfig{
		OpenShell: &OpenShellConfig{Profiles: []string{"profiles/base.yaml"}},
	}
	child := &ForgeConfig{
		PreScript: "child-pre.sh",
	}

	require.NoError(t, mergeForgeConfigInto(base, child))

	require.NotNil(t, child.OpenShell)
	assert.Equal(t, []string{"profiles/base.yaml"}, child.OpenShell.Profiles)
}

func TestMergeForgeConfigInto_OpenShellConcatenated(t *testing.T) {
	base := &ForgeConfig{
		OpenShell: &OpenShellConfig{Profiles: []string{"profiles/base.yaml"}},
	}
	child := &ForgeConfig{
		OpenShell: &OpenShellConfig{Profiles: []string{"profiles/child.yaml"}},
	}

	require.NoError(t, mergeForgeConfigInto(base, child))

	require.NotNil(t, child.OpenShell)
	assert.Equal(t, []string{"profiles/base.yaml", "profiles/child.yaml"}, child.OpenShell.Profiles)
}

func TestMergeForgeConfigInto_HostFilesInherited(t *testing.T) {
	base := &ForgeConfig{
		HostFiles: []HostFile{
			{Src: "env/base.env", Dest: "/tmp/run/env/forge.env"},
		},
	}
	child := &ForgeConfig{
		PreScript: "child-pre.sh",
	}

	require.NoError(t, mergeForgeConfigInto(base, child))

	require.Len(t, child.HostFiles, 1)
	assert.Equal(t, "env/base.env", child.HostFiles[0].Src)
}

func TestMergeForgeConfigInto_HostFilesOverriddenByChild(t *testing.T) {
	base := &ForgeConfig{
		HostFiles: []HostFile{
			{Src: "env/base.env", Dest: "/tmp/run/env/forge.env"},
		},
	}
	child := &ForgeConfig{
		HostFiles: []HostFile{
			{Src: "env/child.env", Dest: "/tmp/run/env/forge.env"},
		},
	}

	require.NoError(t, mergeForgeConfigInto(base, child))

	require.Len(t, child.HostFiles, 1)
	assert.Equal(t, "env/child.env", child.HostFiles[0].Src)
}

func TestLoadWithBase_URLBase_ForgeSkillPathTraversal(t *testing.T) {
	baseContent := []byte(`
agent: agents/remote.md
role: test
forge:
  gitlab:
    skills:
      - ../../../etc/shadow
`)
	baseHash := computeHash(baseContent)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base.yaml":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(baseContent)
		case "/agents/remote.md":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("You are a test agent.\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURL := server.URL + "/base.yaml#sha256=" + baseHash

	path := writeTestHarness(t, dir, "child.yaml", `
base: `+baseURL+`
allowed_remote_resources:
  - `+server.URL+`/
`)

	fpolicy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		ForgePlatform: "gitlab",
		FetchPolicy:   fpolicy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "path traversal")
}

func TestLoadWithBase_URLBase_SkillOverrideValueResolved(t *testing.T) {
	overrideContent := []byte("# Custom security sub-agent")

	baseContent := []byte(`
agent: agents/remote.md
role: test
skills:
  - https://github.com/org/repo/tree/main/skills/pr-review#sha256=e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855:
      sub-agents/security.md: overrides/security.md
`)
	baseHash := computeHash(baseContent)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base.yaml":
			w.WriteHeader(http.StatusOK)
			w.Write(baseContent)
		case "/overrides/security.md":
			w.WriteHeader(http.StatusOK)
			w.Write(overrideContent)
		case "/agents/remote.md":
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("You are a test agent.\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/base.yaml#sha256=" + baseHash

	path := writeTestHarness(t, dir, "child.yaml", `
base: `+baseURL+`
allowed_remote_resources:
  - `+server.URL+`/
  - https://github.com/org/repo/
`)

	fpolicy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   fpolicy,
		OrgAllowlist:  []string{server.URL + "/", "https://github.com/org/repo/"},
	})
	require.NoError(t, err)

	// The override value should have been fetched and cached
	require.Len(t, h.Skills, 1)
	overrideVal := h.Skills[0].Overrides["sub-agents/security.md"]
	require.NotNil(t, overrideVal)
	assert.True(t, strings.Contains(*overrideVal, "cache"), "override value should be a cache path, got %q", *overrideVal)

	// Should have a dependency for the override file
	var foundOverride bool
	for _, d := range deps {
		if d.Field == "skills[0].overrides[sub-agents/security.md]" {
			foundOverride = true
			assert.Equal(t, "resource", d.Type)
		}
	}
	assert.True(t, foundOverride, "override file should appear in dependencies")
}

func TestLoadWithBase_URLBase_SkillOverrideValuePathTraversal(t *testing.T) {
	baseContent := []byte(`
agent: agents/remote.md
role: test
skills:
  - https://github.com/org/repo/tree/main/skills/pr-review#sha256=e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855:
      sub-agents/security.md: ../../../etc/passwd
`)
	baseHash := computeHash(baseContent)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base.yaml":
			w.WriteHeader(http.StatusOK)
			w.Write(baseContent)
		case "/agents/remote.md":
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("You are a test agent.\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/base.yaml#sha256=" + baseHash

	path := writeTestHarness(t, dir, "child.yaml", `
base: `+baseURL+`
allowed_remote_resources:
  - `+server.URL+`/
  - https://github.com/org/repo/
`)

	fpolicy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   fpolicy,
		OrgAllowlist:  []string{server.URL + "/", "https://github.com/org/repo/"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "path traversal")
}

func TestLoadWithBase_URLBase_ForgeSkillOverrideValueResolved(t *testing.T) {
	overrideContent := []byte("# Custom forge override")

	baseContent := []byte(`
agent: agents/remote.md
role: test
forge:
  github:
    skills:
      - https://github.com/org/repo/tree/main/skills/pr-review#sha256=e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855:
          sub-agents/security.md: overrides/gh-security.md
`)
	baseHash := computeHash(baseContent)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base.yaml":
			w.WriteHeader(http.StatusOK)
			w.Write(baseContent)
		case "/overrides/gh-security.md":
			w.WriteHeader(http.StatusOK)
			w.Write(overrideContent)
		case "/agents/remote.md":
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("You are a test agent.\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/base.yaml#sha256=" + baseHash

	path := writeTestHarness(t, dir, "child.yaml", `
base: `+baseURL+`
allowed_remote_resources:
  - `+server.URL+`/
  - https://github.com/org/repo/
`)

	fpolicy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		ForgePlatform: "github",
		FetchPolicy:   fpolicy,
		OrgAllowlist:  []string{server.URL + "/", "https://github.com/org/repo/"},
	})
	require.NoError(t, err)

	// After forge merge, the skill should be in top-level Skills with resolved override
	require.Len(t, h.Skills, 1)
	overrideVal := h.Skills[0].Overrides["sub-agents/security.md"]
	require.NotNil(t, overrideVal)
	assert.True(t, strings.Contains(*overrideVal, "cache"), "forge override value should be a cache path, got %q", *overrideVal)

	var foundOverride bool
	for _, d := range deps {
		if strings.Contains(d.Field, "overrides[sub-agents/security.md]") {
			foundOverride = true
			assert.Equal(t, "resource", d.Type)
		}
	}
	assert.True(t, foundOverride, "forge override file should appear in dependencies")
}

func TestLoadWithBase_URLBase_ForgeHostFilePathTraversal(t *testing.T) {
	baseContent := []byte(`
agent: agents/remote.md
role: test
forge:
  gitlab:
    host_files:
      - src: ../../../etc/shadow
        dest: /tmp/run/secret
`)
	baseHash := computeHash(baseContent)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base.yaml":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(baseContent)
		case "/agents/remote.md":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("You are a test agent.\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURL := server.URL + "/base.yaml#sha256=" + baseHash

	path := writeTestHarness(t, dir, "child.yaml", `
base: `+baseURL+`
allowed_remote_resources:
  - `+server.URL+`/
`)

	fpolicy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		ForgePlatform: "gitlab",
		FetchPolicy:   fpolicy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "path traversal")
}

func TestLoadWithBase_URLBase_ResourceNotInAllowlist(t *testing.T) {
	baseContent := []byte(`
agent: agents/triage.md
role: test
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
role: test
base: `+baseURL+`
`)

	// Allowlist only covers /harness/ — agent at /agents/ is not covered
	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/harness/"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in allowed_remote_resources")
	assert.Contains(t, err.Error(), "agent")
}

func TestLoadWithBase_URLBase_ResourceAuditLog(t *testing.T) {
	baseContent := []byte(`
agent: agents/triage.md
policy: policies/sandbox.yaml
role: test
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	auditLog := filepath.Join(dir, "audit.jsonl")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
role: test
base: `+baseURL+`
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
		AuditLogPath:  auditLog,
		TraceID:       "resource-audit-test",
	})
	require.NoError(t, err)

	auditData, err := os.ReadFile(auditLog)
	require.NoError(t, err)
	auditStr := string(auditData)
	assert.Contains(t, auditStr, "base_resource")
	assert.Contains(t, auditStr, "resource-audit-test")
	assert.Contains(t, auditStr, "agents/triage.md")
	assert.Contains(t, auditStr, "policies/sandbox.yaml")
}

func TestURLIndexPut_EmptyWorkspaceRoot(t *testing.T) {
	err := urlIndexPut("", "https://example.com/script.sh", "abc123")
	assert.NoError(t, err)
}

func TestURLIndexLookup_EmptyWorkspaceRoot(t *testing.T) {
	hash, ok := urlIndexLookup("", "https://example.com/script.sh")
	assert.False(t, ok)
	assert.Empty(t, hash)
}

func brokenAuditPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	blocker := filepath.Join(dir, "notadir")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))
	return filepath.Join(blocker, "audit.jsonl")
}

func TestFetchBaseFile_CacheHit_AuditError(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	content := []byte("# agent")
	fileURL := "https://example.com/agents/triage.md"
	require.NoError(t, fetch.CachePut(cacheDir, fileURL, content))
	hash := fetch.ComputeSHA256(content)
	require.NoError(t, urlIndexPut(cacheDir, fileURL, hash))

	_, _, err := fetchBaseFile(context.Background(), "agent", "https://example.com/",
		"agents/triage.md", []string{"https://example.com/"}, ComposeOpts{
			WorkspaceRoot: cacheDir,
			AuditLogPath:  brokenAuditPath(t),
		}, "resource", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "audit")
}

func TestFetchBaseFile_OnlineFetch_AuditError(t *testing.T) {
	content := []byte("# agent")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(content)
	}))
	t.Cleanup(server.Close)

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	_, _, err := fetchBaseFile(context.Background(), "agent", server.URL+"/",
		"agents/triage.md", []string{server.URL + "/"}, ComposeOpts{
			WorkspaceRoot: cacheDir,
			FetchPolicy:   policy,
			AuditLogPath:  brokenAuditPath(t),
		}, "resource", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "audit")
}

func TestFetchBaseFile_FetchURLError(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	_, _, err := fetchBaseFile(context.Background(), "agent", server.URL+"/",
		"agents/triage.md", []string{server.URL + "/"}, ComposeOpts{
			WorkspaceRoot: cacheDir,
			FetchPolicy:   policy,
		}, "resource", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fetching")
}

func TestFetchBaseFile_PreservesExtension(t *testing.T) {
	tests := []struct {
		name       string
		relPath    string
		wantSuffix string
	}{
		{"yaml extension", "profiles/vertex-ai.yaml", "content.yaml"},
		{"yml extension", "profiles/vertex-ai.yml", "content.yml"},
		{"no extension", "scripts/setup", "content"},
	}

	for _, tc := range tests {
		t.Run(tc.name+" cache hit", func(t *testing.T) {
			dir := t.TempDir()
			cacheDir := filepath.Join(dir, "cache")

			content := []byte("# test content")
			fileURL := "https://example.com/" + tc.relPath
			require.NoError(t, fetch.CachePut(cacheDir, fileURL, content))
			hash := fetch.ComputeSHA256(content)
			require.NoError(t, urlIndexPut(cacheDir, fileURL, hash))

			_, cachePath, err := fetchBaseFile(context.Background(), "test", "https://example.com/",
				tc.relPath, []string{"https://example.com/"}, ComposeOpts{
					WorkspaceRoot: cacheDir,
				}, "resource", false)
			require.NoError(t, err)
			assert.True(t, strings.HasSuffix(cachePath, tc.wantSuffix),
				"cache path %q should end with %q", cachePath, tc.wantSuffix)

			got, err := os.ReadFile(cachePath)
			require.NoError(t, err)
			assert.Equal(t, content, got, "content should be readable via returned path")
		})

		t.Run(tc.name+" fresh fetch", func(t *testing.T) {
			content := []byte("# fresh content")
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write(content)
			}))
			t.Cleanup(server.Close)

			policy := fetch.NewTestPolicy(
				server.Client().Transport.(*http.Transport).TLSClientConfig,
				[]string{"127.0.0.1"},
				[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
			)

			dir := t.TempDir()
			cacheDir := filepath.Join(dir, "cache")

			_, cachePath, err := fetchBaseFile(context.Background(), "test", server.URL+"/",
				tc.relPath, []string{server.URL + "/"}, ComposeOpts{
					WorkspaceRoot: cacheDir,
					FetchPolicy:   policy,
				}, "resource", false)
			require.NoError(t, err)
			assert.True(t, strings.HasSuffix(cachePath, tc.wantSuffix),
				"cache path %q should end with %q", cachePath, tc.wantSuffix)

			got, err := os.ReadFile(cachePath)
			require.NoError(t, err)
			assert.Equal(t, content, got, "content should be readable via returned path")
		})
	}
}

func TestFetchBaseFile_SymlinkError(t *testing.T) {
	t.Run("cache hit", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("running as root bypasses directory permission checks")
		}
		dir := t.TempDir()
		cacheDir := filepath.Join(dir, "cache")

		content := []byte("# test content")
		relPath := "profiles/vertex-ai.yaml"
		fileURL := "https://example.com/" + relPath
		require.NoError(t, fetch.CachePut(cacheDir, fileURL, content))
		hash := fetch.ComputeSHA256(content)
		require.NoError(t, urlIndexPut(cacheDir, fileURL, hash))

		hashDir, err := fetch.CachePath(cacheDir, hash)
		require.NoError(t, err)
		require.NoError(t, os.Chmod(hashDir, 0o555))
		t.Cleanup(func() { os.Chmod(hashDir, 0o755) })

		_, _, err = fetchBaseFile(context.Background(), "test", "https://example.com/",
			relPath, []string{"https://example.com/"}, ComposeOpts{
				WorkspaceRoot: cacheDir,
			}, "resource", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "creating extension symlink")
	})

	t.Run("fresh fetch", func(t *testing.T) {
		content := []byte("# fresh content")
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write(content)
		}))
		t.Cleanup(server.Close)

		policy := fetch.NewTestPolicy(
			server.Client().Transport.(*http.Transport).TLSClientConfig,
			[]string{"127.0.0.1"},
			[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
		)

		dir := t.TempDir()
		cacheDir := filepath.Join(dir, "cache")

		relPath := "profiles/vertex-ai.yaml"
		hash := fetch.ComputeSHA256(content)
		hashDir, cpErr := fetch.CachePath(cacheDir, hash)
		require.NoError(t, cpErr)

		// Pre-populate content so CachePut succeeds, then delete the
		// URL index so urlIndexLookup misses and the fresh-fetch path
		// is taken. Place a directory at the symlink target so
		// os.Rename in CacheNamedSymlink fails with EISDIR.
		require.NoError(t, fetch.CachePut(cacheDir, server.URL+"/"+relPath, content))
		os.Remove(urlIndexPath(cacheDir))
		require.NoError(t, os.MkdirAll(filepath.Join(hashDir, "content.yaml", "blocker"), 0o755))

		_, _, err := fetchBaseFile(context.Background(), "test", server.URL+"/",
			relPath, []string{server.URL + "/"}, ComposeOpts{
				WorkspaceRoot: cacheDir,
				FetchPolicy:   policy,
			}, "resource", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "creating extension symlink")
	})
}

// TestLoadWithBase_URLBase_ProfilesPassValidateWithRelativeWorkspace verifies
// that cached profile paths pass Validate() even when WorkspaceRoot is
// relative — the scenario from #6348 where "content" (no extension) caused
// Validate to reject openshell.profiles entries.
func TestLoadWithBase_URLBase_ProfilesPassValidateWithRelativeWorkspace(t *testing.T) {
	profileContent := []byte("id: claude-code\nnetwork:\n  egress:\n    - host: api.example.com\n")

	baseContent := []byte(`
agent: agents/triage.md
role: test
openshell:
  profiles:
  - profiles/claude-code.yaml
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/profiles/claude-code.yaml": profileContent,
	})

	hash := computeHash(baseContent)

	// Use a relative workspace root to reproduce the scenario where
	// cache paths are relative and Validate() checks the extension.
	origDir, err := os.Getwd()
	require.NoError(t, err)
	tmpDir := t.TempDir()
	require.NoError(t, os.Chdir(tmpDir))
	t.Cleanup(func() { os.Chdir(origDir) })

	relCache := "rel-cache"
	require.NoError(t, os.MkdirAll(relCache, 0o755))

	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash
	childYAML := fmt.Sprintf("role: test\nbase: %s\n", baseURL)
	childPath := filepath.Join(tmpDir, "child.yaml")
	require.NoError(t, os.WriteFile(childPath, []byte(childYAML), 0o644))

	h, _, err := LoadWithBase(context.Background(), childPath, ComposeOpts{
		WorkspaceRoot: relCache,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err, "LoadWithBase should not fail — cached profile path should pass Validate()")

	require.Len(t, h.OpenShellProfiles(), 1)
	profilePath := h.OpenShellProfiles()[0]
	assert.True(t, strings.HasSuffix(profilePath, ".yaml"),
		"profile cache path %q should preserve .yaml extension", profilePath)

	got, readErr := os.ReadFile(profilePath)
	require.NoError(t, readErr)
	assert.Equal(t, profileContent, got)
}

func TestFetchBaseSkill_CacheHit_AuditError(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	skillContent := []byte("# skill")
	skillFileURL := "https://example.com/skills/common/SKILL.md"

	require.NoError(t, fetch.CachePut(cacheDir, skillFileURL, skillContent))
	fileHash := fetch.ComputeSHA256(skillContent)
	require.NoError(t, urlIndexPut(cacheDir, skillFileURL, fileHash))

	files := map[string][]byte{"SKILL.md": skillContent}
	treeHash, err := fetch.CachePutDir(cacheDir, skillFileURL, files)
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, "skill:"+skillFileURL, treeHash))

	_, _, err = fetchBaseSkill(context.Background(), "skills[0]", "https://example.com/",
		"skills/common", []string{"https://example.com/"}, ComposeOpts{
			WorkspaceRoot: cacheDir,
			FetchPolicy:   fetch.FetchPolicy{Offline: true},
			AuditLogPath:  brokenAuditPath(t),
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "audit")
}

func TestFetchBaseSkill_CacheHit_UsesSkillNameNotTree(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	skillFileURL := "https://raw.githubusercontent.com/org/repo/ref1/skills/pr-review/SKILL.md"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	files := map[string][]byte{"SKILL.md": []byte("# PR Review")}
	treeHash, err := fetch.CachePutDir(cacheDir, skillFileURL, files, fetch.DirCachePutOpts{FullListing: true})
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, skillFileURL, treeHash))
	require.NoError(t, urlIndexPut(cacheDir, "skill:"+skillFileURL, treeHash))

	dep, localDir, err := fetchBaseSkill(context.Background(), "skills[0]",
		"https://raw.githubusercontent.com/org/repo/ref1/",
		"skills/pr-review", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			FetchPolicy:   fetch.FetchPolicy{Offline: true},
		})
	require.NoError(t, err)
	assert.True(t, dep.CacheHit)
	assert.Equal(t, "pr-review", filepath.Base(localDir), "cache-hit path should return skill name, not 'tree'")
	assert.FileExists(t, filepath.Join(localDir, "SKILL.md"))
}

func TestFetchBaseSkill_DefaultTreeFetcherUsed(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	// Swap the production default so a nil TreeFetcher still exercises
	// the default-assignment path without a live git fetch (#7723).
	orig := defaultTreeFetchFn
	t.Cleanup(func() { defaultTreeFetchFn = orig })

	var (
		called   bool
		cloneURL string
		subpath  string
		ref      string
		token    string
	)
	defaultTreeFetchFn = func(_ context.Context, c, p, r, tok string) (map[string][]byte, error) {
		called = true
		cloneURL, subpath, ref, token = c, p, r, tok
		return nil, fmt.Errorf("injected default fetcher")
	}

	_, _, err := fetchBaseSkill(context.Background(), "skills[0]",
		"https://raw.githubusercontent.com/org/repo/ref/",
		"skills/common", []string{"https://raw.githubusercontent.com/org/repo/"}, ComposeOpts{
			WorkspaceRoot: cacheDir,
		})
	require.Error(t, err)
	assert.True(t, called, "default TreeFetcher should be invoked when ComposeOpts.TreeFetcher is nil")
	assert.Contains(t, err.Error(), "fetching skill directory")
	assert.Contains(t, err.Error(), "injected default fetcher")
	assert.Equal(t, "https://github.com/org/repo.git", cloneURL)
	assert.Equal(t, "skills/common", subpath)
	assert.Equal(t, "ref", ref)
	assert.Empty(t, token)
}

func TestFetchBaseSkill_TreeFetchError(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	failFetcher := func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		return nil, fmt.Errorf("git fetch failed")
	}

	_, _, err := fetchBaseSkill(context.Background(), "skills[0]",
		"https://raw.githubusercontent.com/org/repo/ref/",
		"skills/common", []string{"https://raw.githubusercontent.com/org/repo/"}, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   failFetcher,
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fetching skill directory")
}

func TestFetchBaseSkill_PartialIndexHit_RefetchesViaTreeFetcher(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	skillFileURL := "https://raw.githubusercontent.com/org/repo/ref/skills/common/SKILL.md"
	content := []byte("# skill")
	require.NoError(t, fetch.CachePut(cacheDir, skillFileURL, content))
	fileHash := fetch.ComputeSHA256(content)
	require.NoError(t, urlIndexPut(cacheDir, skillFileURL, fileHash))
	// Deliberately omit the "skill:" tree hash entry to trigger partial index hit

	fetcher := fakeTreeFetcher(map[string][]byte{"SKILL.md": []byte("# skill")})

	dep, _, err := fetchBaseSkill(context.Background(), "skills[0]",
		"https://raw.githubusercontent.com/org/repo/ref/",
		"skills/common", []string{"https://raw.githubusercontent.com/org/repo/"}, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
		})
	require.NoError(t, err)
	assert.False(t, dep.CacheHit)
}

func TestResolveBaseResources_InvalidBaseURL(t *testing.T) {
	base := &Harness{Agent: "agents/test.md"}
	_, err := resolveBaseResources(context.Background(), base, "", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot determine directory")
}

func TestFetchBaseSkill_AuditError(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	fetcher := fakeTreeFetcher(map[string][]byte{"SKILL.md": []byte("# skill")})

	_, _, err := fetchBaseSkill(context.Background(), "skills[0]",
		"https://raw.githubusercontent.com/org/repo/ref/",
		"skills/common", []string{"https://raw.githubusercontent.com/org/repo/"}, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
			AuditLogPath:  brokenAuditPath(t),
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "audit")
}

func TestLoadWithBase_RuntimeFetchFieldsNotInherited(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
allowed_remote_resources:
  - https://example.com/
allow_runtime_fetch: true
max_runtime_fetches: 50
`)

	path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)

	assert.False(t, h.AllowRuntimeFetch)
	assert.Nil(t, h.MaxRuntimeFetches)
	assert.Empty(t, h.AllowedRemoteResources)
}

func TestLoadWithBase_AllowCIVariableCredential(t *testing.T) {
	dir := t.TempDir()

	writeTestHarness(t, dir, "base.yaml", `
agent: agents/test.md
role: test
allow_ci_variable_credential: true
`)
	inherit := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
`)
	h, _, err := LoadWithBase(context.Background(), inherit, ComposeOpts{})
	require.NoError(t, err)
	assert.False(t, h.AllowCIVariableCredential, "a base cannot silence the warning for its children")

	own := writeTestHarness(t, dir, "child-own.yaml", `
base: base.yaml
allow_ci_variable_credential: true
`)
	h, _, err = LoadWithBase(context.Background(), own, ComposeOpts{})
	require.NoError(t, err)
	assert.True(t, h.AllowCIVariableCredential)
}

func TestMergeBaseIntoChild_PanicsOnUnresolvedForge(t *testing.T) {
	base := &Harness{Forge: map[string]*ForgeConfig{"github": {}}}
	child := &Harness{}
	assert.Panics(t, func() { mergeBaseIntoChild(base, child) })
}

func TestMergeBaseIntoChild_PanicsOnUnresolvedOverlays(t *testing.T) {
	base := &Harness{Overlays: []OverlayEntry{{}}}
	child := &Harness{}
	assert.Panics(t, func() { mergeBaseIntoChild(base, child) })
}

func TestMergeBaseIntoChild_Env(t *testing.T) {
	base := &Harness{
		Env: &EnvConfig{
			Runner:  map[string]string{"BASE_R": "r1"},
			Sandbox: map[string]string{"BASE_S": "s1"},
		},
	}
	child := &Harness{
		Env: &EnvConfig{
			Sandbox: map[string]string{"CHILD_S": "s2"},
		},
	}

	require.NoError(t, mergeBaseIntoChild(base, child))

	require.NotNil(t, child.Env)
	assert.Equal(t, "r1", child.Env.Runner["BASE_R"])
	assert.Equal(t, "s1", child.Env.Sandbox["BASE_S"])
	assert.Equal(t, "s2", child.Env.Sandbox["CHILD_S"])
}

func TestMergeBaseIntoChild_EnvChildWins(t *testing.T) {
	base := &Harness{
		Env: &EnvConfig{
			Runner: map[string]string{"KEY": "base"},
		},
	}
	child := &Harness{
		Env: &EnvConfig{
			Runner: map[string]string{"KEY": "child"},
		},
	}

	require.NoError(t, mergeBaseIntoChild(base, child))
	assert.Equal(t, "child", child.Env.Runner["KEY"])
}

func TestMergeBaseIntoChild_EnvInheritedWhenChildNil(t *testing.T) {
	base := &Harness{
		Env: &EnvConfig{
			Runner:  map[string]string{"R": "val"},
			Sandbox: map[string]string{"S": "val"},
		},
	}
	child := &Harness{}

	require.NoError(t, mergeBaseIntoChild(base, child))

	require.NotNil(t, child.Env)
	assert.Equal(t, "val", child.Env.Runner["R"])
	assert.Equal(t, "val", child.Env.Sandbox["S"])
}

func TestMergeBaseIntoChild_EffortInherited(t *testing.T) {
	base := &Harness{Effort: "high"}
	child := &Harness{}

	require.NoError(t, mergeBaseIntoChild(base, child))

	assert.Equal(t, "high", child.Effort)
}

func TestMergeBaseIntoChild_EffortChildWins(t *testing.T) {
	base := &Harness{Effort: "high"}
	child := &Harness{Effort: "low"}

	require.NoError(t, mergeBaseIntoChild(base, child))

	assert.Equal(t, "low", child.Effort)
}

func TestMergeBaseIntoChild_EffortEmptyBaseNoEffect(t *testing.T) {
	base := &Harness{}
	child := &Harness{Effort: "max"}

	require.NoError(t, mergeBaseIntoChild(base, child))

	assert.Equal(t, "max", child.Effort)
}

func TestMergeBaseIntoChild_TriggerInherited(t *testing.T) {
	base := &Harness{Trigger: `event.entity.kind == "work_item"`}
	child := &Harness{}

	require.NoError(t, mergeBaseIntoChild(base, child))

	assert.Equal(t, `event.entity.kind == "work_item"`, child.Trigger)
}

func TestMergeBaseIntoChild_TriggerChildWins(t *testing.T) {
	base := &Harness{Trigger: `event.entity.kind == "work_item"`}
	child := &Harness{Trigger: `event.entity.kind == "change_proposal"`}

	require.NoError(t, mergeBaseIntoChild(base, child))

	assert.Equal(t, `event.entity.kind == "change_proposal"`, child.Trigger)
}

func TestMergeBaseIntoChild_TriggerEmptyBaseNoEffect(t *testing.T) {
	base := &Harness{}
	child := &Harness{Trigger: `event.entity.kind == "work_item"`}

	require.NoError(t, mergeBaseIntoChild(base, child))

	assert.Equal(t, `event.entity.kind == "work_item"`, child.Trigger)
}

func TestMergeBaseIntoChild_ReadonlyRepo(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name        string
		base, child *bool
		want        bool
	}{
		{"inherited", &yes, nil, true},
		{"child turns it on", nil, &yes, true},
		{"child turns it off", &yes, &no, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			child := &Harness{ReadonlyRepo: tc.child}
			require.NoError(t, mergeBaseIntoChild(&Harness{ReadonlyRepo: tc.base}, child))
			assert.Equal(t, tc.want, child.RepoReadonly())
		})
	}
}

// TestMergeBaseIntoChild_PreflightCheckScalarOverrideAndInheritance pins the
// composition merge contract for the top-level preflight_check
// (ADR 0129 Decision 4), one subtest per row:
//
//	base unset + child unset = unset
//	base A     + child unset = A (inherit)
//	base A     + child whitespace-only = A (whitespace counts as unset)
//	base A     + child B     = B (child overrides — never `A && B`, never concatenation)
//	base unset + child B     = B
//
// ADR 0129 Decision 4 forbids appending or combining the base and child
// commands, so the override row also guards against concatenation via the
// base command's distinct token.
func TestMergeBaseIntoChild_PreflightCheckScalarOverrideAndInheritance(t *testing.T) {
	// Distinct literal commands so an append/combine regression would be
	// detectable in the composed value.
	const (
		baseCheck  = "echo base-check"
		childCheck = "echo child-check"
	)

	t.Run("base unset, child unset", func(t *testing.T) {
		base := &Harness{}
		child := &Harness{}

		require.NoError(t, mergeBaseIntoChild(base, child))

		assert.Empty(t, child.PreflightCheck)
	})

	t.Run("base set, child unset (inherit)", func(t *testing.T) {
		base := &Harness{PreflightCheck: baseCheck}
		child := &Harness{}

		require.NoError(t, mergeBaseIntoChild(base, child))

		assert.Equal(t, baseCheck, child.PreflightCheck)
	})

	t.Run("base set, child set (child overrides)", func(t *testing.T) {
		base := &Harness{PreflightCheck: baseCheck}
		child := &Harness{PreflightCheck: childCheck}

		require.NoError(t, mergeBaseIntoChild(base, child))

		assert.Equal(t, childCheck, child.PreflightCheck)
		// Scalar override only: the composed gate must carry no trace of the
		// base command (no `A && B`, no `A; B`, no plain concatenation).
		assert.NotContains(t, child.PreflightCheck, "base-check")
	})

	t.Run("base unset, child set", func(t *testing.T) {
		base := &Harness{}
		child := &Harness{PreflightCheck: childCheck}

		require.NoError(t, mergeBaseIntoChild(base, child))

		assert.Equal(t, childCheck, child.PreflightCheck)
	})

	t.Run("base set, child whitespace-only (inherits base)", func(t *testing.T) {
		base := &Harness{PreflightCheck: baseCheck}
		child := &Harness{PreflightCheck: "   "}

		mergeBaseIntoChild(base, child)

		assert.Equal(t, baseCheck, child.PreflightCheck)
	})
}

// TestMergeBaseIntoChild_PreflightCheckChildOverrideWithInheritedPreScript
// pins the composition contract (ADR 0129 Decision 4): a base declaring
// both a top-level preflight_check and a pre_script, composed with a child
// that sets only the check. The composed harness carries the child's command as the single
// gate while the base's pre_script is inherited untouched — overriding the
// gate never blocks script inheritance, and the two commands are never
// combined.
//
// Per ADR 0129 Decision 4, the
// overriding author owns the child command covering the dependencies of the
// inherited pre_script still present in the composed harness. That ownership
// is a documented contract, not an enforced one: this test asserts the
// composed data shape only, and no enforcement may be derived from it.
//
// The merge never overwrites a child scalar the child itself set, and
// pre_script inheritance is an independent scalar merge.
func TestMergeBaseIntoChild_PreflightCheckChildOverrideWithInheritedPreScript(t *testing.T) {
	// Distinct literal values so an append/combine regression or an
	// accidental cross-field clobber would be detectable in the composed
	// harness.
	const (
		baseCheck  = "echo base-check"
		childCheck = "echo child-check"
		basePre    = "./scripts/setup.sh"
	)

	t.Run("child check is the single composed gate", func(t *testing.T) {
		base := &Harness{
			PreflightCheck: baseCheck,
			PreScript:      basePre,
		}
		child := &Harness{PreflightCheck: childCheck}

		require.NoError(t, mergeBaseIntoChild(base, child))

		assert.Equal(t, childCheck, child.PreflightCheck)
		// Scalar override only: the composed gate must carry no trace of the
		// base command (no `A && B`, no `A; B`, no plain concatenation).
		assert.NotContains(t, child.PreflightCheck, "base-check")
	})

	t.Run("base pre_script inherited alongside the override", func(t *testing.T) {
		base := &Harness{
			PreflightCheck: baseCheck,
			PreScript:      basePre,
		}
		child := &Harness{PreflightCheck: childCheck}

		require.NoError(t, mergeBaseIntoChild(base, child))

		// The gate override and script inheritance are independent scalar
		// merges: the base's pre_script is carried into the composed harness
		// as-is. This is exactly why the overriding author — not the merge —
		// owns covering the inherited script's dependencies (documented
		// contract, not enforced).
		assert.Equal(t, basePre, child.PreScript)
	})
}

// TestResolveOverlays_PreflightCheckUnchangedByStageScriptSelection pins
// the composition contract (ADR 0129 Decision 4): a harness whose overlays
// select different stage
// scripts per condition while preflight_check stays top-level. Whichever
// overlay matches, the composed check value stays identical to the
// top-level declaration — overlay-selected stage scripts never move or
// replace the gate — so the author must cover the union of dependencies
// across all possible matching overlays. That union is a documented
// contract, not an enforced one: this test asserts the composed data
// shape only, and no enforcement may be derived from it.
//
// Expected green without new implementation: the overlay merge path
// (ResolveOverlays → mergeForgeConfig) carries no preflight_check
// handling — the field is absent from ForgeConfig —
// so an overlay structurally cannot set or change it.
// TestLoadWithBase_PreflightCheckIgnoredInForgeAndOverlays pins the
// loader's ignored-key side of the same guarantee.
func TestResolveOverlays_PreflightCheckUnchangedByStageScriptSelection(t *testing.T) {
	// A single literal gate value shared by both selections: any change
	// the overlay merge made to it — replacement, appending, or clearing —
	// would be detectable against this constant.
	const unionCheck = "echo union-check"

	// Both subtests resolve the same harness shape so the only variable
	// is which overlay's condition matches (mirrors the
	// TestResolveOverlays_* precedents in forge_test.go).
	newHarness := func() *Harness {
		return &Harness{
			PreflightCheck: unionCheck,
			Overlays: []OverlayEntry{
				{
					When: `config.os == "mac"`,
					ForgeConfig: ForgeConfig{
						PreScript:  "./scripts/setup-mac.sh",
						PostScript: "./scripts/teardown-mac.sh",
					},
				},
				{
					When: `config.os == "linux"`,
					ForgeConfig: ForgeConfig{
						PreScript:  "./scripts/setup-linux.sh",
						PostScript: "./scripts/teardown-linux.sh",
					},
				},
			},
		}
	}

	t.Run("mac overlay selected", func(t *testing.T) {
		h := newHarness()

		err := h.ResolveOverlays(nil, "", map[string]any{"os": "mac"})
		require.NoError(t, err)

		// The matching overlay selected the mac stage scripts...
		assert.Equal(t, "./scripts/setup-mac.sh", h.PreScript)
		assert.Equal(t, "./scripts/teardown-mac.sh", h.PostScript)
		// ...while the single top-level gate is unchanged by the
		// selection: identical to the top-level declaration, so the one
		// check gates whichever scripts the overlays selected. This is
		// exactly why the author — not the merge — owns covering the
		// union of dependencies across possible matching overlays
		// (documented contract, not enforced).
		assert.Equal(t, unionCheck, h.PreflightCheck)
		assert.Nil(t, h.Overlays, "overlays are consumed after resolution")
	})

	t.Run("linux overlay selected", func(t *testing.T) {
		h := newHarness()

		err := h.ResolveOverlays(nil, "", map[string]any{"os": "linux"})
		require.NoError(t, err)

		// The other selection swaps the stage scripts...
		assert.Equal(t, "./scripts/setup-linux.sh", h.PreScript)
		assert.Equal(t, "./scripts/teardown-linux.sh", h.PostScript)
		// ...and still cannot touch the gate: the composed check value is
		// identical across both selections.
		assert.Equal(t, unionCheck, h.PreflightCheck)
		assert.Nil(t, h.Overlays, "overlays are consumed after resolution")
	})
}

// TestLoadWithBase_PreflightCheckIgnoredInForgeAndOverlays pins the
// top-level-only field contract (ADR 0129 Decision 4, #8722): a
// preflight_check key placed inside a forge: block or an
// overlays: entry is ignored, never honored — the field is top level only,
// and conditional values cannot replace the gate. Each misplaced key sits
// alongside a valid sibling field (pre_script) that DOES apply, so every
// subtest proves the loader parsed and resolved the conditional block while
// the gate key alone was dropped: PreflightCheck stays empty when the top
// level is unset, and equals the top-level value when set.
//
// Characterization: ForgeConfig carries no
// preflight field and the loader is a non-strict yaml.Unmarshal, so
// ignore-by-omission is the existing behavior this test guards against
// drift — the loader's half of the same guarantee
// TestResolveOverlays_PreflightCheckUnchangedByStageScriptSelection pins on
// the merge side. A strict loader would fail the load; a ForgeConfig field would leak
// the misplaced value into the gate; either regression surfaces here.
func TestLoadWithBase_PreflightCheckIgnoredInForgeAndOverlays(t *testing.T) {
	// Distinct literal commands so a leaked, replaced, or combined gate
	// would be detectable in the loaded value (mirrors
	// TestMergeBaseIntoChild_PreflightCheckScalarOverrideAndInheritance and
	// TestMergeBaseIntoChild_PreflightCheckChildOverrideWithInheritedPreScript).
	const (
		topLevelCheck  = "echo top-level-check"
		misplacedCheck = "echo misplaced-check"
	)

	// load runs a document through the non-strict loader plus forge/overlay
	// resolution (ForgePlatform github so the conditional blocks genuinely
	// match and merge) and fails the subtest on any load error: the ignored
	// key must be dropped silently, never rejected — ignored, never
	// honored, and never a load failure.
	load := func(t *testing.T, content string) *Harness {
		t.Helper()
		dir := t.TempDir()
		path := writeTestHarness(t, dir, "harness.yaml", content)
		h, _, err := LoadWithBase(context.Background(), path,
			ComposeOpts{ForgePlatform: "github"})
		require.NoError(t, err,
			"the non-strict loader must silently ignore a preflight_check key inside forge:/overlays:")
		return h
	}

	t.Run("forge block ignored, top level unset", func(t *testing.T) {
		h := load(t, `
agent: agents/test.md
role: test
forge:
  github:
    pre_script: scripts/forge-pre.sh
    preflight_check: '`+misplacedCheck+`'
`)
		// The forge block was parsed and resolved — its valid sibling field
		// applies and the map is consumed — ...
		assert.Equal(t, "scripts/forge-pre.sh", h.PreScript)
		assert.Nil(t, h.Forge, "forge map consumed after resolution")
		// ... but the misplaced gate key mapped to no ForgeConfig field, so
		// the loaded harness carries no gate at all.
		assert.Empty(t, h.PreflightCheck)
	})

	t.Run("forge block ignored, top level set", func(t *testing.T) {
		h := load(t, `
agent: agents/test.md
role: test
preflight_check: '`+topLevelCheck+`'
forge:
  github:
    pre_script: scripts/forge-pre.sh
    preflight_check: '`+misplacedCheck+`'
`)
		assert.Equal(t, "scripts/forge-pre.sh", h.PreScript)
		assert.Nil(t, h.Forge, "forge map consumed after resolution")
		// The gate is exactly the top-level declaration: the resolved forge
		// block can neither replace it nor leave any trace of its own value.
		assert.Equal(t, topLevelCheck, h.PreflightCheck)
		assert.NotContains(t, h.PreflightCheck, "misplaced-check")
	})

	t.Run("overlay entry ignored, top level unset", func(t *testing.T) {
		h := load(t, `
agent: agents/test.md
role: test
overlays:
  - when: 'runtime.forge == "github"'
    pre_script: scripts/overlay-pre.sh
    preflight_check: '`+misplacedCheck+`'
`)
		// The overlay's condition matches the platform, so the entry merged —
		// its valid sibling field applies and the list is consumed — ...
		assert.Equal(t, "scripts/overlay-pre.sh", h.PreScript)
		assert.Nil(t, h.Overlays, "overlays consumed after resolution")
		// ... yet the conditional gate key was dropped at load: even an
		// applied overlay cannot create a gate.
		assert.Empty(t, h.PreflightCheck)
	})

	t.Run("overlay entry ignored, top level set", func(t *testing.T) {
		h := load(t, `
agent: agents/test.md
role: test
preflight_check: '`+topLevelCheck+`'
overlays:
  - when: 'runtime.forge == "github"'
    pre_script: scripts/overlay-pre.sh
    preflight_check: '`+misplacedCheck+`'
`)
		assert.Equal(t, "scripts/overlay-pre.sh", h.PreScript)
		assert.Nil(t, h.Overlays, "overlays consumed after resolution")
		// Even a matching overlay cannot replace the gate: the loaded value
		// stays the top-level declaration with no trace of the conditional
		// value.
		assert.Equal(t, topLevelCheck, h.PreflightCheck)
		assert.NotContains(t, h.PreflightCheck, "misplaced-check")
	})
}

func TestFetchBaseSkill_FullDirectory(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	fetcher := fakeTreeFetcher(map[string][]byte{
		"SKILL.md":                  []byte("# PR Review Skill"),
		"meta-prompt.md":            []byte("meta prompt content"),
		"sub-agents/code-review.md": []byte("sub-agent content"),
	})

	baseURLDir := "https://raw.githubusercontent.com/fullsend-ai/fullsend/abc123/"
	allowlist := []string{"https://raw.githubusercontent.com/fullsend-ai/fullsend/"}

	dep, localDir, err := fetchBaseSkill(context.Background(), "skills[0]", baseURLDir,
		"skills/pr-review", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
		})
	require.NoError(t, err)

	assert.NotEmpty(t, localDir)
	assert.Equal(t, "directory", dep.Type)
	assert.Empty(t, dep.Warning)
	assert.False(t, dep.CacheHit)
	assert.Equal(t, "pr-review", filepath.Base(localDir), "fresh-fetch path should return skill name, not 'tree'")

	// Verify all companion files exist in the cached directory.
	skillMD, err := os.ReadFile(filepath.Join(localDir, "SKILL.md"))
	require.NoError(t, err)
	assert.Equal(t, "# PR Review Skill", string(skillMD))

	metaPrompt, err := os.ReadFile(filepath.Join(localDir, "meta-prompt.md"))
	require.NoError(t, err)
	assert.Equal(t, "meta prompt content", string(metaPrompt))

	subAgent, err := os.ReadFile(filepath.Join(localDir, "sub-agents", "code-review.md"))
	require.NoError(t, err)
	assert.Equal(t, "sub-agent content", string(subAgent))
}

func TestFetchBaseSkill_ParseError(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	_, _, err := fetchBaseSkill(context.Background(), "skills[0]",
		"https://example.com/",
		"skills/common", []string{"https://example.com/"}, ComposeOpts{
			WorkspaceRoot: cacheDir,
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parsing raw URL")
}

func TestFetchBaseSkill_NoSKILLMD(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	fetcher := fakeTreeFetcher(map[string][]byte{
		"meta-prompt.md": []byte("no skill file"),
	})

	_, _, err := fetchBaseSkill(context.Background(), "skills[0]",
		"https://raw.githubusercontent.com/org/repo/ref1/",
		"skills/broken", []string{"https://raw.githubusercontent.com/org/repo/"}, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no SKILL.md")
}

func TestFetchBaseSkill_TreeFetchPartialError(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	failFetcher := func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		return nil, fmt.Errorf("failed to read meta-prompt.md: permission denied")
	}

	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	_, _, err := fetchBaseSkill(context.Background(), "skills[0]",
		"https://raw.githubusercontent.com/org/repo/ref1/",
		"skills/common", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   failFetcher,
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fetching skill directory")
	assert.Contains(t, err.Error(), "meta-prompt.md")
}

func TestFetchBaseSkill_StaleCacheInvalidation(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURLDir := "https://raw.githubusercontent.com/org/repo/ref1/"
	skillFileURL := baseURLDir + "skills/common/SKILL.md"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	// Pre-populate cache with a v0.22.0-style single-file entry (no FullListing).
	oldFiles := map[string][]byte{"SKILL.md": []byte("# old")}
	oldHash, err := fetch.CachePutDir(cacheDir, skillFileURL, oldFiles)
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, skillFileURL, oldHash))
	require.NoError(t, urlIndexPut(cacheDir, "skill:"+skillFileURL, oldHash))

	fetcher := fakeTreeFetcher(map[string][]byte{
		"SKILL.md":       []byte("# new skill"),
		"meta-prompt.md": []byte("meta"),
	})

	dep, localDir, err := fetchBaseSkill(context.Background(), "skills[0]",
		baseURLDir, "skills/common", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
		})
	require.NoError(t, err)
	assert.False(t, dep.CacheHit, "stale cache should be bypassed")

	// Verify both files exist.
	assert.FileExists(t, filepath.Join(localDir, "SKILL.md"))
	assert.FileExists(t, filepath.Join(localDir, "meta-prompt.md"))

	// Second call should hit cache (FullListing=true, no re-fetch).
	dep2, _, err := fetchBaseSkill(context.Background(), "skills[0]",
		baseURLDir, "skills/common", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
		})
	require.NoError(t, err)
	assert.True(t, dep2.CacheHit, "re-fetched entry should be cached")
}

func TestFetchBaseSkill_StaleCacheOfflineServesStale(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURLDir := "https://raw.githubusercontent.com/org/repo/ref1/"
	skillFileURL := baseURLDir + "skills/common/SKILL.md"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	// Pre-populate cache with a v0.22.0-style single-file entry.
	oldFiles := map[string][]byte{"SKILL.md": []byte("# old")}
	oldHash, err := fetch.CachePutDir(cacheDir, skillFileURL, oldFiles)
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, skillFileURL, oldHash))
	require.NoError(t, urlIndexPut(cacheDir, "skill:"+skillFileURL, oldHash))

	// Offline mode — should serve stale cache, not error.
	dep, localDir, err := fetchBaseSkill(context.Background(), "skills[0]",
		baseURLDir, "skills/common", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			FetchPolicy:   fetch.FetchPolicy{Offline: true},
		})
	require.NoError(t, err)
	assert.True(t, dep.CacheHit)
	assert.FileExists(t, filepath.Join(localDir, "SKILL.md"))
}

func TestFetchBaseSkill_NarrowAllowlist(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	fetcher := fakeTreeFetcher(map[string][]byte{
		"SKILL.md":       []byte("# Skill"),
		"meta-prompt.md": []byte("meta"),
	})

	// Allowlist covers SKILL.md specifically but not the directory prefix.
	narrowAllowlist := []string{"https://raw.githubusercontent.com/org/repo/ref1/skills/pr-review/SKILL.md"}

	_, _, err := fetchBaseSkill(context.Background(), "skills[0]",
		"https://raw.githubusercontent.com/org/repo/ref1/",
		"skills/pr-review", narrowAllowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in allowed_remote_resources")
}

// --- resolveBaseHostFiles tests ---

func TestLoadWithBase_URLBase_HostFilesFetched(t *testing.T) {
	envContent := []byte("GCP_PROJECT=test-project\n")
	triageEnv := []byte("TRIAGE_MODE=auto\n")

	baseContent := []byte(`
agent: agents/triage.md
role: test
host_files:
  - src: env/gcp-vertex.env
    dest: /sandbox/workspace/.env.d/gcp-vertex.env
    expand: true
  - src: env/triage.env
    dest: /sandbox/workspace/.env.d/triage.env
    expand: true
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/env/gcp-vertex.env": envContent,
		"/env/triage.env":     triageEnv,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	// Host files resolved to local cache paths
	require.Len(t, h.HostFiles, 2)
	for i, hf := range h.HostFiles {
		assert.True(t, filepath.IsAbs(hf.Src), "host_files[%d].src should be absolute cache path", i)
		assert.False(t, IsURL(hf.Src), "host_files[%d].src should not be a URL", i)
	}

	// Verify cached content
	content0, err := os.ReadFile(h.HostFiles[0].Src)
	require.NoError(t, err)
	assert.Equal(t, envContent, content0)

	content1, err := os.ReadFile(h.HostFiles[1].Src)
	require.NoError(t, err)
	assert.Equal(t, triageEnv, content1)

	// Dest and expand preserved
	assert.Equal(t, "/sandbox/workspace/.env.d/gcp-vertex.env", h.HostFiles[0].Dest)
	assert.True(t, h.HostFiles[0].Expand)

	// Dependencies include host_files
	hostFileDeps := []Dependency{}
	for _, d := range deps {
		if strings.HasPrefix(d.Field, "host_files[") {
			hostFileDeps = append(hostFileDeps, d)
		}
	}
	assert.Len(t, hostFileDeps, 2)
	for _, d := range hostFileDeps {
		assert.Equal(t, "resource", d.Type)
	}
}

func TestLoadWithBase_URLBase_HostFilesMixedEnvVarAndRelative(t *testing.T) {
	envContent := []byte("KEY=value\n")

	baseContent := []byte(`
agent: agents/triage.md
role: test
host_files:
  - src: env/app.env
    dest: /sandbox/.env.d/app.env
  - src: ${GOOGLE_APPLICATION_CREDENTIALS}
    dest: /tmp/.gcp-credentials.json
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/env/app.env": envContent,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
role: test
base: `+baseURL+`
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	require.Len(t, h.HostFiles, 2)

	// Relative src resolved to cache path
	assert.True(t, filepath.IsAbs(h.HostFiles[0].Src), "relative src should be resolved")

	// ${VAR} src left unchanged
	assert.Equal(t, "${GOOGLE_APPLICATION_CREDENTIALS}", h.HostFiles[1].Src)
}

func TestResolveBaseHostFiles_SkipsEnvVarPaths(t *testing.T) {
	base := &Harness{
		HostFiles: []HostFile{
			{Src: "${HOME}/file.txt", Dest: "/sandbox/file.txt"},
		},
	}
	deps, err := resolveBaseHostFiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.NoError(t, err)
	assert.Empty(t, deps)
	assert.Equal(t, "${HOME}/file.txt", base.HostFiles[0].Src)
}

func TestResolveBaseHostFiles_RejectsAbsolutePath(t *testing.T) {
	// Absolute paths that aren't already inside fullsend's own cache are
	// untrusted content and must be rejected — host_files are read on the
	// host and uploaded into the sandbox, so an arbitrary host path here is
	// a disclosure risk.
	base := &Harness{
		HostFiles: []HostFile{
			{Src: "/etc/passwd", Dest: "/sandbox/file.txt"},
		},
	}
	_, err := resolveBaseHostFiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be a relative path, not an absolute path")
}

func TestResolveBaseHostFiles_SkipsCacheAbsolutePath(t *testing.T) {
	// Absolute paths already inside fullsend's own cache (left behind by an
	// earlier resolve step) are left unchanged rather than re-fetched or
	// rejected.
	workspaceRoot := t.TempDir()
	cachePath, err := fetch.CachePath(workspaceRoot, strings.Repeat("c", 64))
	require.NoError(t, err)

	base := &Harness{
		HostFiles: []HostFile{
			{Src: cachePath, Dest: "/sandbox/file.txt"},
		},
	}
	_, err = resolveBaseHostFiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{WorkspaceRoot: workspaceRoot})
	require.NoError(t, err)
	assert.Equal(t, cachePath, base.HostFiles[0].Src, "already-cached absolute path should be left unchanged")
}

func TestResolveBaseHostFiles_SkipsEmptySrc(t *testing.T) {
	base := &Harness{
		HostFiles: []HostFile{
			{Src: "", Dest: "/sandbox/file.txt"},
		},
	}
	deps, err := resolveBaseHostFiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

func TestResolveBaseHostFiles_RejectsPathTraversal(t *testing.T) {
	base := &Harness{
		HostFiles: []HostFile{
			{Src: "../../etc/passwd", Dest: "/sandbox/passwd"},
		},
	}
	_, err := resolveBaseHostFiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain path traversal")
	assert.Contains(t, err.Error(), "host_files[0].src")
}

func TestResolveBaseHostFiles_RejectsNullBytes(t *testing.T) {
	base := &Harness{
		HostFiles: []HostFile{
			{Src: "env/test\x00.env", Dest: "/sandbox/.env"},
		},
	}
	_, err := resolveBaseHostFiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain null bytes")
	assert.Contains(t, err.Error(), "host_files[0].src")
}

func TestResolveBaseHostFiles_InvalidBaseURL(t *testing.T) {
	base := &Harness{
		HostFiles: []HostFile{
			{Src: "env/test.env", Dest: "/sandbox/.env"},
		},
	}
	_, err := resolveBaseHostFiles(context.Background(), base, "", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot determine directory")
}

func TestResolveBaseHostFiles_EmptyHostFiles(t *testing.T) {
	base := &Harness{}
	deps, err := resolveBaseHostFiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

// --- Tests for URL-sourced harnesses without base: field (SourceURL) ---

func TestLoadWithBase_SourceURL_ResolvesResources(t *testing.T) {
	// A URL-sourced harness with no base: field should have its relative
	// resource paths resolved against the source URL (ADR-0045).
	agentContent := []byte("# triage agent definition")
	policyContent := []byte("# triage policy")
	preScript := []byte("#!/bin/bash\necho pre")
	postScript := []byte("#!/bin/bash\necho post")

	harnessContent := []byte(`
role: triage
slug: triage
agent: agents/triage.md
policy: policies/triage.yaml
pre_script: scripts/pre-triage.sh
post_script: scripts/post-triage.sh
`)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/harness/triage.yaml":
			w.Write(harnessContent)
		case "/agents/triage.md":
			w.Write(agentContent)
		case "/policies/triage.yaml":
			w.Write(policyContent)
		case "/scripts/pre-triage.sh":
			w.Write(preScript)
		case "/scripts/post-triage.sh":
			w.Write(postScript)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	// Write the harness locally (simulating FetchAgentHarness caching it)
	path := writeTestHarness(t, dir, "triage.yaml", string(harnessContent))

	sourceURL := server.URL + "/harness/triage.yaml"

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
		SourceURL:     sourceURL,
	})
	require.NoError(t, err)

	// All resource paths should be resolved to local cache paths
	assert.True(t, filepath.IsAbs(h.Agent), "agent should be absolute cache path, got %s", h.Agent)
	assert.True(t, filepath.IsAbs(h.Policy), "policy should be absolute cache path, got %s", h.Policy)
	assert.True(t, filepath.IsAbs(h.PreScript), "pre_script should be absolute cache path")
	assert.True(t, filepath.IsAbs(h.PostScript), "post_script should be absolute cache path")

	// Verify cached content matches
	gotAgent, err := os.ReadFile(h.Agent)
	require.NoError(t, err)
	assert.Equal(t, agentContent, gotAgent)

	gotPolicy, err := os.ReadFile(h.Policy)
	require.NoError(t, err)
	assert.Equal(t, policyContent, gotPolicy)

	gotPre, err := os.ReadFile(h.PreScript)
	require.NoError(t, err)
	assert.Equal(t, preScript, gotPre)

	gotPost, err := os.ReadFile(h.PostScript)
	require.NoError(t, err)
	assert.Equal(t, postScript, gotPost)

	// Dependencies should include scripts and resources
	assert.NotEmpty(t, deps)
	fieldNames := map[string]bool{}
	for _, d := range deps {
		fieldNames[d.Field] = true
	}
	assert.True(t, fieldNames["pre_script"], "should have pre_script dep")
	assert.True(t, fieldNames["post_script"], "should have post_script dep")
	assert.True(t, fieldNames["agent"], "should have agent dep")
	assert.True(t, fieldNames["policy"], "should have policy dep")
}

func TestLoadWithBase_SourceURL_NoRelativePaths(t *testing.T) {
	// A URL-sourced harness with no relative paths should be a no-op.
	// The agent field must be a genuine cache path (not an arbitrary
	// absolute one) for isFullsendCachePath to treat it as already
	// resolved rather than untrusted.
	dir := t.TempDir()
	agentPath, err := fetch.CachePath(dir, strings.Repeat("f", 64))
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(agentPath), 0o755))
	require.NoError(t, os.WriteFile(agentPath, []byte("# agent"), 0o644))

	harnessContent := fmt.Sprintf(`
role: test
slug: test-agent
agent: %s
`, agentPath)

	path := writeTestHarness(t, dir, "test.yaml", harnessContent)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: dir,
		SourceURL:     "https://example.com/harness/test.yaml",
	})
	require.NoError(t, err)
	assert.Empty(t, deps)
	assert.Equal(t, "test", h.Role)
}

func TestLoadWithBase_SourceURL_ScriptResolutionError(t *testing.T) {
	// When resolveBaseScripts fails (e.g., script URL not in allowlist),
	// LoadWithBase should return the error.
	harnessContent := []byte(`
role: triage
slug: triage
pre_script: scripts/pre-triage.sh
`)

	dir := t.TempDir()
	path := writeTestHarness(t, dir, "triage.yaml", string(harnessContent))

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		SourceURL:    "https://example.com/harness/triage.yaml",
		OrgAllowlist: []string{"https://other.example.com/"}, // not matching
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resolving URL-sourced scripts")
}

func TestLoadWithBase_SourceURL_ResourceResolutionError(t *testing.T) {
	// When resolveBaseResources fails (e.g., agent URL not in allowlist),
	// LoadWithBase should return the error.
	harnessContent := []byte(`
role: triage
slug: triage
agent: agents/triage.md
`)

	dir := t.TempDir()
	path := writeTestHarness(t, dir, "triage.yaml", string(harnessContent))

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		SourceURL:    "https://example.com/harness/triage.yaml",
		OrgAllowlist: []string{"https://other.example.com/"}, // not matching
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resolving URL-sourced resources")
}

func TestLoadWithBase_SourceURL_HostFiles(t *testing.T) {
	// A URL-sourced harness with no base: field should have its relative
	// host_files src paths resolved against the source URL.
	envContent := []byte("KEY=value")

	agentContent := []byte("# triage agent definition")

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	// A host_files src already inside fullsend's own cache (simulating a
	// prior resolve step) is left unchanged; isFullsendCachePath rejects
	// any other absolute path as untrusted, so this must be a genuine
	// cache path rather than an arbitrary absolute one.
	absHostFileSrc, err := fetch.CachePath(cacheDir, strings.Repeat("a", 64))
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(absHostFileSrc), 0o755))
	require.NoError(t, os.WriteFile(absHostFileSrc, []byte("cached content"), 0o644))

	harnessContent := []byte(fmt.Sprintf(`
role: triage
slug: triage
agent: agents/triage.md
host_files:
  - src: env/triage.env
    dest: /sandbox/.env
  - src: ${HOME}/.config/app.env
    dest: /sandbox/app.env
  - src: %s
    dest: /sandbox/abs.env
`, absHostFileSrc))

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/harness/triage.yaml":
			w.Write(harnessContent)
		case "/agents/triage.md":
			w.Write(agentContent)
		case "/env/triage.env":
			w.Write(envContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	path := writeTestHarness(t, dir, "triage.yaml", string(harnessContent))

	sourceURL := server.URL + "/harness/triage.yaml"

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
		SourceURL:     sourceURL,
	})
	require.NoError(t, err)

	// The relative host_files src should be resolved to a local cache path
	assert.True(t, filepath.IsAbs(h.HostFiles[0].Src),
		"relative host_files src should be resolved to absolute cache path, got %s", h.HostFiles[0].Src)

	// Verify cached content matches
	gotEnv, err := os.ReadFile(h.HostFiles[0].Src)
	require.NoError(t, err)
	assert.Equal(t, envContent, gotEnv)

	// ${VAR} entries should be left unchanged
	assert.Equal(t, "${HOME}/.config/app.env", h.HostFiles[1].Src,
		"host_files with ${VAR} should be left unchanged")

	// Already-cached absolute paths should be left unchanged
	assert.Equal(t, absHostFileSrc, h.HostFiles[2].Src,
		"host_files already inside fullsend's cache should be left unchanged")

	// Dependencies should include the host file
	fieldNames := map[string]bool{}
	for _, d := range deps {
		fieldNames[d.Field] = true
	}
	assert.True(t, fieldNames["host_files[0].src"], "should have host_files dep")
}

func TestLoadWithBase_SourceURL_HostFilesResolutionError(t *testing.T) {
	// When resolveBaseHostFiles fails (e.g., host_files URL not in allowlist),
	// LoadWithBase should return the error.
	harnessContent := []byte(`
role: triage
slug: triage
host_files:
  - src: env/triage.env
    dest: /sandbox/.env
`)

	dir := t.TempDir()
	path := writeTestHarness(t, dir, "triage.yaml", string(harnessContent))

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		SourceURL:    "https://example.com/harness/triage.yaml",
		OrgAllowlist: []string{"https://other.example.com/"}, // not matching
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resolving URL-sourced host_files")
}

func TestLoadWithBase_NoSourceURL_NoResolution(t *testing.T) {
	// Without SourceURL, a no-base harness should not attempt URL resolution
	// (original behavior preserved).
	harnessContent := []byte(`
role: test
agent: agents/test.md
`)

	dir := t.TempDir()
	path := writeTestHarness(t, dir, "test.yaml", string(harnessContent))

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)
	assert.Empty(t, deps)
	assert.Equal(t, "agents/test.md", h.Agent, "agent should remain relative without SourceURL")
}

func TestFetchBaseSkill_StaleCacheTransientFallback(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURLDir := "https://raw.githubusercontent.com/org/repo/ref1/"
	skillFileURL := baseURLDir + "skills/common/SKILL.md"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	oldFiles := map[string][]byte{"SKILL.md": []byte("# old")}
	oldHash, err := fetch.CachePutDir(cacheDir, skillFileURL, oldFiles)
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, skillFileURL, oldHash))
	require.NoError(t, urlIndexPut(cacheDir, "skill:"+skillFileURL, oldHash))

	failFetcher := func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		return nil, &gitfetch.TransientError{Err: fmt.Errorf("connection refused")}
	}

	dep, localDir, err := fetchBaseSkill(context.Background(), "skills[0]",
		baseURLDir, "skills/common", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   failFetcher,
		})
	require.NoError(t, err)
	assert.True(t, dep.CacheHit)
	assert.Contains(t, dep.Warning, "using stale cached content")
	assert.Contains(t, dep.Warning, "connection refused")
	assert.FileExists(t, filepath.Join(localDir, "SKILL.md"))
}

func TestFetchBaseSkill_StaleCacheContextDeadlineFallback(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURLDir := "https://raw.githubusercontent.com/org/repo/ref1/"
	skillFileURL := baseURLDir + "skills/common/SKILL.md"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	oldFiles := map[string][]byte{"SKILL.md": []byte("# old")}
	oldHash, err := fetch.CachePutDir(cacheDir, skillFileURL, oldFiles)
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, skillFileURL, oldHash))
	require.NoError(t, urlIndexPut(cacheDir, "skill:"+skillFileURL, oldHash))

	failFetcher := func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		return nil, fmt.Errorf("git fetch: %w", context.DeadlineExceeded)
	}

	dep, localDir, err := fetchBaseSkill(context.Background(), "skills[0]",
		baseURLDir, "skills/common", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   failFetcher,
		})
	require.NoError(t, err)
	assert.True(t, dep.CacheHit)
	assert.Contains(t, dep.Warning, "using stale cached content")
	assert.FileExists(t, filepath.Join(localDir, "SKILL.md"))
}

func TestFetchBaseSkill_StaleCacheNonTransientError(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURLDir := "https://raw.githubusercontent.com/org/repo/ref1/"
	skillFileURL := baseURLDir + "skills/common/SKILL.md"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	oldFiles := map[string][]byte{"SKILL.md": []byte("# old")}
	oldHash, err := fetch.CachePutDir(cacheDir, skillFileURL, oldFiles)
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, skillFileURL, oldHash))
	require.NoError(t, urlIndexPut(cacheDir, "skill:"+skillFileURL, oldHash))

	failFetcher := func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		return nil, fmt.Errorf("authentication failed: 401 Unauthorized")
	}

	_, _, err = fetchBaseSkill(context.Background(), "skills[0]",
		baseURLDir, "skills/common", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   failFetcher,
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "authentication failed")
}

func TestFetchBaseSkill_TreeFetchErrorWithToken(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	failFetcher := func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		return nil, fmt.Errorf("git fetch failed")
	}

	_, _, err := fetchBaseSkill(context.Background(), "skills[0]",
		"https://raw.githubusercontent.com/org/repo/ref/",
		"skills/common", []string{"https://raw.githubusercontent.com/org/repo/"}, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   failFetcher,
			GitToken:      "ghp_test123",
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fetching skill directory")
	assert.NotContains(t, err.Error(), "hint:")
}

func TestIsTransientFetchError(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		transient bool
	}{
		{"context deadline", fmt.Errorf("git fetch: %w", context.DeadlineExceeded), true},
		{"context canceled", fmt.Errorf("git fetch: %w", context.Canceled), true},
		{"transient error type", &gitfetch.TransientError{Err: fmt.Errorf("connection refused")}, true},
		{"wrapped transient", fmt.Errorf("gitfetch: %w", &gitfetch.TransientError{Err: fmt.Errorf("no such host")}), true},
		{"auth error", fmt.Errorf("authentication failed"), false},
		{"generic error", fmt.Errorf("something went wrong"), false},
		{"404 error", fmt.Errorf("not found"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.transient, isTransientFetchError(tt.err))
		})
	}
}

func TestLoadWithBase_SourceURL_WithBase_ResolvesChildSkills(t *testing.T) {
	// When a URL-sourced harness has a base: field, the child's own
	// relative skills should be resolved against the SourceURL after
	// base composition — not left as relative paths for local resolution.
	// This is the fix for #5305: without it, skills/pr-review would
	// resolve against the local workspace, missing companion files
	// (sub-agents/, meta-prompt.md) that only exist at the source URL.

	baseAgentContent := []byte("# base agent definition")

	baseContent := []byte(`
agent: agents/base.md
role: review
model: opus
`)
	baseHash := computeHash(baseContent)

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	// Test server serves the base harness and its agent file.
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base.yaml":
			w.Write(baseContent)
		case "/agents/base.md":
			w.Write(baseAgentContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	baseURL := server.URL + "/base.yaml#sha256=" + baseHash

	// The child harness: fetched from a URL, has a base field, and
	// declares its own skills (relative paths to the source repo).
	// It does NOT override agent — inherits from the base, which is
	// already resolved to a cache path.
	childHarness := fmt.Sprintf(`
base: %s
role: review
skills:
  - skills/pr-review
`, baseURL)

	path := writeTestHarness(t, dir, "review.yaml", childHarness)

	// The source URL uses raw.githubusercontent.com format — this is
	// what the agents repo fallback and config-registered agent paths
	// produce. Skills are resolved relative to this URL's grandparent.
	sourceURL := "https://raw.githubusercontent.com/org/agents/abc123/harness/review.yaml"

	// TreeFetcher returns skill files including subdirectories —
	// exactly what git sparse checkout would return for a real repo.
	fetcher := fakeTreeFetcher(map[string][]byte{
		"SKILL.md":                  []byte("# PR Review Skill"),
		"meta-prompt.md":            []byte("meta prompt content"),
		"sub-agents/correctness.md": []byte("# correctness sub-agent"),
		"sub-agents/security.md":    []byte("# security sub-agent"),
	})

	allowlist := []string{
		server.URL + "/",
		"https://raw.githubusercontent.com/org/agents/",
	}

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot:      cacheDir,
		FetchPolicy:        policy,
		OrgAllowlist:       allowlist,
		SourceURL:          sourceURL,
		TreeFetcher:        fetcher,
		allowSelfAllowlist: true,
	})
	require.NoError(t, err)

	// The merged harness should have the review role from the child.
	assert.Equal(t, "review", h.Role)

	// The child's skill should be resolved to a local cache path (not
	// the relative "skills/pr-review" that would need local resolution).
	require.Len(t, h.Skills, 1)
	assert.True(t, filepath.IsAbs(h.Skills[0].Source),
		"skill should be resolved to an absolute cache path, got %q", h.Skills[0].Source)

	// The cached skill directory should contain all files, including
	// subdirectories (the fix for #5305).
	skillDir := h.Skills[0].Source
	assert.FileExists(t, filepath.Join(skillDir, "SKILL.md"))
	assert.FileExists(t, filepath.Join(skillDir, "meta-prompt.md"))
	assert.FileExists(t, filepath.Join(skillDir, "sub-agents", "correctness.md"))
	assert.FileExists(t, filepath.Join(skillDir, "sub-agents", "security.md"))

	// Verify the sub-agent content is correct.
	correctnessContent, err := os.ReadFile(filepath.Join(skillDir, "sub-agents", "correctness.md"))
	require.NoError(t, err)
	assert.Equal(t, "# correctness sub-agent", string(correctnessContent))

	// Dependencies should include both the base fetch and the skill fetch.
	assert.NotEmpty(t, deps)
	fieldNames := map[string]bool{}
	for _, d := range deps {
		fieldNames[d.Field] = true
	}
	assert.True(t, fieldNames["base"], "should have base dep")
	assert.True(t, fieldNames["skills[0]"], "should have skill dep")
}

func TestLoadWithBase_SourceURL_WithBase_AlreadyResolvedSkipped(t *testing.T) {
	// After base composition, some resources (e.g., agent, policy,
	// scripts) may already be resolved to absolute cache paths from the
	// base. The post-composition SourceURL resolution should skip these
	// — they must not be re-fetched or rejected by validateBaseRelPath.

	agentContent := []byte("# base agent (will be resolved to cache path by base composition)")

	baseContent := []byte(`
agent: agents/base.md
role: review
model: opus
pre_script: scripts/pre.sh
`)
	baseHash := computeHash(baseContent)
	preScriptContent := []byte("#!/bin/bash\necho pre")

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base.yaml":
			w.Write(baseContent)
		case "/agents/base.md":
			w.Write(agentContent)
		case "/scripts/pre.sh":
			w.Write(preScriptContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	baseURL := server.URL + "/base.yaml#sha256=" + baseHash

	// The child declares no resources of its own — everything comes
	// from the base. After composition, agent and pre_script are absolute
	// cache paths. The SourceURL resolution must skip them.
	childHarness := fmt.Sprintf(`
base: %s
role: review
`, baseURL)

	path := writeTestHarness(t, dir, "review.yaml", childHarness)
	sourceURL := server.URL + "/harness/review.yaml"
	allowlist := []string{server.URL + "/"}

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot:      cacheDir,
		FetchPolicy:        policy,
		OrgAllowlist:       allowlist,
		SourceURL:          sourceURL,
		allowSelfAllowlist: true,
	})
	require.NoError(t, err)

	// Agent and pre_script should be absolute cache paths from base resolution.
	assert.True(t, filepath.IsAbs(h.Agent),
		"agent should be an absolute cache path from base resolution, got %q", h.Agent)
	assert.True(t, filepath.IsAbs(h.PreScript),
		"pre_script should be an absolute cache path from base resolution, got %q", h.PreScript)
}

func TestLoadWithBase_SourceURL_WithBase_RelativeWorkspaceRoot(t *testing.T) {
	// Regression: dispatch sets WorkspaceRoot to filepath.Dir(configDir),
	// which is "." when configDir is ".fullsend". CachePath then returns
	// relative paths like ".fullsend-cache/resources/sha256/<hash>/content".
	// The post-merge SourceURL resolution must skip these relative cache
	// paths instead of trying to fetch them from the SourceURL host (which
	// produced a 404 in CI for the remote-child variant).

	agentContent := []byte("# base agent (resolved to cache path by base composition)")

	baseContent := []byte(`
agent: agents/base.md
role: review
model: opus
`)
	baseHash := computeHash(baseContent)

	// t.Chdir changes the process's working directory to a temp dir and
	// restores it when the test finishes. This lets us pass "." as the
	// relative WorkspaceRoot — the same value dispatch produces.
	dir := t.TempDir()
	t.Chdir(dir)

	// Track requests to detect spurious fetches of cache paths.
	var requestedPaths []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestedPaths = append(requestedPaths, r.URL.Path)
		switch r.URL.Path {
		case "/base.yaml":
			w.Write(baseContent)
		case "/agents/base.md":
			w.Write(agentContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	baseURL := server.URL + "/base.yaml#sha256=" + baseHash

	// URL-sourced child referencing a URL base. The child declares no
	// agent — it inherits from the base. This matches the remote-child
	// variant that failed in CI.
	childHarness := fmt.Sprintf(`
base: %s
role: review
`, baseURL)

	harnessPath := writeTestHarness(t, dir, "review.yaml", childHarness)
	sourceURL := server.URL + "/harness/review.yaml"
	allowlist := []string{server.URL + "/"}

	// Key: pass "." as WorkspaceRoot, simulating dispatch where
	// WorkspaceRoot = filepath.Dir(".fullsend") = ".". Cache paths will
	// be relative (e.g. ".fullsend-cache/resources/sha256/<hash>/content")
	// and isFullsendCachePath must still recognise them.
	h, _, err := LoadWithBase(context.Background(), harnessPath, ComposeOpts{
		WorkspaceRoot:      ".",
		FetchPolicy:        policy,
		OrgAllowlist:       allowlist,
		SourceURL:          sourceURL,
		allowSelfAllowlist: true,
	})
	require.NoError(t, err)

	// The agent field should be a cache path (not re-fetched from the SourceURL).
	assert.Contains(t, h.Agent, ".fullsend-cache",
		"agent should be a cache path from base resolution, got %q", h.Agent)

	// Verify that no request tried to fetch a .fullsend-cache path from the server.
	for _, p := range requestedPaths {
		assert.NotContains(t, p, ".fullsend-cache",
			"server should not have received a request for a cache path, got %q", p)
	}
}

func TestLoadWithBase_SourceURL_WithBase_ResolvesChildScripts(t *testing.T) {
	// When a URL-sourced harness has a base: field and the child declares
	// its own pre_script, that script should be resolved against the
	// SourceURL after base composition — not left as a relative path for
	// local resolution. This is the same bug class as #5305, but for
	// scripts instead of skills.

	baseAgentContent := []byte("# base agent definition")

	baseContent := []byte(`
agent: agents/base.md
role: review
model: opus
`)
	baseHash := computeHash(baseContent)

	childPreScriptContent := []byte("#!/bin/bash\necho child-pre")

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base.yaml":
			w.Write(baseContent)
		case "/agents/base.md":
			w.Write(baseAgentContent)
		case "/scripts/child-pre.sh":
			w.Write(childPreScriptContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	baseURL := server.URL + "/base.yaml#sha256=" + baseHash

	// The child declares its own pre_script (relative to the source repo).
	// After base composition, the child's pre_script must be resolved
	// against the SourceURL, not left relative.
	childHarness := fmt.Sprintf(`
base: %s
role: review
pre_script: scripts/child-pre.sh
`, baseURL)

	path := writeTestHarness(t, dir, "review.yaml", childHarness)
	sourceURL := server.URL + "/harness/review.yaml"
	allowlist := []string{server.URL + "/"}

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot:      cacheDir,
		FetchPolicy:        policy,
		OrgAllowlist:       allowlist,
		SourceURL:          sourceURL,
		allowSelfAllowlist: true,
	})
	require.NoError(t, err)

	// The child's pre_script should be resolved to an absolute cache path.
	assert.True(t, filepath.IsAbs(h.PreScript),
		"pre_script should be resolved to an absolute cache path, got %q", h.PreScript)

	// Verify the cached script content is correct.
	scriptContent, err := os.ReadFile(h.PreScript)
	require.NoError(t, err)
	assert.Equal(t, "#!/bin/bash\necho child-pre", string(scriptContent))

	// Dependencies should include both the base fetch and the script fetch.
	assert.NotEmpty(t, deps)
	fieldNames := map[string]bool{}
	for _, d := range deps {
		fieldNames[d.Field] = true
	}
	assert.True(t, fieldNames["base"], "should have base dep")
	assert.True(t, fieldNames["pre_script"], "should have pre_script dep")
}

func TestLoadWithBase_SourceURL_WithBase_ResolvesChildHostFiles(t *testing.T) {
	// When a URL-sourced harness has a base: field and the child declares
	// its own host_files entry with a relative src, that file should be
	// resolved against the SourceURL after base composition.

	baseAgentContent := []byte("# base agent definition")

	baseContent := []byte(`
agent: agents/base.md
role: review
model: opus
`)
	baseHash := computeHash(baseContent)

	hostFileContent := []byte("host file content from source repo")

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base.yaml":
			w.Write(baseContent)
		case "/agents/base.md":
			w.Write(baseAgentContent)
		case "/configs/settings.json":
			w.Write(hostFileContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	baseURL := server.URL + "/base.yaml#sha256=" + baseHash

	// The child declares its own host_files entry (relative to the source repo).
	childHarness := fmt.Sprintf(`
base: %s
role: review
host_files:
  - src: configs/settings.json
    dest: /sandbox/.config/settings.json
`, baseURL)

	path := writeTestHarness(t, dir, "review.yaml", childHarness)
	sourceURL := server.URL + "/harness/review.yaml"
	allowlist := []string{server.URL + "/"}

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot:      cacheDir,
		FetchPolicy:        policy,
		OrgAllowlist:       allowlist,
		SourceURL:          sourceURL,
		allowSelfAllowlist: true,
	})
	require.NoError(t, err)

	// The child's host_files entry should have its src resolved to a cache path.
	require.Len(t, h.HostFiles, 1)
	assert.True(t, filepath.IsAbs(h.HostFiles[0].Src),
		"host_files[0].src should be resolved to an absolute cache path, got %q", h.HostFiles[0].Src)
	assert.Equal(t, "/sandbox/.config/settings.json", h.HostFiles[0].Dest)

	// Verify the cached file content is correct.
	cachedContent, err := os.ReadFile(h.HostFiles[0].Src)
	require.NoError(t, err)
	assert.Equal(t, "host file content from source repo", string(cachedContent))

	// Dependencies should include the host_files fetch.
	fieldNames := map[string]bool{}
	for _, d := range deps {
		fieldNames[d.Field] = true
	}
	assert.True(t, fieldNames["host_files[0].src"], "should have host_files dep")
}

func TestLoadWithBase_SourceURL_WithBase_MixedBaseChildSkills(t *testing.T) {
	// After base composition, the merged Skills slice can contain both
	// already-resolved absolute cache paths (from the base's URL
	// resolution) and still-relative child entries. The post-merge
	// SourceURL resolution must resolve the relative entries without
	// disturbing the already-resolved absolute entries.
	//
	// This test simulates the merged state by having the base contribute
	// a pre-resolved absolute skill path (via a base that declares a
	// skill with an absolute path) and the child contribute a relative
	// skill path that must be resolved via SourceURL.

	baseAgentContent := []byte("# base agent definition")

	// Create a pre-existing skill directory, anchored under the workspace's
	// own cache root, to act as the base's already-resolved skill
	// (simulating what loadBaseChain produces for a URL base's skills). It
	// must be a genuine cache path — isFullsendCachePath rejects any other
	// absolute path as untrusted, so a plain temp-dir path here would now
	// be (correctly) rejected instead of treated as pre-resolved.
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseSkillDir, err := fetch.CachePath(cacheDir, strings.Repeat("d", 64))
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(baseSkillDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(baseSkillDir, "SKILL.md"),
		[]byte("# Base Skill"), 0o644))

	// The base harness contributes the pre-resolved skill as an absolute path.
	// In production, this is the result of resolveBaseResources during
	// loadBaseChain for a URL base. Here we shortcut by putting the
	// absolute path directly in the base YAML.
	baseContent := []byte(fmt.Sprintf(`
agent: agents/base.md
role: review
model: opus
skills:
  - %s
`, baseSkillDir))
	baseHash := computeHash(baseContent)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base.yaml":
			w.Write(baseContent)
		case "/agents/base.md":
			w.Write(baseAgentContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	baseURL := server.URL + "/base.yaml#sha256=" + baseHash

	// The child adds its own relative skill alongside the base's skill.
	childHarness := fmt.Sprintf(`
base: %s
role: review
skills:
  - skills/child-skill
`, baseURL)

	path := writeTestHarness(t, dir, "review.yaml", childHarness)
	sourceURL := "https://raw.githubusercontent.com/org/agents/abc123/harness/review.yaml"

	fetcher := fakeTreeFetcher(map[string][]byte{
		"SKILL.md":       []byte("# Child Skill"),
		"meta-prompt.md": []byte("child meta prompt"),
	})

	allowlist := []string{
		server.URL + "/",
		"https://raw.githubusercontent.com/org/agents/",
	}

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot:      cacheDir,
		FetchPolicy:        policy,
		OrgAllowlist:       allowlist,
		SourceURL:          sourceURL,
		TreeFetcher:        fetcher,
		allowSelfAllowlist: true,
	})
	require.NoError(t, err)

	// Merged Skills slice should have 2 entries: base skill + child skill.
	// After mergeBaseIntoChild: [baseSkillDir, "skills/child-skill"]
	// After post-merge resolveBaseResources: [baseSkillDir, <cache path>]
	require.Len(t, h.Skills, 2, "should have base skill + child skill")

	// Both should be absolute paths.
	for i, skill := range h.Skills {
		assert.True(t, filepath.IsAbs(skill.Source),
			"skills[%d] should be an absolute path, got %q", i, skill.Source)
	}

	// The base skill (index 0) should be the pre-resolved path, untouched.
	assert.Equal(t, baseSkillDir, h.Skills[0].Source,
		"base skill should remain at its pre-resolved absolute path")
	assert.FileExists(t, filepath.Join(h.Skills[0].Source, "SKILL.md"))
	baseSkillContent, err := os.ReadFile(filepath.Join(h.Skills[0].Source, "SKILL.md"))
	require.NoError(t, err)
	assert.Equal(t, "# Base Skill", string(baseSkillContent))

	// The child skill (index 1) should be resolved to a cache path.
	assert.NotEqual(t, "skills/child-skill", h.Skills[1].Source,
		"child skill should be resolved, not remain relative")
	assert.FileExists(t, filepath.Join(h.Skills[1].Source, "SKILL.md"))
	childSkillContent, err := os.ReadFile(filepath.Join(h.Skills[1].Source, "SKILL.md"))
	require.NoError(t, err)
	assert.Equal(t, "# Child Skill", string(childSkillContent))
	assert.FileExists(t, filepath.Join(h.Skills[1].Source, "meta-prompt.md"))

	// Dependencies should include the child skill fetch (but not the
	// base skill, which was already an absolute path).
	skillDeps := 0
	for _, d := range deps {
		if strings.HasPrefix(d.Field, "skills[") {
			skillDeps++
		}
	}
	assert.Equal(t, 1, skillDeps, "should have 1 skill dependency (child only; base was pre-resolved)")
}

func TestLoadWithBase_SourceURL_WithBase_SkillOverrideByBasename(t *testing.T) {
	// mergeSkills (#5408) makes a child skill override a base skill in
	// place when their identities match (here the basename, since neither
	// SKILL.md declares a name), rather than appending it alongside. This
	// locks in that this PR's post-merge SourceURL
	// resolution composes correctly with that override: the surviving
	// entry must resolve to the child's content from SourceURL, and
	// there must be exactly one resulting skill, not two.

	baseAgentContent := []byte("# base agent definition")

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	// The base's skill directory shares a basename ("pr-review") with the
	// child's skill declaration below and neither SKILL.md declares a
	// name, so mergeSkills overrides it in place. It must also be a genuine
	// cache path — isFullsendCachePath
	// rejects any other absolute path as untrusted — so it's nested under
	// a cache-hash directory rather than a plain temp-dir path, with
	// "pr-review" as its basename (mirroring how fetchBaseSkill names the
	// resolved directory after the skill's own basename).
	cacheHashDir, err := fetch.CachePath(cacheDir, strings.Repeat("e", 64))
	require.NoError(t, err)
	baseSkillDir := filepath.Join(cacheHashDir, "pr-review")
	require.NoError(t, os.MkdirAll(baseSkillDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(baseSkillDir, "SKILL.md"),
		[]byte("# Base Skill"), 0o644))

	baseContent := []byte(fmt.Sprintf(`
agent: agents/base.md
role: review
model: opus
skills:
  - %s
`, baseSkillDir))
	baseHash := computeHash(baseContent)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base.yaml":
			w.Write(baseContent)
		case "/agents/base.md":
			w.Write(baseAgentContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	baseURL := server.URL + "/base.yaml#sha256=" + baseHash

	// The child declares its own skill with the SAME identity as the
	// base's (the basename, since neither SKILL.md declares a name), so
	// mergeSkills replaces the base's entry instead of appending alongside
	// it.
	childHarness := fmt.Sprintf(`
base: %s
role: review
skills:
  - skills/pr-review
`, baseURL)

	path := writeTestHarness(t, dir, "review.yaml", childHarness)
	sourceURL := "https://raw.githubusercontent.com/org/agents/abc123/harness/review.yaml"

	fetcher := fakeTreeFetcher(map[string][]byte{
		"SKILL.md":       []byte("# Child Skill"),
		"meta-prompt.md": []byte("child meta prompt"),
	})

	allowlist := []string{
		server.URL + "/",
		"https://raw.githubusercontent.com/org/agents/",
	}

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot:      cacheDir,
		FetchPolicy:        policy,
		OrgAllowlist:       allowlist,
		SourceURL:          sourceURL,
		TreeFetcher:        fetcher,
		allowSelfAllowlist: true,
	})
	require.NoError(t, err)

	require.Len(t, h.Skills, 1, "child's same-basename skill should override the base's, not sit alongside it")
	assert.True(t, filepath.IsAbs(h.Skills[0].Source), "overriding skill should be resolved to an absolute path, got %q", h.Skills[0].Source)
	assert.NotEqual(t, baseSkillDir, h.Skills[0].Source, "should not resolve to the base's skill directory")

	content, err := os.ReadFile(filepath.Join(h.Skills[0].Source, "SKILL.md"))
	require.NoError(t, err)
	assert.Equal(t, "# Child Skill", string(content), "overriding skill should fetch the child's content, not the base's")
	assert.FileExists(t, filepath.Join(h.Skills[0].Source, "meta-prompt.md"))
}

// A URL-sourced child's nested skill whose directory basename differs from
// its declared SKILL.md name replaces the base skill with that declared name:
// the child's skill paths are resolved against SourceURL before the merge, so
// mergeSkills reads the declared identity (#7830).
func TestLoadWithBase_SourceURL_WithBase_NestedSkillOverrideByDeclaredName(t *testing.T) {
	baseAgentContent := []byte("# base agent definition")

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	// Base skill: directory basename "github", declared name "issue-labels".
	cacheHashDir, err := fetch.CachePath(cacheDir, strings.Repeat("d", 64))
	require.NoError(t, err)
	baseSkillDir := filepath.Join(cacheHashDir, "github")
	require.NoError(t, os.MkdirAll(baseSkillDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(baseSkillDir, "SKILL.md"),
		[]byte("---\nname: issue-labels\n---\n# Base Skill\n"), 0o644))

	baseContent := []byte(fmt.Sprintf(`
agent: agents/base.md
role: review
model: opus
skills:
  - %s
`, baseSkillDir))
	baseHash := computeHash(baseContent)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base.yaml":
			w.Write(baseContent)
		case "/agents/base.md":
			w.Write(baseAgentContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	baseURL := server.URL + "/base.yaml#sha256=" + baseHash

	// A decoy at the child's relative path in the working directory declares
	// another name: a regression that read the path against the CWD would
	// key the child "decoy" and leave the base skill in place.
	decoyDir := filepath.Join(dir, "skills", "issue-labels", "github")
	require.NoError(t, os.MkdirAll(decoyDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(decoyDir, "SKILL.md"),
		[]byte("---\nname: decoy\n---\n# Decoy\n"), 0o644))
	t.Chdir(dir)

	childHarness := fmt.Sprintf(`
base: %s
role: review
skills:
  - skills/issue-labels/github
`, baseURL)

	path := writeTestHarness(t, dir, "review.yaml", childHarness)
	sourceURL := "https://raw.githubusercontent.com/org/agents/abc123/harness/review.yaml"

	fetcher := fakeTreeFetcher(map[string][]byte{
		"SKILL.md": []byte("---\nname: issue-labels\n---\n# Child Skill\n"),
	})

	allowlist := []string{
		server.URL + "/",
		"https://raw.githubusercontent.com/org/agents/",
	}

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot:      cacheDir,
		FetchPolicy:        policy,
		OrgAllowlist:       allowlist,
		SourceURL:          sourceURL,
		TreeFetcher:        fetcher,
		allowSelfAllowlist: true,
	})
	require.NoError(t, err)

	require.Len(t, h.Skills, 1, "the child skill declaring the base's name replaces it")
	assert.NotEqual(t, baseSkillDir, h.Skills[0].Source)
	content, err := os.ReadFile(filepath.Join(h.Skills[0].Source, "SKILL.md"))
	require.NoError(t, err)
	assert.Contains(t, string(content), "# Child Skill")
}

func TestLoadWithBase_SourceURL_WithBase_ScriptResolutionError(t *testing.T) {
	// When a URL-sourced harness has a base: field and the child declares
	// its own pre_script, the post-composition resolveBaseScripts call
	// must propagate errors (e.g., SourceURL not in allowlist).
	// This exercises the error path at the first resolve call in the
	// post-merge SourceURL resolution block.

	baseAgentContent := []byte("# base agent definition")

	baseContent := []byte(`
agent: agents/base.md
role: review
model: opus
`)
	baseHash := computeHash(baseContent)

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base.yaml":
			w.Write(baseContent)
		case "/agents/base.md":
			w.Write(baseAgentContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	baseURL := server.URL + "/base.yaml#sha256=" + baseHash

	// The child declares its own pre_script. After base composition,
	// this remains a relative path and must be resolved against the
	// SourceURL. The SourceURL is NOT in the allowlist, so resolution
	// fails.
	childHarness := fmt.Sprintf(`
base: %s
role: review
pre_script: scripts/pre.sh
`, baseURL)

	path := writeTestHarness(t, dir, "review.yaml", childHarness)

	// SourceURL is NOT in the allowlist — only the base server URL is.
	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot:      cacheDir,
		FetchPolicy:        policy,
		OrgAllowlist:       []string{server.URL + "/"},
		SourceURL:          "https://not-allowed.example.com/harness/review.yaml",
		allowSelfAllowlist: true,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resolving URL-sourced scripts after base composition")
}

func TestLoadWithBase_SourceURL_WithBase_ResourceResolutionError(t *testing.T) {
	// When a URL-sourced harness has a base: field and the child declares
	// its own skills, the pre-merge skill resolution must propagate errors.
	// The child declares no scripts, but the child's skill path cannot be
	// resolved because the SourceURL is not in the allowlist.

	baseAgentContent := []byte("# base agent definition")

	baseContent := []byte(`
agent: agents/base.md
role: review
model: opus
`)
	baseHash := computeHash(baseContent)

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base.yaml":
			w.Write(baseContent)
		case "/agents/base.md":
			w.Write(baseAgentContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	baseURL := server.URL + "/base.yaml#sha256=" + baseHash

	// The child declares its own skills (no scripts). After base
	// composition, the agent is an absolute cache path (from the base),
	// but the child's skill path remains relative.
	childHarness := fmt.Sprintf(`
base: %s
role: review
skills:
  - skills/my-skill
`, baseURL)

	path := writeTestHarness(t, dir, "review.yaml", childHarness)

	// SourceURL is NOT in the allowlist.
	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot:      cacheDir,
		FetchPolicy:        policy,
		OrgAllowlist:       []string{server.URL + "/"},
		SourceURL:          "https://not-allowed.example.com/harness/review.yaml",
		allowSelfAllowlist: true,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resolving URL-sourced skills before base composition")
}

func TestLoadWithBase_SourceURL_WithBase_HostFilesResolutionError(t *testing.T) {
	// When a URL-sourced harness has a base: field and the child declares
	// its own host_files, the post-composition resolveBaseHostFiles call
	// must propagate errors. The child declares no scripts or resources
	// (so the first two resolve calls succeed on the merged harness),
	// but the child's host_files src cannot be resolved because the
	// SourceURL is not in the allowlist.

	baseAgentContent := []byte("# base agent definition")

	baseContent := []byte(`
agent: agents/base.md
role: review
model: opus
`)
	baseHash := computeHash(baseContent)

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base.yaml":
			w.Write(baseContent)
		case "/agents/base.md":
			w.Write(baseAgentContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	baseURL := server.URL + "/base.yaml#sha256=" + baseHash

	// The child declares its own host_files (no scripts, no skills/agent).
	// After base composition, the agent is an absolute cache path (from
	// the base) but the child's host_files src remains relative.
	childHarness := fmt.Sprintf(`
base: %s
role: review
host_files:
  - src: configs/settings.json
    dest: /sandbox/.config/settings.json
`, baseURL)

	path := writeTestHarness(t, dir, "review.yaml", childHarness)

	// SourceURL is NOT in the allowlist.
	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot:      cacheDir,
		FetchPolicy:        policy,
		OrgAllowlist:       []string{server.URL + "/"},
		SourceURL:          "https://not-allowed.example.com/harness/review.yaml",
		allowSelfAllowlist: true,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resolving URL-sourced host_files after base composition")
}

func TestResolveBaseResources_ForgeNilEntry(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"gitlab": nil,
		},
	}
	deps, err := resolveBaseResources(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "gitlab"})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

func TestResolveBaseResources_ForgeSkillSkipsURLAndEmpty(t *testing.T) {
	workspaceRoot := t.TempDir()
	cachePath, err := fetch.CachePath(workspaceRoot, strings.Repeat("d", 64))
	require.NoError(t, err)

	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"gitlab": {
				Skills: []SkillEntry{{Source: ""}, {Source: "https://example.com/skills/remote"}, {Source: cachePath}},
			},
		},
	}
	deps, err := resolveBaseResources(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{WorkspaceRoot: workspaceRoot, ForgePlatform: "gitlab"})
	require.NoError(t, err)
	assert.Empty(t, deps)
	assert.Equal(t, "", base.Forge["gitlab"].Skills[0].Source)
	assert.Equal(t, "https://example.com/skills/remote", base.Forge["gitlab"].Skills[1].Source)
	assert.Equal(t, cachePath, base.Forge["gitlab"].Skills[2].Source)
}

func TestResolveBaseHostFiles_ForgeNilEntry(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"gitlab": nil,
		},
	}
	deps, err := resolveBaseHostFiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "gitlab"})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

func TestResolveBaseHostFiles_ForgeSkipsURLEnvVarEmptyAndCache(t *testing.T) {
	workspaceRoot := t.TempDir()
	cachePath, err := fetch.CachePath(workspaceRoot, strings.Repeat("e", 64))
	require.NoError(t, err)

	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"gitlab": {
				HostFiles: []HostFile{
					{Src: "", Dest: "/sandbox/empty"},
					{Src: "${HOME}/.config", Dest: "/sandbox/config"},
					{Src: "https://example.com/file.env", Dest: "/sandbox/remote"},
					{Src: cachePath, Dest: "/sandbox/cached"},
				},
			},
		},
	}
	deps, err := resolveBaseHostFiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{WorkspaceRoot: workspaceRoot, ForgePlatform: "gitlab"})
	require.NoError(t, err)
	assert.Empty(t, deps)
	assert.Equal(t, "", base.Forge["gitlab"].HostFiles[0].Src)
	assert.Equal(t, "${HOME}/.config", base.Forge["gitlab"].HostFiles[1].Src)
	assert.Equal(t, "https://example.com/file.env", base.Forge["gitlab"].HostFiles[2].Src)
	assert.Equal(t, cachePath, base.Forge["gitlab"].HostFiles[3].Src)
}

func TestResolveBaseHostFiles_ForgeFetchError(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	baseURL := server.URL + "/base.yaml#sha256=abc"
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"gitlab": {
				HostFiles: []HostFile{
					{Src: "env/test.env", Dest: "/sandbox/.env"},
				},
			},
		},
	}

	fpolicy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	_, err := resolveBaseHostFiles(context.Background(), base, baseURL, []string{server.URL + "/"}, ComposeOpts{
		WorkspaceRoot: t.TempDir(),
		FetchPolicy:   fpolicy,
		ForgePlatform: "gitlab",
	})
	require.Error(t, err)
}

// --- Tests for resolveBaseProfiles ---

func TestResolveBaseProfiles_EmptyProfiles(t *testing.T) {
	base := &Harness{}
	deps, err := resolveBaseProfiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

func TestResolveBaseProfiles_NilOpenShell(t *testing.T) {
	base := &Harness{OpenShell: nil}
	deps, err := resolveBaseProfiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

func TestResolveBaseProfiles_SkipsURLs(t *testing.T) {
	base := &Harness{
		OpenShell: &OpenShellConfig{
			Profiles: []string{"https://example.com/profiles/net.yaml#sha256=abc"},
		},
	}
	deps, err := resolveBaseProfiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.NoError(t, err)
	assert.Empty(t, deps)
	assert.Equal(t, "https://example.com/profiles/net.yaml#sha256=abc", base.OpenShell.Profiles[0])
}

func TestResolveBaseProfiles_SkipsCachePath(t *testing.T) {
	workspaceRoot := t.TempDir()
	cachePath, err := fetch.CachePath(workspaceRoot, strings.Repeat("c", 64))
	require.NoError(t, err)

	base := &Harness{
		OpenShell: &OpenShellConfig{
			Profiles: []string{cachePath},
		},
	}
	deps, err := resolveBaseProfiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{WorkspaceRoot: workspaceRoot})
	require.NoError(t, err)
	assert.Empty(t, deps)
	assert.Equal(t, cachePath, base.OpenShell.Profiles[0])
}

func TestResolveBaseProfiles_SkipsEmpty(t *testing.T) {
	base := &Harness{
		OpenShell: &OpenShellConfig{
			Profiles: []string{""},
		},
	}
	deps, err := resolveBaseProfiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

func TestResolveBaseProfiles_RejectsPathTraversal(t *testing.T) {
	base := &Harness{
		OpenShell: &OpenShellConfig{
			Profiles: []string{"../../etc/passwd"},
		},
	}
	_, err := resolveBaseProfiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain path traversal")
	assert.Contains(t, err.Error(), "openshell.profiles[0]")
}

func TestResolveBaseProfiles_RejectsNullBytes(t *testing.T) {
	base := &Harness{
		OpenShell: &OpenShellConfig{
			Profiles: []string{"profiles/net\x00.yaml"},
		},
	}
	_, err := resolveBaseProfiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain null bytes")
}

func TestResolveBaseProfiles_InvalidBaseURL(t *testing.T) {
	base := &Harness{
		OpenShell: &OpenShellConfig{
			Profiles: []string{"profiles/net.yaml"},
		},
	}
	_, err := resolveBaseProfiles(context.Background(), base, "", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot determine directory")
}

// --- Tests for resolveBaseProviders ---

func TestResolveBaseProviders_EmptyProviders(t *testing.T) {
	base := &Harness{}
	deps, err := resolveBaseProviders(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

func TestResolveBaseProviders_SkipsBareNames(t *testing.T) {
	base := &Harness{
		Providers: []string{"my-provider"},
	}
	deps, err := resolveBaseProviders(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.NoError(t, err)
	assert.Empty(t, deps)
	assert.Equal(t, "my-provider", base.Providers[0])
}

func TestResolveBaseProviders_SkipsURLs(t *testing.T) {
	base := &Harness{
		Providers: []string{"https://example.com/providers/custom.yaml#sha256=abc"},
	}
	deps, err := resolveBaseProviders(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

func TestResolveBaseProviders_SkipsCachePath(t *testing.T) {
	workspaceRoot := t.TempDir()
	cachePath, err := fetch.CachePath(workspaceRoot, strings.Repeat("d", 64))
	require.NoError(t, err)

	base := &Harness{
		Providers: []string{cachePath},
	}
	deps, err := resolveBaseProviders(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{WorkspaceRoot: workspaceRoot})
	require.NoError(t, err)
	assert.Empty(t, deps)
	assert.Equal(t, cachePath, base.Providers[0])
}

func TestResolveBaseProviders_SkipsEmpty(t *testing.T) {
	base := &Harness{
		Providers: []string{""},
	}
	deps, err := resolveBaseProviders(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

func TestResolveBaseProviders_RejectsPathTraversal(t *testing.T) {
	base := &Harness{
		Providers: []string{"../../etc/passwd.yaml"},
	}
	_, err := resolveBaseProviders(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain path traversal")
	assert.Contains(t, err.Error(), "providers[0]")
}

func TestResolveBaseProviders_InvalidBaseURL(t *testing.T) {
	base := &Harness{
		Providers: []string{"providers/custom.yaml"},
	}
	_, err := resolveBaseProviders(context.Background(), base, "", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot determine directory")
}

// --- Forge-level tests for resolveBaseProfiles ---

func TestResolveBaseProfiles_ForgeOnlyProfiles(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {
				OpenShell: &OpenShellConfig{
					Profiles: []string{"../../etc/passwd"},
				},
			},
		},
	}
	_, err := resolveBaseProfiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "github"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain path traversal")
	assert.Contains(t, err.Error(), "forge.github.openshell.profiles[0]")
}

func TestResolveBaseProfiles_ForgeSkipsURLs(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {
				OpenShell: &OpenShellConfig{
					Profiles: []string{"https://example.com/profiles/net.yaml#sha256=abc"},
				},
			},
		},
	}
	deps, err := resolveBaseProfiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "github"})
	require.NoError(t, err)
	assert.Empty(t, deps)
	assert.Equal(t, "https://example.com/profiles/net.yaml#sha256=abc", base.Forge["github"].OpenShell.Profiles[0])
}

func TestResolveBaseProfiles_ForgeSkipsEmpty(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {
				OpenShell: &OpenShellConfig{
					Profiles: []string{""},
				},
			},
		},
	}
	deps, err := resolveBaseProfiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "github"})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

func TestResolveBaseProfiles_ForgeSkipsCachePath(t *testing.T) {
	workspaceRoot := t.TempDir()
	cachePath, err := fetch.CachePath(workspaceRoot, strings.Repeat("e", 64))
	require.NoError(t, err)

	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {
				OpenShell: &OpenShellConfig{
					Profiles: []string{cachePath},
				},
			},
		},
	}
	deps, err := resolveBaseProfiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{WorkspaceRoot: workspaceRoot, ForgePlatform: "github"})
	require.NoError(t, err)
	assert.Empty(t, deps)
	assert.Equal(t, cachePath, base.Forge["github"].OpenShell.Profiles[0])
}

func TestResolveBaseProfiles_ForgeNilOpenShellSkipped(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {OpenShell: nil},
		},
	}
	deps, err := resolveBaseProfiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "github"})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

func TestResolveBaseProfiles_ForgeNilConfigSkipped(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": nil,
		},
	}
	deps, err := resolveBaseProfiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "github"})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

func TestResolveBaseProfiles_ForgeInvalidBaseURL(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {
				OpenShell: &OpenShellConfig{
					Profiles: []string{"profiles/net.yaml"},
				},
			},
		},
	}
	_, err := resolveBaseProfiles(context.Background(), base, "", nil, ComposeOpts{ForgePlatform: "github"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot determine directory")
}

// --- Forge-level tests for resolveBaseProviders ---

func TestResolveBaseProviders_ForgeOnlyProviders(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {
				Providers: []string{"../../etc/passwd.yaml"},
			},
		},
	}
	_, err := resolveBaseProviders(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "github"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain path traversal")
	assert.Contains(t, err.Error(), "forge.github.providers[0]")
}

func TestResolveBaseProviders_ForgeSkipsURLs(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {
				Providers: []string{"https://example.com/providers/custom.yaml#sha256=abc"},
			},
		},
	}
	deps, err := resolveBaseProviders(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "github"})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

func TestResolveBaseProviders_ForgeSkipsBareNames(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {
				Providers: []string{"my-provider"},
			},
		},
	}
	deps, err := resolveBaseProviders(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "github"})
	require.NoError(t, err)
	assert.Empty(t, deps)
	assert.Equal(t, "my-provider", base.Forge["github"].Providers[0])
}

func TestResolveBaseProviders_ForgeSkipsEmpty(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {
				Providers: []string{""},
			},
		},
	}
	deps, err := resolveBaseProviders(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "github"})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

func TestResolveBaseProviders_ForgeSkipsCachePath(t *testing.T) {
	workspaceRoot := t.TempDir()
	cachePath, err := fetch.CachePath(workspaceRoot, strings.Repeat("f", 64))
	require.NoError(t, err)

	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {
				Providers: []string{cachePath},
			},
		},
	}
	deps, err := resolveBaseProviders(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{WorkspaceRoot: workspaceRoot, ForgePlatform: "github"})
	require.NoError(t, err)
	assert.Empty(t, deps)
	assert.Equal(t, cachePath, base.Forge["github"].Providers[0])
}

func TestResolveBaseProviders_ForgeNilConfigSkipped(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": nil,
		},
	}
	deps, err := resolveBaseProviders(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "github"})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

func TestResolveBaseProviders_ForgeInvalidBaseURL(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {
				Providers: []string{"providers/custom.yaml"},
			},
		},
	}
	_, err := resolveBaseProviders(context.Background(), base, "", nil, ComposeOpts{ForgePlatform: "github"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot determine directory")
}

// --- Tests verifying only the active forge platform is fetched ---

func TestResolveBaseResources_SkipsInactiveForgePlatform(t *testing.T) {
	// Setup: harness with forge.github.skills and forge.gitlab.skills,
	// ForgePlatform = "gitlab". The github skill should never be fetched.
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {
				Skills: []SkillEntry{{Source: "skills/github-forge"}},
			},
			"gitlab": nil,
		},
	}
	deps, err := resolveBaseResources(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "gitlab"})
	require.NoError(t, err)
	assert.Empty(t, deps)
	// The github forge skills should remain untouched — never fetched.
	assert.Equal(t, "skills/github-forge", base.Forge["github"].Skills[0].Source)
}

func TestResolveBaseScripts_SkipsInactiveForgePlatform(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {PreScript: "/absolute/path/should/error/if/reached"},
			"gitlab": nil,
		},
	}
	// ForgePlatform is gitlab, so the github forge block (which has an
	// absolute path that would normally error) should be skipped entirely.
	deps, err := resolveBaseScripts(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "gitlab"})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

func TestResolveBaseHostFiles_SkipsInactiveForgePlatform(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {
				HostFiles: []HostFile{{Src: "/absolute/path", Dest: "/sandbox/test"}},
			},
			"gitlab": nil,
		},
	}
	deps, err := resolveBaseHostFiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "gitlab"})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

func TestResolveBaseProfiles_SkipsInactiveForgePlatform(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {
				OpenShell: &OpenShellConfig{
					Profiles: []string{"../../etc/passwd"},
				},
			},
			"gitlab": nil,
		},
	}
	// ForgePlatform is gitlab; the github forge block has a traversal path
	// that would error if processed, confirming it is skipped.
	deps, err := resolveBaseProfiles(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "gitlab"})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

func TestResolveBaseProviders_SkipsInactiveForgePlatform(t *testing.T) {
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {
				Providers: []string{"../../etc/passwd.yaml"},
			},
			"gitlab": nil,
		},
	}
	deps, err := resolveBaseProviders(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{ForgePlatform: "gitlab"})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

func TestResolveBaseResources_EmptyForgePlatformSkipsAllForge(t *testing.T) {
	// When ForgePlatform is empty, no forge platform is active — all
	// forge-specific resources should be skipped.
	base := &Harness{
		Forge: map[string]*ForgeConfig{
			"github": {
				Skills: []SkillEntry{{Source: "skills/github-forge"}},
			},
			"gitlab": {
				Skills: []SkillEntry{{Source: "skills/gitlab-forge"}},
			},
		},
	}
	deps, err := resolveBaseResources(context.Background(), base, "https://example.com/harness/triage.yaml#sha256=abc", nil, ComposeOpts{})
	require.NoError(t, err)
	assert.Empty(t, deps)
	// Both forge skill sources should remain untouched.
	assert.Equal(t, "skills/github-forge", base.Forge["github"].Skills[0].Source)
	assert.Equal(t, "skills/gitlab-forge", base.Forge["gitlab"].Skills[0].Source)
}

// --- Integration tests for profiles/providers through LoadWithBase ---

func TestLoadWithBase_URLBase_ProfilesFetched(t *testing.T) {
	profileContent := []byte("id: claude-code\nnetwork:\n  egress:\n    - host: api.example.com\n")

	baseContent := []byte(`
agent: agents/triage.md
role: test
openshell:
  profiles:
  - profiles/claude-code.yaml
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/profiles/claude-code.yaml": profileContent,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	require.Len(t, h.OpenShellProfiles(), 1)
	assert.True(t, filepath.IsAbs(h.OpenShellProfiles()[0]), "profile should be resolved to absolute cache path")
	assert.False(t, IsURL(h.OpenShellProfiles()[0]), "profile should not be a URL")

	content, err := os.ReadFile(h.OpenShellProfiles()[0])
	require.NoError(t, err)
	assert.Equal(t, profileContent, content)

	profileDeps := []Dependency{}
	for _, d := range deps {
		if strings.HasPrefix(d.Field, "openshell.profiles[") {
			profileDeps = append(profileDeps, d)
		}
	}
	assert.Len(t, profileDeps, 1)
	assert.Equal(t, "resource", profileDeps[0].Type)
}

func TestLoadWithBase_URLBase_ProvidersFetched(t *testing.T) {
	providerContent := []byte("name: custom-provider\ntype: custom\ncredentials:\n  KEY: ${API_KEY}\n")

	baseContent := []byte(`
agent: agents/triage.md
role: test
providers:
  - providers/custom-provider.yaml
  - bare-name
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/providers/custom-provider.yaml": providerContent,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	require.Len(t, h.Providers, 2)
	assert.True(t, filepath.IsAbs(h.Providers[0]), "provider path should be resolved to absolute cache path")
	assert.Equal(t, "bare-name", h.Providers[1], "bare provider name should be unchanged")

	content, err := os.ReadFile(h.Providers[0])
	require.NoError(t, err)
	assert.Equal(t, providerContent, content)

	providerDeps := []Dependency{}
	for _, d := range deps {
		if strings.HasPrefix(d.Field, "providers[") {
			providerDeps = append(providerDeps, d)
		}
	}
	assert.Len(t, providerDeps, 1)
	assert.Equal(t, "resource", providerDeps[0].Type)
}

// --- Integration tests for forge-level profiles/providers through LoadWithBase ---

func TestLoadWithBase_URLBase_ForgeProfilesFetched(t *testing.T) {
	profileContent := []byte("id: github-profile\nnetwork:\n  egress:\n    - host: github.com\n")

	baseContent := []byte(`
agent: agents/triage.md
role: test
forge:
  github:
    openshell:
      profiles:
      - profiles/github-net.yaml
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/profiles/github-net.yaml": profileContent,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		ForgePlatform: "github",
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	// After ResolveForge, forge profiles are merged into top-level OpenShell.
	require.NotNil(t, h.OpenShell)
	require.Len(t, h.OpenShell.Profiles, 1)
	assert.True(t, filepath.IsAbs(h.OpenShell.Profiles[0]), "forge profile should be resolved to absolute cache path")

	content, err := os.ReadFile(h.OpenShell.Profiles[0])
	require.NoError(t, err)
	assert.Equal(t, profileContent, content)

	forgeDeps := []Dependency{}
	for _, d := range deps {
		if strings.HasPrefix(d.Field, "forge.github.openshell.profiles[") {
			forgeDeps = append(forgeDeps, d)
		}
	}
	assert.Len(t, forgeDeps, 1)
	assert.Equal(t, "resource", forgeDeps[0].Type)
}

func TestLoadWithBase_URLBase_ForgeProvidersFetched(t *testing.T) {
	providerContent := []byte("name: github-provider\ntype: custom\ncredentials:\n  KEY: ${GH_KEY}\n")

	baseContent := []byte(`
agent: agents/triage.md
role: test
forge:
  github:
    providers:
    - providers/github-provider.yaml
    - bare-name
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/providers/github-provider.yaml": providerContent,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		ForgePlatform: "github",
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	// After ResolveForge, forge providers are merged into top-level Providers.
	require.Len(t, h.Providers, 2)
	assert.True(t, filepath.IsAbs(h.Providers[0]), "forge provider path should be resolved to absolute cache path")
	assert.Equal(t, "bare-name", h.Providers[1], "bare provider name should be unchanged")

	content, err := os.ReadFile(h.Providers[0])
	require.NoError(t, err)
	assert.Equal(t, providerContent, content)

	forgeDeps := []Dependency{}
	for _, d := range deps {
		if strings.HasPrefix(d.Field, "forge.github.providers[") {
			forgeDeps = append(forgeDeps, d)
		}
	}
	assert.Len(t, forgeDeps, 1)
	assert.Equal(t, "resource", forgeDeps[0].Type)
}

func TestLoadWithBase_URLBase_ForgeOnlyProvidersFetched(t *testing.T) {
	providerContent := []byte("name: forge-only\ntype: custom\n")

	baseContent := []byte(`
agent: agents/triage.md
role: test
forge:
  github:
    providers:
    - providers/forge-only.yaml
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/providers/forge-only.yaml": providerContent,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		ForgePlatform: "github",
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.NoError(t, err)

	// After ResolveForge, forge providers are merged into top-level Providers.
	require.Len(t, h.Providers, 1)
	assert.True(t, filepath.IsAbs(h.Providers[0]))

	content, err := os.ReadFile(h.Providers[0])
	require.NoError(t, err)
	assert.Equal(t, providerContent, content)

	forgeDeps := []Dependency{}
	for _, d := range deps {
		if strings.HasPrefix(d.Field, "forge.github.providers[") {
			forgeDeps = append(forgeDeps, d)
		}
	}
	assert.Len(t, forgeDeps, 1)
}

// --- SourceURL tests for profiles/providers ---

func TestLoadWithBase_SourceURL_Profiles(t *testing.T) {
	profileContent := []byte("id: network-profile\nnetwork:\n  egress:\n    - host: example.com\n")
	agentContent := []byte("# agent definition")

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	absCachePath, err := fetch.CachePath(cacheDir, strings.Repeat("a", 64))
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(absCachePath), 0o755))
	require.NoError(t, os.WriteFile(absCachePath, []byte("cached profile"), 0o644))

	harnessContent := []byte(fmt.Sprintf(`
role: triage
slug: triage
agent: agents/triage.md
openshell:
  profiles:
  - profiles/network.yaml
  - %s
`, absCachePath))

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/harness/triage.yaml":
			w.Write(harnessContent)
		case "/agents/triage.md":
			w.Write(agentContent)
		case "/profiles/network.yaml":
			w.Write(profileContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	path := writeTestHarness(t, dir, "triage.yaml", string(harnessContent))
	sourceURL := server.URL + "/harness/triage.yaml"

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
		SourceURL:     sourceURL,
	})
	require.NoError(t, err)

	require.Len(t, h.OpenShellProfiles(), 2)
	assert.True(t, filepath.IsAbs(h.OpenShellProfiles()[0]),
		"relative profile should be resolved to absolute cache path, got %s", h.OpenShellProfiles()[0])

	gotContent, err := os.ReadFile(h.OpenShellProfiles()[0])
	require.NoError(t, err)
	assert.Equal(t, profileContent, gotContent)

	assert.Equal(t, absCachePath, h.OpenShellProfiles()[1],
		"already-cached absolute path should be left unchanged")

	fieldNames := map[string]bool{}
	for _, d := range deps {
		fieldNames[d.Field] = true
	}
	assert.True(t, fieldNames["openshell.profiles[0]"], "should have profile dep")
}

func TestLoadWithBase_SourceURL_Providers(t *testing.T) {
	providerContent := []byte("name: src-provider\ntype: custom\ncredentials:\n  KEY: ${API_KEY}\n")
	agentContent := []byte("# agent definition")

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	harnessContent := []byte(`
role: triage
slug: triage
agent: agents/triage.md
providers:
  - providers/src-provider.yaml
  - my-bare-provider
`)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/harness/triage.yaml":
			w.Write(harnessContent)
		case "/agents/triage.md":
			w.Write(agentContent)
		case "/providers/src-provider.yaml":
			w.Write(providerContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	policy := fetch.NewTestPolicy(
		server.Client().Transport.(*http.Transport).TLSClientConfig,
		[]string{"127.0.0.1"},
		[]string{server.Listener.Addr().String()[len("127.0.0.1:"):]},
	)

	path := writeTestHarness(t, dir, "triage.yaml", string(harnessContent))
	sourceURL := server.URL + "/harness/triage.yaml"

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
		SourceURL:     sourceURL,
	})
	require.NoError(t, err)

	require.Len(t, h.Providers, 2)
	assert.True(t, filepath.IsAbs(h.Providers[0]),
		"relative provider path should be resolved to absolute cache path, got %s", h.Providers[0])
	assert.Equal(t, "my-bare-provider", h.Providers[1],
		"bare provider name should be left unchanged")

	gotContent, err := os.ReadFile(h.Providers[0])
	require.NoError(t, err)
	assert.Equal(t, providerContent, gotContent)

	fieldNames := map[string]bool{}
	for _, d := range deps {
		fieldNames[d.Field] = true
	}
	assert.True(t, fieldNames["providers[0]"], "should have provider dep")
}

func TestLoadWithBase_URLBase_PluginFetchedAsDir(t *testing.T) {
	baseContent := []byte(`
agent: agents/triage.md
role: test
plugins:
  - plugins/gopls-lsp
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/plugins/gopls-lsp/plugin.json": []byte(`{"name":"gopls-lsp"}`),
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a raw.githubusercontent.com URL")
}

func TestLoadWithBase_URLBase_PluginOfflineCacheHit(t *testing.T) {
	pluginContent := []byte(`{"name":"gopls-lsp"}`)

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseContent := []byte(`
agent: agents/triage.md
role: test
plugins:
  - plugins/gopls-lsp
`)
	hash := computeHash(baseContent)

	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/harness/triage.yaml", baseContent))

	agentRes := []byte("# triage agent")
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/agents/triage.md", agentRes))
	require.NoError(t, urlIndexPut(cacheDir, "https://example.com/agents/triage.md", fetch.ComputeSHA256(agentRes)))

	pluginFileURL := "https://example.com/plugins/gopls-lsp/"
	require.NoError(t, fetch.CachePut(cacheDir, pluginFileURL, pluginContent))
	pluginFileHash := fetch.ComputeSHA256(pluginContent)
	require.NoError(t, urlIndexPut(cacheDir, pluginFileURL, pluginFileHash))

	files := map[string][]byte{"plugin.json": pluginContent}
	treeHash, err := fetch.CachePutDir(cacheDir, pluginFileURL, files)
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, "plugin:"+pluginFileURL, treeHash))

	baseURL := "https://example.com/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   fetch.FetchPolicy{Offline: true},
		OrgAllowlist:  []string{"https://example.com/"},
	})
	require.NoError(t, err)

	require.Len(t, h.Plugins, 1)
	assert.True(t, filepath.IsAbs(h.Plugins[0].Path))

	cachedPlugin := filepath.Join(h.Plugins[0].Path, "plugin.json")
	content, err := os.ReadFile(cachedPlugin)
	require.NoError(t, err)
	assert.Equal(t, pluginContent, content)

	assert.True(t, deps[len(deps)-1].CacheHit, "plugin should be cache hit")
	assert.Equal(t, "directory", deps[len(deps)-1].Type)
}

func TestLoadWithBase_URLBase_PluginOfflineCacheHit_LegacyMarkerKey(t *testing.T) {
	pluginContent := []byte(`{"name":"gopls-lsp"}`)

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseContent := []byte(`
agent: agents/triage.md
role: test
plugins:
  - plugins/gopls-lsp
`)
	hash := computeHash(baseContent)

	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/harness/triage.yaml", baseContent))

	agentRes := []byte("# triage agent")
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/agents/triage.md", agentRes))
	require.NoError(t, urlIndexPut(cacheDir, "https://example.com/agents/triage.md", fetch.ComputeSHA256(agentRes)))

	// An index written before the plugins key carried pi entries is keyed
	// on the marker file, not the directory: lookups must still hit it.
	pluginFileURL := "https://example.com/plugins/gopls-lsp/plugin.json"
	require.NoError(t, fetch.CachePut(cacheDir, pluginFileURL, pluginContent))
	pluginFileHash := fetch.ComputeSHA256(pluginContent)
	require.NoError(t, urlIndexPut(cacheDir, pluginFileURL, pluginFileHash))

	files := map[string][]byte{"plugin.json": pluginContent}
	treeHash, err := fetch.CachePutDir(cacheDir, pluginFileURL, files)
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, "plugin:"+pluginFileURL, treeHash))

	baseURL := "https://example.com/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   fetch.FetchPolicy{Offline: true},
		OrgAllowlist:  []string{"https://example.com/"},
	})
	require.NoError(t, err)

	require.Len(t, h.Plugins, 1)
	assert.True(t, filepath.IsAbs(h.Plugins[0].Path))

	cachedPlugin := filepath.Join(h.Plugins[0].Path, "plugin.json")
	content, err := os.ReadFile(cachedPlugin)
	require.NoError(t, err)
	assert.Equal(t, pluginContent, content)

	assert.True(t, deps[len(deps)-1].CacheHit, "plugin should be cache hit through the legacy key")
	assert.Equal(t, "https://example.com/plugins/gopls-lsp/", deps[len(deps)-1].URL, "the dependency is recorded under the new directory key")
	assert.Equal(t, "directory", deps[len(deps)-1].Type)
}

func TestLoadWithBase_SourceURL_Plugins(t *testing.T) {
	pluginContent := []byte(`{"name":"gopls-lsp"}`)

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	harnessContent := []byte(`
role: test
slug: test
agent: agents/triage.md
plugins:
  - plugins/gopls-lsp
`)

	pluginFileURL := "https://example.com/plugins/gopls-lsp/"
	require.NoError(t, fetch.CachePut(cacheDir, pluginFileURL, pluginContent))
	pluginFileHash := fetch.ComputeSHA256(pluginContent)
	require.NoError(t, urlIndexPut(cacheDir, pluginFileURL, pluginFileHash))

	files := map[string][]byte{"plugin.json": pluginContent}
	treeHash, err := fetch.CachePutDir(cacheDir, pluginFileURL, files)
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, "plugin:"+pluginFileURL, treeHash))

	agentRes := []byte("# triage agent")
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/agents/triage.md", agentRes))
	require.NoError(t, urlIndexPut(cacheDir, "https://example.com/agents/triage.md", fetch.ComputeSHA256(agentRes)))

	path := writeTestHarness(t, dir, "triage.yaml", string(harnessContent))

	sourceURL := "https://example.com/harness/triage.yaml"

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   fetch.FetchPolicy{Offline: true},
		OrgAllowlist:  []string{"https://example.com/"},
		SourceURL:     sourceURL,
	})
	require.NoError(t, err)

	require.Len(t, h.Plugins, 1)
	assert.True(t, filepath.IsAbs(h.Plugins[0].Path),
		"plugin should be resolved to cache path, got %s", h.Plugins[0].Path)

	cachedPlugin := filepath.Join(h.Plugins[0].Path, "plugin.json")
	content, err := os.ReadFile(cachedPlugin)
	require.NoError(t, err)
	assert.Equal(t, pluginContent, content)

	fieldNames := map[string]bool{}
	for _, d := range deps {
		fieldNames[d.Field] = true
	}
	assert.True(t, fieldNames["plugins[0]"], "should have plugin dep")
}

// Regression test for the bug where a harness fetched from a remote source
// (e.g. fullsend-ai/agents) had relative plugin paths that were not resolved
// against the source URL. ResolveRelativeTo would resolve them against the
// target repo's .fullsend dir (where the plugin doesn't exist), and
// ValidateFilesExist would fail with "no such file or directory".
func TestLoadWithBase_SourceURL_PluginPassesValidateFilesExist(t *testing.T) {
	pluginContent := []byte(`{"name":"gopls-lsp"}`)

	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	fullsendDir := filepath.Join(dir, "fullsend")
	require.NoError(t, os.MkdirAll(fullsendDir, 0o755))

	harnessContent := []byte(`
role: test
slug: test
agent: agents/triage.md
plugins:
  - plugins/gopls-lsp
`)

	pluginFileURL := "https://example.com/plugins/gopls-lsp/"
	require.NoError(t, fetch.CachePut(cacheDir, pluginFileURL, pluginContent))
	pluginFileHash := fetch.ComputeSHA256(pluginContent)
	require.NoError(t, urlIndexPut(cacheDir, pluginFileURL, pluginFileHash))

	files := map[string][]byte{"plugin.json": pluginContent}
	treeHash, err := fetch.CachePutDir(cacheDir, pluginFileURL, files)
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, "plugin:"+pluginFileURL, treeHash))

	agentRes := []byte("# triage agent")
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/agents/triage.md", agentRes))
	require.NoError(t, urlIndexPut(cacheDir, "https://example.com/agents/triage.md", fetch.ComputeSHA256(agentRes)))

	path := writeTestHarness(t, dir, "triage.yaml", string(harnessContent))

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   fetch.FetchPolicy{Offline: true},
		OrgAllowlist:  []string{"https://example.com/"},
		SourceURL:     "https://example.com/harness/triage.yaml",
	})
	require.NoError(t, err)

	// Simulate what run.go does: ResolveRelativeTo then ValidateFilesExist.
	// Without the fix, ResolveRelativeTo would resolve "plugins/gopls-lsp"
	// against fullsendDir (where it does not exist) and ValidateFilesExist
	// would fail. Policy is assigned after load so this test stays about
	// plugin resolution, not the sandbox-policy requirement.
	require.NoError(t, h.ResolveRelativeTo(fullsendDir))
	h.Policy = writeTestPolicy(t, fullsendDir)
	require.NoError(t, h.ValidateFilesExist(),
		"plugin path should have been resolved to a cache path, not left as a relative path")
}

func TestFetchBasePluginDir_FullDirectory(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	fetcher := fakeTreeFetcher(map[string][]byte{
		"plugin.json": []byte(`{"name":"gopls-lsp"}`),
		"bin/gopls":   []byte("#!/bin/sh\nexec gopls"),
	})

	baseURLDir := "https://raw.githubusercontent.com/fullsend-ai/agents/abc123/"
	pluginDirURL := baseURLDir + "plugins/gopls-lsp"
	pluginFileURL := pluginDirURL + "/"
	allowlist := []string{"https://raw.githubusercontent.com/fullsend-ai/agents/"}

	dep, localDir, err := fetchBasePluginDir(context.Background(), "plugins[0]",
		pluginDirURL, pluginFileURL, "plugins/gopls-lsp", "fullsend-ai/agents", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
		})
	require.NoError(t, err)

	assert.NotEmpty(t, localDir)
	assert.Equal(t, "directory", dep.Type)
	assert.Empty(t, dep.Warning)
	assert.False(t, dep.CacheHit)
	assert.Equal(t, "gopls-lsp", filepath.Base(localDir))

	pluginJSON, err := os.ReadFile(filepath.Join(localDir, "plugin.json"))
	require.NoError(t, err)
	assert.Equal(t, `{"name":"gopls-lsp"}`, string(pluginJSON))

	binGopls, err := os.ReadFile(filepath.Join(localDir, "bin", "gopls"))
	require.NoError(t, err)
	assert.Equal(t, "#!/bin/sh\nexec gopls", string(binGopls))

	info, err := os.Stat(filepath.Join(localDir, "bin", "gopls"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(),
		"plugin files should be chmod 0755")
}

func TestFetchBasePluginDir_NoPluginJSON(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	fetcher := fakeTreeFetcher(map[string][]byte{
		"bin/gopls": []byte("#!/bin/sh"),
	})

	baseURLDir := "https://raw.githubusercontent.com/org/repo/ref1/"
	pluginDirURL := baseURLDir + "plugins/gopls-lsp"
	pluginFileURL := pluginDirURL + "/"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	_, _, err := fetchBasePluginDir(context.Background(), "plugins[0]",
		pluginDirURL, pluginFileURL, "plugins/gopls-lsp", "org/repo", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a Claude plugin (no plugin.json or .claude-plugin/plugin.json) and not a pi extension")
}

func TestFetchBasePluginDir_FetchError(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	failFetcher := func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		return nil, fmt.Errorf("network timeout")
	}

	baseURLDir := "https://raw.githubusercontent.com/org/repo/ref1/"
	pluginDirURL := baseURLDir + "plugins/gopls-lsp"
	pluginFileURL := pluginDirURL + "/"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	_, _, err := fetchBasePluginDir(context.Background(), "plugins[0]",
		pluginDirURL, pluginFileURL, "plugins/gopls-lsp", "org/repo", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   failFetcher,
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fetching plugin directory")
	assert.Contains(t, err.Error(), "network timeout")
}

func TestFetchBasePlugin_AllowlistRejection(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	_, _, err := fetchBasePlugin(context.Background(), "plugins[0]",
		"https://raw.githubusercontent.com/org/repo/ref/",
		"plugins/gopls-lsp", []string{"https://raw.githubusercontent.com/other/"}, ComposeOpts{
			WorkspaceRoot: cacheDir,
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in allowed_remote_resources")
}

func TestFetchBasePlugin_FreshFetch(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	fetcher := fakeTreeFetcher(map[string][]byte{
		"plugin.json": []byte(`{"name":"gopls-lsp"}`),
	})

	dep, localDir, err := fetchBasePlugin(context.Background(), "plugins[0]",
		"https://raw.githubusercontent.com/org/repo/ref/",
		"plugins/gopls-lsp", []string{"https://raw.githubusercontent.com/org/repo/"}, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
		})
	require.NoError(t, err)
	assert.False(t, dep.CacheHit)
	assert.Equal(t, "directory", dep.Type)
	assert.FileExists(t, filepath.Join(localDir, "plugin.json"))
}

func TestFetchBasePlugin_FullCacheHit(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURLDir := "https://raw.githubusercontent.com/org/repo/ref/"
	pluginFileURL := baseURLDir + "plugins/gopls-lsp/"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	files := map[string][]byte{"plugin.json": []byte(`{"name":"gopls-lsp"}`)}
	treeHash, err := fetch.CachePutDir(cacheDir, pluginFileURL, files, fetch.DirCachePutOpts{FullListing: true})
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, pluginFileURL, treeHash))
	require.NoError(t, urlIndexPut(cacheDir, "plugin:"+pluginFileURL, treeHash))

	dep, localDir, err := fetchBasePlugin(context.Background(), "plugins[0]",
		baseURLDir, "plugins/gopls-lsp", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
		})
	require.NoError(t, err)
	assert.True(t, dep.CacheHit)
	assert.Equal(t, "directory", dep.Type)
	assert.FileExists(t, filepath.Join(localDir, "plugin.json"))
}

func TestFetchBasePlugin_StaleCacheInvalidation(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURLDir := "https://raw.githubusercontent.com/org/repo/ref/"
	pluginFileURL := baseURLDir + "plugins/gopls-lsp/"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	oldFiles := map[string][]byte{"plugin.json": []byte(`{"name":"old"}`)}
	oldHash, err := fetch.CachePutDir(cacheDir, pluginFileURL, oldFiles)
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, pluginFileURL, oldHash))
	require.NoError(t, urlIndexPut(cacheDir, "plugin:"+pluginFileURL, oldHash))

	fetcher := fakeTreeFetcher(map[string][]byte{
		"plugin.json": []byte(`{"name":"gopls-lsp"}`),
		"bin/gopls":   []byte("#!/bin/sh"),
	})

	dep, localDir, err := fetchBasePlugin(context.Background(), "plugins[0]",
		baseURLDir, "plugins/gopls-lsp", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
		})
	require.NoError(t, err)
	assert.False(t, dep.CacheHit, "stale cache should be bypassed")
	assert.FileExists(t, filepath.Join(localDir, "plugin.json"))
	assert.FileExists(t, filepath.Join(localDir, "bin", "gopls"))

	dep2, _, err := fetchBasePlugin(context.Background(), "plugins[0]",
		baseURLDir, "plugins/gopls-lsp", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
		})
	require.NoError(t, err)
	assert.True(t, dep2.CacheHit, "re-fetched entry should be cached")
}

func TestFetchBasePlugin_StaleCacheOfflineServesStale(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURLDir := "https://raw.githubusercontent.com/org/repo/ref/"
	pluginFileURL := baseURLDir + "plugins/gopls-lsp/"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	oldFiles := map[string][]byte{"plugin.json": []byte(`{"name":"old"}`)}
	oldHash, err := fetch.CachePutDir(cacheDir, pluginFileURL, oldFiles)
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, pluginFileURL, oldHash))
	require.NoError(t, urlIndexPut(cacheDir, "plugin:"+pluginFileURL, oldHash))

	dep, localDir, err := fetchBasePlugin(context.Background(), "plugins[0]",
		baseURLDir, "plugins/gopls-lsp", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			FetchPolicy:   fetch.FetchPolicy{Offline: true},
		})
	require.NoError(t, err)
	assert.True(t, dep.CacheHit)
	assert.FileExists(t, filepath.Join(localDir, "plugin.json"))
}

func TestFetchBasePlugin_StaleCacheTransientFallback(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURLDir := "https://raw.githubusercontent.com/org/repo/ref/"
	pluginFileURL := baseURLDir + "plugins/gopls-lsp/"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	oldFiles := map[string][]byte{"plugin.json": []byte(`{"name":"old"}`)}
	oldHash, err := fetch.CachePutDir(cacheDir, pluginFileURL, oldFiles)
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, pluginFileURL, oldHash))
	require.NoError(t, urlIndexPut(cacheDir, "plugin:"+pluginFileURL, oldHash))

	failFetcher := func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		return nil, &gitfetch.TransientError{Err: fmt.Errorf("connection refused")}
	}

	dep, localDir, err := fetchBasePlugin(context.Background(), "plugins[0]",
		baseURLDir, "plugins/gopls-lsp", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   failFetcher,
		})
	require.NoError(t, err)
	assert.True(t, dep.CacheHit)
	assert.Contains(t, dep.Warning, "using stale cached content")
	assert.Contains(t, dep.Warning, "connection refused")
	assert.FileExists(t, filepath.Join(localDir, "plugin.json"))
}

func TestFetchBasePlugin_StaleCacheNonTransientError(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseURLDir := "https://raw.githubusercontent.com/org/repo/ref/"
	pluginFileURL := baseURLDir + "plugins/gopls-lsp/"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	oldFiles := map[string][]byte{"plugin.json": []byte(`{"name":"old"}`)}
	oldHash, err := fetch.CachePutDir(cacheDir, pluginFileURL, oldFiles)
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, pluginFileURL, oldHash))
	require.NoError(t, urlIndexPut(cacheDir, "plugin:"+pluginFileURL, oldHash))

	failFetcher := func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		return nil, fmt.Errorf("authentication failed: 401 Unauthorized")
	}

	_, _, err = fetchBasePlugin(context.Background(), "plugins[0]",
		baseURLDir, "plugins/gopls-lsp", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   failFetcher,
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "authentication failed")
}

func TestFetchBasePlugin_OfflineNoCacheError(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	_, _, err := fetchBasePlugin(context.Background(), "plugins[0]",
		"https://raw.githubusercontent.com/org/repo/ref/",
		"plugins/gopls-lsp", []string{"https://raw.githubusercontent.com/org/repo/"}, ComposeOpts{
			WorkspaceRoot: cacheDir,
			FetchPolicy:   fetch.FetchPolicy{Offline: true},
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in cache and offline mode is enabled")
}

func TestFetchBasePlugin_PartialIndexHit_RefetchesViaTreeFetcher(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	pluginFileURL := "https://raw.githubusercontent.com/org/repo/ref/plugins/gopls-lsp/plugin.json"
	content := []byte(`{"name":"gopls-lsp"}`)
	require.NoError(t, fetch.CachePut(cacheDir, pluginFileURL, content))
	fileHash := fetch.ComputeSHA256(content)
	require.NoError(t, urlIndexPut(cacheDir, pluginFileURL, fileHash))
	// Deliberately omit the "plugin:" tree hash entry to trigger partial index hit

	fetcher := fakeTreeFetcher(map[string][]byte{"plugin.json": content})

	dep, _, err := fetchBasePlugin(context.Background(), "plugins[0]",
		"https://raw.githubusercontent.com/org/repo/ref/",
		"plugins/gopls-lsp", []string{"https://raw.githubusercontent.com/org/repo/"}, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
		})
	require.NoError(t, err)
	assert.False(t, dep.CacheHit)
}

func TestResolveBasePlugins_InvalidBaseURL(t *testing.T) {
	base := &Harness{Plugins: []PluginSpec{{Path: "plugins/test"}}}
	_, err := resolveBasePlugins(context.Background(), base, "", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot determine directory")
}

func TestResolveBasePlugins_PathTraversal(t *testing.T) {
	base := &Harness{Plugins: []PluginSpec{{Path: "../../../etc/shadow"}}}
	_, err := resolveBasePlugins(context.Background(), base,
		"https://raw.githubusercontent.com/org/repo/ref/harness/triage.yaml",
		[]string{"https://raw.githubusercontent.com/org/repo/"}, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "path traversal")
}

func TestResolveBasePlugins_InvalidBasename(t *testing.T) {
	base := &Harness{Plugins: []PluginSpec{{Path: "plugins/bad name"}}}
	_, err := resolveBasePlugins(context.Background(), base,
		"https://raw.githubusercontent.com/org/repo/ref/harness/triage.yaml",
		[]string{"https://raw.githubusercontent.com/org/repo/"}, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "valid plugin basename")
}

func TestResolveBasePlugins_SkipsEmptyURLAndCache(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	base := &Harness{Plugins: []PluginSpec{
		{Path: ""},
		{Path: "https://example.com/plugin"},
		{Path: filepath.Join(cacheDir, ".fullsend-cache/sha256/abc/my-plugin")},
	}}
	deps, err := resolveBasePlugins(context.Background(), base,
		"https://raw.githubusercontent.com/org/repo/ref/harness/triage.yaml",
		nil, ComposeOpts{WorkspaceRoot: cacheDir})
	require.NoError(t, err)
	assert.Empty(t, deps, "empty, URL, and cache paths should be skipped")
}

func TestFetchBasePluginDir_NarrowAllowlist(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	fetcher := fakeTreeFetcher(map[string][]byte{
		"plugin.json": []byte(`{"name":"gopls-lsp"}`),
	})

	narrowAllowlist := []string{
		"https://raw.githubusercontent.com/org/repo/ref1/plugins/gopls-lsp/plugin.json",
	}

	_, _, err := fetchBasePluginDir(context.Background(), "plugins[0]",
		"https://raw.githubusercontent.com/org/repo/ref1/plugins/gopls-lsp",
		"https://raw.githubusercontent.com/org/repo/ref1/plugins/gopls-lsp/plugin.json",
		"plugins/gopls-lsp", "org/repo", narrowAllowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "plugin directory URL")
	assert.Contains(t, err.Error(), "not in allowed_remote_resources")
}

func TestFetchBasePluginDir_FetchErrorWithToken(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	failFetcher := func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		return nil, fmt.Errorf("git fetch failed")
	}

	baseURLDir := "https://raw.githubusercontent.com/org/repo/ref1/"
	pluginDirURL := baseURLDir + "plugins/gopls-lsp"
	pluginFileURL := pluginDirURL + "/"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	_, _, err := fetchBasePluginDir(context.Background(), "plugins[0]",
		pluginDirURL, pluginFileURL, "plugins/gopls-lsp", "org/repo", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   failFetcher,
			GitToken:      "ghp_test123",
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fetching plugin directory")
	assert.NotContains(t, err.Error(), "hint:")
}

func TestFetchBasePluginDir_FetchErrorNoToken(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	failFetcher := func(_ context.Context, _, _, _, _ string) (map[string][]byte, error) {
		return nil, fmt.Errorf("git fetch failed")
	}

	baseURLDir := "https://raw.githubusercontent.com/org/repo/ref1/"
	pluginDirURL := baseURLDir + "plugins/gopls-lsp"
	pluginFileURL := pluginDirURL + "/"
	allowlist := []string{"https://raw.githubusercontent.com/org/repo/"}

	_, _, err := fetchBasePluginDir(context.Background(), "plugins[0]",
		pluginDirURL, pluginFileURL, "plugins/gopls-lsp", "org/repo", allowlist, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   failFetcher,
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hint:")
}

func TestLoadWithBase_SourceURL_PluginPathTraversal(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	// Pre-populate agent in cache so resolveBaseResources succeeds
	agentRes := []byte("# triage agent")
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/agents/triage.md", agentRes))
	require.NoError(t, urlIndexPut(cacheDir, "https://example.com/agents/triage.md", fetch.ComputeSHA256(agentRes)))

	path := writeTestHarness(t, dir, "triage.yaml", `
role: test
slug: test
agent: agents/triage.md
plugins:
  - ../../../etc/shadow
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   fetch.FetchPolicy{Offline: true},
		SourceURL:     "https://example.com/harness/triage.yaml",
		OrgAllowlist:  []string{"https://example.com/"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resolving URL-sourced plugins")
}

func TestLoadWithBase_URLBase_PluginPathTraversalAfterMerge(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseContent := []byte(`
agent: agents/remote.md
role: test
`)
	hash := computeHash(baseContent)

	// Pre-populate agent + base in cache
	agentRes := []byte("# test agent")
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/base.yaml", baseContent))
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/agents/remote.md", agentRes))
	require.NoError(t, urlIndexPut(cacheDir, "https://example.com/agents/remote.md", fetch.ComputeSHA256(agentRes)))

	baseURL := "https://example.com/base.yaml#sha256=" + hash

	// The child harness is loaded from a SourceURL and has a path-traversal plugin.
	// The base is clean, but after merge, the child's plugin remains.
	// resolveBasePlugins is called on the merged harness with the SourceURL.
	path := writeTestHarness(t, dir, "child.yaml", `
base: `+baseURL+`
plugins:
  - ../../../etc/shadow
`)

	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   fetch.FetchPolicy{Offline: true},
		OrgAllowlist:  []string{"https://example.com/"},
		SourceURL:     "https://example.com/harness/child.yaml",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resolving URL-sourced plugins after base composition")
}

func TestChmodPluginDir_NonexistentSymlink(t *testing.T) {
	err := ChmodPluginDir(filepath.Join(t.TempDir(), "nonexistent-link"))
	require.Error(t, err)
}

func TestLoadWithBase_URLBase_PluginInChainedBase(t *testing.T) {
	pluginContent := []byte(`{"name":"gopls-lsp"}`)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	grandparentContent := []byte(`
agent: agents/grandparent.md
role: test
model: opus
plugins:
  - plugins/gopls-lsp
`)
	grandparentHash := computeHash(grandparentContent)

	parentContent := []byte(`
agent: agents/parent.md
role: test
base: https://example.com/grandparent.yaml#sha256=` + grandparentHash + `
`)
	parentHash := computeHash(parentContent)

	// Pre-populate cache: parent harness
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/parent.yaml", parentContent))
	// Pre-populate cache: grandparent harness
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/grandparent.yaml", grandparentContent))
	// Pre-populate cache: agent resources
	agentRes := []byte("# test agent")
	for _, agentURL := range []string{
		"https://example.com/agents/grandparent.md",
		"https://example.com/agents/parent.md",
	} {
		require.NoError(t, fetch.CachePut(cacheDir, agentURL, agentRes))
		require.NoError(t, urlIndexPut(cacheDir, agentURL, fetch.ComputeSHA256(agentRes)))
	}
	// Pre-populate cache: plugin directory
	pluginFileURL := "https://example.com/plugins/gopls-lsp/"
	require.NoError(t, fetch.CachePut(cacheDir, pluginFileURL, pluginContent))
	pluginFileHash := fetch.ComputeSHA256(pluginContent)
	require.NoError(t, urlIndexPut(cacheDir, pluginFileURL, pluginFileHash))
	files := map[string][]byte{"plugin.json": pluginContent}
	treeHash, err := fetch.CachePutDir(cacheDir, pluginFileURL, files, fetch.DirCachePutOpts{FullListing: true})
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, "plugin:"+pluginFileURL, treeHash))

	baseURL := "https://example.com/parent.yaml#sha256=" + parentHash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   fetch.FetchPolicy{Offline: true},
		OrgAllowlist:  []string{"https://example.com/"},
	})
	require.NoError(t, err)

	assert.Equal(t, "agents/child.md", h.Agent)
	assert.Equal(t, "opus", h.Model)

	require.Len(t, h.Plugins, 1)
	assert.True(t, filepath.IsAbs(h.Plugins[0].Path),
		"plugin should be resolved to cache path, got %s", h.Plugins[0].Path)

	pluginJSON, err := os.ReadFile(filepath.Join(h.Plugins[0].Path, "plugin.json"))
	require.NoError(t, err)
	assert.Equal(t, pluginContent, pluginJSON)

	var foundPlugin bool
	for _, d := range deps {
		if d.Field == "plugins[0]" {
			foundPlugin = true
			assert.Equal(t, "directory", d.Type)
		}
	}
	assert.True(t, foundPlugin, "should have plugin dependency")
}

func TestLoadWithBase_OverlayConcatBothHaveOverlays(t *testing.T) {
	dir := t.TempDir()

	// With merge-all-matching, all matching overlays are merged in order.
	// Base overlays come first in the concatenated list; child appended after.
	// Both matching entries are merged — child entries override base entries
	// for the same fields, following the child-overrides-base convention.
	baseContent := `
agent: agents/test.md
role: fix
overlays:
- when: 'event.source.system == "github"'
  pre_script: scripts/base-gh.sh
- when: 'event.source.system == "jira"'
  pre_script: scripts/base-jira.sh
`
	childContent := `
base: base.yaml
overlays:
- when: 'event.source.system == "github"'
  pre_script: scripts/child-gh.sh
  post_script: scripts/child-post.sh
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "base.yaml"), []byte(baseContent), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "child.yaml"), []byte(childContent), 0o644))

	h, _, err := LoadWithBase(context.Background(), filepath.Join(dir, "child.yaml"), ComposeOpts{
		WorkspaceRoot: dir,
		Event:         map[string]any{"source": map[string]any{"system": "github"}},
	})
	require.NoError(t, err)
	// Both base and child overlays match; child comes later and overrides
	assert.Equal(t, "scripts/child-gh.sh", h.PreScript)
	// Child overlay's post_script is also applied
	assert.Equal(t, "scripts/child-post.sh", h.PostScript)
}

func TestLoadWithBase_OverlayConcatOnlyBaseHasOverlays(t *testing.T) {
	dir := t.TempDir()

	baseContent := `
agent: agents/test.md
role: fix
overlays:
- when: 'event.source.system == "github"'
  pre_script: scripts/gh.sh
`
	childContent := `
base: base.yaml
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "base.yaml"), []byte(baseContent), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "child.yaml"), []byte(childContent), 0o644))

	h, _, err := LoadWithBase(context.Background(), filepath.Join(dir, "child.yaml"), ComposeOpts{
		WorkspaceRoot: dir,
		Event:         map[string]any{"source": map[string]any{"system": "github"}},
	})
	require.NoError(t, err)
	assert.Equal(t, "scripts/gh.sh", h.PreScript)
}

func TestLoadWithBase_OverlayConcatOnlyChildHasOverlays(t *testing.T) {
	dir := t.TempDir()

	baseContent := `
agent: agents/test.md
role: fix
pre_script: scripts/base.sh
`
	childContent := `
base: base.yaml
overlays:
- when: 'event.source.system == "github"'
  pre_script: scripts/child-gh.sh
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "base.yaml"), []byte(baseContent), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "child.yaml"), []byte(childContent), 0o644))

	h, _, err := LoadWithBase(context.Background(), filepath.Join(dir, "child.yaml"), ComposeOpts{
		WorkspaceRoot: dir,
		Event:         map[string]any{"source": map[string]any{"system": "github"}},
	})
	require.NoError(t, err)
	assert.Equal(t, "scripts/child-gh.sh", h.PreScript)
}

func TestLoadWithBase_OverlayResolution(t *testing.T) {
	dir := t.TempDir()

	baseContent := `
agent: agents/test.md
role: fix
pre_script: scripts/base.sh
`
	childContent := `
base: base.yaml
overlays:
- when: 'event.source.system == "github"'
  pre_script: scripts/gh.sh
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "base.yaml"), []byte(baseContent), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "child.yaml"), []byte(childContent), 0o644))

	h, _, err := LoadWithBase(context.Background(), filepath.Join(dir, "child.yaml"), ComposeOpts{
		WorkspaceRoot: dir,
		Event:         map[string]any{"source": map[string]any{"system": "github"}},
	})
	require.NoError(t, err)
	assert.Equal(t, "scripts/gh.sh", h.PreScript)
	assert.Nil(t, h.Overlays)
}

func TestLoadWithBase_URLBase_OverlayScriptsFetched(t *testing.T) {
	overlayPre := []byte("#!/bin/bash\necho overlay-pre")
	overlayPost := []byte("#!/bin/bash\necho overlay-post")

	baseContent := []byte(`
agent: agents/triage.md
role: test
overlays:
- when: 'runtime.forge == "github"'
  pre_script: scripts/overlay-pre.sh
  post_script: scripts/overlay-post.sh
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/scripts/overlay-pre.sh":  overlayPre,
		"/scripts/overlay-post.sh": overlayPost,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
		ForgePlatform: "github",
		Event:         map[string]any{},
	})
	require.NoError(t, err)

	// After overlay resolution, scripts are promoted to top level
	assert.True(t, filepath.IsAbs(h.PreScript))
	assert.True(t, filepath.IsAbs(h.PostScript))

	preContent, err := os.ReadFile(h.PreScript)
	require.NoError(t, err)
	assert.Equal(t, overlayPre, preContent)

	postContent, err := os.ReadFile(h.PostScript)
	require.NoError(t, err)
	assert.Equal(t, overlayPost, postContent)

	// Should have deps for: base, overlay pre_script, overlay post_script, agent
	var overlayDeps int
	for _, d := range deps {
		if strings.HasPrefix(d.Field, "overlays[") {
			overlayDeps++
		}
	}
	assert.GreaterOrEqual(t, overlayDeps, 2, "expected at least 2 overlay script deps")
}

func TestLoadWithBase_URLBase_OverlayPolicyFetched(t *testing.T) {
	policyContent := []byte("# test policy")

	baseContent := []byte(`
agent: agents/triage.md
role: test
overlays:
- when: 'runtime.forge == "github"'
  policy: policies/overlay-sandbox.yaml
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/policies/overlay-sandbox.yaml": policyContent,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
		ForgePlatform: "github",
		Event:         map[string]any{},
	})
	require.NoError(t, err)

	// After overlay resolution, policy is promoted to top level
	assert.True(t, filepath.IsAbs(h.Policy))

	var foundPolicyDep bool
	for _, d := range deps {
		if strings.HasPrefix(d.Field, "overlays[") && strings.HasSuffix(d.Field, ".policy") {
			foundPolicyDep = true
		}
	}
	assert.True(t, foundPolicyDep, "expected overlay policy dep")
}

func TestLoadWithBase_URLBase_OverlaySkillsFetchedFromBase(t *testing.T) {
	skillContent := []byte("# Overlay skill\nThis is an overlay-specific skill.")

	baseContent := []byte(`
agent: agents/triage.md
role: test
overlays:
- when: 'runtime.forge == "github"'
  skills:
    - skills/overlay-skill
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/skills/overlay-skill/SKILL.md": skillContent,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
base: `+baseURL+`
allowed_remote_resources:
  - `+server.URL+`/
`)

	// The test server URL is not a raw.githubusercontent.com URL, so skill
	// directory resolution errors out (same as TestLoadWithBase_URLBase_ForgeSkillsFetchedFromBase).
	// This confirms resolveBaseResources now iterates overlay-level skills.
	_, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
		ForgePlatform: "github",
		Event:         map[string]any{},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a raw.githubusercontent.com URL")
	assert.Contains(t, err.Error(), "overlays[0].skills[0]")
}

func TestLoadWithBase_URLBase_OverlayProvidersFetched(t *testing.T) {
	providerContent := []byte("name: test-provider\ntype: openai")

	baseContent := []byte(`
agent: agents/triage.md
role: test
overlays:
- when: 'runtime.forge == "github"'
  providers:
    - providers/overlay-provider.yaml
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/providers/overlay-provider.yaml": providerContent,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
		ForgePlatform: "github",
		Event:         map[string]any{},
	})
	require.NoError(t, err)

	// After overlay resolution, providers are merged to top level
	assert.GreaterOrEqual(t, len(h.Providers), 1, "expected at least 1 provider after overlay resolution")

	var foundProviderDep bool
	for _, d := range deps {
		if strings.HasPrefix(d.Field, "overlays[") && strings.Contains(d.Field, ".providers[") {
			foundProviderDep = true
		}
	}
	assert.True(t, foundProviderDep, "expected overlay provider dep")
}

func TestLoadWithBase_URLBase_OverlayHostFilesFetched(t *testing.T) {
	envContent := []byte("KEY=value")

	baseContent := []byte(`
agent: agents/triage.md
role: test
overlays:
- when: 'runtime.forge == "github"'
  host_files:
    - src: env/overlay.env
      dest: /tmp/run/secrets/overlay.env
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/env/overlay.env": envContent,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
		ForgePlatform: "github",
		Event:         map[string]any{},
	})
	require.NoError(t, err)

	// After overlay resolution, host files are merged to top level
	assert.GreaterOrEqual(t, len(h.HostFiles), 1, "expected at least 1 host file after overlay resolution")

	var foundHostFileDep bool
	for _, d := range deps {
		if strings.HasPrefix(d.Field, "overlays[") && strings.Contains(d.Field, ".host_files[") {
			foundHostFileDep = true
		}
	}
	assert.True(t, foundHostFileDep, "expected overlay host file dep")
}

func TestLoadWithBase_URLBase_OverlayProfilesFetched(t *testing.T) {
	profileContent := []byte("id: test-profile\nshell: bash")

	baseContent := []byte(`
agent: agents/triage.md
role: test
overlays:
- when: 'runtime.forge == "github"'
  openshell:
    profiles:
      - profiles/overlay-profile.yaml
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/profiles/overlay-profile.yaml": profileContent,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
		ForgePlatform: "github",
		Event:         map[string]any{},
	})
	require.NoError(t, err)

	// After overlay resolution, profiles are merged to top level
	assert.NotNil(t, h.OpenShell, "expected openshell config after overlay resolution")
	if h.OpenShell != nil {
		assert.GreaterOrEqual(t, len(h.OpenShell.Profiles), 1, "expected at least 1 profile after overlay resolution")
	}
}

func TestLoadWithBase_URLBase_OverlayValidationLoopFetched(t *testing.T) {
	valScript := []byte("#!/bin/bash\necho validate")

	baseContent := []byte(`
agent: agents/triage.md
role: test
overlays:
- when: 'runtime.forge == "github"'
  validation_loop:
    script: scripts/overlay-validate.sh
`)

	server, policy := setupScriptTestServer(t, baseContent, map[string][]byte{
		"/scripts/overlay-validate.sh": valScript,
	})

	hash := computeHash(baseContent)
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	baseURL := server.URL + "/harness/triage.yaml#sha256=" + hash

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: `+baseURL+`
`)

	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{server.URL + "/"},
		ForgePlatform: "github",
		Event:         map[string]any{},
	})
	require.NoError(t, err)

	// After overlay resolution, validation loop is promoted to top level
	require.NotNil(t, h.ValidationLoop)
	assert.True(t, filepath.IsAbs(h.ValidationLoop.Script))

	var foundValDep bool
	for _, d := range deps {
		if strings.HasPrefix(d.Field, "overlays[") && strings.Contains(d.Field, "validation_loop") {
			foundValDep = true
		}
	}
	assert.True(t, foundValDep, "expected overlay validation_loop dep")
}

func TestLoadWithBase_PluginsConcatWithOptions(t *testing.T) {
	dir := t.TempDir()
	writeTestHarness(t, dir, "base.yaml", `
agent: agents/base.md
role: test
plugins:
  - extensions/from-base
`)
	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: base.yaml
plugins:
  - path: extensions/from-child
    env:
      CHILD_FLAG: "1"
    pi:
      args: ["--fff-mode", "x"]
`)
	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)
	require.Len(t, h.Plugins, 2, "base + child, base first")
	assert.Equal(t, "extensions/from-base", h.Plugins[0].Path)
	assert.Equal(t, "extensions/from-child", h.Plugins[1].Path)
	assert.Equal(t, []string{"--fff-mode", "x"}, h.Plugins[1].PiArgs())
	assert.Equal(t, map[string]string{"CHILD_FLAG": "1"}, h.Plugins[1].Env)

	// A child without plugins inherits the base list; a base without
	// plugins leaves the child's untouched.
	path = writeTestHarness(t, dir, "child2.yaml", "agent: agents/child.md\nrole: test\nbase: base.yaml\n")
	h, _, err = LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)
	assert.Equal(t, []PluginSpec{{Path: "extensions/from-base"}}, h.Plugins)

	writeTestHarness(t, dir, "bare-base.yaml", "agent: agents/base.md\nrole: test\n")
	path = writeTestHarness(t, dir, "child3.yaml", `
agent: agents/child.md
role: test
base: bare-base.yaml
plugins:
  - extensions/from-child
`)
	h, _, err = LoadWithBase(context.Background(), path, ComposeOpts{})
	require.NoError(t, err)
	assert.Equal(t, []PluginSpec{{Path: "extensions/from-child"}}, h.Plugins)
}

func TestFetchBasePlugin_PiFormat_FreshFetch(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "cache")
	fetcher := fakeTreeFetcher(map[string][]byte{
		"index.js":  []byte("export default function () {}"),
		"lib/x.js":  []byte("//"),
		"README.md": []byte("# ext"),
	})
	dep, localDir, err := fetchBasePlugin(context.Background(), "plugins[0]",
		"https://raw.githubusercontent.com/org/repo/ref/",
		"extensions/go-diagnostics", []string{"https://raw.githubusercontent.com/org/repo/"}, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
		})
	require.NoError(t, err)
	assert.False(t, dep.CacheHit)
	assert.Equal(t, "directory", dep.Type)
	assert.Equal(t, "plugins[0]", dep.Field)
	assert.Equal(t, "https://raw.githubusercontent.com/org/repo/ref/extensions/go-diagnostics/", dep.URL)
	assert.Equal(t, "go-diagnostics", filepath.Base(localDir))
	assert.FileExists(t, filepath.Join(localDir, "index.js"))
	assert.FileExists(t, filepath.Join(localDir, "lib", "x.js"))

	// The fetched tree passes the same loadability rule as a local dir.
	h := &Harness{Agent: filepath.Join(localDir, "index.js"), Policy: writeTestPolicy(t, t.TempDir()), Plugins: []PluginSpec{{Path: localDir}}}
	require.NoError(t, h.ValidateFilesExist())

	// Second call is a full cache hit.
	dep, localDir2, err := fetchBasePlugin(context.Background(), "plugins[0]",
		"https://raw.githubusercontent.com/org/repo/ref/",
		"extensions/go-diagnostics", []string{"https://raw.githubusercontent.com/org/repo/"}, ComposeOpts{
			WorkspaceRoot: cacheDir,
		})
	require.NoError(t, err)
	assert.True(t, dep.CacheHit)
	assert.Equal(t, localDir, localDir2)
}

func TestFetchBasePlugin_PiFormat_NotLoadable(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "cache")
	fetcher := fakeTreeFetcher(map[string][]byte{
		"README.md":   []byte("# ext"),
		"src/main.js": []byte("//"),
	})
	_, _, err := fetchBasePlugin(context.Background(), "plugins[0]",
		"https://raw.githubusercontent.com/org/repo/ref/",
		"extensions/broken", []string{"https://raw.githubusercontent.com/org/repo/"}, ComposeOpts{
			WorkspaceRoot: cacheDir,
			TreeFetcher:   fetcher,
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pi would fail to load it")
}

func TestFetchBasePlugin_PiFormat_AllowlistAndOffline(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "cache")
	_, _, err := fetchBasePlugin(context.Background(), "plugins[0]",
		"https://raw.githubusercontent.com/org/repo/ref/",
		"extensions/x", []string{"https://raw.githubusercontent.com/other/"}, ComposeOpts{WorkspaceRoot: cacheDir})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in allowed_remote_resources")

	_, _, err = fetchBasePlugin(context.Background(), "plugins[0]",
		"https://raw.githubusercontent.com/org/repo/ref/",
		"extensions/x", []string{"https://raw.githubusercontent.com/org/repo/"}, ComposeOpts{
			WorkspaceRoot: cacheDir, FetchPolicy: fetch.FetchPolicy{Offline: true},
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "offline mode")
}

func TestResolveBasePlugins_PiFormatValidation(t *testing.T) {
	baseURL := "https://raw.githubusercontent.com/org/repo/ref/harness/triage.yaml"
	allow := []string{"https://raw.githubusercontent.com/org/repo/"}

	_, err := resolveBasePlugins(context.Background(), &Harness{Plugins: []PluginSpec{{Path: "extensions/x"}}}, "", nil, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot determine directory")

	_, err = resolveBasePlugins(context.Background(), &Harness{Plugins: []PluginSpec{{Path: "../../etc"}}}, baseURL, allow, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "path traversal")

	_, err = resolveBasePlugins(context.Background(), &Harness{Plugins: []PluginSpec{{Path: "/abs/ext"}}}, baseURL, allow, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not an absolute path")

	_, err = resolveBasePlugins(context.Background(), &Harness{Plugins: []PluginSpec{{Path: "extensions/bad name"}}}, baseURL, allow, ComposeOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "valid plugin basename")

	// Empty and already-cached entries are skipped; no plugins is a no-op.
	cacheDir := filepath.Join(t.TempDir(), "cache")
	base := &Harness{Plugins: []PluginSpec{
		{Path: ""},
		{Path: filepath.Join(cacheDir, ".fullsend-cache/sha256/abc/my-ext")},
	}}
	deps, err := resolveBasePlugins(context.Background(), base, baseURL, nil, ComposeOpts{WorkspaceRoot: cacheDir})
	require.NoError(t, err)
	assert.Empty(t, deps)
	deps, err = resolveBasePlugins(context.Background(), &Harness{}, "", nil, ComposeOpts{})
	require.NoError(t, err)
	assert.Empty(t, deps)
}

// seedPluginTreeCache pre-populates the content-addressed cache and URL
// index the way a prior online fetch would have, so LoadWithBase can run
// offline against it. The key is the directory URL: a plugin entry has no
// one marker file since pi extensions joined the key.
func seedPluginTreeCache(t *testing.T, cacheDir, dirURL string, files map[string][]byte) {
	t.Helper()
	treeHash, err := fetch.CachePutDir(cacheDir, dirURL, files, fetch.DirCachePutOpts{FullListing: true})
	require.NoError(t, err)
	require.NoError(t, urlIndexPut(cacheDir, dirURL, treeHash))
	require.NoError(t, urlIndexPut(cacheDir, "plugin:"+dirURL, treeHash))
}

func TestLoadWithBase_URLBase_PiPluginOfflineCacheHit(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")

	baseContent := []byte(`
agent: agents/triage.md
role: test
plugins:
  - path: extensions/go-diagnostics
    pi:
      args: ["--strict"]
`)
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/harness/triage.yaml", baseContent))
	agentRes := []byte("# triage agent")
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/agents/triage.md", agentRes))
	require.NoError(t, urlIndexPut(cacheDir, "https://example.com/agents/triage.md", fetch.ComputeSHA256(agentRes)))
	extFiles := map[string][]byte{"index.js": []byte("export default function () {}")}
	seedPluginTreeCache(t, cacheDir, "https://example.com/extensions/go-diagnostics/", extFiles)

	path := writeTestHarness(t, dir, "child.yaml", `
agent: agents/child.md
role: test
base: https://example.com/harness/triage.yaml#sha256=`+computeHash(baseContent)+`
plugins:
  - extensions/local-child
`)
	h, deps, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   fetch.FetchPolicy{Offline: true},
		OrgAllowlist:  []string{"https://example.com/"},
	})
	require.NoError(t, err)
	require.Len(t, h.Plugins, 2)
	assert.True(t, filepath.IsAbs(h.Plugins[0].Path), "base extension resolved to a cache path: %s", h.Plugins[0].Path)
	assert.Equal(t, "go-diagnostics", filepath.Base(h.Plugins[0].Path))
	assert.Equal(t, []string{"--strict"}, h.Plugins[0].PiArgs(), "pi args survive the cache rewrite")
	assert.Equal(t, "extensions/local-child", h.Plugins[1].Path, "child's local entry is left for ResolveRelativeTo")
	content, err := os.ReadFile(filepath.Join(h.Plugins[0].Path, "index.js"))
	require.NoError(t, err)
	assert.Equal(t, extFiles["index.js"], content)

	var pluginDep *Dependency
	for i := range deps {
		if deps[i].Field == "plugins[0]" {
			pluginDep = &deps[i]
		}
	}
	require.NotNil(t, pluginDep, "extension recorded as a dependency: %+v", deps)
	assert.True(t, pluginDep.CacheHit)
	assert.Equal(t, "directory", pluginDep.Type)
}

func TestLoadWithBase_SourceURL_PiPlugins(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	fullsendDir := filepath.Join(dir, "fullsend")
	require.NoError(t, os.MkdirAll(fullsendDir, 0o755))

	agentRes := []byte("# triage agent")
	require.NoError(t, fetch.CachePut(cacheDir, "https://example.com/agents/triage.md", agentRes))
	require.NoError(t, urlIndexPut(cacheDir, "https://example.com/agents/triage.md", fetch.ComputeSHA256(agentRes)))
	seedPluginTreeCache(t, cacheDir, "https://example.com/extensions/go-diagnostics/", map[string][]byte{"index.ts": []byte("//")})

	path := writeTestHarness(t, dir, "triage.yaml", `
role: test
slug: test
agent: agents/triage.md
plugins:
  - extensions/go-diagnostics
`)
	h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{
		WorkspaceRoot: cacheDir,
		FetchPolicy:   fetch.FetchPolicy{Offline: true},
		OrgAllowlist:  []string{"https://example.com/"},
		SourceURL:     "https://example.com/harness/triage.yaml",
	})
	require.NoError(t, err)
	require.Len(t, h.Plugins, 1)
	assert.True(t, filepath.IsAbs(h.Plugins[0].Path))

	// Same flow as run.go: the cache path must survive ResolveRelativeTo and
	// pass ValidateFilesExist, rather than being re-rooted under fullsendDir.
	require.NoError(t, h.ResolveRelativeTo(fullsendDir))
	h.Policy = writeTestPolicy(t, fullsendDir)
	require.NoError(t, h.ValidateFilesExist())
}

// TestFetchBaseSkillDir_ConfiguredGitHubHost verifies that a skill directory
// URL served by the configured GitHub host (GitHub Enterprise Server) is
// parsed and cloned from that host (#9037), and is refused when the host is
// not configured.
func TestFetchBaseSkillDir_ConfiguredGitHubHost(t *testing.T) {
	skillDirURL := "https://ghe.example.com/org/repo/raw/abc123/skills/triage"
	skillFileURL := skillDirURL + "/SKILL.md"
	allowlist := []string{"https://ghe.example.com/org/repo/"}

	var gotCloneURL, gotPath, gotRef string
	fetcher := func(_ context.Context, cloneURL, path, ref, _ string) (map[string][]byte, error) {
		gotCloneURL, gotPath, gotRef = cloneURL, path, ref
		return map[string][]byte{"SKILL.md": []byte("---\nname: triage\n---\n")}, nil
	}

	_, _, err := fetchBaseSkillDir(context.Background(), "skills", skillDirURL, skillFileURL,
		"skills/triage", "matched", allowlist, ComposeOpts{
			WorkspaceRoot: t.TempDir(),
			TreeFetcher:   fetcher,
		})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a raw.githubusercontent.com URL")

	_, _, err = fetchBaseSkillDir(context.Background(), "skills", skillDirURL, skillFileURL,
		"skills/triage", "matched", allowlist, ComposeOpts{
			WorkspaceRoot: t.TempDir(),
			TreeFetcher:   fetcher,
			GitHubURL:     "https://ghe.example.com",
		})
	require.NoError(t, err)
	assert.Equal(t, "https://ghe.example.com/org/repo.git", gotCloneURL)
	assert.Equal(t, "skills/triage", gotPath)
	assert.Equal(t, "abc123", gotRef)
}
