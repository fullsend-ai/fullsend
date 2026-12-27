package repos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
)

func TestValidateCodeOwners(t *testing.T) {
	tests := []struct {
		name    string
		owners  []string
		wantErr string
	}{
		{name: "empty", owners: nil},
		{name: "user team email", owners: []string{"@alice", "@acme/platform", "ops@example.com"}},
		{name: "gitlab subgroup", owners: []string{"@group/sub/team"}},
		{name: "no at sign", owners: []string{"alice"}, wantErr: `code_owners[0]: "alice" is not a code owner`},
		{name: "space", owners: []string{"@acme/plat form"}, wantErr: "is not a code owner"},
		{name: "trailing slash", owners: []string{"@acme/"}, wantErr: "is not a code owner"},
		{name: "empty string", owners: []string{""}, wantErr: "is not a code owner"},
		{name: "duplicate ignoring case", owners: []string{"@Alice", "@alice"}, wantErr: `code_owners[1]: "@alice" is listed more than once`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateCodeOwners("code_owners", tt.owners)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestManifestCodeOwnersResolution(t *testing.T) {
	m := &Manifest{
		Version:  1,
		Defaults: DefaultsConfig{CodeOwners: []string{"@acme/default"}},
		GitHub: &PlatformConfig{
			CodeOwners: []string{"@acme/github"},
			Repos: []RepoEntry{
				{Name: "acme/inherits"},
				{Name: "acme/own", CodeOwners: []string{"@acme/own"}},
			},
		},
		GitLab: &PlatformConfig{URL: "https://gitlab.example.com", Repos: []RepoEntry{{Name: "grp/proj"}}},
	}
	gh := m.PlatformFor(ForgeGitHub)
	assert.Equal(t, []string{"@acme/github"}, m.resolveWithEntry("acme", "inherits", ForgeGitHub, gh, gh.Repos[0]).CodeOwners)
	assert.Equal(t, []string{"@acme/own"}, m.resolveWithEntry("acme", "own", ForgeGitHub, gh, gh.Repos[1]).CodeOwners)
	gl := m.PlatformFor(ForgeGitLab)
	assert.Equal(t, []string{"@acme/default"}, m.resolveWithEntry("grp", "proj", ForgeGitLab, gl, gl.Repos[0]).CodeOwners)
	assert.Empty(t, m.resolveWithEntry("o", "r", ForgeForgejo, &PlatformConfig{}, RepoEntry{}).CodeOwners)
}

func TestManifestValidateCodeOwners(t *testing.T) {
	for _, tt := range []struct {
		name    string
		mutate  func(m *Manifest)
		wantErr string
	}{
		{"defaults", func(m *Manifest) { m.Defaults.CodeOwners = []string{"bad"} }, "defaults.code_owners[0]"},
		{"platform", func(m *Manifest) { m.GitHub.CodeOwners = []string{"bad"} }, "github.code_owners[0]"},
		{"entry", func(m *Manifest) { m.GitHub.Repos[0].CodeOwners = []string{"@ok", "bad"} }, "github.repos[0].code_owners[1]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := &Manifest{Version: 1, GitHub: &PlatformConfig{Repos: []RepoEntry{{Name: "acme/app"}}}}
			tt.mutate(m)
			err := m.ValidateStructure()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestManagedCodeOwnersPatterns(t *testing.T) {
	gh := managedCodeOwnersPatterns(ForgeGitHub, []forge.TreeFile{
		{Path: ".github/workflows/fullsend.yaml"},
		{Path: ".fullsend/config.yaml"},
		{Path: ".github/workflows/old.yaml", Delete: true},
	}, false)
	assert.Equal(t, []string{
		"repos.yaml", "/.github/CODEOWNERS", "/.github/workflows/fullsend-repos.yml",
		"/.github/workflows/fullsend.yaml", "/.github/workflows/fullsend.yml", "/CODEOWNERS", "/docs/CODEOWNERS",
	}, gh)

	gl := managedCodeOwnersPatterns(ForgeGitLab, []forge.TreeFile{
		{Path: ".gitlab/ci/fullsend-agent.yml"},
		{Path: ".fullsend/config.yaml"},
	}, false)
	assert.Equal(t, []string{"repos.yaml", "/.gitlab-ci.yml", "/.gitlab/CODEOWNERS", "/.gitlab/ci/fullsend-agent.yml", "/.gitlab/ci/fullsend-pipeline.yml", "/CODEOWNERS", "/docs/CODEOWNERS"}, gl)
}

func TestManagedScaffoldFilesCoverWorkflows(t *testing.T) {
	files, err := managedScaffoldFiles("acme", "app", ForgeGitHub)
	require.NoError(t, err)
	patterns := managedCodeOwnersPatterns(ForgeGitHub, files, false)
	assert.Contains(t, patterns, "/.github/workflows/fullsend.yaml")
	assert.Contains(t, patterns, "/.github/workflows/fullsend.yml")
	assert.NotContains(t, patterns, "/.fullsend/config.yaml")
}

func TestCodeOwnersReposCaller(t *testing.T) {
	for _, tt := range []struct {
		name   string
		vendor bool
	}{{"standard", false}, {"vendored", true}} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			fc := forge.NewFakeClient()
			fc.Repos = []forge.Repository{{FullName: "acme/app", DefaultBranch: "main"}}
			fc.BranchRulesets["acme/app/main"] = []forge.BranchRuleset{protectedRuleset()}
			cfg := codeOwnersResolved(fc, ForgeGitHub, []string{"@alice"})
			cfg.Vendor = tt.vendor

			// Reserve the path even when this install has no caller yet.
			files, _, err := convergeCodeOwnersFile(ctx, cfg, false, noopProgress)
			require.NoError(t, err)
			require.Len(t, files, 1)
			entry := "/" + scaffold.ReposCallerPath + " @alice\n"
			block := string(files[0].Content)
			require.Equal(t, 1, strings.Count(block, entry))

			// Simulate an older installation missing only the caller entry.
			key := "acme/app/" + files[0].Path
			fc.FileContents[key] = []byte(strings.Replace(block, entry, "", 1))
			var stale RepoStatus
			checkCodeOwners(ctx, cfg, &stale)
			require.Len(t, stale.Drifts, 1)
			assert.Equal(t, codeOwnersComponent, stale.Drifts[0].Field)
			require.NotNil(t, stale.ManifestProtection)
			assert.False(t, stale.ManifestProtection.Satisfied)
			assert.ErrorIs(t, RequireManifestProtection("acme/app", CheckManifestProtection(ctx, cfg, "main")), ErrManifestUnprotected)

			repair, _, err := convergeCodeOwnersFile(ctx, cfg, false, noopProgress)
			require.NoError(t, err)
			require.Equal(t, files, repair)
			fc.FileContents[key] = repair[0].Content
			var current RepoStatus
			checkCodeOwners(ctx, cfg, &current)
			assert.Empty(t, current.Drifts)
			require.NotNil(t, current.ManifestProtection)
			assert.True(t, current.ManifestProtection.Satisfied)
		})
	}
}

func TestRenderCodeOwnersBlock(t *testing.T) {
	got := renderCodeOwnersBlock(ForgeGitHub, []string{"repos.yaml", "/.github/CODEOWNERS"}, []string{"@acme/a", "@b"})
	assert.Equal(t, codeOwnersBlockBegin+"\nrepos.yaml @acme/a @b\n/.github/CODEOWNERS @acme/a @b\n"+codeOwnersBlockEnd+"\n", got)

	gl := renderCodeOwnersBlock(ForgeGitLab, []string{"repos.yaml"}, []string{"@g"})
	assert.Equal(t, codeOwnersBlockBegin+"\n[fullsend]\nrepos.yaml @g\n"+codeOwnersBlockEnd+"\n", gl)
}

func TestMergeCodeOwnersBlock(t *testing.T) {
	block := codeOwnersBlockBegin + "\nrepos.yaml @new\n" + codeOwnersBlockEnd + "\n"
	oldBlock := codeOwnersBlockBegin + "\nrepos.yaml @old\n" + codeOwnersBlockEnd + "\n"
	tests := []struct {
		name     string
		existing string
		want     string
		wantErr  string
	}{
		{name: "no file", existing: "", want: block},
		{name: "keeps user lines", existing: "* @team\n", want: "* @team\n\n" + block},
		{name: "trims trailing blank lines", existing: "* @team\n\n\n", want: "* @team\n\n" + block},
		{name: "replaces block", existing: "* @team\n\n" + oldBlock, want: "* @team\n\n" + block},
		{name: "moves block to the end", existing: oldBlock + "/docs/ @docs\n", want: "/docs/ @docs\n\n" + block},
		{name: "idempotent", existing: "* @team\n\n" + block, want: "* @team\n\n" + block},
		{name: "begin only", existing: codeOwnersBlockBegin + "\n", wantErr: "incomplete"},
		{name: "end only", existing: codeOwnersBlockEnd + "\n", wantErr: "incomplete"},
		{name: "end before begin", existing: codeOwnersBlockEnd + "\n" + codeOwnersBlockBegin + "\n", wantErr: "incomplete"},
		{name: "two blocks", existing: oldBlock + oldBlock, wantErr: "more than one"},
		{name: "extra END after user rules", existing: oldBlock + "/docs/ @docs\n" + codeOwnersBlockEnd + "\n", wantErr: "extra fullsend END marker"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := mergeCodeOwnersBlock([]byte(tt.existing), block, ForgeGitHub)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(got))
		})
	}
}

func TestMergeCodeOwnersBlock_GitLabSectionOrder(t *testing.T) {
	old := renderCodeOwnersBlock(ForgeGitLab, []string{"repos.yaml"}, []string{"@old"})
	block := renderCodeOwnersBlock(ForgeGitLab, []string{"repos.yaml"}, []string{"@maintainers"})
	before := "[Docs]\n/docs/ @docs\n"
	after := "# User rules\n* @reviewers\n[Frontend]\n/ui/ @ui\n[FULLSEND]\n/notes/ @writers\n"
	got, err := mergeCodeOwnersBlock([]byte(before+old+after), block, ForgeGitLab)
	require.NoError(t, err)
	require.Equal(t, before+"[fullsend]\n"+after+"\n"+block, string(got))
	again, err := mergeCodeOwnersBlock(got, block, ForgeGitLab)
	require.NoError(t, err)
	assert.Equal(t, got, again)

	// A legacy block without a section inherits the preceding section.
	legacy := renderCodeOwnersBlock(ForgeGitHub, []string{"repos.yaml"}, []string{"@old"})
	got, err = mergeCodeOwnersBlock([]byte(before+legacy+"/guide/ @writers\n"), block, ForgeGitLab)
	require.NoError(t, err)
	assert.Equal(t, before+"/guide/ @writers\n\n"+block, string(got))

	// Replacing a block already at the end preserves surrounding whitespace.
	got, err = mergeCodeOwnersBlock([]byte(before+old+"\n"), block, ForgeGitLab)
	require.NoError(t, err)
	assert.Equal(t, before+block+"\n", string(got))
}

func TestPlanCodeOwnersFile(t *testing.T) {
	ctx := context.Background()

	t.Run("no owners", func(t *testing.T) {
		plan, err := planCodeOwnersFile(ctx, forge.NewFakeClient(), "acme", "app", ForgeGitHub, nil, false)
		require.NoError(t, err)
		assert.Nil(t, plan)
	})
	t.Run("forgejo", func(t *testing.T) {
		plan, err := planCodeOwnersFile(ctx, forge.NewFakeClient(), "acme", "app", ForgeForgejo, []string{"@a"}, false)
		require.NoError(t, err)
		assert.Nil(t, plan)
	})
	t.Run("github creates .github/CODEOWNERS", func(t *testing.T) {
		plan, err := planCodeOwnersFile(ctx, forge.NewFakeClient(), "acme", "app", ForgeGitHub, []string{"@acme/admins"}, false)
		require.NoError(t, err)
		require.NotNil(t, plan)
		assert.Equal(t, ".github/CODEOWNERS", plan.Path)
		assert.True(t, plan.Created)
		assert.True(t, plan.Changed)
		assert.Contains(t, string(plan.Content), "repos.yaml @acme/admins\n")
		assert.Contains(t, string(plan.Content), "/.github/CODEOWNERS @acme/admins\n")
		assert.Contains(t, string(plan.Content), "/.github/workflows/fullsend.yaml @acme/admins\n")
		assert.Contains(t, string(plan.Content), "/.github/workflows/fullsend.yml @acme/admins\n")
	})
	t.Run("github uses existing root CODEOWNERS", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.FileContents["acme/app/CODEOWNERS"] = []byte("* @acme/all\n")
		plan, err := planCodeOwnersFile(ctx, fc, "acme", "app", ForgeGitHub, []string{"@acme/admins"}, false)
		require.NoError(t, err)
		assert.Equal(t, "CODEOWNERS", plan.Path)
		assert.False(t, plan.Created)
		assert.False(t, plan.HadBlock)
		assert.True(t, strings.HasPrefix(string(plan.Content), "* @acme/all\n\n"+codeOwnersBlockBegin))
		assert.Contains(t, string(plan.Content), "/CODEOWNERS @acme/admins\n")

		fc.FileContents["acme/app/CODEOWNERS"] = plan.Content
		again, err := planCodeOwnersFile(ctx, fc, "acme", "app", ForgeGitHub, []string{"@acme/admins"}, false)
		require.NoError(t, err)
		assert.False(t, again.Changed)
		assert.True(t, again.HadBlock)
	})
	t.Run("gitlab prefers root CODEOWNERS over .gitlab", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.FileContents["grp/proj/CODEOWNERS"] = []byte("* @grp\n")
		fc.FileContents["grp/proj/.gitlab/CODEOWNERS"] = []byte("* @other\n")
		plan, err := planCodeOwnersFile(ctx, fc, "grp", "proj", ForgeGitLab, []string{"@grp/admins"}, false)
		require.NoError(t, err)
		assert.Equal(t, "CODEOWNERS", plan.Path)
		assert.Contains(t, string(plan.Content), "[fullsend]\n")
		assert.Contains(t, string(plan.Content), "/.gitlab-ci.yml @grp/admins\n")
	})
	t.Run("gitlab creates .gitlab/CODEOWNERS", func(t *testing.T) {
		plan, err := planCodeOwnersFile(ctx, forge.NewFakeClient(), "grp", "proj", ForgeGitLab, []string{"@grp/admins"}, false)
		require.NoError(t, err)
		assert.Equal(t, ".gitlab/CODEOWNERS", plan.Path)
	})
	t.Run("read error", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.GetFileContentErrors = map[string]error{"acme/app/.github/CODEOWNERS": errors.New("boom")}
		_, err := planCodeOwnersFile(ctx, fc, "acme", "app", ForgeGitHub, []string{"@a"}, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "reading .github/CODEOWNERS")
	})
	t.Run("malformed block", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.FileContents["acme/app/.github/CODEOWNERS"] = []byte(codeOwnersBlockBegin + "\n")
		_, err := planCodeOwnersFile(ctx, fc, "acme", "app", ForgeGitHub, []string{"@a"}, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), ".github/CODEOWNERS: the code owners file has an incomplete")
	})
}

