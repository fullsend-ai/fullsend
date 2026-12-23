package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// wideningInstallPreset supplies a cross-repo tracking target the code
// defaults do not allow, so declaring it for an installed repository without
// a base file widens the effective configuration.
const wideningInstallPreset = "version: \"1\"\ntracker:\n  github:\n    allowed_targets:\n      repos:\n        - acme/other\n"

// assertNoInstallWrites fails when the fake client recorded any forge write.
func assertNoInstallWrites(t *testing.T, fc *forge.FakeClient) {
	t.Helper()
	assert.Empty(t, fc.CreatedFiles, "no file writes")
	assert.Empty(t, fc.CommittedFiles, "no commits")
	assert.Empty(t, fc.CommittedFilesToBranch, "no branch commits")
	assert.Empty(t, fc.ForceCommittedFiles, "no forced commits")
	assert.Empty(t, fc.CreatedBranches, "no branches")
	assert.Empty(t, fc.CreatedProposals, "no PR/MR")
	// Counted, not printed: a secret value must not reach the test log.
	assert.Zero(t, len(fc.CreatedSecrets), "no secret writes")
	assert.Empty(t, fc.DeletedSecrets, "no secret deletions")
	assert.Empty(t, fc.Variables, "no variable writes")
	assert.Empty(t, fc.UpdatedVariables, "no variable updates")
	assert.Empty(t, fc.DeletedVariables, "no variable deletions")
}

// A layered safety rejection stops `repos install` before repos.yaml is
// persisted or the forge is written to. The manifest edits install plans
// (here the install defaults and the trace_context of a pending install) are
// applied in memory and compared with the installed layers first, for an
// overlay relaxation and for a preset replacement alike; selecting an
// installed glob-covered repository plans no edit at all (#8219). The
// refused run reports no repos.yaml edit either.
func TestRunReposInstall_SafetyRejectionLeavesManifestByteIdentical(t *testing.T) {
	const header = `version: 1
%DEFAULTS%github:
  mint_url: https://mint.example.com
  fullsend_ref: v1.0.0
  inference:
    auth: vertex-wif
  repos:
`
	type scenario struct {
		name    string
		entries string // manifest repos list
		target  string // repository whose layers are rejected
		others  []string
		pending bool // credentials only, no shim workflow
		edit    func(*reposInstallConfig)
	}
	scenarios := []scenario{
		{
			name:    "glob-covered selection",
			entries: "    - name: acme/*\n",
			target:  "acme/api",
			edit: func(o *reposInstallConfig) {
				o.repoFilter = []string{"acme/api"}
			},
		},
		{
			name:    "selection beside other entries",
			entries: "    - name: acme/other\n    - name: acme/api\n",
			target:  "acme/api",
			others:  []string{"acme/other"},
			edit: func(o *reposInstallConfig) {
				o.repoFilter = []string{"acme/api"}
			},
		},
		{
			name:    "managed defaults",
			entries: "    - name: acme/api\n",
			target:  "acme/api",
			pending: true,
			edit:    func(*reposInstallConfig) {},
		},
	}
	rejections := []struct {
		name         string
		defaults     string
		targetConfig string
		want         string
	}{
		{
			name:         "overlay relaxation",
			targetConfig: managedConfigMarker + "kill_switch: true\n",
			want:         "kill_switch",
		},
		{
			name:         "preset relaxation",
			defaults:     "defaults:\n  config_base:\n    source: preset.yaml\n",
			targetConfig: managedConfigMarker + "{}\n",
			want:         "tracker.github.allowed_targets",
		},
	}

	for _, sc := range scenarios {
		for _, rej := range rejections {
			t.Run(sc.name+"/"+rej.name, func(t *testing.T) {
				manifestYAML := strings.Replace(header, "%DEFAULTS%", rej.defaults, 1) + sc.entries
				manifestPath := writeTestManifest(t, manifestYAML)
				require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(manifestPath), "preset.yaml"), []byte(wideningInstallPreset), 0o644))

				names := append([]string{sc.target}, sc.others...)
				var fc *forge.FakeClient
				if sc.pending {
					fc = newInstallFakeClient(names...)
					fc.Secrets[sc.target+"/FULLSEND_GCP_PROJECT_ID"] = true
				} else {
					fc = newInstalledFakeClientCLI(names...)
				}
				fc.FileContents[overlayPath(sc.target)] = []byte(rej.targetConfig)
				for _, other := range sc.others {
					fc.FileContents[overlayPath(other)] = []byte(managedConfigMarker + "{}\n")
				}

				opts := githubManagedInstallOpts(manifestPath, fc)
				sc.edit(opts)
				var err error
				out := captureStdout(t, func() { err = runReposInstall(context.Background(), opts) })

				require.Error(t, err)
				assert.Contains(t, err.Error(), rej.want)
				// Compared without printing: a seed the refused run generated is
				// never written, so none can be checked for first.
				assert.False(t, strings.Contains(out, "Persisted"), "a refused run reports no repos.yaml edit")
				data, readErr := os.ReadFile(manifestPath)
				require.NoError(t, readErr)
				assert.Equal(t, manifestYAML, string(data), "repos.yaml must be byte-identical after a rejection")
				assertNoInstallWrites(t, fc)
			})
		}
	}
}

