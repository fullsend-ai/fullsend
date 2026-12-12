package repos

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/gitlabroles"
	"github.com/fullsend-ai/fullsend/internal/poll"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
)

func newInstalledFakeClient(repos ...string) *forge.FakeClient {
	client := forge.NewFakeClient()
	for _, r := range repos {
		client.VariableValues[r+"/"+forge.PerRepoGuardVar] = "true"
		client.VariableValues[r+"/FULLSEND_MINT_URL"] = "https://mint.example.com"
		client.VariableValues[r+"/FULLSEND_GCP_REGION"] = "us-central1"
		client.VariableValues[r+"/FULLSEND_APP_SET"] = "fullsend-ai"
		client.VariablesExist[r+"/"+forge.PerRepoGuardVar] = true
		client.VariablesExist[r+"/FULLSEND_MINT_URL"] = true
		client.VariablesExist[r+"/FULLSEND_GCP_REGION"] = true
		client.VariablesExist[r+"/FULLSEND_APP_SET"] = true
		client.Secrets[r+"/FULLSEND_GCP_PROJECT_ID"] = true
		client.Secrets[r+"/FULLSEND_GCP_WIF_PROVIDER"] = true
		client.FileContents[r+"/.github/workflows/fullsend.yml"] = []byte("name: fullsend\n")
		for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
			client.FileContents[r+"/"+tcPath] = []byte("uses: fullsend-ai/fullsend/.github/workflows/reusable-prioritize.yml@v1.0.0\n")
		}
	}
	return client
}

// uninstallCommitFn is a test ScaffoldCommitFunc that applies TreeFile
// deletes and updates via CommitFiles, matching --direct delivery.
func uninstallCommitFn(client *forge.FakeClient) ScaffoldCommitFunc {
	return func(ctx context.Context, owner, repo string, files []forge.TreeFile, _ bool, _ bool) error {
		_, err := client.CommitFiles(ctx, owner, repo, "chore: remove fullsend workflow", files)
		return err
	}
}

// uninstallCommitErr returns a ScaffoldCommitFunc that always fails.
func uninstallCommitErr(err error) ScaffoldCommitFunc {
	return func(_ context.Context, _, _ string, _ []forge.TreeFile, _ bool, _ bool) error {
		return err
	}
}

func collectDeletedPaths(client *forge.FakeClient) []string {
	var paths []string
	for _, rec := range client.CommittedFiles {
		for _, f := range rec.Files {
			if f.Delete {
				paths = append(paths, f.Path)
			}
		}
	}
	return paths
}

func testManifest(repos ...string) *Manifest {
	entries := make([]RepoEntry, 0, len(repos))
	for _, r := range repos {
		entries = append(entries, RepoEntry{Name: r})
	}
	return &Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v1.0.0",
			Repos:       entries,
		},
	}
}

func TestUninstall_InstalledRepo(t *testing.T) {
	client := newInstalledFakeClient("acme/api")

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)

	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	r := results[0]
	if !r.Success {
		t.Errorf("Success = false, want true; Error = %v", r.Error)
	}
	if !r.WorkflowDeleted {
		t.Error("WorkflowDeleted = false, want true")
	}
	// 5 managed variables plus FULLSEND_TRACE_SIGNING_KEY_ID, which install
	// writes next to the trace signing key.
	if r.VarsDeleted != 6 {
		t.Errorf("VarsDeleted = %d, want 6", r.VarsDeleted)
	}
	// 2 required secrets plus the opt-in FULLSEND_OPENAI_API_KEY, which
	// uninstall always attempts to delete (idempotent: a 404 for a repo
	// that never set it is not an error) so a repo that did set it
	// doesn't keep a long-lived key around after teardown, plus the four
	// Jira polling credentials (token, email, OAuth client ID and
	// secret), the trace signing key and FULLSEND_DISPATCH_SECRET, deleted
	// the same way.
	if r.SecretsDeleted != 9 {
		t.Errorf("SecretsDeleted = %d, want 9", r.SecretsDeleted)
	}

	deleted := collectDeletedPaths(client)
	if len(deleted) == 0 {
		t.Error("no files were deleted")
	}
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		found := false
		for _, p := range deleted {
			if p == tcPath {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("thin caller %s was not in deleted files", tcPath)
		}
	}
	if len(client.DeletedVariables) != 6 {
		t.Errorf("deleted %d variables, want 6", len(client.DeletedVariables))
	}
	if len(client.DeletedSecrets) != 9 {
		t.Errorf("deleted %d secrets, want 9", len(client.DeletedSecrets))
	}
	for _, ref := range client.DeletedRefs {
		if strings.Contains(ref, poll.PollStateBranchSlash) || strings.Contains(ref, poll.PollStateBranchEvents) {
			t.Errorf("GitHub uninstall deleted poll-state ref %s", ref)
		}
	}
}

func TestResolveConfigWithGlobs_ExactMatch(t *testing.T) {
	m := testManifest("acme/api")
	resolved, ok := m.ResolveConfigWithGlobs("acme", "api")
	if !ok {
		t.Fatal("expected ok=true for exact match")
	}
	if resolved.Owner != "acme" || resolved.Repo != "api" {
		t.Errorf("resolved = %s/%s, want acme/api", resolved.Owner, resolved.Repo)
	}
}