func protectedRuleset() forge.BranchRuleset {
	return forge.BranchRuleset{
		ID: 7, Name: "protect manifest", Enforcement: "active", CurrentUserCanBypass: "never",
		PullRequest: &forge.PullRequestRule{RequiredApprovingReviewCount: 1, RequireCodeOwnerReview: true, DismissStaleReviewsOnPush: true, RequireLastPushApproval: true},
	}
}

func TestCheckManifestProtection(t *testing.T) {
	owners := []string{"@alice"}
	unknownBypass := protectedRuleset()
	unknownBypass.ID = 8
	unknownBypass.Name = "unreported bypass"
	unknownBypass.CurrentUserCanBypass = ""
	tests := []struct {
		name          string
		forgeName     string
		branch        string
		owners        []string
		rulesets      []forge.BranchRuleset
		listErr       error
		seedBlockFor  []string
		seedRaw       string
		fileErr       bool
		ineligible    []string
		eligibleErr   bool
		wantSupported bool
		wantOK        bool
		wantProblem   string
		wantProblems  []string
		// wantRulesetIDs and wantSummary override the default satisfied
		// expectations: a single ruleset with id 7 and the single-ruleset
		// summary wording.
		wantRulesetIDs []int64
		wantSummary    string
	}{
		{name: "satisfied", forgeName: ForgeGitHub, branch: "main", owners: owners, seedBlockFor: owners,
			rulesets: []forge.BranchRuleset{protectedRuleset()}, wantSupported: true, wantOK: true},
		{name: "satisfied without a live code owners file", forgeName: ForgeGitHub, branch: "main", owners: owners,
			rulesets: []forge.BranchRuleset{protectedRuleset()}, wantSupported: true,
			wantProblem: "the default branch has no code owners file"},
		{name: "satisfied with stale managed entries", forgeName: ForgeGitHub, branch: "main", owners: owners,
			seedBlockFor: []string{"@acme/other"},
			rulesets:     []forge.BranchRuleset{protectedRuleset()}, wantSupported: true,
			wantProblem: "not current with the declared owners"},
		{name: "stale block misses the yml shim", forgeName: ForgeGitHub, branch: "main", owners: owners,
			seedRaw: codeOwnersBlockBegin + "\n" +
				"repos.yaml @alice\n" +
				"/.github/CODEOWNERS @alice\n" +
				"/.github/workflows/fullsend.yaml @alice\n" +
				codeOwnersBlockEnd + "\n",
			rulesets: []forge.BranchRuleset{protectedRuleset()}, wantSupported: true,
			wantProblem: "not current with the declared owners"},
		{name: "satisfied with no managed entries", forgeName: ForgeGitHub, branch: "main", owners: owners,
			seedRaw:  "README.md @alice\n",
			rulesets: []forge.BranchRuleset{protectedRuleset()}, wantSupported: true,
			wantProblem: "no fullsend managed entries"},
		{name: "satisfied with a code owners read error", forgeName: ForgeGitHub, branch: "main", owners: owners, fileErr: true,
			rulesets: []forge.BranchRuleset{protectedRuleset()}, wantSupported: true,
			wantProblem: "checking the code owners file on the default branch"},
		{name: "satisfied with no eligible owner", forgeName: ForgeGitHub, branch: "main", owners: owners, seedBlockFor: owners,
			rulesets: []forge.BranchRuleset{protectedRuleset()}, ineligible: []string{"@alice"},
			wantSupported: true,
			wantProblem:   "none of the declared code owners (@alice) could be verified for required review"},
		{name: "email owner alone is not verifiable", forgeName: ForgeGitHub, branch: "main",
			owners: []string{"dev@example.com"}, seedBlockFor: []string{"dev@example.com"},
			rulesets: []forge.BranchRuleset{protectedRuleset()}, wantSupported: true,
			wantProblem: "cannot verify email addresses"},
		{name: "email with a verifiable user", forgeName: ForgeGitHub, branch: "main",
			owners: []string{"dev@example.com", "@alice"}, seedBlockFor: []string{"dev@example.com", "@alice"},
			rulesets: []forge.BranchRuleset{protectedRuleset()}, wantSupported: true, wantOK: true},
		{name: "team owner alone is not verified", forgeName: ForgeGitHub, branch: "main",
			owners: []string{"@acme/admins"}, seedBlockFor: []string{"@acme/admins"},
			rulesets: []forge.BranchRuleset{protectedRuleset()}, wantSupported: true,
			wantProblem: "cannot verify email addresses or team owners (#10719)"},
		{name: "team owner with an eligible user", forgeName: ForgeGitHub, branch: "main",
			owners:        []string{"@acme/admins", "@alice"},
			seedBlockFor:  []string{"@acme/admins", "@alice"},
			rulesets:      []forge.BranchRuleset{protectedRuleset()},
			wantSupported: true, wantOK: true},
		{name: "eligibility lookup error", forgeName: ForgeGitHub, branch: "main", owners: owners, seedBlockFor: owners,
			rulesets: []forge.BranchRuleset{protectedRuleset()}, eligibleErr: true, wantSupported: true,
			wantProblem: "verifying the declared code owners on the default branch"},
		{name: "satisfied with one ineligible owner", forgeName: ForgeGitHub, branch: "main",
			owners:        []string{"@alice", "@bob"},
			seedBlockFor:  []string{"@alice", "@bob"},
			rulesets:      []forge.BranchRuleset{protectedRuleset()},
			ineligible:    []string{"@bob"},
			wantSupported: true, wantOK: true},
		{name: "gitlab not checked", forgeName: ForgeGitLab, branch: "main", owners: owners},
		{name: "no code owners", forgeName: ForgeGitHub, branch: "main",
			rulesets: []forge.BranchRuleset{protectedRuleset()}, wantSupported: true, wantProblem: "declares no code_owners"},
		{name: "no rulesets", forgeName: ForgeGitHub, branch: "main", owners: owners,
			wantSupported: true, wantProblem: "no active ruleset on main requires a pull request with code owner review"},
		{name: "unknown branch", forgeName: ForgeGitHub, owners: owners,
			wantSupported: true, wantProblem: "default branch is unknown"},
		{name: "list error", forgeName: ForgeGitHub, branch: "main", owners: owners, listErr: errors.New("403"),
			wantSupported: true, wantProblem: "reading the rulesets of main"},
		{name: "evaluate mode ignored", forgeName: ForgeGitHub, branch: "main", owners: owners,
			rulesets:      []forge.BranchRuleset{func() forge.BranchRuleset { r := protectedRuleset(); r.Enforcement = "evaluate"; return r }()},
			wantSupported: true, wantProblem: "no active ruleset"},
		{name: "no pull request rule", forgeName: ForgeGitHub, branch: "main", owners: owners,
			rulesets:      []forge.BranchRuleset{{ID: 1, Name: "deletion", Enforcement: "active", CurrentUserCanBypass: "never"}},
			wantSupported: true, wantProblem: "no active ruleset"},
		{name: "no code owner review", forgeName: ForgeGitHub, branch: "main", owners: owners,
			rulesets: []forge.BranchRuleset{func() forge.BranchRuleset {
				r := protectedRuleset()
				r.PullRequest.RequireCodeOwnerReview = false
				r.PullRequest.DismissStaleReviewsOnPush = false
				return r
			}()},
			wantSupported: true, wantProblem: `the active rulesets on main the caller cannot bypass do not together require code owner review or dismissal of stale approvals`},
		{name: "zero approving reviews", forgeName: ForgeGitHub, branch: "main", owners: owners,
			rulesets: []forge.BranchRuleset{func() forge.BranchRuleset {
				r := protectedRuleset()
				r.PullRequest.RequiredApprovingReviewCount = 0
				return r
			}()},
			wantSupported: true, wantProblem: `the active rulesets on main the caller cannot bypass do not together require at least one approving review`},
		{name: "zero approving reviews with other prerequisites missing", forgeName: ForgeGitHub, branch: "main", owners: owners,
			rulesets: []forge.BranchRuleset{func() forge.BranchRuleset {
				r := protectedRuleset()
				r.PullRequest.RequiredApprovingReviewCount = 0
				r.PullRequest.RequireCodeOwnerReview = false
				r.PullRequest.DismissStaleReviewsOnPush = false
				return r
			}()},
			wantSupported: true, wantProblem: `the active rulesets on main the caller cannot bypass do not together require code owner review or dismissal of stale approvals or at least one approving review`},
		{name: "caller can bypass", forgeName: ForgeGitHub, branch: "main", owners: owners,
			rulesets:      []forge.BranchRuleset{func() forge.BranchRuleset { r := protectedRuleset(); r.CurrentUserCanBypass = "always"; return r }()},
			wantSupported: true, wantProblem: "the caller can bypass ruleset \"protect manifest\" (id 7) (current_user_can_bypass: always)"},
		{name: "bypass unknown", forgeName: ForgeGitHub, branch: "main", owners: owners,
			rulesets:      []forge.BranchRuleset{unknownBypass},
			wantSupported: true, wantProblem: "does not say whether the caller can bypass it"},
		{name: "fully protective ruleset with another ruleset of unknown bypass status", forgeName: ForgeGitHub, branch: "main", owners: owners, seedBlockFor: owners,
			rulesets:      []forge.BranchRuleset{protectedRuleset(), unknownBypass},
			wantSupported: true, wantOK: true, wantRulesetIDs: []int64{7}},
		{name: "second ruleset satisfies", forgeName: ForgeGitHub, branch: "main", owners: owners, seedBlockFor: owners,
			rulesets: []forge.BranchRuleset{
				func() forge.BranchRuleset {
					r := protectedRuleset()
					r.ID = 3
					r.CurrentUserCanBypass = "always"
					return r
				}(),
				protectedRuleset(),
			},
			wantSupported: true, wantOK: true},
		{name: "two rulesets together satisfy", forgeName: ForgeGitHub, branch: "main", owners: owners, seedBlockFor: owners,
			rulesets: []forge.BranchRuleset{
				func() forge.BranchRuleset {
					r := protectedRuleset()
					r.ID = 8
					r.Name = "guard pushes"
					r.PullRequest.RequireCodeOwnerReview = false
					r.PullRequest.RequiredApprovingReviewCount = 0
					return r
				}(),
				func() forge.BranchRuleset {
					r := protectedRuleset()
					r.PullRequest.DismissStaleReviewsOnPush = false
					r.PullRequest.RequireLastPushApproval = false
					return r
				}(),
			},
			wantSupported: true, wantOK: true,
			wantRulesetIDs: []int64{8, 7},
			wantSummary:    "rulesets \"guard pushes\" (id 8) and \"protect manifest\" (id 7) together require code owner review on the default branch"},
		{name: "two rulesets still missing one prerequisite", forgeName: ForgeGitHub, branch: "main", owners: owners,
			rulesets: []forge.BranchRuleset{
				func() forge.BranchRuleset {
					r := protectedRuleset()
					r.ID = 8
					r.PullRequest.RequireCodeOwnerReview = false
					r.PullRequest.RequireLastPushApproval = false
					return r
				}(),
				func() forge.BranchRuleset {
					r := protectedRuleset()
					r.PullRequest.RequireCodeOwnerReview = false
					return r
				}(),
			},
			wantSupported: true,
			wantProblem:   "the active rulesets on main the caller cannot bypass do not together require code owner review"},
		{name: "bypassable ruleset contributes nothing", forgeName: ForgeGitHub, branch: "main", owners: owners,
			rulesets: []forge.BranchRuleset{
				func() forge.BranchRuleset {
					r := protectedRuleset()
					r.ID = 3
					r.CurrentUserCanBypass = "always"
					return r
				}(),
				func() forge.BranchRuleset {
					r := protectedRuleset()
					r.PullRequest.RequireCodeOwnerReview = false
					return r
				}(),
			},
			wantSupported: true,
			wantProblem:   "the active rulesets on main the caller cannot bypass do not together require code owner review",
			wantProblems:  []string{"the caller can bypass ruleset \"protect manifest\" (id 3) (current_user_can_bypass: always)"}},
		{name: "last push approval missing", forgeName: ForgeGitHub, branch: "main", owners: owners,
			rulesets: []forge.BranchRuleset{func() forge.BranchRuleset {
				r := protectedRuleset()
				r.PullRequest.RequireLastPushApproval = false
				return r
			}()},
			wantSupported: true, wantProblem: "the active rulesets on main the caller cannot bypass do not together require approval of the most recent push"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := forge.NewFakeClient()
			fc.BranchRulesets["acme/app/main"] = tt.rulesets
			if tt.listErr != nil {
				fc.Errors = map[string]error{"ListBranchRulesets": tt.listErr}
			}
			if tt.fileErr {
				fc.GetFileContentErrors = map[string]error{"acme/app/.github/CODEOWNERS": errors.New("500")}
			}
			for _, o := range tt.ineligible {
				fc.CodeOwnersIneligible[o] = true
			}
			if tt.eligibleErr {
				fc.Errors["EligibleCodeOwners"] = errors.New("500")
			}
			seedManagedCodeOwners(t, fc, "acme", "app", ForgeGitHub, tt.seedBlockFor)
			if tt.seedRaw != "" {
				fc.FileContents["acme/app/.github/CODEOWNERS"] = []byte(tt.seedRaw)
			}
			p := CheckManifestProtection(context.Background(), codeOwnersResolved(fc, tt.forgeName, tt.owners), tt.branch)
			assert.Equal(t, tt.wantSupported, p.Supported)
			assert.Equal(t, tt.wantOK, p.Satisfied())
			if tt.wantOK {
				require.NotEmpty(t, p.Rulesets)
				wantIDs := tt.wantRulesetIDs
				if wantIDs == nil {
					wantIDs = []int64{7}
				}
				require.Len(t, p.Rulesets, len(wantIDs))
				for i, id := range wantIDs {
					assert.Equal(t, id, p.Rulesets[i].ID)
				}
				wantSummary := tt.wantSummary
				if wantSummary == "" {
					wantSummary = `ruleset "protect manifest" (id 7) requires code owner review`
				}
				assert.Contains(t, p.Summary(), wantSummary)
				require.NoError(t, RequireManifestProtection("acme/app", p))
				return
			}
			err := RequireManifestProtection("acme/app", p)
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrManifestUnprotected)
			if !tt.wantSupported {
				assert.Contains(t, p.Summary(), "not checked: gitlab has no rulesets")
				return
			}
			assert.Contains(t, p.Summary(), tt.wantProblem)
			for _, want := range tt.wantProblems {
				assert.Contains(t, p.Summary(), want)
			}
		})
	}
}

