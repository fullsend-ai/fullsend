package repos

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
)

func TestBuildScaffoldPRMetadata_FreshInstall(t *testing.T) {
	fc := forge.NewFakeClient()
	notInstalled := false
	meta := BuildScaffoldPRMetadata(context.Background(), fc, "acme", "widget", "v0.28.0",
		ScaffoldMetadataOpts{GuardInstalled: &notInstalled})

	assert.Equal(t, "chore: initialize fullsend per-repo installation", meta.CommitMsg)
	assert.Equal(t, "chore: initialize fullsend per-repo installation", meta.PRTitle)
	assert.Contains(t, meta.PRBody, "adds the fullsend scaffold files")
	assert.Equal(t, "fullsend/scaffold-install", meta.Branch)
}

func TestUninstallPRMetadata(t *testing.T) {
	meta := UninstallPRMetadata(ForgeGitHub)

	assert.Equal(t, "chore: remove fullsend workflow", meta.CommitMsg)
	assert.Equal(t, "chore: remove fullsend workflow", meta.PRTitle)
	assert.Contains(t, meta.PRBody, "This PR removes the fullsend scaffold files")
	assert.Contains(t, meta.PRBody, "workflow teardown")
	assert.Contains(t, meta.PRBody, "variables")
	// Reuses DefaultScaffoldBranch (not a distinct uninstall branch) so the
	// already-deployed per-repo shim exclusion (head.ref ==
	// "fullsend/scaffold-install") also covers uninstall PRs.
	assert.Equal(t, DefaultScaffoldBranch, meta.Branch)
}

func TestBuildScaffoldPRMetadata_FreshInstallNoOpts(t *testing.T) {
	fc := forge.NewFakeClient()
	// No opts → defaults to fresh install.
	meta := BuildScaffoldPRMetadata(context.Background(), fc, "acme", "widget", "v0.28.0")

	assert.Equal(t, "chore: initialize fullsend per-repo installation", meta.CommitMsg)
	assert.Equal(t, "fullsend/scaffold-install", meta.Branch)
}

func TestBuildScaffoldPRMetadata_UpgradeWithBothVersions(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.FileContents = map[string][]byte{
		"acme/widget/.github/workflows/fullsend.yaml": []byte(
			"uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@abc123 # v0.25.2\n"),
	}
	installed := true
	meta := BuildScaffoldPRMetadata(context.Background(), fc, "acme", "widget", "v0.28.0",
		ScaffoldMetadataOpts{GuardInstalled: &installed})

	assert.Equal(t, "chore: bump fullsend from v0.25.2 to v0.28.0", meta.CommitMsg)
	assert.Equal(t, "chore: bump fullsend from v0.25.2 to v0.28.0", meta.PRTitle)
	assert.Contains(t, meta.PRBody, "from v0.25.2 to v0.28.0")
	assert.Equal(t, "fullsend/bump-v0.28.0", meta.Branch)
}

func TestBuildScaffoldPRMetadata_UpgradeWithNewVersionOnly(t *testing.T) {
	fc := forge.NewFakeClient()
	installed := true
	meta := BuildScaffoldPRMetadata(context.Background(), fc, "acme", "widget", "v0.28.0",
		ScaffoldMetadataOpts{GuardInstalled: &installed})

	// The installed version is unknown, so the change may not be a version
	// bump at all; it must not be described as one (#9901).
	assert.Equal(t, "chore: update fullsend per-repo installation", meta.CommitMsg)
	assert.Equal(t, "chore: update fullsend per-repo installation", meta.PRTitle)
	assert.NotContains(t, meta.CommitMsg, "bump")
	assert.Equal(t, DefaultScaffoldBranch, meta.Branch)
}