func TestResolveConfigWithGlobs_GlobMatch(t *testing.T) {
	m := testManifest()
	m.GitHub.Repos = []RepoEntry{{Name: "acme/*"}}
	resolved, ok := m.ResolveConfigWithGlobs("acme", "api")
	if !ok {
		t.Fatal("expected ok=true for glob match")
	}
	if resolved.Owner != "acme" || resolved.Repo != "api" {
		t.Errorf("resolved = %s/%s, want acme/api", resolved.Owner, resolved.Repo)
	}
}

func TestResolveConfigWithGlobs_NoMatch(t *testing.T) {
	m := testManifest("other/repo")
	_, ok := m.ResolveConfigWithGlobs("acme", "api")
	if ok {
		t.Error("expected ok=false for no match")
	}
}

func TestUninstall_NonInstalledRepo(t *testing.T) {
	client := forge.NewFakeClient()

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)

	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	r := results[0]
	if !r.Success {
		t.Errorf("Success = false, want true; Error = %v", r.Error)
	}
	if !r.WorkflowDeleted {
		t.Error("WorkflowDeleted = false, want true (file already absent)")
	}
}

func TestUninstall_YamlExtensionFallback(t *testing.T) {
	client := forge.NewFakeClient()
	client.FileContents["acme/api/.github/workflows/fullsend.yaml"] = []byte("name: fullsend\n")

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)

	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	r := results[0]
	if !r.Success {
		t.Errorf("Success = false; Error = %v", r.Error)
	}
	if !r.WorkflowDeleted {
		t.Error("WorkflowDeleted = false, want true")
	}
	found := false
	for _, p := range collectDeletedPaths(client) {
		if p == ".github/workflows/fullsend.yaml" {
			found = true
		}
	}
	if !found {
		t.Error("fullsend.yaml was not deleted")
	}
}

func TestUninstall_DryRun(t *testing.T) {
	client := newInstalledFakeClient("acme/api")

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testManifest("acme/api"),
		Repos:          []string{"acme/api"},
		DryRun:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)

	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	r := results[0]
	if !r.Success {
		t.Errorf("Success = false; Error = %v", r.Error)
	}
	if len(client.CommittedFiles) != 0 {
		t.Errorf("dry-run committed %d file batches, want 0", len(client.CommittedFiles))
	}
	if len(client.DeletedVariables) != 0 {
		t.Errorf("dry-run deleted %d variables, want 0", len(client.DeletedVariables))
	}
	if len(client.DeletedSecrets) != 0 {
		t.Errorf("dry-run deleted %d secrets, want 0", len(client.DeletedSecrets))
	}
}

func TestUninstall_MultipleRepos(t *testing.T) {
	client := newInstalledFakeClient("acme/api", "acme/web", "acme/docs")
	manifest := testManifest("acme/api", "acme/web", "acme/docs")

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       manifest,
		Repos:          []string{"acme/api", "acme/web", "acme/docs"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)

	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	if len(results) != 3 {
		t.Fatalf("got %d results, want 3", len(results))
	}
	for _, r := range results {
		if !r.Success {
			t.Errorf("%s/%s: Success = false; Error = %v", r.Owner, r.Repo, r.Error)
		}
	}
}

func TestUninstall_PartialFailure(t *testing.T) {
	client := newInstalledFakeClient("acme/api", "acme/web")
	client.Errors["CommitFiles"] = fmt.Errorf("permission denied")

	manifest := testManifest("acme/api", "acme/web")

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       manifest,
		Repos:          []string{"acme/api", "acme/web"},
		Direct:         true,
		MaxConcurrency: 1,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)

	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	for _, r := range results {
		if r.Success {
			t.Errorf("%s/%s: Success = true, want false (global DeleteFiles error)", r.Owner, r.Repo)
		}
		if r.WorkflowDeleted {
			t.Errorf("%s/%s: WorkflowDeleted = true, want false", r.Owner, r.Repo)
		}
	}
}

func TestUninstall_WorkflowFailure_SkipsVarsAndSecrets(t *testing.T) {
	client := forge.NewFakeClient()
	client.FileContents["acme/api/.github/workflows/fullsend.yml"] = []byte("name: fullsend\n")
	client.VariableValues["acme/api/"+forge.PerRepoGuardVar] = "true"
	client.VariablesExist["acme/api/"+forge.PerRepoGuardVar] = true
	client.Errors["CommitFiles"] = fmt.Errorf("branch protection")

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)

	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	r := results[0]
	if r.Success {
		t.Error("Success = true, want false")
	}
	if r.WorkflowDeleted {
		t.Error("WorkflowDeleted = true, want false")
	}
	if len(client.DeletedVariables) != 0 {
		t.Errorf("deleted %d variables, want 0 (workflow deletion failed)", len(client.DeletedVariables))
	}
	if len(client.DeletedSecrets) != 0 {
		t.Errorf("deleted %d secrets, want 0 (workflow deletion failed)", len(client.DeletedSecrets))
	}
}

func TestUninstall_EmptyRepos(t *testing.T) {
	_, err := Uninstall(context.Background(), UninstallConfig{
		MaxConcurrency: 4,
	}, newTestClientFactory(forge.NewFakeClient()), nil, nil)

	if err == nil {
		t.Fatal("Uninstall() error = nil, want error for empty repos")
	}
}

func TestUninstall_InvalidRepoFormat(t *testing.T) {
	_, err := Uninstall(context.Background(), UninstallConfig{
		Repos:          []string{"just-a-name"},
		MaxConcurrency: 4,
	}, newTestClientFactory(forge.NewFakeClient()), nil, nil)

	if err == nil {
		t.Fatal("Uninstall() error = nil, want error for invalid repo format")
	}
}