func codeOwnersResolved(fc *forge.FakeClient, forgeName string, owners []string) ResolvedConfig {
	return ResolvedConfig{
		Owner: "acme", Repo: "app", Forge: forgeName,
		ForgeConfig: ForgeConfig{Client: fc},
		CodeOwners:  owners,
	}
}

// seedManagedCodeOwners writes the managed block for owners into the fake
// repository's code owners file, as a merged install leaves it.
func seedManagedCodeOwners(t *testing.T, fc *forge.FakeClient, owner, repo, forgeName string, owners []string) {
	t.Helper()
	if len(owners) == 0 {
		return
	}
	plan, err := planCodeOwnersFile(context.Background(), fc, owner, repo, forgeName, owners, false)
	require.NoError(t, err)
	require.NotNil(t, plan)
	fc.FileContents[owner+"/"+repo+"/"+plan.Path] = plan.Content
}

func TestManifestProtection_ConfigBase(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := codeOwnersResolved(fc, ForgeGitHub, []string{"@alice"})
	seedManagedCodeOwners(t, fc, cfg.Owner, cfg.Repo, cfg.Forge, cfg.CodeOwners)
	fc.BranchRulesets["acme/app/main"] = []forge.BranchRuleset{protectedRuleset()}
	for _, tt := range []struct {
		source string
		local  bool
	}{
		{source: "presets/base.yaml", local: true},
		{source: "/workspace/presets/base.yaml", local: true},
		{source: "https://example.com/base.yaml"},
		{source: ""},
	} {
		t.Run(tt.source, func(t *testing.T) {
			cfg.Config = tt.source
			p := CheckManifestProtection(context.Background(), cfg, "main")
			assert.Equal(t, !tt.local, p.Satisfied())
			if tt.local {
				require.ErrorIs(t, RequireManifestProtection("acme/app", p), ErrManifestUnprotected)
				assert.Contains(t, p.Summary(), "local config_base preset (#10388)")
			}
		})
	}
}

