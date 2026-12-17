package harness

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveForge_ScalarOverride(t *testing.T) {
	h := &Harness{
		Agent:      "agents/test.md",
		PreScript:  "scripts/pre-common.sh",
		PostScript: "scripts/post-common.sh",
		Forge: map[string]*ForgeConfig{
			"github": {
				PreScript:  "scripts/pre-gh.sh",
				PostScript: "scripts/post-gh.sh",
			},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Equal(t, "scripts/pre-gh.sh", h.PreScript)
	assert.Equal(t, "scripts/post-gh.sh", h.PostScript)
}

func TestResolveForge_ScalarNoOverrideWhenEmpty(t *testing.T) {
	h := &Harness{
		Agent:      "agents/test.md",
		PreScript:  "scripts/pre-common.sh",
		PostScript: "scripts/post-common.sh",
		Forge: map[string]*ForgeConfig{
			"github": {},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Equal(t, "scripts/pre-common.sh", h.PreScript)
	assert.Equal(t, "scripts/post-common.sh", h.PostScript)
}

func TestResolveForge_PolicyOverride(t *testing.T) {
	h := &Harness{
		Agent:  "agents/test.md",
		Policy: "policies/default.yaml",
		Forge: map[string]*ForgeConfig{
			"gitlab": {Policy: "policies/gitlab.yaml"},
		},
	}

	require.NoError(t, h.ResolveForge("gitlab"))
	assert.Equal(t, "policies/gitlab.yaml", h.Policy)
}

func TestResolveForge_PolicyNotOverriddenWhenEmpty(t *testing.T) {
	h := &Harness{
		Agent:  "agents/test.md",
		Policy: "policies/default.yaml",
		Forge: map[string]*ForgeConfig{
			"github": {},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Equal(t, "policies/default.yaml", h.Policy)
}

// TestResolveForge_PreflightCheckNotSettableFromForgeConfig pins the
// compose/forge merge-function invariant (docs/contributing/harness-composition.md,
// ADR 0129 Decision 4) on the forge side for the top-level preflight_check:
// ForgeConfig has no preflight field, so mergeForgeConfig — the single merge
// every forge.<platform> and overlay value flows through — cannot set or
// change Harness.PreflightCheck. The invariant is preserved by omission:
// the documented pairing of compose and forge merge functions applies to
// fields present in both functions, and preflight_check is present in
// neither.
//
// Go structs make "field absent" a compile-level guarantee — there is no
// fc.PreflightCheck to read — so the runtime assertions below characterize
// the omission rather than create it: each subtest first proves the forge
// merge demonstrably ran (its mergeable fields apply, from the scalar block
// where a preflight line would sit next to PreScript/PostScript through the
// RunnerEnv map merge), then asserts the gate is identical to the top-level
// declaration — or stays unset. If someone ever adds a preflight field to
// ForgeConfig, this test plus the overlay-selection and loader
// ignored-key tests in compose_test.go
// (TestResolveOverlays_PreflightCheckUnchangedByStageScriptSelection,
// TestLoadWithBase_PreflightCheckIgnoredInForgeAndOverlays) should
// fail or force a conscious decision: the gate is a top-level-only
// declaration (ADR 0129 Decision 4), so the field must not silently
// flow through mergeForgeConfig.
func TestResolveForge_PreflightCheckNotSettableFromForgeConfig(t *testing.T) {
	// Distinct literal command so a set, replaced, or combined gate would
	// be detectable in the merged value (mirrors the compose- and
	// loader-side characterization tests in compose_test.go).
	const topLevelCheck = "echo top-level-check"

	// newHarness builds the shared shape: a top-level gate (possibly unset)
	// plus a ForgeConfig populated across mergeForgeConfig's merge kinds —
	// the scalars PreScript/PostScript/Policy from the block where a
	// preflight line would sit, and the RunnerEnv map merge — so each
	// subtest can prove the merge demonstrably ran before asserting the
	// gate is untouched.
	newHarness := func(preflight string) *Harness {
		return &Harness{
			Agent:          "agents/test.md",
			PreflightCheck: preflight,
			Forge: map[string]*ForgeConfig{
				"github": {
					PreScript:  "scripts/pre-gh.sh",
					PostScript: "scripts/post-gh.sh",
					Policy:     "policies/gh.yaml",
					RunnerEnv:  map[string]string{"GH_TOKEN": "${GH_TOKEN}"},
				},
			},
		}
	}

	// assertForgeMerged proves the forge side of the merge fully applied:
	// this is what makes "the gate is unchanged" meaningful rather than
	// vacuous — the merge ran; it simply has nothing to say about the gate.
	assertForgeMerged := func(t *testing.T, h *Harness) {
		t.Helper()
		assert.Equal(t, "scripts/pre-gh.sh", h.PreScript)
		assert.Equal(t, "scripts/post-gh.sh", h.PostScript)
		assert.Equal(t, "policies/gh.yaml", h.Policy)
		assert.Equal(t, "${GH_TOKEN}", h.RunnerEnv["GH_TOKEN"])
		assert.Nil(t, h.Forge, "forge map consumed after resolution")
	}

	t.Run("top-level set: forge merge cannot change the gate", func(t *testing.T) {
		h := newHarness(topLevelCheck)

		require.NoError(t, h.ResolveForge("github"))

		assertForgeMerged(t, h)
		// The gate is identical to the top-level declaration: the forge
		// config can neither replace it nor leave any trace of its own.
		assert.Equal(t, topLevelCheck, h.PreflightCheck)
	})

	t.Run("top-level unset: forge merge cannot set the gate", func(t *testing.T) {
		h := newHarness("")

		require.NoError(t, h.ResolveForge("github"))

		assertForgeMerged(t, h)
		// No conditional value can create a gate: the merged harness
		// carries none.
		assert.Empty(t, h.PreflightCheck)
	})
}

// max_cost_usd is top-level only (docs/normative/harness-budget/v1). A value
// under forge.<platform> is not a field of that block: the load drops it, so
// it can neither set nor replace the cap. If ForgeConfig gains the field,
// this test should fail and force a decision about the contract.
func TestResolveForge_MaxCostUSDNotSettableFromForgeConfig(t *testing.T) {
	load := func(t *testing.T, topLevel string) *Harness {
		t.Helper()
		path := filepath.Join(t.TempDir(), "test.yaml")
		content := "agent: agents/test.md\nrole: test\n" + topLevel +
			"forge:\n  github:\n    policy: policies/gh.yaml\n    max_cost_usd: 5\n"
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
		h, err := Load(path)
		require.NoError(t, err)
		require.NoError(t, h.ResolveForge("github"))
		// The forge block did merge; it has nothing to say about the cap.
		require.Equal(t, "policies/gh.yaml", h.Policy)
		return h
	}

	t.Run("top-level unset: the forge block cannot set the cap", func(t *testing.T) {
		assert.Nil(t, load(t, "").MaxCostUSD)
	})

	t.Run("top-level set: the forge block cannot replace the cap", func(t *testing.T) {
		h := load(t, "max_cost_usd: 2.5\n")
		require.NotNil(t, h.MaxCostUSD)
		assert.InDelta(t, 2.5, *h.MaxCostUSD, 0.0001)
	})
}

// The overlays half of the same rule. An overlays: entry has the fields of a
// forge.<platform> block (OverlayEntry embeds ForgeConfig), so the load drops
// a max_cost_usd key there too, and an entry that matches and merges can
// neither set nor replace the cap. The harness is loaded with LoadWithBase,
// as fullsend run loads it. If OverlayEntry or ForgeConfig gains the field,
// this test should fail and force a decision about the contract.
func TestResolveOverlays_MaxCostUSDNotSettableFromOverlayEntry(t *testing.T) {
	load := func(t *testing.T, topLevel string) *Harness {
		t.Helper()
		path := filepath.Join(t.TempDir(), "test.yaml")
		content := "agent: agents/test.md\nrole: test\n" + topLevel +
			"overlays:\n  - when: 'runtime.forge == \"github\"'\n    policy: policies/gh.yaml\n    max_cost_usd: 5\n"
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{ForgePlatform: "github"})
		require.NoError(t, err)
		// The entry did match and merge; it has nothing to say about the cap.
		require.Equal(t, "policies/gh.yaml", h.Policy)
		return h
	}

	t.Run("top-level unset: the overlay entry cannot set the cap", func(t *testing.T) {
		assert.Nil(t, load(t, "").MaxCostUSD)
	})

	t.Run("top-level set: the overlay entry cannot replace the cap", func(t *testing.T) {
		h := load(t, "max_cost_usd: 2.5\n")
		require.NotNil(t, h.MaxCostUSD)
		assert.InDelta(t, 2.5, *h.MaxCostUSD, 0.0001)
	})
}

func TestResolveForge_SkillsConcat(t *testing.T) {
	h := &Harness{
		Agent:  "agents/test.md",
		Skills: []SkillEntry{{Source: "skills/common-a"}, {Source: "skills/common-b"}},
		Forge: map[string]*ForgeConfig{
			"github": {
				Skills: []SkillEntry{{Source: "skills/gh-specific"}},
			},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Equal(t, []string{"skills/common-a", "skills/common-b", "skills/gh-specific"}, SkillSources(h.Skills))
}

// TestResolveForge_SkillsOverrideByBasename verifies that a forge skill
// whose identity matches a top-level skill replaces it instead of producing
// a duplicate (see #5408); neither path is on disk, so the identity is the
// basename.
func TestResolveForge_SkillsOverrideByBasename(t *testing.T) {
	h := &Harness{
		Agent:  "agents/test.md",
		Skills: []SkillEntry{{Source: "/cache/code-implementation"}, {Source: "skills/common-b"}},
		Forge: map[string]*ForgeConfig{
			"github": {
				Skills: []SkillEntry{{Source: "skills/code-implementation"}},
			},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Equal(t, []string{"skills/code-implementation", "skills/common-b"}, SkillSources(h.Skills))
}

// TestResolveForge_NestedForgeSkillsShareBasename is the #7830 regression:
// two forge skills whose directories share a leaf name (github, gitlab)
// must both survive ResolveForge instead of the second silently replacing
// the first.
func TestResolveForge_NestedForgeSkillsShareBasename(t *testing.T) {
	h := &Harness{
		Agent: "a.md",
		Forge: map[string]*ForgeConfig{
			"github": {Skills: []SkillEntry{
				{Source: "skills/issue-labels/github"},
				{Source: "skills/pr-review/github"},
			}},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Equal(t, []string{
		"skills/issue-labels/github",
		"skills/pr-review/github",
	}, SkillSources(h.Skills))
}

func TestResolveForge_ReviewHarnessKeepsForgeSkills(t *testing.T) {
	h := &Harness{
		Agent: "agents/review.md",
		Skills: []SkillEntry{
			{Source: "skills/pr-review"},
			{Source: "skills/code-review"},
			{Source: "skills/docs-review"},
			{Source: "skills/pr-risk-assessment"},
		},
		Forge: map[string]*ForgeConfig{
			"github": {Skills: []SkillEntry{
				{Source: "skills/github-forge"},
				{Source: "skills/issue-labels/github"},
				{Source: "skills/pr-review/github"},
			}},
			"gitlab": {Skills: []SkillEntry{
				{Source: "skills/gitlab-forge"},
				{Source: "skills/issue-labels/gitlab"},
				{Source: "skills/pr-review/gitlab"},
			}},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Equal(t, []string{
		"skills/pr-review",
		"skills/code-review",
		"skills/docs-review",
		"skills/pr-risk-assessment",
		"skills/github-forge",
		"skills/issue-labels/github",
		"skills/pr-review/github",
	}, SkillSources(h.Skills))
}

func TestResolveForge_RetroHarnessKeepsForgeSkills(t *testing.T) {
	h := &Harness{
		Agent: "agents/retro.md",
		Skills: []SkillEntry{
			{Source: "skills/retro-analysis"},
			{Source: "skills/finding-agent-runs"},
			{Source: "skills/agent-scaffolding"},
			{Source: "skills/autonomy-readiness"},
		},
		Forge: map[string]*ForgeConfig{
			"github": {Skills: []SkillEntry{
				{Source: "skills/github-forge"},
				{Source: "skills/retro-analysis/github"},
				{Source: "skills/finding-agent-runs/github"},
			}},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Equal(t, []string{
		"skills/retro-analysis",
		"skills/finding-agent-runs",
		"skills/agent-scaffolding",
		"skills/autonomy-readiness",
		"skills/github-forge",
		"skills/retro-analysis/github",
		"skills/finding-agent-runs/github",
	}, SkillSources(h.Skills))
}

func TestResolveForge_GitlabNestedForgeSkillsShareBasename(t *testing.T) {
	h := &Harness{
		Agent: "a.md",
		Forge: map[string]*ForgeConfig{
			"gitlab": {Skills: []SkillEntry{
				{Source: "skills/issue-labels/gitlab"},
				{Source: "skills/pr-review/gitlab"},
			}},
		},
	}

	require.NoError(t, h.ResolveForge("gitlab"))
	assert.Equal(t, []string{
		"skills/issue-labels/gitlab",
		"skills/pr-review/gitlab",
	}, SkillSources(h.Skills))
}

// TestResolveForge_ForgeSkillDeclaredNameOverridesUnrelatedTopLevelSkill
// documents a known gap (#7830 follow-up, still open): mergeSkills's
// override key is skill.SandboxName, which for an already-resolved
// absolute path is the declared SKILL.md `name:` rather than the
// directory basename. A forge skill living at a directory with no
// relation to a top-level skill can still silently replace it, purely by
// declaring the same name — mergeSkills has no way to distinguish that
// from an intentional override (the same #5408 child-replaces-base
// mechanism this test exercises is by design; only the identity source
// changed). mergeSkills logs the replacement so it is not silent, but does
// not reject it.
func TestResolveForge_ForgeSkillDeclaredNameOverridesUnrelatedTopLevelSkill(t *testing.T) {
	dir := t.TempDir()

	topLevel := filepath.Join(dir, "code-review")
	require.NoError(t, os.MkdirAll(topLevel, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(topLevel, "SKILL.md"),
		[]byte("---\nname: code-review\n---\n# top-level code-review\n"), 0o644))

	unrelated := filepath.Join(dir, "totally-unrelated-dir")
	require.NoError(t, os.MkdirAll(unrelated, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(unrelated, "SKILL.md"),
		[]byte("---\nname: code-review\n---\n# unrelated skill declaring the same name\n"), 0o644))

	h := &Harness{
		Agent:  "agents/review.md",
		Skills: []SkillEntry{{Source: topLevel}},
		Forge: map[string]*ForgeConfig{
			"github": {Skills: []SkillEntry{{Source: unrelated}}},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	// The unrelated directory silently replaced the top-level skill slot
	// because both declare the same SKILL.md name — logged, not an error.
	assert.Equal(t, []string{unrelated}, SkillSources(h.Skills))
}

func TestResolveForge_NilSkillsInherits(t *testing.T) {
	h := &Harness{
		Agent:  "agents/test.md",
		Skills: []SkillEntry{{Source: "skills/common"}},
		Forge: map[string]*ForgeConfig{
			"github": {},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Equal(t, []string{"skills/common"}, SkillSources(h.Skills))
}

func TestResolveForge_EmptySkillsAddsNothing(t *testing.T) {
	h := &Harness{
		Agent:  "agents/test.md",
		Skills: []SkillEntry{{Source: "skills/common"}},
		Forge: map[string]*ForgeConfig{
			"github": {
				Skills: []SkillEntry{},
			},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Equal(t, []string{"skills/common"}, SkillSources(h.Skills))
}

func TestResolveForge_RunnerEnvMerge(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		RunnerEnv: map[string]string{
			"SHARED_KEY": "shared_val",
			"OVERRIDE":   "base_val",
		},
		Forge: map[string]*ForgeConfig{
			"github": {
				RunnerEnv: map[string]string{
					"OVERRIDE": "forge_val",
					"GH_TOKEN": "${GH_TOKEN}",
				},
			},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Equal(t, "shared_val", h.RunnerEnv["SHARED_KEY"])
	assert.Equal(t, "forge_val", h.RunnerEnv["OVERRIDE"])
	assert.Equal(t, "${GH_TOKEN}", h.RunnerEnv["GH_TOKEN"])
}

func TestResolveForge_RunnerEnvMerge_NilTopLevel(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Forge: map[string]*ForgeConfig{
			"github": {
				RunnerEnv: map[string]string{
					"GH_TOKEN": "${GH_TOKEN}",
				},
			},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Equal(t, "${GH_TOKEN}", h.RunnerEnv["GH_TOKEN"])
}

func TestResolveForge_NilRunnerEnvInherits(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		RunnerEnv: map[string]string{
			"SHARED": "val",
		},
		Forge: map[string]*ForgeConfig{
			"github": {},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Equal(t, map[string]string{"SHARED": "val"}, h.RunnerEnv)
}

func TestResolveForge_ValidationLoopReplace(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		ValidationLoop: &ValidationLoop{
			Script:        "scripts/validate-common.sh",
			MaxIterations: 3,
		},
		Forge: map[string]*ForgeConfig{
			"github": {
				ValidationLoop: &ValidationLoop{
					Script:        "scripts/validate-gh.sh",
					MaxIterations: 1,
				},
			},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	require.NotNil(t, h.ValidationLoop)
	assert.Equal(t, "scripts/validate-gh.sh", h.ValidationLoop.Script)
	assert.Equal(t, 1, h.ValidationLoop.MaxIterations)
}

func TestResolveForge_ValidationLoopNilInherits(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		ValidationLoop: &ValidationLoop{
			Script:        "scripts/validate.sh",
			MaxIterations: 2,
		},
		Forge: map[string]*ForgeConfig{
			"github": {},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	require.NotNil(t, h.ValidationLoop)
	assert.Equal(t, "scripts/validate.sh", h.ValidationLoop.Script)
}

func TestResolveForge_ValidationLoopFieldLevelMerge(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		ValidationLoop: &ValidationLoop{
			Script:         "scripts/validate-common.sh",
			Schema:         "schemas/base.json",
			MaxIterations:  3,
			FeedbackMode:   "append",
			PreflightCheck: "which jq",
		},
		Forge: map[string]*ForgeConfig{
			"github": {
				ValidationLoop: &ValidationLoop{
					Schema: "schemas/gh.json",
				},
			},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	require.NotNil(t, h.ValidationLoop)
	assert.Equal(t, "scripts/validate-common.sh", h.ValidationLoop.Script)
	assert.Equal(t, "schemas/gh.json", h.ValidationLoop.Schema)
	assert.Equal(t, 3, h.ValidationLoop.MaxIterations)
	assert.Equal(t, "append", h.ValidationLoop.FeedbackMode)
	assert.Equal(t, "which jq", h.ValidationLoop.PreflightCheck)
}

func TestResolveForge_ValidationLoopDoesNotMutateForgeConfig(t *testing.T) {
	fcLoop := &ValidationLoop{Schema: "schemas/gh.json"}
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		ValidationLoop: &ValidationLoop{
			Script:        "scripts/validate.sh",
			MaxIterations: 2,
		},
		Forge: map[string]*ForgeConfig{
			"github": {ValidationLoop: fcLoop},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Equal(t, "", fcLoop.Script, "forge ValidationLoop must not be mutated")
	assert.Equal(t, "schemas/gh.json", fcLoop.Schema)
	require.NotNil(t, h.ValidationLoop)
	assert.Equal(t, "scripts/validate.sh", h.ValidationLoop.Script)
}

func TestResolveForge_NoForgeSection(t *testing.T) {
	h := &Harness{
		Agent:     "agents/test.md",
		PreScript: "scripts/pre.sh",
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Equal(t, "scripts/pre.sh", h.PreScript)
}

func TestResolveForge_EmptyPlatform(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Forge: map[string]*ForgeConfig{
			"github": {PreScript: "scripts/gh.sh"},
		},
	}

	require.NoError(t, h.ResolveForge(""))
	assert.NotNil(t, h.Forge, "forge should not be consumed when platform is empty")
}

func TestResolveForge_UnknownPlatform(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Forge: map[string]*ForgeConfig{
			"github": {PreScript: "scripts/gh.sh"},
		},
	}

	err := h.ResolveForge("bitbucket")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bitbucket")
	assert.Contains(t, err.Error(), "not valid")
}

func TestResolveForge_ValidPlatformNotConfigured(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Forge: map[string]*ForgeConfig{
			"github": {PreScript: "scripts/gh.sh"},
		},
	}

	err := h.ResolveForge("gitlab")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "gitlab")
	assert.Contains(t, err.Error(), "not configured")
}

func TestResolveForge_ForgejoNotConfiguredHintsGitHubPin(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Forge: map[string]*ForgeConfig{
			"github": {PreScript: "scripts/gh.sh"},
		},
	}
	err := h.ResolveForge("forgejo")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not configured")
	assert.Contains(t, err.Error(), "--forge github")

	// Without a github entry the pin would not help, so no hint is given.
	h = &Harness{
		Agent: "agents/test.md",
		Forge: map[string]*ForgeConfig{
			"gitlab": {PreScript: "scripts/gl.sh"},
		},
	}
	err = h.ResolveForge("forgejo")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "--forge github")

	// Other platforms get no pin hint.
	h = &Harness{
		Agent: "agents/test.md",
		Forge: map[string]*ForgeConfig{
			"github": {PreScript: "scripts/gh.sh"},
		},
	}
	err = h.ResolveForge("gitlab")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "--forge github")
}

func TestResolveForge_ForgeConsumed(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Forge: map[string]*ForgeConfig{
			"github": {PreScript: "scripts/gh.sh"},
			"gitlab": {PreScript: "scripts/gl.sh"},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Nil(t, h.Forge)
}

func TestValidate_ForgeUnrecognizedKey(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Forge: map[string]*ForgeConfig{
			"gihub": {PreScript: "scripts/gh.sh"},
		},
	}

	err := h.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unrecognized key")
	assert.Contains(t, err.Error(), "gihub")
	assert.Contains(t, err.Error(), "valid: forgejo, github, gitlab, jira")
}

func TestValidForgePlatform_Forgejo(t *testing.T) {
	assert.True(t, ValidForgePlatform("forgejo"))
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Forge: map[string]*ForgeConfig{
			"forgejo": {PreScript: "scripts/forgejo.sh"},
		},
	}
	require.NoError(t, h.ResolveForge("forgejo"))
	assert.Equal(t, "scripts/forgejo.sh", h.PreScript)
}

func TestValidateForge_JiraBlock(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Forge: map[string]*ForgeConfig{
			"jira": {PreScript: "scripts/jira.sh"},
		},
	}

	// validateForge should accept a jira block.
	require.NoError(t, h.validateForge())

	// ResolveForge should merge it into the harness.
	require.NoError(t, h.ResolveForge("jira"))
	assert.Nil(t, h.Forge)
	assert.Equal(t, "scripts/jira.sh", h.PreScript)
}

func TestValidate_ForgeScriptURL(t *testing.T) {
	t.Run("pre_script URL", func(t *testing.T) {
		h := &Harness{
			Agent: "agents/test.md",
			Role:  "test",
			Forge: map[string]*ForgeConfig{
				"github": {PreScript: "https://example.com/scripts/pre.sh"},
			},
		}
		err := h.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "forge.github.pre_script must be a local path")
	})

	t.Run("post_script URL", func(t *testing.T) {
		h := &Harness{
			Agent: "agents/test.md",
			Role:  "test",
			Forge: map[string]*ForgeConfig{
				"gitlab": {PostScript: "https://example.com/scripts/post.sh"},
			},
		}
		err := h.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "forge.gitlab.post_script must be a local path")
	})

	t.Run("validation_loop.script URL", func(t *testing.T) {
		h := &Harness{
			Agent: "agents/test.md",
			Role:  "test",
			Forge: map[string]*ForgeConfig{
				"github": {
					ValidationLoop: &ValidationLoop{
						Script:        "https://example.com/scripts/validate.sh",
						MaxIterations: 1,
					},
				},
			},
		}
		err := h.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "forge.github.validation_loop.script must be a local path")
	})

	t.Run("validation_loop.schema URL", func(t *testing.T) {
		h := &Harness{
			Agent: "agents/test.md",
			Role:  "test",
			Forge: map[string]*ForgeConfig{
				"github": {
					ValidationLoop: &ValidationLoop{
						Script:        "scripts/validate.sh",
						Schema:        "https://evil.com/schema.json",
						MaxIterations: 1,
					},
				},
			},
		}
		err := h.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "forge.github.validation_loop.schema must be a local path")
	})

	t.Run("validation_loop missing script", func(t *testing.T) {
		h := &Harness{
			Agent: "agents/test.md",
			Role:  "test",
			Forge: map[string]*ForgeConfig{
				"github": {
					ValidationLoop: &ValidationLoop{
						MaxIterations: 1,
					},
				},
			},
		}
		err := h.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "forge.github.validation_loop.script is required")
	})

	t.Run("validation_loop missing script inherits top-level", func(t *testing.T) {
		h := &Harness{
			Agent: "agents/test.md",
			Role:  "test",
			ValidationLoop: &ValidationLoop{
				Script:        "scripts/validate.sh",
				MaxIterations: 2,
			},
			Forge: map[string]*ForgeConfig{
				"github": {
					ValidationLoop: &ValidationLoop{
						Schema: "schemas/gh.json",
					},
				},
			},
		}
		require.NoError(t, h.Validate())
	})
}

func TestValidate_ForgeValidConfig(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Forge: map[string]*ForgeConfig{
			"github": {
				PreScript:  "scripts/pre-gh.sh",
				PostScript: "scripts/post-gh.sh",
				Skills:     []SkillEntry{{Source: "skills/gh-issue"}},
				RunnerEnv:  map[string]string{"GH_TOKEN": "${GH_TOKEN}"},
				ValidationLoop: &ValidationLoop{
					Script:        "scripts/validate-gh.sh",
					MaxIterations: 2,
				},
			},
			"gitlab": {
				PreScript: "scripts/pre-gl.sh",
				Skills:    []SkillEntry{{Source: "skills/gl-issue"}},
				RunnerEnv: map[string]string{"GITLAB_TOKEN": "${GITLAB_TOKEN}"},
			},
		},
	}
	require.NoError(t, h.Validate())
}

func TestValidate_ForgeNilConfig(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Forge: map[string]*ForgeConfig{
			"github": nil,
		},
	}
	require.NoError(t, h.Validate())
}

func TestValidate_ForgePolicyURLWithoutHash(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Forge: map[string]*ForgeConfig{
			"github": {
				Policy: "https://example.com/policies/sandbox.yaml",
			},
		},
	}
	err := h.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "forge.github.policy")
	assert.Contains(t, err.Error(), "integrity hash")
}

func TestValidate_ForgePolicyURLWithHash(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Forge: map[string]*ForgeConfig{
			"github": {
				Policy: "https://example.com/policies/sandbox.yaml#sha256=abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
			},
		},
	}
	require.NoError(t, h.Validate())
}

func TestValidate_ForgePolicyLocalPath(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Forge: map[string]*ForgeConfig{
			"gitlab": {
				Policy: "policies/triage-gitlab.yaml",
			},
		},
	}
	require.NoError(t, h.Validate())
}

func TestValidate_ForgeSkillURLWithoutHash(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Forge: map[string]*ForgeConfig{
			"github": {
				Skills: []SkillEntry{{Source: "https://example.com/skills/summarize.md"}},
			},
		},
	}
	err := h.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "forge.github.skills[0]")
	assert.Contains(t, err.Error(), "integrity hash")
}

func TestValidate_ForgeSkillURLWithHash(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Forge: map[string]*ForgeConfig{
			"github": {
				Skills: []SkillEntry{{Source: "https://example.com/skills/summarize.md#sha256=abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"}},
			},
		},
	}
	require.NoError(t, h.Validate())
}

func TestResolveForge_MergesEnv(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Env: &EnvConfig{
			Runner:  map[string]string{"SHARED": "base"},
			Sandbox: map[string]string{"SHARED_SB": "base"},
		},
		Forge: map[string]*ForgeConfig{
			"github": {
				Env: &EnvConfig{
					Runner:  map[string]string{"GH_TOKEN": "tok"},
					Sandbox: map[string]string{"PR_URL": "url"},
				},
			},
		},
	}

	require.NoError(t, h.ResolveForge("github"))

	require.NotNil(t, h.Env)
	assert.Equal(t, "base", h.Env.Runner["SHARED"])
	assert.Equal(t, "tok", h.Env.Runner["GH_TOKEN"])
	assert.Equal(t, "base", h.Env.Sandbox["SHARED_SB"])
	assert.Equal(t, "url", h.Env.Sandbox["PR_URL"])
}

func TestResolveForge_EnvForgeOverridesTopLevel(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Env: &EnvConfig{
			Runner: map[string]string{"KEY": "top"},
		},
		Forge: map[string]*ForgeConfig{
			"github": {
				Env: &EnvConfig{
					Runner: map[string]string{"KEY": "forge"},
				},
			},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Equal(t, "forge", h.Env.Runner["KEY"])
}

func TestResolveForge_EnvInheritedWhenForgeNil(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Env: &EnvConfig{
			Runner:  map[string]string{"INHERITED": "yes"},
			Sandbox: map[string]string{"ALSO": "inherited"},
		},
		Forge: map[string]*ForgeConfig{
			"github": {},
		},
	}

	require.NoError(t, h.ResolveForge("github"))

	require.NotNil(t, h.Env)
	assert.Equal(t, "yes", h.Env.Runner["INHERITED"])
	assert.Equal(t, "inherited", h.Env.Sandbox["ALSO"])
}

func TestLoad_WithForgeSection(t *testing.T) {
	content := `
agent: agents/test.md
role: test
pre_script: scripts/pre-common.sh
skills:
  - skills/common
runner_env:
  SHARED: shared_val
forge:
  github:
    pre_script: scripts/pre-gh.sh
    skills:
      - skills/gh-specific
    runner_env:
      GH_TOKEN: "${GH_TOKEN}"
  gitlab:
    pre_script: scripts/pre-gl.sh
`
	dir := t.TempDir()
	path := filepath.Join(dir, "test.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	h, err := Load(path)
	require.NoError(t, err)

	require.NotNil(t, h.Forge)
	require.Contains(t, h.Forge, "github")
	require.Contains(t, h.Forge, "gitlab")

	assert.Equal(t, "scripts/pre-gh.sh", h.Forge["github"].PreScript)
	assert.Equal(t, []string{"skills/gh-specific"}, SkillSources(h.Forge["github"].Skills))
	assert.Equal(t, "${GH_TOKEN}", h.Forge["github"].RunnerEnv["GH_TOKEN"])
	assert.Equal(t, "scripts/pre-gl.sh", h.Forge["gitlab"].PreScript)
}

func TestForgeConfig_EnvParsesFromYAML(t *testing.T) {
	yaml := `
agent: agents/test.md
role: test
forge:
  github:
    env:
      runner:
        GH_TOKEN: "${GH_TOKEN}"
      sandbox:
        GITHUB_PR_URL: "${GITHUB_PR_URL}"
`
	h, err := parseRaw([]byte(yaml))
	require.NoError(t, err)
	require.NotNil(t, h.Forge["github"])
	require.NotNil(t, h.Forge["github"].Env)
	assert.Equal(t, map[string]string{"GH_TOKEN": "${GH_TOKEN}"}, h.Forge["github"].Env.Runner)
	assert.Equal(t, map[string]string{"GITHUB_PR_URL": "${GITHUB_PR_URL}"}, h.Forge["github"].Env.Sandbox)
}

func TestResolveForge_HostFilesMerge(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		HostFiles: []HostFile{
			{Src: "env/common.env", Dest: "/tmp/run/env/common.env"},
		},
		Forge: map[string]*ForgeConfig{
			"github": {
				HostFiles: []HostFile{
					{Src: "env/github/triage.env", Dest: "/tmp/run/env/forge.env"},
				},
			},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	require.Len(t, h.HostFiles, 2)
	assert.Equal(t, "env/common.env", h.HostFiles[0].Src)
	assert.Equal(t, "/tmp/run/env/common.env", h.HostFiles[0].Dest)
	assert.Equal(t, "env/github/triage.env", h.HostFiles[1].Src)
	assert.Equal(t, "/tmp/run/env/forge.env", h.HostFiles[1].Dest)
}

func TestResolveForge_HostFilesOverrideSameDest(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		HostFiles: []HostFile{
			{Src: "env/default.env", Dest: "/tmp/run/env/forge.env"},
		},
		Forge: map[string]*ForgeConfig{
			"gitlab": {
				HostFiles: []HostFile{
					{Src: "env/gitlab/triage.env", Dest: "/tmp/run/env/forge.env"},
				},
			},
		},
	}

	require.NoError(t, h.ResolveForge("gitlab"))
	require.Len(t, h.HostFiles, 1)
	assert.Equal(t, "env/gitlab/triage.env", h.HostFiles[0].Src)
	assert.Equal(t, "/tmp/run/env/forge.env", h.HostFiles[0].Dest)
}

func TestResolveForge_HostFilesNilInherits(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		HostFiles: []HostFile{
			{Src: "env/common.env", Dest: "/tmp/run/env/common.env"},
		},
		Forge: map[string]*ForgeConfig{
			"github": {},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	require.Len(t, h.HostFiles, 1)
	assert.Equal(t, "env/common.env", h.HostFiles[0].Src)
}

func TestResolveForge_HostFilesNilTopLevel(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Forge: map[string]*ForgeConfig{
			"github": {
				HostFiles: []HostFile{
					{Src: "env/github.env", Dest: "/tmp/run/env/github.env"},
				},
			},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	require.Len(t, h.HostFiles, 1)
	assert.Equal(t, "env/github.env", h.HostFiles[0].Src)
}

func TestValidate_ForgeHostFileMissingSrc(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Forge: map[string]*ForgeConfig{
			"github": {
				HostFiles: []HostFile{
					{Dest: "/tmp/run/env/forge.env"},
				},
			},
		},
	}
	err := h.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "forge.github.host_files[0]: src is required")
}

func TestValidate_ForgeHostFileMissingDest(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Forge: map[string]*ForgeConfig{
			"github": {
				HostFiles: []HostFile{
					{Src: "env/github.env"},
				},
			},
		},
	}
	err := h.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "forge.github.host_files[0]: dest is required")
}

func TestValidate_ForgeHostFileSrcURL(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Forge: map[string]*ForgeConfig{
			"github": {
				HostFiles: []HostFile{
					{Src: "https://evil.com/env.file", Dest: "/tmp/run/env"},
				},
			},
		},
	}
	err := h.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "forge.github.host_files[0].src must be a local path")
}

func TestValidate_ForgeHostFileValid(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Forge: map[string]*ForgeConfig{
			"github": {
				HostFiles: []HostFile{
					{Src: "env/github/triage.env", Dest: "/tmp/run/env/forge.env"},
				},
			},
		},
	}
	require.NoError(t, h.Validate())
}

func TestForgeConfig_HostFilesParsesFromYAML(t *testing.T) {
	content := `
agent: agents/test.md
role: test
forge:
  gitlab:
    host_files:
      - src: env/gitlab/triage.env
        dest: /tmp/run/env/forge.env
        optional: true
`
	h, err := parseRaw([]byte(content))
	require.NoError(t, err)
	require.NotNil(t, h.Forge["gitlab"])
	require.Len(t, h.Forge["gitlab"].HostFiles, 1)
	assert.Equal(t, "env/gitlab/triage.env", h.Forge["gitlab"].HostFiles[0].Src)
	assert.Equal(t, "/tmp/run/env/forge.env", h.Forge["gitlab"].HostFiles[0].Dest)
	assert.True(t, h.Forge["gitlab"].HostFiles[0].Optional)
}

func TestForgeConfig_PolicyParsesFromYAML(t *testing.T) {
	content := `
agent: agents/test.md
role: test
policy: policies/triage.yaml
forge:
  gitlab:
    policy: policies/triage-gitlab.yaml
`
	h, err := parseRaw([]byte(content))
	require.NoError(t, err)
	require.NotNil(t, h.Forge["gitlab"])
	assert.Equal(t, "policies/triage-gitlab.yaml", h.Forge["gitlab"].Policy)
}

func TestResolveForge_ProvidersConcat(t *testing.T) {
	h := &Harness{
		Agent:     "agents/test.md",
		Providers: []string{"providers/vertex-ai.yaml"},
		Forge: map[string]*ForgeConfig{
			"github": {
				Providers: []string{"providers/github-code.yaml"},
			},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Equal(t, []string{"providers/vertex-ai.yaml", "providers/github-code.yaml"}, h.Providers)
}

func TestResolveForge_ProvidersNilInherits(t *testing.T) {
	h := &Harness{
		Agent:     "agents/test.md",
		Providers: []string{"providers/vertex-ai.yaml"},
		Forge: map[string]*ForgeConfig{
			"github": {},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Equal(t, []string{"providers/vertex-ai.yaml"}, h.Providers)
}

func TestResolveForge_ProvidersNilTopLevel(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Forge: map[string]*ForgeConfig{
			"github": {
				Providers: []string{"providers/github-code.yaml"},
			},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Equal(t, []string{"providers/github-code.yaml"}, h.Providers)
}

func TestResolveForge_OpenShellConcat(t *testing.T) {
	h := &Harness{
		Agent:     "agents/test.md",
		OpenShell: &OpenShellConfig{Profiles: []string{"profiles/vertex-ai.yaml"}},
		Forge: map[string]*ForgeConfig{
			"github": {
				OpenShell: &OpenShellConfig{Profiles: []string{"profiles/github-code.yaml"}},
			},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	assert.Equal(t, []string{"profiles/vertex-ai.yaml", "profiles/github-code.yaml"}, h.OpenShell.Profiles)
}

func TestResolveForge_OpenShellNilInherits(t *testing.T) {
	h := &Harness{
		Agent:     "agents/test.md",
		OpenShell: &OpenShellConfig{Profiles: []string{"profiles/vertex-ai.yaml"}},
		Forge: map[string]*ForgeConfig{
			"github": {},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	require.NotNil(t, h.OpenShell)
	assert.Equal(t, []string{"profiles/vertex-ai.yaml"}, h.OpenShell.Profiles)
}

func TestResolveForge_OpenShellNilTopLevel(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Forge: map[string]*ForgeConfig{
			"github": {
				OpenShell: &OpenShellConfig{Profiles: []string{"profiles/github-code.yaml"}},
			},
		},
	}

	require.NoError(t, h.ResolveForge("github"))
	require.NotNil(t, h.OpenShell)
	assert.Equal(t, []string{"profiles/github-code.yaml"}, h.OpenShell.Profiles)
}

func TestValidate_ForgeProviderURLWithoutHash(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Forge: map[string]*ForgeConfig{
			"github": {
				Providers: []string{"https://example.com/providers/code.yaml"},
			},
		},
	}
	err := h.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "forge.github.providers[0]")
	assert.Contains(t, err.Error(), "integrity hash")
}

func TestValidate_ForgeProviderURLWithHash(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Forge: map[string]*ForgeConfig{
			"github": {
				Providers: []string{"https://example.com/providers/code.yaml#sha256=abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"},
			},
		},
	}
	require.NoError(t, h.Validate())
}

func TestValidate_ForgeOpenShellProfileURLWithoutHash(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Forge: map[string]*ForgeConfig{
			"github": {
				OpenShell: &OpenShellConfig{
					Profiles: []string{"https://example.com/profiles/code.yaml"},
				},
			},
		},
	}
	err := h.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "forge.github.openshell.profiles[0]")
	assert.Contains(t, err.Error(), "integrity hash")
}

func TestValidate_ForgeOpenShellProfileURLWithHash(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Forge: map[string]*ForgeConfig{
			"github": {
				OpenShell: &OpenShellConfig{
					Profiles: []string{"https://example.com/profiles/code.yaml#sha256=abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"},
				},
			},
		},
	}
	require.NoError(t, h.Validate())
}

func TestForgeConfig_ProvidersAndOpenShellParseFromYAML(t *testing.T) {
	content := `
agent: agents/test.md
role: test
forge:
  github:
    providers:
      - providers/github-code.yaml
    openshell:
      profiles:
        - profiles/github-code.yaml
  gitlab:
    providers:
      - providers/gitlab-code.yaml
    openshell:
      profiles:
        - profiles/gitlab-code.yaml
`
	h, err := parseRaw([]byte(content))
	require.NoError(t, err)
	require.NotNil(t, h.Forge["github"])
	assert.Equal(t, []string{"providers/github-code.yaml"}, h.Forge["github"].Providers)
	require.NotNil(t, h.Forge["github"].OpenShell)
	assert.Equal(t, []string{"profiles/github-code.yaml"}, h.Forge["github"].OpenShell.Profiles)
	require.NotNil(t, h.Forge["gitlab"])
	assert.Equal(t, []string{"providers/gitlab-code.yaml"}, h.Forge["gitlab"].Providers)
	require.NotNil(t, h.Forge["gitlab"].OpenShell)
	assert.Equal(t, []string{"profiles/gitlab-code.yaml"}, h.Forge["gitlab"].OpenShell.Profiles)
}

func TestLoad_WithoutForgeSection(t *testing.T) {
	content := `
agent: agents/test.md
role: test
pre_script: scripts/pre.sh
`
	dir := t.TempDir()
	path := filepath.Join(dir, "test.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	h, err := Load(path)
	require.NoError(t, err)

	assert.Nil(t, h.Forge)
	assert.Equal(t, "scripts/pre.sh", h.PreScript)
}

// --- Overlay tests ---

func TestValidateOverlays_EmptyWhenRejected(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "fix",
		Overlays: []OverlayEntry{
			{When: "", ForgeConfig: ForgeConfig{PreScript: "scripts/pre.sh"}},
		},
	}
	err := h.validateOverlays()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlays[0].when is required")
}

func TestValidateOverlays_NonBoolCELRejected(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "fix",
		Overlays: []OverlayEntry{
			{When: "event.source.system", ForgeConfig: ForgeConfig{PreScript: "scripts/pre.sh"}},
		},
	}
	err := h.validateOverlays()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must evaluate to bool")
}

func TestValidateOverlays_ValidCELAccepted(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "fix",
		Overlays: []OverlayEntry{
			{When: `event.source.system == "github"`, ForgeConfig: ForgeConfig{PreScript: "scripts/pre.sh"}},
		},
	}
	err := h.validateOverlays()
	require.NoError(t, err)
}

func TestValidateOverlays_RuntimeForgeAccepted(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "fix",
		Overlays: []OverlayEntry{
			{When: `runtime.forge == "github"`, ForgeConfig: ForgeConfig{PreScript: "scripts/pre.sh"}},
		},
	}
	err := h.validateOverlays()
	require.NoError(t, err)
}

