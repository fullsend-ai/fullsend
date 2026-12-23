package repos

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/appsetup"
	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/poll"
	"github.com/fullsend-ai/fullsend/internal/preset"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testInferenceDefaults selects an inference authentication method under
// defaults so test manifests satisfy the explicit inference.auth requirement.
func testInferenceDefaults() DefaultsConfig {
	return DefaultsConfig{Inference: InferenceSettings{Auth: InferenceAuthVertexWIF}}
}

func newConvergeManifest(repos ...string) *Manifest {
	entries := make([]RepoEntry, len(repos))
	for i, r := range repos {
		entries[i] = RepoEntry{Name: r}
	}
	return &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v1.0.0",
			Repos:       entries,
		},
	}
}

// populateScaffoldContent generates scaffold files from BuildScaffoldFiles
// and installs them into the fake client. This ensures the fake content
// matches what the drift check expects, so tests that assert "already
// current" do not get false content-drift actions.
func populateScaffoldContent(t testing.TB, fc *forge.FakeClient, owner, repo, ref, mintURL string) {
	t.Helper()
	files, err := BuildScaffoldFiles(InstallConfig{
		Owner:         owner,
		Repo:          repo,
		Forge:         ForgeGitHub,
		Roles:         []string{"triage"},
		MintURL:       mintURL,
		UpstreamRef:   ref,
		UpstreamTag:   ref,
		ManagedConfig: emptyManagedOverlay(t),
	})
	if err != nil {
		t.Fatalf("populateScaffoldContent: BuildScaffoldFiles: %v", err)
	}
	fullName := owner + "/" + repo
	for _, f := range files {
		fc.FileContents[fullName+"/"+f.Path] = f.Content
	}
}

// emptyManagedOverlay returns the managed .fullsend/config.yaml of a
// repository whose manifest entry declares no config: the ownership
// marker over an empty sparse body (#8218).
func emptyManagedOverlay(t testing.TB) []byte {
	t.Helper()
	body, _, err := desiredManagedConfig(ResolvedConfig{ConfigManaged: true})
	if err != nil {
		t.Fatalf("emptyManagedOverlay: %v", err)
	}
	return body
}

func convergeCfgWithDefaults(m *Manifest) ConvergeConfig {
	return ConvergeConfig{
		Manifest:               m,
		MaxConcurrency:         4,
		Direct:                 true,
		InferenceProject:       "test-inference",
		InferenceProjectNumber: "123456789",
	}
}

func TestConverge_AllFresh(t *testing.T) {
	repoNames := []string{"acme/api", "acme/web"}
	fc := newFakeClientForBatch(repoNames...)
	m := newConvergeManifest(repoNames...)

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	installed := result.Installed()
	if len(installed) != 2 {
		t.Errorf("expected 2 installed, got %d", len(installed))
	}
	if len(result.Failed()) != 0 {
		t.Errorf("expected 0 failed, got %d", len(result.Failed()))
	}
}

// withoutInferenceInputs drops every credential input so convergence
// reuses the repo's existing inference secrets (the steady-state re-run).
func withoutInferenceInputs(cfg ConvergeConfig) ConvergeConfig {
	cfg.InferenceProject = ""
	cfg.InferenceProjectNumber = ""
	cfg.WIFProvider = ""
	cfg.OpenAIAPIKey = ""
	return cfg
}

func TestConverge_FreshInstallWithoutGCPFailsBeforeWrites(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(newConvergeManifest("acme/api")))
	sc := &fakeScaffoldCommit{}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	failed := result.Failed()
	if len(failed) != 1 {
		t.Fatalf("want one failed repo, got %d", len(failed))
	}
	msg := failed[0].Error.Error()
	for _, want := range []string{"acme/api", InferenceAuthVertexWIF, forge.SecretGCPProjectID, forge.SecretGCPWIFProvider, "--vertex-project", "config.inference.project"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not mention %q", msg, want)
		}
	}
	if len(fc.CreatedSecrets) != 0 || sc.called {
		t.Errorf("expected no writes, got secrets=%d committed=%v", len(fc.CreatedSecrets), sc.called)
	}
}

func TestConverge_AlreadyInstalledNoChange(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	// Populate scaffold content from the real template so content
	// drift detection does not produce false positives.
	populateScaffoldContent(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com")

	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(m))

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	current := result.AlreadyCurrent()
	if len(current) != 1 {
		t.Errorf("expected 1 already current, got %d", len(current))
	}
	if len(result.Converged()) != 0 {
		t.Errorf("expected 0 converged, got %d", len(result.Converged()))
	}
}

// TestConvergeRepo_RepairsSingleComponent verifies that a repo missing
// only one thin caller gets only that thin caller added — variables,
// secrets, and other workflow files are NOT rewritten.
func TestConvergeRepo_RepairsSingleComponent(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	// Remove one thin caller to simulate partial installation.
	thinCallers := scaffold.PerRepoThinCallerPaths()
	if len(thinCallers) == 0 {
		t.Skip("no thin caller paths defined")
	}
	removedCaller := thinCallers[0]
	delete(fc.FileContents, "acme/api/"+removedCaller)

	// Set workflow content with the same ref as manifest.
	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")

	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo, got %d", len(convergedRepos))
	}

	cr := convergedRepos[0]

	// Verify that only scaffold-related actions were taken, not variable
	// rewrites. Variable actions should all be "none" since values match.
	for _, a := range cr.Actions {
		if strings.HasPrefix(a.Component, "var:") && a.Action != "none" {
			t.Errorf("expected no variable changes for fully matching vars, got %s action on %s",
				a.Action, a.Component)
		}
	}
}

func TestConverge_MixedFreshAndInstalled(t *testing.T) {
	repoNames := []string{"acme/api", "acme/web"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "web")
	// acme/api's Vertex secrets were provisioned ahead of the install.
	fc.Secrets["acme/api/"+forge.SecretGCPProjectID] = true
	fc.Secrets["acme/api/"+forge.SecretGCPWIFProvider] = true

	// Populate scaffold content from the real template.
	populateScaffoldContent(t, fc, "acme", "web", "v1.0.0", "https://mint.example.com")

	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(m))

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	installed := result.Installed()
	if len(installed) != 1 {
		t.Errorf("expected 1 installed, got %d", len(installed))
	}
	if len(installed) > 0 && installed[0].Owner+"/"+installed[0].Repo != "acme/api" {
		t.Errorf("expected acme/api to be installed, got %s/%s", installed[0].Owner, installed[0].Repo)
	}

	// acme/web should be already current (no drift).
	current := result.AlreadyCurrent()
	if len(current) != 1 {
		t.Errorf("expected 1 already current, got %d", len(current))
	}
}

func TestConverge_RefUpgradeWithoutReinstall(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	// Set workflow at old ref while manifest says v2.0.0.
	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")
	// Add thin callers with old ref too.
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflow("v1.0.0")
	}

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = "v2.0.0"

	committed := false
	commitFn := func(_ context.Context, _, _ string, files []forge.TreeFile, _ bool, _ bool) error {
		committed = true
		// Verify the commit contains workflow files but NOT variable writes.
		for _, f := range files {
			if !strings.HasSuffix(f.Path, ".yml") && !strings.HasSuffix(f.Path, ".yaml") {
				t.Errorf("unexpected non-workflow file in commit: %s", f.Path)
			}
		}
		return nil
	}

	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo, got %d", len(convergedRepos))
	}

	if !committed {
		t.Error("expected commit function to be called for ref upgrade")
	}

	// Verify ref upgrade action is present.
	var hasRefUpgrade bool
	for _, a := range convergedRepos[0].Actions {
		if a.Component == "ref" && a.Action == "upgrade" {
			hasRefUpgrade = true
		}
	}
	if !hasRefUpgrade {
		t.Error("expected ref upgrade action in converge result")
	}
}

func TestConverge_DryRunPerComponentActions(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	// Set up variable drift: old mint URL.
	fc.VariableValues["acme/api/FULLSEND_MINT_URL"] = "https://old-mint.example.com"

	// Set workflow at old ref.
	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v0.9.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflow("v0.9.0")
	}

	m := newConvergeManifest(repoNames...)

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)
	cfg.DryRun = true

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo in dry-run, got %d", len(convergedRepos))
	}

	cr := convergedRepos[0]

	// Verify per-component actions are reported.
	var hasVarAction, hasRefAction bool
	for _, a := range cr.Actions {
		if strings.HasPrefix(a.Component, "var:") && a.Action != "none" {
			hasVarAction = true
		}
		if a.Component == "ref" && a.Action == "upgrade" {
			hasRefAction = true
		}
	}

	if !hasVarAction {
		t.Error("expected variable drift action in dry-run")
	}
	if !hasRefAction {
		t.Error("expected ref upgrade action in dry-run")
	}

	// Verify no mutations were made: scaffold commit should NOT have
	// been called.
	if sc.called {
		t.Error("scaffold commit should not be called in dry-run mode")
	}
}

func TestConverge_DowngradeBlocked(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	// Currently at v2.0.0, target is v1.0.0 — this is a downgrade.
	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v2.0.0")

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = "v1.0.0"

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	// Downgrade should be blocked — the ref action should be "none"
	// with a downgrade message.
	if len(result.Results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(result.Results))
	}

	var downgradeBlocked bool
	for _, a := range result.Results[0].Actions {
		if a.Component == "ref" && a.Action == "none" && strings.Contains(a.Detail, "downgrade") {
			downgradeBlocked = true
		}
	}
	if !downgradeBlocked {
		t.Error("expected downgrade to be blocked")
	}
}

func TestConverge_InvalidConcurrency(t *testing.T) {
	m := newConvergeManifest("acme/api")
	cfg := ConvergeConfig{
		Manifest:       m,
		MaxConcurrency: 0,
	}

	_, err := Converge(context.Background(), cfg, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for invalid concurrency")
	}
	if !strings.Contains(err.Error(), "concurrency") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestConverge_VariableDriftSync(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	// Set up variable drift: wrong mint URL value.
	fc.VariableValues["acme/api/FULLSEND_MINT_URL"] = "https://old-mint.example.com"

	// Workflow at same ref — no upgrade needed.
	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflow("v1.0.0")
	}

	m := newConvergeManifest(repoNames...)

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo, got %d", len(convergedRepos))
	}

	// Verify variable was updated.
	var hasVarSync bool
	for _, a := range convergedRepos[0].Actions {
		if strings.HasPrefix(a.Component, "var:") && a.Action == "update" {
			hasVarSync = true
		}
	}
	if !hasVarSync {
		t.Error("expected variable update action for drifted mint URL")
	}

	// Verify the FakeClient's variable was updated.
	val := fc.VariableValues["acme/api/FULLSEND_MINT_URL"]
	if val != "https://mint.example.com" {
		t.Errorf("variable not updated: got %q, want %q", val, "https://mint.example.com")
	}
}

func TestConverge_FreshInstallWritesDefaultAppSet(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	m := newConvergeManifest(repoNames...)

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	if _, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress); err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	if got := fc.VariableValues["acme/api/FULLSEND_APP_SET"]; got != appsetup.DefaultAppSet {
		t.Errorf("FULLSEND_APP_SET = %q, want built-in default %q", got, appsetup.DefaultAppSet)
	}
}

func TestConverge_FreshInstallWritesManifestAppSet(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	m := newConvergeManifest(repoNames...)
	m.GitHub.AppSet = "custom-set"

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	if _, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress); err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	if got := fc.VariableValues["acme/api/FULLSEND_APP_SET"]; got != "custom-set" {
		t.Errorf("FULLSEND_APP_SET = %q, want %q", got, "custom-set")
	}
}

// TestConverge_PreservesCustomAppSetWhenNotExplicit verifies that a rerun over a
// repo with a custom FULLSEND_APP_SET does NOT revert it to the built-in default
// when the manifest does not specify app_set (preserve semantics).
func TestConverge_PreservesCustomAppSetWhenNotExplicit(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")
	fc.VariableValues["acme/api/FULLSEND_APP_SET"] = "custom-set"

	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflow("v1.0.0")
	}

	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	if _, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress); err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	if got := fc.VariableValues["acme/api/FULLSEND_APP_SET"]; got != "custom-set" {
		t.Errorf("custom FULLSEND_APP_SET not preserved: got %q, want %q", got, "custom-set")
	}
}

// TestConverge_RejectsMalformedExistingAppSet verifies that a malformed
// FULLSEND_APP_SET value already on the repo (e.g. written outside of
// fullsend's validated CLI/manifest paths) is not preserved as-is: it fails
// appsetup.ValidateAppSet and so resolveConvergeAppSet falls back to the
// built-in default instead of passing the unvalidated value through to
// review-app slug resolution.
func TestConverge_RejectsMalformedExistingAppSet(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")
	fc.VariableValues["acme/api/FULLSEND_APP_SET"] = "not valid!/app set"

	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflow("v1.0.0")
	}

	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	if _, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress); err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	if got := fc.VariableValues["acme/api/FULLSEND_APP_SET"]; got != appsetup.DefaultAppSet {
		t.Errorf("malformed FULLSEND_APP_SET was not rejected: got %q, want built-in default %q", got, appsetup.DefaultAppSet)
	}
}

// TestConverge_RepairsAppSetDriftWhenExplicit verifies that when the manifest
// explicitly sets app_set, a drifted repo variable is repaired to the manifest
// value.
func TestConverge_RepairsAppSetDriftWhenExplicit(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")
	fc.VariableValues["acme/api/FULLSEND_APP_SET"] = "stale-set"

	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflow("v1.0.0")
	}

	m := newConvergeManifest(repoNames...)
	m.GitHub.AppSet = "custom-set"
	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo, got %d", len(convergedRepos))
	}
	if got := fc.VariableValues["acme/api/FULLSEND_APP_SET"]; got != "custom-set" {
		t.Errorf("drift not repaired: got %q, want %q", got, "custom-set")
	}
}

// TestConverge_RepairsMissingAppSetOnOldInstall verifies that a repo installed
// before FULLSEND_APP_SET existed gets the built-in default written on rerun,
// even when the manifest does not specify app_set.
func TestConverge_RepairsMissingAppSetOnOldInstall(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")
	delete(fc.VariableValues, "acme/api/FULLSEND_APP_SET")

	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflow("v1.0.0")
	}

	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	if _, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress); err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	if got := fc.VariableValues["acme/api/FULLSEND_APP_SET"]; got != appsetup.DefaultAppSet {
		t.Errorf("missing FULLSEND_APP_SET not repaired: got %q, want %q", got, appsetup.DefaultAppSet)
	}
}

// TestConverge_PerRepoReviewClientIDTracksAppSet verifies that
// FULLSEND_REVIEW_CLIENT_ID is resolved per-repo against each repo's
// effective app set, rather than the run-wide default seeded by the caller.
// Two repos with distinct per-repo app_set overrides must each receive the
// review client ID of their own "{app_set}-review" app.
func TestConverge_PerRepoReviewClientIDTracksAppSet(t *testing.T) {
	repoNames := []string{"acme/api", "acme/web"}
	fc := newFakeClientForBatch(repoNames...)
	fc.AppClientIDs = map[string]string{
		"team-a-review": "Iv23liTEAMA",
		"team-b-review": "Iv23liTEAMB",
	}

	m := newConvergeManifest(repoNames...)
	m.GitHub.Repos[0].AppSet = "team-a"
	m.GitHub.Repos[1].AppSet = "team-b"

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)
	// Caller pre-resolved the default app set's review app; per-repo
	// overrides must override this, not inherit it.
	cfg.ReviewAppClientID = "Iv23liDEFAULT"
	cfg.ReviewAppClientIDAppSet = appsetup.DefaultAppSet

	if _, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress); err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	if got := fc.VariableValues["acme/api/FULLSEND_REVIEW_CLIENT_ID"]; got != "Iv23liTEAMA" {
		t.Errorf("acme/api FULLSEND_REVIEW_CLIENT_ID = %q, want %q", got, "Iv23liTEAMA")
	}
	if got := fc.VariableValues["acme/web/FULLSEND_REVIEW_CLIENT_ID"]; got != "Iv23liTEAMB" {
		t.Errorf("acme/web FULLSEND_REVIEW_CLIENT_ID = %q, want %q", got, "Iv23liTEAMB")
	}
}

func TestConverge_EmptyRepoFilter(t *testing.T) {
	m := newConvergeManifest("acme/api")
	cfg := convergeCfgWithDefaults(m)
	cfg.RepoFilter = []string{"nonexistent/repo"}

	fc := newFakeClientForBatch("acme/api")
	_, err := Converge(context.Background(), cfg, newTestClientFactory(fc), nil, noopProgress)
	if err == nil {
		t.Fatal("expected error when filter matches nothing")
	}
	if !strings.Contains(err.Error(), "matched no manifest entries") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestConverge_UnderivableProjectNumberFailsBeforeWrites(t *testing.T) {
	m := newConvergeManifest("acme/api")
	cfg := ConvergeConfig{
		Manifest:         m,
		MaxConcurrency:   4,
		InferenceProject: "test-project",
		// No project number, WIF provider, or resolver to derive one.
	}

	fc := newFakeClientForBatch("acme/api")
	_, err := Converge(context.Background(), cfg, newTestClientFactory(fc), nil, noopProgress)
	if err == nil {
		t.Fatal("expected error when the project number cannot be derived")
	}
	if !strings.Contains(err.Error(), "cannot derive the project number") || !strings.Contains(err.Error(), "--vertex-wif-provider") {
		t.Errorf("unexpected error: %v", err)
	}
	if len(fc.CreatedSecrets) != 0 || len(fc.Variables) != 0 {
		t.Errorf("expected no writes, got secrets=%v vars=%v", fc.CreatedSecrets, fc.Variables)
	}
}

func TestConverge_ExistingSecretsSkipInference(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	// Set existing GCP secrets but no workflow/variables (partial state).
	fc.Secrets["acme/api/FULLSEND_GCP_PROJECT_ID"] = true
	fc.Secrets["acme/api/FULLSEND_GCP_WIF_PROVIDER"] = true
	fc.VariableValues["acme/api/FULLSEND_GCP_REGION"] = "us-central1"

	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}
	cfg := ConvergeConfig{
		Manifest:       m,
		MaxConcurrency: 4,
		Direct:         true,
		// No inference flags — should work because secrets already exist.
	}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	// Secrets exist but the workflow is not on the default branch, so
	// this is still a fresh install (ReuseSecrets skips rewriting them).
	installed := result.Installed()
	if len(installed) != 1 {
		t.Errorf("expected 1 installed (secrets exist, workflow missing), got installed=%d converged=%d",
			len(installed), len(result.Converged()))
	}
	if len(result.Failed()) != 0 {
		for _, f := range result.Failed() {
			t.Errorf("unexpected failure: %s/%s: %v", f.Owner, f.Repo, f.Error)
		}
	}
}

func TestConverge_ForceDowngrade(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	// Currently at v2.0.0, target is v1.0.0 — downgrade.
	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v2.0.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflow("v2.0.0")
	}

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = "v1.0.0"

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)
	cfg.Force = true

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo (force downgrade), got %d", len(convergedRepos))
	}

	var hasRefUpgrade bool
	for _, a := range convergedRepos[0].Actions {
		if a.Component == "ref" && a.Action == "upgrade" {
			hasRefUpgrade = true
		}
	}
	if !hasRefUpgrade {
		t.Error("expected ref upgrade action when --force is set")
	}
}

func TestConverge_CommitErrorSurfacesAsFailure(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	// Set workflow at old ref to trigger a ref upgrade.
	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflow("v1.0.0")
	}

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = "v2.0.0"

	// commitFn always fails.
	errCommitFn := func(_ context.Context, _, _ string, _ []forge.TreeFile, _ bool, _ bool) error {
		return fmt.Errorf("permission denied")
	}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), errCommitFn, noopProgress)
	if err != nil {
		t.Fatalf("Converge() batch error: %v", err)
	}

	// The repo should be reported as failed, not converged.
	failed := result.Failed()
	if len(failed) != 1 {
		t.Fatalf("expected 1 failed repo, got %d", len(failed))
	}
	if !strings.Contains(failed[0].Error.Error(), "permission denied") {
		t.Errorf("expected 'permission denied' in error, got: %v", failed[0].Error)
	}
	// Should NOT appear in the converged list.
	if len(result.Converged()) != 0 {
		t.Errorf("expected 0 converged repos when commit fails, got %d", len(result.Converged()))
	}
}

func TestConverge_VariableUpdateErrorSurfacesAsFailure(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	// Set up variable drift so convergeVariables tries to update.
	fc.VariableValues["acme/api/FULLSEND_MINT_URL"] = "https://old-mint.example.com"

	// Workflow at same ref — no upgrade needed.
	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflow("v1.0.0")
	}

	// Inject error on variable update.
	fc.Errors = map[string]error{
		"CreateOrUpdateRepoVariable": fmt.Errorf("rate limited"),
	}

	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() batch error: %v", err)
	}

	// The repo should be reported as failed.
	failed := result.Failed()
	if len(failed) != 1 {
		t.Fatalf("expected 1 failed repo, got %d", len(failed))
	}
	if !strings.Contains(failed[0].Error.Error(), "rate limited") {
		t.Errorf("expected 'rate limited' in error, got: %v", failed[0].Error)
	}
}

func TestConverge_NoRefConfigured(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = ""

	sc := &fakeScaffoldCommit{}
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(m))

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	current := result.AlreadyCurrent()
	if len(current) != 1 {
		t.Errorf("expected 1 already current (no ref to upgrade), got %d", len(current))
	}
}

func TestConverge_DryRunNoRefChange(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	// Populate scaffold content from the real template.
	populateScaffoldContent(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com")

	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(m))
	cfg.DryRun = true

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	current := result.AlreadyCurrent()
	if len(current) != 1 {
		t.Errorf("expected 1 already current in dry-run with no change, got %d", len(current))
	}
}

func TestConverge_DryRunFreshInstall(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	m := newConvergeManifest(repoNames...)

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)
	cfg.DryRun = true

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	installed := result.Installed()
	if len(installed) != 1 {
		t.Errorf("expected 1 installed (dry-run), got %d", len(installed))
	}
	if sc.called {
		t.Error("scaffold commit should not be called in dry-run mode")
	}
}

func TestConverge_ScaffoldDryRunRepair(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	thinCallers := scaffold.PerRepoThinCallerPaths()
	if len(thinCallers) == 0 {
		t.Skip("no thin caller paths defined")
	}
	delete(fc.FileContents, "acme/api/"+thinCallers[0])

	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")

	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)
	cfg.DryRun = true

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo in dry-run scaffold repair, got %d", len(convergedRepos))
	}

	var hasAdd bool
	for _, a := range convergedRepos[0].Actions {
		if a.Action == "add" {
			hasAdd = true
		}
	}
	if !hasAdd {
		t.Error("expected add action for missing thin caller in dry-run")
	}
	if sc.called {
		t.Error("scaffold commit should not be called in dry-run mode")
	}
}

func TestConverge_PartialSecretState(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	// One secret present, one missing — convergence repairs the missing one.
	fc.Secrets["acme/api/FULLSEND_GCP_PROJECT_ID"] = true

	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() batch error: %v", err)
	}

	// One secret exists but the workflow is not on the default branch,
	// so this is still a fresh install. The supplied values replace both
	// Vertex secrets.
	installed := result.Installed()
	if len(installed) != 1 {
		t.Fatalf("expected 1 installed (partial secret, workflow missing), got installed=%d converged=%d",
			len(installed), len(result.Converged()))
	}
	if len(result.Failed()) != 0 {
		for _, f := range result.Failed() {
			t.Errorf("unexpected failure: %s/%s: %v", f.Owner, f.Repo, f.Error)
		}
	}
	if !fc.Secrets["acme/api/FULLSEND_GCP_WIF_PROVIDER"] {
		t.Error("expected Install to write missing FULLSEND_GCP_WIF_PROVIDER secret")
	}
	// Supplied values replace the managed credentials, including the
	// already-present secret, so the pair is consistent.
	rewritten := false
	for _, rec := range fc.CreatedSecrets {
		if rec.Owner == "acme" && rec.Repo == "api" && rec.Name == "FULLSEND_GCP_PROJECT_ID" && rec.Value == "test-inference" {
			rewritten = true
		}
	}
	if !rewritten {
		t.Error("expected supplied --vertex-project to replace FULLSEND_GCP_PROJECT_ID")
	}
}

func TestConverge_VariableDriftWithScaffoldMatch(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	fc.VariableValues["acme/api/FULLSEND_MINT_URL"] = "https://old-mint.example.com"
	// Populate scaffold content from the real template so only
	// variable drift is detected.
	populateScaffoldContent(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com")

	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo, got %d", len(convergedRepos))
	}

	if sc.called {
		t.Error("scaffold commit should not be called when only variables drifted")
	}
}

func TestConverge_FailedAndConvergedMutuallyExclusive(t *testing.T) {
	br := &ConvergeBatchResult{
		Results: []ConvergeResult{
			{Owner: "a", Repo: "1", Installed: true},
			{Owner: "a", Repo: "2", Converged: true},
			{Owner: "a", Repo: "3", AlreadyCurrent: true},
			{Owner: "a", Repo: "4", Error: fmt.Errorf("failed")},
		},
	}

	convergedSet := make(map[string]bool)
	for _, r := range br.Converged() {
		convergedSet[r.Owner+"/"+r.Repo] = true
	}
	for _, r := range br.Failed() {
		key := r.Owner + "/" + r.Repo
		if convergedSet[key] {
			t.Errorf("repo %s appears in both Converged() and Failed()", key)
		}
	}
}

func TestConverge_NilProgress(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), nil)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Results) == 0 {
		t.Error("expected at least 1 result")
	}
}

func TestConverge_DefaultRoles(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}

	cfg := ConvergeConfig{
		Manifest:               m,
		MaxConcurrency:         4,
		Direct:                 true,
		InferenceProject:       "test-inference",
		InferenceProjectNumber: "123456789",
	}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	installed := result.Installed()
	if len(installed) != 1 {
		t.Errorf("expected 1 installed with default roles, got %d", len(installed))
	}
}