func TestConvergeManifestProtection(t *testing.T) {
	ctx := context.Background()
	var lines []string
	progress := func(_, _, msg string) { lines = append(lines, msg) }

	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{{FullName: "acme/app", DefaultBranch: "main"}}

	assert.Nil(t, convergeManifestProtection(ctx, codeOwnersResolved(fc, ForgeGitHub, nil), ConvergeConfig{}, progress))
	assert.Nil(t, convergeManifestProtection(ctx, codeOwnersResolved(fc, ForgeGitLab, []string{"@g"}), ConvergeConfig{}, progress))
	assert.Empty(t, lines)

	p := convergeManifestProtection(ctx, codeOwnersResolved(fc, ForgeGitHub, []string{"@alice"}), ConvergeConfig{}, progress)
	require.NotNil(t, p)
	assert.False(t, p.Satisfied())
	require.Len(t, lines, 1)
	assert.Contains(t, lines[0], "manifest protection requirements not met for the current caller: no active ruleset on main")

	fc.BranchRulesets["acme/app/main"] = []forge.BranchRuleset{protectedRuleset()}

	// A qualifying ruleset alone is not met: the default branch has no
	// live code owners file, so no path has an owner to approve it.
	p = convergeManifestProtection(ctx, codeOwnersResolved(fc, ForgeGitHub, []string{"@alice"}), ConvergeConfig{}, progress)
	require.NotNil(t, p)
	assert.False(t, p.Satisfied())
	require.Len(t, lines, 2)
	assert.Contains(t, lines[1], "manifest protection requirements not met for the current caller: the default branch has no code owners file")

	seedManagedCodeOwners(t, fc, "acme", "app", ForgeGitHub, []string{"@alice"})
	p = convergeManifestProtection(ctx, codeOwnersResolved(fc, ForgeGitHub, []string{"@alice"}), ConvergeConfig{}, progress)
	assert.True(t, p.Satisfied())
	require.Len(t, lines, 3)
	assert.Contains(t, lines[2], "manifest protection requirements met for the current caller (installer/write requires a separate mint check): ruleset")

	// Required on GitLab: checked, and not satisfied.
	p = convergeManifestProtection(ctx, codeOwnersResolved(fc, ForgeGitLab, nil), ConvergeConfig{RequireManifestProtection: true}, progress)
	require.NotNil(t, p)
	assert.False(t, p.Satisfied())

	fc.Errors = map[string]error{"GetRepo": errors.New("boom")}
	p = convergeManifestProtection(ctx, codeOwnersResolved(fc, ForgeGitHub, []string{"@alice"}), ConvergeConfig{}, progress)
	assert.False(t, p.Satisfied())
	assert.Contains(t, p.Summary(), "reading the default branch")
}