func TestValidateOverlays_ConfigVariableAccepted(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "fix",
		Overlays: []OverlayEntry{
			{When: `has(config.tracker) && has(config.tracker.jira) && runtime.forge == "github"`, ForgeConfig: ForgeConfig{PreScript: "scripts/pre.sh"}},
		},
	}
	err := h.validateOverlays()
	require.NoError(t, err)
}

func TestValidateOverlays_InvalidScriptPathRejected(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "fix",
		Overlays: []OverlayEntry{
			{When: `event.source.system == "github"`, ForgeConfig: ForgeConfig{PreScript: "https://example.com/pre.sh"}},
		},
	}
	err := h.validateOverlays()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlays[0].pre_script must be a local path, not a URL")
}

func TestValidateOverlays_MutualExclusionWithForge(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "fix",
		Forge: map[string]*ForgeConfig{
			"github": {PreScript: "scripts/pre-gh.sh"},
		},
		Overlays: []OverlayEntry{
			{When: `event.source.system == "github"`, ForgeConfig: ForgeConfig{PreScript: "scripts/pre.sh"}},
		},
	}
	err := h.validateOverlays()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "forge and overlays cannot coexist")
}

func TestValidateOverlays_NoOverlaysIsNoop(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "fix",
	}
	err := h.validateOverlays()
	require.NoError(t, err)
}