func TestUninstall_NestedGitLabPath(t *testing.T) {
	client := newInstalledFakeGitLabClient("group/subgroup/project")
	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testGitLabManifest("group/subgroup/project"),
		Repos:          []string{"group/subgroup/project"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)

	if err != nil {
		t.Fatalf("Uninstall() error = %v, want nil for nested GitLab path", err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	r := results[0]
	if !r.Success {
		t.Errorf("Success = false, want true; Error = %v", r.Error)
	}
	if r.Error != nil {
		t.Errorf("Error = %v, want nil", r.Error)
	}
	if r.Owner != "group" {
		t.Errorf("Owner = %q, want %q", r.Owner, "group")
	}
	if r.Repo != "subgroup/project" {
		t.Errorf("Repo = %q, want %q", r.Repo, "subgroup/project")
	}
}

func TestUninstall_NilCommitScaffold(t *testing.T) {
	_, err := Uninstall(context.Background(), UninstallConfig{
		Repos:          []string{"acme/api"},
		MaxConcurrency: 4,
	}, newTestClientFactory(forge.NewFakeClient()), nil, nil)

	if err == nil {
		t.Fatal("Uninstall() error = nil, want error for nil commit function")
	}
	if !strings.Contains(err.Error(), "scaffold commit function is required") {
		t.Errorf("error = %v, want scaffold commit function is required", err)
	}
}

func TestUninstall_InvalidConcurrency(t *testing.T) {
	_, err := Uninstall(context.Background(), UninstallConfig{
		Repos:          []string{"acme/api"},
		MaxConcurrency: 0,
	}, newTestClientFactory(forge.NewFakeClient()), nil, nil)

	if err == nil {
		t.Fatal("Uninstall() error = nil, want error for invalid concurrency")
	}
}

func TestUninstall_VariableDeleteError(t *testing.T) {
	client := newInstalledFakeClient("acme/api")
	client.Errors["DeleteRepoVariable"] = fmt.Errorf("permission denied")

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)

	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	r := results[0]
	if r.Success {
		t.Error("Success = true, want false (variable deletion failed)")
	}
	if !r.WorkflowDeleted {
		t.Error("WorkflowDeleted = false, want true")
	}
}

func TestUninstall_SecretDeleteError(t *testing.T) {
	client := newInstalledFakeClient("acme/api")
	client.Errors["DeleteRepoSecret"] = fmt.Errorf("permission denied")

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)

	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	r := results[0]
	if r.Success {
		t.Error("Success = true, want false (secret deletion failed)")
	}
	if !r.WorkflowDeleted {
		t.Error("WorkflowDeleted = false, want true")
	}
}

func newInstalledFakeGitLabClient(repos ...string) *forge.FakeClient {
	client := forge.NewFakeClient()
	for _, r := range repos {
		for _, v := range gitlabUninstallVars {
			client.VariableValues[r+"/"+v] = "test-value"
			client.VariablesExist[r+"/"+v] = true
		}
		// Role cleanup reads managed-account ownership from rotation state.
		client.VariableValues[r+"/"+forge.VarGitLabRoleRotation] = `{"version":2,"roles":{}}`
		for _, s := range gitlabUninstallSecrets {
			client.Secrets[r+"/"+s] = true
		}
		for _, p := range gitlabScaffoldPaths {
			client.FileContents[r+"/"+p] = []byte("content")
		}
		// The root .gitlab-ci.yml is user-owned but contains fullsend
		// entries that the uninstall path cleans up via unmerge.
		client.FileContents[r+"/.gitlab-ci.yml"] = []byte("---\n" +
			"include:\n" +
			"  - local: '.gitlab/ci/fullsend-pipeline.yml'\n" +
			"\n" +
			"workflow:\n" +
			"  auto_cancel:\n" +
			"    on_new_commit: none\n" +
			"  rules:\n" +
			"    - if: $CI_PIPELINE_SOURCE == \"merge_request_event\"\n" +
			"    - if: $CI_PIPELINE_SOURCE == \"schedule\" && $CI_COMMIT_REF_PROTECTED == \"true\"\n" +
			"    - if: $CI_PIPELINE_SOURCE == \"api\" && $CI_COMMIT_REF_PROTECTED == \"true\" && $STAGE\n")
	}
	return client
}

func testGitLabManifest(repos ...string) *Manifest {
	entries := make([]RepoEntry, 0, len(repos))
	for _, r := range repos {
		entries = append(entries, RepoEntry{Name: r})
	}
	return &Manifest{
		Version: 1,
		GitLab: &PlatformConfig{
			URL:   "https://gitlab.example.com",
			Repos: entries,
		},
	}
}

func TestUninstall_GitLabRepo(t *testing.T) {
	client := newInstalledFakeGitLabClient("acme/api")

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testGitLabManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)

	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	r := results[0]
	if !r.Success {
		t.Errorf("Success = false, want true; Error = %v", r.Error)
	}
	if !r.WorkflowDeleted {
		t.Error("WorkflowDeleted = false, want true")
	}
	if r.VarsDeleted != len(gitlabUninstallVars) {
		t.Errorf("VarsDeleted = %d, want %d", r.VarsDeleted, len(gitlabUninstallVars))
	}
	if r.SecretsDeleted != len(gitlabUninstallSecrets) {
		t.Errorf("SecretsDeleted = %d, want %d", r.SecretsDeleted, len(gitlabUninstallSecrets))
	}

	// Verify GitLab scaffold paths were deleted, not GitHub paths.
	for _, p := range collectDeletedPaths(client) {
		if p == ".github/workflows/fullsend.yml" {
			t.Error("GitHub workflow path was deleted for GitLab repo")
		}
	}

	wantRefs := []string{
		"acme/api/heads/" + poll.PollStateBranchSlash,
		"acme/api/heads/" + poll.PollStateBranchEvents,
	}
	if len(client.DeletedRefs) != len(wantRefs) {
		t.Errorf("DeletedRefs = %v, want %v", client.DeletedRefs, wantRefs)
	}
	for _, want := range wantRefs {
		found := false
		for _, got := range client.DeletedRefs {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("DeletedRefs missing %s (got %v)", want, client.DeletedRefs)
		}
	}
}