func TestConvergeCodeOwnersFile(t *testing.T) {
	ctx := context.Background()
	noop := func(_, _, _ string) {}

	t.Run("none declared", func(t *testing.T) {
		files, actions, err := convergeCodeOwnersFile(ctx, codeOwnersResolved(forge.NewFakeClient(), ForgeGitHub, nil), false, noop)
		require.NoError(t, err)
		assert.Empty(t, files)
		assert.Empty(t, actions)
	})
	t.Run("dry run add", func(t *testing.T) {
		var lines []string
		files, actions, err := convergeCodeOwnersFile(ctx, codeOwnersResolved(forge.NewFakeClient(), ForgeGitHub, []string{"@acme/admins"}), true,
			func(_, _, msg string) { lines = append(lines, msg) })
		require.NoError(t, err)
		assert.Empty(t, files)
		require.Len(t, actions, 1)
		assert.Equal(t, "add", actions[0].Action)
		assert.Contains(t, actions[0].Detail, "would add code owners entries for repos.yaml and the managed workflow files in .github/CODEOWNERS (@acme/admins)")
		require.Len(t, lines, 1)
		assert.True(t, strings.HasPrefix(lines[0], "Would add code owners entries"))
	})
	t.Run("add", func(t *testing.T) {
		var lines []string
		files, actions, err := convergeCodeOwnersFile(ctx, codeOwnersResolved(forge.NewFakeClient(), ForgeGitHub, []string{"@acme/admins"}), false,
			func(_, _, msg string) { lines = append(lines, msg) })
		require.NoError(t, err)
		require.Len(t, files, 1)
		require.Len(t, actions, 1)
		assert.Equal(t, "add", actions[0].Action)
		assert.True(t, strings.HasPrefix(actions[0].Detail, "added code owners entries"), actions[0].Detail)
		require.Len(t, lines, 1)
		assert.True(t, strings.HasPrefix(lines[0], "Adding code owners entries"), lines[0])
	})
	t.Run("update", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.FileContents["acme/app/.github/CODEOWNERS"] = []byte("* @acme/all\n")
		files, actions, err := convergeCodeOwnersFile(ctx, codeOwnersResolved(fc, ForgeGitHub, []string{"@acme/admins"}), false, noop)
		require.NoError(t, err)
		require.Len(t, files, 1)
		assert.Equal(t, ".github/CODEOWNERS", files[0].Path)
		assert.Equal(t, "update", actions[0].Action)
		assert.True(t, strings.HasPrefix(actions[0].Detail, "updated code owners entries"))

		fc.FileContents["acme/app/.github/CODEOWNERS"] = files[0].Content
		files, actions, err = convergeCodeOwnersFile(ctx, codeOwnersResolved(fc, ForgeGitHub, []string{"@acme/admins"}), false, noop)
		require.NoError(t, err)
		assert.Empty(t, files)
		assert.Equal(t, "none", actions[0].Action)
	})
	t.Run("error", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.FileContents["acme/app/.github/CODEOWNERS"] = []byte(codeOwnersBlockEnd + "\n")
		_, actions, err := convergeCodeOwnersFile(ctx, codeOwnersResolved(fc, ForgeGitHub, []string{"@a"}), false, noop)
		require.Error(t, err)
		assert.Equal(t, "error", actions[0].Action)
	})
}