func TestResolveOverlays_SingleMatch(t *testing.T) {
	h := &Harness{
		Agent:     "agents/test.md",
		Role:      "fix",
		PreScript: "scripts/common.sh",
		Overlays: []OverlayEntry{
			{When: `event.source.system == "github"`, ForgeConfig: ForgeConfig{PreScript: "scripts/gh.sh"}},
		},
	}
	event := map[string]any{"source": map[string]any{"system": "github"}}
	err := h.ResolveOverlays(event, "", nil)
	require.NoError(t, err)
	assert.Equal(t, "scripts/gh.sh", h.PreScript)
	assert.Nil(t, h.Overlays)
}

func TestResolveOverlays_AllMatchingMerged(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "fix",
		Overlays: []OverlayEntry{
			{When: `event.source.system == "github"`, ForgeConfig: ForgeConfig{PreScript: "a.sh"}},
			{When: `event.source.system == "github"`, ForgeConfig: ForgeConfig{PreScript: "b.sh"}},
		},
	}
	event := map[string]any{"source": map[string]any{"system": "github"}}
	err := h.ResolveOverlays(event, "", nil)
	require.NoError(t, err)
	assert.Equal(t, "b.sh", h.PreScript, "merge-all-matching: later entry should override earlier")
}

func TestResolveOverlays_AllMatchingMergedSkills(t *testing.T) {
	h := &Harness{
		Agent:  "agents/test.md",
		Role:   "fix",
		Skills: []SkillEntry{{Source: "skills/base"}},
		Overlays: []OverlayEntry{
			{When: `event.source.system == "github"`, ForgeConfig: ForgeConfig{Skills: []SkillEntry{{Source: "skills/gh"}}}},
			{When: `event.source.system == "github"`, ForgeConfig: ForgeConfig{Skills: []SkillEntry{{Source: "skills/extra"}}}},
		},
	}
	event := map[string]any{"source": map[string]any{"system": "github"}}
	err := h.ResolveOverlays(event, "", nil)
	require.NoError(t, err)
	require.Len(t, h.Skills, 3, "all matching overlays should be applied")
	assert.Equal(t, "skills/base", h.Skills[0].Source)
	assert.Equal(t, "skills/gh", h.Skills[1].Source)
	assert.Equal(t, "skills/extra", h.Skills[2].Source)
}