func TestBuildScaffoldPRMetadata_UpgradeSameVersion(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.FileContents = map[string][]byte{
		"acme/widget/.github/workflows/fullsend.yaml": []byte(
			"uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@abc123 # v0.28.0\n"),
	}
	installed := true
	meta := BuildScaffoldPRMetadata(context.Background(), fc, "acme", "widget", "v0.28.0",
		ScaffoldMetadataOpts{GuardInstalled: &installed})

	// A config-only change on an install already at the new version is not
	// a bump (#9901).
	assert.Equal(t, "chore: update fullsend per-repo installation", meta.CommitMsg)
	assert.Equal(t, "chore: update fullsend per-repo installation", meta.PRTitle)
	assert.Contains(t, meta.PRBody, "updates the fullsend scaffold files")
	assert.Equal(t, DefaultScaffoldBranch, meta.Branch)
}

func TestBuildScaffoldPRMetadata_GitLabSameVersion(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.FileContents = map[string][]byte{
		"group/project/" + fullsendPipelineInclude: []byte(
			"---\n# fullsend-ref: 0123456789abcdef0123456789abcdef01234567 (v0.57.1)\nstages: [fullsend]\n"),
	}
	installed := true
	meta := BuildScaffoldPRMetadata(context.Background(), fc, "group", "project", "v0.57.1",
		ScaffoldMetadataOpts{GuardInstalled: &installed})

	assert.Equal(t, "chore: update fullsend per-repo installation", meta.CommitMsg)
	assert.Equal(t, DefaultScaffoldBranch, meta.Branch)
}

func TestBuildScaffoldPRMetadata_GitLabUpgrade(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.FileContents = map[string][]byte{
		"group/project/" + fullsendPipelineInclude: []byte(
			"---\n# fullsend-ref: 0123456789abcdef0123456789abcdef01234567 (v0.56.0)\nstages: [fullsend]\n"),
	}
	installed := true
	meta := BuildScaffoldPRMetadata(context.Background(), fc, "group", "project", "v0.57.1",
		ScaffoldMetadataOpts{GuardInstalled: &installed})

	assert.Equal(t, "chore: bump fullsend from v0.56.0 to v0.57.1", meta.CommitMsg)
	assert.Equal(t, "fullsend/bump-v0.57.1", meta.Branch)
}

// A repo pinned to a release that differs from the running CLI is rendered
// at the pin, not the CLI tag. A config-only change delivers no versioned
// file, so it must not be titled as a bump to the CLI release (#9901).
func TestBuildScaffoldPRMetadata_PinnedRepoConfigOnlyChange(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.FileContents = map[string][]byte{
		"acme/widget/.github/workflows/fullsend.yaml": []byte(
			"uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@abc123 # v0.56.0\n"),
	}
	installed := true
	meta := BuildScaffoldPRMetadata(context.Background(), fc, "acme", "widget", "v0.57.1",
		ScaffoldMetadataOpts{
			GuardInstalled: &installed,
			DeliveredFiles: []forge.TreeFile{{Path: ".fullsend/config.yaml", Content: []byte("a: b\n")}},
		})

	assert.Equal(t, "chore: update fullsend per-repo installation", meta.CommitMsg)
	assert.NotContains(t, meta.CommitMsg, "bump")
	assert.Equal(t, DefaultScaffoldBranch, meta.Branch)
}

// A delivered shim rendered at the pin carrying the installed version is
// not a bump even though the CLI release differs.
func TestBuildScaffoldPRMetadata_PinnedRepoSameDeliveredVersion(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.FileContents = map[string][]byte{
		"acme/widget/.github/workflows/fullsend.yaml": []byte(
			"uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@abc123 # v0.56.0\n"),
	}
	installed := true
	meta := BuildScaffoldPRMetadata(context.Background(), fc, "acme", "widget", "v0.57.1",
		ScaffoldMetadataOpts{
			GuardInstalled: &installed,
			DeliveredFiles: []forge.TreeFile{{
				Path: ".github/workflows/fullsend.yaml",
				Content: []byte(
					"uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@abc123 # v0.56.0\n"),
			}},
		})

	assert.Equal(t, "chore: update fullsend per-repo installation", meta.CommitMsg)
	assert.Equal(t, DefaultScaffoldBranch, meta.Branch)
}