func TestResolveTargetRef(t *testing.T) {
	t.Run("empty ref uses upstream", func(t *testing.T) {
		rr := resolveTargetRef(context.Background(), "", "abc123", "v1.0.0", nil)
		if rr.ref != "abc123" {
			t.Errorf("ref = %q, want %q", rr.ref, "abc123")
		}
		if rr.tag != "v1.0.0" {
			t.Errorf("tag = %q, want %q", rr.tag, "v1.0.0")
		}
		if rr.manifestRef != "" {
			t.Errorf("manifestRef = %q, want empty", rr.manifestRef)
		}
	})

	t.Run("manifest ref set", func(t *testing.T) {
		rr := resolveTargetRef(context.Background(), "v2.0.0", "", "v1.0.0", nil)
		if rr.ref != "v2.0.0" {
			t.Errorf("ref = %q, want %q", rr.ref, "v2.0.0")
		}
		if rr.tag != "v2.0.0" {
			t.Errorf("tag = %q, want %q", rr.tag, "v2.0.0")
		}
		if rr.manifestRef != "v2.0.0" {
			t.Errorf("manifestRef = %q, want %q", rr.manifestRef, "v2.0.0")
		}
	})

	t.Run("both empty", func(t *testing.T) {
		rr := resolveTargetRef(context.Background(), "", "", "v1.0.0", nil)
		if rr.ref != "" {
			t.Errorf("ref = %q, want empty", rr.ref)
		}
	})

	t.Run("branch ref not SHA-pinned", func(t *testing.T) {
		// When fullsendRef is a branch name (not semver), the ref
		// should be used as-is — not resolved to a SHA. Resolving
		// branch refs creates a non-idempotent convergence loop
		// because each commit shifts the branch HEAD. See #6553.
		sha := "abc123def456789012345678901234567890abcd"
		fc := forge.NewFakeClient()
		fc.Refs["fullsend-ai/fullsend/heads/main"] = sha
		resolver := NewRefResolver(fc)

		rr := resolveTargetRef(context.Background(), "main", "", "", resolver)
		if rr.ref != "main" {
			t.Errorf("ref = %q, want %q (branch should not be SHA-pinned)", rr.ref, "main")
		}
		if rr.tag != "" {
			t.Errorf("tag = %q, want empty (branch refs have no tag annotation)", rr.tag)
		}
		if rr.manifestRef != "main" {
			t.Errorf("manifestRef = %q, want %q", rr.manifestRef, "main")
		}
	})

	t.Run("manifest ref matches release default tag", func(t *testing.T) {
		// After a successful unpinned install, runReposInstall writes the
		// resolved release-default ref back into the manifest as
		// gitlab.fullsend_ref (see TestGitLabOnlyReleaseDefaultRefDoesNotRequireClient).
		// A subsequent run must not treat that generated baseline as an
		// explicit pin requiring a remote fetch/upstream client: it
		// should resolve exactly as the unpinned branch does.
		rr := resolveTargetRef(context.Background(), "v1.0.0", "abc123", "v1.0.0", nil)
		if rr.ref != "abc123" {
			t.Errorf("ref = %q, want %q (matching baseline should resolve like unpinned)", rr.ref, "abc123")
		}
		if rr.tag != "v1.0.0" {
			t.Errorf("tag = %q, want %q", rr.tag, "v1.0.0")
		}
		if rr.manifestRef != "" {
			t.Errorf("manifestRef = %q, want empty (not an explicit pin)", rr.manifestRef)
		}
	})

	t.Run("manifest ref matches release default ref", func(t *testing.T) {
		rr := resolveTargetRef(context.Background(), "abc123", "abc123", "v1.0.0", nil)
		if rr.manifestRef != "" {
			t.Errorf("manifestRef = %q, want empty (not an explicit pin)", rr.manifestRef)
		}
		if rr.tag != "" {
			t.Errorf("tag = %q, want empty (a SHA pin carries no release tag)", rr.tag)
		}
	})

	t.Run("SHA pin renders the same runner image under every CLI", func(t *testing.T) {
		// The same manifest SHA must resolve to the same runner image
		// whether the running CLI is the release that owns the SHA or a
		// different one that treats it as an explicit pin.
		const sha = "abc123def456789012345678901234567890abcd"
		matching := resolveTargetRef(context.Background(), sha, sha, "v1.0.0", nil)
		other := resolveTargetRef(context.Background(), sha, "other456", "v2.0.0", nil)
		got := scaffold.ResolveRunnerImageTag(matching.ref, matching.tag)
		// The remote renderer resolves from (resolved SHA, manifest ref).
		want := scaffold.ResolveRunnerImageTag(other.ref, other.manifestRef)
		if got != want {
			t.Errorf("matching CLI runner image tag = %q, other CLI = %q; want identical", got, want)
		}
		if got != scaffold.RunnerImageDevTag {
			t.Errorf("SHA pin runner image tag = %q, want %q", got, scaffold.RunnerImageDevTag)
		}
	})

	t.Run("semver ref SHA-pinned via resolver", func(t *testing.T) {
		// Semver tags should still be resolved to SHA for pinning.
		sha := "abc123def456789012345678901234567890abcd"
		fc := forge.NewFakeClient()
		fc.Refs["fullsend-ai/fullsend/tags/v2.0.0"] = sha
		resolver := NewRefResolver(fc)

		rr := resolveTargetRef(context.Background(), "v2.0.0", "", "", resolver)
		if rr.ref != sha {
			t.Errorf("ref = %q, want %q (semver tag should be SHA-pinned)", rr.ref, sha)
		}
		if rr.tag != "v2.0.0" {
			t.Errorf("tag = %q, want %q", rr.tag, "v2.0.0")
		}
		if rr.manifestRef != "v2.0.0" {
			t.Errorf("manifestRef = %q, want %q", rr.manifestRef, "v2.0.0")
		}
	})
}

func TestConverge_RefUpgradeWithThinCallers(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflow("v1.0.0")
	}

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = "v2.0.0"

	var committedFiles []forge.TreeFile
	commitFn := func(_ context.Context, _, _ string, files []forge.TreeFile, _ bool, _ bool) error {
		committedFiles = files
		return nil
	}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo, got %d", len(convergedRepos))
	}

	// Both the main workflow and thin callers should be updated.
	if len(committedFiles) < 2 {
		t.Errorf("expected at least 2 files committed (workflow + thin callers), got %d", len(committedFiles))
	}
}

// TestConverge_RefUpgradeDeliversFullShimTemplate covers #9714: a ref
// upgrade of a shim whose template also changed (pull_request_target →
// pull_request) must deliver the full template at the new pin in one
// pass, not a pin-only rewrite that leaves content drift for a second run.
// The dry run must report the same shim repair.
func TestConverge_RefUpgradeDeliversFullShimTemplate(t *testing.T) {
	const shimPath = ".github/workflows/fullsend.yaml"
	// v2.0.0 resolves to this SHA, so the content-drift template renders
	// "<sha>  # v2.0.0" while the installed plain-tag pin must stay a plain
	// tag (withQueuedPin).
	const targetSHA = "2222222222222222222222222222222222222222"
	setupAt := func(t *testing.T, serveTemplates bool, installedShim string) *forge.FakeClient {
		t.Helper()
		fc := newFakeClientForBatch("acme/api")
		markFullyInstalled(fc, "acme", "api")
		populateScaffoldContent(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com")
		shim := string(fc.FileContents["acme/api/"+shimPath])
		oldShim := strings.Replace(shim, "\n  pull_request:\n", "\n  pull_request_target:\n", 1)
		if oldShim == shim {
			t.Fatal("shim template has no pull_request trigger to rewrite")
		}
		if installedShim != shimPath {
			delete(fc.FileContents, "acme/api/"+shimPath)
		}
		fc.FileContents["acme/api/"+installedShim] = []byte(oldShim)
		fc.Refs[shimOwner+"/"+shimRepo+"/tags/v2.0.0"] = targetSHA
		if serveTemplates {
			// Serve the templates at the target ref, as the upstream repo
			// does, so content drift renders them instead of falling back
			// to the embedded templates.
			raw, err := scaffold.FullsendRepoFile("templates/shim-per-repo.yaml")
			if err != nil {
				t.Fatal(err)
			}
			// A marker the embedded template lacks proves the committed
			// shim is the target ref's template.
			raw = append([]byte("# served-at-v2.0.0\n"), raw...)
			fc.FileContentsRef[shimOwner+"/"+shimRepo+"/"+scaffoldGitHubShimPath+"@v2.0.0"] = raw
			for _, tc := range scaffold.PerRepoThinCallerPaths() {
				raw, err := scaffold.FullsendRepoFile(tc)
				if err != nil {
					t.Fatal(err)
				}
				fc.FileContentsRef[shimOwner+"/"+shimRepo+"/internal/scaffold/fullsend-repo/"+tc+"@v2.0.0"] = raw
			}
		}
		return fc
	}
	setup := func(t *testing.T, serveTemplates bool) *forge.FakeClient {
		t.Helper()
		return setupAt(t, serveTemplates, shimPath)
	}
	manifest := func() *Manifest {
		m := newConvergeManifest("acme/api")
		m.GitHub.FullsendRef = "v2.0.0"
		return m
	}

	t.Run("live", func(t *testing.T) {
		fc := setup(t, true)
		var committed []forge.TreeFile
		commitFn := func(_ context.Context, _, _ string, files []forge.TreeFile, _ bool, _ bool) error {
			committed = files
			return nil
		}
		cfg := withoutInferenceInputs(convergeCfgWithDefaults(manifest()))
		if _, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, noopProgress); err != nil {
			t.Fatalf("Converge() error: %v", err)
		}

		var shims []forge.TreeFile
		for _, f := range committed {
			if slices.Contains(GitHubForgeConfig().WorkflowPaths, f.Path) {
				shims = append(shims, f)
			}
		}
		if len(shims) != 1 {
			t.Fatalf("committed %d shim files, want exactly 1", len(shims))
		}
		got := string(shims[0].Content)
		if strings.Contains(got, "pull_request_target:") || !strings.Contains(got, "\n  pull_request:\n") {
			t.Errorf("committed shim does not use the pull_request trigger:\n%s", got)
		}
		if ref := extractWorkflowRef(shims[0].Content, GitHubForgeConfig()); ref != "v2.0.0" {
			t.Errorf("committed shim ref = %q, want the plain tag v2.0.0 (pin style kept)", ref)
		}
		if !strings.Contains(got, "# served-at-v2.0.0") {
			t.Errorf("committed shim is not the template served at v2.0.0:\n%s", got)
		}
		if strings.Contains(got, targetSHA) {
			t.Errorf("committed shim carries the resolved SHA; the plain-tag pin style must be kept:\n%s", got)
		}

		// The commit leaves no shim content drift for a second run.
		fc.FileContents["acme/api/"+shims[0].Path] = shims[0].Content
		served, err := FetchRemoteScaffold(context.Background(), fc, "v2.0.0", targetSHA, ForgeGitHub, nil, nil, nil, false)
		if err != nil {
			t.Fatalf("FetchRemoteScaffold: %v", err)
		}
		expected, err := BuildScaffoldFiles(InstallConfig{
			Owner: "acme", Repo: "api", Forge: ForgeGitHub,
			Roles: []string{"triage"}, MintURL: "https://mint.example.com",
			UpstreamRef: "v2.0.0", UpstreamTag: "v2.0.0",
			ManagedConfig:         emptyManagedOverlay(t),
			PrebuiltScaffoldFiles: served,
		})
		if err != nil {
			t.Fatalf("BuildScaffoldFiles: %v", err)
		}
		drifted, err := CheckFileContentDrift(context.Background(), fc, "acme", "api",
			GitHubForgeConfig(), ForgeGitHub, expected)
		if err != nil {
			t.Fatalf("CheckFileContentDrift: %v", err)
		}
		for _, d := range drifted {
			if d.InstalledPath == shims[0].Path {
				t.Errorf("shim %s still drifts after one converge pass", d.InstalledPath)
			}
		}
	})

	for _, installed := range GitHubForgeConfig().WorkflowPaths {
		t.Run("template fetch failure keeps the pin-only rewrite at "+installed, func(t *testing.T) {
			testRefUpgradeFetchFailure(t, setupAt(t, false, installed), manifest())
		})
		t.Run("dry-run after a template fetch failure reports no shim repair at "+installed, func(t *testing.T) {
			fc := setupAt(t, false, installed)
			cfg := withoutInferenceInputs(convergeCfgWithDefaults(manifest()))
			cfg.DryRun = true
			result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
			if err != nil {
				t.Fatalf("Converge() error: %v", err)
			}
			for _, a := range result.Results[0].Actions {
				if slices.Contains(GitHubForgeConfig().WorkflowPaths, a.Component) && a.Action == "update" {
					t.Errorf("dry run reports a shim repair the live run would not deliver: %+v", a)
				}
			}
		})
	}

	t.Run("template fetch failure keeps the pin-only rewrite", func(t *testing.T) {
		fc := setup(t, false)
		var committed []forge.TreeFile
		commitFn := func(_ context.Context, _, _ string, files []forge.TreeFile, _ bool, _ bool) error {
			committed = files
			return nil
		}
		var notes []string
		progress := func(_, _, msg string) { notes = append(notes, msg) }
		cfg := withoutInferenceInputs(convergeCfgWithDefaults(manifest()))
		if _, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, progress); err != nil {
			t.Fatalf("Converge() error: %v", err)
		}
		var shims []forge.TreeFile
		for _, f := range committed {
			if slices.Contains(GitHubForgeConfig().WorkflowPaths, f.Path) {
				shims = append(shims, f)
			}
		}
		if len(shims) != 1 {
			t.Fatalf("committed %d shim files, want exactly 1", len(shims))
		}
		got := string(shims[0].Content)
		if !strings.Contains(got, "pull_request_target:") {
			t.Errorf("embedded templates must not replace the shim after a failed fetch:\n%s", got)
		}
		if ref := extractWorkflowRef(shims[0].Content, GitHubForgeConfig()); ref != "v2.0.0" {
			t.Errorf("committed shim ref = %q, want v2.0.0", ref)
		}
		if !slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, "delivering the pin upgrade only") }) {
			t.Errorf("no progress note about the pin-only fallback; notes: %q", notes)
		}
	})

	t.Run("dry-run", func(t *testing.T) {
		fc := setup(t, true)
		sc := &fakeScaffoldCommit{}
		cfg := withoutInferenceInputs(convergeCfgWithDefaults(manifest()))
		cfg.DryRun = true
		result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
		if err != nil {
			t.Fatalf("Converge() error: %v", err)
		}
		if len(result.Results) != 1 {
			t.Fatalf("expected 1 result, got %d", len(result.Results))
		}
		var refUpgrade, shimRepair bool
		for _, a := range result.Results[0].Actions {
			if a.Component == "ref" && a.Action == "upgrade" {
				refUpgrade = true
			}
			if a.Component == shimPath && a.Action == "update" {
				shimRepair = true
			}
		}
		if !refUpgrade || !shimRepair {
			t.Errorf("dry run actions: ref upgrade=%v, shim repair=%v; want both", refUpgrade, shimRepair)
		}
	})
}

func TestSupersedePinOnlyRefFiles(t *testing.T) {
	queued := []forge.TreeFile{
		{Path: ".github/workflows/fullsend.yml", Content: []byte("pin-only shim"), Mode: "100644"},
		{Path: ".github/workflows/prioritize.yml", Content: []byte("pin-only caller"), Mode: "100644"},
		{Path: ".github/workflows/repaired.yml", Content: []byte("repair"), Mode: "100644"},
	}
	pinOnly := map[string]bool{queued[0].Path: true, queued[1].Path: true}
	drift := []forge.TreeFile{
		{Path: ".github/workflows/fullsend.yaml", Content: []byte("full shim"), Mode: "100644"},
		{Path: ".github/workflows/prioritize.yml", Content: []byte("full caller"), Mode: "100644"},
		{Path: ".fullsend/other.yaml", Content: []byte("other"), Mode: "100644"},
	}

	got := supersedePinOnlyRefFiles(slices.Clone(queued), drift, pinOnly, GitHubForgeConfig())
	want := []forge.TreeFile{
		{Path: ".github/workflows/fullsend.yml", Content: []byte("full shim"), Mode: "100644"},
		{Path: ".github/workflows/prioritize.yml", Content: []byte("full caller"), Mode: "100644"},
		{Path: ".github/workflows/repaired.yml", Content: []byte("repair"), Mode: "100644"},
		{Path: ".fullsend/other.yaml", Content: []byte("other"), Mode: "100644"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d files, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i].Path != want[i].Path || string(got[i].Content) != string(want[i].Content) {
			t.Errorf("file %d = %s %q, want %s %q", i, got[i].Path, got[i].Content, want[i].Path, want[i].Content)
		}
	}

	// Without pin-only paths every repair is appended.
	if got := supersedePinOnlyRefFiles(slices.Clone(queued), drift, nil, GitHubForgeConfig()); len(got) != len(queued)+len(drift) {
		t.Errorf("nil pinOnly: got %d files, want %d", len(got), len(queued)+len(drift))
	}
}

// TestSupersedePinOnlyRefFiles_KeepsPinStyle checks that a superseding
// template keeps the pin the ref upgrade wrote. The drift template renders
// a semver target as "<sha>  # tag"; a repository pinned to a plain tag
// must keep the plain tag (#9714).
func TestSupersedePinOnlyRefFiles_KeepsPinStyle(t *testing.T) {
	const shim = ".github/workflows/fullsend.yaml"
	const prefix = "    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@"
	cases := []struct{ name, queuedPin, wantPin string }{
		{"plain tag", "v2.0.0", "v2.0.0"},
		{"sha with tag comment", "abc1234567890abc1234567890abc1234567890a  # v2.0.0", "abc1234567890abc1234567890abc1234567890a  # v2.0.0"},
		{"branch", "main", "main"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			queued := []forge.TreeFile{{Path: shim, Content: []byte("on:\n  pull_request_target:\n" + prefix + tc.queuedPin + "\n"), Mode: "100644"}}
			drift := []forge.TreeFile{{Path: shim, Content: []byte("on:\n  pull_request:\n" + prefix + "fffffffffffffffffffffffffffffffffffffff0  # v2.0.0\n"), Mode: "100644"}}
			got := supersedePinOnlyRefFiles(queued, drift, map[string]bool{shim: true}, GitHubForgeConfig())
			if len(got) != 1 {
				t.Fatalf("got %d files, want 1", len(got))
			}
			want := "on:\n  pull_request:\n" + prefix + tc.wantPin + "\n"
			if string(got[0].Content) != want {
				t.Errorf("content = %q, want %q", got[0].Content, want)
			}
		})
	}
}

// testRefUpgradeFetchFailure runs a live converge whose template fetch at
// the target ref fails and checks that the committed shim keeps the
// pull_request_target body (no embedded template) at the new pin.
func testRefUpgradeFetchFailure(t *testing.T, fc *forge.FakeClient, m *Manifest) {
	t.Helper()
	// The fork PR stub is managed by content drift and has no pin to rewrite.
	const stub = "acme/api/" + scaffold.ForkPRStubPath
	require.NotEmpty(t, fc.FileContents[stub])
	fc.FileContents[stub] = append(fc.FileContents[stub], []byte("\n# stale stub\n")...)
	var committed []forge.TreeFile
	commitFn := func(_ context.Context, _, _ string, files []forge.TreeFile, _ bool, _ bool) error {
		committed = files
		return nil
	}
	var notes []string
	progress := func(_, _, msg string) { notes = append(notes, msg) }
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(m))
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, progress)
	require.NoError(t, err)
	require.Empty(t, result.Failed())
	var shims []forge.TreeFile
	for _, f := range committed {
		require.NotEqual(t, scaffold.ForkPRStubPath, f.Path, "defer stub repair while the pinned template is unavailable")
		fc.FileContents["acme/api/"+f.Path] = f.Content
		if slices.Contains(GitHubForgeConfig().WorkflowPaths, f.Path) {
			shims = append(shims, f)
		}
	}
	if len(shims) != 1 {
		t.Fatalf("committed %d shim files, want exactly 1", len(shims))
	}
	if got := string(shims[0].Content); !strings.Contains(got, "pull_request_target:") {
		t.Errorf("embedded templates must not replace the shim after a failed fetch:\n%s", got)
	}
	if ref := extractWorkflowRef(shims[0].Content, GitHubForgeConfig()); ref != "v2.0.0" {
		t.Errorf("committed shim ref = %q, want v2.0.0", ref)
	}
	if !slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, "delivering the pin upgrade only") }) {
		t.Errorf("no progress note about the pin-only fallback; notes: %q", notes)
	}

	// After access returns, the next run must repair from the selected ref.
	serveGitHubScaffold(fc, shimOwner+"/"+shimRepo, "v2.0.0")
	key := shimOwner + "/" + shimRepo + "/" + scaffoldGitHubForkPRStubPath + "@v2.0.0"
	fc.FileContentsRef[key] = append(fc.FileContentsRef[key], []byte("\n# pinned stub\n")...)
	committed = nil
	result, err = Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, progress)
	require.NoError(t, err)
	require.Empty(t, result.Failed())
	i := slices.IndexFunc(committed, func(f forge.TreeFile) bool { return f.Path == scaffold.ForkPRStubPath })
	require.GreaterOrEqual(t, i, 0, "expected the deferred stub repair")
	assert.Contains(t, string(committed[i].Content), "# pinned stub")
	assert.NotContains(t, string(committed[i].Content), "# stale stub")
}

func TestWithQueuedPin_NoPin(t *testing.T) {
	full := []byte("uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@abc  # v2.0.0\n")
	if got := withQueuedPin(full, []byte("no pin here\n"), GitHubForgeConfig()); string(got) != string(full) {
		t.Errorf("queued without a pin: got %q, want full unchanged", got)
	}
	if got := withQueuedPin(full, full, ForgeConfig{}); string(got) != string(full) {
		t.Errorf("no ShimRefPattern: got %q, want full unchanged", got)
	}
	noGroup := ForgeConfig{ShimRefPattern: regexp.MustCompile(`@v[0-9.]+`)}
	if got := withQueuedPin(full, []byte("x@v2.0.0\n"), noGroup); string(got) != string(full) {
		t.Errorf("pattern without a capture group: got %q, want full unchanged", got)
	}
}

// A newer embedded shim writes fs:fix:no-fix. A pinned dispatch may
// still require fullsend-no-fix, so a failed fetch must never install
// the embedded stop handler or report it as the expected baseline.
func TestPinnedGitHubShimUnavailable(t *testing.T) {
	const pin = "v1.0.0"
	for _, scenario := range []string{"install", "repair", "drift"} {
		t.Run(scenario, func(t *testing.T) {
			fc := newFakeClientForBatch("acme/api")
			cfg := convergeCfgWithDefaults(newConvergeManifest("acme/api"))
			delete(fc.FileContentsRef, shimOwner+"/"+shimRepo+"/"+scaffoldGitHubShimPath+"@"+pin)
			if scenario != "install" {
				cfg = withoutInferenceInputs(cfg)
				markFullyInstalled(fc, "acme", "api")
				populateScaffoldContent(t, fc, "acme", "api", pin, cfg.Manifest.GitHub.MintURL)
				path := "acme/api/.github/workflows/fullsend.yaml"
				if scenario == "repair" {
					delete(fc.FileContents, "acme/api/"+scaffold.PerRepoThinCallerPaths()[0])
				} else {
					fc.FileContents[path] = []byte(strings.ReplaceAll(string(fc.FileContents[path]), "fs:fix:no-fix", "fullsend-no-fix"))
				}
			}

			sc := &spyScaffoldCommit{}
			result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
			require.NoError(t, err)
			require.Len(t, result.Failed(), 1)
			assert.ErrorContains(t, result.Failed()[0].Error, "pinned GitHub scaffold")
			assert.ErrorContains(t, result.Failed()[0].Error, "retry")
			assert.Empty(t, sc.installed)
		})
	}

	t.Run("direct install", func(t *testing.T) {
		sc := &spyScaffoldCommit{}
		cfg := InstallConfig{Forge: ForgeGitHub, Pinned: true, UpstreamRef: pin}
		_, err := Install(context.Background(), cfg, forge.NewFakeClient(), sc.fn(), nil)
		require.ErrorContains(t, err, "pinned GitHub installation")
		assert.Empty(t, sc.installed)
	})

	t.Run("status", func(t *testing.T) {
		resolved := ResolvedConfig{Forge: ForgeGitHub, FullsendRef: pin}
		for _, resolver := range []*RefResolver{nil, NewRefResolver(forge.NewFakeClient())} {
			files, err := ExpectedScaffoldContent(context.Background(), resolved, DriftConfig{}, resolver)
			require.ErrorContains(t, err, "pinned GitHub scaffold")
			assert.ErrorContains(t, err, "retry")
			assert.Empty(t, files)
		}
	})
}

func TestConverge_SameRefNoCommit(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	// Populate scaffold content from the real template so no content
	// drift is detected.
	populateScaffoldContent(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com")

	m := newConvergeManifest(repoNames...)

	committed := false
	commitFn := func(_ context.Context, _, _ string, _ []forge.TreeFile, _ bool, _ bool) error {
		committed = true
		return nil
	}
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(m))

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	current := result.AlreadyCurrent()
	if len(current) != 1 {
		t.Errorf("expected 1 already current, got %d", len(current))
	}
	if committed {
		t.Error("should not commit when ref already matches")
	}
}

func TestConverge_DryRunRefUpgradeDetectsChange(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflow("v1.0.0")
	}

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = "v2.0.0"

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)
	cfg.DryRun = true

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo in dry-run, got %d", len(convergedRepos))
	}

	var hasRefUpgrade bool
	for _, a := range convergedRepos[0].Actions {
		if a.Component == "ref" && a.Action == "upgrade" {
			hasRefUpgrade = true
		}
	}
	if !hasRefUpgrade {
		t.Error("expected ref upgrade action in dry-run")
	}

	if sc.called {
		t.Error("scaffold commit should not be called in dry-run mode")
	}
}

func TestConverge_InvalidGCPProjectID(t *testing.T) {
	m := newConvergeManifest("acme/api")
	cfg := ConvergeConfig{
		Manifest:               m,
		MaxConcurrency:         4,
		InferenceProject:       "INVALID_PROJECT!!",
		InferenceProjectNumber: "123456789",
	}

	fc := newFakeClientForBatch("acme/api")
	_, err := Converge(context.Background(), cfg, newTestClientFactory(fc), nil, noopProgress)
	if err == nil {
		t.Fatal("expected error for invalid GCP project ID")
	}
	if !strings.Contains(err.Error(), "not a valid GCP project ID") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestConverge_ExistingSecretsWithRegionVar(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	fc.Secrets["acme/api/FULLSEND_GCP_PROJECT_ID"] = true
	fc.Secrets["acme/api/FULLSEND_GCP_WIF_PROVIDER"] = true
	fc.VariableValues["acme/api/FULLSEND_GCP_REGION"] = "us-central1"

	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}
	cfg := ConvergeConfig{
		Manifest:               m,
		MaxConcurrency:         4,
		Direct:                 true,
		InferenceProject:       "test-project",
		InferenceProjectNumber: "123456789",
	}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	// Secrets exist but the workflow is not on the default branch, so
	// this is still a fresh install.
	installed := result.Installed()
	if len(installed) != 1 {
		t.Errorf("expected 1 installed (existing secrets + region, workflow missing), got installed=%d converged=%d",
			len(installed), len(result.Converged()))
	}
	if len(result.Failed()) != 0 {
		for _, f := range result.Failed() {
			t.Errorf("unexpected failure: %s/%s: %v", f.Owner, f.Repo, f.Error)
		}
	}
}

func TestConverge_RefUpgradeTagToTag(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = "v2.0.0"

	committed := false
	commitFn := func(_ context.Context, _, _ string, _ []forge.TreeFile, _ bool, _ bool) error {
		committed = true
		return nil
	}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo, got %d", len(convergedRepos))
	}
	if !committed {
		t.Error("expected commit for tag-to-tag upgrade")
	}
}