// Effective-infrastructure conflicts (a mint URL that the repos.yaml
// mint_url and the declared configuration disagree on, or a Vertex flag
// that contradicts the declared value) are rejected before the planned
// tracking writeback is persisted, so repos.yaml stays byte-identical
// — including for a pristine glob-covered repository — and the refused run
// reports no repos.yaml edit.
func TestRunReposInstall_InfrastructureConflictLeavesManifestByteIdentical(t *testing.T) {
	const manifestHeader = `version: 1
defaults:
  config:
    %CONFIG%github:
  mint_url: https://mint.example.com
  fullsend_ref: v1.0.0
  inference:
    auth: vertex-wif
  repos:
`
	scenarios := []struct {
		name    string
		config  string
		entries string
		filter  []string
		edit    func(*reposInstallConfig)
		want    string
	}{
		{
			name:    "mint URL conflict",
			config:  "mint_url: https://other-mint.example.com\n",
			entries: "    - name: acme/api\n",
			want:    "mint URL conflict",
		},
		{
			name:    "mint URL conflict on a glob-covered selection",
			config:  "mint_url: https://other-mint.example.com\n",
			entries: "    - name: acme/*\n",
			filter:  []string{"acme/api"},
			want:    "mint URL conflict",
		},
		{
			name:    "vertex project flag contradicts declared project",
			config:  "inference:\n      project: declared-project\n",
			entries: "    - name: acme/api\n",
			want:    "disagrees with inference.project",
		},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			manifestYAML := strings.Replace(manifestHeader, "%CONFIG%", sc.config, 1) + sc.entries
			manifestPath := writeTestManifest(t, manifestYAML)
			fc := newInstallFakeClient("acme/api")
			fc.Secrets["acme/api/FULLSEND_GCP_PROJECT_ID"] = true

			opts := githubManagedInstallOpts(manifestPath, fc)
			opts.repoFilter = sc.filter
			var err error
			out := captureStdout(t, func() { err = runReposInstall(context.Background(), opts) })

			require.Error(t, err)
			assert.Contains(t, err.Error(), sc.want)
			// Compared without printing: a seed the refused run generated is
			// never written, so none can be checked for first.
			assert.False(t, strings.Contains(out, "Persisted"), "a refused run reports no repos.yaml edit")
			data, readErr := os.ReadFile(manifestPath)
			require.NoError(t, readErr)
			assert.Equal(t, manifestYAML, string(data), "repos.yaml must be byte-identical after a rejection")
			assertNoInstallWrites(t, fc)
		})
	}
}

