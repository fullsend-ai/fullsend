package repos

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestInstall_WritesCodeOwnersFile(t *testing.T) {
	fc := newFakeClientWithRepo()
	fc.FileContents["acme/widgets/CODEOWNERS"] = []byte("* @acme/all\n")
	cfg := baseCfg()
	cfg.CodeOwners = []string{"@acme/admins"}
	sc := &spyScaffoldCommit{}

	_, err := Install(context.Background(), cfg, fc, sc.fn(), noopProgress)
	require.NoError(t, err)
	idx := slices.IndexFunc(sc.files, func(f forge.TreeFile) bool { return f.Path == "CODEOWNERS" })
	require.GreaterOrEqual(t, idx, 0, "scaffold commit has no CODEOWNERS")
	content := string(sc.files[idx].Content)
	assert.True(t, strings.HasPrefix(content, "* @acme/all\n\n"+codeOwnersBlockBegin))
	assert.Contains(t, content, "repos.yaml @acme/admins\n")
	assert.Contains(t, content, "/.github/workflows/fullsend.yaml @acme/admins\n")
	assert.Contains(t, content, "/.github/workflows/fullsend.yml @acme/admins\n")
}

func TestVendoredCodeOwners_InstallAndProtection(t *testing.T) {
	ctx := context.Background()
	fc := newFakeClientWithRepo()
	cfg := baseCfg()
	cfg.VendorBinary = true
	cfg.CodeOwners = []string{"@alice"}
	sc := &spyScaffoldCommit{}
	_, err := Install(ctx, cfg, fc, sc.fn(), noopProgress)
	require.NoError(t, err)
	idx := slices.IndexFunc(sc.files, func(f forge.TreeFile) bool { return f.Path == ".github/CODEOWNERS" })
	require.GreaterOrEqual(t, idx, 0)
	block := sc.files[idx].Content
	for _, pattern := range []string{
		"/.github/workflows/reusable-*.yml", "/.defaults/", "/.fullsend/.defaults/",
		"/.fullsend/bin/fullsend", "/.fullsend/vendor-manifest.yaml",
	} {
		assert.Contains(t, string(block), pattern+" @alice\n")
	}

	resolved := ResolvedConfig{Owner: cfg.Owner, Repo: cfg.Repo, Forge: ForgeGitHub,
		ForgeConfig: ForgeConfig{Client: fc}, Vendor: true, CodeOwners: cfg.CodeOwners}
	full := cfg.Owner + "/" + cfg.Repo
	fc.BranchRulesets[full+"/main"] = []forge.BranchRuleset{protectedRuleset()}
	seedManagedCodeOwners(t, fc, cfg.Owner, cfg.Repo, cfg.Forge, cfg.CodeOwners)
	assert.False(t, CheckManifestProtection(ctx, resolved, "main").Satisfied())
	files, _, err := convergeCodeOwnersFile(ctx, resolved, false, noopProgress)
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Equal(t, block, files[0].Content)
	fc.FileContents[full+"/.github/CODEOWNERS"] = block
	assert.True(t, CheckManifestProtection(ctx, resolved, "main").Satisfied())
}

func TestInstall_CodeOwnersErrorStopsBeforeWrites(t *testing.T) {
	fc := newFakeClientWithRepo()
	fc.GetFileContentErrors = map[string]error{"acme/widgets/.github/CODEOWNERS": errors.New("boom")}
	cfg := baseCfg()
	cfg.CodeOwners = []string{"@acme/admins"}
	sc := &spyScaffoldCommit{}

	_, err := Install(context.Background(), cfg, fc, sc.fn(), noopProgress)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "planning code owners")
	assert.Empty(t, fc.Variables)
	assert.Empty(t, sc.files)
}