// TestResolveOverlays_BaseComposition_ChildOverridesBase verifies that when
// base overlays are concatenated before child overlays during base composition,
// a child overlay can override specific values from a base overlay while
// preserving base-only keys. This is the scenario described in issue #6686.
func TestResolveOverlays_BaseComposition_ChildOverridesBase(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "fix",
		Overlays: []OverlayEntry{
			// Base overlay (placed first during base composition)
			{When: `runtime.forge == "jira"`, ForgeConfig: ForgeConfig{
				RunnerEnv: map[string]string{
					"JIRA_TOKEN": "base-token",
					"JIRA_URL":   "base-url",
				},
			}},
			// Child overlay (appended during base composition)
			{When: `runtime.forge == "jira"`, ForgeConfig: ForgeConfig{
				RunnerEnv: map[string]string{
					"JIRA_TOKEN": "child-override",
				},
			}},
		},
	}
	err := h.ResolveOverlays(nil, "jira", nil)
	require.NoError(t, err)
	// Child overlay overrides base; base-only keys preserved.
	assert.Equal(t, "child-override", h.RunnerEnv["JIRA_TOKEN"])
	assert.Equal(t, "base-url", h.RunnerEnv["JIRA_URL"])
}

// TestResolveOverlays_MergeAllMatching_MixedConditions verifies that
// overlays with different conditions that both match are both applied,
// with later values taking precedence for scalar fields.
func TestResolveOverlays_MergeAllMatching_MixedConditions(t *testing.T) {
	h := &Harness{
		Agent:     "agents/test.md",
		Role:      "fix",
		PreScript: "scripts/common.sh",
		Overlays: []OverlayEntry{
			{When: `runtime.forge == "github"`, ForgeConfig: ForgeConfig{
				PreScript: "scripts/gh.sh",
				RunnerEnv: map[string]string{"GH_TOKEN": "tok"},
			}},
			{When: `has(config.tracker) && has(config.tracker.jira)`, ForgeConfig: ForgeConfig{
				RunnerEnv: map[string]string{"JIRA_TOKEN": "jira-tok"},
			}},
		},
	}
	event := map[string]any{"source": map[string]any{"system": "jira"}}
	config := map[string]any{"tracker": map[string]any{"jira": map[string]any{}}}
	err := h.ResolveOverlays(event, "github", config)
	require.NoError(t, err)
	// Both overlays match: first sets PreScript and GH_TOKEN, second adds JIRA_TOKEN
	assert.Equal(t, "scripts/gh.sh", h.PreScript)
	assert.Equal(t, "tok", h.RunnerEnv["GH_TOKEN"])
	assert.Equal(t, "jira-tok", h.RunnerEnv["JIRA_TOKEN"])
}