// A --require-manifest-protection refusal stops `repos install` before the
// manifest is persisted or the forge is written to: the preflight runs
// after the GitLab trigger-account recovery (#8437) but before every later
// stage, the manifest write-back and the GitLab schedule repair, so a
// refused repository — a GitHub repository whose rulesets do not together
// protect the default branch — sees no write at all, fails the run, and
// repos.yaml stays byte-identical. A repository the check does not cover —
// one without code_owners, or any GitLab repository (ADR 0101) — is
// likewise skipped before any write, but is reported as out of scope and
// does not fail the run.
func TestRunReposInstall_ManifestProtectionRefusalLeavesManifestByteIdentical(t *testing.T) {
	scenarios := []struct {
		name         string
		manifestYAML string
		gitlab       bool
		wantFail     bool
		want         string
	}{
		{
			name: "github repository without a protecting ruleset",
			manifestYAML: `version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  mint_url: https://mint.example.com
  fullsend_ref: v1.0.0
  repos:
    - name: acme/api
      code_owners:
        - "@acme/admins"
`,
			wantFail: true,
			want:     "no active ruleset on main requires a pull request with code owner review",
		},
		{
			name: "github repository without code owners",
			manifestYAML: `version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  mint_url: https://mint.example.com
  fullsend_ref: v1.0.0
  repos:
    - name: acme/api
`,
			want: "declares no code_owners",
		},
		{
			name: "gitlab repository is skipped out of scope for privileged apply",
			manifestYAML: `version: 1
defaults:
  inference:
    auth: vertex-wif
gitlab:
  url: https://gitlab.example.com
  fullsend_ref: v1.0.0
  repos:
    - name: group/project
      code_owners:
        - "@acme/admins"
`,
			gitlab: true,
			want:   "privileged apply is decided for GitHub only (ADR 0101)",
		},
		{
			name: "github repository with legacy tracker config is not migrated",
			manifestYAML: `version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  mint_url: https://mint.example.com
  fullsend_ref: v1.0.0
  repos:
    - name: acme/api
      code_owners:
        - "@acme/admins"
      config:
        tracker: github
`,
			wantFail: true,
			want:     "no active ruleset on main requires a pull request with code owner review",
		},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			manifestPath := writeTestManifest(t, sc.manifestYAML)

			var fc *forge.FakeClient
			var opts *reposInstallConfig
			var contained []string
			if sc.gitlab {
				fc = forge.NewFakeClient()
				fc.InstallationToken = true
				fc.AuthenticatedUser = "fullsend-app[bot]"
				fc.CollaboratorPermissions = map[string]string{
					"group/project/fullsend-app[bot]": "write",
				}
				fc.Repos = []forge.Repository{{
					FullName:      "group/project",
					Name:          "project",
					DefaultBranch: "main",
				}}
				opts = gitlabInstallOpts(manifestPath, fc)
				// The interrupted-bootstrap recovery is the one documented
				// exception: it still runs before the refusal (#8437).
				opts.testContainTriggerAccount = func(_ context.Context, _ forge.Client, owner, repo string) error {
					contained = append(contained, owner+"/"+repo)
					return nil
				}
			} else {
				fc = newInstallFakeClient("acme/api")
				opts = githubManagedInstallOpts(manifestPath, fc)
			}
			opts.requireManifestProtection = true

			var err error
			out := captureStdout(t, func() { err = runReposInstall(context.Background(), opts) })

			if sc.wantFail {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "repos failed")
			} else {
				require.NoError(t, err)
			}
			assert.Contains(t, out, sc.want)
			// Compared without printing: a seed the refused run generated is
			// never written, so none can be checked for first.
			assert.False(t, strings.Contains(out, "Persisted"), "a refused run reports no repos.yaml edit")
			data, readErr := os.ReadFile(manifestPath)
			require.NoError(t, readErr)
			assert.Equal(t, sc.manifestYAML, string(data), "repos.yaml must be byte-identical after a refusal")
			assertNoInstallWrites(t, fc)
			if sc.gitlab {
				assert.Equal(t, []string{"group/project"}, contained,
					"the interrupted-bootstrap recovery still runs before the refusal (#8437)")
			}
		})
	}
}

// With --require-manifest-protection, a manifest that mixes a protected
// GitHub repository with an out-of-scope GitLab repository keeps the run
// green: the GitLab repository is skipped and reported as out of scope
// instead of failing the run, and the GitHub repository still converges.
func TestRunReposInstall_ManifestProtectionOutOfScopeSkipKeepsRunGreen(t *testing.T) {
	manifestYAML := `version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  mint_url: https://mint.example.com
  fullsend_ref: v1.0.0
  repos:
    - name: acme/api
      code_owners:
        - "@acme/admins"
gitlab:
  url: https://gitlab.example.com
  fullsend_ref: v1.0.0
  repos:
    - name: group/project
      code_owners:
        - "@acme/admins"
`
	manifestPath := writeTestManifest(t, manifestYAML)
	fc := newInstallFakeClient("acme/api", "group/project")
	fc.BranchRulesets["acme/api/main"] = []forge.BranchRuleset{{
		ID:                   7,
		Name:                 "protect manifest",
		Enforcement:          "active",
		CurrentUserCanBypass: "never",
		PullRequest: &forge.PullRequestRule{
			RequiredApprovingReviewCount: 1,
			RequireCodeOwnerReview:       true,
			DismissStaleReviewsOnPush:    true,
			RequireLastPushApproval:      true,
		},
	}}

	// Phase one installs the GitHub repository without the flag so the
	// managed code owners file lands on the default branch; the GitLab
	// repository is filtered out and stays untouched.
	first := githubManagedInstallOpts(manifestPath, fc)
	first.repoFilter = []string{"acme/api"}
	require.NoError(t, runReposInstall(context.Background(), first))

	// Phase two runs with the flag over both repositories: the GitHub
	// repository converges and the GitLab repository is skipped.
	second := githubManagedInstallOpts(manifestPath, fc)
	second.requireManifestProtection = true
	var err error
	out := captureStdout(t, func() { err = runReposInstall(context.Background(), second) })
	require.NoError(t, err)
	assert.Contains(t, out, "[group/project] skipped: out of scope for manifest protection")
	assert.Contains(t, out, "privileged apply is decided for GitHub only (ADR 0101)")
	assert.NotContains(t, out, "repos failed")
	assert.NotContains(t, out, "FAILED: group/project")
}