// The new version comes from the delivered scaffold, not the CLI tag.
func TestBuildScaffoldPRMetadata_PinnedRepoDeliveredBump(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.FileContents = map[string][]byte{
		"acme/widget/.github/workflows/fullsend.yaml": []byte(
			"uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@abc123 # v0.55.0\n"),
	}
	installed := true
	meta := BuildScaffoldPRMetadata(context.Background(), fc, "acme", "widget", "v0.57.1",
		ScaffoldMetadataOpts{
			GuardInstalled: &installed,
			DeliveredFiles: []forge.TreeFile{{
				Path: ".github/workflows/fullsend.yaml",
				Content: []byte(
					"uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@def456 # v0.56.0\n"),
			}},
		})

	assert.Equal(t, "chore: bump fullsend from v0.55.0 to v0.56.0", meta.CommitMsg)
	assert.Equal(t, "fullsend/bump-v0.56.0", meta.Branch)
}

func TestBuildScaffoldPRMetadata_UpgradeWithNoVersions(t *testing.T) {
	fc := forge.NewFakeClient()
	installed := true
	meta := BuildScaffoldPRMetadata(context.Background(), fc, "acme", "widget", "",
		ScaffoldMetadataOpts{GuardInstalled: &installed})

	assert.Equal(t, "chore: update fullsend per-repo installation", meta.CommitMsg)
	assert.Equal(t, "chore: update fullsend per-repo installation", meta.PRTitle)
	assert.Contains(t, meta.PRBody, "updates the fullsend scaffold files")
	assert.Equal(t, DefaultScaffoldBranch, meta.Branch)
}

func TestBuildScaffoldPRMetadata_NilGuardDefaultsFresh(t *testing.T) {
	fc := forge.NewFakeClient()
	// GuardInstalled nil → defaults to fresh install.
	meta := BuildScaffoldPRMetadata(context.Background(), fc, "acme", "widget", "v0.28.0",
		ScaffoldMetadataOpts{})

	assert.Equal(t, "chore: initialize fullsend per-repo installation", meta.CommitMsg)
	assert.Equal(t, "fullsend/scaffold-install", meta.Branch)
}

func TestBuildScaffoldPRMetadata_PreFetchedGuardInstalled(t *testing.T) {
	fc := forge.NewFakeClient()
	installed := true
	meta := BuildScaffoldPRMetadata(context.Background(), fc, "acme", "widget", "v0.28.0",
		ScaffoldMetadataOpts{GuardInstalled: &installed})

	// Installed, but no installed version is detectable: generic update.
	assert.Equal(t, "chore: update fullsend per-repo installation", meta.CommitMsg)
	assert.Equal(t, DefaultScaffoldBranch, meta.Branch)
}

func TestBuildScaffoldPRMetadata_PreFetchedOldVersionSameAsNew(t *testing.T) {
	fc := forge.NewFakeClient()
	installed := true
	meta := BuildScaffoldPRMetadata(context.Background(), fc, "acme", "widget", "v0.28.0",
		ScaffoldMetadataOpts{GuardInstalled: &installed, OldVersion: "v0.28.0"})

	assert.Equal(t, "chore: update fullsend per-repo installation", meta.CommitMsg)
	assert.Equal(t, DefaultScaffoldBranch, meta.Branch)
}

func TestBuildScaffoldPRMetadata_PreFetchedGuardNotInstalled(t *testing.T) {
	fc := forge.NewFakeClient()
	notInstalled := false
	meta := BuildScaffoldPRMetadata(context.Background(), fc, "acme", "widget", "v0.28.0",
		ScaffoldMetadataOpts{GuardInstalled: &notInstalled})

	assert.Equal(t, "chore: initialize fullsend per-repo installation", meta.CommitMsg)
	assert.Equal(t, "fullsend/scaffold-install", meta.Branch)
}