func TestConverge_InvalidManifestRef(t *testing.T) {
	m := newConvergeManifest("acme/api")
	m.GitHub.FullsendRef = "v1.0.0 && rm -rf /"

	fc := newFakeClientForBatch("acme/api")
	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	_, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err == nil {
		t.Fatal("expected error for invalid manifest ref")
	}
	if !strings.Contains(err.Error(), "invalid") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestConverge_SHAPinnedUpgrade(t *testing.T) {
	oldSHA := "abc123def456789012345678901234567890abcd"
	newSHA := "def456abc789012345678901234567890abcd1234"

	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	// Workflow is SHA-pinned at oldSHA.
	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflowSHAPinned(oldSHA, "v1.0.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflowSHAPinned(oldSHA, "v1.0.0")
	}

	// Manifest targets v2.0.0 which the resolver maps to newSHA.
	fc.Refs["fullsend-ai/fullsend/tags/v2.0.0"] = newSHA

	// Ancestry: newSHA is ahead of oldSHA (not a downgrade).
	fc.CommitAncestry = map[string]string{
		fmt.Sprintf("fullsend-ai/fullsend/%s/%s", oldSHA, newSHA): "behind",
	}

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = "v2.0.0"

	var committedFiles []forge.TreeFile
	commitFn := func(_ context.Context, _, _ string, files []forge.TreeFile, _ bool, _ bool) error {
		committedFiles = files
		return nil
	}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo, got %d", len(convergedRepos))
	}

	if len(committedFiles) == 0 {
		t.Error("expected commit files for SHA-pinned upgrade")
	}

	// Verify SHA was written into workflow files.
	for _, f := range committedFiles {
		if !strings.Contains(string(f.Content), newSHA) {
			t.Errorf("file %s should contain new SHA %s", f.Path, newSHA[:12])
		}
	}
}

func TestConverge_SHAPinnedRepoUpgrade(t *testing.T) {
	oldSHA := "abc123def456789012345678901234567890abcd"
	newSHA := "def456abc789012345678901234567890abcd1234"

	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	// Workflow is SHA-pinned at oldSHA.
	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflowSHAPinned(oldSHA, "v1.0.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflowSHAPinned(oldSHA, "v1.0.0")
	}

	// Target v2.0.0 resolves to newSHA.
	fc.Refs["fullsend-ai/fullsend/tags/v2.0.0"] = newSHA

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = "v2.0.0"

	var committedFiles []forge.TreeFile
	commitFn := func(_ context.Context, _, _ string, files []forge.TreeFile, _ bool, _ bool) error {
		committedFiles = files
		return nil
	}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo, got %d", len(convergedRepos))
	}

	// Verify SHA was preserved in the committed files.
	if len(committedFiles) == 0 {
		t.Fatal("expected commit for SHA-pinned upgrade")
	}
	for _, f := range committedFiles {
		content := string(f.Content)
		if !strings.Contains(content, newSHA) {
			t.Errorf("file %s should contain new SHA %s", f.Path, newSHA[:12])
		}
	}
}

func TestConverge_DryRunSHAPinnedUpgrade(t *testing.T) {
	oldSHA := "abc123def456789012345678901234567890abcd"
	newSHA := "def456abc789012345678901234567890abcd1234"

	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflowSHAPinned(oldSHA, "v1.0.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflowSHAPinned(oldSHA, "v1.0.0")
	}

	fc.Refs["fullsend-ai/fullsend/tags/v2.0.0"] = newSHA

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = "v2.0.0"

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)
	cfg.DryRun = true

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo in dry-run, got %d", len(convergedRepos))
	}

	var hasRefUpgrade bool
	for _, a := range convergedRepos[0].Actions {
		if a.Component == "ref" && a.Action == "upgrade" {
			hasRefUpgrade = true
		}
	}
	if !hasRefUpgrade {
		t.Error("expected ref upgrade action in SHA dry-run")
	}

	if sc.called {
		t.Error("scaffold commit should not be called in dry-run mode")
	}
}

// Installs from before #7902 have one space before "# tag". Converging to the
// same SHA and tag must not rewrite them or report an upgrade (#8339 review).
func TestConverge_SameVersionSingleSpaceCommentIsNoop(t *testing.T) {
	sha := "abc123def456789012345678901234567890abcd"
	for _, dryRun := range []bool{true, false} {
		t.Run(fmt.Sprintf("dryRun=%v", dryRun), func(t *testing.T) {
			repoNames := []string{"acme/api"}
			fc := newFakeClientForBatch(repoNames...)
			markFullyInstalled(fc, "acme", "api")

			fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflowSHAPinned(sha, "v2.0.0")
			for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
				fc.FileContents["acme/api/"+tcPath] = makeWorkflowSHAPinned(sha, "v2.0.0")
			}
			fc.Refs["fullsend-ai/fullsend/tags/v2.0.0"] = sha

			m := newConvergeManifest(repoNames...)
			m.GitHub.FullsendRef = "v2.0.0"

			cfg := convergeCfgWithDefaults(m)
			cfg.DryRun = dryRun

			result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
			if err != nil {
				t.Fatalf("Converge() error: %v", err)
			}

			var refActions []ComponentAction
			for _, cr := range result.Results {
				for _, a := range cr.Actions {
					if a.Component == "ref" {
						refActions = append(refActions, a)
					}
				}
			}
			// On the real path "none" also means convergeRefFiles returned no files.
			if len(refActions) != 1 || refActions[0].Action != "none" {
				t.Errorf("ref actions = %+v, want a single \"none\"", refActions)
			}
		})
	}
}

func TestConverge_VariableAddNotPresent(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	// Delete the MINT_URL variable to simulate it not being present.
	delete(fc.VariableValues, "acme/api/FULLSEND_MINT_URL")

	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflow("v1.0.0")
	}

	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo, got %d", len(convergedRepos))
	}

	var hasVarAdd bool
	for _, a := range convergedRepos[0].Actions {
		if strings.HasPrefix(a.Component, "var:") && a.Action == "add" {
			hasVarAdd = true
		}
	}
	if !hasVarAdd {
		t.Error("expected variable add action for missing MINT_URL")
	}
}

func TestConverge_InvalidRefCharacters(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = "v1.0.0; echo pwned"

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	_, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err == nil {
		t.Fatal("expected error for invalid ref characters")
	}
}

func TestConverge_WorkflowReadError(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = "v2.0.0"

	fc.GetFileContentErrors = map[string]error{
		"acme/api/.github/workflows/fullsend.yaml": fmt.Errorf("rate limited"),
		"acme/api/.github/workflows/fullsend.yml":  fmt.Errorf("rate limited"),
	}

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() batch error: %v", err)
	}

	failed := result.Failed()
	if len(failed) != 1 {
		t.Fatalf("expected 1 failed repo (workflow read error), got %d", len(failed))
	}
	if !strings.Contains(failed[0].Error.Error(), "rate limited") {
		t.Errorf("expected 'rate limited' in error, got: %v", failed[0].Error)
	}
}

func TestConverge_SHADowngradeBlocked(t *testing.T) {
	curSHA := "aaaa000000000000000000000000000000000000"
	tgtSHA := "bbbb000000000000000000000000000000000000"

	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflowSHAPinned(curSHA, "v2.0.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflowSHAPinned(curSHA, "v2.0.0")
	}

	fc.CommitAncestry = map[string]string{
		fmt.Sprintf("fullsend-ai/fullsend/%s/%s", tgtSHA, curSHA): "ahead",
	}

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = tgtSHA

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	if len(result.Results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(result.Results))
	}
	var downgradeBlocked bool
	for _, a := range result.Results[0].Actions {
		if a.Component == "ref" && a.Action == "none" && strings.Contains(a.Detail, "downgrade") {
			downgradeBlocked = true
		}
	}
	if !downgradeBlocked {
		t.Error("expected SHA downgrade to be blocked")
	}
}

func TestConverge_DryRunSHAResolutionViaGetRef(t *testing.T) {
	oldSHA := "abc123def456789012345678901234567890abcd"
	newSHA := "def456abc789012345678901234567890abcd1234"

	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflowSHAPinned(oldSHA, "v1.0.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflowSHAPinned(oldSHA, "v1.0.0")
	}

	fc.Refs["fullsend-ai/fullsend/tags/v2.0.0"] = newSHA

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = "v2.0.0"

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)
	cfg.DryRun = true

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo in dry-run, got %d", len(convergedRepos))
	}

	var hasRefUpgrade bool
	for _, a := range convergedRepos[0].Actions {
		if a.Component == "ref" && a.Action == "upgrade" {
			hasRefUpgrade = true
		}
	}
	if !hasRefUpgrade {
		t.Error("expected ref upgrade action in dry-run SHA resolution via GetRef")
	}
	if sc.called {
		t.Error("scaffold commit should not be called in dry-run mode")
	}
}

func TestConverge_DryRunThinCallerReadError(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")
	thinCallers := scaffold.PerRepoThinCallerPaths()
	if len(thinCallers) == 0 {
		t.Skip("no thin caller paths defined")
	}
	for _, tcPath := range thinCallers {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflow("v1.0.0")
	}

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = "v2.0.0"

	// Inject an error on the first thin caller read during ref check.
	// The workflow itself has the right ref (v1.0.0 != v2.0.0 → changed),
	// but thin caller errors should be recorded.
	fc.GetFileContentErrors = map[string]error{
		"acme/api/" + thinCallers[0]: fmt.Errorf("network timeout"),
	}

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	// The ref upgrade should still proceed since the main workflow changed.
	failed := result.Failed()
	if len(failed) == 0 {
		converged := result.Converged()
		if len(converged) != 1 {
			t.Fatalf("expected 1 converged or 1 failed, got converged=%d failed=%d", len(converged), len(failed))
		}
	}
}

func TestConverge_SecretRepairDryRun(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)

	// Mark as partially installed: variables and workflow exist, but
	// one secret is missing.
	markFullyInstalled(fc, "acme", "api")
	delete(fc.Secrets, "acme/api/FULLSEND_GCP_WIF_PROVIDER")

	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflow("v1.0.0")
	}

	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)
	cfg.DryRun = true

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo in dry-run, got %d", len(convergedRepos))
	}

	var hasSecretAdd bool
	for _, a := range convergedRepos[0].Actions {
		if a.Component == "secret:FULLSEND_GCP_WIF_PROVIDER" && a.Action == "add" {
			hasSecretAdd = true
		}
	}
	if !hasSecretAdd {
		t.Error("expected add action for missing secret in dry-run")
	}
	if sc.called {
		t.Error("scaffold commit should not be called in dry-run")
	}
}

func TestConverge_SecretWriteError(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)

	// Partially installed: one secret missing.
	markFullyInstalled(fc, "acme", "api")
	delete(fc.Secrets, "acme/api/FULLSEND_GCP_WIF_PROVIDER")

	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflow("v1.0.0")
	}

	fc.Errors = map[string]error{
		"CreateRepoSecret": fmt.Errorf("permission denied"),
	}

	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() batch error: %v", err)
	}

	failed := result.Failed()
	if len(failed) != 1 {
		t.Fatalf("expected 1 failed repo (secret write error), got %d", len(failed))
	}
	if !strings.Contains(failed[0].Error.Error(), "permission denied") {
		t.Errorf("expected 'permission denied' in error, got: %v", failed[0].Error)
	}
}

func TestConverge_DiscoveryError(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)

	// Inject error on variable reads during probe.
	fc.Errors = map[string]error{
		"GetRepoVariable": fmt.Errorf("api unavailable"),
	}

	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() batch error: %v", err)
	}

	failed := result.Failed()
	if len(failed) != 1 {
		t.Fatalf("expected 1 failed repo (discovery error), got %d", len(failed))
	}
	if !strings.Contains(failed[0].Error.Error(), "checking installation status") {
		t.Errorf("expected discovery error wrapper, got: %v", failed[0].Error)
	}
}

func TestConverge_InvalidProjectNumber(t *testing.T) {
	m := newConvergeManifest("acme/api")
	cfg := ConvergeConfig{
		Manifest:               m,
		MaxConcurrency:         4,
		InferenceProject:       "test-project",
		InferenceProjectNumber: "not-a-number",
	}

	fc := newFakeClientForBatch("acme/api")
	_, err := Converge(context.Background(), cfg, newTestClientFactory(fc), nil, noopProgress)
	if err == nil {
		t.Fatal("expected error for non-numeric project number")
	}
	if !strings.Contains(err.Error(), "numeric") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestConverge_InvalidDeclaredGCPRegionFailsRepoBeforeWrites(t *testing.T) {
	m := newConvergeManifest("acme/api")
	m.Defaults.Config = mustManagedConfig(t, "inference:\n  region: INVALID_REGION\n")
	cfg := ConvergeConfig{
		Manifest:               m,
		MaxConcurrency:         4,
		InferenceProject:       "test-project",
		InferenceProjectNumber: "123456789",
	}

	fc := newFakeClientForBatch("acme/api")
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), nil, noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	failed := result.Failed()
	if len(failed) != 1 || !strings.Contains(failed[0].Error.Error(), "not a valid GCP region") {
		t.Fatalf("expected the repository to fail with an invalid region, got %+v", result.Results)
	}
	if len(fc.Variables) != 0 || len(fc.CreatedSecrets) != 0 {
		t.Errorf("an invalid declared region must fail before writes; vars=%v secrets=%v", fc.Variables, fc.CreatedSecrets)
	}
}

func TestConverge_RepoFilterPartialMatch(t *testing.T) {
	repoNames := []string{"acme/api", "acme/web"}
	fc := newFakeClientForBatch(repoNames...)
	m := newConvergeManifest(repoNames...)

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)
	cfg.RepoFilter = []string{"acme/api"}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	if len(result.Results) != 1 {
		t.Errorf("expected 1 result after filter, got %d", len(result.Results))
	}
}

func TestConverge_SHAAncestryCheckError(t *testing.T) {
	curSHA := "aaaa000000000000000000000000000000000000"
	tgtSHA := "bbbb000000000000000000000000000000000000"

	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflowSHAPinned(curSHA, "v2.0.0")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflowSHAPinned(curSHA, "v2.0.0")
	}

	// Inject CompareCommits error — ancestry check should log warning
	// and proceed with upgrade.
	fc.Errors["CompareCommits"] = fmt.Errorf("server error")

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = tgtSHA

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	var sawWarning bool
	progress := func(_, phase, msg string) {
		if phase == "warning" && strings.Contains(msg, "ancestry check failed") {
			sawWarning = true
		}
	}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), progress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	if !sawWarning {
		t.Error("expected ancestry check warning in progress output")
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo (upgrade despite ancestry error), got %d", len(convergedRepos))
	}
}

func TestConverge_DryRunThinCallerOnlyChange(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	// Main workflow already at target ref v2.0.0.
	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v2.0.0")
	// But thin callers are still at old ref v1.0.0.
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflow("v1.0.0")
	}

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = "v2.0.0"

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)
	cfg.DryRun = true

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo in dry-run, got %d", len(convergedRepos))
	}

	var hasRefUpgrade bool
	for _, a := range convergedRepos[0].Actions {
		if a.Component == "ref" && a.Action == "upgrade" {
			hasRefUpgrade = true
		}
	}
	if !hasRefUpgrade {
		t.Error("expected ref upgrade action when thin callers differ in dry-run")
	}
	if sc.called {
		t.Error("scaffold commit should not be called in dry-run")
	}
}

func TestConverge_LiveThinCallerReadError(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")
	thinCallers := scaffold.PerRepoThinCallerPaths()
	if len(thinCallers) == 0 {
		t.Skip("no thin caller paths defined")
	}
	for _, tcPath := range thinCallers {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflow("v1.0.0")
	}

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = "v2.0.0"

	// Inject error on thin caller read during ref upgrade (not during probe).
	fc.GetFileContentErrors = map[string]error{
		"acme/api/" + thinCallers[0]: fmt.Errorf("API rate limit"),
	}

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() batch error: %v", err)
	}

	// The error on a thin caller read should be recorded.
	failed := result.Failed()
	if len(failed) == 1 {
		if !strings.Contains(failed[0].Error.Error(), "API rate limit") {
			t.Errorf("expected 'API rate limit' in error, got: %v", failed[0].Error)
		}
	} else {
		converged := result.Converged()
		if len(converged) != 1 {
			t.Fatalf("expected 1 converged or 1 failed, got converged=%d failed=%d", len(converged), len(failed))
		}
		var hasError bool
		for _, a := range converged[0].Actions {
			if a.Action == "error" && strings.Contains(a.Detail, "API rate limit") {
				hasError = true
			}
		}
		if !hasError {
			t.Error("expected error action for thin caller read failure")
		}
	}
}

func TestConvergeBatchResult_Helpers(t *testing.T) {
	br := &ConvergeBatchResult{
		Results: []ConvergeResult{
			{Owner: "a", Repo: "1", Installed: true},
			{Owner: "a", Repo: "2", Converged: true},
			{Owner: "a", Repo: "3", AlreadyCurrent: true},
			{Owner: "a", Repo: "4", Error: fmt.Errorf("failed")},
		},
	}

	if len(br.Installed()) != 1 {
		t.Errorf("Installed() = %d, want 1", len(br.Installed()))
	}
	if len(br.Converged()) != 1 {
		t.Errorf("Converged() = %d, want 1", len(br.Converged()))
	}
	if len(br.AlreadyCurrent()) != 1 {
		t.Errorf("AlreadyCurrent() = %d, want 1", len(br.AlreadyCurrent()))
	}
	if len(br.Failed()) != 1 {
		t.Errorf("Failed() = %d, want 1", len(br.Failed()))
	}
}

func gitlabConvergeCfg(repo string) ConvergeConfig {
	return ConvergeConfig{
		Manifest: &Manifest{
			Version: 1,
			GitLab: &PlatformConfig{
				URL:         "https://gitlab.example.com",
				FullsendRef: "v2.5.0",
				Inference:   InferenceSettings{Auth: InferenceAuthOpenAIAPIKey},
				Repos:       []RepoEntry{{Name: repo}},
			},
		},
		MaxConcurrency: 4,
		Direct:         true,
		OpenAIAPIKey:   testOpenAIAPIKey,
	}
}

// testOpenAIAPIKey is a fake --openai-api-key value used by tests.
const testOpenAIAPIKey = "test-openai-key-value"

func TestConverge_GitLabFreshInstallWithoutGCP(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	cfg := gitlabConvergeCfg("acme/api")
	sc := &fakeScaffoldCommit{}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Installed()) != 1 || len(result.Failed()) != 0 {
		t.Fatalf("want one installed repo and no failures, got installed=%d failed=%v", len(result.Installed()), result.Failed())
	}
	for _, secret := range fc.CreatedSecrets {
		if strings.HasPrefix(secret.Name, "FULLSEND_GCP_") {
			t.Errorf("unexpected GCP secret %s", secret.Name)
		}
	}
}

// TestConverge_GitLabFreshInstallReleaseRefWithoutManifestPin guards
// against a regression where a fresh GitLab install from a released CLI
// binary (ConvergeConfig.UpstreamRef carries the release's own default
// ref) fails when the manifest omits fullsend_ref. resolveTargetRef
// leaves manifestRef empty in that case, so no remote-template fetch is
// attempted — correctly, since the running binary's embedded templates
// already match its own release ref — and InstallConfig.PrebuiltScaffoldFiles
// stays nil. Install's "pinned GitLab installation requires matching
// upstream scaffold templates" guard must key off the manifest-pin
// signal (InstallConfig.Pinned), not the raw UpstreamRef, or this
// ordinary unpinned install incorrectly fails. UpstreamRef uses a ref
// with no registered fetch fixture, so a regression that attempts a
// fetch anyway would fail for the wrong reason rather than silently pass.
func TestConverge_GitLabFreshInstallReleaseRefWithoutManifestPin(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	cfg := ConvergeConfig{
		Manifest: &Manifest{
			Version:  1,
			Defaults: testInferenceDefaults(),
			GitLab: &PlatformConfig{
				URL:   "https://gitlab.example.com",
				Repos: []RepoEntry{{Name: "acme/api"}},
			},
		},
		MaxConcurrency:         4,
		Direct:                 true,
		InferenceProject:       "test-inference",
		InferenceProjectNumber: "123456789",
		UpstreamRef:            "v9.9.9",
		UpstreamTag:            "v9.9.9",
	}
	sc := &fakeScaffoldCommit{}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("want no failures for an unpinned fresh install, got %v", result.Failed())
	}
	if len(result.Installed()) != 1 {
		t.Fatalf("want one installed repo, got installed=%d", len(result.Installed()))
	}
}

// TestConverge_GitLabOnlyReleaseDefaultRefWithoutGitHubClient guards against
// a regression where convergeRepo's missing-upstream-client guard treated
// any nonempty ConvergeConfig.UpstreamRef as an explicit manifest pin. A
// released CLI binary always sets UpstreamRef to its own release-default
// ref even when the manifest has no fullsend_ref pin, and resolveTargetRef
// leaves manifestRef empty in that case (the running binary's embedded
// templates already match). Unlike
// TestConverge_GitLabFreshInstallReleaseRefWithoutManifestPin, this uses a
// factory that only supplies a GitLab client and fails the GitHub-client
// lookup — the real GitLab-only configuration the guard must accept
// without an upstream GitHub client.
func TestConverge_GitLabOnlyReleaseDefaultRefWithoutGitHubClient(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	factory := &perForgeClientFactory{
		clients: map[string]forge.Client{ForgeGitLab: fc},
		errs:    map[string]error{ForgeGitHub: fmt.Errorf("no GitHub credentials configured")},
	}
	cfg := ConvergeConfig{
		Manifest: &Manifest{
			Version:  1,
			Defaults: testInferenceDefaults(),
			GitLab: &PlatformConfig{
				URL:   "https://gitlab.example.com",
				Repos: []RepoEntry{{Name: "acme/api"}},
			},
		},
		MaxConcurrency:         4,
		Direct:                 true,
		InferenceProject:       "test-inference",
		InferenceProjectNumber: "123456789",
		UpstreamRef:            "v9.9.9",
		UpstreamTag:            "v9.9.9",
	}
	sc := &fakeScaffoldCommit{}

	result, err := Converge(context.Background(), cfg, factory, sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if failed := result.Failed(); len(failed) != 0 {
		t.Fatalf("want no failures for an unpinned GitLab-only release-default install, got %v", failed)
	}
	if len(result.Installed()) != 1 {
		t.Fatalf("want one installed repo, got installed=%d", len(result.Installed()))
	}
}

func populateGitLabInstalled(fc *forge.FakeClient, owner, repo string) {
	full := owner + "/" + repo
	fc.FileContents[full+"/"+fullsendPipelineInclude] = []byte("  ref: v2.5.0\n")
	for _, path := range append(gitlabAuxiliaryScriptPaths(), gitlabDispatcherPaths()...) {
		content, _ := scaffold.GitLabPerRepoFile(path)
		fc.FileContents[full+"/"+path] = content
	}
	// Every repository's overlay is managed (#8218).
	fc.FileContents[full+"/.fullsend/config.yaml"] = []byte(managedConfigMarker + "{}\n")
	fc.Secrets[full+"/"+forge.SecretOpenAIAPIKey] = true
	fc.Secrets[full+"/"+forge.SecretForgeToken] = true
	fc.PipelineSchedules[full] = []forge.PipelineSchedule{
		{ID: 1, Description: "fullsend slash poll", Active: true},
		{ID: 2, Description: "fullsend event poll", Active: true},
	}
}

// populateGitLabScaffoldContent writes the current GitLab install-file
// set into the fake so content-drift checks treat the repo as current.
func populateGitLabScaffoldContent(t testing.TB, fc *forge.FakeClient, owner, repo, ref string) {
	t.Helper()
	files, err := BuildScaffoldFiles(InstallConfig{
		Owner:         owner,
		Repo:          repo,
		Forge:         ForgeGitLab,
		Roles:         []string{"triage"},
		UpstreamRef:   ref,
		UpstreamTag:   ref,
		ManagedConfig: emptyManagedOverlay(t),
	})
	if err != nil {
		t.Fatalf("populateGitLabScaffoldContent: BuildScaffoldFiles: %v", err)
	}
	fullName := owner + "/" + repo
	for _, f := range files {
		fc.FileContents[fullName+"/"+f.Path] = f.Content
	}
}

// populateGitLabTypedRoot writes a root .gitlab-ci.yml already fully
// migrated to the given wrapper's pipeline-input contract — what
// convergeGitLabRootCIFiles leaves committed after merging
// (mergeGitLabCIWithWrapper is idempotent at this fixed point). A typed
// wrapper alone (e.g. from populateGitLabScaffoldContent or
// BuildScaffoldFiles) is not sufficient evidence that the sibling root
// migration landed too: gitlabRootDeclaresDispatchInputs,
// ActivateGitLabTypedDispatch, and convergeSchedules's template-readiness
// checks all gate on the root separately from the wrapper. Tests
// simulating an existing, fully-converged typed GitLab install must
// supply this, or those checks correctly treat the (missing) root as not
// ready.
func populateGitLabTypedRoot(t testing.TB, fc *forge.FakeClient, owner, repo string, wrapper []byte) {
	t.Helper()
	base, err := newGitLabCI()
	if err != nil {
		t.Fatalf("populateGitLabTypedRoot: newGitLabCI: %v", err)
	}
	migrated, err := mergeGitLabCIWithWrapper(base, wrapper)
	if err != nil {
		t.Fatalf("populateGitLabTypedRoot: mergeGitLabCIWithWrapper: %v", err)
	}
	fc.FileContents[owner+"/"+repo+"/.gitlab-ci.yml"] = migrated
}

// populateGitLabTypedWrapper replaces populateGitLabInstalled's stub
// wrapper with the typed scaffold stamped at the same ref (v2.5.0) and a
// matching root. Tests that converge without a fullsend_ref (so content
// drift never repairs the wrapper) need this: a committed legacy wrapper
// is no longer supported.
func populateGitLabTypedWrapper(t testing.TB, fc *forge.FakeClient, owner, repo string) {
	t.Helper()
	populateGitLabScaffoldContent(t, fc, owner, repo, "v2.5.0")
	populateGitLabTypedRoot(t, fc, owner, repo, fc.FileContents[owner+"/"+repo+"/"+fullsendPipelineInclude])
}

func TestConverge_GitLab_RepairsMissingTrustScript(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	delete(fc.FileContents, "acme/api/"+gitlabTrustScriptPath)

	sc := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), gitlabConvergeCfg("acme/api"), newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("unexpected failure: %v", result.Failed()[0].Error)
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	for _, f := range sc.files {
		if f.Path == gitlabTrustScriptPath {
			return
		}
	}
	t.Fatalf("convergence did not repair %s; files: %+v", gitlabTrustScriptPath, sc.files)
}

// convergeGitLabFilesCommitted runs Converge and returns the committed paths.
func convergeGitLabFilesCommitted(t *testing.T, fc *forge.FakeClient) map[string]bool {
	t.Helper()
	sc := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), gitlabConvergeCfg("acme/api"), newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("unexpected failure: %v", result.Failed()[0].Error)
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	committed := make(map[string]bool)
	for _, f := range sc.files {
		if !f.Delete {
			committed[f.Path] = true
		}
	}
	return committed
}

