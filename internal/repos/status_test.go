package repos

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/appsetup"
	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/poll"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestManifest() *Manifest {
	return &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v2.3.0",
			Repos: []RepoEntry{
				{Name: "acme-corp/api-server"},
				{Name: "acme-corp/web-frontend"},
			},
		},
	}
}

const shimWorkflow = `name: fullsend
on:
  workflow_dispatch:
jobs:
  dispatch:
    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@v2.3.0
`

func populateInstalledRepo(t testing.TB, fc *forge.FakeClient, owner, repo, ref, mintURL, region string) {
	t.Helper()
	serveGitHubScaffold(fc, shimOwner+"/"+shimRepo, ref)
	fc.VariableValues[owner+"/"+repo+"/FULLSEND_MINT_URL"] = mintURL
	fc.VariableValues[owner+"/"+repo+"/FULLSEND_GCP_REGION"] = region
	fc.VariableValues[owner+"/"+repo+"/FULLSEND_APP_SET"] = appsetup.DefaultAppSet

	if fc.Secrets == nil {
		fc.Secrets = make(map[string]bool)
	}
	fc.Secrets[owner+"/"+repo+"/FULLSEND_GCP_PROJECT_ID"] = true
	fc.Secrets[owner+"/"+repo+"/FULLSEND_GCP_WIF_PROVIDER"] = true

	// Generate scaffold files from the same templates that status
	// compares against, so content-drift detection is accurate.
	files, err := BuildScaffoldFiles(InstallConfig{
		Owner:         owner,
		Repo:          repo,
		Forge:         ForgeGitHub,
		Roles:         config.PerRepoDefaultRoles(),
		MintURL:       mintURL,
		UpstreamRef:   ref,
		UpstreamTag:   ref,
		ManagedConfig: emptyManagedOverlay(t),
	})
	if err != nil {
		t.Fatalf("populateInstalledRepo: BuildScaffoldFiles: %v", err)
	}

	fullName := owner + "/" + repo
	for _, f := range files {
		fc.FileContents[fullName+"/"+f.Path] = f.Content
	}
}

func TestProbeRepoState_Installed(t *testing.T) {
	fc := forge.NewFakeClient()
	populateInstalledRepo(t, fc, "acme", "api", "v2.3.0", "https://mint.example.com", "us-east1")

	state, err := ProbeRepoState(context.Background(), fc, "acme", "api", ForgeGitHub, defaultForgeConfig)
	if err != nil {
		t.Fatalf("ProbeRepoState() error = %v", err)
	}
	if !state.Installed {
		t.Fatal("Installed = false, want true")
	}
	if state.MintURL != "https://mint.example.com" {
		t.Errorf("MintURL = %q, want https://mint.example.com", state.MintURL)
	}
	if state.InferenceRegion != "us-east1" {
		t.Errorf("InferenceRegion = %q, want us-east1", state.InferenceRegion)
	}
	if state.FullsendRef != "v2.3.0" {
		t.Errorf("FullsendRef = %q, want v2.3.0", state.FullsendRef)
	}
}

func TestProbeRepoState_NotInstalled(t *testing.T) {
	fc := forge.NewFakeClient()

	state, err := ProbeRepoState(context.Background(), fc, "acme", "api", ForgeGitHub, defaultForgeConfig)
	if err != nil {
		t.Fatalf("ProbeRepoState() error = %v", err)
	}
	if state.Installed {
		t.Fatal("Installed = true, want false")
	}
}

func TestProbeRepoState_ProbeError(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.VariableValues["acme/api/FULLSEND_MINT_URL"] = "https://mint.example.com"
	fc.VariableValues["acme/api/FULLSEND_GCP_REGION"] = "us-east1"
	fc.Errors["GetFileContent"] = fmt.Errorf("server error")

	state, err := ProbeRepoState(context.Background(), fc, "acme", "api", ForgeGitHub, defaultForgeConfig)
	if err == nil {
		t.Fatal("expected error for probe failure")
	}
	if state.Installed {
		t.Fatal("Installed = true, want false when probe fails")
	}
}

func TestProbeRepoState_GitLab_InstalledViaForgeToken(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.FileContents["acme/api/"+fullsendPipelineInclude] = []byte("  ref: v2.5.0\n")
	fc.Secrets["acme/api/"+forge.SecretForgeToken] = true

	state, err := ProbeRepoState(context.Background(), fc, "acme", "api", ForgeGitLab, GitLabForgeConfig())
	if err != nil {
		t.Fatalf("ProbeRepoState() error = %v", err)
	}
	if !state.Installed {
		t.Fatal("Installed = false, want true (GitLab forge token)")
	}
	if state.FullsendRef != "v2.5.0" {
		t.Errorf("FullsendRef = %q, want v2.5.0", state.FullsendRef)
	}
}

func TestProbeRepoState_GitLab_InstalledViaSchedule(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.FileContents["acme/api/"+fullsendPipelineInclude] = []byte("  ref: v2.5.0\n")
	fc.PipelineSchedules["acme/api"] = []forge.PipelineSchedule{
		{ID: 1, Description: "fullsend slash poll", Active: true},
	}

	state, err := ProbeRepoState(context.Background(), fc, "acme", "api", ForgeGitLab, GitLabForgeConfig())
	if err != nil {
		t.Fatalf("ProbeRepoState() error = %v", err)
	}
	if !state.Installed {
		t.Fatal("Installed = false, want true (GitLab schedule)")
	}
}

func TestProbeRepoState_GitLab_PollStateBranchAlone_NotInstalled(t *testing.T) {
	// Poll-state branch presence alone must not be treated as install
	// evidence: uninstall does not yet delete these branches (#7381), so
	// branch-only evidence would misclassify an uninstalled repo.
	fc := forge.NewFakeClient()
	fc.FileContents["acme/api/"+fullsendPipelineInclude] = []byte("  ref: v2.5.0\n")
	if err := fc.ForceCommitFileToBranch(context.Background(), "acme", "api", poll.PollStateBranchSlash, poll.PollStateFileName, "seed", []byte(`{"hmac":"x"}`)); err != nil {
		t.Fatalf("seed slash: %v", err)
	}

	state, err := ProbeRepoState(context.Background(), fc, "acme", "api", ForgeGitLab, GitLabForgeConfig())
	if err != nil {
		t.Fatalf("ProbeRepoState() error = %v", err)
	}
	if state.Installed {
		t.Fatal("Installed = true, want false (poll-state branch alone is not sufficient evidence)")
	}
}

func TestProbeRepoState_GitLab_PostUninstall_NotInstalled(t *testing.T) {
	// Simulates the state immediately after uninstall: the bot token and
	// pipeline schedules are gone (uninstall deletes them), but the
	// poll-state branches remain (branch deletion deferred to #7381).
	// This must not be classified as installed.
	fc := forge.NewFakeClient()
	fc.FileContents["acme/api/"+fullsendPipelineInclude] = []byte("  ref: v2.5.0\n")
	for _, branch := range gitlabPollStateBranches {
		if err := fc.ForceCommitFileToBranch(context.Background(), "acme", "api", branch, poll.PollStateFileName, "seed", []byte(`{"hmac":"x"}`)); err != nil {
			t.Fatalf("seed %s: %v", branch, err)
		}
	}

	state, err := ProbeRepoState(context.Background(), fc, "acme", "api", ForgeGitLab, GitLabForgeConfig())
	if err != nil {
		t.Fatalf("ProbeRepoState() error = %v", err)
	}
	if state.Installed {
		t.Fatal("Installed = true, want false (post-uninstall: token and schedules gone, only leftover branches remain)")
	}
}

// failForgeTokenSecretExistsClient fails RepoSecretExists only for the
// GitLab shared/role secrets that ProbeRepoState itself checks, leaving the
// generic required-secret checks inside ProbeComponents (GCP project ID and
// WIF provider) unaffected. This isolates ProbeRepoState's own error path
// from the shared RepoSecretExists method used by both.
type failForgeTokenSecretExistsClient struct {
	*forge.FakeClient
}

func (c *failForgeTokenSecretExistsClient) RepoSecretExists(ctx context.Context, owner, repo, name string) (bool, error) {
	switch name {
	case forge.SecretForgeToken, forge.SecretGitLabPollerToken, forge.SecretGitLabAnalystToken, forge.SecretGitLabCoderToken:
		return false, fmt.Errorf("denied")
	}
	return c.FakeClient.RepoSecretExists(ctx, owner, repo, name)
}