func TestCheckCodeOwnersStatus(t *testing.T) {
	ctx := context.Background()

	t.Run("not declared", func(t *testing.T) {
		var st RepoStatus
		checkCodeOwners(ctx, codeOwnersResolved(forge.NewFakeClient(), ForgeGitHub, nil), &st)
		assert.Empty(t, st.Drifts)
		assert.Nil(t, st.ManifestProtection)
	})
	t.Run("github missing file and ruleset", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.Repos = []forge.Repository{{FullName: "acme/app", DefaultBranch: "main"}}
		var st RepoStatus
		checkCodeOwners(ctx, codeOwnersResolved(fc, ForgeGitHub, []string{"@alice"}), &st)
		require.Len(t, st.Drifts, 1)
		assert.Equal(t, Drift{Field: "code-owners", Expected: "managed entries in .github/CODEOWNERS", Actual: "no code owners file"}, st.Drifts[0])
		require.NotNil(t, st.ManifestProtection)
		assert.False(t, st.ManifestProtection.Satisfied)
		assert.NotEmpty(t, st.ManifestProtection.Problems)
	})
	t.Run("github current and protected", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.Repos = []forge.Repository{{FullName: "acme/app", DefaultBranch: "main"}}
		fc.BranchRulesets["acme/app/main"] = []forge.BranchRuleset{protectedRuleset()}
		plan, err := planCodeOwnersFile(ctx, fc, "acme", "app", ForgeGitHub, []string{"@alice"}, false)
		require.NoError(t, err)
		fc.FileContents["acme/app/.github/CODEOWNERS"] = plan.Content
		var st RepoStatus
		checkCodeOwners(ctx, codeOwnersResolved(fc, ForgeGitHub, []string{"@alice"}), &st)
		assert.Empty(t, st.Drifts)
		require.NotNil(t, st.ManifestProtection)
		assert.True(t, st.ManifestProtection.Satisfied)
	})
	t.Run("gitlab drift only", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.FileContents["acme/app/CODEOWNERS"] = []byte("* @grp\n")
		var st RepoStatus
		checkCodeOwners(ctx, codeOwnersResolved(fc, ForgeGitLab, []string{"@grp/admins"}), &st)
		require.Len(t, st.Drifts, 1)
		assert.Equal(t, "no managed entries", st.Drifts[0].Actual)
		assert.Nil(t, st.ManifestProtection)
	})
	t.Run("out of date", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.Repos = []forge.Repository{{FullName: "acme/app", DefaultBranch: "main"}}
		fc.FileContents["acme/app/.github/CODEOWNERS"] = []byte(codeOwnersBlockBegin + "\nrepos.yaml @old\n" + codeOwnersBlockEnd + "\n")
		var st RepoStatus
		checkCodeOwners(ctx, codeOwnersResolved(fc, ForgeGitHub, []string{"@alice"}), &st)
		require.Len(t, st.Drifts, 1)
		assert.Equal(t, "managed entries out of date", st.Drifts[0].Actual)
	})
	t.Run("error", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.GetFileContentErrors = map[string]error{"acme/app/.github/CODEOWNERS": errors.New("boom")}
		var st RepoStatus
		checkCodeOwners(ctx, codeOwnersResolved(fc, ForgeGitHub, []string{"@a"}), &st)
		assert.Contains(t, st.Error, "checking code owners for acme/app")
	})
}