// TestConverge_GitLab_RepairsTemplateOnlyDispatcherDeletion verifies that
// deleting only the dispatcher template (script intact) from a fully
// converged install is detected and the YAML is redelivered; otherwise the
// wrapper's local include would point at a missing file.
func TestConverge_GitLab_RepairsTemplateOnlyDispatcherDeletion(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	populateGitLabScaffoldContent(t, fc, "acme", "api", "v2.5.0")
	delete(fc.FileContents, "acme/api/"+fullsendDispatcherTemplatePath)

	committed := convergeGitLabFilesCommitted(t, fc)
	if !committed[fullsendDispatcherTemplatePath] {
		t.Fatalf("convergence did not redeliver %s; committed: %v", fullsendDispatcherTemplatePath, committed)
	}
}

// TestConverge_GitLab_UnchangedRefRolloutDeliversDispatcherFiles verifies an
// unchanged-ref rollout from a pre-dispatcher wrapper delivers both the
// dispatcher template and script together with the rewritten wrapper.
func TestConverge_GitLab_UnchangedRefRolloutDeliversDispatcherFiles(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	populateGitLabScaffoldContent(t, fc, "acme", "api", "v2.5.0")
	// Roll the install back to a pre-dispatcher state at the same ref.
	for _, path := range gitlabDispatcherPaths() {
		delete(fc.FileContents, "acme/api/"+path)
	}
	fc.FileContents["acme/api/"+fullsendPipelineInclude] = []byte("# fullsend-ref: v2.5.0\n")

	committed := convergeGitLabFilesCommitted(t, fc)
	for _, path := range append([]string{fullsendPipelineInclude}, gitlabDispatcherPaths()...) {
		if !committed[path] {
			t.Errorf("unchanged-ref rollout did not deliver %s; committed: %v", path, committed)
		}
	}
}

func TestProbeComponents_GitLab_DispatcherFilesFollowWrapper(t *testing.T) {
	probe := func(wrapper string) map[string]bool {
		fc := forge.NewFakeClient()
		fc.FileContents["acme/api/"+fullsendPipelineInclude] = []byte(wrapper)
		components, err := ProbeComponents(context.Background(), fc, "acme", "api", ForgeGitLab, GitLabForgeConfig(), nil)
		if err != nil {
			t.Fatalf("ProbeComponents() error: %v", err)
		}
		probed := make(map[string]bool)
		for _, c := range components {
			probed[c.Name] = true
		}
		return probed
	}

	for _, path := range gitlabDispatcherPaths() {
		if probe("# pre-dispatcher wrapper\n")["scaffold:"+path] {
			t.Errorf("pre-dispatcher wrapper must not require %s", path)
		}
		if !probe("include: " + fullsendDispatcherTemplatePath + "\n")["scaffold:"+path] {
			t.Errorf("wrapper referencing the dispatcher must require %s", path)
		}
	}
}

func TestConverge_GitLab_RefUpgradeAndMissingHelperDedupes(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	fc.FileContents["acme/api/"+fullsendPipelineInclude] = []byte("  ref: v1.0.0\n")
	delete(fc.FileContents, "acme/api/"+gitlabTrustScriptPath)

	sc := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), gitlabConvergeCfg("acme/api"), newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("unexpected failure: %v", result.Failed()[0].Error)
	}
	var hasRefUpgrade bool
	for _, a := range result.Results[0].Actions {
		if a.Component == "ref" && a.Action == "upgrade" {
			hasRefUpgrade = true
		}
	}
	if !hasRefUpgrade {
		t.Fatalf("expected ref upgrade action, got %+v", result.Results[0].Actions)
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()

	counts := make(map[string]int, len(sc.files))
	for _, f := range sc.files {
		counts[f.Path]++
	}
	if counts[gitlabTrustScriptPath] == 0 {
		t.Fatalf("convergence did not repair %s; files: %+v", gitlabTrustScriptPath, sc.files)
	}
	for path, n := range counts {
		if n > 1 {
			t.Errorf("path %s submitted %d times; want at most once", path, n)
		}
	}
	if counts[fullsendPipelineInclude] == 0 {
		t.Error("expected pipeline wrapper in the ref-upgrade commit")
	}
}

func TestUniqueScaffoldFiles(t *testing.T) {
	tests := []struct {
		name string
		in   []forge.TreeFile
		want []forge.TreeFile
	}{
		{name: "nil", in: nil, want: nil},
		{name: "empty", in: []forge.TreeFile{}, want: []forge.TreeFile{}},
		{
			name: "single",
			in:   []forge.TreeFile{{Path: "a", Content: []byte("1")}},
			want: []forge.TreeFile{{Path: "a", Content: []byte("1")}},
		},
		{
			name: "already unique",
			in: []forge.TreeFile{
				{Path: "a", Content: []byte("1")},
				{Path: "b", Content: []byte("2")},
			},
			want: []forge.TreeFile{
				{Path: "a", Content: []byte("1")},
				{Path: "b", Content: []byte("2")},
			},
		},
		{
			name: "two-way duplicate first wins",
			in: []forge.TreeFile{
				{Path: "a", Content: []byte("first")},
				{Path: "a", Content: []byte("second")},
			},
			want: []forge.TreeFile{{Path: "a", Content: []byte("first")}},
		},
		{
			name: "three-way duplicate ref then root-ci then repair",
			in: []forge.TreeFile{
				{Path: ".gitlab-ci.yml", Content: []byte("ref")},
				{Path: ".gitlab-ci.yml", Content: []byte("root-ci")},
				{Path: ".gitlab-ci.yml", Content: []byte("repair")},
			},
			want: []forge.TreeFile{{Path: ".gitlab-ci.yml", Content: []byte("ref")}},
		},
		{
			name: "three-way duplicate repair then ref then root-ci",
			in: []forge.TreeFile{
				{Path: ".gitlab-ci.yml", Content: []byte("repair")},
				{Path: ".gitlab-ci.yml", Content: []byte("ref")},
				{Path: ".gitlab-ci.yml", Content: []byte("root-ci")},
			},
			want: []forge.TreeFile{{Path: ".gitlab-ci.yml", Content: []byte("repair")}},
		},
		{
			name: "three-way duplicate root-ci then repair then ref",
			in: []forge.TreeFile{
				{Path: ".gitlab-ci.yml", Content: []byte("root-ci")},
				{Path: ".gitlab-ci.yml", Content: []byte("repair")},
				{Path: ".gitlab-ci.yml", Content: []byte("ref")},
			},
			want: []forge.TreeFile{{Path: ".gitlab-ci.yml", Content: []byte("root-ci")}},
		},
		{
			name: "delete then create first wins",
			in: []forge.TreeFile{
				{Path: "x", Delete: true},
				{Path: "x", Content: []byte("new")},
			},
			want: []forge.TreeFile{{Path: "x", Delete: true}},
		},
		{
			name: "create then delete first wins",
			in: []forge.TreeFile{
				{Path: "x", Content: []byte("new")},
				{Path: "x", Delete: true},
			},
			want: []forge.TreeFile{{Path: "x", Content: []byte("new")}},
		},
		{
			name: "preserves first-seen order among unique paths",
			in: []forge.TreeFile{
				{Path: "a", Content: []byte("1")},
				{Path: "b", Content: []byte("2")},
				{Path: "a", Content: []byte("dup")},
				{Path: "c", Content: []byte("3")},
			},
			want: []forge.TreeFile{
				{Path: "a", Content: []byte("1")},
				{Path: "b", Content: []byte("2")},
				{Path: "c", Content: []byte("3")},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := uniqueScaffoldFiles(tt.in)
			if len(got) != len(tt.want) {
				t.Fatalf("len = %d, want %d (%+v)", len(got), len(tt.want), got)
			}
			for i := range tt.want {
				if got[i].Path != tt.want[i].Path {
					t.Errorf("files[%d].Path = %q, want %q", i, got[i].Path, tt.want[i].Path)
				}
				if string(got[i].Content) != string(tt.want[i].Content) {
					t.Errorf("files[%d].Content = %q, want %q", i, got[i].Content, tt.want[i].Content)
				}
				if got[i].Delete != tt.want[i].Delete {
					t.Errorf("files[%d].Delete = %v, want %v", i, got[i].Delete, tt.want[i].Delete)
				}
			}
		})
	}
}

func TestConverge_ScaffoldBatchHasUniquePaths(t *testing.T) {
	presetPath := writePresetFile(t, testPresetYAML)
	thinCaller := scaffold.PerRepoThinCallerPaths()[0]
	obsoleteRootCI := []byte(`---
include:
  - local: '.gitlab/ci/fullsend-pipeline.yml'

workflow:
  name: 'fullsend $CI_PIPELINE_SOURCE $STAGE $RESOURCE_KEY'
  auto_cancel:
    on_new_commit: none
  rules:
    - if: $CI_PIPELINE_SOURCE == "merge_request_event"
    - if: $CI_PIPELINE_SOURCE == "schedule" && $CI_COMMIT_REF_PROTECTED == "true"
    - if: $CI_PIPELINE_SOURCE == "api" && $CI_COMMIT_REF_PROTECTED == "true" && $STAGE
`)

	tests := []struct {
		name        string
		gitlab      bool
		refUpgrade  bool
		rootCI      bool
		repair      bool
		drift       bool
		preset      bool
		wantPath    string
		wantPathAlt string
	}{
		{
			name:       "gitlab ref+repair",
			gitlab:     true,
			refUpgrade: true,
			repair:     true,
			wantPath:   gitlabTrustScriptPath,
		},
		{
			name:        "gitlab ref+root-ci+repair",
			gitlab:      true,
			refUpgrade:  true,
			rootCI:      true,
			repair:      true,
			wantPath:    gitlabTrustScriptPath,
			wantPathAlt: ".gitlab-ci.yml",
		},
		{
			name:     "gitlab repair+drift+preset",
			gitlab:   true,
			repair:   true,
			drift:    true,
			preset:   true,
			wantPath: gitlabTrustScriptPath,
		},
		{
			name:        "gitlab ref+root-ci+repair+drift+preset",
			gitlab:      true,
			refUpgrade:  true,
			rootCI:      true,
			repair:      true,
			drift:       true,
			preset:      true,
			wantPath:    gitlabTrustScriptPath,
			wantPathAlt: ".gitlab-ci.yml",
		},
		{
			name:       "github ref+repair",
			refUpgrade: true,
			repair:     true,
			wantPath:   thinCaller,
		},
		{
			name:     "github repair+drift+preset",
			repair:   true,
			drift:    true,
			preset:   true,
			wantPath: thinCaller,
		},
		{
			name:       "github ref+repair+drift+preset",
			refUpgrade: true,
			repair:     true,
			drift:      true,
			preset:     true,
			wantPath:   thinCaller,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := newFakeClientForBatch("acme/api")
			var cfg ConvergeConfig
			if tt.gitlab {
				populateGitLabInstalled(fc, "acme", "api")
				populateGitLabScaffoldContent(t, fc, "acme", "api", "v2.5.0")
				if tt.refUpgrade {
					fc.FileContents["acme/api/"+fullsendPipelineInclude] = []byte("  ref: v1.0.0\n")
				}
				if tt.rootCI {
					fc.FileContents["acme/api/.gitlab-ci.yml"] = obsoleteRootCI
				}
				if tt.repair {
					delete(fc.FileContents, "acme/api/"+gitlabTrustScriptPath)
				}
				if tt.drift {
					fc.FileContents["acme/api/.gitlab/ci/fullsend-poll.yml"] = []byte("---\n# stale poll template\n")
				}
				if tt.preset {
					fc.FileContents["acme/api/.fullsend/config.base.yaml"] = []byte("version: \"1\"\nruntime: pi\n")
				}
				cfg = gitlabConvergeCfg("acme/api")
				if tt.preset {
					cfg.Manifest.Defaults.ConfigBase.Source = presetPath
				}
			} else {
				markFullyInstalled(fc, "acme", "api")
				populateScaffoldContent(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com")
				if tt.drift {
					fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")
				}
				if tt.refUpgrade {
					fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v0.9.0")
				}
				if tt.repair {
					delete(fc.FileContents, "acme/api/"+thinCaller)
				}
				if tt.preset {
					fc.FileContents["acme/api/.fullsend/config.base.yaml"] = []byte("version: \"1\"\nruntime: pi\n")
				}
				m := newConvergeManifest("acme/api")
				if tt.preset {
					m.Defaults.ConfigBase.Source = presetPath
				}
				cfg = convergeCfgWithDefaults(m)
			}

			sc := &spyScaffoldCommit{}
			result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
			if err != nil {
				t.Fatalf("Converge() error: %v", err)
			}
			if len(result.Failed()) != 0 {
				t.Fatalf("unexpected failure: %v", result.Failed()[0].Error)
			}

			if tt.refUpgrade {
				hasRefUpgrade := false
				for _, a := range result.Results[0].Actions {
					if a.Component == "ref" && a.Action == "upgrade" {
						hasRefUpgrade = true
					}
				}
				if !hasRefUpgrade {
					t.Fatalf("expected ref upgrade action, got %+v", result.Results[0].Actions)
				}
			}
			if tt.rootCI {
				hasRootCI := false
				for _, a := range result.Results[0].Actions {
					if a.Component == "gitlab-ci-rules" && a.Action == "update" {
						hasRootCI = true
					}
				}
				if !hasRootCI {
					t.Fatalf("expected gitlab-ci-rules update, got %+v", result.Results[0].Actions)
				}
			}

			sc.mu.Lock()
			defer sc.mu.Unlock()
			if len(sc.files) == 0 {
				t.Fatal("expected scaffold commit with files")
			}
			counts := make(map[string]int, len(sc.files))
			for _, f := range sc.files {
				counts[f.Path]++
			}
			for path, n := range counts {
				if n > 1 {
					t.Errorf("path %s submitted %d times; want at most once", path, n)
				}
			}
			if tt.wantPath != "" && counts[tt.wantPath] == 0 {
				t.Errorf("expected %s in commit; files: %+v", tt.wantPath, sc.files)
			}
			if tt.wantPathAlt != "" && counts[tt.wantPathAlt] == 0 {
				t.Errorf("expected %s in commit; files: %+v", tt.wantPathAlt, sc.files)
			}
			if tt.preset && counts[".fullsend/config.base.yaml"] == 0 {
				t.Errorf("expected config.base.yaml in commit; files: %+v", sc.files)
			}
		})
	}
}

func TestConverge_GitLab_RepairsMissingRoleTokenScript(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	delete(fc.FileContents, "acme/api/"+gitlabRoleTokenScriptPath)

	sc := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), gitlabConvergeCfg("acme/api"), newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("unexpected failure: %v", result.Failed()[0].Error)
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	for _, f := range sc.files {
		if f.Path == gitlabRoleTokenScriptPath {
			return
		}
	}
	t.Fatalf("convergence did not repair %s; files: %+v", gitlabRoleTokenScriptPath, sc.files)
}

func TestConverge_GitLab_RepairsMissingExtractedJobScripts(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	delete(fc.FileContents, "acme/api/"+gitlabInstallCLIScriptPath)
	delete(fc.FileContents, "acme/api/"+gitlabPollJobScriptPath)
	delete(fc.FileContents, "acme/api/"+gitlabAgentJobScriptPath)

	sc := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), gitlabConvergeCfg("acme/api"), newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("unexpected failure: %v", result.Failed()[0].Error)
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	found := map[string]bool{}
	for _, f := range sc.files {
		found[f.Path] = true
	}
	for _, path := range []string{
		gitlabInstallCLIScriptPath,
		gitlabPollJobScriptPath,
		gitlabAgentJobScriptPath,
	} {
		if !found[path] {
			t.Errorf("convergence did not repair %s; files: %+v", path, sc.files)
		}
	}
}

func TestConverge_GitLab_RepairsStalePollTokenUsage(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")

	files, err := scaffold.CollectGitLabPerRepoInstallFiles(nil, nil, nil, "v2.5.0", "v2.5.0")
	if err != nil {
		t.Fatalf("CollectGitLabPerRepoInstallFiles: %v", err)
	}
	full := "acme/api"
	for _, f := range files {
		fc.FileContents[full+"/"+f.Path] = f.Content
	}
	fc.FileContents[full+"/.gitlab/ci/fullsend-poll.yml"] = []byte("---\n# stale poll template\nPRIVATE-TOKEN: ${FULLSEND_FORGE_TOKEN}\n")

	sc := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), gitlabConvergeCfg("acme/api"), newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("unexpected failure: %v", result.Failed()[0].Error)
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	for _, f := range sc.files {
		if f.Path != ".gitlab/ci/fullsend-poll.yml" {
			continue
		}
		body := string(f.Content)
		if !strings.Contains(body, gitlabPollJobScriptPath) {
			t.Fatalf("repaired poll template missing extracted job script:\n%s", body)
		}
		if strings.Contains(body, "PRIVATE-TOKEN: ${FULLSEND_FORGE_TOKEN}") {
			t.Fatalf("repaired poll template still uses FULLSEND_FORGE_TOKEN:\n%s", body)
		}
		return
	}
	t.Fatalf("convergence did not repair stale poll template; files: %+v", sc.files)
}

func TestConverge_GitLab_DoesNotSeedRetiredPollVariables(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")

	sc := &fakeScaffoldCommit{}
	result, err := Converge(context.Background(), gitlabConvergeCfg("acme/api"), newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("unexpected failure: %v", result.Failed()[0].Error)
	}

	for _, a := range result.Results[0].Actions {
		if a.Action == "add" && strings.HasPrefix(a.Component, "var:") {
			name := DriftFieldName(a.Component)
			for _, retired := range gitlabRetiredLegacyVars {
				if name == retired {
					t.Errorf("retired variable %s was seeded", name)
				}
			}
		}
	}
	for _, name := range gitlabRetiredLegacyVars {
		if _, ok := fc.VariableValues["acme/api/"+name]; ok {
			t.Errorf("retired variable %s written to forge", name)
		}
	}
}

// Retired poll-state variables are no longer migrated: converge leaves
// leftovers in place and the orphan detector still does not flag them.
func TestConverge_GitLab_LeavesRetiredVarsUntouched(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	for _, name := range gitlabRetiredLegacyVars {
		val := "{}"
		if name == forge.VarLastPollAtFast || name == forge.VarLastPollAtFull {
			val = "2020-01-01T00:00:00Z"
		}
		fc.VariableValues["acme/api/"+name] = val
	}

	sc := &fakeScaffoldCommit{}
	result, err := Converge(context.Background(), gitlabConvergeCfg("acme/api"), newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("unexpected failure: %v", result.Failed()[0].Error)
	}

	for _, a := range result.Results[0].Actions {
		if !strings.HasPrefix(a.Component, "var:") {
			continue
		}
		if slices.Contains(gitlabRetiredLegacyVars, DriftFieldName(a.Component)) {
			t.Errorf("unexpected action for retired variable: %+v", a)
		}
	}
	for _, name := range gitlabRetiredLegacyVars {
		if _, ok := fc.VariableValues["acme/api/"+name]; !ok {
			t.Errorf("retired variable %s was deleted, want it left untouched", name)
		}
	}
	for _, v := range fc.DeletedVariables {
		if slices.Contains(gitlabRetiredLegacyVars, v.Name) {
			t.Errorf("converge deleted retired variable %s", v.Name)
		}
	}
}

func TestConverge_GitLab_RetiredVarsIdempotentOnceGone(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	if err := fc.ForceCommitFileToBranch(context.Background(), "acme", "api", poll.PollStateBranchSlash, poll.PollStateFileName, "seed", []byte(`{"hmac":"x"}`)); err != nil {
		t.Fatalf("seed slash: %v", err)
	}
	if err := fc.ForceCommitFileToBranch(context.Background(), "acme", "api", poll.PollStateBranchEvents, poll.PollStateFileName, "seed", []byte(`{"hmac":"x"}`)); err != nil {
		t.Fatalf("seed events: %v", err)
	}

	sc := &fakeScaffoldCommit{}
	result, err := Converge(context.Background(), gitlabConvergeCfg("acme/api"), newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	for _, a := range result.Results[0].Actions {
		if a.Action == "delete" {
			t.Errorf("unexpected delete when retired vars are already gone: %+v", a)
		}
		if a.Action == "orphan" && strings.HasPrefix(a.Component, "var:") {
			t.Errorf("unexpected orphan var action: %+v", a)
		}
	}
}

func TestConverge_GitLab_RetiredVarsDryRunDoesNotDelete(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	fc.VariableValues["acme/api/"+forge.VarLastPollAtFast] = "2020-01-01T00:00:00Z"

	cfg := gitlabConvergeCfg("acme/api")
	cfg.DryRun = true
	sc := &fakeScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	for _, a := range result.Results[0].Actions {
		if a.Component == "var:"+forge.VarLastPollAtFast {
			t.Errorf("unexpected dry-run action for retired var: %+v", a)
		}
	}
	if fc.VariableValues["acme/api/"+forge.VarLastPollAtFast] == "" {
		t.Error("dry-run must not delete the retired var")
	}
}

func TestConverge_GitLab_CreatesMissingSchedules(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	// Schedules are only created for a committed typed installation.
	populateGitLabScaffoldContent(t, fc, "acme", "api", "v2.5.0")
	populateGitLabTypedRoot(t, fc, "acme", "api", fc.FileContents["acme/api/"+fullsendPipelineInclude])
	// All variables present.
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
	// No pipeline schedules — simulates partial install failure.

	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitLab: &PlatformConfig{
			URL:         "https://gitlab.example.com",
			FullsendRef: "v2.5.0",
			Repos:       []RepoEntry{{Name: "acme/api"}},
		},
	}
	cfg := ConvergeConfig{
		Manifest:               m,
		MaxConcurrency:         4,
		Direct:                 true,
		InferenceProject:       "test-inference",
		InferenceProjectNumber: "123456789",
	}

	sc := &fakeScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	if len(result.Converged()) != 1 {
		t.Fatalf("expected 1 converged repo, got %d", len(result.Converged()))
	}

	// Verify schedule creation actions.
	createdSchedules := map[string]bool{}
	for _, a := range result.Results[0].Actions {
		if a.Action == "add" && strings.HasPrefix(a.Component, "schedule:") {
			createdSchedules[a.Component] = true
		}
	}
	if !createdSchedules["schedule:slash-poll"] {
		t.Error("expected schedule:slash-poll to be created")
	}
	if !createdSchedules["schedule:event-poll"] {
		t.Error("expected schedule:event-poll to be created")
	}

	// Verify schedules were actually created on the fake client.
	schedules := fc.PipelineSchedules["acme/api"]
	if len(schedules) != 2 {
		t.Fatalf("expected 2 pipeline schedules, got %d", len(schedules))
	}
	descs := map[string]bool{}
	for _, s := range schedules {
		descs[s.Description] = true
	}
	if !descs["fullsend slash poll"] {
		t.Error("expected slash poll schedule to exist")
	}
	if !descs["fullsend event poll"] {
		t.Error("expected event poll schedule to exist")
	}
}

func TestConverge_GitLab_SchedulesAlreadyPresent(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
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
	// Schedules already present.
	fc.PipelineSchedules["acme/api"] = []forge.PipelineSchedule{
		{ID: 1, Description: "fullsend slash poll", Active: true},
		{ID: 2, Description: "fullsend event poll", Active: true},
	}

	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitLab: &PlatformConfig{
			URL:         "https://gitlab.example.com",
			FullsendRef: "v2.5.0",
			Repos:       []RepoEntry{{Name: "acme/api"}},
		},
	}
	cfg := ConvergeConfig{
		Manifest:               m,
		MaxConcurrency:         4,
		Direct:                 true,
		InferenceProject:       "test-inference",
		InferenceProjectNumber: "123456789",
	}

	sc := &fakeScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	// When schedules are present, no schedule creation actions should appear.
	for _, a := range result.Results[0].Actions {
		if strings.HasPrefix(a.Component, "schedule:") && a.Action != "none" {
			t.Errorf("expected no schedule actions, got %s %s", a.Component, a.Action)
		}
	}

	// No new schedules should have been created.
	if len(fc.CreatedSchedules) != 0 {
		t.Errorf("expected 0 created schedules, got %d", len(fc.CreatedSchedules))
	}
}

func TestConverge_GitLab_ReactivatesInactiveSchedules(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	populateGitLabScaffoldContent(t, fc, "acme", "api", "v2.5.0")
	populateGitLabTypedRoot(t, fc, "acme", "api", fc.FileContents["acme/api/"+fullsendPipelineInclude])
	fc.PipelineSchedules["acme/api"] = []forge.PipelineSchedule{
		{ID: 1, Description: "fullsend slash poll", Active: false},
		{ID: 2, Description: "fullsend event poll", Active: true},
	}

	cfg := gitlabConvergeCfg("acme/api")
	cfg.ReactivateSchedules = true
	sc := &fakeScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("expected 0 failed, got %d: %+v", len(result.Failed()), result.Results[0].Error)
	}
	if len(result.Converged()) != 1 {
		t.Fatalf("expected 1 converged repo, got %d", len(result.Converged()))
	}

	var activated bool
	for _, a := range result.Results[0].Actions {
		if a.Component == "schedule:slash-poll" && a.Action == "update" {
			activated = true
			if !strings.Contains(a.Detail, "activated") {
				t.Errorf("detail = %q, want activated wording", a.Detail)
			}
		}
		if a.Component == "schedule:event-poll" && a.Action != "none" {
			t.Errorf("active event poll should be left alone, got %s %s", a.Action, a.Detail)
		}
	}
	if !activated {
		t.Error("expected schedule:slash-poll to be reactivated")
		for _, a := range result.Results[0].Actions {
			t.Logf("  action: %s %s: %s", a.Component, a.Action, a.Detail)
		}
	}
	if len(fc.CreatedSchedules) != 0 {
		t.Errorf("expected 0 created schedules, got %d", len(fc.CreatedSchedules))
	}
	if !slices.Contains(fc.UpdatedScheduleIDs, 1) {
		t.Errorf("expected schedule ID 1 to be updated, got %v", fc.UpdatedScheduleIDs)
	}
	for _, s := range fc.PipelineSchedules["acme/api"] {
		if s.Description == "fullsend slash poll" && !s.Active {
			t.Error("slash poll schedule should be active after converge")
		}
	}
}

func TestConverge_GitLab_ReactivatesInactiveSchedules_DryRun(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	populateGitLabScaffoldContent(t, fc, "acme", "api", "v2.5.0")
	fc.PipelineSchedules["acme/api"] = []forge.PipelineSchedule{
		{ID: 1, Description: "fullsend slash poll", Active: false},
		{ID: 2, Description: "fullsend event poll", Active: false},
	}

	cfg := gitlabConvergeCfg("acme/api")
	cfg.DryRun = true
	cfg.ReactivateSchedules = true
	sc := &fakeScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	activated := 0
	for _, a := range result.Results[0].Actions {
		if strings.HasPrefix(a.Component, "schedule:") && a.Action == "update" {
			activated++
			if !strings.Contains(a.Detail, "would activate") {
				t.Errorf("detail = %q, want dry-run wording", a.Detail)
			}
		}
	}
	if activated != 2 {
		t.Errorf("expected 2 would-activate actions, got %d", activated)
	}
	if len(fc.UpdatedScheduleIDs) != 0 {
		t.Errorf("dry-run must not update schedules, got %v", fc.UpdatedScheduleIDs)
	}
	for _, s := range fc.PipelineSchedules["acme/api"] {
		if s.Active {
			t.Errorf("dry-run must leave %s inactive", s.Description)
		}
	}
}