func TestProbeRepoState_GitLab_RepoSecretExistsError(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.FileContents["acme/api/"+fullsendPipelineInclude] = []byte("  ref: v2.5.0\n")
	client := &failForgeTokenSecretExistsClient{FakeClient: fc}

	_, err := ProbeRepoState(context.Background(), client, "acme", "api", ForgeGitLab, GitLabForgeConfig())
	if err == nil {
		t.Fatal("expected error when checking secret existence fails")
	}
	if !strings.Contains(err.Error(), "checking secret") {
		t.Errorf("error = %q, want it to mention checking secret", err.Error())
	}
}

func TestProbeRepoState_GitLab_InstalledViaRoleSecretAndWorkflow(t *testing.T) {
	// A role-only install has no shared FULLSEND_FORGE_TOKEN and no pipeline
	// schedule, but the workflow carrier plus any built-in role secret is
	// sufficient install evidence.
	fc := forge.NewFakeClient()
	fc.FileContents["acme/api/"+fullsendPipelineInclude] = []byte("  ref: v2.5.0\n")
	fc.Secrets["acme/api/"+forge.SecretGitLabPollerToken] = true

	state, err := ProbeRepoState(context.Background(), fc, "acme", "api", ForgeGitLab, GitLabForgeConfig())
	if err != nil {
		t.Fatalf("ProbeRepoState() error = %v", err)
	}
	if !state.Installed {
		t.Fatal("Installed = false, want true (workflow carrier plus a role secret)")
	}
}

func TestProbeRepoState_GitLab_NotInstalled(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.FileContents["acme/api/"+fullsendPipelineInclude] = []byte("  ref: v2.5.0\n")

	state, err := ProbeRepoState(context.Background(), fc, "acme", "api", ForgeGitLab, GitLabForgeConfig())
	if err != nil {
		t.Fatalf("ProbeRepoState() error = %v", err)
	}
	if state.Installed {
		t.Fatal("Installed = true, want false when GitLab has only a workflow file")
	}
}

func TestStatus_AllInstalled_NoDrift(t *testing.T) {
	fc := forge.NewFakeClient()
	m := newTestManifest()

	populateInstalledRepo(t, fc, "acme-corp", "api-server", "v2.3.0",
		"https://mint.example.com", "us-central1")
	populateInstalledRepo(t, fc, "acme-corp", "web-frontend", "v2.3.0",
		"https://mint.example.com", "us-central1")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Summary.Total != 2 {
		t.Errorf("total = %d, want 2", result.Summary.Total)
	}
	if result.Summary.Installed != 2 {
		t.Errorf("installed = %d, want 2", result.Summary.Installed)
	}
	if result.Summary.Drifted != 0 {
		t.Errorf("drifted = %d, want 0", result.Summary.Drifted)
	}
	if result.Summary.NotInstalled != 0 {
		t.Errorf("not installed = %d, want 0", result.Summary.NotInstalled)
	}

	for _, s := range result.Repos {
		if !s.Installed {
			t.Errorf("%s/%s: want installed", s.Owner, s.Repo)
		}
		if len(s.Drifts) != 0 {
			t.Errorf("%s/%s: want no drifts, got %v", s.Owner, s.Repo, s.Drifts)
		}
	}
}

func TestStatus_RepoNotInstalled(t *testing.T) {
	fc := forge.NewFakeClient()
	m := newTestManifest()

	populateInstalledRepo(t, fc, "acme-corp", "api-server", "v2.3.0",
		"https://mint.example.com", "us-central1")
	// web-frontend has no variables — not installed.

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Summary.Installed != 1 {
		t.Errorf("installed = %d, want 1", result.Summary.Installed)
	}
	if result.Summary.NotInstalled != 1 {
		t.Errorf("not installed = %d, want 1", result.Summary.NotInstalled)
	}

	for _, s := range result.Repos {
		if s.Owner == "acme-corp" && s.Repo == "web-frontend" {
			if s.Installed {
				t.Error("web-frontend should not be installed")
			}
		}
	}
}

func TestStatus_NotInstalledReportsCodeOwnersAndManifestProtection(t *testing.T) {
	const repoName = "acme/api"
	fc := newFakeClientForBatch(repoName)
	manifest := newConvergeManifest(repoName)
	manifest.GitHub.Repos[0].CodeOwners = []string{"@alice"}

	result, err := Status(context.Background(), manifest, newTestClientFactory(fc), 1, nil)
	require.NoError(t, err)
	require.Len(t, result.Repos, 1)
	repo := result.Repos[0]
	require.Empty(t, repo.Error)
	assert.False(t, repo.Installed)
	assert.Contains(t, repo.Drifts, Drift{
		Field:    codeOwnersComponent,
		Expected: "managed entries in .github/CODEOWNERS",
		Actual:   "no code owners file",
	})
	require.NotNil(t, repo.ManifestProtection)
	assert.False(t, repo.ManifestProtection.Satisfied)
	assert.Contains(t, repo.ManifestProtection.Summary, "no active ruleset on main")
}

func TestStatus_MintURLDrift(t *testing.T) {
	fc := forge.NewFakeClient()
	m := newTestManifest()

	populateInstalledRepo(t, fc, "acme-corp", "api-server", "v2.3.0",
		"https://mint.example.com", "us-central1")
	populateInstalledRepo(t, fc, "acme-corp", "web-frontend", "v2.3.0",
		"https://old-mint.example.com", "us-central1")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Summary.Drifted != 1 {
		t.Errorf("drifted = %d, want 1", result.Summary.Drifted)
	}

	for _, s := range result.Repos {
		if s.Repo == "web-frontend" {
			if len(s.Drifts) != 1 {
				t.Fatalf("web-frontend: want 1 drift, got %d", len(s.Drifts))
			}
			if s.Drifts[0].Field != "FULLSEND_MINT_URL" {
				t.Errorf("drift field = %q, want FULLSEND_MINT_URL", s.Drifts[0].Field)
			}
			if s.Drifts[0].Expected != "https://mint.example.com" {
				t.Errorf("drift expected = %q", s.Drifts[0].Expected)
			}
			if s.Drifts[0].Actual != "https://old-mint.example.com" {
				t.Errorf("drift actual = %q", s.Drifts[0].Actual)
			}
		}
	}
}

// TestStatus_AppSetDrift verifies that when the manifest explicitly declares
// app_set, status flags a repo whose FULLSEND_APP_SET variable has drifted from
// the declared value. When app_set is not declared, status asserts presence only
// and never flags a value difference (preserve semantics).
func TestStatus_AppSetDrift(t *testing.T) {
	fc := forge.NewFakeClient()
	m := newTestManifest()
	m.GitHub.AppSet = "custom-set"

	populateInstalledRepo(t, fc, "acme-corp", "api-server", "v2.3.0",
		"https://mint.example.com", "us-central1")
	populateInstalledRepo(t, fc, "acme-corp", "web-frontend", "v2.3.0",
		"https://mint.example.com", "us-central1")
	// api-server matches the declared app_set; web-frontend has a stale value.
	fc.VariableValues["acme-corp/api-server/FULLSEND_APP_SET"] = "custom-set"
	fc.VariableValues["acme-corp/web-frontend/FULLSEND_APP_SET"] = "stale-set"

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Summary.Drifted != 1 {
		t.Errorf("drifted = %d, want 1", result.Summary.Drifted)
	}
	for _, s := range result.Repos {
		if s.Repo == "web-frontend" {
			if len(s.Drifts) != 1 {
				t.Fatalf("web-frontend: want 1 drift, got %d", len(s.Drifts))
			}
			if s.Drifts[0].Field != "FULLSEND_APP_SET" {
				t.Errorf("drift field = %q, want FULLSEND_APP_SET", s.Drifts[0].Field)
			}
			if s.Drifts[0].Expected != "custom-set" {
				t.Errorf("drift expected = %q, want custom-set", s.Drifts[0].Expected)
			}
		}
	}
}