// TestResolveOverlays_NonMatchingSkipped verifies that non-matching overlays
// are skipped while matching ones are still applied.
func TestResolveOverlays_NonMatchingSkipped(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "fix",
		Overlays: []OverlayEntry{
			{When: `runtime.forge == "github"`, ForgeConfig: ForgeConfig{PreScript: "scripts/gh.sh"}},
			{When: `runtime.forge == "gitlab"`, ForgeConfig: ForgeConfig{PreScript: "scripts/gl.sh"}},
			{When: `runtime.forge == "github"`, ForgeConfig: ForgeConfig{PostScript: "scripts/post-gh.sh"}},
		},
	}
	err := h.ResolveOverlays(nil, "github", nil)
	require.NoError(t, err)
	assert.Equal(t, "scripts/gh.sh", h.PreScript, "first matching overlay sets PreScript")
	assert.Equal(t, "scripts/post-gh.sh", h.PostScript, "third matching overlay sets PostScript")
}

// TestResolveOverlays_ListFieldsAccumulate verifies that list fields
// (Providers, OpenShell.Profiles) accumulate across multiple matching overlays
// without deduplication, unlike Skills which deduplicates via mergeSkills.
// This documents the current merge-all-matching behavior for list fields.
func TestResolveOverlays_ListFieldsAccumulate(t *testing.T) {
	h := &Harness{
		Agent:     "agents/test.md",
		Role:      "fix",
		Providers: []string{"providers/base"},
		OpenShell: &OpenShellConfig{
			Profiles: []string{"profiles/base"},
		},
		Skills: []SkillEntry{
			{Source: "skills/base"},
		},
		Overlays: []OverlayEntry{
			{When: `runtime.forge == "github"`, ForgeConfig: ForgeConfig{
				Providers: []string{"providers/gh", "providers/common"},
				OpenShell: &OpenShellConfig{Profiles: []string{"profiles/gh"}},
				Skills:    []SkillEntry{{Source: "skills/gh"}},
			}},
			{When: `runtime.forge == "github"`, ForgeConfig: ForgeConfig{
				Providers: []string{"providers/common"},
				OpenShell: &OpenShellConfig{Profiles: []string{"profiles/gh"}},
				Skills:    []SkillEntry{{Source: "skills/gh"}, {Source: "skills/extra"}},
			}},
		},
	}
	err := h.ResolveOverlays(nil, "github", nil)
	require.NoError(t, err)

	// Providers accumulate without deduplication: base + overlay1 + overlay2
	assert.Equal(t, []string{
		"providers/base", "providers/gh", "providers/common",
		"providers/common",
	}, h.Providers, "providers accumulate across overlays without dedup")

	// OpenShell.Profiles accumulate without deduplication
	assert.Equal(t, []string{
		"profiles/base", "profiles/gh", "profiles/gh",
	}, h.OpenShell.Profiles, "openshell profiles accumulate across overlays without dedup")

	// Skills are deduplicated via mergeSkills (by skill identity)
	require.Len(t, h.Skills, 3, "skills are deduplicated by identity across overlays")
	assert.Equal(t, "skills/base", h.Skills[0].Source)
	assert.Equal(t, "skills/gh", h.Skills[1].Source)
	assert.Equal(t, "skills/extra", h.Skills[2].Source)
}