func TestConverge_GitLab_ActivateScheduleError(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	populateGitLabScaffoldContent(t, fc, "acme", "api", "v2.5.0")
	// The template-readiness and restriction gates ahead of schedule
	// activation must already be satisfied, so this test actually
	// exercises the UpdatePipelineSchedule failure below rather than
	// stopping early at a (now nonfatal) deferral.
	mergedRoot, err := MergeGitLabCI(nil)
	if err != nil {
		t.Fatalf("MergeGitLabCI: %v", err)
	}
	fc.FileContents["acme/api/.gitlab-ci.yml"] = mergedRoot
	fc.PipelineVarOverrideRoles["acme/api"] = forge.PipelineVarOverrideNoOneAllowed
	fc.PipelineSchedules["acme/api"] = []forge.PipelineSchedule{
		{ID: 1, Description: "fullsend slash poll", Active: false},
		{ID: 2, Description: "fullsend event poll", Active: true},
	}
	fc.Errors["UpdatePipelineSchedule"] = fmt.Errorf("schedule API error")

	cfg := gitlabConvergeCfg("acme/api")
	cfg.ReactivateSchedules = true
	sc := &fakeScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 1 {
		t.Fatalf("expected 1 failed repo, got %d", len(result.Failed()))
	}
	var found bool
	for _, a := range result.Results[0].Actions {
		if a.Component == "schedule:slash-poll" && a.Action == "error" {
			found = true
		}
	}
	if !found {
		t.Error("expected error action for failed schedule activation")
	}
}

// TestConverge_GitLab_DisabledSchedulesNotReactivatedByDefault verifies
// that a required-but-disabled GitLab pipeline schedule is reported as
// drift and left alone unless --reactivate-schedules (ConvergeConfig.
// ReactivateSchedules) is set. Operators running off-system polling
// (see "Off-system polling" in configuring-gitlab.md) intentionally
// disable these schedules; converge must not silently re-enable them.
func TestConverge_GitLab_DisabledSchedulesNotReactivatedByDefault(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	populateGitLabScaffoldContent(t, fc, "acme", "api", "v2.5.0")
	fc.PipelineSchedules["acme/api"] = []forge.PipelineSchedule{
		{ID: 1, Description: "fullsend slash poll", Active: false},
		{ID: 2, Description: "fullsend event poll", Active: true},
	}

	sc := &fakeScaffoldCommit{}

	// Use a recording progress callback instead of noopProgress so we can
	// verify the disabled-schedule skip path surfaces a warning to the
	// operator, matching the orphan file/variable pattern, instead of
	// converging silently.
	var mu sync.Mutex
	type progressCall struct {
		repo, phase, message string
	}
	var calls []progressCall
	recordProgress := func(repo, phase, message string) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, progressCall{repo, phase, message})
	}

	result, err := Converge(context.Background(), gitlabConvergeCfg("acme/api"), newTestClientFactory(fc), sc.fn(), recordProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("expected 0 failed, got %d: %+v", len(result.Failed()), result.Results[0].Error)
	}

	var reported bool
	for _, a := range result.Results[0].Actions {
		if a.Component == "schedule:slash-poll" {
			reported = true
			if a.Action != "none" {
				t.Errorf("action = %q, want %q (default must not mutate a disabled schedule)", a.Action, "none")
			}
			if !strings.Contains(a.Detail, "not reactivating") {
				t.Errorf("detail = %q, want a not-reactivating explanation", a.Detail)
			}
		}
	}
	if !reported {
		t.Error("expected a schedule:slash-poll action reporting the disabled drift")
	}

	// The repo install summary must not stay silent about the disabled
	// schedule: convergeSchedules must call progress() with a warning,
	// the same way orphan file/variable drift does.
	var hasDisabledScheduleWarning bool
	for _, c := range calls {
		if c.phase == "warning" && strings.Contains(c.message, "disabled") {
			hasDisabledScheduleWarning = true
		}
	}
	if !hasDisabledScheduleWarning {
		t.Error("expected progress warning for disabled schedule")
		for _, c := range calls {
			t.Logf("  progress: repo=%s phase=%s msg=%s", c.repo, c.phase, c.message)
		}
	}
	if len(fc.UpdatedScheduleIDs) != 0 {
		t.Errorf("default converge must not call UpdatePipelineSchedule, got %v", fc.UpdatedScheduleIDs)
	}
	for _, s := range fc.PipelineSchedules["acme/api"] {
		if s.Description == "fullsend slash poll" && s.Active {
			t.Error("slash poll schedule should remain disabled after converge without --reactivate-schedules")
		}
	}
}

// TestConverge_GitLab_MissingScheduleDeferredUntilPollTemplateLands guards
// against a regression where convergeSchedules gated typed schedule
// creation only on GitLabUsesTypedDispatch and the pipeline-variable
// override restriction — not the same committed root/sibling-template
// readiness checks ActivateGitLabTypedDispatch requires before activation
// (gitlabRootDeclaresDispatchInputs, gitlabPollAndAgentTemplatesLanded).
// With a typed wrapper and root but a stale legacy poll template still
// awaiting a repair MR, convergeSchedules previously created a missing
// slash schedule variable-free (typed) before scaffold delivery: the
// legacy poll template defaults to event polling, so slash polling stayed
// unavailable until the compatible template landed, and nothing later
// disabled or removed the schedule already created. Schedule creation
// must stay deferred until the compatible poll template is actually
// landed.
func TestConverge_GitLab_MissingScheduleDeferredUntilPollTemplateLands(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	// No pipeline schedules yet — the case under test.
	delete(fc.PipelineSchedules, "acme/api")
	// The restriction is already satisfied, isolating this test to the
	// template-readiness gate rather than the restriction check.
	fc.PipelineVarOverrideRoles["acme/api"] = forge.PipelineVarOverrideNoOneAllowed

	files, err := BuildScaffoldFiles(InstallConfig{
		Owner:       "acme",
		Repo:        "api",
		Forge:       ForgeGitLab,
		Roles:       []string{"triage"},
		UpstreamRef: "v3.0.0",
		UpstreamTag: "v3.0.0",
	})
	if err != nil {
		t.Fatalf("BuildScaffoldFiles: %v", err)
	}
	var wrapper []byte
	var compatiblePollTemplate []byte
	for _, f := range files {
		if f.Path == preset.OverlayPath {
			continue // keep the marked overlay the installed fixture carries
		}
		fc.FileContents["acme/api/"+f.Path] = f.Content
		if f.Path == fullsendPipelineInclude {
			wrapper = f.Content
		}
		if f.Path == fullsendPollTemplatePath {
			compatiblePollTemplate = f.Content
		}
	}
	if wrapper == nil {
		t.Fatal("fullsend-pipeline.yml not found in BuildScaffoldFiles output")
	}
	if compatiblePollTemplate == nil {
		t.Fatal("fullsend-poll.yml not found in BuildScaffoldFiles output")
	}
	populateGitLabTypedRoot(t, fc, "acme", "api", wrapper)

	// Stale legacy poll template: an unmerged repair MR hasn't landed the
	// compatible template yet, so it still selects FULLSEND_POLL_MODE
	// from a pipeline variable rather than the schedule description.
	fc.FileContents["acme/api/"+fullsendPollTemplatePath] = []byte(`---
fullsend-poll:
  script:
    - echo "legacy poll using $FULLSEND_POLL_MODE"
`)

	cfg := gitlabConvergeCfg("acme/api")
	cfg.Manifest.GitLab.FullsendRef = "v3.0.0"

	sc := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	// Deferring schedule activation must not be reported as a per-repo
	// convergence failure — a prior bug reported "error" actions here,
	// which made convergeRepo bail out before collecting or committing
	// the very scaffold repair that would resolve the deferral.
	if len(result.Failed()) != 0 {
		t.Fatalf("unexpected per-repo failure while schedule activation is deferred: %v", result.Failed()[0].Error)
	}

	var sawScheduleAction bool
	for _, a := range result.Results[0].Actions {
		if !strings.HasPrefix(a.Component, "schedule:") {
			continue
		}
		sawScheduleAction = true
		if a.Action == "add" || a.Action == "update" {
			t.Errorf("expected schedule creation to stay deferred until compatible templates land, got %s %s: %s", a.Component, a.Action, a.Detail)
		}
		if a.Action == "error" {
			t.Errorf("expected schedule deferral to be reported as a non-fatal action, got error: %s", a.Detail)
		}
	}
	if !sawScheduleAction {
		t.Fatalf("expected schedule component actions, got %+v", result.Results[0].Actions)
	}
	if len(fc.CreatedSchedules) != 0 {
		t.Errorf("expected 0 created schedules before compatible templates land, got %d: %+v", len(fc.CreatedSchedules), fc.CreatedSchedules)
	}

	// The deferral must not block scaffold repair: convergence should
	// still have collected and committed a fix for the stale poll
	// template despite leaving schedule activation deferred.
	sc.mu.Lock()
	var repairedPollTemplate bool
	for _, f := range sc.files {
		if f.Path != fullsendPollTemplatePath {
			continue
		}
		repairedPollTemplate = true
		if strings.Contains(string(f.Content), "legacy poll using $FULLSEND_POLL_MODE") {
			t.Errorf("repaired poll template still stale:\n%s", f.Content)
		}
	}
	sc.mu.Unlock()
	if !repairedPollTemplate {
		t.Fatalf("convergence did not repair the stale poll template while schedule activation was deferred; files: %+v", sc.files)
	}

	// Once compatible templates land (simulating the repair MR merging),
	// a subsequent convergence run must create the previously deferred
	// schedule.
	fc.FileContents["acme/api/"+fullsendPollTemplatePath] = compatiblePollTemplate

	sc2 := &spyScaffoldCommit{}
	result2, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc2.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error on second run: %v", err)
	}
	if len(result2.Failed()) != 0 {
		t.Fatalf("unexpected per-repo failure after compatible templates landed: %v", result2.Failed()[0].Error)
	}

	var scheduleCreated bool
	for _, a := range result2.Results[0].Actions {
		if strings.HasPrefix(a.Component, "schedule:") && a.Action == "add" {
			scheduleCreated = true
		}
	}
	if !scheduleCreated {
		t.Errorf("expected schedule creation once compatible templates land, got %+v", result2.Results[0].Actions)
	}
	if len(fc.CreatedSchedules) == 0 {
		t.Errorf("expected schedules to be created once compatible templates land, got %d", len(fc.CreatedSchedules))
	}
	// Converge creates each schedule with the project's staggered cron.
	wantCron := map[string]string{}
	for _, spec := range PipelineScheduleSpecsFor("acme", "api") {
		wantCron[spec.Description] = spec.Cron
	}
	for _, s := range fc.CreatedSchedules {
		if want := wantCron[s.Description]; s.Cron != want {
			t.Errorf("schedule %q created with cron %q, want %q", s.Description, s.Cron, want)
		}
	}
}

// TestConverge_GitLab_MissingScheduleDeferredWhileInstalledWrapperIncompatible
// guards against an installed wrapper whose typed contract is incompatible
// (here: lacking the literal-scheduled marker) turning the transport check
// into a per-repo schedule error. That error made convergeRepo return before
// collecting scaffold repairs, so the incompatible wrapper could never be
// repaired and the missing schedule never restored. The schedule must be
// deferred (a nonfatal "none" action) while the compatible target scaffold
// is still delivered, and created on a later run once the wrapper landed.
func TestConverge_GitLab_MissingScheduleDeferredWhileInstalledWrapperIncompatible(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	delete(fc.PipelineSchedules, "acme/api")
	fc.PipelineVarOverrideRoles["acme/api"] = forge.PipelineVarOverrideNoOneAllowed

	files, err := BuildScaffoldFiles(InstallConfig{
		Owner:       "acme",
		Repo:        "api",
		Forge:       ForgeGitLab,
		Roles:       []string{"triage"},
		UpstreamRef: "v3.0.0",
		UpstreamTag: "v3.0.0",
	})
	require.NoError(t, err)
	var wrapper []byte
	for _, f := range files {
		if f.Path == preset.OverlayPath {
			continue // keep the marked overlay the installed fixture carries
		}
		fc.FileContents["acme/api/"+f.Path] = f.Content
		if f.Path == fullsendPipelineInclude {
			wrapper = f.Content
		}
	}
	require.NotNil(t, wrapper)
	populateGitLabTypedRoot(t, fc, "acme", "api", wrapper)

	incompatible := []byte(strings.ReplaceAll(string(wrapper), "# fullsend-input-contract: literal-scheduled-v2", ""))
	require.NotEqual(t, string(wrapper), string(incompatible))
	fc.FileContents["acme/api/"+fullsendPipelineInclude] = incompatible

	cfg := gitlabConvergeCfg("acme/api")
	cfg.Manifest.GitLab.FullsendRef = "v3.0.0"

	sc := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	require.NoError(t, err)
	require.Empty(t, result.Failed(), "an incompatible installed wrapper must defer schedules, not fail the repo")

	var sawSchedule bool
	for _, a := range result.Results[0].Actions {
		if !strings.HasPrefix(a.Component, "schedule:") {
			continue
		}
		sawSchedule = true
		assert.Equal(t, "none", a.Action, "%s: %s", a.Component, a.Detail)
	}
	assert.True(t, sawSchedule, "expected schedule component actions")
	assert.Empty(t, fc.CreatedSchedules, "no schedule may be created while the installed wrapper is incompatible")

	sc.mu.Lock()
	var repaired bool
	for _, f := range sc.files {
		if f.Path == fullsendPipelineInclude {
			repaired = true
			assert.Contains(t, string(f.Content), "# fullsend-input-contract: literal-scheduled-v2")
		}
	}
	sc.mu.Unlock()
	require.True(t, repaired, "scaffold repair for the incompatible wrapper must still be delivered")

	// Once the repaired wrapper lands, the deferred schedules are created.
	fc.FileContents["acme/api/"+fullsendPipelineInclude] = wrapper
	result2, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&spyScaffoldCommit{}).fn(), noopProgress)
	require.NoError(t, err)
	require.Empty(t, result2.Failed())
	assert.NotEmpty(t, fc.CreatedSchedules)
}

func TestActivatePipelineSchedules_ErrorPaths(t *testing.T) {
	ctx := context.Background()

	t.Run("list error", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.Errors["ListPipelineSchedules"] = fmt.Errorf("list API error")
		actions := activatePipelineSchedules(ctx, fc, "acme", "api", "acme/api",
			[]string{"schedule:slash-poll"}, noopProgress)
		if len(actions) != 1 || actions[0].Action != "error" {
			t.Fatalf("got %+v, want one error action", actions)
		}
		if !strings.Contains(actions[0].Detail, "failed to list schedules") {
			t.Errorf("detail = %q, want list-error wording", actions[0].Detail)
		}
	})

	t.Run("unrecognized component", func(t *testing.T) {
		fc := forge.NewFakeClient()
		actions := activatePipelineSchedules(ctx, fc, "acme", "api", "acme/api",
			[]string{"schedule:unknown"}, noopProgress)
		if len(actions) != 1 || actions[0].Action != "error" {
			t.Fatalf("got %+v, want one error action", actions)
		}
		if !strings.Contains(actions[0].Detail, "unrecognized schedule component") {
			t.Errorf("detail = %q, want unrecognized wording", actions[0].Detail)
		}
	})

	t.Run("owner-only update is left to the trigger-account stage", func(t *testing.T) {
		e := readyTriggerDispatchEnv(t)
		fc := e.state.FakeClient
		raw, exists, err := fc.GetRepoVariable(ctx, trigOwner, trigRepo, forge.VarGitLabTriggerAccount)
		require.NoError(t, err)
		require.True(t, exists)
		ledger, err := decodeGitLabTriggerAccountState(raw)
		require.NoError(t, err)
		fc.PipelineSchedules[trigOwner+"/"+trigRepo] = []forge.PipelineSchedule{
			{ID: 1, OwnerID: int64(ledger.AccountID), Description: "fullsend slash poll", Active: false},
		}
		fc.Errors["UpdatePipelineSchedule"] = forge.ErrForbidden
		actions := activatePipelineSchedules(ctx, fc, trigOwner, trigRepo, trigOwner+"/"+trigRepo,
			[]string{"schedule:slash-poll"}, noopProgress)
		if len(actions) != 1 || actions[0].Action != "none" {
			t.Fatalf("got %+v, want one none action", actions)
		}
		if !strings.Contains(actions[0].Detail, "trigger-account stage") {
			t.Errorf("detail = %q, want trigger-account wording", actions[0].Detail)
		}
	})

	for _, tc := range []struct {
		name    string
		ownerID int64
	}{
		{"human-owned disabled schedule", 999999},
		{"owner not reported", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := readyTriggerDispatchEnv(t)
			fc := e.state.FakeClient
			fc.PipelineSchedules[trigOwner+"/"+trigRepo] = []forge.PipelineSchedule{
				{ID: 1, OwnerID: tc.ownerID, Description: "fullsend slash poll", Active: false},
			}
			fc.Errors["UpdatePipelineSchedule"] = forge.ErrForbidden
			actions := activatePipelineSchedules(ctx, fc, trigOwner, trigRepo, trigOwner+"/"+trigRepo,
				[]string{"schedule:slash-poll"}, noopProgress)
			require.Len(t, actions, 1)
			assert.Equal(t, "error", actions[0].Action)
			assert.Contains(t, actions[0].Detail, "forbidden")
		})
	}

	t.Run("inactive not found on re-list", func(t *testing.T) {
		fc := forge.NewFakeClient()
		// Probe saw an inactive schedule, but the re-list returns only an active one.
		fc.PipelineSchedules["acme/api"] = []forge.PipelineSchedule{
			{ID: 1, Description: "fullsend slash poll", Active: true},
		}
		actions := activatePipelineSchedules(ctx, fc, "acme", "api", "acme/api",
			[]string{"schedule:slash-poll"}, noopProgress)
		if len(actions) != 1 || actions[0].Action != "error" {
			t.Fatalf("got %+v, want one error action", actions)
		}
		if !strings.Contains(actions[0].Detail, "not found on re-list") {
			t.Errorf("detail = %q, want not-found wording", actions[0].Detail)
		}
	})
}

func TestRecordedTriggerScheduleOwner(t *testing.T) {
	e := readyTriggerDispatchEnv(t)
	ctx := context.Background()
	ledger, found := e.ledger(t)
	require.True(t, found)
	require.True(t, recordedTriggerScheduleOwner(ctx, e.state, trigOwner, trigRepo, int64(ledger.AccountID)))
	assert.False(t, recordedTriggerScheduleOwner(ctx, e.state, trigOwner, trigRepo, 0))
	assert.False(t, recordedTriggerScheduleOwner(ctx, e.state, trigOwner, trigRepo, int64(ledger.AccountID)+100))
	e.state.Errors["GetRepoVariable"] = fmt.Errorf("unreadable")
	assert.False(t, recordedTriggerScheduleOwner(ctx, e.state, trigOwner, trigRepo, int64(ledger.AccountID)))
	delete(e.state.Errors, "GetRepoVariable")
	e.state.VariableValues[trigOwner+"/"+trigRepo+"/"+forge.VarGitLabTriggerAccount] = "invalid"
	assert.False(t, recordedTriggerScheduleOwner(ctx, e.state, trigOwner, trigRepo, int64(ledger.AccountID)))
}

func TestConvergeSchedules_UnrecognizedMissing(t *testing.T) {
	ctx := context.Background()
	fc := newFakeClientForBatch("acme/api")
	resolved := ResolvedConfig{
		Owner: "acme",
		Repo:  "api",
		ForgeConfig: ForgeConfig{
			Client: fc,
		},
	}
	actions := convergeSchedules(ctx, resolved, []ComponentStatus{
		{Name: "schedule:unknown", Present: false, Match: false},
	}, false, false, noopProgress)
	var found bool
	for _, a := range actions {
		if a.Action == "error" && strings.Contains(a.Detail, "unrecognized schedule component") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected unrecognized-component error, got %+v", actions)
	}
}

// TestConverge_GitLab_RefUpgradePreservesSHAPinning verifies that when a
// GitLab pipeline-wrapper marker is SHA-pinned (e.g. "ref: <sha> (<tag>)")
// and the target ref is a semver tag, upgrading the ref resolves the new
// tag to a SHA and writes both the new SHA and its tag annotation into
// the committed pipeline marker via collectGitLabUpgradeTemplates. Before
// the fix, collectGitLabUpgradeTemplates was called with the bare
// target tag and no tag annotation, so the committed marker lost SHA
// pinning permanently once this path executed for a repo (the
// SHA-preservation branch never re-engages once the marker reads back a
// plain tag).
func TestConverge_GitLab_RefUpgradePreservesSHAPinning(t *testing.T) {
	oldSHA := "abc123def456789012345678901234567890abcd"
	newSHA := "def456abc789012345678901234567890abcd1234"

	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	populateGitLabScaffoldContent(t, fc, "acme", "api", "v2.5.0")
	// Pipeline-wrapper marker is SHA-pinned with a tag annotation.
	fc.FileContents["acme/api/"+fullsendPipelineInclude] = []byte(
		fmt.Sprintf("---\nref: %s (v2.5.0)\n", oldSHA))

	// Target v3.0.0 resolves to newSHA via the (GitHub) shim ref resolver.
	// No CommitAncestry entry is registered, so the SHA-downgrade check's
	// ancestry lookup fails and falls back to proceeding as an upgrade
	// (see convergeRefFiles' graceful-degradation warning path).
	fc.Refs["fullsend-ai/fullsend/tags/v3.0.0"] = newSHA

	cfg := gitlabConvergeCfg("acme/api")
	cfg.Manifest.GitLab.FullsendRef = "v3.0.0"

	sc := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("expected 0 failed, got %d: %+v", len(result.Failed()), result.Results[0].Error)
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()
	var foundPipeline bool
	for _, f := range sc.files {
		if f.Path != fullsendPipelineInclude {
			continue
		}
		foundPipeline = true
		body := string(f.Content)
		if !strings.Contains(body, newSHA) {
			t.Errorf("committed pipeline marker should carry the resolved SHA %s; got:\n%s", newSHA, body)
		}
		if !strings.Contains(body, "(v3.0.0)") {
			t.Errorf("committed pipeline marker should preserve the tag annotation (v3.0.0); got:\n%s", body)
		}
	}
	if !foundPipeline {
		t.Fatal("expected fullsend-pipeline.yml in committed files")
	}
}

// TestConverge_GitLab_ReleaseDefaultRefUpgradeSkipsRemoteFetch guards
// against a regression where convergeRefFiles fetched remote GitLab
// scaffold templates whenever a GitHub ref resolver was available, even
// when the upgrade target matches the running release's own
// cfg.UpstreamRef/UpstreamTag default rather than an explicit manifest
// pin to a different release. Unlike
// TestConverge_GitLab_RefUpgradePreservesSHAPinning (an explicit pin,
// which legitimately requires a matching remote fetch), this
// release-default target must render the running binary's embedded
// templates directly — the same release-default classification
// resolveTargetRef already applies elsewhere — so a failed GitHub
// template read must not abort the upgrade.
func TestConverge_GitLab_ReleaseDefaultRefUpgradeSkipsRemoteFetch(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	populateGitLabScaffoldContent(t, fc, "acme", "api", "v2.5.0")
	// Simulate a resolver whose remote template reads fail. If
	// convergeRefFiles treats this release-default target as requiring
	// a remote fetch, the upgrade incorrectly aborts with "fetching
	// pinned GitLab scaffold".
	fc.Errors = map[string]error{"GetFileContentAtRef": fmt.Errorf("simulated template read failure")}

	cfg := gitlabConvergeCfg("acme/api")
	cfg.Manifest.GitLab.FullsendRef = "v3.0.0"
	cfg.UpstreamRef = "v3.0.0"
	cfg.UpstreamTag = "v3.0.0"

	sc := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("expected 0 failed, got %d: %+v", len(result.Failed()), result.Results[0].Error)
	}

	var hasRefUpgrade bool
	for _, a := range result.Results[0].Actions {
		if a.Component == "ref" && a.Action == "upgrade" {
			hasRefUpgrade = true
		}
	}
	if !hasRefUpgrade {
		t.Fatalf("expected ref upgrade action, got %+v", result.Results[0].Actions)
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()
	var foundPipeline bool
	for _, f := range sc.files {
		if f.Path != fullsendPipelineInclude {
			continue
		}
		foundPipeline = true
		if !strings.Contains(string(f.Content), "v3.0.0") {
			t.Errorf("committed pipeline marker should carry v3.0.0; got:\n%s", f.Content)
		}
	}
	if !foundPipeline {
		t.Fatal("expected fullsend-pipeline.yml in committed files")
	}
}

// TestConverge_GitLab_ReleaseDefaultRefUpgradeIdempotentWithDistinctSHATag
// guards against a regression where convergeRefFiles derived the new
// version-marker ref/tag from targetRef alone instead of normalizing to
// cfg.UpstreamRef/cfg.UpstreamTag for a release-default target.
// TestConverge_GitLab_ReleaseDefaultRefUpgradeSkipsRemoteFetch uses
// identical ref/tag values (v3.0.0/v3.0.0) and cannot catch this: when
// ConvergeConfig.UpstreamRef is a release SHA and UpstreamTag is its
// distinct version tag, the manifest writeback (runReposInstall) records
// the tag as fullsend_ref, and resolveTargetRef resolves that back to the
// SHA. Without normalizing to cfg.UpstreamRef/UpstreamTag before
// replaceShimRef, the rewritten marker carried the bare SHA with no tag
// annotation, mismatching the already-installed "SHA (tag)" marker — so
// every convergence run reported a spurious ref upgrade and recommitted
// already-matching scaffold files, forever, since the rewritten marker
// never acquired the tag annotation. This must stay idempotent without a
// GitHub resolver too, since the bug is in the local marker comparison,
// not remote template fetching.
func TestConverge_GitLab_ReleaseDefaultRefUpgradeIdempotentWithDistinctSHATag(t *testing.T) {
	const releaseSHA = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b"
	const releaseTag = "v3.0.0"

	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	// Install-rendered content for the release-default SHA/tag pair —
	// what a prior install/converge run would have already committed.
	files, err := BuildScaffoldFiles(InstallConfig{
		Owner:       "acme",
		Repo:        "api",
		Forge:       ForgeGitLab,
		Roles:       []string{"triage"},
		UpstreamRef: releaseSHA,
		UpstreamTag: releaseTag,
	})
	if err != nil {
		t.Fatalf("BuildScaffoldFiles: %v", err)
	}
	for _, f := range files {
		if f.Path == preset.OverlayPath {
			continue // keep the marked overlay the installed fixture carries
		}
		fc.FileContents["acme/api/"+f.Path] = f.Content
	}
	// The root .gitlab-ci.yml is user-owned and not part of
	// BuildScaffoldFiles; populate it with the already-migrated typed
	// contract so convergeGitLabRootCIFiles reports no unrelated drift,
	// isolating this test to the ref/tag marker comparison under test.
	populateGitLabTypedRoot(t, fc, "acme", "api", fc.FileContents["acme/api/"+fullsendPipelineInclude])

	// No GitHub client available: resolver is nil, matching the
	// GitLab-only configuration the remediation targets.
	factory := &perForgeClientFactory{
		clients: map[string]forge.Client{ForgeGitLab: fc},
		errs:    map[string]error{ForgeGitHub: fmt.Errorf("no GitHub credentials configured")},
	}

	cfg := gitlabConvergeCfg("acme/api")
	// runReposInstall's writeback records UpstreamTag (not UpstreamRef) as
	// fullsend_ref; resolveTargetRef resolves this back to UpstreamRef.
	cfg.Manifest.GitLab.FullsendRef = releaseTag
	cfg.UpstreamRef = releaseSHA
	cfg.UpstreamTag = releaseTag

	sc := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, factory, sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("expected 0 failed, got %d: %+v", len(result.Failed()), result.Results[0].Error)
	}

	for _, a := range result.Results[0].Actions {
		if a.Component == "ref" && a.Action != "none" {
			t.Errorf("expected no ref upgrade for an already-matching release-default install, got action: %+v", a)
		}
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()
	if len(sc.files) != 0 {
		t.Errorf("expected no scaffold commit for an already-matching release-default install, got %d files: %+v", len(sc.files), sc.files)
	}
}