func TestUninstall_GitLabConfigYaml_Deleted(t *testing.T) {
	client := newInstalledFakeGitLabClient("acme/api")

	_, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testGitLabManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)

	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	found := false
	for _, p := range collectDeletedPaths(client) {
		if p == ".fullsend/config.yaml" {
			found = true
		}
	}
	if !found {
		t.Error(".fullsend/config.yaml was not in scaffold paths for GitLab uninstall")
	}
}

func TestUninstall_GitLabTrustScript_Deleted(t *testing.T) {
	client := newInstalledFakeGitLabClient("acme/api")

	_, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testGitLabManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)

	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	found := false
	for _, p := range collectDeletedPaths(client) {
		if p == ".gitlab/ci/scripts/trust-ci-server-ca.sh" {
			found = true
		}
	}
	if !found {
		t.Error("trust-ci-server-ca.sh was not deleted on GitLab uninstall")
	}
}

func TestUninstall_GitLabRoleTokenScript_Deleted(t *testing.T) {
	client := newInstalledFakeGitLabClient("acme/api")

	_, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testGitLabManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)

	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	found := false
	for _, p := range collectDeletedPaths(client) {
		if p == ".gitlab/ci/scripts/select-gitlab-role-token.sh" {
			found = true
		}
	}
	if !found {
		t.Error("select-gitlab-role-token.sh was not deleted on GitLab uninstall")
	}
}

func TestUninstall_GitLabExtractedJobScripts_Deleted(t *testing.T) {
	client := newInstalledFakeGitLabClient("acme/api")

	_, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testGitLabManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)

	if err != nil {
		t.Fatalf("Uninstall() error: %v", err)
	}
	deleted := make(map[string]bool)
	for _, p := range collectDeletedPaths(client) {
		deleted[p] = true
	}
	for _, path := range []string{
		gitlabInstallCLIScriptPath,
		gitlabPinCIJobIdentityScriptPath,
		gitlabPollJobScriptPath,
		gitlabDispatcherJobScriptPath,
		fullsendDispatcherTemplatePath,
		gitlabAgentJobScriptPath,
		gitlabCheckoutMRSourceScriptPath,
	} {
		if !deleted[path] {
			t.Errorf("%s was not deleted on GitLab uninstall", path)
		}
	}
}

func TestUninstall_GitLabRootCI_DeletedWhenEmpty(t *testing.T) {
	client := newInstalledFakeGitLabClient("acme/api")
	// Override the shared fixture: omit merge_request_event. It's no
	// longer in unmergeWorkflowRules (#7333) — with no provenance signal
	// to distinguish a fullsend-installed copy from the repo owner's own
	// MR gate, it survives unmerge — so a fixture containing it would
	// never leave the file empty. This test exercises the "genuinely
	// nothing left" deletion path, which is orthogonal to that decision.
	client.FileContents["acme/api/.gitlab-ci.yml"] = []byte("---\n" +
		"include:\n" +
		"  - local: '.gitlab/ci/fullsend-pipeline.yml'\n" +
		"\n" +
		"workflow:\n" +
		"  auto_cancel:\n" +
		"    on_new_commit: none\n" +
		"  rules:\n" +
		"    - if: $CI_PIPELINE_SOURCE == \"schedule\" && $CI_COMMIT_REF_PROTECTED == \"true\"\n" +
		"    - if: $CI_PIPELINE_SOURCE == \"api\" && $CI_COMMIT_REF_PROTECTED == \"true\" && $STAGE\n")

	_, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testGitLabManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)

	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	found := false
	for _, p := range collectDeletedPaths(client) {
		if p == ".gitlab-ci.yml" {
			found = true
		}
	}
	if !found {
		t.Error(".gitlab-ci.yml was not deleted when empty after unmerge")
	}
	if _, ok := client.FileContents["acme/api/.gitlab-ci.yml"]; ok {
		t.Error(".gitlab-ci.yml still present after uninstall")
	}
}

func TestUninstall_GitLabRootCI_RewrittenWhenNotEmpty(t *testing.T) {
	client := newInstalledFakeGitLabClient("acme/api")
	client.FileContents["acme/api/.gitlab-ci.yml"] = []byte("---\n" +
		"include:\n" +
		"  - local: '.gitlab/ci/fullsend-pipeline.yml'\n" +
		"  - local: 'other.yml'\n")

	_, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testGitLabManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)

	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	for _, p := range collectDeletedPaths(client) {
		if p == ".gitlab-ci.yml" {
			t.Fatal(".gitlab-ci.yml was deleted, want rewrite of remaining content")
		}
	}
	content, ok := client.FileContents["acme/api/.gitlab-ci.yml"]
	if !ok {
		t.Fatal(".gitlab-ci.yml missing after uninstall")
	}
	if strings.Contains(string(content), "fullsend-pipeline.yml") {
		t.Errorf(".gitlab-ci.yml still contains fullsend include:\n%s", content)
	}
	if !strings.Contains(string(content), "other.yml") {
		t.Errorf(".gitlab-ci.yml lost user include:\n%s", content)
	}
}