func TestBuildScaffoldPRMetadata_PreFetchedOldVersion(t *testing.T) {
	fc := forge.NewFakeClient()
	installed := true
	meta := BuildScaffoldPRMetadata(context.Background(), fc, "acme", "widget", "v0.28.0",
		ScaffoldMetadataOpts{GuardInstalled: &installed, OldVersion: "v0.25.2"})

	assert.Equal(t, "chore: bump fullsend from v0.25.2 to v0.28.0", meta.CommitMsg)
	assert.Contains(t, meta.PRBody, "from v0.25.2 to v0.28.0")
	assert.Equal(t, "fullsend/bump-v0.28.0", meta.Branch)
}

func TestBuildScaffoldPRMetadata_PreFetchedBothGuardAndVersion(t *testing.T) {
	fc := forge.NewFakeClient()
	installed := true
	meta := BuildScaffoldPRMetadata(context.Background(), fc, "acme", "widget", "v0.28.0",
		ScaffoldMetadataOpts{GuardInstalled: &installed, OldVersion: "v0.24.0"})

	assert.Equal(t, "chore: bump fullsend from v0.24.0 to v0.28.0", meta.CommitMsg)
	assert.Equal(t, "fullsend/bump-v0.28.0", meta.Branch)
}

func TestDetectExistingVersion(t *testing.T) {
	t.Run("version comment found", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.FileContents = map[string][]byte{
			"acme/widget/.github/workflows/fullsend.yaml": []byte(
				"name: fullsend\non:\n  workflow_dispatch:\njobs:\n  dispatch:\n    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@deadbeef # v0.25.2\n"),
		}
		v := detectExistingVersion(context.Background(), fc, "acme", "widget")
		assert.Equal(t, "v0.25.2", v)
	})

	t.Run("no version comment", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.FileContents = map[string][]byte{
			"acme/widget/.github/workflows/fullsend.yaml": []byte(
				"name: fullsend\non:\n  workflow_dispatch:\n"),
		}
		v := detectExistingVersion(context.Background(), fc, "acme", "widget")
		assert.Equal(t, "", v)
	})

	t.Run("file not found", func(t *testing.T) {
		fc := forge.NewFakeClient()
		v := detectExistingVersion(context.Background(), fc, "acme", "widget")
		assert.Equal(t, "", v)
	})

	t.Run("prerelease version", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.FileContents = map[string][]byte{
			"acme/widget/.github/workflows/fullsend.yaml": []byte(
				"uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@abc # v1.0.0-rc.1\n"),
		}
		v := detectExistingVersion(context.Background(), fc, "acme", "widget")
		assert.Equal(t, "v1.0.0-rc.1", v)
	})

	t.Run("hyphenated prerelease version", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.FileContents = map[string][]byte{
			"acme/widget/.github/workflows/fullsend.yaml": []byte(
				"uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@abc # v1.0.0-alpha-1\n"),
		}
		v := detectExistingVersion(context.Background(), fc, "acme", "widget")
		assert.Equal(t, "v1.0.0-alpha-1", v)
	})

	t.Run("gitlab marker with sha and tag", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.FileContents = map[string][]byte{
			"acme/widget/" + fullsendPipelineInclude: []byte(
				"---\n# fullsend-ref: deadbeefdeadbeef (v0.57.1)\nstages: [fullsend]\n"),
		}
		v := detectExistingVersion(context.Background(), fc, "acme", "widget")
		assert.Equal(t, "v0.57.1", v)
	})

	t.Run("gitlab marker with tag only", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.FileContents = map[string][]byte{
			"acme/widget/" + fullsendPipelineInclude: []byte(
				"---\n# fullsend-ref: v1.0.0-rc.1\nstages: [fullsend]\n"),
		}
		v := detectExistingVersion(context.Background(), fc, "acme", "widget")
		assert.Equal(t, "v1.0.0-rc.1", v)
	})

	t.Run("gitlab marker with non-version ref", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.FileContents = map[string][]byte{
			"acme/widget/" + fullsendPipelineInclude: []byte(
				"---\n# fullsend-ref: main\nstages: [fullsend]\n"),
		}
		v := detectExistingVersion(context.Background(), fc, "acme", "widget")
		assert.Equal(t, "", v)
	})

	t.Run("gitlab marker matches FormatVersionMarker output", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.FileContents = map[string][]byte{
			"acme/widget/" + fullsendPipelineInclude: []byte(scaffold.InsertAfterDocStart(
				"---\nstages: [fullsend]\n",
				scaffold.FormatVersionMarker("0123456789abcdef0123456789abcdef01234567", "v0.57.1"))),
		}
		v := detectExistingVersion(context.Background(), fc, "acme", "widget")
		assert.Equal(t, "v0.57.1", v)
	})
}