// TestConverge_GitLab_ReportsLeftoverDispatchFileAsOrphan verifies that
// converge no longer migrates a leftover retired fullsend-dispatch.yml:
// like any other managed file the current template does not produce, it
// is reported as an orphan and left in place for uninstall to remove.
func TestConverge_GitLab_ReportsLeftoverDispatchFileAsOrphan(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	populateGitLabScaffoldContent(t, fc, "acme", "api", "v2.5.0")
	fc.FileContents["acme/api/"+fullsendDispatchInclude] = []byte("---\n# fullsend-ref: v2.5.0\n")

	sc := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), gitlabConvergeCfg("acme/api"), newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("expected 0 failed, got %d: %+v", len(result.Failed()), result.Results[0].Error)
	}

	var orphan bool
	for _, a := range result.Results[0].Actions {
		if a.Component != fullsendDispatchInclude {
			continue
		}
		if a.Action == "orphan" {
			orphan = true
		} else {
			t.Errorf("unexpected action for leftover %s: %+v", fullsendDispatchInclude, a)
		}
	}
	if !orphan {
		t.Errorf("expected leftover %s to be reported as an orphan", fullsendDispatchInclude)
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()
	for _, f := range sc.files {
		if f.Path == fullsendDispatchInclude {
			t.Errorf("converge must not commit %s, got %+v", fullsendDispatchInclude, f)
		}
	}
}

// TestConverge_GitLab_NoObsoleteWorkflowRuleNoAction covers a repo that has
// no obsolete merge_request_event rule but is still missing the
// CI_DEBUG_TRACE deny-before-admit rule (ADR 0125) — the state of a repo
// enrolled via the merge path before that rule existed. convergeGitLabRootCIFiles
// must backfill it via MergeMissingGitLabDebugTraceRule, since the install
// merge path only reruns when HasFullsendEntries is false and the periodic
// converge path otherwise never touches workflow:rules.
func TestConverge_GitLab_NoObsoleteWorkflowRuleNoAction(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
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
	fc.PipelineSchedules["acme/api"] = []forge.PipelineSchedule{
		{ID: 1, Description: "fullsend slash poll", Active: true},
		{ID: 2, Description: "fullsend event poll", Active: true},
	}
	// No obsolete merge_request_event rule, but also no CI_DEBUG_TRACE
	// rule — this repo enrolled via the merge path before ADR 0125 added
	// that guard.
	fc.FileContents["acme/api/.gitlab-ci.yml"] = []byte(`---
include:
  - local: '.gitlab/ci/fullsend-pipeline.yml'

workflow:
  name: 'fullsend $CI_PIPELINE_SOURCE $STAGE $RESOURCE_KEY'
  auto_cancel:
    on_new_commit: none
  rules:
    - if: $CI_PIPELINE_SOURCE == "schedule" && $CI_COMMIT_REF_PROTECTED == "true"
    - if: $CI_PIPELINE_SOURCE == "api" && $CI_COMMIT_REF_PROTECTED == "true" && $STAGE
`)

	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitLab: &PlatformConfig{
			URL:         "https://gitlab.example.com",
			FullsendRef: "v2.5.0",
			Repos:       []RepoEntry{{Name: "acme/api"}},
		},
	}
	cfg := ConvergeConfig{
		Manifest:               m,
		MaxConcurrency:         4,
		Direct:                 true,
		InferenceProject:       "test-inference",
		InferenceProjectNumber: "123456789",
	}

	sc := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("expected 0 failed, got %d: %+v", len(result.Failed()), result.Results[0].Error)
	}

	found := false
	for _, a := range result.Results[0].Actions {
		if a.Component == "gitlab-ci-rules" && a.Action == "update" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a gitlab-ci-rules update action backfilling the debug-trace rule, got %+v", result.Results[0].Actions)
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()
	var updated []byte
	for _, f := range sc.files {
		if f.Path == ".gitlab-ci.yml" {
			updated = f.Content
		}
	}
	if updated == nil {
		t.Fatalf("expected .gitlab-ci.yml to be committed, got files: %+v", sc.files)
	}
	s := string(updated)
	debugIdx := strings.Index(s, debugTraceDenyRuleIf)
	if debugIdx == -1 {
		t.Fatalf("expected debug-trace deny rule to be inserted, got:\n%s", s)
	}
	scheduleIdx := strings.Index(s, `$CI_PIPELINE_SOURCE == "schedule"`)
	if scheduleIdx == -1 {
		t.Fatalf("expected schedule admit rule to be preserved, got:\n%s", s)
	}
	if debugIdx >= scheduleIdx {
		t.Errorf("expected debug-trace deny rule to precede the schedule admit rule, got:\n%s", s)
	}
	if !strings.Contains(s, `$CI_PIPELINE_SOURCE == "api"`) {
		t.Errorf("expected current api rule to be preserved, got:\n%s", s)
	}
}

// TestConverge_GitLab_DebugTraceRuleBackfillDryRun is the DryRun
// counterpart of TestConverge_GitLab_NoObsoleteWorkflowRuleNoAction: the
// missing CI_DEBUG_TRACE rule is reported as a would-be update, but
// nothing is actually committed.
func TestConverge_GitLab_DebugTraceRuleBackfillDryRun(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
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
	fc.PipelineSchedules["acme/api"] = []forge.PipelineSchedule{
		{ID: 1, Description: "fullsend slash poll", Active: true},
		{ID: 2, Description: "fullsend event poll", Active: true},
	}
	fc.FileContents["acme/api/.gitlab-ci.yml"] = []byte(`---
include:
  - local: '.gitlab/ci/fullsend-pipeline.yml'

workflow:
  name: 'fullsend $CI_PIPELINE_SOURCE $STAGE $RESOURCE_KEY'
  auto_cancel:
    on_new_commit: none
  rules:
    - if: $CI_PIPELINE_SOURCE == "schedule" && $CI_COMMIT_REF_PROTECTED == "true"
    - if: $CI_PIPELINE_SOURCE == "api" && $CI_COMMIT_REF_PROTECTED == "true" && $STAGE
`)

	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitLab: &PlatformConfig{
			URL:         "https://gitlab.example.com",
			FullsendRef: "v2.5.0",
			Repos:       []RepoEntry{{Name: "acme/api"}},
		},
	}
	cfg := ConvergeConfig{
		Manifest:               m,
		MaxConcurrency:         4,
		Direct:                 true,
		InferenceProject:       "test-inference",
		InferenceProjectNumber: "123456789",
		DryRun:                 true,
	}

	sc := &fakeScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("expected 0 failed, got %d: %+v", len(result.Failed()), result.Results[0].Error)
	}

	var detail string
	for _, a := range result.Results[0].Actions {
		if a.Component == "gitlab-ci-rules" && a.Action == "update" {
			detail = a.Detail
		}
	}
	if !strings.Contains(detail, "would add") {
		t.Errorf("expected a dry-run gitlab-ci-rules update action, got %+v", result.Results[0].Actions)
	}
	if sc.called {
		t.Error("scaffold commit should not be called in dry-run mode")
	}
}

// TestConverge_GitLab_FullyMigratedNoAction covers a repo that already has
// both fullsend's current workflow rules and the CI_DEBUG_TRACE
// deny-before-admit rule — convergeGitLabRootCIFiles must not report any
// gitlab-ci-rules action for it.
func TestConverge_GitLab_FullyMigratedNoAction(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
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
	fc.PipelineSchedules["acme/api"] = []forge.PipelineSchedule{
		{ID: 1, Description: "fullsend slash poll", Active: true},
		{ID: 2, Description: "fullsend event poll", Active: true},
	}
	// Fully migrated — no obsolete rule, and the debug-trace rule is
	// already present.
	fc.FileContents["acme/api/.gitlab-ci.yml"] = []byte(`---
include:
  - local: '.gitlab/ci/fullsend-pipeline.yml'

workflow:
  name: 'fullsend $CI_PIPELINE_SOURCE $STAGE $RESOURCE_KEY'
  auto_cancel:
    on_new_commit: none
  rules:
    - if: ` + debugTraceDenyRuleIf + `
      when: never
    - if: $CI_PIPELINE_SOURCE == "schedule" && $CI_COMMIT_REF_PROTECTED == "true"
    - if: $CI_PIPELINE_SOURCE == "api" && $CI_COMMIT_REF_PROTECTED == "true" && $STAGE
`)

	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitLab: &PlatformConfig{
			URL:         "https://gitlab.example.com",
			FullsendRef: "v2.5.0",
			Repos:       []RepoEntry{{Name: "acme/api"}},
		},
	}
	cfg := ConvergeConfig{
		Manifest:               m,
		MaxConcurrency:         4,
		Direct:                 true,
		InferenceProject:       "test-inference",
		InferenceProjectNumber: "123456789",
	}

	sc := &fakeScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	for _, a := range result.Results[0].Actions {
		if a.Component == "gitlab-ci-rules" {
			t.Errorf("expected no gitlab-ci-rules action, got %+v", a)
		}
	}
}

// TestConverge_GitLab_PreservesReinstatedDispatchStage verifies that, since
// #7771 reinstated "dispatch" for the webhook dispatcher job, converge never
// strips it from an enrolled root and backfills it — together with the
// source=trigger workflow rule — into roots enrolled while it was obsolete.
// Without both, GitLab would reject or skip every webhook-triggered
// dispatcher pipeline.
func TestConverge_GitLab_PreservesReinstatedDispatchStage(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	fc.FileContents["acme/api/"+fullsendPipelineInclude] = []byte("  ref: v2.5.0\n")
	fc.Secrets["acme/api/"+forge.SecretGCPProjectID] = true
	fc.Secrets["acme/api/"+forge.SecretGCPWIFProvider] = true
	fc.Secrets["acme/api/"+forge.SecretForgeToken] = true
	fc.PipelineSchedules["acme/api"] = []forge.PipelineSchedule{
		{ID: 1, Description: "fullsend slash poll", Active: true},
		{ID: 2, Description: "fullsend event poll", Active: true},
	}
	// Enrolled between #7337 and #7771: no dispatch stage and no trigger
	// workflow rule.
	fc.FileContents["acme/api/.gitlab-ci.yml"] = []byte(`---
include:
  - local: '.gitlab/ci/fullsend-pipeline.yml'

stages:
  - build
  - poll
  - agent

workflow:
  rules:
    - if: $CI_DEBUG_TRACE =~ /^(1|t|true)$/i
      when: never
    - if: $CI_PIPELINE_SOURCE == "schedule" && $CI_COMMIT_REF_PROTECTED == "true"
    - if: $CI_PIPELINE_SOURCE == "api" && $CI_COMMIT_REF_PROTECTED == "true" && $STAGE
`)

	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitLab: &PlatformConfig{
			URL:         "https://gitlab.example.com",
			FullsendRef: "v2.5.0",
			Inference:   InferenceSettings{Auth: InferenceAuthVertexWIF},
			Repos:       []RepoEntry{{Name: "acme/api"}},
		},
	}
	cfg := ConvergeConfig{
		Manifest:       m,
		MaxConcurrency: 4,
		Direct:         true,
	}

	sc := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("expected 0 failed, got %d: %+v", len(result.Failed()), result.Results[0].Error)
	}
	for _, a := range result.Results[0].Actions {
		if a.Component == "gitlab-ci-stages" {
			t.Errorf("expected no obsolete-stage action, got %+v", a)
		}
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()
	var updated []byte
	var committedDispatcherScript, committedDispatcherTemplate bool
	for _, f := range sc.files {
		switch f.Path {
		case ".gitlab-ci.yml":
			updated = f.Content
		case gitlabDispatcherJobScriptPath:
			committedDispatcherScript = true
		case fullsendDispatcherTemplatePath:
			committedDispatcherTemplate = true
		}
	}
	if !committedDispatcherScript {
		t.Errorf("expected converge to repair the missing dispatcher job script")
	}
	if !committedDispatcherTemplate {
		t.Errorf("expected converge to repair the missing dispatcher job template")
	}
	if updated == nil {
		t.Fatalf("expected .gitlab-ci.yml to be committed, got files: %+v", sc.files)
	}
	s := string(updated)
	for _, stage := range []string{"- build", "- dispatch", "- poll", "- agent"} {
		if !strings.Contains(s, stage) {
			t.Errorf("expected stage %q in converged root, got:\n%s", stage, s)
		}
	}
	if !strings.Contains(s, triggerDispatcherRuleIf) {
		t.Errorf("expected trigger dispatcher workflow rule to be backfilled, got:\n%s", s)
	}
	if strings.Index(s, debugTraceDenyRuleIf) > strings.Index(s, triggerDispatcherRuleIf) {
		t.Errorf("expected debug-trace deny rule before the trigger admit rule, got:\n%s", s)
	}
}

func TestConverge_GitLab_ReplacementWrapperPermitsMigration(t *testing.T) {
	// The on-repo pipeline wrapper predates the typed pipeline-input
	// contract. Converge must replace it and migrate the root
	// .gitlab-ci.yml to the typed contract in the same commit.
	fc := newFakeClientForBatch("acme/api")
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
	fc.PipelineSchedules["acme/api"] = []forge.PipelineSchedule{
		{ID: 1, Description: "fullsend slash poll", Active: true},
		{ID: 2, Description: "fullsend event poll", Active: true},
	}
	fc.FileContents["acme/api/.gitlab-ci.yml"] = []byte(`---
include:
  - local: '.gitlab/ci/fullsend-pipeline.yml'

stages:
  - build
  - dispatch
  - poll
  - agent
`)
	// The on-repo wrapper predates the typed pipeline-input contract.
	fc.FileContents["acme/api/.gitlab/ci/fullsend-pipeline.yml"] = []byte(`---
# ref: v2.5.0
include:
  - local: '.gitlab/ci/fullsend-poll.yml'
    rules:
      - if: $CI_PIPELINE_SOURCE == "schedule"

stages:
  - poll
`)

	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitLab: &PlatformConfig{
			URL:         "https://gitlab.example.com",
			FullsendRef: "v2.5.0",
			Repos:       []RepoEntry{{Name: "acme/api"}},
		},
	}
	cfg := ConvergeConfig{
		Manifest:               m,
		MaxConcurrency:         4,
		Direct:                 true,
		InferenceProject:       "test-inference",
		InferenceProjectNumber: "123456789",
	}

	sc := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("expected 0 failed, got %d: %+v", len(result.Failed()), result.Results[0].Error)
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()
	var migratedRoot, upgradedWrapper bool
	for _, f := range sc.files {
		if f.Path == ".gitlab-ci.yml" {
			migratedRoot = strings.Contains(string(f.Content), "inputs.stage")
		}
		if f.Path == fullsendPipelineInclude {
			upgradedWrapper = gitlabWrapperHasDispatchInputs(f.Content)
		}
	}
	if !migratedRoot || !upgradedWrapper {
		t.Fatalf("root and replacement wrapper must migrate together: root=%v wrapper=%v", migratedRoot, upgradedWrapper)
	}
}

func TestConverge_GitLab_MergePathRepoNotMigrated(t *testing.T) {
	// A repo enrolled via the merge path has a workflow: block but no
	// fullsend-generated workflow.name, so fullsend ownership of the block
	// cannot be established. Converge must leave its rules — including a
	// possible user-owned merge_request_event gate — untouched.
	fc := newFakeClientForBatch("acme/api")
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
	fc.PipelineSchedules["acme/api"] = []forge.PipelineSchedule{
		{ID: 1, Description: "fullsend slash poll", Active: true},
		{ID: 2, Description: "fullsend event poll", Active: true},
	}
	// Merge-path enrollment: workflow block present, no workflow.name,
	// carries both the obsolete rule and fullsend's current rules.
	fc.FileContents["acme/api/.gitlab-ci.yml"] = []byte(`---
include:
  - local: '.gitlab/ci/fullsend-pipeline.yml'

workflow:
  rules:
    - if: $CI_PIPELINE_SOURCE == "merge_request_event"
    - if: $CI_PIPELINE_SOURCE == "schedule" && $CI_COMMIT_REF_PROTECTED == "true"
    - if: $CI_PIPELINE_SOURCE == "api" && $CI_COMMIT_REF_PROTECTED == "true" && $STAGE
`)

	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitLab: &PlatformConfig{
			URL:         "https://gitlab.example.com",
			FullsendRef: "v2.5.0",
			Repos:       []RepoEntry{{Name: "acme/api"}},
		},
	}
	cfg := ConvergeConfig{
		Manifest:               m,
		MaxConcurrency:         4,
		Direct:                 true,
		InferenceProject:       "test-inference",
		InferenceProjectNumber: "123456789",
	}

	sc := &fakeScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	for _, a := range result.Results[0].Actions {
		if a.Component == "gitlab-ci-rules" {
			t.Errorf("expected no gitlab-ci-rules action for merge-path repo, got %+v", a)
		}
	}
}

func TestConverge_GitLab_RootCIReadErrorSurfaces(t *testing.T) {
	// A non-not-found error reading the root .gitlab-ci.yml during root
	// CI convergence must surface as a repo failure, not be silently
	// swallowed.
	fc := newFakeClientForBatch("acme/api")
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
	fc.PipelineSchedules["acme/api"] = []forge.PipelineSchedule{
		{ID: 1, Description: "fullsend slash poll", Active: true},
		{ID: 2, Description: "fullsend event poll", Active: true},
	}
	fc.GetFileContentErrors = map[string]error{
		"acme/api/.gitlab-ci.yml": fmt.Errorf("rate limited"),
	}

	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitLab: &PlatformConfig{
			URL:         "https://gitlab.example.com",
			FullsendRef: "v2.5.0",
			Repos:       []RepoEntry{{Name: "acme/api"}},
		},
	}
	cfg := ConvergeConfig{
		Manifest:               m,
		MaxConcurrency:         4,
		Direct:                 true,
		InferenceProject:       "test-inference",
		InferenceProjectNumber: "123456789",
	}

	sc := &fakeScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	failed := result.Failed()
	if len(failed) != 1 {
		t.Fatalf("expected 1 failed repo (root CI read error), got %d", len(failed))
	}
	if !strings.Contains(failed[0].Error.Error(), "rate limited") {
		t.Errorf("expected 'rate limited' in error, got: %v", failed[0].Error)
	}
}

func TestConverge_GitLab_MissingSchedules_DryRun(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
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
	// No pipeline schedules.

	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitLab: &PlatformConfig{
			URL:         "https://gitlab.example.com",
			FullsendRef: "v2.5.0",
			Repos:       []RepoEntry{{Name: "acme/api"}},
		},
	}
	cfg := ConvergeConfig{
		Manifest:               m,
		MaxConcurrency:         4,
		Direct:                 true,
		DryRun:                 true,
		InferenceProject:       "test-inference",
		InferenceProjectNumber: "123456789",
	}

	sc := &fakeScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	// Dry-run should report "add" actions but not actually create schedules.
	addCount := 0
	for _, a := range result.Results[0].Actions {
		if strings.HasPrefix(a.Component, "schedule:") && a.Action == "add" {
			addCount++
			if !strings.HasPrefix(a.Detail, "would add") {
				t.Errorf("expected dry-run detail to start with 'would add', got %q", a.Detail)
			}
		}
	}
	if addCount != 2 {
		t.Errorf("expected 2 schedule add actions in dry-run, got %d", addCount)
	}
	if len(fc.CreatedSchedules) != 0 {
		t.Errorf("dry-run should not create schedules, got %d", len(fc.CreatedSchedules))
	}
}

func TestConverge_GitLab_ScheduleCreationError(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabScaffoldContent(t, fc, "acme", "api", "v2.5.0")
	populateGitLabTypedRoot(t, fc, "acme", "api", fc.FileContents["acme/api/"+fullsendPipelineInclude])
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
	fc.Errors["CreatePipelineSchedule"] = fmt.Errorf("schedule API error")

	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitLab: &PlatformConfig{
			URL:         "https://gitlab.example.com",
			FullsendRef: "v2.5.0",
			Repos:       []RepoEntry{{Name: "acme/api"}},
		},
	}
	cfg := ConvergeConfig{
		Manifest:               m,
		MaxConcurrency:         4,
		Direct:                 true,
		InferenceProject:       "test-inference",
		InferenceProjectNumber: "123456789",
	}

	sc := &fakeScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	if len(result.Failed()) != 1 {
		t.Fatalf("expected 1 failed repo, got %d", len(result.Failed()))
	}
	if result.Results[0].Error == nil {
		t.Error("expected error on result")
	}
}

func TestConverge_GitLab_GetRepoError_ScheduleCreation(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabScaffoldContent(t, fc, "acme", "api", "v2.5.0")
	populateGitLabTypedRoot(t, fc, "acme", "api", fc.FileContents["acme/api/"+fullsendPipelineInclude])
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
	fc.Errors["GetRepo"] = fmt.Errorf("repo not found")

	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitLab: &PlatformConfig{
			URL:         "https://gitlab.example.com",
			FullsendRef: "v2.5.0",
			Repos:       []RepoEntry{{Name: "acme/api"}},
		},
	}
	cfg := ConvergeConfig{
		Manifest:               m,
		MaxConcurrency:         4,
		Direct:                 true,
		InferenceProject:       "test-inference",
		InferenceProjectNumber: "123456789",
	}

	sc := &fakeScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	if len(result.Failed()) != 1 {
		t.Fatalf("expected 1 failed repo, got %d", len(result.Failed()))
	}
	// Verify the error mentions the schedule/repo issue.
	errMsg := result.Results[0].Error.Error()
	if !strings.Contains(errMsg, "schedule") {
		t.Errorf("expected error to mention schedules, got: %s", errMsg)
	}
}

// TestConverge_BranchRefIdempotent verifies that convergence with a
// branch fullsend_ref (e.g. "main") is idempotent: the second run
// reports "already current" with zero scaffold writes. This is the
// core regression test for #6553.
func TestConverge_BranchRefIdempotent(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	serveGitHubScaffold(fc, shimOwner+"/"+shimRepo, "main")
	markFullyInstalled(fc, "acme", "api")

	// Populate scaffold content from the real template at "main" ref.
	populateScaffoldContent(t, fc, "acme", "api", "main", "https://mint.example.com")

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = "main"

	committed := false
	commitFn := func(_ context.Context, _, _ string, _ []forge.TreeFile, _ bool, _ bool) error {
		committed = true
		return nil
	}
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(m))
	cfg.Force = true

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	current := result.AlreadyCurrent()
	if len(current) != 1 {
		t.Errorf("expected 1 already current, got %d", len(current))
		for _, r := range result.Results {
			for _, a := range r.Actions {
				t.Logf("  action: %s %s: %s", a.Component, a.Action, a.Detail)
			}
		}
	}
	if committed {
		t.Error("should not commit when branch ref already matches")
	}
}

// TestConverge_BranchRefSHAPinnedIsUpgraded verifies that when a repo
// has files SHA-pinned to a branch (e.g. @SHA # main from a previous
// install), converging with fullsend_ref="main" upgrades them to the
// plain branch ref (@main). This tests the transition path from the
// old SHA-pinning behaviour to the idempotent branch-ref form.
func TestConverge_BranchRefSHAPinnedIsUpgraded(t *testing.T) {
	sha := "abc123def456789012345678901234567890abcd"
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	// Files are SHA-pinned with a "main" tag annotation.
	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflowSHAPinned(sha, "main")
	for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
		fc.FileContents["acme/api/"+tcPath] = makeWorkflowSHAPinned(sha, "main")
	}

	m := newConvergeManifest(repoNames...)
	m.GitHub.FullsendRef = "main"

	var committedFiles []forge.TreeFile
	commitFn := func(_ context.Context, _, _ string, files []forge.TreeFile, _ bool, _ bool) error {
		committedFiles = files
		return nil
	}
	cfg := convergeCfgWithDefaults(m)
	cfg.Force = true

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo, got %d", len(convergedRepos))
	}

	// Verify committed files contain "main" (not SHA-pinned).
	for _, f := range committedFiles {
		content := string(f.Content)
		if strings.Contains(content, sha) {
			t.Errorf("file %s should not contain old SHA %s after branch-ref upgrade", f.Path, sha[:12])
		}
		if !strings.Contains(content, "@main") {
			t.Errorf("file %s should contain @main after branch-ref upgrade", f.Path)
		}
	}
}

// TestConverge_BranchRefConsistentAcrossBatch verifies that all repos
// in a batch with fullsend_ref="main" receive the same ref form —
// not a mix of @SHA and @main. This is validation criterion 2 from
// #6553.
func TestConverge_BranchRefConsistentAcrossBatch(t *testing.T) {
	repoNames := []string{"acme/api", "acme/web", "acme/docs", "acme/infra"}
	fc := newFakeClientForBatch(repoNames...)
	serveGitHubScaffold(fc, shimOwner+"/"+shimRepo, "main")

	m := &Manifest{
		Version:  1,
		Defaults: testInferenceDefaults(),
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "main",
			Repos: []RepoEntry{
				{Name: "acme/api"},
				{Name: "acme/web"},
				{Name: "acme/docs"},
				{Name: "acme/infra"},
			},
		},
	}

	// Track all committed scaffold files per repo.
	type commitRecord struct {
		owner string
		repo  string
		files []forge.TreeFile
	}
	var commits []commitRecord
	var commitMu sync.Mutex
	commitFn := func(_ context.Context, owner, repo string, files []forge.TreeFile, _ bool, _ bool) error {
		commitMu.Lock()
		commits = append(commits, commitRecord{owner: owner, repo: repo, files: files})
		commitMu.Unlock()
		return nil
	}

	cfg := convergeCfgWithDefaults(m)
	cfg.Force = true

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	installed := result.Installed()
	if len(installed) != 4 {
		t.Fatalf("expected 4 installed, got %d", len(installed))
	}

	// Verify all committed files use branch ref "main", not SHA-pinned.
	for _, c := range commits {
		for _, f := range c.files {
			content := string(f.Content)
			if strings.Contains(content, "fullsend-ai/fullsend/") && strings.Contains(content, "@") {
				// Check that the ref is @main, not @SHA.
				if !strings.Contains(content, "@main") {
					t.Errorf("%s/%s file %s uses a non-main ref — expected @main for branch-ref install",
						c.owner, c.repo, f.Path)
				}
			}
		}
	}
}