// A code owners file install cannot update stops an installed repository
// before any variable or secret changes.
func TestConverge_CodeOwnersPlanningFailsBeforeCredentialWrites(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")
	fc.VariableValues["acme/api/FULLSEND_MINT_URL"] = "https://old-mint.example.com"
	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflow("v1.0.0")
	}
	// An end marker with no start marker cannot be merged.
	fc.FileContents["acme/api/.github/CODEOWNERS"] = []byte(codeOwnersBlockEnd + "\n")

	m := newConvergeManifest(repoNames...)
	m.GitHub.Repos[0].CodeOwners = []string{"@acme/admins"}

	sc := &fakeScaffoldCommit{}
	result, err := Converge(context.Background(), convergeCfgWithDefaults(m), newTestClientFactory(fc), sc.fn(), noopProgress)
	require.NoError(t, err)
	failed := result.Failed()
	require.Len(t, failed, 1)
	require.Error(t, failed[0].Error)
	assert.Contains(t, failed[0].Error.Error(), "planning code owners")
	assert.Equal(t, "https://old-mint.example.com", fc.VariableValues["acme/api/FULLSEND_MINT_URL"],
		"no variable may change when code owners planning fails")
	for _, a := range failed[0].Actions {
		assert.False(t, strings.HasPrefix(a.Component, "var:") || strings.HasPrefix(a.Component, "secret:"),
			"unexpected credential action %+v", a)
	}
}