func TestConverge_GitHub_CodeOwnersAndManifestProtection(t *testing.T) {
	fc, m := installedWithDeclaredRegion(t, "us-central1")
	m.GitHub.CodeOwners = []string{"@alice"}
	fc.Repos = append(fc.Repos, forge.Repository{FullName: "acme/api", Name: "api", DefaultBranch: "main"})

	var lines []string
	progress := func(_, _, msg string) { lines = append(lines, msg) }
	run := func(dryRun, require bool) (*ConvergeBatchResult, *spyScaffoldCommit) {
		cfg := withoutInferenceInputs(convergeCfgWithDefaults(m))
		cfg.DryRun = dryRun
		cfg.RequireManifestProtection = require
		sc := &spyScaffoldCommit{}
		result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), progress)
		if err != nil {
			t.Fatalf("Converge error: %v", err)
		}
		return result, sc
	}

	// Dry run: plans the code owners file and reports the missing ruleset.
	result, sc := run(true, false)
	require.Empty(t, result.Failed())
	assert.Empty(t, sc.files)
	cr := result.Results[0]
	require.NotNil(t, cr.ManifestProtection)
	assert.False(t, cr.ManifestProtection.Satisfied())
	assert.True(t, slices.ContainsFunc(cr.Actions, func(a ComponentAction) bool {
		return a.Component == codeOwnersComponent && a.Action == "add"
	}), "dry run does not plan code owners: %+v", cr.Actions)
	assert.True(t, slices.ContainsFunc(lines, func(l string) bool {
		return strings.HasPrefix(l, "manifest protection requirements not met for the current caller: no active ruleset on main")
	}), "no protection line in %v", lines)

	// Required: refused before any write.
	varsBefore := len(fc.Variables)
	result, sc = run(false, true)
	require.Len(t, result.Failed(), 1)
	assert.ErrorIs(t, result.Failed()[0].Error, ErrManifestUnprotected)
	assert.Empty(t, sc.files)
	assert.Len(t, fc.Variables, varsBefore)

	// Live run without the requirement delivers the file.
	result, sc = run(false, false)
	require.Empty(t, result.Failed())
	idx := slices.IndexFunc(sc.files, func(f forge.TreeFile) bool { return f.Path == ".github/CODEOWNERS" })
	require.GreaterOrEqual(t, idx, 0)
	fc.FileContents["acme/api/.github/CODEOWNERS"] = sc.files[idx].Content

	// With the ruleset, the requirement holds and the repository is current.
	fc.BranchRulesets["acme/api/main"] = []forge.BranchRuleset{protectedRuleset()}
	result, _ = run(false, true)
	require.Empty(t, result.Failed())
	assert.Len(t, result.AlreadyCurrent(), 1, "%+v", result.Results[0].Actions)
	assert.True(t, result.Results[0].ManifestProtection.Satisfied())

	status, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	require.NoError(t, err)
	assert.Empty(t, status.Repos[0].Drifts)
	require.NotNil(t, status.Repos[0].ManifestProtection)
	assert.True(t, status.Repos[0].ManifestProtection.Satisfied)
}

func TestConverge_FreshDryRunPlansCodeOwners(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	m := newConvergeManifest("acme/api")
	m.GitHub.CodeOwners = []string{"@acme/admins"}
	cfg := convergeCfgWithDefaults(m)
	cfg.DryRun = true

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
	require.NoError(t, err)
	require.Empty(t, result.Failed())
	cr := result.Results[0]
	assert.True(t, cr.Installed)
	assert.True(t, slices.ContainsFunc(cr.Actions, func(a ComponentAction) bool {
		return a.Component == codeOwnersComponent && a.Detail == "would add code owners entries for repos.yaml and the managed workflow files in .github/CODEOWNERS (@acme/admins)"
	}), "%+v", cr.Actions)
	require.NotNil(t, cr.ManifestProtection)
	assert.False(t, cr.ManifestProtection.Satisfied())
}

func TestConverge_FreshDryRunCodeOwnersError(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	fc.FileContents["acme/api/.github/CODEOWNERS"] = []byte(codeOwnersBlockBegin + "\n")
	m := newConvergeManifest("acme/api")
	m.GitHub.CodeOwners = []string{"@acme/admins"}
	cfg := convergeCfgWithDefaults(m)
	cfg.DryRun = true

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
	require.NoError(t, err)
	require.Len(t, result.Failed(), 1)
	assert.Contains(t, result.Failed()[0].Error.Error(), "incomplete fullsend managed block")
}