// TestStatus_AppSetNotDeclared_NoValueDrift verifies that a custom
// FULLSEND_APP_SET is not reported as drift when the manifest does not declare
// app_set.
func TestStatus_AppSetNotDeclared_NoValueDrift(t *testing.T) {
	fc := forge.NewFakeClient()
	m := newTestManifest()

	populateInstalledRepo(t, fc, "acme-corp", "api-server", "v2.3.0",
		"https://mint.example.com", "us-central1")
	populateInstalledRepo(t, fc, "acme-corp", "web-frontend", "v2.3.0",
		"https://mint.example.com", "us-central1")
	fc.VariableValues["acme-corp/web-frontend/FULLSEND_APP_SET"] = "some-custom-set"

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Summary.Drifted != 0 {
		t.Errorf("drifted = %d, want 0 (app_set not declared → presence-only)", result.Summary.Drifted)
	}
}

func TestStatus_RefDrift(t *testing.T) {
	fc := forge.NewFakeClient()
	m := newTestManifest()

	populateInstalledRepo(t, fc, "acme-corp", "api-server", "v2.3.0",
		"https://mint.example.com", "us-central1")
	populateInstalledRepo(t, fc, "acme-corp", "web-frontend", "v2.1.0",
		"https://mint.example.com", "us-central1")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Summary.Drifted != 1 {
		t.Errorf("drifted = %d, want 1", result.Summary.Drifted)
	}

	for _, s := range result.Repos {
		if s.Repo == "web-frontend" {
			if len(s.Drifts) != 1 {
				t.Fatalf("web-frontend: want 1 drift, got %d", len(s.Drifts))
			}
			if s.Drifts[0].Field != "fullsend_ref" {
				t.Errorf("drift field = %q, want fullsend_ref", s.Drifts[0].Field)
			}
		}
	}
}

func TestStatus_RegionDrift_NoLongerReported(t *testing.T) {
	// With no inference.region declared by the effective configuration, an
	// existing FULLSEND_GCP_REGION is preserved, so status must not report
	// region drift (a declared region is enforced; see
	// TestConverge_DeclaredRegionDriftAgreesAcrossStatusDryRunAndInstall).
	fc := forge.NewFakeClient()
	m := newTestManifest()

	populateInstalledRepo(t, fc, "acme-corp", "api-server", "v2.3.0",
		"https://mint.example.com", "us-west1")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, s := range result.Repos {
		if s.Repo == "api-server" {
			for _, d := range s.Drifts {
				if d.Field == "FULLSEND_GCP_REGION" {
					t.Errorf("status should not report FULLSEND_GCP_REGION drift: %+v", d)
				}
			}
			return
		}
	}
	t.Error("api-server not found in results")
}

func TestStatus_MultipleDrifts(t *testing.T) {
	fc := forge.NewFakeClient()
	m := newTestManifest()

	populateInstalledRepo(t, fc, "acme-corp", "api-server", "v2.1.0",
		"https://old.example.com", "us-west1")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, s := range result.Repos {
		if s.Repo == "api-server" {
			if len(s.Drifts) != 2 {
				t.Fatalf("want 2 drifts, got %d: %v", len(s.Drifts), s.Drifts)
			}
			fields := map[string]bool{}
			for _, d := range s.Drifts {
				fields[d.Field] = true
			}
			for _, f := range []string{"FULLSEND_MINT_URL", "fullsend_ref"} {
				if !fields[f] {
					t.Errorf("missing drift for %s", f)
				}
			}
		}
	}
}

func TestStatus_WorkflowMissing_NotInstalled(t *testing.T) {
	fc := forge.NewFakeClient()
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v2.3.0",
			Repos:       []RepoEntry{{Name: "acme-corp/api-server"}},
		},
	}

	// No known variables → not installed, no components present.
	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Repos[0].Installed {
		t.Error("repo should not be installed without known variables")
	}
}

func TestStatus_WorkflowYAMLExtension(t *testing.T) {
	fc := forge.NewFakeClient()
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v2.3.0",
			Repos:       []RepoEntry{{Name: "acme-corp/api-server"}},
		},
	}

	fc.VariableValues["acme-corp/api-server/FULLSEND_MINT_URL"] = "https://mint.example.com"
	fc.VariableValues["acme-corp/api-server/FULLSEND_GCP_REGION"] = "us-central1"
	// Use .yaml extension instead of .yml
	fc.FileContents["acme-corp/api-server/.github/workflows/fullsend.yaml"] = []byte(shimWorkflow)

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !result.Repos[0].Installed {
		t.Error("repo should be installed")
	}
	if result.Repos[0].CurrentRef != "v2.3.0" {
		t.Errorf("ref = %q, want v2.3.0", result.Repos[0].CurrentRef)
	}
}

func TestStatus_RepoFilter(t *testing.T) {
	fc := forge.NewFakeClient()
	m := newTestManifest()

	populateInstalledRepo(t, fc, "acme-corp", "api-server", "v2.3.0",
		"https://mint.example.com", "us-central1")
	populateInstalledRepo(t, fc, "acme-corp", "web-frontend", "v2.3.0",
		"https://mint.example.com", "us-central1")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, []string{"acme-corp/api-server"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Summary.Total != 1 {
		t.Errorf("total = %d, want 1", result.Summary.Total)
	}
	if result.Repos[0].Repo != "api-server" {
		t.Errorf("repo = %q, want api-server", result.Repos[0].Repo)
	}
}

func TestStatus_RepoFilterCaseInsensitive(t *testing.T) {
	fc := forge.NewFakeClient()
	m := newTestManifest()

	populateInstalledRepo(t, fc, "acme-corp", "api-server", "v2.3.0",
		"https://mint.example.com", "us-central1")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, []string{"ACME-CORP/API-SERVER"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Summary.Total != 1 {
		t.Errorf("total = %d, want 1", result.Summary.Total)
	}
}

func TestStatus_APIError(t *testing.T) {
	fc := forge.NewFakeClient()
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			Repos:   []RepoEntry{{Name: "acme-corp/api-server"}},
		},
	}

	fc.Errors["GetRepoVariableInfo"] = fmt.Errorf("API rate limit exceeded")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Summary.Errored != 1 {
		t.Errorf("errored = %d, want 1", result.Summary.Errored)
	}
	if result.Summary.NotInstalled != 1 {
		t.Errorf("not installed = %d, want 1 (API error before guard check)", result.Summary.NotInstalled)
	}
	if result.Repos[0].Error == "" {
		t.Error("expected error message")
	}
}

func TestStatus_GlobExpansion(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.OrgRepos = map[string][]forge.Repository{
		"acme-corp": {
			{Name: "api-server", FullName: "acme-corp/api-server"},
			{Name: "web-app", FullName: "acme-corp/web-app"},
		},
	}

	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v2.3.0",
			Repos:       []RepoEntry{{Name: "acme-corp/*"}},
		},
	}

	populateInstalledRepo(t, fc, "acme-corp", "api-server", "v2.3.0",
		"https://mint.example.com", "us-central1")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Summary.Total != 2 {
		t.Errorf("total = %d, want 2", result.Summary.Total)
	}
	if result.Summary.Installed != 1 {
		t.Errorf("installed = %d, want 1", result.Summary.Installed)
	}
	if result.Summary.NotInstalled != 1 {
		t.Errorf("not installed = %d, want 1", result.Summary.NotInstalled)
	}
}

func TestStatus_PerRepoOverride(t *testing.T) {
	fc := forge.NewFakeClient()
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v2.3.0",
			Repos: []RepoEntry{
				{Name: "acme-corp/api-server"},
				{Name: "acme-corp/legacy"},
			},
		},
	}

	populateInstalledRepo(t, fc, "acme-corp", "api-server", "v2.3.0",
		"https://mint.example.com", "us-central1")
	populateInstalledRepo(t, fc, "acme-corp", "legacy", "v2.3.0",
		"https://mint.example.com", "us-central1")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Summary.Drifted != 0 {
		t.Errorf("drifted = %d, want 0 (both repos match forge-level ref)", result.Summary.Drifted)
	}
}

func TestStatus_DefaultConcurrency(t *testing.T) {
	fc := forge.NewFakeClient()
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			Repos:   []RepoEntry{{Name: "org/repo"}},
		},
	}

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 0, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Summary.Total != 1 {
		t.Errorf("total = %d, want 1", result.Summary.Total)
	}
}

func TestStatus_EmptyManifest(t *testing.T) {
	fc := forge.NewFakeClient()
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
		},
	}

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Summary.Total != 0 {
		t.Errorf("total = %d, want 0", result.Summary.Total)
	}
}