func TestResolveOverlays_NoMatchUnchanged(t *testing.T) {
	h := &Harness{
		Agent:     "agents/test.md",
		Role:      "fix",
		PreScript: "scripts/common.sh",
		Overlays: []OverlayEntry{
			{When: `event.source.system == "jira"`, ForgeConfig: ForgeConfig{PreScript: "scripts/jira.sh"}},
		},
	}
	event := map[string]any{"source": map[string]any{"system": "github"}}
	err := h.ResolveOverlays(event, "", nil)
	require.NoError(t, err)
	assert.Equal(t, "scripts/common.sh", h.PreScript)
	assert.Nil(t, h.Overlays)
}

func TestResolveOverlays_NilEventNoop(t *testing.T) {
	h := &Harness{
		Agent:     "agents/test.md",
		Role:      "fix",
		PreScript: "scripts/common.sh",
		Overlays: []OverlayEntry{
			{When: `runtime.forge == "github"`, ForgeConfig: ForgeConfig{PreScript: "scripts/gh.sh"}},
		},
	}
	// Nil event is converted to empty map; overlays conditioned on runtime.forge
	// or config can still match (ADR 0088 — overlays work in CLI paths without event).
	err := h.ResolveOverlays(nil, "github", nil)
	require.NoError(t, err)
	assert.Equal(t, "scripts/gh.sh", h.PreScript, "overlay should match on runtime.forge even when event is nil")
	assert.Nil(t, h.Overlays, "overlays should be consumed after resolution")
}

func TestResolveOverlays_EmptyOverlaysNoop(t *testing.T) {
	h := &Harness{
		Agent:     "agents/test.md",
		Role:      "fix",
		PreScript: "scripts/common.sh",
	}
	err := h.ResolveOverlays(map[string]any{"source": map[string]any{"system": "github"}}, "", nil)
	require.NoError(t, err)
	assert.Equal(t, "scripts/common.sh", h.PreScript)
}

func TestResolveOverlays_RuntimeForge(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "fix",
		Overlays: []OverlayEntry{
			{When: `runtime.forge == "github"`, ForgeConfig: ForgeConfig{PreScript: "scripts/gh.sh"}},
			{When: `runtime.forge == "gitlab"`, ForgeConfig: ForgeConfig{PreScript: "scripts/gl.sh"}},
		},
	}
	event := map[string]any{"source": map[string]any{"system": "jira"}}
	err := h.ResolveOverlays(event, "github", nil)
	require.NoError(t, err)
	assert.Equal(t, "scripts/gh.sh", h.PreScript)
}

func TestResolveOverlays_ConfigVariable(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "fix",
		Overlays: []OverlayEntry{
			{When: `has(config.tracker) && has(config.tracker.jira)`, ForgeConfig: ForgeConfig{PreScript: "scripts/jira.sh"}},
			{When: `has(config.tracker) && has(config.tracker.github)`, ForgeConfig: ForgeConfig{PreScript: "scripts/gh.sh"}},
		},
	}
	event := map[string]any{"source": map[string]any{"system": "jira"}}
	config := map[string]any{"tracker": map[string]any{"jira": map[string]any{}}}
	err := h.ResolveOverlays(event, "github", config)
	require.NoError(t, err)
	assert.Equal(t, "scripts/jira.sh", h.PreScript)
}

func TestResolveOverlays_CombinedWhenExpression(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "fix",
		Overlays: []OverlayEntry{
			{When: `event.source.system == "jira" && runtime.forge == "github"`, ForgeConfig: ForgeConfig{
				PreScript: "scripts/jira-on-gh.sh",
				Skills:    []SkillEntry{{Source: "skills/jira-read"}},
			}},
			{When: `event.source.system == "github"`, ForgeConfig: ForgeConfig{PreScript: "scripts/gh.sh"}},
		},
	}
	event := map[string]any{"source": map[string]any{"system": "jira"}}
	err := h.ResolveOverlays(event, "github", nil)
	require.NoError(t, err)
	assert.Equal(t, "scripts/jira-on-gh.sh", h.PreScript)
	require.Len(t, h.Skills, 1)
	assert.Equal(t, "skills/jira-read", h.Skills[0].Source)
}

// TestResolveOverlays_CELErrorSkipsToFallback verifies that a CEL evaluation
// error in an earlier overlay (e.g., accessing event.source.system when event
// is empty) does not abort resolution — the error is logged as non-matching,
// and a broader fallback overlay can still match. This matches the
// MatchHarnesses pattern in harnessdispatch/enumerate.go and supports the
// more-specific-first pattern documented in bring-your-own-agent.md.
func TestResolveOverlays_CELErrorSkipsToFallback(t *testing.T) {
	h := &Harness{
		Agent:     "agents/test.md",
		Role:      "fix",
		PreScript: "scripts/common.sh",
		Overlays: []OverlayEntry{
			// More-specific overlay: references event.source.system which will
			// error when event is empty (no such key).
			{When: `event.source.system == "jira" && runtime.forge == "github"`, ForgeConfig: ForgeConfig{
				PreScript: "scripts/jira-on-gh.sh",
			}},
			// Broader fallback: conditioned only on runtime.forge, always evaluable.
			{When: `runtime.forge == "github"`, ForgeConfig: ForgeConfig{
				PreScript: "scripts/gh-fallback.sh",
			}},
		},
	}
	// Empty event: event.source.system access will error on the first overlay.
	// The fallback overlay should still match.
	err := h.ResolveOverlays(map[string]any{}, "github", nil)
	require.NoError(t, err)
	assert.Equal(t, "scripts/gh-fallback.sh", h.PreScript,
		"fallback overlay should match when earlier overlay has a CEL eval error")
	assert.Nil(t, h.Overlays, "overlays should be consumed after resolution")
}

// TestResolveOverlays_CELErrorAllFail verifies that when all overlays fail
// with CEL evaluation errors, no overlay is applied and the harness retains
// its original values.
func TestResolveOverlays_CELErrorAllFail(t *testing.T) {
	h := &Harness{
		Agent:     "agents/test.md",
		Role:      "fix",
		PreScript: "scripts/common.sh",
		Overlays: []OverlayEntry{
			{When: `event.source.system == "jira"`, ForgeConfig: ForgeConfig{PreScript: "scripts/jira.sh"}},
			{When: `event.source.system == "github"`, ForgeConfig: ForgeConfig{PreScript: "scripts/gh.sh"}},
		},
	}
	// Empty event: both overlays will fail on event.source access.
	err := h.ResolveOverlays(map[string]any{}, "", nil)
	require.NoError(t, err)
	assert.Equal(t, "scripts/common.sh", h.PreScript,
		"harness should retain original values when all overlays fail")
	assert.Nil(t, h.Overlays, "overlays should be consumed even when all fail")
}

// --- BuildConfigMap tests ---

func TestBuildConfigMap_NilConfig(t *testing.T) {
	t.Parallel()
	assert.Nil(t, BuildConfigMap(nil))
}

func TestBuildConfigMap_PerRepoConfig(t *testing.T) {
	t.Parallel()
	cfg := config.NewPerRepoConfig([]string{"triage", "code"}, "org/repo")
	pr, ok := cfg.(config.PerRepoConfigReader)
	require.True(t, ok)
	// Set per-repo specific fields via the writer interface.
	if w, ok := cfg.(config.PerRepoConfigWriter); ok {
		w.SetRuntime("claude")
	}
	_ = pr // verify type assertion works

	m := BuildConfigMap(cfg)
	require.NotNil(t, m)
	assert.Equal(t, "claude", m["runtime"])
	roles, ok := m["roles"].([]any)
	require.True(t, ok)
	assert.Contains(t, roles, "triage")
	assert.Contains(t, roles, "code")
}