// commandsNotInPerRepoCatalog lists commands reusable-dispatch.yml routes but
// that are deliberately omitted from the user-facing per-repo onboarding
// catalog.
var commandsNotInPerRepoCatalog = map[string]bool{}

// Route extraction is scoped to reusable-dispatch.yml's case-arm labels and
// catalog extraction to rendered "- `cmd`" bullets, so a command mentioned in a
// comment, URL, or prose on either side cannot spoof a match.
var (
	// dispatchCaseArmRE matches a case-arm label in reusable-dispatch.yml's
	// `case "${COMMAND}"` switch, e.g. "/fs-triage)".
	dispatchCaseArmRE = regexp.MustCompile(`(?m)^[ \t]*(/fs-[a-z0-9-]+(?:\|/fs-[a-z0-9-]+)*)\)`)
	// slashCommandRE matches a single /fs-* command token.
	slashCommandRE = regexp.MustCompile(`/fs-[a-z0-9-]+`)
	// catalogBulletRE matches a rendered onboarding-catalog bullet.
	catalogBulletRE = regexp.MustCompile("(?m)^- `(/fs-[a-z0-9-]+)`")
)

// routedDispatchCommands returns the set of slash commands reusable-dispatch.yml
// routes on, scoped to case-arm labels.
func routedDispatchCommands(dispatchStr string) map[string]bool {
	cmds := map[string]bool{}
	for _, arm := range dispatchCaseArmRE.FindAllStringSubmatch(dispatchStr, -1) {
		for _, cmd := range slashCommandRE.FindAllString(arm[1], -1) {
			cmds[cmd] = true
		}
	}
	return cmds
}

// catalogCommands returns the set of slash commands documented as bullets in an
// onboarding catalog block.
func catalogCommands(catalog string) map[string]bool {
	cmds := map[string]bool{}
	for _, m := range catalogBulletRE.FindAllStringSubmatch(catalog, -1) {
		cmds[m[1]] = true
	}
	return cmds
}

// TestPerRepoOnboardingCatalog guards the GitHub per-repo install PR body's
// slash-command catalog, with every built-in agent enabled, against drift
// from reusable-dispatch.yml's routing, in both directions.
func TestPerRepoOnboardingCatalog(t *testing.T) {
	dispatch, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-dispatch.yml"))
	require.NoError(t, err)

	dispatchCmds := routedDispatchCommands(string(dispatch))
	require.NotEmpty(t, dispatchCmds, "expected dispatch.yml to route on /fs-* commands")

	catalogCmds := catalogCommands(gettingStartedSection(ForgeGitHub, nil))
	require.NotEmpty(t, catalogCmds, "expected the per-repo catalog to document /fs-* commands")

	// Forward: dispatch.yml commands must be documented (unless deliberately omitted).
	for cmd := range dispatchCmds {
		if commandsNotInPerRepoCatalog[cmd] {
			continue
		}
		assert.True(t, catalogCmds[cmd],
			"dispatch.yml routes on %s but the per-repo onboarding catalog does not document it "+
				"(add it to gettingStartedCatalog, or to commandsNotInPerRepoCatalog if intentional)", cmd)
	}

	// Reverse: every documented command must be routed by dispatch.yml.
	for cmd := range catalogCmds {
		assert.True(t, dispatchCmds[cmd],
			"per-repo onboarding catalog documents %s but dispatch.yml does not route on it", cmd)
	}
}