// A Forgejo selection under --require-manifest-protection is out of scope
// for the check, so the run reports each Forgejo repository as skipped
// before its installer instead of letting it write ahead of the preflight.
func TestRunReposInstall_ForgejoManifestProtectionSkipsBeforeInstaller(t *testing.T) {
	manifestYAML := `version: 1
defaults:
  inference:
    auth: vertex-wif
forgejo:
  instances:
    - alias: home
      url: https://forgejo.example.com
      repos:
        - name: org/lib
          vendor: true
`
	for _, tt := range []struct {
		name      string
		flag      bool
		wantErr   bool
		wantBuilt bool
	}{
		{name: "flag on skips before the installer", flag: true},
		{name: "flag off reaches the installer", wantErr: true, wantBuilt: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			manifestPath := writeTestManifest(t, manifestYAML)
			clientBuilt := false
			opts := &reposInstallConfig{
				manifest:    manifestPath,
				concurrency: 4,
				repoFilter:  []string{"forgejo:home/org/lib"},
				testForgejo: &forgejoTestHooks{
					newClient: func(baseURL, token string) (repos.ForgejoFileClient, error) {
						clientBuilt = true
						return failingForgejo{}, nil
					},
					lookupEnv: func(string) (string, bool) { return "token", true },
				},
			}
			opts.requireManifestProtection = tt.flag

			var runErr error
			out := captureStdout(t, func() { runErr = runReposInstall(context.Background(), opts) })

			if tt.wantErr {
				require.Error(t, runErr)
				assert.ErrorContains(t, runErr, "forgejo install")
			} else {
				require.NoError(t, runErr)
				assert.Contains(t, out, "[forgejo:home/org/lib] skipped: out of scope for manifest protection")
				assert.Contains(t, out, "privileged apply is decided for GitHub only (ADR 0101)")
			}
			assert.Equal(t, tt.wantBuilt, clientBuilt)
		})
	}
}

// In a mixed selection under --require-manifest-protection, the GitLab
// containment recovery still runs and the GitLab repository is reported
// out of scope, while the Forgejo repositories are reported skipped
// before their installer instead of writing ahead of the preflight.
func TestRunReposInstall_ForgejoManifestProtectionMixedSelectionSkipsForgejo(t *testing.T) {
	manifestPath := writeTestManifest(t, triggerForgejoMixedManifest)
	fc := newTriggerInstallFake(t)

	clientBuilt := false
	opts := gitlabInstallOpts(manifestPath, fc)
	opts.repoFilter = []string{"group/project", "forgejo:home/org/lib"}
	opts.testForgejo = &forgejoTestHooks{
		newClient: func(baseURL, token string) (repos.ForgejoFileClient, error) {
			clientBuilt = true
			return failingForgejo{}, nil
		},
		lookupEnv: func(string) (string, bool) { return "token", true },
	}
	opts.requireManifestProtection = true
	var contained []string
	opts.testContainTriggerAccount = func(_ context.Context, _ forge.Client, owner, repo string) error {
		contained = append(contained, owner+"/"+repo)
		return nil
	}

	var runErr error
	out := captureStdout(t, func() { runErr = runReposInstall(context.Background(), opts) })

	require.NoError(t, runErr)
	assert.Equal(t, []string{"group/project"}, contained,
		"the interrupted-bootstrap recovery still runs before the skip")
	assert.Contains(t, out, "[forgejo:home/org/lib] skipped: out of scope for manifest protection")
	assert.Contains(t, out, "[group/project] skipped: out of scope for manifest protection")
	assert.False(t, clientBuilt, "no Forgejo client is built under the flag")
	assert.Empty(t, fc.CommittedFilesToBranch, "no scaffold is committed")
	assert.Empty(t, fc.CreatedFiles, "no file is written")
}