func TestStatus_InstalledButWorkflowGetError(t *testing.T) {
	fc := forge.NewFakeClient()
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v2.3.0",
			Repos:       []RepoEntry{{Name: "org/repo"}},
		},
	}

	fc.VariableValues["org/repo/FULLSEND_MINT_URL"] = "https://mint.example.com"
	fc.VariableValues["org/repo/FULLSEND_GCP_REGION"] = "us-central1"
	fc.Errors["GetFileContent"] = fmt.Errorf("server error")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Summary.Errored != 1 {
		t.Errorf("errored = %d, want 1", result.Summary.Errored)
	}
	if result.Summary.Installed != 0 {
		t.Errorf("installed = %d, want 0 (probe failed, installed status unknown)", result.Summary.Installed)
	}
	if result.Repos[0].Error == "" {
		t.Error("expected error on repo")
	}
}

func TestStatus_NoWorkflowFiles(t *testing.T) {
	fc := forge.NewFakeClient()
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v2.3.0",
			Repos:       []RepoEntry{{Name: "org/repo"}},
		},
	}

	fc.VariableValues["org/repo/FULLSEND_MINT_URL"] = "https://mint.example.com"
	fc.VariableValues["org/repo/FULLSEND_GCP_REGION"] = "us-central1"

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	s := result.Repos[0]
	if !s.Installed {
		t.Error("should be installed (variables are present)")
	}
	if s.CurrentRef != "" {
		t.Errorf("ref = %q, want empty (no workflow)", s.CurrentRef)
	}
	// Missing workflow → component drift, not fullsend_ref drift.
	found := false
	for _, d := range s.Drifts {
		if d.Field == "workflow" && d.Expected == "present" && d.Actual == "missing" {
			found = true
		}
		if d.Field == "fullsend_ref" {
			t.Error("fullsend_ref drift should not be reported when workflow is absent")
		}
	}
	if !found {
		t.Error("expected workflow drift when workflow file is missing")
	}
}

func TestExtractWorkflowRef(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "standard shim",
			content: `    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@v2.3.0`,
			want:    "v2.3.0",
		},
		{
			name:    "sha ref",
			content: `    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@abc123def456`,
			want:    "abc123def456",
		},
		{
			name:    "no match",
			content: `    uses: some-other/repo/.github/workflows/ci.yml@v1.0.0`,
			want:    "",
		},
		{
			name:    "empty content",
			content: "",
			want:    "",
		},
		{
			name: "multiple uses lines",
			content: `    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@v2.1.0
    uses: fullsend-ai/fullsend/.github/workflows/other.yml@v2.2.0`,
			want: "v2.1.0",
		},
		{
			name:    "branch ref",
			content: `    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@main`,
			want:    "main",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractWorkflowRef([]byte(tt.content), defaultForgeConfig)
			if got != tt.want {
				t.Errorf("extractWorkflowRef() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFilterRepos(t *testing.T) {
	repos := []ResolvedRepo{
		{Owner: "acme-corp", Repo: "api-server", Forge: ForgeGitHub, Entry: RepoEntry{Name: "acme-corp/api-server"}},
		{Owner: "acme-corp", Repo: "web-app", Forge: ForgeGitHub, Entry: RepoEntry{Name: "acme-corp/web-app"}},
		{Owner: "other-org", Repo: "tool", Forge: ForgeGitHub, Entry: RepoEntry{Name: "other-org/tool"}},
	}

	t.Run("single filter", func(t *testing.T) {
		result, unmatched, err := filterRepos(repos, []string{"acme-corp/api-server"})
		if err != nil {
			t.Fatal(err)
		}
		if len(result) != 1 {
			t.Fatalf("got %d results, want 1", len(result))
		}
		if result[0].Repo != "api-server" {
			t.Errorf("repo = %q, want api-server", result[0].Repo)
		}
		if len(unmatched) != 0 {
			t.Errorf("unmatched = %v, want empty", unmatched)
		}
	})

	t.Run("multiple filters", func(t *testing.T) {
		result, unmatched, err := filterRepos(repos, []string{"acme-corp/api-server", "other-org/tool"})
		if err != nil {
			t.Fatal(err)
		}
		if len(result) != 2 {
			t.Fatalf("got %d results, want 2", len(result))
		}
		if len(unmatched) != 0 {
			t.Errorf("unmatched = %v, want empty", unmatched)
		}
	})

	t.Run("all unmatched returns error", func(t *testing.T) {
		result, unmatched, err := filterRepos(repos, []string{"nonexistent/repo"})
		if err == nil {
			t.Fatal("expected error when all filters are unmatched")
		}
		if result != nil {
			t.Errorf("got %d results, want nil", len(result))
		}
		if len(unmatched) != 1 || unmatched[0] != "nonexistent/repo" {
			t.Errorf("unmatched = %v, want [nonexistent/repo]", unmatched)
		}
	})

	t.Run("case insensitive", func(t *testing.T) {
		result, _, err := filterRepos(repos, []string{"ACME-CORP/API-SERVER"})
		if err != nil {
			t.Fatal(err)
		}
		if len(result) != 1 {
			t.Fatalf("got %d results, want 1", len(result))
		}
	})

	t.Run("glob wildcard", func(t *testing.T) {
		result, _, err := filterRepos(repos, []string{"acme-corp/*"})
		if err != nil {
			t.Fatal(err)
		}
		if len(result) != 2 {
			t.Fatalf("got %d results, want 2", len(result))
		}
	})

	t.Run("glob question mark", func(t *testing.T) {
		result, _, err := filterRepos(repos, []string{"other-org/too?"})
		if err != nil {
			t.Fatal(err)
		}
		if len(result) != 1 {
			t.Fatalf("got %d results, want 1", len(result))
		}
		if result[0].Repo != "tool" {
			t.Errorf("repo = %q, want tool", result[0].Repo)
		}
	})

	t.Run("all unmatched glob returns error", func(t *testing.T) {
		_, unmatched, err := filterRepos(repos, []string{"missing-org/*"})
		if err == nil {
			t.Fatal("expected error when all filters are unmatched")
		}
		if len(unmatched) != 1 || unmatched[0] != "missing-org/*" {
			t.Errorf("unmatched = %v, want [missing-org/*]", unmatched)
		}
	})

	t.Run("glob case insensitive", func(t *testing.T) {
		result, _, err := filterRepos(repos, []string{"ACME-CORP/*"})
		if err != nil {
			t.Fatal(err)
		}
		if len(result) != 2 {
			t.Fatalf("got %d results, want 2", len(result))
		}
	})

	t.Run("bad pattern", func(t *testing.T) {
		_, _, err := filterRepos(repos, []string{"acme-corp/[invalid"})
		if err == nil {
			t.Error("expected error for malformed glob pattern")
		}
	})

	t.Run("mixed matched and unmatched", func(t *testing.T) {
		result, unmatched, err := filterRepos(repos, []string{"acme-corp/api-server", "org/nonexistent"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(result) != 1 {
			t.Fatalf("got %d results, want 1", len(result))
		}
		if result[0].Repo != "api-server" {
			t.Errorf("repo = %q, want api-server", result[0].Repo)
		}
		if len(unmatched) != 1 || unmatched[0] != "org/nonexistent" {
			t.Errorf("unmatched = %v, want [org/nonexistent]", unmatched)
		}
	})

	t.Run("overlapping filters no spurious unmatched", func(t *testing.T) {
		result, unmatched, err := filterRepos(repos, []string{"acme-corp/*", "acme-corp/api-server"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(result) != 2 {
			t.Fatalf("got %d results, want 2", len(result))
		}
		if len(unmatched) != 0 {
			t.Errorf("unmatched = %v, want empty (glob should cover exact match)", unmatched)
		}
	})

	t.Run("multiple unmatched returns error", func(t *testing.T) {
		_, unmatched, err := filterRepos(repos, []string{"bad/one", "bad/two"})
		if err == nil {
			t.Fatal("expected error when all filters are unmatched")
		}
		if len(unmatched) != 2 {
			t.Errorf("unmatched count = %d, want 2", len(unmatched))
		}
	})
}

func TestStatus_NoKnownVariables(t *testing.T) {
	fc := forge.NewFakeClient()
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			Repos:   []RepoEntry{{Name: "org/repo"}},
		},
	}

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Repos[0].Installed {
		t.Error("repo should not be installed when no known variables are present")
	}
}

func TestStatus_MultiOrg(t *testing.T) {
	fc := forge.NewFakeClient()
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v2.3.0",
			Repos: []RepoEntry{
				{Name: "org-a/repo1"},
				{Name: "org-b/repo2"},
			},
		},
	}

	populateInstalledRepo(t, fc, "org-a", "repo1", "v2.3.0", "https://mint.example.com", "us-central1")
	populateInstalledRepo(t, fc, "org-b", "repo2", "v2.3.0", "https://mint.example.com", "us-central1")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Summary.Total != 2 {
		t.Errorf("total = %d, want 2", result.Summary.Total)
	}
	if result.Summary.Installed != 2 {
		t.Errorf("installed = %d, want 2", result.Summary.Installed)
	}
}

func TestStatus_GlobExpandError(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.Errors["ListOrgRepos"] = fmt.Errorf("org not found")

	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			Repos:   []RepoEntry{{Name: "bad-org/*"}},
		},
	}

	_, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err == nil {
		t.Fatal("expected error from glob expansion")
	}
}