// TestFreshInstallBodyIncludesCatalog verifies the fresh-install PR body carries
// the Getting started catalog, so dropping the append is caught by CI.
func TestFreshInstallBodyIncludesCatalog(t *testing.T) {
	fc := forge.NewFakeClient()
	notInstalled := false
	meta := BuildScaffoldPRMetadata(context.Background(), fc, "acme", "widget", "v0.28.0",
		ScaffoldMetadataOpts{GuardInstalled: &notInstalled})
	assert.Contains(t, meta.PRBody, "## Getting started")
	assert.Contains(t, meta.PRBody, "`/fs-triage`")
}

// TestGitLabOnboardingCatalogListsEveryBuiltinAgent pins the GitLab catalog,
// with every built-in agent enabled, to the built-in agent set the GitLab
// poller's router accepts (buildRouter: config.ValidAgentNames).
func TestGitLabOnboardingCatalogListsEveryBuiltinAgent(t *testing.T) {
	want := map[string]bool{}
	for _, name := range config.ValidAgentNames() {
		want["/fs-"+name] = true
	}
	assert.Equal(t, want, catalogCommands(gettingStartedSection(ForgeGitLab, nil)))
}

// reviewOnlyConfig is the issue #10117 manifest entry's delivered config:
// only the review role, and every other built-in agent disabled.
const reviewOnlyConfig = `version: "1"
roles:
  - review
agents:
  - name: triage
    enabled: false
  - name: code
    enabled: false
  - name: fix
    enabled: false
  - name: retro
    enabled: false
  - name: prioritize
    enabled: false
`

func freshInstallBodyFor(t *testing.T, forgeName string, files []forge.TreeFile) string {
	t.Helper()
	notInstalled := false
	meta := BuildScaffoldPRMetadata(context.Background(), forge.NewFakeClient(), "group", "project", "v0.58.0",
		ScaffoldMetadataOpts{GuardInstalled: &notInstalled, Forge: forgeName, DeliveredFiles: files})
	return meta.PRBody
}

func configFile(content string) []forge.TreeFile {
	return []forge.TreeFile{{Path: ".fullsend/config.yaml", Content: []byte(content)}}
}

// prWordRE matches GitHub's change-request wording as whole words.
var prWordRE = regexp.MustCompile(`\bPRs?\b|pull request|workflows?\b`)