func TestBuildConfigMap_AllFields(t *testing.T) {
	t.Parallel()
	// Test that BuildConfigMap exposes all non-sensitive per-repo config
	// fields (PR #6285: removed 4-key whitelist).
	cfg := config.NewPerRepoConfig([]string{"triage"}, "org/repo")

	// Set fields via writer interface
	if w, ok := cfg.(config.PerRepoConfigWriter); ok {
		w.SetRuntime("claude")
		w.SetKillSwitch(true)
		w.SetAgents([]config.AgentEntry{
			{Name: "my-agent", Source: "https://example.com/agent.yaml"},
		})
		w.SetAllowedRemoteResources([]string{"https://example.com/*"})
	}

	m := BuildConfigMap(cfg)
	require.NotNil(t, m)

	// Core fields
	assert.Equal(t, "claude", m["runtime"])
	roles, ok := m["roles"].([]any)
	require.True(t, ok)
	assert.Contains(t, roles, "triage")

	// Operational fields
	assert.Equal(t, "1", m["version"])
	assert.Equal(t, true, m["kill_switch"])

	// Agent entries
	agents, ok := m["agents"].([]any)
	require.True(t, ok)
	require.Len(t, agents, 1)
	agentMap, ok := agents[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "my-agent", agentMap["name"])
	assert.Equal(t, "https://example.com/agent.yaml", agentMap["source"])

	// Security policies
	arr, ok := m["allowed_remote_resources"].([]any)
	require.True(t, ok)
	assert.Contains(t, arr, "https://example.com/*")

	// Tracker config (set by NewPerRepoConfig): the default
	// allowlist includes both upstreams; the target repo is always implicitly
	// allowed and needs no entry.
	tracker, ok := m["tracker"].(map[string]any)
	require.True(t, ok)
	github, ok := tracker["github"].(map[string]any)
	require.True(t, ok)
	targets, ok := github["allowed_targets"].(map[string]any)
	require.True(t, ok)
	repos, ok := targets["repos"].([]any)
	require.True(t, ok)
	assert.Equal(t, []any{"fullsend-ai/fullsend", "fullsend-ai/agents"}, repos)
	assert.NotContains(t, repos, "org/repo")
	assert.NotContains(t, m, "create_issues")
}

// TestBuildConfigMap_EntityConfig checks that overlays see the canonical
// connections and entity sources the same way for a legacy tracker.jira
// block (normalized in memory) and its explicit equivalent, without
// endpoints or credentials, and that config.tracker is only the raw legacy
// block: it is not synthesized for the explicit form.
func TestBuildConfigMap_EntityConfig(t *testing.T) {
	t.Parallel()
	const legacy = `tracker:
  jira:
    base_url: https://jira-host.example.net
    api_url: https://gateway-host.example.net
    project: PROJ
    poll:
      enabled: true
`
	const explicit = `connections:
  jira:
    kind: jira
    base_url: https://jira-host.example.net
    api_url: https://gateway-host.example.net
  vault:
    kind: vault
    vault_address: https://vault-host.example.net
entity_sources:
  jira:
    projects: [PROJ]
    query: 'statusCategory != Done ORDER BY updated DESC'
    discovery: true
`
	build := func(t *testing.T, body string) map[string]any {
		t.Helper()
		cfg, err := config.ParsePerRepoConfig([]byte(body))
		require.NoError(t, err)
		m := BuildConfigMap(cfg)
		require.NotNil(t, m)
		return m
	}
	for _, tc := range []struct {
		name, body, origin string
		tracker            bool
	}{
		{name: "legacy tracker", body: legacy, origin: "translated", tracker: true},
		{name: "explicit", body: explicit, origin: "explicit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := build(t, tc.body)
			conns, ok := m["connections"].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, map[string]any{"kind": "jira", "origin": tc.origin}, conns["jira"],
				"a connection exposes only its kind and origin")
			sources, ok := m["entity_sources"].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, map[string]any{
				"connection": "jira", "projects": []any{"PROJ"}, "discovery": true, "origin": tc.origin,
			}, sources["jira"])
			_, hasTracker := m["tracker"]
			assert.Equal(t, tc.tracker, hasTracker, "config.tracker is the raw legacy block only")

			rendered := fmt.Sprintf("%v", m)
			for _, host := range []string{"jira-host", "gateway-host", "vault-host"} {
				assert.NotContains(t, rendered, host, "endpoints are not exposed")
			}

			// The same canonical condition matches both shapes.
			ok, err := EvaluateOverlay(`has(config.connections) && has(config.connections.jira) && config.connections.jira.kind == "jira"`, map[string]any{}, "github", m)
			require.NoError(t, err)
			assert.True(t, ok)
		})
	}

	t.Run("vault connection exposes only kind and origin", func(t *testing.T) {
		t.Parallel()
		conns := build(t, explicit)["connections"].(map[string]any)
		assert.Equal(t, map[string]any{"kind": "vault", "origin": "explicit"}, conns["vault"])
	})
	t.Run("forge source repositories and disabled discovery", func(t *testing.T) {
		t.Parallel()
		m := build(t, "connections:\n  ghe:\n    kind: github\n    base_url: https://ghe-host.example.net\n"+
			"entity_sources:\n  work:\n    connection: ghe\n    repositories: [owner/repo]\n    query: 'is:open'\n    discovery: false\n")
		sources := m["entity_sources"].(map[string]any)
		assert.Equal(t, map[string]any{
			"connection": "ghe", "repositories": []any{"owner/repo"}, "discovery": false, "origin": "explicit",
		}, sources["work"])
		assert.NotContains(t, fmt.Sprintf("%v", m), "ghe-host")
	})
	t.Run("unresolvable configuration omits the canonical maps", func(t *testing.T) {
		t.Parallel()
		m := build(t, legacy+"entity_sources:\n  work:\n    connection: jira\n    projects: [A]\n    query: ''\n")
		assert.NotContains(t, m, "connections")
		assert.NotContains(t, m, "entity_sources")
	})
	t.Run("no entity configuration", func(t *testing.T) {
		t.Parallel()
		m := build(t, "runtime: claude\n")
		assert.NotContains(t, m, "connections")
		assert.NotContains(t, m, "entity_sources")
	})
}

// TestBuildConfigMap_AllowlistShapes pins the effective allowlist
// BuildConfigMap exposes to overlay CEL (AISDLC-512): fullsend's default
// prefixes are ensured on top of a non-empty layered list — including the
// headline shape of a non-empty config.yaml list over a base layer's
// allowed_remote_resources: [], where the raw accessor returns the overlay
// entries alone — while an explicit [] stays deny-all and omits the key.
func TestBuildConfigMap_AllowlistShapes(t *testing.T) {
	t.Parallel()
	const overlayPrefix = "https://overlay.example.com/"

	shapes := []struct {
		name        string
		base        string // config.base.yaml contents; empty means the file is absent
		overlay     string // config.yaml contents
		wantPresent []string
		wantOmitted bool
	}{
		{
			name:    "non-empty list over base empty list",
			base:    "allowed_remote_resources: []\n",
			overlay: "allowed_remote_resources:\n  - " + overlayPrefix + "\n",
			wantPresent: append([]string{overlayPrefix},
				config.DefaultAllowedRemoteResources()...),
		},
		{
			name:        "omitted list",
			overlay:     "roles: [coder]\n",
			wantPresent: config.DefaultAllowedRemoteResources(),
		},
		{
			name:        "explicit empty list",
			overlay:     "allowed_remote_resources: []\n",
			wantOmitted: true,
		},
	}

	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(
				filepath.Join(dir, config.OverlayConfigFile), []byte(shape.overlay), 0o644))
			if shape.base != "" {
				require.NoError(t, os.WriteFile(
					filepath.Join(dir, config.BaseConfigFile), []byte(shape.base), 0o644))
			}
			cfg, err := config.LoadConfig(dir, config.LoadOpts{MissingOK: true})
			require.NoError(t, err)

			m := BuildConfigMap(cfg)
			require.NotNil(t, m)
			if shape.wantOmitted {
				assert.NotContains(t, m, "allowed_remote_resources",
					"an explicit [] stays deny-all and must omit the key")
				return
			}
			arr, ok := m["allowed_remote_resources"].([]any)
			require.True(t, ok, "allowed_remote_resources must be exposed to overlay CEL")
			for _, want := range shape.wantPresent {
				assert.Contains(t, arr, want)
			}
		})
	}
}

func TestBuildConfigMap_TrackerProviders(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		yaml string
		want map[string]any
	}{
		{
			name: "github",
			yaml: "tracker:\n  github:\n    allowed_targets:\n      orgs: [acme]\n      repos: [other/repo]\n",
			want: map[string]any{"github": map[string]any{"allowed_targets": map[string]any{
				"orgs": []any{"acme"}, "repos": []any{"other/repo"},
			}}},
		},
		{
			name: "gitlab",
			yaml: "tracker:\n  gitlab:\n    allowed_targets:\n      groups: [grp]\n      repos: [grp/sub/proj]\n",
			want: map[string]any{"gitlab": map[string]any{"allowed_targets": map[string]any{
				"groups": []any{"grp"}, "repos": []any{"grp/sub/proj"},
			}}},
		},
		{
			name: "jira",
			yaml: "tracker:\n  jira:\n    allowed_targets:\n      projects: [PROJ]\n",
			want: map[string]any{"jira": map[string]any{"allowed_targets": map[string]any{
				"projects": []any{"PROJ"},
			}}},
		},
		{
			name: "empty allowed_targets keeps the provider key",
			yaml: "tracker:\n  gitlab:\n    allowed_targets: {}\n",
			want: map[string]any{"gitlab": map[string]any{}},
		},
		{
			name: "empty provider block selects the provider",
			yaml: "tracker:\n  jira: {}\n",
			want: map[string]any{"jira": map[string]any{}},
		},
		{
			name: "unset",
			yaml: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := config.ParsePerRepoConfig([]byte("version: \"1\"\n" + tc.yaml))
			require.NoError(t, err)
			m := BuildConfigMap(cfg)
			if tc.want == nil {
				assert.NotContains(t, m, "tracker")
				assert.NotContains(t, m, "tracking")
				return
			}
			assert.Equal(t, tc.want, m["tracker"])
		})
	}
}