func TestStatus_DefaultMintURL_NoDrift(t *testing.T) {
	fc := forge.NewFakeClient()
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			FullsendRef: "v2.3.0",
			Repos:       []RepoEntry{{Name: "org/repo"}},
		},
	}

	populateInstalledRepo(t, fc, "org", "repo", "v2.3.0", DefaultPublicMintURL, "us-central1")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(result.Repos[0].Drifts) != 0 {
		t.Errorf("expected no drift when using default public mint URL, got %v", result.Repos[0].Drifts)
	}
}

func TestStatus_EmptyExpectedRef_NoDrift(t *testing.T) {
	fc := forge.NewFakeClient()
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			Repos:   []RepoEntry{{Name: "org/repo"}},
		},
	}

	populateInstalledRepo(t, fc, "org", "repo", "v2.3.0", "https://mint.example.com", "us-central1")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, d := range result.Repos[0].Drifts {
		if d.Field == "fullsend_ref" {
			t.Error("should not report ref drift when expected ref is empty")
		}
	}
}

func TestStatus_SHADriftDetection(t *testing.T) {
	t.Run("no drift when resolved SHA matches installed", func(t *testing.T) {
		fc := forge.NewFakeClient()
		sha := "deadbeef1234567890abcdef1234567890abcdef"
		fc.Refs["fullsend-ai/fullsend/tags/v0.35.0"] = sha

		m := &Manifest{
			Version:  1,
			Defaults: testInferenceDefaults(),
			GitHub: &PlatformConfig{
				MintURL:     "https://mint.example.com",
				FullsendRef: "v0.35.0",

				Repos: []RepoEntry{{Name: "org/repo"}},
			},
		}

		populateInstalledRepo(t, fc, "org", "repo", sha, "https://mint.example.com", "us-central1")

		result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, d := range result.Repos[0].Drifts {
			if d.Field == "fullsend_ref" {
				t.Errorf("should not report ref drift when resolved SHA matches installed SHA: %+v", d)
			}
		}
	})

	t.Run("drift when resolved SHA differs from installed", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.Refs["fullsend-ai/fullsend/tags/v0.36.0"] = "newsha000000000000000000000000000000000"

		m := &Manifest{
			Version:  1,
			Defaults: testInferenceDefaults(),
			GitHub: &PlatformConfig{
				MintURL:     "https://mint.example.com",
				FullsendRef: "v0.36.0",

				Repos: []RepoEntry{{Name: "org/repo"}},
			},
		}

		populateInstalledRepo(t, fc, "org", "repo", "oldsha000000000000000000000000000000000",
			"https://mint.example.com", "us-central1")

		result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result.Summary.Drifted != 1 {
			t.Fatalf("drifted = %d, want 1", result.Summary.Drifted)
		}
	})

	t.Run("floating ref drift detected via SHA", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.Refs["fullsend-ai/fullsend/heads/main"] = "latestsha00000000000000000000000000000"

		m := &Manifest{
			Version:  1,
			Defaults: testInferenceDefaults(),
			GitHub: &PlatformConfig{
				MintURL:     "https://mint.example.com",
				FullsendRef: "main",

				Repos: []RepoEntry{{Name: "org/repo"}},
			},
		}

		populateInstalledRepo(t, fc, "org", "repo", "stalesha000000000000000000000000000000",
			"https://mint.example.com", "us-central1")

		result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result.Summary.Drifted != 1 {
			t.Fatalf("drifted = %d, want 1 (floating ref moved)", result.Summary.Drifted)
		}
	})
}

func TestStatus_SymbolicRefMatch_NoDrift(t *testing.T) {
	// When both the manifest and the installed workflow use the same
	// symbolic ref (e.g. "v0"), status should NOT report drift even
	// when the resolver would convert that ref to a different SHA.
	fc := forge.NewFakeClient()
	sha := "abc123def456789000000000000000000000000"
	fc.Refs["fullsend-ai/fullsend/tags/v0"] = sha

	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v0",
			Repos:       []RepoEntry{{Name: "org/repo"}},
		},
	}

	populateInstalledRepo(t, fc, "org", "repo", "v0", "https://mint.example.com", "us-central1")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, d := range result.Repos[0].Drifts {
		if d.Field == "fullsend_ref" {
			t.Errorf("should not report ref drift when symbolic refs match: %+v", d)
		}
	}
}

func TestStatus_DifferentSymbolicRefs_Drift(t *testing.T) {
	// When the manifest and installed workflow use different symbolic
	// refs (e.g. "v1" vs "v0"), drift should be reported even when a
	// resolver is present.
	fc := forge.NewFakeClient()
	fc.Refs["fullsend-ai/fullsend/tags/v1"] = "newsha000000000000000000000000000000000"

	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v1",
			Repos:       []RepoEntry{{Name: "org/repo"}},
		},
	}

	populateInstalledRepo(t, fc, "org", "repo", "v0", "https://mint.example.com", "us-central1")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Summary.Drifted != 1 {
		t.Fatalf("drifted = %d, want 1", result.Summary.Drifted)
	}
	found := false
	for _, d := range result.Repos[0].Drifts {
		if d.Field == "fullsend_ref" {
			found = true
		}
	}
	if !found {
		t.Error("expected fullsend_ref drift when symbolic refs differ")
	}
}

func TestStatus_Concurrency(t *testing.T) {
	fc := forge.NewFakeClient()
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v2.3.0",
		},
	}

	for i := 0; i < 20; i++ {
		repo := fmt.Sprintf("repo-%d", i)
		m.GitHub.Repos = append(m.GitHub.Repos, RepoEntry{Name: "org/" + repo})
		populateInstalledRepo(t, fc, "org", repo, "v2.3.0", "https://mint.example.com", "us-central1")
	}

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 2, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Summary.Total != 20 {
		t.Errorf("total = %d, want 20", result.Summary.Total)
	}
	if result.Summary.Installed != 20 {
		t.Errorf("installed = %d, want 20", result.Summary.Installed)
	}
}

func TestStatus_RepoFilterAllUnmatched(t *testing.T) {
	fc := forge.NewFakeClient()
	m := newTestManifest()

	populateInstalledRepo(t, fc, "acme-corp", "api-server", "v2.3.0",
		"https://mint.example.com", "us-central1")

	_, err := Status(context.Background(), m, newTestClientFactory(fc), 4, []string{"org/nonexistent"})
	if err == nil {
		t.Fatal("expected error when --repo filter matches nothing")
	}
}

func TestStatus_RepoFilterPartialUnmatchedFails(t *testing.T) {
	fc := forge.NewFakeClient()
	m := newTestManifest()

	populateInstalledRepo(t, fc, "acme-corp", "api-server", "v2.3.0",
		"https://mint.example.com", "us-central1")

	// One valid selector does not rescue an unmatched one: status selects
	// exactly like install.
	_, err := Status(context.Background(), m, newTestClientFactory(fc), 4,
		[]string{"acme-corp/api-server", "org/nonexistent"})
	if err == nil {
		t.Fatal("expected error when one selector matches no declared repository")
	}
	if !strings.Contains(err.Error(), "org/nonexistent") || strings.Contains(err.Error(), "acme-corp/api-server") {
		t.Errorf("error should name only the unmatched selector: %v", err)
	}
}