func TestFreshInstallBody_ForgeWordingAndEnabledAgents(t *testing.T) {
	allCmds := []string{"/fs-triage", "/fs-code", "/fs-review", "/fs-fix", "/fs-retro", "/fs-prioritize"}

	tests := []struct {
		name       string
		forge      string
		files      []forge.TreeFile
		wantCmds   []string
		contains   []string
		notMatchPR bool
	}{
		{
			name:     "github all agents",
			forge:    ForgeGitHub,
			wantCmds: allCmds,
			contains: []string{
				"This PR adds the fullsend scaffold files",
				"Merge this PR to activate fullsend workflows.",
				"Once this PR is merged",
				"(issue and/or pull request)",
				"- `/fs-review` (PR only) — Invoke the [review](https://fullsend.sh/docs/agents/review) agent to review a pull request.",
				"- `/fs-code` (issue only) — Invoke the [code](https://fullsend.sh/docs/agents/code) agent to implement a fix for an issue and open a PR.",
			},
		},
		{
			name:     "empty forge defaults to github",
			forge:    "",
			wantCmds: allCmds,
			contains: []string{"This PR adds", "Merge this PR to activate fullsend workflows."},
		},
		{
			name:     "forgejo uses pull request wording",
			forge:    ForgeForgejo,
			wantCmds: allCmds,
			contains: []string{"This PR adds", "(PR only)"},
		},
		{
			name:     "gitlab all agents",
			forge:    ForgeGitLab,
			wantCmds: allCmds,
			contains: []string{
				"This MR adds the fullsend scaffold files",
				"Merge this MR to activate the fullsend CI pipeline.",
				"Once this MR is merged",
				"(issue and/or merge request)",
				"- `/fs-triage` (issue or MR)",
				"- `/fs-fix` (MR only) — Invoke the [fix](https://fullsend.sh/docs/agents/fix) agent to address review feedback on a merge request.",
				"open an MR.",
				"Triage also runs automatically when an issue is opened.",
				"Review also runs automatically when a merge request is opened",
			},
			notMatchPR: true,
		},
		{
			name:     "gitlab review only",
			forge:    ForgeGitLab,
			files:    configFile(reviewOnlyConfig),
			wantCmds: []string{"/fs-review"},
			contains: []string{
				"- `/fs-review` (MR only) — Invoke the [review](https://fullsend.sh/docs/agents/review) agent to review a merge request. " +
					"Review also runs automatically when a merge request is opened " +
					"and when a merge request from the same project receives new commits.",
			},
			notMatchPR: true,
		},
		{
			name:     "github review only has no gitlab auto-run note",
			forge:    ForgeGitHub,
			files:    configFile(reviewOnlyConfig),
			wantCmds: []string{"/fs-review"},
			contains: []string{"- `/fs-review` (PR only) — Invoke the [review](https://fullsend.sh/docs/agents/review) agent to review a pull request."},
		},
		{
			name:     "agents omitted lists every agent",
			forge:    ForgeGitLab,
			files:    configFile("version: \"1\"\n"),
			wantCmds: allCmds,
		},
		{
			name:  "roles select agents",
			forge: ForgeGitLab,
			files: configFile("version: \"1\"\nroles:\n  - triage\n  - coder\n"),
			// The coder role enables both code and fix.
			wantCmds: []string{"/fs-triage", "/fs-code", "/fs-fix"},
		},
		{
			name:  "custom agents entry does not add a command",
			forge: ForgeGitLab,
			files: configFile("version: \"1\"\nroles:\n  - review\nagents:\n" +
				"  - source: https://raw.githubusercontent.com/fullsend-ai/agents/main/harness/custom.yaml\n"),
			wantCmds: []string{"/fs-review"},
		},
		{
			name:  "base layer disables an agent",
			forge: ForgeGitLab,
			files: []forge.TreeFile{
				{Path: ".fullsend/config.yaml", Content: []byte("version: \"1\"\nroles:\n  - triage\n  - review\n")},
				{Path: ".fullsend/config.base.yaml", Content: []byte("version: \"1\"\nagents:\n  - name: triage\n    enabled: false\n")},
			},
			wantCmds: []string{"/fs-review"},
		},
		{
			name:  "deleted config is ignored",
			forge: ForgeGitLab,
			files: []forge.TreeFile{
				{Path: ".fullsend/config.yaml", Content: []byte(reviewOnlyConfig), Delete: true},
			},
			wantCmds: allCmds,
		},
		{
			name:     "unparseable config lists every agent",
			forge:    ForgeGitLab,
			files:    configFile("roles: [unterminated\n"),
			wantCmds: allCmds,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := freshInstallBodyFor(t, tt.forge, tt.files)
			want := map[string]bool{}
			for _, c := range tt.wantCmds {
				want[c] = true
			}
			assert.Equal(t, want, catalogCommands(body))
			for _, s := range tt.contains {
				assert.Contains(t, body, s)
			}
			if tt.notMatchPR {
				assert.Empty(t, prWordRE.FindAllString(body, -1), "GitLab body must not use pull request wording:\n%s", body)
			}
		})
	}
}

func TestFreshInstallBody_NoAgentsEnabledOmitsGettingStarted(t *testing.T) {
	body := freshInstallBodyFor(t, ForgeGitLab, configFile("version: \"1\"\nroles: []\n"))
	assert.NotContains(t, body, "## Getting started")
	assert.Empty(t, catalogCommands(body))
	assert.Equal(t, "This MR adds the fullsend scaffold files for per-repo installation.\n\n"+
		"Merge this MR to activate the fullsend CI pipeline.", body)
}