// TestConverge_RepairsStaleContent verifies that converge detects and
// repairs scaffold files whose content differs from the current
// template, even when the file is present and the ref matches. This
// is the core regression test for #6576.
func TestConverge_RepairsStaleContent(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	// Populate correct scaffold content, then mutate the workflow
	// to simulate a template change between releases.
	populateScaffoldContent(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com")
	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")

	m := newConvergeManifest(repoNames...)

	var committedFiles []forge.TreeFile
	commitFn := func(_ context.Context, _, _ string, files []forge.TreeFile, _ bool, _ bool) error {
		committedFiles = files
		return nil
	}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo (stale content repaired), got %d", len(convergedRepos))
	}

	// Verify a content-drift update action was reported.
	var hasContentUpdate bool
	for _, a := range convergedRepos[0].Actions {
		if a.Action == "update" && strings.Contains(a.Detail, "content differs") {
			hasContentUpdate = true
		}
	}
	if !hasContentUpdate {
		t.Error("expected content drift update action")
		for _, a := range convergedRepos[0].Actions {
			t.Logf("  action: %s %s: %s", a.Component, a.Action, a.Detail)
		}
	}

	// Verify commit was called with the repaired files.
	if len(committedFiles) == 0 {
		t.Fatal("expected commit for stale content repair")
	}

	// Verify the committed workflow has the correct template content
	// (not the stale makeWorkflow content).
	var foundWorkflow bool
	for _, f := range committedFiles {
		if f.Path == ".github/workflows/fullsend.yaml" {
			foundWorkflow = true
			if strings.Contains(string(f.Content), "install_mode: per-repo") &&
				!strings.Contains(string(f.Content), "permissions:") {
				t.Error("committed workflow looks like stale makeWorkflow() content, not the full template")
			}
		}
	}
	if !foundWorkflow {
		t.Error("expected workflow file in committed files")
	}
}

// TestConverge_RepairsStaleContent_DryRun verifies that dry-run mode
// reports content drift without making mutations.
func TestConverge_RepairsStaleContent_DryRun(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	// Install correct scaffold, then stale the workflow.
	populateScaffoldContent(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com")
	fc.FileContents["acme/api/.github/workflows/fullsend.yaml"] = makeWorkflow("v1.0.0")

	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)
	cfg.DryRun = true

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo in dry-run, got %d", len(convergedRepos))
	}

	var hasContentDrift bool
	for _, a := range convergedRepos[0].Actions {
		if a.Action == "update" && strings.Contains(a.Detail, "content differs") {
			hasContentDrift = true
		}
	}
	if !hasContentDrift {
		t.Error("expected content drift action in dry-run")
	}
	if sc.called {
		t.Error("scaffold commit should not be called in dry-run mode")
	}
}

// TestConverge_StaticVariableValueCheck verifies that converge checks
// values (not just presence) for all static variables, including
// FULLSEND_GCP_REGION and FULLSEND_REVIEW_CLIENT_ID.
func TestConverge_StaticVariableValueCheck(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	// Install correct scaffold content.
	populateScaffoldContent(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com")

	// Set GCP_REGION to a value other than the declared region — should be
	// detected as drift.
	fc.VariableValues["acme/api/FULLSEND_GCP_REGION"] = "europe-west1"

	m := newConvergeManifest(repoNames...)
	m.Defaults.Config = mustManagedConfig(t, "inference:\n  region: us-central1\n")
	fc.FileContents["acme/api/"+preset.OverlayPath] = mustDesiredManaged(t, m, "acme", "api")
	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	convergedRepos := result.Converged()
	if len(convergedRepos) != 1 {
		t.Fatalf("expected 1 converged repo (region drift), got %d", len(convergedRepos))
	}

	var hasRegionUpdate bool
	for _, a := range convergedRepos[0].Actions {
		if a.Component == "var:FULLSEND_GCP_REGION" && a.Action == "update" {
			hasRegionUpdate = true
		}
	}
	if !hasRegionUpdate {
		t.Error("expected update action for drifted FULLSEND_GCP_REGION")
		for _, a := range convergedRepos[0].Actions {
			t.Logf("  action: %s %s: %s", a.Component, a.Action, a.Detail)
		}
	}

	// Verify the variable was updated on the forge.
	val := fc.VariableValues["acme/api/FULLSEND_GCP_REGION"]
	if val != "us-central1" {
		t.Errorf("FULLSEND_GCP_REGION = %q, want %q", val, "us-central1")
	}
}

// TestConverge_OrphanProgressWarnings verifies that converge emits
// progress warnings for orphan files and variables so that
// repos install --dry-run surfaces the same findings as repos status.
func TestConverge_OrphanProgressWarnings(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")

	// Populate scaffold content so there is no content drift.
	populateScaffoldContent(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com")

	// Add an orphan file: a .yml-extension workflow that the current
	// template does not produce (templates use .yaml).
	fc.FileContents["acme/api/.github/workflows/fullsend.yml"] = []byte("old workflow")

	// Add an orphan variable: a FULLSEND_-prefixed variable not in the
	// managed set.
	fc.VariableValues["acme/api/FULLSEND_OLD_FEATURE"] = "enabled"

	m := newConvergeManifest(repoNames...)
	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)
	cfg.DryRun = true

	// Use a recording progress callback instead of noopProgress.
	var mu sync.Mutex
	type progressCall struct {
		repo, phase, message string
	}
	var calls []progressCall
	recordProgress := func(repo, phase, message string) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, progressCall{repo, phase, message})
	}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), recordProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	// Collect all results once for reuse below.
	allResults := slices.Concat(result.Converged(), result.AlreadyCurrent(), result.Failed())

	// Orphan actions should be recorded.
	var orphanActions []ComponentAction
	for _, r := range allResults {
		for _, a := range r.Actions {
			if a.Action == "orphan" {
				orphanActions = append(orphanActions, a)
			}
		}
	}
	if len(orphanActions) == 0 {
		t.Fatal("expected orphan actions, got none")
	}

	// Verify progress() was called with phase="warning" for orphan file.
	var hasOrphanFileWarning bool
	for _, c := range calls {
		if c.phase == "warning" && strings.Contains(c.message, "Orphan file") {
			hasOrphanFileWarning = true
		}
	}
	if !hasOrphanFileWarning {
		t.Error("expected progress warning for orphan file")
		for _, c := range calls {
			t.Logf("  progress: repo=%s phase=%s msg=%s", c.repo, c.phase, c.message)
		}
	}

	// Verify progress() was called with phase="warning" for orphan variable.
	var hasOrphanVarWarning bool
	for _, c := range calls {
		if c.phase == "warning" && strings.Contains(c.message, "Orphan variable") {
			hasOrphanVarWarning = true
		}
	}
	if !hasOrphanVarWarning {
		t.Error("expected progress warning for orphan variable")
		for _, c := range calls {
			t.Logf("  progress: repo=%s phase=%s msg=%s", c.repo, c.phase, c.message)
		}
	}

	// Verify orphan actions are NOT counted toward the converged flag.
	// Line 653 excludes action=="orphan" from hasAction, so a repo
	// with only orphan (and "none") actions should be "already current".
	// This test has content drift too, so we check through the actions
	// of whatever bucket the repo lands in.
	var orphanCountsAsConverge bool
	for _, r := range allResults {
		onlyOrphansAndNone := true
		for _, a := range r.Actions {
			if a.Action != "orphan" && a.Action != "none" {
				onlyOrphansAndNone = false
				break
			}
		}
		if onlyOrphansAndNone && r.Converged {
			orphanCountsAsConverge = true
		}
	}
	if orphanCountsAsConverge {
		t.Error("a repo with only orphan/none actions should not be marked converged")
	}
}

func TestConverge_ExplicitWIFProviderUsedForAllRepos(t *testing.T) {
	repoNames := []string{"acme/api", "acme/web"}
	fc := newFakeClientForBatch(repoNames...)
	m := newConvergeManifest(repoNames...)

	sc := &fakeScaffoldCommit{}
	explicitWIF := "projects/999/locations/global/workloadIdentityPools/fullsend-inference/providers/github-oidc"
	cfg := ConvergeConfig{
		Manifest:         m,
		MaxConcurrency:   4,
		Direct:           true,
		InferenceProject: "test-inference",
		WIFProvider:      explicitWIF,
	}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	installed := result.Installed()
	if len(installed) != 2 {
		t.Errorf("expected 2 installed, got %d", len(installed))
	}
	for _, r := range installed {
		if r.WIFProvider != explicitWIF {
			t.Errorf("repo %s/%s: expected WIFProvider=%q, got %q",
				r.Owner, r.Repo, explicitWIF, r.WIFProvider)
		}
	}
	if len(result.Failed()) != 0 {
		for _, f := range result.Failed() {
			t.Errorf("unexpected failure: %s/%s: %v", f.Owner, f.Repo, f.Error)
		}
	}
}

func TestConverge_ExplicitWIFProviderSkipsCollisionCheck(t *testing.T) {
	// Use repo names that would collide via BuildRepoProviderID's
	// 32-char truncation (if per-repo derivation was used). With an
	// explicit WIF provider, this must not cause a collision error.
	repoNames := []string{"acme/api", "acme/web"}
	fc := newFakeClientForBatch(repoNames...)
	m := newConvergeManifest(repoNames...)

	sc := &fakeScaffoldCommit{}
	explicitWIF := "projects/999/locations/global/workloadIdentityPools/fullsend-inference/providers/github-oidc"
	cfg := ConvergeConfig{
		Manifest:         m,
		MaxConcurrency:   4,
		Direct:           true,
		InferenceProject: "test-inference",
		WIFProvider:      explicitWIF,
		// No InferenceProjectNumber — not needed with explicit WIF provider.
	}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	if len(result.Failed()) != 0 {
		for _, f := range result.Failed() {
			t.Errorf("unexpected failure (should not have collision check): %s/%s: %v",
				f.Owner, f.Repo, f.Error)
		}
	}
}

func TestConverge_ExplicitWIFProviderNoProjectNumberRequired(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	m := newConvergeManifest(repoNames...)

	sc := &fakeScaffoldCommit{}
	cfg := ConvergeConfig{
		Manifest:         m,
		MaxConcurrency:   4,
		Direct:           true,
		InferenceProject: "test-inference",
		WIFProvider:      "projects/999/locations/global/workloadIdentityPools/fullsend-inference/providers/github-oidc",
		// InferenceProjectNumber intentionally empty — should work.
	}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	if len(result.Failed()) != 0 {
		for _, f := range result.Failed() {
			t.Errorf("unexpected failure: %s/%s: %v", f.Owner, f.Repo, f.Error)
		}
	}
	installed := result.Installed()
	if len(installed) != 1 {
		t.Errorf("expected 1 installed, got %d", len(installed))
	}
}

func TestConverge_NoWIFProviderFallsBackToPerRepo(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	m := newConvergeManifest(repoNames...)

	sc := &fakeScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)
	// WIFProvider not set — should derive per-repo provider IDs.

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	installed := result.Installed()
	if len(installed) != 1 {
		t.Fatalf("expected 1 installed, got %d", len(installed))
	}

	// Per-repo WIF should use BuildRepoProviderID, not be empty.
	if installed[0].WIFProvider == "" {
		t.Error("expected non-empty WIFProvider from per-repo derivation")
	}
	if !strings.Contains(installed[0].WIFProvider, "123456789") {
		t.Errorf("expected WIFProvider to contain project number 123456789, got %q",
			installed[0].WIFProvider)
	}
}

func TestConverge_WIFProviderRequiresInferenceProject(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	m := newConvergeManifest(repoNames...)

	sc := &fakeScaffoldCommit{}
	cfg := ConvergeConfig{
		Manifest:       m,
		MaxConcurrency: 4,
		Direct:         true,
		WIFProvider:    "projects/999/locations/global/workloadIdentityPools/fullsend-inference/providers/github-oidc",
		// InferenceProject intentionally empty — should be rejected.
	}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	failed := result.Failed()
	if len(failed) != 1 {
		t.Fatalf("expected the repository to fail when a WIF provider has no project, got %+v", result.Results)
	}
	if !strings.Contains(failed[0].Error.Error(), "requires a GCP project") {
		t.Errorf("unexpected error message: %v", failed[0].Error)
	}
	if sc.called || len(fc.CreatedSecrets) != 0 {
		t.Errorf("expected no writes, got committed=%v secrets=%v", sc.called, fc.CreatedSecrets)
	}
}

func TestConverge_InvalidWIFProviderRejectedBeforeWrites(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		t.Run(fmt.Sprintf("dryRun=%v", dryRun), func(t *testing.T) {
			repoNames := []string{"acme/api"}
			fc := newFakeClientForBatch(repoNames...)
			// An existing credential must survive the rejected call.
			fc.Secrets["acme/api/"+forge.SecretOpenAIAPIKey] = true
			m := newConvergeManifest(repoNames...)

			sc := &fakeScaffoldCommit{}
			cfg := ConvergeConfig{
				Manifest:         m,
				MaxConcurrency:   4,
				Direct:           true,
				DryRun:           dryRun,
				InferenceProject: "test-inference",
				WIFProvider:      "not-a-wif-provider",
			}

			_, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
			if err == nil {
				t.Fatal("expected error for malformed WIF provider")
			}
			if !strings.Contains(err.Error(), "not a valid WIF provider") {
				t.Errorf("unexpected error: %v", err)
			}
			if len(fc.CreatedSecrets) != 0 || len(fc.DeletedSecrets) != 0 {
				t.Errorf("expected no secret writes or deletions, got created=%v deleted=%v",
					fc.CreatedSecrets, fc.DeletedSecrets)
			}
		})
	}
}

func TestConverge_ManifestVendorFieldSetsVendorBinary(t *testing.T) {
	v := true
	m := &Manifest{
		Version:  1,
		Defaults: DefaultsConfig{Vendor: &v, Inference: InferenceSettings{Auth: InferenceAuthVertexWIF}},
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v1.0.0",
			Repos:       []RepoEntry{{Name: "acme/api"}},
		},
	}

	fc := newFakeClientForBatch("acme/api")
	sc := &spyScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	installed := result.Installed()
	if len(installed) != 1 {
		t.Errorf("expected 1 installed, got %d", len(installed))
	}
	if len(result.Failed()) != 0 {
		t.Errorf("expected 0 failed, got %d", len(result.Failed()))
	}
	sc.assertVendoredWorkflow(t)
}

func TestConverge_EntryVendorFalseDisablesDefaultsVendor(t *testing.T) {
	v := true
	f := false
	m := &Manifest{
		Version:  1,
		Defaults: DefaultsConfig{Vendor: &v, Inference: InferenceSettings{Auth: InferenceAuthVertexWIF}},
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v1.0.0",
			Repos:       []RepoEntry{{Name: "acme/api", Vendor: &f}},
		},
	}

	fc := newFakeClientForBatch("acme/api")
	sc := &spyScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	installed := result.Installed()
	if len(installed) != 1 {
		t.Errorf("expected 1 installed, got %d", len(installed))
	}
	if len(result.Failed()) != 0 {
		t.Errorf("expected 0 failed, got %d", len(result.Failed()))
	}
	sc.assertNonVendoredWorkflow(t)
}

func TestConverge_VendorGitLabFailsBeforeCommit(t *testing.T) {
	v := true
	defaults := testInferenceDefaults()
	defaults.Vendor = &v
	m := &Manifest{
		Version:  1,
		Defaults: defaults,
		GitLab: &PlatformConfig{
			URL:         "https://gitlab.example.com",
			FullsendRef: "v1.0.0",
			Repos:       []RepoEntry{{Name: "acme/api"}},
		},
	}

	fc := newFakeClientForBatch("acme/api")
	sc := &fakeScaffoldCommit{}
	cfg := ConvergeConfig{
		Manifest:               m,
		MaxConcurrency:         4,
		Direct:                 true,
		InferenceProject:       "test-inference",
		InferenceProjectNumber: "123456789",
	}

	var warnings []string
	progress := func(repo, phase, msg string) {
		if phase == "vendor" {
			warnings = append(warnings, msg)
		}
	}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), progress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}

	if len(result.Failed()) != 1 || sc.called {
		t.Fatalf("unsupported vendor mode must fail before committing: %+v", result)
	}
}

func TestWorkflowPresent(t *testing.T) {
	if workflowPresent(nil) {
		t.Error("nil components should not report workflow present")
	}
	if workflowPresent([]ComponentStatus{
		{Name: "secret:FULLSEND_GCP_PROJECT_ID", Present: true},
		{Name: "var:FULLSEND_GCP_REGION", Present: true},
	}) {
		t.Error("secrets/vars without workflow should not report workflow present")
	}
	if !workflowPresent([]ComponentStatus{
		{Name: "workflow", Present: true},
	}) {
		t.Error("present workflow component should report workflow present")
	}
	if workflowPresent([]ComponentStatus{
		{Name: "workflow", Present: false},
	}) {
		t.Error("absent workflow component should not report workflow present")
	}
}

func gitlabRequiredScaffoldPaths() []string {
	return []string{
		fullsendPipelineInclude,
		".gitlab/ci/fullsend-agent.yml",
		".gitlab/ci/fullsend-poll.yml",
		".gitlab/ci/fullsend-dispatcher.yml",
		".gitlab/ci/scripts/trust-ci-server-ca.sh",
		".gitlab/ci/scripts/pin-ci-job-identity.sh",
		".gitlab/ci/scripts/select-gitlab-role-token.sh",
		".gitlab/ci/scripts/install-fullsend-cli.sh",
		".gitlab/ci/scripts/run-poll-job.sh",
		".gitlab/ci/scripts/run-dispatcher-job.sh",
		".gitlab/ci/scripts/run-agent-job.sh",
		".gitlab/ci/scripts/checkout-mr-source.sh",
		".fullsend/config.yaml",
		".gitlab-ci.yml",
	}
}

func assertGitLabScaffoldComplete(t *testing.T, files []forge.TreeFile) {
	t.Helper()
	paths := make(map[string]bool, len(files))
	for _, f := range files {
		paths[f.Path] = true
		if f.Path == fullsendDispatchInclude && !f.Delete {
			t.Errorf("fresh GitLab scaffold must not include obsolete %q", fullsendDispatchInclude)
		}
	}
	for _, expected := range gitlabRequiredScaffoldPaths() {
		if !paths[expected] {
			t.Errorf("missing required GitLab scaffold file %q", expected)
		}
	}
}

// TestConverge_GitLab_RerunBeforeInitMergeReusesFreshInstallPath
// reproduces #7417: variables/secrets written before the initialization
// MR merges must not flip the second run onto the upgrade path.
func TestConverge_GitLab_RerunBeforeInitMergeReusesFreshInstallPath(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	cfg := gitlabConvergeCfg("acme/api")
	cfg.Direct = false

	sc := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("first Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("first Converge() failed: %v", result.Failed()[0].Error)
	}
	if len(result.Installed()) != 1 {
		t.Fatalf("first Converge() expected 1 installed, got %d", len(result.Installed()))
	}
	if !result.Installed()[0].NeedsGitLabPostInstall {
		t.Error("first Converge() expected NeedsGitLabPostInstall=true: nothing existed before this run, so bot token/schedule setup must run")
	}
	sc.mu.Lock()
	firstFiles := append([]forge.TreeFile(nil), sc.files...)
	firstInstalled := append([]bool(nil), sc.installed...)
	sc.mu.Unlock()
	if len(firstInstalled) != 1 {
		t.Fatalf("first Converge() expected 1 scaffold commit, got %d", len(firstInstalled))
	}
	if firstInstalled[0] {
		t.Error("first Converge() passed installed=true; want fresh-install metadata")
	}
	assertGitLabScaffoldComplete(t, firstFiles)

	// Simulate the CLI's GitLab post-install step (bot token + pipeline
	// schedule setup) succeeding after the first run, since that setup
	// lives outside Converge and NeedsGitLabPostInstall=true is what
	// triggers it. Converge alone never writes these artifacts.
	fc.Secrets["acme/api/"+forge.SecretForgeToken] = true
	fc.PipelineSchedules["acme/api"] = []forge.PipelineSchedule{
		{ID: 1, Description: "fullsend slash poll"},
		{ID: 2, Description: "fullsend event poll"},
	}

	// Second run with the same default-branch state: secrets and the
	// GitLab post-install artifacts exist from the first run, but the
	// workflow file is still absent from the default branch.
	sc2 := &spyScaffoldCommit{}
	result2, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc2.fn(), noopProgress)
	if err != nil {
		t.Fatalf("second Converge() error: %v", err)
	}
	if len(result2.Failed()) != 0 {
		t.Fatalf("second Converge() failed: %v", result2.Failed()[0].Error)
	}
	if len(result2.Installed()) != 1 {
		t.Fatalf("second Converge() expected 1 installed (still no workflow on default branch), got installed=%d converged=%d current=%d",
			len(result2.Installed()), len(result2.Converged()), len(result2.AlreadyCurrent()))
	}
	// #7417's re-run scenario: variables/secrets/bot token already exist
	// from the first run. Installed stays true (workflow still absent),
	// but re-running GitLab post-install (bot token + schedule setup)
	// would revoke and recreate the live fullsend-bot PAT and pipeline
	// schedules — it must not run a second time.
	if result2.Installed()[0].NeedsGitLabPostInstall {
		t.Error("second Converge() expected NeedsGitLabPostInstall=false: components already existed from the first run, so bot token/schedule setup must not re-run")
	}
	sc2.mu.Lock()
	secondFiles := append([]forge.TreeFile(nil), sc2.files...)
	secondInstalled := append([]bool(nil), sc2.installed...)
	sc2.mu.Unlock()
	if len(secondInstalled) != 1 {
		t.Fatalf("second Converge() expected 1 scaffold commit, got %d", len(secondInstalled))
	}
	if secondInstalled[0] {
		t.Error("second Converge() passed installed=true; would select a bump branch instead of fullsend/scaffold-install")
	}
	assertGitLabScaffoldComplete(t, secondFiles)
}

// TestConverge_PartialSecretsWithoutWorkflowStayOnFreshInstallPath covers
// the anyComponentPresent false-positive: a leftover secret from a
// previous incomplete run must not select the upgrade path.
func TestConverge_PartialSecretsWithoutWorkflowStayOnFreshInstallPath(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	fc.Secrets["acme/api/"+forge.SecretGCPProjectID] = true
	fc.Secrets["acme/api/"+forge.SecretGCPWIFProvider] = true
	fc.VariableValues["acme/api/"+forge.VarGCPRegion] = "us-central1"

	cfg := gitlabConvergeCfg("acme/api")
	cfg.Direct = false
	sc := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("Converge() failed: %v", result.Failed()[0].Error)
	}
	if len(result.Installed()) != 1 {
		t.Fatalf("expected 1 installed (workflow missing), got installed=%d converged=%d current=%d",
			len(result.Installed()), len(result.Converged()), len(result.AlreadyCurrent()))
	}
	sc.mu.Lock()
	installedFlags := append([]bool(nil), sc.installed...)
	files := append([]forge.TreeFile(nil), sc.files...)
	sc.mu.Unlock()
	if len(installedFlags) != 1 {
		t.Fatalf("expected 1 scaffold commit, got %d", len(installedFlags))
	}
	if installedFlags[0] {
		t.Error("passed installed=true despite missing workflow; would open a bump MR")
	}
	assertGitLabScaffoldComplete(t, files)
}

// TestConverge_GitLab_NeedsPostInstallSurvivesUnrelatedSecrets covers a
// review finding on #7418: NeedsGitLabPostInstall must be gated on the
// GitLab-specific post-install artifacts (the bot token secret and
// pipeline schedules), not on any probed component being present. A
// retry after Install() succeeded but the GitLab post-install step
// failed (or never ran) must still report NeedsGitLabPostInstall=true so
// the retry actually repairs the missing bot token/schedules, instead of
// silently skipping them just because unrelated GCP inference secrets
// already exist.
func TestConverge_GitLab_NeedsPostInstallSurvivesUnrelatedSecrets(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	fc.Secrets["acme/api/"+forge.SecretGCPProjectID] = true
	fc.Secrets["acme/api/"+forge.SecretGCPWIFProvider] = true

	cfg := gitlabConvergeCfg("acme/api")
	cfg.Direct = false
	sc := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("Converge() failed: %v", result.Failed()[0].Error)
	}
	if len(result.Installed()) != 1 {
		t.Fatalf("expected 1 installed, got %d", len(result.Installed()))
	}
	if !result.Installed()[0].NeedsGitLabPostInstall {
		t.Error("expected NeedsGitLabPostInstall=true: pre-existing GCP inference secrets must not mask missing GitLab pipeline schedules")
	}
}

// TestConverge_GitLab_NeedsPostInstallFlagsForPartialArtifacts covers a
// leftover shared-token secret: it does not restore bot-token recovery,
// and post-install is gated only on missing pipeline schedules.
func TestConverge_GitLab_NeedsPostInstallFlagsForPartialArtifacts(t *testing.T) {
	tests := []struct {
		name            string
		seed            func(fc *forge.FakeClient, full string)
		wantSchedules   bool
		wantPostInstall bool
	}{
		{
			name: "leftover shared token present, schedules missing",
			seed: func(fc *forge.FakeClient, full string) {
				fc.Secrets[full+"/"+forge.SecretForgeToken] = true
			},
			wantSchedules:   true,
			wantPostInstall: true,
		},
		{
			name: "schedules present, leftover shared token missing",
			seed: func(fc *forge.FakeClient, full string) {
				fc.PipelineSchedules[full] = []forge.PipelineSchedule{
					{ID: 1, Description: "fullsend slash poll"},
					{ID: 2, Description: "fullsend event poll"},
				}
			},
			wantSchedules:   false,
			wantPostInstall: false,
		},
		{
			name: "leftover shared token plus only one schedule present",
			seed: func(fc *forge.FakeClient, full string) {
				fc.Secrets[full+"/"+forge.SecretForgeToken] = true
				fc.PipelineSchedules[full] = []forge.PipelineSchedule{
					{Description: "fullsend slash poll"},
				}
			},
			wantSchedules:   true,
			wantPostInstall: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := newFakeClientForBatch("acme/api")
			tt.seed(fc, "acme/api")

			cfg := gitlabConvergeCfg("acme/api")
			cfg.Direct = false
			sc := &spyScaffoldCommit{}
			result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
			if err != nil {
				t.Fatalf("Converge() error: %v", err)
			}
			if len(result.Failed()) != 0 {
				t.Fatalf("Converge() failed: %v", result.Failed()[0].Error)
			}
			if len(result.Installed()) != 1 {
				t.Fatalf("expected 1 installed, got %d", len(result.Installed()))
			}
			got := result.Installed()[0]
			if got.NeedsGitLabPipelineSchedules != tt.wantSchedules {
				t.Errorf("NeedsGitLabPipelineSchedules = %v, want %v", got.NeedsGitLabPipelineSchedules, tt.wantSchedules)
			}
			if got.NeedsGitLabPostInstall != tt.wantPostInstall {
				t.Errorf("NeedsGitLabPostInstall = %v, want %v", got.NeedsGitLabPostInstall, tt.wantPostInstall)
			}
		})
	}
}