func TestRequireDeclaredSelections(t *testing.T) {
	m := &Manifest{
		Version: 1,
		GitHub:  &PlatformConfig{Repos: []RepoEntry{{Name: "acme/*"}}},
	}
	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{
		{Name: "api", FullName: "acme/api", DefaultBranch: "main"},
	}
	clients := newTestClientFactory(fc)
	ctx := context.Background()

	if err := RequireDeclaredSelections(ctx, m, clients, nil); err != nil {
		t.Fatalf("empty selection: %v", err)
	}
	if err := RequireDeclaredSelections(ctx, m, clients, []string{"acme/api", "acme/*"}); err != nil {
		t.Fatalf("declared selectors: %v", err)
	}
	// A concrete fork/archived repository a glob covers needs no listing.
	if err := RequireDeclaredSelections(ctx, m, clients, []string{"acme/forked"}); err != nil {
		t.Fatalf("glob-covered concrete name: %v", err)
	}
	// An unrelated glob is not declared because another glob exists, even
	// next to a valid selector.
	err := RequireDeclaredSelections(ctx, m, clients, []string{"acme/api", "other/*"})
	if err == nil || !strings.Contains(err.Error(), "other/*") {
		t.Fatalf("want error naming other/*, got %v", err)
	}
	if err := RequireDeclaredSelections(ctx, m, clients, []string{"acme/api", "*/nope"}); err == nil {
		t.Fatal("want error for a glob selector that matches no resolved repository")
	}
}

func TestStatus_DetectsContentDrift_Workflow(t *testing.T) {
	fc := forge.NewFakeClient()
	serveGitHubScaffold(fc, shimOwner+"/"+shimRepo, "v2.3.0")
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v2.3.0",
			Repos:       []RepoEntry{{Name: "org/repo"}},
		},
	}

	// Populate with correct variables and secrets, but write a stale
	// workflow whose template content differs from what BuildScaffoldFiles
	// would produce. The ref matches the manifest — only the template
	// body is outdated.
	fc.VariableValues["org/repo/FULLSEND_MINT_URL"] = "https://mint.example.com"
	fc.VariableValues["org/repo/FULLSEND_GCP_REGION"] = "us-central1"
	if fc.Secrets == nil {
		fc.Secrets = make(map[string]bool)
	}
	fc.Secrets["org/repo/FULLSEND_GCP_PROJECT_ID"] = true
	fc.Secrets["org/repo/FULLSEND_GCP_WIF_PROVIDER"] = true

	staleWorkflow := fmt.Sprintf(`name: fullsend
on:
  workflow_dispatch:
jobs:
  dispatch:
    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@%s
`, "v2.3.0")
	fc.FileContents["org/repo/.github/workflows/fullsend.yml"] = []byte(staleWorkflow)

	// Also add a correct thin caller so only the workflow drifts.
	files, err := BuildScaffoldFiles(InstallConfig{
		Owner:       "org",
		Repo:        "repo",
		Forge:       ForgeGitHub,
		Roles:       config.PerRepoDefaultRoles(),
		MintURL:     "https://mint.example.com",
		UpstreamRef: "v2.3.0",
		UpstreamTag: "v2.3.0",
	})
	if err != nil {
		t.Fatalf("BuildScaffoldFiles: %v", err)
	}
	for _, f := range files {
		if f.Path == ".fullsend/config.yaml" {
			fc.FileContents["org/repo/"+f.Path] = f.Content
			continue
		}
		// Only install non-workflow scaffold files (thin callers).
		if f.Path != ".github/workflows/fullsend.yaml" {
			fc.FileContents["org/repo/"+f.Path] = f.Content
		}
	}

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !result.Repos[0].Installed {
		t.Fatal("repo should be installed")
	}

	found := false
	for _, d := range result.Repos[0].Drifts {
		if d.Field == ".github/workflows/fullsend.yml" &&
			d.Expected == "current template" &&
			d.Actual == "installed content differs" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected content drift for workflow, got drifts: %v", result.Repos[0].Drifts)
	}
}

func TestStatus_DetectsContentDrift_ThinCaller(t *testing.T) {
	fc := forge.NewFakeClient()
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v2.3.0",
			Repos:       []RepoEntry{{Name: "org/repo"}},
		},
	}

	// Install correct scaffold content first, then overwrite one
	// thin caller with stale content.
	populateInstalledRepo(t, fc, "org", "repo", "v2.3.0",
		"https://mint.example.com", "us-central1")

	// Overwrite thin caller with outdated content.
	fc.FileContents["org/repo/.github/workflows/prioritize.yml"] = []byte("name: outdated-thin-caller\n")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	found := false
	for _, d := range result.Repos[0].Drifts {
		if d.Field == ".github/workflows/prioritize.yml" &&
			d.Expected == "current template" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected content drift for thin caller, got drifts: %v", result.Repos[0].Drifts)
	}
}

func TestStatus_DetectsOrphanFile(t *testing.T) {
	fc := forge.NewFakeClient()
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v2.3.0",
			Repos:       []RepoEntry{{Name: "org/repo"}},
		},
	}

	populateInstalledRepo(t, fc, "org", "repo", "v2.3.0",
		"https://mint.example.com", "us-central1")

	// Add an extra workflow file that is no longer in the expected
	// template set — this simulates a file left behind from an older
	// scaffold version.
	fc.FileContents["org/repo/.github/workflows/fullsend.yml"] = []byte("name: old-workflow\n")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	found := false
	for _, d := range result.Repos[0].Drifts {
		if d.Field == ".github/workflows/fullsend.yml" &&
			d.Actual == "orphan file (no longer in template)" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected orphan file drift for .github/workflows/fullsend.yml, got drifts: %v",
			result.Repos[0].Drifts)
	}
}

func TestStatus_DetectsOrphanVariable(t *testing.T) {
	fc := forge.NewFakeClient()
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v2.3.0",
			Repos:       []RepoEntry{{Name: "org/repo"}},
		},
	}

	populateInstalledRepo(t, fc, "org", "repo", "v2.3.0",
		"https://mint.example.com", "us-central1")

	// Add an extra FULLSEND_-prefixed variable that is not in the
	// managed set — simulating a variable from an older feature.
	fc.VariableValues["org/repo/FULLSEND_OLD_FEATURE"] = "stale"

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	found := false
	for _, d := range result.Repos[0].Drifts {
		if d.Field == "FULLSEND_OLD_FEATURE" &&
			d.Actual == "orphan variable (not in managed set)" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected orphan variable drift for FULLSEND_OLD_FEATURE, got drifts: %v",
			result.Repos[0].Drifts)
	}
}

func TestStatus_OrphanCheckError_ReportsStatusError(t *testing.T) {
	fc := forge.NewFakeClient()
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v2.3.0",
			Repos:       []RepoEntry{{Name: "org/repo"}},
		},
	}

	populateInstalledRepo(t, fc, "org", "repo", "v2.3.0",
		"https://mint.example.com", "us-central1")

	fc.Errors["ListRepoVariables"] = fmt.Errorf("API rate limit")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Repos[0].Error == "" {
		t.Fatal("expected status error from orphan variable check")
	}
}

func TestStatus_NoContentDrift_WhenContentMatches(t *testing.T) {
	fc := forge.NewFakeClient()
	m := newTestManifest()

	// populateInstalledRepo uses BuildScaffoldFiles, so content
	// should match exactly — no content drift expected.
	populateInstalledRepo(t, fc, "acme-corp", "api-server", "v2.3.0",
		"https://mint.example.com", "us-central1")
	populateInstalledRepo(t, fc, "acme-corp", "web-frontend", "v2.3.0",
		"https://mint.example.com", "us-central1")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Summary.Drifted != 0 {
		t.Errorf("drifted = %d, want 0", result.Summary.Drifted)
	}

	for _, s := range result.Repos {
		for _, d := range s.Drifts {
			if d.Expected == "current template" {
				t.Errorf("%s/%s: unexpected content drift: %+v", s.Owner, s.Repo, d)
			}
		}
	}
}