// ConfigFiles, when set, takes precedence over DeliveredFiles for the
// catalog, so callers can supply the config without changing how the new
// version is detected.
func TestFreshInstallBody_ConfigFilesOverrideDeliveredFiles(t *testing.T) {
	notInstalled := false
	meta := BuildScaffoldPRMetadata(context.Background(), forge.NewFakeClient(), "acme", "widget", "v0.58.0",
		ScaffoldMetadataOpts{
			GuardInstalled: &notInstalled,
			Forge:          ForgeGitHub,
			ConfigFiles:    configFile(reviewOnlyConfig),
			DeliveredFiles: configFile("version: \"1\"\n"),
		})
	assert.Equal(t, map[string]bool{"/fs-review": true}, catalogCommands(meta.PRBody))
}

func TestUpgradeAndUninstallBodies_ForgeWording(t *testing.T) {
	installed := true

	t.Run("gitlab bump", func(t *testing.T) {
		meta := BuildScaffoldPRMetadata(context.Background(), forge.NewFakeClient(), "group", "project", "v0.57.1",
			ScaffoldMetadataOpts{GuardInstalled: &installed, OldVersion: "v0.56.0", Forge: ForgeGitLab})
		assert.Equal(t, "This MR updates the fullsend CI pipeline pin from v0.56.0 to v0.57.1.", meta.PRBody)
	})

	t.Run("github bump", func(t *testing.T) {
		meta := BuildScaffoldPRMetadata(context.Background(), forge.NewFakeClient(), "acme", "widget", "v0.57.1",
			ScaffoldMetadataOpts{GuardInstalled: &installed, OldVersion: "v0.56.0", Forge: ForgeGitHub})
		assert.Equal(t, "This PR updates the fullsend reusable workflow pin from v0.56.0 to v0.57.1.", meta.PRBody)
	})

	t.Run("gitlab update", func(t *testing.T) {
		meta := BuildScaffoldPRMetadata(context.Background(), forge.NewFakeClient(), "group", "project", "v0.57.1",
			ScaffoldMetadataOpts{GuardInstalled: &installed, OldVersion: "v0.57.1", Forge: ForgeGitLab})
		assert.Equal(t, "This MR updates the fullsend scaffold files.", meta.PRBody)
	})

	t.Run("gitlab uninstall", func(t *testing.T) {
		body := UninstallPRMetadata(ForgeGitLab).PRBody
		assert.Equal(t, "This MR removes the fullsend scaffold files from this repository.\n\n"+
			"Merge this MR to complete the CI pipeline teardown. CI/CD variables "+
			"are removed separately by `repos uninstall` and do not require this MR to merge first.", body)
		assert.Empty(t, prWordRE.FindAllString(body, -1))
	})

	t.Run("github uninstall", func(t *testing.T) {
		assert.Equal(t, "This PR removes the fullsend scaffold files from this repository.\n\n"+
			"Merge this PR to complete the workflow teardown. Repository variables and secrets "+
			"are removed separately by `repos uninstall` and do not require this PR to merge first.",
			UninstallPRMetadata(ForgeGitHub).PRBody)
	})
}

func TestRuntimeSection(t *testing.T) {
	t.Parallel()
	def := RuntimeSection("")
	assert.Contains(t, def, "## Runtime")
	assert.Contains(t, def, "run on **claude**")
	assert.Contains(t, RuntimeSection("pi"), "run on **pi**")
	assert.Contains(t, def, "`runtime:` in `.fullsend/config.yaml`")
	assert.Contains(t, def, "fullsend run --runtime")
	assert.Contains(t, def, "`agents:` entry")
	assert.True(t, strings.HasPrefix(def, "\n\n"), "section must be appended after the body with a paragraph break")
}