// On a fresh install too, a code owners file install cannot update stops
// the repository before its first write.
func TestConverge_FreshCodeOwnersPlanningFailsBeforeWrites(t *testing.T) {
	t.Run("missing BEGIN", func(t *testing.T) {
		assertFreshCodeOwnersRefusal(t, codeOwnersBlockEnd+"\n", "incomplete fullsend managed block")
	})
	t.Run("extra END", func(t *testing.T) {
		block := renderCodeOwnersBlock(ForgeGitHub, []string{"repos.yaml"}, []string{"@acme/admins"})
		assertFreshCodeOwnersRefusal(t, block+codeOwnersBlockEnd+"\n", "extra fullsend END marker")
	})
}

func assertFreshCodeOwnersRefusal(t *testing.T, existing, wantProblem string) {
	t.Helper()
	fc := newFakeClientForBatch("acme/api")
	fc.Secrets["acme/api/"+forge.SecretGCPProjectID] = true
	fc.Secrets["acme/api/"+forge.SecretGCPWIFProvider] = true
	fc.VariableValues["acme/api/"+forge.VarGCPRegion] = "us-central1"
	fc.FileContents["acme/api/.github/CODEOWNERS"] = []byte(existing)
	m := newConvergeManifest("acme/api")
	m.GitHub.Repos[0].CodeOwners = []string{"@acme/admins"}
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(m))
	// A trace signing key plan makes the fresh path write a secret before
	// Install, the first write a late code owners check would follow.
	plans, err := ensureTrace(t, fc, TraceKeysConfig{Manifest: cfg.Manifest})
	require.NoError(t, err)
	cfg.TraceKeyPlans = plans
	sc := &fakeScaffoldCommit{}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	require.NoError(t, err)
	failed := result.Failed()
	require.Len(t, failed, 1)
	require.ErrorContains(t, failed[0].Error, "planning code owners")
	assert.ErrorContains(t, failed[0].Error, wantProblem)
	assertNoForgeWrites(t, fc)
	assert.False(t, sc.called, "no scaffold commit may be made")
}

func TestPlanCodeOwnersFile_PreservesLargeGitHubFile(t *testing.T) {
	// A valid file between the JSON Contents API's 1 MiB threshold and
	// GitHub's 3 MB CODEOWNERS limit, with user rules at both ends.
	want := []byte("/legacy/ @acme/legacy\n" + strings.Repeat("# team ownership policy\n", 50000) + "/docs/ @acme/docs\n")
	plan := func(body []byte) *codeOwnersFile {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)
			switch r.URL.Path {
			case "/repos/acme/app/commits":
				assert.Equal(t, "1", r.URL.Query().Get("per_page"))
				fmt.Fprint(w, `[{"sha":"tip","commit":{"tree":{"sha":"root"}}}]`)
			case "/repos/acme/app/git/trees/root":
				fmt.Fprintf(w, `{"tree":[{"path":"CODEOWNERS","type":"blob","mode":"100644","sha":%q}]}`, forge.GitBlobSHA(body))
			case "/repos/acme/app/contents/CODEOWNERS":
				if r.Header.Get("Accept") == "application/vnd.github.raw" && r.URL.Query().Get("ref") == "tip" {
					w.Header().Set("Content-Type", "text/plain")
					_, _ = w.Write(body)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"type":"file","size":%d,"encoding":"none","content":""}`, len(body))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		client := github.New("").WithBaseURL(srv.URL)
		result, err := planCodeOwnersFile(context.Background(), client, "acme", "app", ForgeGitHub, []string{"@acme/admins"}, false)
		require.NoError(t, err)
		require.Equal(t, "CODEOWNERS", result.Path)
		return result
	}
	first := plan(want)
	require.True(t, first.Changed)
	require.True(t, bytes.HasPrefix(first.Content, want), "all pre-existing rules must survive the install")
	assert.Contains(t, string(first.Content[len(want):]), "\nrepos.yaml @acme/admins\n")
	second := plan(first.Content)
	assert.False(t, second.Changed)
	assert.True(t, second.HadBlock)
}

func TestPlanCodeOwnersFile_GitHubSizeLimitIncludesManagedBlock(t *testing.T) {
	fc := forge.NewFakeClient()
	plan := func() (*codeOwnersFile, error) {
		return planCodeOwnersFile(context.Background(), fc, "acme", "app", ForgeGitHub, []string{"@acme/admins"}, false)
	}
	empty, err := plan()
	require.NoError(t, err)
	key := "acme/app/" + empty.Path
	// Account for the terminating newline and the blank line before the block.
	fc.FileContents[key] = append(bytes.Repeat([]byte("#"), 3_000_000-len(empty.Content)-3), '\n')
	below, err := plan()
	require.NoError(t, err)
	require.Len(t, below.Content, 2_999_999)
	fc.FileContents[key] = append([]byte("#"), fc.FileContents[key]...)
	tooLarge, err := plan()
	require.ErrorContains(t, err, "3000000 bytes")
	assert.Nil(t, tooLarge)
}