func TestUninstall_GitLabRootCI_UnmergeErrorContinues(t *testing.T) {
	client := newInstalledFakeGitLabClient("acme/api")
	client.GetFileContentErrors = map[string]error{
		"acme/api/.gitlab-ci.yml": fmt.Errorf("read failed"),
	}

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testGitLabManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)

	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	r := results[0]
	if !r.Success {
		t.Errorf("Success = false, want true; Error = %v", r.Error)
	}
	if !r.WorkflowDeleted {
		t.Error("WorkflowDeleted = false, want true")
	}
	found := false
	for _, p := range collectDeletedPaths(client) {
		if p == ".fullsend/config.yaml" {
			found = true
		}
	}
	if !found {
		t.Error("scaffold files were not deleted after unmerge warning")
	}
}

func TestUninstall_PassesDirectToCommit(t *testing.T) {
	client := newInstalledFakeClient("acme/api")
	var gotDirect *bool
	commit := func(_ context.Context, _, _ string, _ []forge.TreeFile, direct bool, _ bool) error {
		gotDirect = &direct
		return nil
	}

	_, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), commit, nil)
	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	if gotDirect == nil {
		t.Fatal("commit function was not called")
	}
	if !*gotDirect {
		t.Error("Direct = false, want true")
	}
}

func TestUninstall_DefaultNotDirect(t *testing.T) {
	client := newInstalledFakeClient("acme/api")
	var gotDirect *bool
	commit := func(_ context.Context, _, _ string, files []forge.TreeFile, direct bool, _ bool) error {
		gotDirect = &direct
		_, err := client.CommitFiles(context.Background(), "acme", "api", "chore: remove fullsend workflow", files)
		return err
	}

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testManifest("acme/api"),
		Repos:          []string{"acme/api"},
		MaxConcurrency: 4,
	}, newTestClientFactory(client), commit, nil)
	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	if !results[0].Success {
		t.Errorf("Success = false; Error = %v", results[0].Error)
	}
	if gotDirect == nil {
		t.Fatal("commit function was not called")
	}
	if *gotDirect {
		t.Error("Direct = true, want false (PR delivery is the default)")
	}
	if results[0].VarsDeleted == 0 {
		t.Error("vars were not deleted on the PR path")
	}
}

func TestUninstall_CommitError_SkipsVarsAndSecrets(t *testing.T) {
	client := newInstalledFakeClient("acme/api")

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testManifest("acme/api"),
		Repos:          []string{"acme/api"},
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitErr(fmt.Errorf("pr delivery failed")), nil)

	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	r := results[0]
	if r.Success {
		t.Error("Success = true, want false")
	}
	if r.WorkflowDeleted {
		t.Error("WorkflowDeleted = true, want false")
	}
	if len(client.DeletedVariables) != 0 {
		t.Errorf("deleted %d variables, want 0", len(client.DeletedVariables))
	}
	if len(client.DeletedSecrets) != 0 {
		t.Errorf("deleted %d secrets, want 0", len(client.DeletedSecrets))
	}
}

func TestUninstall_ProgressCallbacks(t *testing.T) {
	client := newInstalledFakeClient("acme/api")

	var mu sync.Mutex
	var phases []string
	progress := func(_, phase, _ string) {
		mu.Lock()
		defer mu.Unlock()
		phases = append(phases, phase)
	}

	_, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), progress)

	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(phases) == 0 {
		t.Error("no progress callbacks received")
	}

	hasWorkflow, hasDone := false, false
	for _, p := range phases {
		switch p {
		case "workflow":
			hasWorkflow = true
		case "done":
			hasDone = true
		}
	}
	if !hasWorkflow {
		t.Error("missing 'workflow' phase callback")
	}
	if !hasDone {
		t.Error("missing 'done' phase callback")
	}
}

func TestUninstall_GitLabPollStateBranches_NotFoundOK(t *testing.T) {
	client := newInstalledFakeGitLabClient("acme/api")
	client.Errors["DeleteRef"] = forge.ErrNotFound

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testGitLabManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)

	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	r := results[0]
	if !r.Success {
		t.Errorf("Success = false, want true; Error = %v", r.Error)
	}
}

func TestUninstall_GitLabPollStateBranches_DeleteError(t *testing.T) {
	client := newInstalledFakeGitLabClient("acme/api")
	client.Errors["DeleteRef"] = fmt.Errorf("forbidden")

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testGitLabManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)

	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	r := results[0]
	if r.Success {
		t.Error("Success = true, want false (branch deletion failed)")
	}
	if r.Error == nil || !strings.Contains(r.Error.Error(), "poll-state branch") {
		t.Errorf("Error = %v, want poll-state branch deletion error", r.Error)
	}
	// Vars and secrets still deleted even when branch deletion fails.
	if r.VarsDeleted != len(gitlabUninstallVars) {
		t.Errorf("VarsDeleted = %d, want %d", r.VarsDeleted, len(gitlabUninstallVars))
	}
}