func TestStatus_ContentDrift_BranchRef(t *testing.T) {
	// For branch-ref targets like fullsend_ref: main, template changes
	// are the primary signal (the ref string never changes). Verify
	// that content drift is detected even when the ref matches.
	fc := forge.NewFakeClient()
	serveGitHubScaffold(fc, shimOwner+"/"+shimRepo, "main")
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "main",
			Repos:       []RepoEntry{{Name: "org/repo"}},
		},
	}

	fc.VariableValues["org/repo/FULLSEND_MINT_URL"] = "https://mint.example.com"
	fc.VariableValues["org/repo/FULLSEND_GCP_REGION"] = "us-central1"
	if fc.Secrets == nil {
		fc.Secrets = make(map[string]bool)
	}
	fc.Secrets["org/repo/FULLSEND_GCP_PROJECT_ID"] = true
	fc.Secrets["org/repo/FULLSEND_GCP_WIF_PROVIDER"] = true

	// Write a workflow with the correct ref but outdated template body.
	staleWorkflow := `name: fullsend
on:
  workflow_dispatch:
jobs:
  dispatch:
    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@main
`
	fc.FileContents["org/repo/.github/workflows/fullsend.yml"] = []byte(staleWorkflow)

	// Add correct thin callers from templates.
	files, err := BuildScaffoldFiles(InstallConfig{
		Owner:       "org",
		Repo:        "repo",
		Forge:       ForgeGitHub,
		Roles:       config.PerRepoDefaultRoles(),
		MintURL:     "https://mint.example.com",
		UpstreamRef: "main",
		UpstreamTag: "main",
	})
	if err != nil {
		t.Fatalf("BuildScaffoldFiles: %v", err)
	}
	for _, f := range files {
		if f.Path == ".github/workflows/fullsend.yaml" || f.Path == ".fullsend/config.yaml" {
			continue
		}
		fc.FileContents["org/repo/"+f.Path] = f.Content
	}

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	found := false
	for _, d := range result.Repos[0].Drifts {
		if d.Expected == "current template" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected content drift for branch-ref target, got drifts: %v", result.Repos[0].Drifts)
	}
}

func TestStatus_ContentDrift_RefDifference_NoFalsePositive(t *testing.T) {
	// When the ref differs between manifest and installed, ref drift
	// is reported separately. Content drift should NOT be reported if
	// the template structure is the same (only the ref differs).
	fc := forge.NewFakeClient()
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v2.4.0",
			Repos:       []RepoEntry{{Name: "org/repo"}},
		},
	}

	// Install with v2.3.0 — same template, different ref.
	populateInstalledRepo(t, fc, "org", "repo", "v2.3.0",
		"https://mint.example.com", "us-central1")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Ref drift should be reported.
	hasRefDrift := false
	for _, d := range result.Repos[0].Drifts {
		if d.Field == "fullsend_ref" {
			hasRefDrift = true
		}
	}
	if !hasRefDrift {
		t.Error("expected fullsend_ref drift when refs differ")
	}

	// Content drift should NOT be reported because the template
	// structure is the same — only the ref string differs.
	for _, d := range result.Repos[0].Drifts {
		if d.Expected == "current template" {
			t.Errorf("unexpected content drift when only ref differs: %+v", d)
		}
	}
}

func TestStatus_NoContentDrift_IndependentInstalledContent(t *testing.T) {
	// This test constructs installed scaffold content independently
	// (NOT via a second BuildScaffoldFiles call) to verify that the
	// ref normalization and content comparison in
	// checkScaffoldContentDrift work correctly end-to-end.
	//
	// The other no-drift tests use populateInstalledRepo which calls
	// BuildScaffoldFiles for both installed and expected sides, making
	// them tautological for content-drift verification.
	fc := forge.NewFakeClient()
	serveGitHubScaffold(fc, shimOwner+"/"+shimRepo, "v2.3.0")
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v2.3.0",
			Repos:       []RepoEntry{{Name: "org/repo"}},
		},
	}

	fc.VariableValues["org/repo/FULLSEND_MINT_URL"] = "https://mint.example.com"
	fc.VariableValues["org/repo/FULLSEND_GCP_REGION"] = "us-central1"
	if fc.Secrets == nil {
		fc.Secrets = make(map[string]bool)
	}
	fc.Secrets["org/repo/FULLSEND_GCP_PROJECT_ID"] = true
	fc.Secrets["org/repo/FULLSEND_GCP_WIF_PROVIDER"] = true

	// Render expected scaffold files (this is what ExpectedScaffoldContent
	// calls internally).
	expectedFiles, err := BuildScaffoldFiles(InstallConfig{
		Owner:       "org",
		Repo:        "repo",
		Forge:       ForgeGitHub,
		Roles:       config.PerRepoDefaultRoles(),
		MintURL:     "https://mint.example.com",
		UpstreamRef: "v2.3.0",
		UpstreamTag: "v2.3.0",
	})
	if err != nil {
		t.Fatalf("BuildScaffoldFiles: %v", err)
	}

	// Independently construct installed content by taking the rendered
	// bytes and replacing @v2.3.0 in uses: lines with a SHA-annotated
	// format. This simulates a repo installed with a resolved SHA while
	// the manifest still references the tag. The replaceShimRef
	// normalization should make both sides equivalent.
	shaRef := "abc1234567890def1234567890abc1234567890de # v2.3.0"
	usesRefPattern := regexp.MustCompile(`(@)v2\.3\.0([ \t]*(?:#.*)?)?\b`)

	for _, f := range expectedFiles {
		content := usesRefPattern.ReplaceAll(f.Content, []byte("@"+shaRef))
		// Verify we actually changed something for non-config files
		// that contain uses: lines (workflow + thin callers).
		if f.Path != ".fullsend/config.yaml" && bytes.Equal(content, f.Content) {
			// Not all scaffold files contain uses: lines; skip the
			// assertion for those.
			if bytes.Contains(f.Content, []byte("uses:")) {
				t.Errorf("regex did not modify %s — test may be vacuous", f.Path)
			}
		}
		fc.FileContents["org/repo/"+f.Path] = content
	}

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, d := range result.Repos[0].Drifts {
		if d.Expected == "current template" {
			t.Errorf("unexpected content drift with independently constructed content: %+v", d)
		}
	}
}

func TestStatus_GitLab_MissingSchedules_ReportsDrift(t *testing.T) {
	fc := forge.NewFakeClient()
	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitLab: &PlatformConfig{
			URL:         "https://gitlab.example.com",
			FullsendRef: "v2.5.0",
			Repos:       []RepoEntry{{Name: "acme/api"}},
		},
	}

	// Fully installed GitLab repo (workflow, variables, secrets) but
	// no pipeline schedules — simulates a partial install failure.
	fc.FileContents["acme/api/"+fullsendPipelineInclude] = []byte("  ref: v2.5.0\n")
	fc.VariableValues["acme/api/"+forge.VarLastPollAtFast] = "2026-01-01T00:00:00Z"
	fc.VariableValues["acme/api/"+forge.VarLastPollAtFull] = "2026-01-01T00:00:00Z"
	fc.VariableValues["acme/api/"+forge.VarLabelState] = "{}"
	fc.VariableValues["acme/api/"+forge.VarDispatchedKeysFast] = "{}"
	fc.VariableValues["acme/api/"+forge.VarDispatchedKeysFull] = "{}"
	fc.VariableValues["acme/api/"+forge.VarFailedKeysFast] = "{}"
	fc.VariableValues["acme/api/"+forge.VarFailedKeysFull] = "{}"
	fc.Secrets["acme/api/"+forge.SecretGCPProjectID] = true
	fc.Secrets["acme/api/"+forge.SecretGCPWIFProvider] = true
	fc.Secrets["acme/api/"+forge.SecretForgeToken] = true

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}

	if result.Summary.Drifted != 1 {
		t.Errorf("drifted = %d, want 1", result.Summary.Drifted)
	}
	if !result.Repos[0].Installed {
		t.Error("repo should be installed")
	}

	// Verify schedule drift entries.
	slashDrift, eventDrift := false, false
	for _, d := range result.Repos[0].Drifts {
		switch d.Field {
		case "slash-poll":
			slashDrift = true
			if d.Expected != "active" || d.Actual != "missing" {
				t.Errorf("slash-poll drift: Expected=%q Actual=%q, want active/missing",
					d.Expected, d.Actual)
			}
		case "event-poll":
			eventDrift = true
			if d.Expected != "active" || d.Actual != "missing" {
				t.Errorf("event-poll drift: Expected=%q Actual=%q, want active/missing",
					d.Expected, d.Actual)
			}
		}
	}
	if !slashDrift {
		t.Errorf("expected slash-poll drift in status, got drifts: %v", result.Repos[0].Drifts)
	}
	if !eventDrift {
		t.Errorf("expected event-poll drift in status, got drifts: %v", result.Repos[0].Drifts)
	}
}

