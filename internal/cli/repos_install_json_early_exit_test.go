package cli

import (
	"context"
	"errors"
	"maps"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// earlyExitMixedManifest declares one GitLab repository, whose trigger-account
// containment the tests fail, and two GitHub repositories: acme/api, which
// the tests leave with a hand-authored overlay so that install skips it for
// adoption, and acme/web, which installs normally.
const earlyExitMixedManifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  mint_url: https://mint.example.com
  fullsend_ref: v1.0.0
  repos:
    - name: acme/api
    - name: acme/web
gitlab:
  url: https://gitlab.example.com
  fullsend_ref: v0.43.0
  repos:
    - name: group/project
`

// newEarlyExitMixedFake returns one fake that serves the GitLab repository
// and both GitHub repositories of earlyExitMixedManifest. acme/api carries a
// hand-authored overlay, so install skips it for adoption.
func newEarlyExitMixedFake(t *testing.T) *forge.FakeClient {
	t.Helper()
	fc := newTriggerInstallFake(t)
	gh := newInstallFakeClient("acme/api", "acme/web")
	fc.Repos = append(fc.Repos, gh.Repos...)
	maps.Copy(fc.CollaboratorPermissions, gh.CollaboratorPermissions)
	maps.Copy(fc.PipelineVarOverrideRoles, gh.PipelineVarOverrideRoles)
	fc.FileContents[overlayPath("acme/api")] = []byte("kill_switch: false\n# hand-authored\n")
	return fc
}

// Every exit between trigger-account containment and the end of
// runReposInstall still reports the repositories whose outcome is already
// known: the containment failure always, and the adoption skip once the
// configuration preflight has recorded it.
//
// Not covered, because the fakes cannot reach it: target-forge resolution
// (manifest.DistinctForgesFor). It fails only for an invalid glob pattern,
// and manifest validation and the selection preflights before it reject
// every such pattern first.
func TestRunReposInstallJSON_EarlyReturnsKeepKnownOutcomes(t *testing.T) {
	const containErr = "restoring Developer access"
	cases := []struct {
		name    string
		wantErr string
		// manifest defaults to earlyExitMixedManifest.
		manifest string
		// skipped reports whether the adoption skip of acme/api is
		// recorded before this exit.
		skipped bool
		// edited reports whether the exit follows the repos.yaml write, so
		// that acme/web, which has no other outcome, is reported as failed
		// with the edits the run persisted for it.
		edited bool
		// setup adjusts the fake and the options; path is the manifest.
		setup func(t *testing.T, path string, fc *forge.FakeClient, opts *reposInstallConfig)
	}{
		{
			name:     "selection match",
			manifest: triggerSelectionManifest,
			wantErr:  "matching repository selection",
			setup: func(_ *testing.T, _ string, fc *forge.FakeClient, opts *reposInstallConfig) {
				fc.Errors["ListOrgRepos"] = errors.New("listing unavailable")
				opts.repoFilter = []string{"group/project"}
			},
		},
		{
			name:     "forgejo",
			manifest: triggerForgejoMixedManifest,
			wantErr:  "FULLSEND_FORGEJO_HOME_TOKEN",
			setup: func(_ *testing.T, _ string, _ *forge.FakeClient, opts *reposInstallConfig) {
				opts.repoFilter = []string{"group/project", "forgejo:home/org/lib"}
				opts.testForgejo = forgejoEnv(map[string]string{})
			},
		},
		{
			name:    "configuration preflight",
			wantErr: "configuration preflight",
			setup: func(_ *testing.T, _ string, fc *forge.FakeClient, _ *reposInstallConfig) {
				// A marked overlay with content install cannot parse is
				// not an adoption case: it stops the run.
				fc.FileContents[overlayPath("acme/web")] = []byte(managedConfigMarker + "kill_switch: [unterminated\n")
			},
		},
		{
			name:    "token scope",
			wantErr: "missing",
			skipped: true,
			setup: func(_ *testing.T, _ string, fc *forge.FakeClient, _ *reposInstallConfig) {
				fc.InstallationToken = false
				fc.TokenScopes = []string{"read:org"}
			},
		},
		{
			name:    "trace key planning",
			wantErr: "planning trace signing keys",
			skipped: true,
			setup: func(t *testing.T, path string, _ *forge.FakeClient, opts *reposInstallConfig) {
				// Rotation needs to record the new key in repos.yaml,
				// which a read-only file cannot take.
				opts.rotateTraceSigningKey = true
				require.NoError(t, os.Chmod(path, 0o444))
			},
		},
		{
			name:    "repos.yaml writeback",
			wantErr: "changed after this run loaded it",
			skipped: true,
			setup: func(t *testing.T, path string, _ *forge.FakeClient, opts *reposInstallConfig) {
				// Another install rewrites repos.yaml after this run
				// loaded it and before it writes its own edits.
				contain := opts.testContainTriggerAccount
				opts.testContainTriggerAccount = func(ctx context.Context, c forge.Client, owner, repo string) error {
					require.NoError(t, os.WriteFile(path, []byte(mustReadFile(t, path)+"# edited elsewhere\n"), 0o644))
					return contain(ctx, c, owner, repo)
				}
			},
		},
		{
			name:    "converge error",
			wantErr: "--openai-api-key was supplied",
			skipped: true,
			edited:  true,
			setup: func(_ *testing.T, _ string, _ *forge.FakeClient, opts *reposInstallConfig) {
				// Converge rejects a credential input that no selected
				// repository consumes, before any repository result.
				opts.openAIAPIKey = "sk-unused-by-vertex-repos"
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manifest := tc.manifest
			if manifest == "" {
				manifest = earlyExitMixedManifest
			}
			path := writeTestManifest(t, manifest)
			fc := newEarlyExitMixedFake(t)
			opts := githubManagedInstallOpts(path, fc)
			opts.testContainTriggerAccount = func(context.Context, forge.Client, string, string) error {
				return errors.New(containErr)
			}
			tc.setup(t, path, fc, opts)

			doc, stderr, err := runInstallJSONCaptured(t, opts)
			require.ErrorContains(t, err, tc.wantErr)

			assert.Contains(t, stderr, "Loading manifest")

			rep := decodeInstallReport(t, doc)
			assert.False(t, rep.Success)
			assert.Contains(t, rep.Error, tc.wantErr)
			byName := make(map[string]installJSONRepo)
			for _, r := range rep.Repos {
				name := r.Owner + "/" + r.Name
				_, dup := byName[name]
				assert.False(t, dup, "%s must appear once: %+v", name, rep.Repos)
				byName[name] = r
			}

			contained, ok := byName["group/project"]
			require.True(t, ok, "the containment failure is reported: %+v", rep.Repos)
			assert.Equal(t, "gitlab", contained.Forge)
			assert.Equal(t, installOutcomeFailed, contained.Outcome)
			assert.Contains(t, contained.Error, containErr)

			wantRepos, wantSkipped := 1, 0
			if tc.skipped {
				wantRepos, wantSkipped = 2, 1
				adoption, ok := byName["acme/api"]
				require.True(t, ok, "the adoption skip is reported: %+v", rep.Repos)
				assert.Equal(t, "github", adoption.Forge)
				assert.Equal(t, installOutcomeSkipped, adoption.Outcome)
				assert.Contains(t, adoption.Error, "adoption required")
			}
			wantFailed := 1
			if tc.edited {
				wantRepos++
				wantFailed++
				web, ok := byName["acme/web"]
				require.True(t, ok, "the persisted edits are reported: %+v", rep.Repos)
				assert.Equal(t, "github", web.Forge)
				assert.Equal(t, installOutcomeFailed, web.Outcome)
				assert.Contains(t, web.Error, tc.wantErr)
				assert.NotEmpty(t, web.ManifestEdits)
			}
			assert.Len(t, rep.Repos, wantRepos, "repos: %+v", rep.Repos)
			assert.Equal(t, installJSONSummary{Failed: wantFailed, Skipped: wantSkipped}, rep.Summary)
		})
	}
}

// A repository left out for refused trace keys reaches the report as
// skipped, next to the repository that installs.
func TestRunReposInstallJSON_TraceKeyRefusalIsReportedAsSkipped(t *testing.T) {
	const web = "    - name: acme/web\n"
	path := writeTestManifest(t, githubUnmanagedManifestYAML+web)
	fc := newInstallFakeClient("acme/api", "acme/web")
	// A malformed key ID variable makes install refuse acme/api's keys.
	fc.VariableValues["acme/api/"+forge.VarTraceSigningKeyID] = "not-a-key-id"
	fc.VariablesExist["acme/api/"+forge.VarTraceSigningKeyID] = true

	doc, _, err := runInstallJSONCaptured(t, githubManagedInstallOpts(path, fc))
	require.EqualError(t, err, "1 repos failed")

	rep := decodeInstallReport(t, doc)
	assert.False(t, rep.Success)
	require.Len(t, rep.Repos, 2, "one entry per repository: %+v", rep.Repos)
	api, web2 := rep.Repos[0], rep.Repos[1]
	assert.Equal(t, "api", api.Name)
	assert.Equal(t, installOutcomeSkipped, api.Outcome)
	assert.Equal(t, "github", api.Forge)
	assert.NotEmpty(t, api.Error)
	assert.Equal(t, "web", web2.Name)
	assert.Equal(t, installOutcomeInstalled, web2.Outcome)
	assert.Equal(t, installJSONSummary{Installed: 1, Skipped: 1}, rep.Summary)
}

// A manifest-protection refusal must reach --json: the refused repository
// is reported with a failed outcome and counted in summary.failed instead
// of being omitted while the text summary still says "1 repos failed".
func TestRunReposInstallJSON_ManifestProtectionRefusalIsReportedAsFailed(t *testing.T) {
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
`
	path := writeTestManifest(t, manifestYAML)
	fc := newInstallFakeClient("acme/api")

	opts := githubManagedInstallOpts(path, fc)
	opts.requireManifestProtection = true

	doc, _, err := runInstallJSONCaptured(t, opts)
	require.EqualError(t, err, "1 repos failed")

	rep := decodeInstallReport(t, doc)
	assert.False(t, rep.Success)
	require.Len(t, rep.Repos, 1, "the refused repository is reported: %+v", rep.Repos)
	api := rep.Repos[0]
	assert.Equal(t, "acme", api.Owner)
	assert.Equal(t, "api", api.Name)
	assert.Equal(t, "github", api.Forge)
	assert.Equal(t, installOutcomeFailed, api.Outcome)
	assert.Contains(t, api.Error, "no active ruleset on main requires a pull request with code owner review")
	assert.Equal(t, installJSONSummary{Failed: 1}, rep.Summary)
}