// TestUninstall_GitLabRoleIdentityRevokesTokensAndSecrets verifies
// uninstall removes role-identity state (built-in and custom role
// secrets, their project access tokens) but leaves the legacy shared
// fullsend-bot secret and token alone: a repository installed before
// the role-only rollout requires manual cleanup of those.
func TestUninstall_GitLabRoleIdentityRevokesTokensAndSecrets(t *testing.T) {
	client := newInstalledFakeGitLabClient("acme/api")
	for _, name := range []string{
		forge.SecretForgeToken,
		forge.SecretGitLabPollerToken,
		forge.SecretGitLabAnalystToken,
		forge.SecretGitLabCoderToken,
	} {
		client.Secrets["acme/api/"+name] = true
	}
	client.VariableValues["acme/api/FULLSEND_GITLAB_ROLE_SCANNER_TOKEN"] = "x"
	client.VariablesExist["acme/api/FULLSEND_GITLAB_ROLE_SCANNER_TOKEN"] = true
	client.Secrets["acme/api/FULLSEND_GITLAB_ROLE_SCANNER_TOKEN"] = true

	tokens := &fakeTokens{}
	tokens.seed(ProjectAccessToken{ID: 1, Name: gitlabroles.PollerTokenName, Active: true})
	tokens.seed(ProjectAccessToken{ID: 2, Name: gitlabroles.SharedTokenName, Active: true})
	tokens.seed(ProjectAccessToken{ID: 3, Name: gitlabroles.CustomTokenName("scanner"), Active: true})
	tokens.seed(ProjectAccessToken{ID: 4, Name: "unrelated", Active: true})

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testGitLabManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
		GitLabTokens:   tokens,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)
	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	r := results[0]
	if !r.Success {
		t.Fatalf("Success = false, want true; Error = %v", r.Error)
	}
	// Only the Poller role token and the custom scanner token are
	// revoked; the legacy shared fullsend-bot token (ID 2) and the
	// unrelated token (ID 4) are not.
	if r.TokensRevoked != 2 {
		t.Errorf("TokensRevoked = %d, want 2", r.TokensRevoked)
	}
	if r.VarsDeleted != len(gitlabUninstallVars)+1 {
		t.Errorf("VarsDeleted = %d, want %d", r.VarsDeleted, len(gitlabUninstallVars)+1)
	}
	for _, name := range []string{
		forge.SecretGitLabPollerToken,
		"FULLSEND_GITLAB_ROLE_SCANNER_TOKEN",
	} {
		if _, still := client.VariableValues["acme/api/"+name]; still {
			t.Errorf("variable %s still present after uninstall", name)
		}
		if client.Secrets["acme/api/"+name] {
			t.Errorf("secret %s still present after uninstall", name)
		}
	}
	if !client.Secrets["acme/api/"+forge.SecretForgeToken] {
		t.Error("legacy shared secret must not be auto-deleted by uninstall")
	}
	if !containsInt(tokens.revoked, 1) || !containsInt(tokens.revoked, 3) {
		t.Errorf("revoked = %v, want 1,3", tokens.revoked)
	}
	if containsInt(tokens.revoked, 2) {
		t.Errorf("legacy shared token must not be auto-revoked: revoked = %v", tokens.revoked)
	}
	if containsInt(tokens.revoked, 4) {
		t.Errorf("revoked unrelated token: %v", tokens.revoked)
	}
}

func TestUninstall_GitLabRoleIdentityNotFoundTokenListFailureSurfacesDiagnostic(t *testing.T) {
	client := newInstalledFakeGitLabClient("acme/api")
	tokens := &fakeTokens{failList: forge.ErrNotFound}

	var progressMsgs []string
	progress := func(_, phase, msg string) {
		if phase == "cleanup" {
			progressMsgs = append(progressMsgs, msg)
		}
	}

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testGitLabManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
		GitLabTokens:   tokens,
	}, newTestClientFactory(client), uninstallCommitFn(client), progress)
	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	r := results[0]
	if !r.Success {
		t.Fatalf("Success = false, want true when the project is confirmed gone; Error = %v", r.Error)
	}
	if r.TokensRevoked != 0 {
		t.Errorf("TokensRevoked = %d, want 0", r.TokensRevoked)
	}
	found := false
	for _, msg := range progressMsgs {
		if strings.Contains(msg, "treating as nothing to revoke") {
			found = true
		}
	}
	if !found {
		t.Errorf("progress messages = %v, want a diagnostic about the unavailable token inventory", progressMsgs)
	}
}

// A 403 from GitLab's token-list API is ambiguous — it covers plan-tier
// feature gating, group-level PAT disablement, and insufficient token
// permissions alike — so it must not be silently treated as "nothing to
// revoke". Uninstall fails closed and leaves the manifest entry for retry;
// operators on a genuinely unsupported plan use the documented manual
// `--manifest-only` recovery path.
func TestUninstall_GitLabRoleIdentityForbiddenTokenListFailureFailsClosed(t *testing.T) {
	client := newInstalledFakeGitLabClient("acme/api")
	tokens := &fakeTokens{failList: forge.ErrForbidden}

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testGitLabManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
		GitLabTokens:   tokens,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)
	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	r := results[0]
	if r.Success {
		t.Fatalf("Success = true, want false when the token list is permanently forbidden")
	}
	if r.TokensRevoked != 0 {
		t.Errorf("TokensRevoked = %d, want 0", r.TokensRevoked)
	}
	if r.Error == nil || !strings.Contains(r.Error.Error(), "listing GitLab project tokens") {
		t.Errorf("Error = %v, want a listing-failure error", r.Error)
	}
}