func TestConverge_GitLab_ExistingRepoReportsSharedCredentialRecovery(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	delete(fc.Secrets, "acme/api/"+forge.SecretForgeToken)

	result, err := Converge(context.Background(), gitlabConvergeCfg("acme/api"), newTestClientFactory(fc), (&spyScaffoldCommit{}).fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("Converge() failed: %v", result.Failed()[0].Error)
	}
	if len(result.Results) != 1 {
		t.Fatalf("expected one result, got installed=%d converged=%d current=%d", len(result.Installed()), len(result.Converged()), len(result.AlreadyCurrent()))
	}
	got := result.Results[0]
	if got.NeedsGitLabPostInstall {
		t.Fatalf("legacy shared-token recovery must be disabled, got post-install:%v", got.NeedsGitLabPostInstall)
	}
}

func TestConverge_GitLab_ExistingRepoAddsMissingScheduleWithoutDeletingExisting(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	fc.PipelineSchedules["acme/api"] = []forge.PipelineSchedule{{ID: 41, Description: "fullsend slash poll", Active: true}}

	result, err := Converge(context.Background(), gitlabConvergeCfg("acme/api"), newTestClientFactory(fc), (&spyScaffoldCommit{}).fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 0 {
		t.Fatalf("Converge() failed: %v", result.Failed()[0].Error)
	}
	if len(fc.DeletedScheduleIDs) != 0 {
		t.Fatalf("convergence deleted existing schedules: %v", fc.DeletedScheduleIDs)
	}
	var found bool
	for _, schedule := range fc.PipelineSchedules["acme/api"] {
		if schedule.ID == 41 {
			found = true
		}
	}
	if !found {
		t.Fatal("convergence removed the existing schedule")
	}
}

// TestGitlabSchedulesPresent covers partial GitLab post-install schedule
// states. Post-install is schedules-only after shared-token bot-PAT setup
// was removed; leftover FULLSEND_FORGE_TOKEN must not count as done.
func TestGitlabSchedulesPresent(t *testing.T) {
	specs := PipelineScheduleSpecs()
	if len(specs) < 2 {
		t.Fatalf("expected at least 2 pipeline schedule specs, got %d", len(specs))
	}
	tokenComponent := "secret:" + forge.SecretForgeToken
	schedule0 := specs[0].ComponentName
	schedule1 := specs[1].ComponentName

	tests := []struct {
		name       string
		components []ComponentStatus
		want       bool
	}{
		{
			name:       "nil components",
			components: nil,
			want:       false,
		},
		{
			name:       "empty components",
			components: []ComponentStatus{},
			want:       false,
		},
		{
			name: "GCP secrets only (unrelated to GitLab post-install)",
			components: []ComponentStatus{
				{Name: "secret:" + forge.SecretGCPProjectID, Present: true},
				{Name: "secret:" + forge.SecretGCPWIFProvider, Present: true},
			},
			want: false,
		},
		{
			name: "leftover shared token only, no schedules",
			components: []ComponentStatus{
				{Name: tokenComponent, Present: true},
			},
			want: false,
		},
		{
			name: "both schedules present",
			components: []ComponentStatus{
				{Name: schedule0, Present: true},
				{Name: schedule1, Present: true},
			},
			want: true,
		},
		{
			name: "leftover shared token plus only the first schedule",
			components: []ComponentStatus{
				{Name: tokenComponent, Present: true},
				{Name: schedule0, Present: true},
			},
			want: false,
		},
		{
			name: "leftover shared token plus both schedules",
			components: []ComponentStatus{
				{Name: tokenComponent, Present: true},
				{Name: schedule0, Present: true},
				{Name: schedule1, Present: true},
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := gitlabSchedulesPresent(tt.components); got != tt.want {
				t.Errorf("gitlabSchedulesPresent(%+v) = %v, want %v", tt.components, got, tt.want)
			}
		})
	}
}

// presetYAMLWithRoles is a config preset that declares its own roles, used
// to constrain converge.go's fresh-install overlay-shadowing guard (the
// `installRoles = nil` branch): a preset-owned roles list must only take
// effect through the overlay -> base layered accessor chain when the
// overlay itself leaves roles unset.
const presetYAMLWithRoles = "version: \"1\"\n" +
	"roles:\n  - triage\n  - review\n"

func TestConverge_PresetFreshInstallWritesBaseAndOverlay(t *testing.T) {
	presetPath := writePresetFile(t, presetYAMLWithRoles)
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	m := newConvergeManifest(repoNames...)
	m.Defaults.ConfigBase.Source = presetPath

	sc := &spyScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Installed()) != 1 {
		t.Fatalf("expected 1 installed, got %d", len(result.Installed()))
	}

	var overlayYAML, baseYAML []byte
	for _, f := range sc.files {
		switch f.Path {
		case ".fullsend/config.base.yaml":
			baseYAML = f.Content
			if string(f.Content) != presetYAMLWithRoles {
				t.Errorf("base content = %q, want preset bytes", f.Content)
			}
		case ".fullsend/config.yaml":
			overlayYAML = f.Content
		}
	}
	if baseYAML == nil {
		t.Error("fresh install with declared preset must write config.base.yaml")
	}
	if overlayYAML == nil {
		t.Fatal("fresh install must still write config.yaml overlay")
	}

	// The manifest declares no roles. The overlay must leave roles unset
	// so the preset's own roles take effect via the overlay -> base
	// layered accessor chain, instead of the fleet-wide default roles
	// shadowing them (converge.go's installRoles = nil branch). Deleting
	// or inverting that branch would still pass with only a
	// file-existence assertion, so this asserts both the raw overlay
	// bytes and the effective layered roles.
	if strings.Contains(string(overlayYAML), "roles:") {
		t.Errorf("overlay must not set roles when the preset owns them and the manifest declares none: %s", overlayYAML)
	}
	effective, err := config.ParsePerRepoConfigWriterLayered(overlayYAML, baseYAML)
	if err != nil {
		t.Fatalf("composing layered config: %v", err)
	}
	if got, want := effective.ConfigRoles(), []string{"triage", "review"}; !slices.Equal(got, want) {
		t.Errorf("effective roles = %v, want preset roles %v (preset must not be shadowed by default roles)", got, want)
	}
}

// TestConverge_PresetFreshInstallManifestRolesWritesOverlay is the
// counterpart to TestConverge_PresetFreshInstallWritesBaseAndOverlay for
// roles declared in the manifest: roles in config.roles of repos.yaml are
// written into the overlay and take effect over the preset's own roles.
func TestConverge_PresetFreshInstallManifestRolesWritesOverlay(t *testing.T) {
	presetPath := writePresetFile(t, presetYAMLWithRoles)
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	m := newConvergeManifest(repoNames...)
	m.Defaults.ConfigBase.Source = presetPath
	m.Defaults.Config = mustManagedConfig(t, "roles: [fix]\n")

	sc := &spyScaffoldCommit{}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Installed()) != 1 {
		t.Fatalf("expected 1 installed, got %d", len(result.Installed()))
	}

	var overlayYAML, baseYAML []byte
	for _, f := range sc.files {
		switch f.Path {
		case ".fullsend/config.base.yaml":
			baseYAML = f.Content
		case ".fullsend/config.yaml":
			overlayYAML = f.Content
		}
	}
	if overlayYAML == nil {
		t.Fatal("fresh install must write config.yaml overlay")
	}

	if !strings.Contains(string(overlayYAML), "roles:") {
		t.Errorf("overlay must set roles declared in the manifest: %s", overlayYAML)
	}
	effective, err := config.ParsePerRepoConfigWriterLayered(overlayYAML, baseYAML)
	if err != nil {
		t.Fatalf("composing layered config: %v", err)
	}
	if got, want := effective.ConfigRoles(), []string{"fix"}; !slices.Equal(got, want) {
		t.Errorf("effective roles = %v, want manifest roles %v (must not be shadowed by the preset)", got, want)
	}
}

func TestConverge_PresetIdempotentWhenUnchanged(t *testing.T) {
	presetPath := writePresetFile(t, testPresetYAML)
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")
	populateScaffoldContent(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com")
	fc.FileContents["acme/api/.fullsend/config.base.yaml"] = []byte(testPresetYAML)

	overlayBefore := fc.FileContents["acme/api/.fullsend/config.yaml"]
	m := newConvergeManifest(repoNames...)
	m.Defaults.ConfigBase.Source = presetPath

	committed := false
	commitFn := func(_ context.Context, _, _ string, files []forge.TreeFile, _ bool, _ bool) error {
		committed = true
		for _, f := range files {
			if f.Path == ".fullsend/config.yaml" {
				t.Error("idempotent preset converge must not rewrite overlay")
			}
		}
		return nil
	}
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(m))

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.AlreadyCurrent()) != 1 {
		t.Errorf("expected 1 already current, got %d (actions: %v)", len(result.AlreadyCurrent()), result.Results[0].Actions)
	}
	if committed {
		t.Error("should not commit when declared preset matches installed base")
	}
	if got := fc.FileContents["acme/api/.fullsend/config.yaml"]; string(got) != string(overlayBefore) {
		t.Error("overlay must be preserved when preset is unchanged")
	}
}

func TestConverge_PresetChangeReplacesBasePreservesOverlay(t *testing.T) {
	presetPath := writePresetFile(t, testPresetYAML)
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")
	populateScaffoldContent(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com")
	fc.FileContents["acme/api/.fullsend/config.base.yaml"] = []byte("version: \"1\"\nruntime: pi\n")
	// The installed overlay already carries the ownership marker and
	// matches the managed body, so only the base layer changes.
	overlay := emptyManagedOverlay(t)
	fc.FileContents["acme/api/.fullsend/config.yaml"] = overlay

	m := newConvergeManifest(repoNames...)
	m.Defaults.ConfigBase.Source = presetPath

	var committedFiles []forge.TreeFile
	commitFn := func(_ context.Context, _, _ string, files []forge.TreeFile, _ bool, _ bool) error {
		committedFiles = files
		return nil
	}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Converged()) != 1 {
		t.Fatalf("expected 1 converged, got %d (err=%v actions=%v)", len(result.Converged()), result.Results[0].Error, result.Results[0].Actions)
	}

	var sawBase, sawOverlay bool
	for _, f := range committedFiles {
		switch f.Path {
		case ".fullsend/config.base.yaml":
			sawBase = true
			if string(f.Content) != testPresetYAML {
				t.Errorf("base content = %q, want new preset", f.Content)
			}
		case ".fullsend/config.yaml":
			sawOverlay = true
		}
	}
	if !sawBase {
		t.Error("changed preset must replace config.base.yaml")
	}
	if sawOverlay {
		t.Error("changed preset must not rewrite overlay")
	}
	if got := fc.FileContents["acme/api/.fullsend/config.yaml"]; string(got) != string(overlay) {
		t.Error("overlay bytes must survive preset replacement")
	}
}

func TestConverge_PresetHashMismatchFailsBeforeApply(t *testing.T) {
	presetPath := writePresetFile(t, testPresetYAML)
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")
	populateScaffoldContent(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com")

	m := newConvergeManifest(repoNames...)
	m.Defaults.ConfigBase.Source = presetPath
	m.Defaults.ConfigBase.SHA256 = strings.Repeat("0", 64)

	committed := false
	commitFn := func(_ context.Context, _, _ string, _ []forge.TreeFile, _ bool, _ bool) error {
		committed = true
		return nil
	}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 1 {
		t.Fatalf("expected 1 failed, got %d", len(result.Failed()))
	}
	if result.Failed()[0].Error == nil || !strings.Contains(result.Failed()[0].Error.Error(), "hash mismatch") {
		t.Errorf("expected hash mismatch error, got %v", result.Failed()[0].Error)
	}
	if committed {
		t.Error("hash mismatch must fail before applying changes")
	}
}

func TestConverge_PresetInvalidSourceFailsBeforeApply(t *testing.T) {
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")
	populateScaffoldContent(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com")

	m := newConvergeManifest(repoNames...)
	m.Defaults.ConfigBase.Source = "/nonexistent/preset.yaml"

	committed := false
	commitFn := func(_ context.Context, _, _ string, _ []forge.TreeFile, _ bool, _ bool) error {
		committed = true
		return nil
	}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Failed()) != 1 {
		t.Fatalf("expected 1 failed, got %d", len(result.Failed()))
	}
	if committed {
		t.Error("invalid source must fail before applying changes")
	}
}

func TestConverge_NoPresetExistingBaseBlocks(t *testing.T) {
	for _, tc := range []struct {
		name      string
		installed bool
		dryRun    bool
	}{
		{name: "repeat install", installed: true},
		{name: "repeat install dry run", installed: true, dryRun: true},
		{name: "fresh install", installed: false},
		{name: "fresh install dry run", installed: false, dryRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repoNames := []string{"acme/api"}
			fc := newFakeClientForBatch(repoNames...)
			if tc.installed {
				markFullyInstalled(fc, "acme", "api")
				populateScaffoldContent(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com")
			}
			fc.FileContents["acme/api/.fullsend/config.base.yaml"] = []byte(testPresetYAML)

			m := newConvergeManifest(repoNames...)
			committed := false
			commitFn := func(_ context.Context, _, _ string, _ []forge.TreeFile, _ bool, _ bool) error {
				committed = true
				return nil
			}
			cfg := withoutInferenceInputs(convergeCfgWithDefaults(m))
			cfg.DryRun = tc.dryRun

			varsBefore := len(fc.VariableValues) + len(fc.Secrets)
			result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, noopProgress)
			if err != nil {
				t.Fatalf("Converge() error: %v", err)
			}
			failures := result.Failed()
			if len(failures) != 1 {
				t.Fatalf("expected 1 failure, got %d", len(failures))
			}
			msg := failures[0].Error.Error()
			for _, want := range []string{"no config_base preset is declared", "declare a config_base source", "acme/api"} {
				if !strings.Contains(msg, want) {
					t.Errorf("error %q missing %q", msg, want)
				}
			}
			if committed {
				t.Error("undeclared base must block writes")
			}
			if got := len(fc.VariableValues) + len(fc.Secrets); got != varsBefore {
				t.Errorf("variables/secrets written despite undeclared base: %d -> %d", varsBefore, got)
			}
			if got := string(fc.FileContents["acme/api/.fullsend/config.base.yaml"]); got != testPresetYAML {
				t.Errorf("existing base was modified: %q", got)
			}
		})
	}
}

func TestConverge_GitLab_PresetChangeReplacesBase(t *testing.T) {
	presetPath := writePresetFile(t, testPresetYAML)
	fc := newFakeClientForBatch("acme/api")
	populateGitLabInstalled(fc, "acme", "api")
	fc.FileContents["acme/api/.fullsend/config.base.yaml"] = []byte("version: \"1\"\nruntime: pi\n")
	overlay := emptyManagedOverlay(t)
	fc.FileContents["acme/api/.fullsend/config.yaml"] = overlay

	cfg := gitlabConvergeCfg("acme/api")
	cfg.Manifest.Defaults.ConfigBase.Source = presetPath

	var committedFiles []forge.TreeFile
	commitFn := func(_ context.Context, _, _ string, files []forge.TreeFile, _ bool, _ bool) error {
		committedFiles = append(committedFiles, files...)
		return nil
	}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if result.Results[0].Error != nil {
		t.Fatalf("repo error: %v", result.Results[0].Error)
	}

	var sawBase, sawOverlay bool
	for _, f := range committedFiles {
		switch f.Path {
		case ".fullsend/config.base.yaml":
			sawBase = true
			if string(f.Content) != testPresetYAML {
				t.Errorf("gitlab base content = %q, want new preset", f.Content)
			}
		case ".fullsend/config.yaml":
			sawOverlay = true
		}
	}
	if !sawBase {
		t.Error("GitLab converge must replace drifted config.base.yaml")
	}
	if sawOverlay {
		t.Error("GitLab converge must not rewrite overlay")
	}
}

func TestConverge_GitLab_PresetFreshInstallWritesBase(t *testing.T) {
	presetPath := writePresetFile(t, testPresetYAML)
	fc := newFakeClientForBatch("acme/api")
	cfg := gitlabConvergeCfg("acme/api")
	cfg.Manifest.Defaults.ConfigBase.Source = presetPath

	sc := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if len(result.Installed()) != 1 {
		t.Fatalf("expected 1 installed, got %d (err=%v)", len(result.Installed()), result.Results[0].Error)
	}

	var hasBase, hasOverlay bool
	for _, f := range sc.files {
		switch f.Path {
		case ".fullsend/config.base.yaml":
			hasBase = true
			if string(f.Content) != testPresetYAML {
				t.Errorf("gitlab base content = %q, want preset bytes", f.Content)
			}
		case ".fullsend/config.yaml":
			hasOverlay = true
		}
	}
	if !hasBase {
		t.Error("GitLab fresh install with declared preset must write config.base.yaml")
	}
	if !hasOverlay {
		t.Error("GitLab fresh install must still write config.yaml overlay")
	}
}

func TestConverge_FreshInstallDryRunReportsPreset(t *testing.T) {
	presetPath := writePresetFile(t, testPresetYAML)
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	m := newConvergeManifest(repoNames...)
	m.Defaults.ConfigBase.Source = presetPath
	cfg := convergeCfgWithDefaults(m)
	cfg.DryRun = true

	committed := false
	commitFn := func(_ context.Context, _, _ string, _ []forge.TreeFile, _ bool, _ bool) error {
		committed = true
		return nil
	}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if committed {
		t.Error("dry-run must not commit")
	}
	var saw bool
	for _, a := range result.Results[0].Actions {
		if a.Component == ".fullsend/config.base.yaml" && a.Action == "add" {
			saw = true
		}
	}
	if !saw {
		t.Errorf("expected dry-run add action for config.base.yaml, got %v", result.Results[0].Actions)
	}
}

func TestConverge_RemotePresetWithoutHashWarns(t *testing.T) {
	warned := make(map[string]bool)
	const source = "https://example.com/preset.yaml"
	if !shouldWarnRemotePreset(source, "", warned) {
		t.Fatal("expected an unpinned remote preset to warn")
	}
	if shouldWarnRemotePreset(source, "", warned) {
		t.Fatal("expected only one warning per preset source")
	}
	if shouldWarnRemotePreset(source, strings.Repeat("a", 64), warned) {
		t.Fatal("expected a hashed remote preset not to warn")
	}
	if shouldWarnRemotePreset("preset.yaml", "", warned) {
		t.Fatal("expected a local preset not to warn")
	}
}

func TestConverge_PresetDryRunDoesNotCommit(t *testing.T) {
	presetPath := writePresetFile(t, testPresetYAML)
	repoNames := []string{"acme/api"}
	fc := newFakeClientForBatch(repoNames...)
	markFullyInstalled(fc, "acme", "api")
	populateScaffoldContent(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com")
	fc.FileContents["acme/api/.fullsend/config.base.yaml"] = []byte("version: \"1\"\nruntime: pi\n")

	m := newConvergeManifest(repoNames...)
	m.Defaults.ConfigBase.Source = presetPath
	cfg := convergeCfgWithDefaults(m)
	cfg.DryRun = true

	committed := false
	commitFn := func(_ context.Context, _, _ string, _ []forge.TreeFile, _ bool, _ bool) error {
		committed = true
		return nil
	}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if committed {
		t.Error("dry-run must not commit preset changes")
	}
	var saw bool
	for _, a := range result.Results[0].Actions {
		if a.Component == ".fullsend/config.base.yaml" && a.Action == "update" {
			saw = true
		}
	}
	if !saw {
		t.Errorf("expected dry-run update action for config.base.yaml, got %v", result.Results[0].Actions)
	}
}

func TestConverge_PerRepoPresetOverrideAndDisable(t *testing.T) {
	overrideYAML := "version: \"1\"\nruntime: pi\n"
	overridePath := writePresetFile(t, overrideYAML)
	defaultPath := writePresetFile(t, testPresetYAML)

	fc := newFakeClientForBatch("acme/inherit", "acme/override", "acme/disabled")
	for _, repo := range []string{"inherit", "override", "disabled"} {
		markFullyInstalled(fc, "acme", repo)
		populateScaffoldContent(t, fc, "acme", repo, "v1.0.0", "https://mint.example.com")
	}
	fc.FileContents["acme/inherit/.fullsend/config.base.yaml"] = []byte(testPresetYAML)
	fc.FileContents["acme/override/.fullsend/config.base.yaml"] = []byte(testPresetYAML)
	fc.FileContents["acme/disabled/.fullsend/config.base.yaml"] = []byte(testPresetYAML)

	m := &Manifest{
		Version:  1,
		Defaults: DefaultsConfig{ConfigBase: ConfigBase{Source: defaultPath}, Inference: InferenceSettings{Auth: InferenceAuthVertexWIF}},
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v1.0.0",
			Repos: []RepoEntry{
				{Name: "acme/inherit"},
				{Name: "acme/override", ConfigBase: ConfigBase{Source: overridePath}},
				{Name: "acme/disabled", ConfigBase: ConfigBase{Source: NoneSentinel}},
			},
		},
	}

	committed := map[string][]forge.TreeFile{}
	commitFn := func(_ context.Context, owner, repo string, files []forge.TreeFile, _ bool, _ bool) error {
		committed[owner+"/"+repo] = append(committed[owner+"/"+repo], files...)
		return nil
	}
	cfg := convergeCfgWithDefaults(m)

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), commitFn, noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	// source: none disables inheritance, so the desired state for
	// acme/disabled is no base file; its existing base blocks the repo
	// instead of being preserved outside management (#8218).
	failed := result.Failed()
	if len(failed) != 1 || failed[0].Repo != "disabled" {
		t.Fatalf("expected only acme/disabled to fail, got %+v", failed)
	}
	if !strings.Contains(failed[0].Error.Error(), "no config_base preset is declared") {
		t.Errorf("disabled repo error = %v", failed[0].Error)
	}

	if _, ok := committed["acme/inherit"]; ok {
		t.Error("inherit repo should stay current")
	}
	var sawOverride bool
	for _, f := range committed["acme/override"] {
		if f.Path == ".fullsend/config.base.yaml" {
			sawOverride = true
			if string(f.Content) != overrideYAML {
				t.Errorf("override base = %q, want per-repo preset", f.Content)
			}
		}
	}
	if !sawOverride {
		t.Error("override repo must replace base with per-repo preset")
	}
	if _, ok := committed["acme/disabled"]; ok {
		t.Error("disabled repo with an undeclared base must not be written")
	}
}

func TestConverge_PreviewVersionPrerequisiteOnSuccess(t *testing.T) {
	fc := newFakeClientForBatch("acme/api", "acme/web")
	for _, repo := range []string{"api", "web"} {
		markFullyInstalled(fc, "acme", repo)
		populateScaffoldContent(t, fc, "acme", repo, "v1.0.0", "https://mint.example.com")
	}
	delete(fc.VariableValues, "acme/web/FULLSEND_MINT_URL")
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(newConvergeManifest("acme/api", "acme/web")))
	cfg.DryRun, cfg.UpstreamTag = true, "v0.9.0"
	sc := &fakeScaffoldCommit{}
	batch, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	require.NoError(t, err)
	require.Empty(t, batch.Failed())
	require.Len(t, batch.Results, 2)
	for _, result := range batch.Results {
		assert.Equal(t, result.Repo == "api", result.AlreadyCurrent, result.Repo)
		assert.Equal(t, result.Repo == "web", result.Converged, result.Repo)
		var pending []string
		for _, action := range result.Actions {
			if action.Component == "prerequisite:cli-version" {
				pending = append(pending, action.Action)
				assert.Equal(t, "CLI v0.9.0 is older than fullsend_ref v1.0.0", action.Detail)
			}
		}
		assert.Equal(t, []string{ActionPending}, pending, result.Repo)
	}
	assert.False(t, sc.called)
	assert.Empty(t, fc.Variables)
}

func TestConverge_PreviewVersionPrerequisite(t *testing.T) {
	const (
		older   = "prerequisite:cli-version"
		unknown = "prerequisite:cli-version-unknown"
	)
	for _, tc := range []struct {
		cli, pin            string
		dryRun              bool
		wantAPI, wantWorker string
	}{
		{"v0.9.0", "v1.0.0", true, older, ""},
		{"v1.0.0", "v1.0.0", true, "", ""},
		{"v1.0.1", "v1.0.0", true, "", ""},
		{"v1.0.0-rc.1", "v1.0.0", true, older, ""},
		{"v1.0.0", "v1.0.0-rc.1", true, "", ""},
		{"v0.9.0", "main", true, "", ""},
		{"v0.9.0", "0123456789abcdef0123456789abcdef01234567", true, "", ""},
		{"", "v1.0.0", true, unknown, unknown},
		{"dev", "v1.0.0", true, unknown, unknown},
		{"", "main", true, "", unknown},
		{"", "v1.0.0", false, "", ""},
		{"v0.9.0", "v1.0.0", false, "", ""},
	} {
		t.Run(fmt.Sprintf("%s/%s/dry=%t", tc.cli, tc.pin, tc.dryRun), func(t *testing.T) {
			m := newConvergeManifest("acme/api", "acme/worker")
			m.Defaults.Inference.Auth = ""
			m.Defaults.Config = mustManagedConfig(t, gatewayAPIKeyYAML)
			m.GitHub.FullsendRef = tc.pin
			m.GitHub.Repos[1].FullsendRef = "v0.8.0"
			require.NoError(t, m.Validate())
			fc := newFakeClientForBatch("acme/api", "acme/worker")
			cfg := withoutInferenceInputs(convergeCfgWithDefaults(m))
			cfg.UpstreamTag = tc.cli
			cfg.DryRun = tc.dryRun
			sc := &fakeScaffoldCommit{}
			batch, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
			require.NoError(t, err)
			require.Len(t, batch.Failed(), 2)
			for _, result := range batch.Results {
				actions := make(map[string]string)
				for _, a := range result.Actions {
					actions[a.Component] = a.Action
				}
				want := map[string]string{"api": tc.wantAPI, "worker": tc.wantWorker}
				require.Contains(t, want, result.Repo)
				for _, key := range []string{older, unknown} {
					if key == want[result.Repo] {
						assert.Equal(t, ActionPending, actions[key], result.Repo)
					} else {
						assert.NotContains(t, actions, key, result.Repo)
					}
				}
				if tc.dryRun {
					assert.Equal(t, "error", actions["missing-secret:"+forge.SecretInferenceGatewayAPIKey])
				} else {
					assert.Empty(t, actions)
				}
			}
			assert.False(t, sc.called)
		})
	}
}