func TestStatus_ConfigPresetDrift(t *testing.T) {
	presetPath := writePresetFile(t, testPresetYAML)
	fc := forge.NewFakeClient()
	m := newTestManifest()
	m.Defaults.ConfigBase.Source = presetPath

	populateInstalledRepo(t, fc, "acme-corp", "api-server", "v2.3.0",
		"https://mint.example.com", "us-central1")
	populateInstalledRepo(t, fc, "acme-corp", "web-frontend", "v2.3.0",
		"https://mint.example.com", "us-central1")
	fc.FileContents["acme-corp/api-server/.fullsend/config.base.yaml"] = []byte(testPresetYAML)
	fc.FileContents["acme-corp/web-frontend/.fullsend/config.base.yaml"] = []byte("version: \"1\"\nruntime: pi\n")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Summary.Drifted != 1 {
		t.Errorf("drifted = %d, want 1", result.Summary.Drifted)
	}

	for _, s := range result.Repos {
		switch s.Repo {
		case "api-server":
			if len(s.Drifts) != 0 {
				t.Errorf("api-server: want no drifts, got %v", s.Drifts)
			}
		case "web-frontend":
			var found bool
			for _, d := range s.Drifts {
				if d.Field == ".fullsend/config.base.yaml" {
					found = true
					if d.Expected != "declared preset" {
						t.Errorf("expected declared preset, got %q", d.Expected)
					}
				}
			}
			if !found {
				t.Errorf("web-frontend: expected config.base.yaml drift, got %v", s.Drifts)
			}
		}
	}
}

func TestStatus_NoPresetExistingBaseIsDrift(t *testing.T) {
	fc := forge.NewFakeClient()
	m := newTestManifest()

	populateInstalledRepo(t, fc, "acme-corp", "api-server", "v2.3.0",
		"https://mint.example.com", "us-central1")
	populateInstalledRepo(t, fc, "acme-corp", "web-frontend", "v2.3.0",
		"https://mint.example.com", "us-central1")
	fc.FileContents["acme-corp/api-server/.fullsend/config.base.yaml"] = []byte(testPresetYAML)

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Summary.Drifted != 1 {
		t.Fatalf("drifted = %d, want 1 for the undeclared base", result.Summary.Drifted)
	}
	for _, r := range result.Repos {
		if r.Repo != "api-server" {
			continue
		}
		found := false
		for _, d := range r.Drifts {
			if d.Field == ".fullsend/config.base.yaml" && d.Expected == undeclaredBaseExpected {
				found = true
			}
		}
		if !found {
			t.Errorf("api-server drifts = %+v, want undeclared base drift", r.Drifts)
		}
	}
}

// TestStatus_NotInstalledChecksConfigLayers covers #8218: a manifest repo
// with no Fullsend components still has both configuration layers
// checked, so findings that would block install surface beforehand,
// while files install would simply add are not reported as missing.
func TestStatus_NotInstalledChecksConfigLayers(t *testing.T) {
	t.Run("undeclared base", func(t *testing.T) {
		fc := forge.NewFakeClient()
		m := newTestManifest()
		fc.FileContents["acme-corp/api-server/.fullsend/config.base.yaml"] = []byte(testPresetYAML)

		result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, []string{"acme-corp/api-server"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(result.Repos) != 1 {
			t.Fatalf("repos = %d, want 1", len(result.Repos))
		}
		r := result.Repos[0]
		if r.Installed {
			t.Fatal("repo should not be installed")
		}
		if len(r.Drifts) != 1 || r.Drifts[0].Field != ".fullsend/config.base.yaml" {
			t.Errorf("drifts = %+v, want undeclared base drift", r.Drifts)
		}
	})

	t.Run("markerless managed overlay", func(t *testing.T) {
		fc := forge.NewFakeClient()
		m := newTestManifest()
		m.Defaults.Config = mustManagedConfig(t, "kill_switch: true\n")
		fc.FileContents["acme-corp/api-server/.fullsend/config.yaml"] = []byte("kill_switch: false\n")

		result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, []string{"acme-corp/api-server"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		r := result.Repos[0]
		if r.Error != "" {
			t.Fatalf("unexpected error: %s", r.Error)
		}
		if len(r.Drifts) != 1 || r.Drifts[0].Field != ".fullsend/config.yaml" ||
			!strings.Contains(r.Drifts[0].Expected, "adoption required") {
			t.Errorf("drifts = %+v, want adoption-required overlay drift", r.Drifts)
		}
	})

	t.Run("absent files are not drift before install", func(t *testing.T) {
		fc := forge.NewFakeClient()
		m := newTestManifest()
		m.Defaults.Config = mustManagedConfig(t, "kill_switch: true\n")
		m.Defaults.ConfigBase = ConfigBase{Source: writePresetFile(t, testPresetYAML)}

		result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, []string{"acme-corp/api-server"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		r := result.Repos[0]
		if r.Error != "" || len(r.Drifts) != 0 {
			t.Errorf("error=%q drifts=%+v, want none", r.Error, r.Drifts)
		}
	})

	t.Run("base read error", func(t *testing.T) {
		fc := forge.NewFakeClient()
		m := newTestManifest()
		fc.GetFileContentErrors = map[string]error{
			"acme-corp/api-server/.fullsend/config.base.yaml": fmt.Errorf("boom"),
		}
		result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, []string{"acme-corp/api-server"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(result.Repos[0].Error, "reading .fullsend/config.base.yaml") {
			t.Errorf("error = %q", result.Repos[0].Error)
		}
	})
}

func TestStatus_GitLab_ConfigPresetDrift(t *testing.T) {
	presetPath := writePresetFile(t, testPresetYAML)
	fc := newFakeClientForBatch("acme/api")
	m := &Manifest{
		Version:  1,
		Defaults: DefaultsConfig{ConfigBase: ConfigBase{Source: presetPath}, Inference: InferenceSettings{Auth: InferenceAuthVertexWIF}},
		GitLab: &PlatformConfig{
			URL:         "https://gitlab.example.com",
			FullsendRef: "v2.5.0",
			Repos:       []RepoEntry{{Name: "acme/api"}},
		},
	}
	populateGitLabInstalled(fc, "acme", "api")
	fc.FileContents["acme/api/.fullsend/config.base.yaml"] = []byte("version: \"1\"\nruntime: pi\n")

	result, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var found bool
	for _, d := range result.Repos[0].Drifts {
		if d.Field == ".fullsend/config.base.yaml" {
			found = true
		}
	}
	if !found {
		t.Errorf("GitLab status must report config.base.yaml drift, got %v", result.Repos[0].Drifts)
	}
}

func setWorkflowFile(fc *forge.FakeClient, owner, repo, content string) {
	fc.FileContents[owner+"/"+repo+"/.github/workflows/fullsend.yml"] = []byte(content)
}

func TestReadWorkflowRef_YmlExtension(t *testing.T) {
	fc := forge.NewFakeClient()
	setWorkflowFile(fc, "acme", "api",
		"    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@v2.3.0")

	ref, err := readWorkflowRef(context.Background(), fc, "acme", "api", defaultForgeConfig)
	require.NoError(t, err)
	assert.Equal(t, "v2.3.0", ref)
}

func TestReadWorkflowRef_YamlExtension(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = []byte(
		"    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@v1.0.0")

	ref, err := readWorkflowRef(context.Background(), fc, "acme", "api", defaultForgeConfig)
	require.NoError(t, err)
	assert.Equal(t, "v1.0.0", ref)
}

func TestReadWorkflowRef_NoWorkflowFile(t *testing.T) {
	fc := forge.NewFakeClient()
	ref, err := readWorkflowRef(context.Background(), fc, "acme", "api", defaultForgeConfig)
	require.NoError(t, err)
	assert.Empty(t, ref)
}

func TestReadWorkflowRef_NonNotFoundError(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.Errors["GetFileContent"] = fmt.Errorf("network timeout")

	ref, err := readWorkflowRef(context.Background(), fc, "acme", "api", defaultForgeConfig)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "network timeout")
	assert.Empty(t, ref)
}