func TestUninstall_GitLabRoleIdentityRevokeFailureKeepsError(t *testing.T) {
	client := newInstalledFakeGitLabClient("acme/api")
	tokens := &fakeTokens{failRevoke: fmt.Errorf("busy")}
	tokens.seed(ProjectAccessToken{ID: 1, Name: gitlabroles.PollerTokenName, Active: true})

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testGitLabManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
		GitLabTokens:   tokens,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)
	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	if results[0].Success {
		t.Fatal("Success = true, want false when identity token revocation fails")
	}
	if results[0].Error == nil || !strings.Contains(results[0].Error.Error(), "revoking GitLab identity token") {
		t.Errorf("Error = %v, want identity token revocation failure", results[0].Error)
	}
}

func TestUninstallSecretsForForge_GitHub_DeletesOptInOpenAIKey(t *testing.T) {
	secrets := UninstallSecretsForForge(ForgeGitHub)
	found := false
	for _, s := range secrets {
		if s == forge.SecretOpenAIAPIKey {
			found = true
		}
	}
	if !found {
		t.Errorf("UninstallSecretsForForge(GitHub) = %v, want it to include %s so a torn-down repo doesn't keep the opt-in key", secrets, forge.SecretOpenAIAPIKey)
	}

	// The opt-in key must never become a health requirement: a repo with
	// no OpenAI WIF and no static key is not an unhealthy installation.
	for _, s := range requiredSecretsForForge(ForgeGitHub) {
		if s == forge.SecretOpenAIAPIKey {
			t.Errorf("requiredSecretsForForge(GitHub) must not include the opt-in %s", forge.SecretOpenAIAPIKey)
		}
	}
}

func TestUninstall_GitLab_SucceedsWithoutDispatchFile(t *testing.T) {
	client := newInstalledFakeGitLabClient("acme/api")
	delete(client.FileContents, "acme/api/"+fullsendDispatchInclude)

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testGitLabManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)
	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	r := results[0]
	if !r.Success {
		t.Errorf("Success = false, want true; Error = %v", r.Error)
	}
	if !r.WorkflowDeleted {
		t.Error("WorkflowDeleted = false, want true")
	}
}

func TestUninstallSecretsForForge_GitLab_DeletesPrefixedOpenAIKeyOnly(t *testing.T) {
	// FULLSEND_OPENAI_API_KEY is a dedicated, FULLSEND_-namespaced variable
	// that GitLab install provisions, so uninstall must remove it. GitLab's
	// unprefixed OPENAI_API_KEY CI/CD variable shares no such namespace and
	// may be used by unrelated jobs, so uninstall must never delete it.
	// Assert the exact list so an unrelated future addition can't silently
	// widen what GitLab uninstall deletes.
	got := UninstallSecretsForForge(ForgeGitLab)
	// The webhook fast-path credentials (#7772) are provisioned by install
	// and must be deleted with the webhook and trigger token.
	// The Jira polling credentials (#9076) are provisioned by install for
	// Jira-enabled repos and must not outlive teardown, nor may the trace
	// signing key (ADR 0154).
	want := []string{forge.SecretGCPProjectID, forge.SecretGCPWIFProvider, forge.SecretOpenAIAPIKey, forge.SecretTriggerToken, forge.SecretWebhookSecret, forge.SecretJiraToken, forge.SecretJiraEmail, forge.SecretJiraClientID, forge.SecretJiraClientSecret, forge.SecretTraceSigningKey}
	if !slices.Equal(got, want) {
		t.Errorf("UninstallSecretsForForge(GitLab) = %v, want %v", got, want)
	}
	if slices.Contains(got, "OPENAI_API_KEY") {
		t.Error("GitLab uninstall must not delete the unprefixed OPENAI_API_KEY")
	}
}

// Uninstall deletes the trace signing key on both forges (ADR 0154): a
// torn-down repository keeps no private key. On GitHub, where install
// writes FULLSEND_TRACE_SIGNING_KEY_ID next to the key, uninstall deletes
// that variable too; on GitLab install writes no such variable.
func TestUninstall_DeletesTraceSigningKey(t *testing.T) {
	for _, tc := range []struct {
		forgeName string
		client    *forge.FakeClient
		manifest  *Manifest
		keyID     bool
	}{
		{ForgeGitHub, newInstalledFakeClient("acme/api"), testManifest("acme/api"), true},
		{ForgeGitLab, newInstalledFakeGitLabClient("acme/api"), testGitLabManifest("acme/api"), false},
	} {
		t.Run(tc.forgeName, func(t *testing.T) {
			client := tc.client
			client.Secrets["acme/api/"+forge.SecretTraceSigningKey] = true
			if tc.keyID {
				setKeyIDVar(client, "acme/api", newTraceKey(1).id())
			}
			if got := slices.Contains(UninstallVarsForForge(tc.forgeName), forge.VarTraceSigningKeyID); got != tc.keyID {
				t.Errorf("UninstallVarsForForge(%s) includes %s: %t, want %t", tc.forgeName, forge.VarTraceSigningKeyID, got, tc.keyID)
			}

			results, err := Uninstall(context.Background(), UninstallConfig{
				Manifest:       tc.manifest,
				Repos:          []string{"acme/api"},
				Direct:         true,
				MaxConcurrency: 4,
			}, newTestClientFactory(client), uninstallCommitFn(client), nil)
			if err != nil {
				t.Fatalf("Uninstall() error = %v", err)
			}
			if len(results) != 1 || !results[0].Success {
				t.Fatalf("Uninstall() results = %+v, want one success", results)
			}
			if !slices.Contains(UninstallSecretsForForge(tc.forgeName), forge.SecretTraceSigningKey) {
				t.Errorf("UninstallSecretsForForge(%s) does not include %s", tc.forgeName, forge.SecretTraceSigningKey)
			}
			if client.Secrets["acme/api/"+forge.SecretTraceSigningKey] {
				t.Errorf("%s still present after uninstall", forge.SecretTraceSigningKey)
			}
			if _, ok := client.VariableValues["acme/api/"+forge.VarTraceSigningKeyID]; ok {
				t.Errorf("%s still present after uninstall", forge.VarTraceSigningKeyID)
			}
		})
	}
}