func TestBuildConfigMap_ForgeAndTracker(t *testing.T) {
	t.Parallel()
	yamlData := []byte(`
version: "1"
forge: github
tracker:
  jira: {}
roles:
  - triage
`)
	cfg, err := config.ParsePerRepoConfig(yamlData)
	require.NoError(t, err)

	m := BuildConfigMap(cfg)
	require.NotNil(t, m)
	assert.Equal(t, "github", m["forge"])
	assert.Equal(t, map[string]any{"jira": map[string]any{}}, m["tracker"])
}

func TestBuildConfigMap_EmptyFieldsOmitted(t *testing.T) {
	t.Parallel()
	// Config with only roles (no forge, tracker) — empty fields
	// should not appear in the map. Runtime defaults to "claude".
	yamlData := []byte(`
version: "1"
roles:
  - code
`)
	cfg, err := config.ParsePerRepoConfig(yamlData)
	require.NoError(t, err)

	m := BuildConfigMap(cfg)
	require.NotNil(t, m)
	_, hasForge := m["forge"]
	assert.False(t, hasForge, "forge should not be in map when empty")
	_, hasTracker := m["tracker"]
	assert.False(t, hasTracker, "tracker should not be in map when empty")
	// Runtime defaults to "claude" so it should be present
	assert.Equal(t, "claude", m["runtime"])
}

// --- validateOverlayForgeConfig coverage ---

func TestValidateOverlayForgeConfig_PolicyURLWithoutHash(t *testing.T) {
	fc := &ForgeConfig{
		Policy: "https://example.com/policy.yaml",
	}
	err := validateOverlayForgeConfig(0, fc)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlays[0].policy URL must include #sha256=")
}

func TestValidateOverlayForgeConfig_PolicyURLWithHash(t *testing.T) {
	fc := &ForgeConfig{
		Policy: "https://example.com/policy.yaml#sha256=e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
	}
	err := validateOverlayForgeConfig(0, fc)
	require.NoError(t, err)
}

func TestValidateOverlayForgeConfig_PolicyLocalPath(t *testing.T) {
	fc := &ForgeConfig{
		Policy: "policies/sandbox.yaml",
	}
	err := validateOverlayForgeConfig(0, fc)
	require.NoError(t, err)
}

func TestValidateOverlayForgeConfig_PostScriptURL(t *testing.T) {
	fc := &ForgeConfig{
		PostScript: "https://example.com/post.sh",
	}
	err := validateOverlayForgeConfig(0, fc)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlays[0].post_script must be a local path, not a URL")
}

func TestValidateOverlayForgeConfig_SkillURLWithoutHash(t *testing.T) {
	fc := &ForgeConfig{
		Skills: []SkillEntry{{Source: "https://example.com/skill"}},
	}
	err := validateOverlayForgeConfig(0, fc)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlays[0].skills[0] URL must include #sha256=")
}

func TestValidateOverlayForgeConfig_SkillURLWithHash(t *testing.T) {
	fc := &ForgeConfig{
		Skills: []SkillEntry{{Source: "https://example.com/skill#sha256=e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}},
	}
	err := validateOverlayForgeConfig(0, fc)
	require.NoError(t, err)
}

func TestValidateOverlayForgeConfig_ProviderURLWithoutHash(t *testing.T) {
	fc := &ForgeConfig{
		Providers: []string{"https://example.com/provider.yaml"},
	}
	err := validateOverlayForgeConfig(0, fc)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlays[0].providers[0] URL must include #sha256=")
}

func TestValidateOverlayForgeConfig_ProviderURLWithHash(t *testing.T) {
	fc := &ForgeConfig{
		Providers: []string{"https://example.com/provider.yaml#sha256=e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
	}
	err := validateOverlayForgeConfig(0, fc)
	require.NoError(t, err)
}

func TestValidateOverlayForgeConfig_OpenShellProfileURLWithoutHash(t *testing.T) {
	fc := &ForgeConfig{
		OpenShell: &OpenShellConfig{
			Profiles: []string{"https://example.com/profile.yaml"},
		},
	}
	err := validateOverlayForgeConfig(0, fc)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlays[0].openshell.profiles[0] URL must include #sha256=")
}

func TestValidateOverlayForgeConfig_OpenShellProfileWithHash(t *testing.T) {
	fc := &ForgeConfig{
		OpenShell: &OpenShellConfig{
			Profiles: []string{"https://example.com/profile.yaml#sha256=e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
		},
	}
	err := validateOverlayForgeConfig(0, fc)
	require.NoError(t, err)
}

func TestValidateOverlayForgeConfig_HostFileMissingSrc(t *testing.T) {
	fc := &ForgeConfig{
		HostFiles: []HostFile{{Src: "", Dest: "/tmp/run/secrets/token"}},
	}
	err := validateOverlayForgeConfig(0, fc)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlays[0].host_files[0]: src is required")
}

func TestValidateOverlayForgeConfig_HostFileMissingDest(t *testing.T) {
	fc := &ForgeConfig{
		HostFiles: []HostFile{{Src: "env/token.env", Dest: ""}},
	}
	err := validateOverlayForgeConfig(0, fc)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlays[0].host_files[0]: dest is required")
}

func TestValidateOverlayForgeConfig_HostFileURLSrc(t *testing.T) {
	fc := &ForgeConfig{
		HostFiles: []HostFile{{Src: "https://example.com/token.env", Dest: "/tmp/run/secrets/token"}},
	}
	err := validateOverlayForgeConfig(0, fc)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlays[0].host_files[0].src must be a local path, not a URL")
}

func TestValidateOverlayForgeConfig_HostFileValid(t *testing.T) {
	fc := &ForgeConfig{
		HostFiles: []HostFile{{Src: "env/token.env", Dest: "/tmp/run/secrets/token"}},
	}
	err := validateOverlayForgeConfig(0, fc)
	require.NoError(t, err)
}

func TestValidateOverlayForgeConfig_ValidationLoopMissingScript(t *testing.T) {
	fc := &ForgeConfig{
		ValidationLoop: &ValidationLoop{Script: ""},
	}
	err := validateOverlayForgeConfig(0, fc)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlays[0].validation_loop.script is required when validation_loop is set")
}

func TestValidateOverlayForgeConfig_ValidationLoopMissingScriptInherits(t *testing.T) {
	fc := &ForgeConfig{
		ValidationLoop: &ValidationLoop{Schema: "schemas/custom.json"},
	}
	err := validateOverlayForgeConfigInherit(0, fc, true)
	require.NoError(t, err)
}

func TestValidateOverlayForgeConfig_ValidationLoopScriptURL(t *testing.T) {
	fc := &ForgeConfig{
		ValidationLoop: &ValidationLoop{Script: "https://example.com/validate.sh"},
	}
	err := validateOverlayForgeConfig(0, fc)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlays[0].validation_loop.script must be a local path, not a URL")
}

func TestValidateOverlayForgeConfig_ValidationLoopSchemaURL(t *testing.T) {
	fc := &ForgeConfig{
		ValidationLoop: &ValidationLoop{
			Script: "scripts/validate.sh",
			Schema: "https://example.com/schema.json",
		},
	}
	err := validateOverlayForgeConfig(0, fc)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlays[0].validation_loop.schema must be a local path, not a URL")
}

func TestValidateOverlayForgeConfig_ValidationLoopValid(t *testing.T) {
	fc := &ForgeConfig{
		ValidationLoop: &ValidationLoop{
			Script: "scripts/validate.sh",
			Schema: "schemas/output.json",
		},
	}
	err := validateOverlayForgeConfig(0, fc)
	require.NoError(t, err)
}

func TestValidateOverlayForgeConfig_EmptyForgeConfig(t *testing.T) {
	fc := &ForgeConfig{}
	err := validateOverlayForgeConfig(0, fc)
	require.NoError(t, err)
}

func TestValidateOverlayForgeConfig_SecondIndex(t *testing.T) {
	fc := &ForgeConfig{
		PreScript: "https://example.com/pre.sh",
	}
	err := validateOverlayForgeConfig(1, fc)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlays[1].pre_script must be a local path, not a URL")
}

func TestBuildConfigMap_AgentSettings(t *testing.T) {
	t.Parallel()
	cfg, err := config.ParsePerRepoConfig([]byte(`# fullsend per-repo configuration
version: "1"
runtime: pi
agents:
  - name: triage
    model: xai-vertex/xai/grok-4.6
  - source: harness/lint.yaml
    runtime: claude
    effort: high
`))
	require.NoError(t, err)
	m := BuildConfigMap(cfg)
	require.NotNil(t, m)
	assert.Equal(t, []any{
		map[string]any{"name": "triage", "model": "xai-vertex/xai/grok-4.6"},
		map[string]any{"source": "harness/lint.yaml", "runtime": "claude", "effort": "high"},
	}, m["agents"])
}

func TestRegisteredAgents_SkipsOverrideOnlyEntries(t *testing.T) {
	t.Parallel()
	cfg, err := config.ParsePerRepoConfig([]byte(`# fullsend per-repo configuration
version: "1"
agents:
  - name: triage
    model: sonnet
  - source: harness/lint.yaml
    model: haiku
  - name: retro
    enabled: false
`))
	require.NoError(t, err)
	registered, err := RegisteredAgents(cfg)
	require.NoError(t, err)
	// Only the sourced custom harness is a registered agent; the built-in
	// tuning entry and the disable-only entry are not enumerated.
	require.Len(t, registered, 1)
	assert.Equal(t, "lint", registered[0].Name)
	assert.Equal(t, "haiku", registered[0].Entry.Model)
}