// No redactor knows the trace signing key's value during uninstall, so a
// failed delete withholds the server's error text, as it does for the
// webhook credentials.
func TestUninstall_TraceSigningKeyDeleteErrorWithholdsServerText(t *testing.T) {
	const canary = "CANARY-SEED-7f3a9c"
	for _, tc := range []struct {
		forgeName string
		client    *forge.FakeClient
		manifest  *Manifest
	}{
		{ForgeGitHub, newInstalledFakeClient("acme/api"), testManifest("acme/api")},
		{ForgeGitLab, newInstalledFakeGitLabClient("acme/api"), testGitLabManifest("acme/api")},
	} {
		t.Run(tc.forgeName, func(t *testing.T) {
			client := echoDeleteSecretClient{FakeClient: tc.client, failName: forge.SecretTraceSigningKey, echo: canary}
			var progressMsgs []string
			progress := func(_, _, msg string) { progressMsgs = append(progressMsgs, msg) }

			results, err := Uninstall(context.Background(), UninstallConfig{
				Manifest:       tc.manifest,
				Repos:          []string{"acme/api"},
				Direct:         true,
				MaxConcurrency: 4,
			}, newTestClientFactory(client), uninstallCommitFn(tc.client), progress)
			if err != nil {
				t.Fatalf("Uninstall() error = %v", err)
			}
			r := results[0]
			if r.Success || r.Error == nil {
				t.Fatalf("Success = %v, Error = %v, want a failed cleanup", r.Success, r.Error)
			}
			if msg := r.Error.Error(); !strings.Contains(msg, "deleting secret "+forge.SecretTraceSigningKey+": ") || !strings.Contains(msg, "server error text withheld") {
				t.Errorf("Error = %q, want the delete error for %s with the server text withheld", msg, forge.SecretTraceSigningKey)
			}
			for _, msg := range append(progressMsgs, r.Error.Error()) {
				if strings.Contains(msg, canary) {
					t.Errorf("uninstall output carries the server's error text: %q", msg)
				}
			}
		})
	}
}

func TestUninstall_GitLabDeletesPrefixedOpenAIKeyPreservesUnprefixed(t *testing.T) {
	client := newInstalledFakeGitLabClient("acme/api")
	client.Secrets["acme/api/OPENAI_API_KEY"] = true

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testGitLabManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
	}, newTestClientFactory(client), uninstallCommitFn(client), nil)
	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	if len(results) != 1 || !results[0].Success {
		t.Fatalf("Uninstall() results = %+v, want one success", results)
	}
	if client.Secrets["acme/api/"+forge.SecretOpenAIAPIKey] {
		t.Errorf("%s still present after uninstall", forge.SecretOpenAIAPIKey)
	}
	if !client.Secrets["acme/api/OPENAI_API_KEY"] {
		t.Error("unprefixed OPENAI_API_KEY was deleted by uninstall")
	}
}

// An unreadable rotation document stops the whole GitLab uninstall right after
// the lease is taken: no scaffold, variable, secret, or token is removed.
func TestUninstall_GitLabUnreadableOwnershipStopsBeforeAnyTeardown(t *testing.T) {
	client := newInstalledFakeGitLabClient("acme/api")
	client.Secrets["acme/api/"+forge.SecretGitLabPollerToken] = true
	client.VariableValues["acme/api/"+forge.VarGitLabRoleRotation] = "{not json"
	client.VariablesExist["acme/api/"+forge.VarGitLabRoleRotation] = true
	tokens := &fakeTokens{}
	tokens.seed(ProjectAccessToken{ID: 1, Name: gitlabroles.PollerTokenName, Active: true})
	committed := false
	commit := func(ctx context.Context, owner, repo string, files []forge.TreeFile, direct, remove bool) error {
		committed = true
		return uninstallCommitFn(client)(ctx, owner, repo, files, direct, remove)
	}

	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest:       testGitLabManifest("acme/api"),
		Repos:          []string{"acme/api"},
		Direct:         true,
		MaxConcurrency: 4,
		GitLabTokens:   tokens,
	}, newTestClientFactory(client), commit, nil)
	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	r := results[0]
	if r.Success || r.Error == nil {
		t.Fatalf("Success = %v, Error = %v; want failure", r.Success, r.Error)
	}
	if committed || r.WorkflowDeleted {
		t.Error("scaffold files were removed before the ownership preflight")
	}
	if !client.Secrets["acme/api/"+forge.SecretGitLabPollerToken] {
		t.Error("role secret was deleted despite unreadable ownership state")
	}
	if len(tokens.revoked) != 0 {
		t.Errorf("tokens revoked = %v, want none", tokens.revoked)
	}
	if r.VarsDeleted != 0 || r.SecretsDeleted != 0 {
		t.Errorf("deleted %d vars, %d secrets; want none", r.VarsDeleted, r.SecretsDeleted)
	}
}
