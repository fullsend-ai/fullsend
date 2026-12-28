package repos

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
)

// github.fullsend_repo selects the repository non-vendored GitHub callers
// reference and fullsend_ref resolves against (#10005).

const testForkRepo = "myorg/fullsend-fork"

func TestValidateFullsendRepo(t *testing.T) {
	for _, ok := range []string{"fullsend-ai/fullsend", "myorg/fullsend-fork", "My-Org/repo.name_1"} {
		if err := ValidateFullsendRepo(ok); err != nil {
			t.Errorf("ValidateFullsendRepo(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", " ", "owner", "a/b/c", "owner/", "/repo", "own er/repo", "owner/re po", "-owner/repo", "owner/..", "owner/.", "owner/repo@v1", "owner/repo\n"} {
		if err := ValidateFullsendRepo(bad); err == nil {
			t.Errorf("ValidateFullsendRepo(%q) = nil, want an error", bad)
		}
	}
}

func TestUpstreamOwnerRepo(t *testing.T) {
	tests := []struct{ slug, owner, repo string }{
		{"", shimOwner, shimRepo},
		{"bad", shimOwner, shimRepo},
		{testForkRepo, "myorg", "fullsend-fork"},
	}
	for _, tt := range tests {
		owner, repo := upstreamOwnerRepo(tt.slug)
		if owner != tt.owner || repo != tt.repo {
			t.Errorf("upstreamOwnerRepo(%q) = %s/%s, want %s/%s", tt.slug, owner, repo, tt.owner, tt.repo)
		}
	}
}

func TestManifestValidate_FullsendRepo(t *testing.T) {
	valid := func() *Manifest {
		m := newConvergeManifest("acme/api")
		m.GitHub.FullsendRepo = testForkRepo
		return m
	}
	if err := valid().Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil", err)
	}

	tests := []struct {
		name   string
		mutate func(*Manifest)
		want   string
	}{
		{"platform a/b/c", func(m *Manifest) { m.GitHub.FullsendRepo = "a/b/c" }, "github.fullsend_repo"},
		{"platform whitespace", func(m *Manifest) { m.GitHub.FullsendRepo = " " }, "github.fullsend_repo"},
		{"platform none", func(m *Manifest) { m.GitHub.FullsendRepo = NoneSentinel }, "github.fullsend_repo"},
		{"entry invalid", func(m *Manifest) { m.GitHub.Repos[0].FullsendRepo = "owner only" }, "per-repo fullsend_repo"},
		{"gitlab platform", func(m *Manifest) {
			m.GitLab = &PlatformConfig{URL: "https://gitlab.example.com", FullsendRepo: testForkRepo}
		}, "gitlab.fullsend_repo is not supported"},
		{"gitlab entry", func(m *Manifest) {
			m.GitLab = &PlatformConfig{URL: "https://gitlab.example.com", Repos: []RepoEntry{{Name: "grp/proj", FullsendRepo: testForkRepo}}}
		}, "fullsend_repo is only supported for GitHub repos"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := valid()
			tt.mutate(m)
			err := m.Validate()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() = %v, want an error containing %q", err, tt.want)
			}
		})
	}

	t.Run("entry none sentinel", func(t *testing.T) {
		m := valid()
		m.GitHub.Repos[0].FullsendRepo = NoneSentinel
		if err := m.Validate(); err != nil {
			t.Fatalf("Validate() = %v, want nil", err)
		}
	})
}

func TestResolveConfig_FullsendRepoCascade(t *testing.T) {
	tests := []struct {
		name            string
		platform, entry string
		want            string
	}{
		{"unset defaults to canonical", "", "", config.DefaultUpstreamRepo},
		{"platform", testForkRepo, "", testForkRepo},
		{"entry overrides platform", testForkRepo, "other/mirror", "other/mirror"},
		{"entry none resets to canonical", testForkRepo, NoneSentinel, config.DefaultUpstreamRepo},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newConvergeManifest("acme/api")
			m.GitHub.FullsendRepo = tt.platform
			m.GitHub.Repos[0].FullsendRepo = tt.entry
			got := m.ResolveConfigForEntry("acme", "api", ForgeGitHub, m.GitHub.Repos[0]).FullsendRepo
			if got != tt.want {
				t.Errorf("FullsendRepo = %q, want %q", got, tt.want)
			}
		})
	}

	t.Run("gitlab has none", func(t *testing.T) {
		m := &Manifest{Version: 1, GitLab: &PlatformConfig{URL: "https://gitlab.example.com", Repos: []RepoEntry{{Name: "grp/proj"}}}}
		if got := m.ResolveConfigForEntry("grp", "proj", ForgeGitLab, m.GitLab.Repos[0]).FullsendRepo; got != "" {
			t.Errorf("GitLab FullsendRepo = %q, want empty", got)
		}
	})
}

func TestForgeConfigForUpstreamRepo(t *testing.T) {
	canonical := "    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@v1.0.0\n"
	fork := "    uses: myorg/fullsend-fork/.github/workflows/reusable-dispatch.yml@v1.0.0  # v1.0.0\n"
	other := "    uses: someone/else/.github/workflows/reusable-dispatch.yml@v1.0.0\n"

	fc := GitHubForgeConfig().ForUpstreamRepo(ForgeGitHub, testForkRepo)
	for _, content := range []string{canonical, fork} {
		if got := extractWorkflowRef([]byte(content), fc); got != "v1.0.0" {
			t.Errorf("extractWorkflowRef(%q) = %q, want v1.0.0", content, got)
		}
		out, changed := replaceShimRef([]byte(content), "v2.0.0", "", fc, ForgeGitHub)
		if !changed || !strings.Contains(string(out), "@v2.0.0") {
			t.Errorf("replaceShimRef(%q) = %q (changed=%v), want the ref rewritten", content, out, changed)
		}
	}
	if got := extractWorkflowRef([]byte(other), fc); got != "" {
		t.Errorf("an unrelated repository's caller matched: ref %q", got)
	}
	if _, changed := replaceShimRef([]byte(other), "v2.0.0", "", fc, ForgeGitHub); changed {
		t.Error("an unrelated repository's caller was rewritten")
	}
	// Normalizing refs keeps the repository, so a caller still naming the
	// canonical repository drifts from one rendered for the fork.
	a, _ := replaceShimRef([]byte(canonical), "N", "", fc, ForgeGitHub)
	b, _ := replaceShimRef([]byte(fork), "N", "", fc, ForgeGitHub)
	if string(a) == string(b) {
		t.Error("callers naming different repositories normalize to the same content")
	}

	base := GitHubForgeConfig()
	for _, slug := range []string{"", config.DefaultUpstreamRepo, "Fullsend-AI/Fullsend", "bad slug"} {
		if got := base.ForUpstreamRepo(ForgeGitHub, slug); got.WorkflowRefPattern != base.WorkflowRefPattern || got.ShimRefPattern != base.ShimRefPattern {
			t.Errorf("ForUpstreamRepo(%q) changed the canonical patterns", slug)
		}
	}
	// A canonical slug spelled in another case renders verbatim into
	// callers, which the canonical patterns still read and rewrite.
	files, err := BuildScaffoldFiles(InstallConfig{
		Owner: "acme", Repo: "api", Forge: ForgeGitHub,
		Roles: []string{"triage"}, MintURL: "https://mint.example.com",
		UpstreamRef: "v1.2.3", UpstreamTag: "v1.2.3", UpstreamRepo: "Fullsend-AI/Fullsend",
		ManagedConfig: emptyManagedOverlay(t),
	})
	if err != nil {
		t.Fatalf("BuildScaffoldFiles() error: %v", err)
	}
	mixed := base.ForUpstreamRepo(ForgeGitHub, "Fullsend-AI/Fullsend")
	rendered := 0
	for _, f := range files {
		if f.Path != ".github/workflows/fullsend.yaml" {
			continue
		}
		if !strings.Contains(string(f.Content), "Fullsend-AI/Fullsend/.github/workflows/") {
			t.Fatalf("%s does not render the mixed-case slug:\n%s", f.Path, f.Content)
		}
		if got := extractWorkflowRef(f.Content, mixed); got != "v1.2.3" {
			t.Errorf("extractWorkflowRef(mixed-case caller) = %q, want v1.2.3", got)
		}
		if _, changed := replaceShimRef(f.Content, "v2.0.0", "", mixed, ForgeGitHub); !changed {
			t.Error("replaceShimRef did not rewrite a mixed-case canonical caller")
		}
		rendered++
	}
	if rendered != 1 {
		t.Fatalf("checked %d shims, want 1", rendered)
	}
	gl := GitLabForgeConfig()
	if got := gl.ForUpstreamRepo(ForgeGitLab, testForkRepo); got.WorkflowRefPattern != gl.WorkflowRefPattern {
		t.Error("ForUpstreamRepo changed the GitLab patterns")
	}
	// Compiled patterns are cached per slug.
	if again := GitHubForgeConfig().ForUpstreamRepo(ForgeGitHub, testForkRepo); again.WorkflowRefPattern != fc.WorkflowRefPattern {
		t.Error("ForUpstreamRepo did not reuse the compiled patterns")
	}
}

func TestRefResolverForRepo(t *testing.T) {
	const forkSHA = "1111111111111111111111111111111111111111"
	const canonicalSHA = "2222222222222222222222222222222222222222"
	fc := forge.NewFakeClient()
	fc.Refs["myorg/fullsend-fork/tags/v1.2.3"] = forkSHA
	fc.Refs[shimOwner+"/"+shimRepo+"/tags/v1.2.3"] = canonicalSHA
	fc.CommitAncestry = map[string]string{"myorg/fullsend-fork/a/b": "ahead"}
	fc.FileContentsRef["myorg/fullsend-fork/some/path@v1.2.3"] = []byte("fork")

	root := NewRefResolver(fc)
	if root.Repo() != config.DefaultUpstreamRepo {
		t.Fatalf("root resolver repo = %q", root.Repo())
	}
	if got := root.Resolve(context.Background(), "v1.2.3"); got != canonicalSHA {
		t.Errorf("canonical Resolve = %q, want %q", got, canonicalSHA)
	}
	for _, slug := range []string{"", config.DefaultUpstreamRepo, "FULLSEND-AI/fullsend"} {
		if root.ForRepo(slug) != root {
			t.Errorf("ForRepo(%q) did not return the root resolver", slug)
		}
	}

	fork := root.ForRepo(testForkRepo)
	if fork.Repo() != testForkRepo {
		t.Fatalf("fork resolver repo = %q", fork.Repo())
	}
	if root.ForRepo("MyOrg/Fullsend-Fork") != fork {
		t.Error("ForRepo did not cache the fork resolver")
	}
	if got := fork.Resolve(context.Background(), "v1.2.3"); got != forkSHA {
		t.Errorf("fork Resolve = %q, want %q (resolved against the fork)", got, forkSHA)
	}
	if ok, err := fork.IsAncestor(context.Background(), "a", "b"); err != nil || !ok {
		t.Errorf("fork IsAncestor = %v, %v; want true against the fork", ok, err)
	}
	if got, err := fork.getFileAtRef(context.Background(), "some/path", "v1.2.3"); err != nil || string(got) != "fork" {
		t.Errorf("fork getFileAtRef = %q, %v", got, err)
	}

	var nilResolver *RefResolver
	if nilResolver.ForRepo(testForkRepo) != nil {
		t.Error("nil.ForRepo() != nil")
	}
}

func TestRefResolverFetchScaffold_FromConfiguredRepo(t *testing.T) {
	const ref = "v1.2.3"
	const sha = "abcdef1234567890abcdef1234567890abcdef12"
	shim, err := scaffold.PerRepoShimTemplate()
	if err != nil {
		t.Fatal(err)
	}
	fc := forge.NewFakeClient()
	fc.FileContentsRef["myorg/fullsend-fork/"+scaffoldGitHubShimPath+"@"+ref] = append([]byte("# served-by-fork\n"), shim...)
	for _, path := range scaffold.PerRepoThinCallerPaths() {
		raw, err := scaffold.FullsendRepoFile(path)
		if err != nil {
			t.Fatal(err)
		}
		fc.FileContentsRef["myorg/fullsend-fork/internal/scaffold/fullsend-repo/"+path+"@"+ref] = raw
	}

	files, err := NewRefResolver(fc).ForRepo(testForkRepo).fetchScaffold(context.Background(), ref, sha, ForgeGitHub, nil, nil, nil, false)
	if err != nil {
		t.Fatalf("fetchScaffold() error: %v", err)
	}
	if len(files) != 1+len(scaffold.PerRepoThinCallerPaths()) {
		t.Fatalf("fetched %d files, want the shim and every thin caller", len(files))
	}
	for _, f := range files {
		assertCallersUse(t, f.Path, f.Content, testForkRepo, sha)
	}
	if !strings.Contains(string(files[0].Content), "# served-by-fork") {
		t.Errorf("shim was not fetched from the fork:\n%s", files[0].Content)
	}
}

// reusableUsesPattern matches the target of a reusable workflow call.
var reusableUsesPattern = regexp.MustCompile(`uses:\s+(\S+)/\.github/workflows/[^@\s]+@(\S+)`)

// assertCallersUse fails unless content calls at least one reusable workflow
// and every call names repo at ref.
func assertCallersUse(t *testing.T, path string, content []byte, repo, ref string) {
	t.Helper()
	matches := reusableUsesPattern.FindAllStringSubmatch(string(content), -1)
	if len(matches) == 0 {
		t.Errorf("%s calls no reusable workflow:\n%s", path, content)
	}
	for _, m := range matches {
		if m[1] != repo || m[2] != ref {
			t.Errorf("%s calls %s@%s, want %s@%s", path, m[1], m[2], repo, ref)
		}
	}
}

func TestBuildScaffoldFiles_UpstreamRepo(t *testing.T) {
	files, err := BuildScaffoldFiles(InstallConfig{
		Owner: "acme", Repo: "api", Forge: ForgeGitHub,
		Roles: []string{"triage"}, MintURL: "https://mint.example.com",
		UpstreamRef: "v1.2.3", UpstreamTag: "v1.2.3", UpstreamRepo: testForkRepo,
		ManagedConfig: emptyManagedOverlay(t),
	})
	if err != nil {
		t.Fatalf("BuildScaffoldFiles() error: %v", err)
	}
	checked := 0
	for _, f := range files {
		if f.Path == ".github/workflows/fullsend.yaml" || strings.HasPrefix(f.Path, ".github/workflows/prioritize") {
			assertCallersUse(t, f.Path, f.Content, testForkRepo, "v1.2.3")
			checked++
		}
	}
	if checked != 2 {
		t.Errorf("checked %d callers, want the shim and the prioritize thin caller", checked)
	}
}

// TestConverge_FullsendRepo installs a repository whose manifest names a
// fork: every caller references the fork at the ref resolved against the
// fork, status reports no drift for it, and a second install changes no
// workflow.
func TestConverge_FullsendRepo(t *testing.T) {
	const forkSHA = "3333333333333333333333333333333333333333"
	fc := newFakeClientForBatch("acme/api")
	serveGitHubScaffold(fc, testForkRepo, "v1.2.3")
	fc.Refs["myorg/fullsend-fork/tags/v1.2.3"] = forkSHA
	m := newConvergeManifest("acme/api")
	m.GitHub.FullsendRef = "v1.2.3"
	m.GitHub.FullsendRepo = testForkRepo

	spy := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), convergeCfgWithDefaults(m), newTestClientFactory(fc), spy.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if failed := result.Failed(); len(failed) != 0 {
		t.Fatalf("Converge() failed: %v", failed[0].Error)
	}
	callers := 0
	for _, f := range spy.files {
		if !strings.HasPrefix(f.Path, ".github/workflows/") || f.Path == scaffold.ForkPRStubPath {
			continue
		}
		assertCallersUse(t, f.Path, f.Content, testForkRepo, forkSHA)
		if strings.Contains(string(f.Content), config.DefaultUpstreamRepo+"/.github/workflows/") {
			t.Errorf("%s still names %s", f.Path, config.DefaultUpstreamRepo)
		}
		callers++
	}
	if callers == 0 {
		t.Fatal("install committed no callers")
	}

	// Land the commit and check status and a second install.
	for _, f := range spy.files {
		if !f.Delete {
			fc.FileContents["acme/api/"+f.Path] = f.Content
		}
	}
	status, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
	if err != nil {
		t.Fatalf("Status() error: %v", err)
	}
	for _, d := range status.Repos[0].Drifts {
		if d.Field == "fullsend_ref" || strings.HasPrefix(d.Field, ".github/workflows/") {
			t.Errorf("status reports drift for the configured repository: %+v", d)
		}
	}
	if status.Repos[0].CurrentRef != forkSHA {
		t.Errorf("status current ref = %q, want %q", status.Repos[0].CurrentRef, forkSHA)
	}

	again := &spyScaffoldCommit{}
	if _, err := Converge(context.Background(), withoutInferenceInputs(convergeCfgWithDefaults(m)), newTestClientFactory(fc), again.fn(), noopProgress); err != nil {
		t.Fatalf("second Converge() error: %v", err)
	}
	for _, f := range again.files {
		if strings.HasPrefix(f.Path, ".github/workflows/") {
			t.Errorf("second install rewrote %s", f.Path)
		}
	}
}

// TestConverge_FullsendRepoRewritesCanonicalCallers covers configuring
// github.fullsend_repo on an installation whose callers name
// fullsend-ai/fullsend: install moves them to the configured repository.
func TestConverge_FullsendRepoRewritesCanonicalCallers(t *testing.T) {
	const forkSHA = "4444444444444444444444444444444444444444"
	fc := newFakeClientForBatch("acme/api")
	serveGitHubScaffold(fc, testForkRepo, "v1.2.3")
	markFullyInstalled(fc, "acme", "api")
	fc.Refs["myorg/fullsend-fork/tags/v1.2.3"] = forkSHA
	canonical, err := BuildScaffoldFiles(InstallConfig{
		Owner: "acme", Repo: "api", Forge: ForgeGitHub,
		Roles: []string{"triage"}, MintURL: "https://mint.example.com",
		UpstreamRef: forkSHA, UpstreamTag: "v1.2.3",
		ManagedConfig: emptyManagedOverlay(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range canonical {
		fc.FileContents["acme/api/"+f.Path] = f.Content
	}
	m := newConvergeManifest("acme/api")
	m.GitHub.FullsendRef = "v1.2.3"
	m.GitHub.FullsendRepo = testForkRepo

	spy := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), withoutInferenceInputs(convergeCfgWithDefaults(m)), newTestClientFactory(fc), spy.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if failed := result.Failed(); len(failed) != 0 {
		t.Fatalf("Converge() failed: %v", failed[0].Error)
	}
	rewritten := map[string]bool{}
	for _, f := range spy.files {
		if f.Path == ".github/workflows/fullsend.yaml" || f.Path == ".github/workflows/prioritize.yml" {
			assertCallersUse(t, f.Path, f.Content, testForkRepo, forkSHA)
			rewritten[f.Path] = true
		}
	}
	if len(rewritten) != 2 {
		t.Errorf("rewrote %v, want the shim and the prioritize thin caller", rewritten)
	}
}

func TestResolveTargetRef_ForkTagMatchingRelease(t *testing.T) {
	const canonicalSHA = "2222222222222222222222222222222222222222"
	const forkSHA = "5555555555555555555555555555555555555555"
	fc := newFakeClientForBatch("acme/api")
	fc.Refs["myorg/fullsend-fork/tags/v1.2.3"] = forkSHA
	canonical := NewRefResolver(fc)
	ctx := context.Background()

	// On the canonical repository a pin equal to the running release is the
	// release default: its own commit, no pin.
	got := resolveTargetRef(ctx, "v1.2.3", canonicalSHA, "v1.2.3", canonical)
	if got.ref != canonicalSHA || got.manifestRef != "" {
		t.Errorf("canonical: got ref %q manifestRef %q, want %q and no pin", got.ref, got.manifestRef, canonicalSHA)
	}
	// On a fork the same tag is an explicit pin resolved against the fork.
	got = resolveTargetRef(ctx, "v1.2.3", canonicalSHA, "v1.2.3", canonical.ForRepo(testForkRepo))
	if got.ref != forkSHA || got.manifestRef != "v1.2.3" {
		t.Errorf("fork: got ref %q manifestRef %q, want %q pinned to v1.2.3", got.ref, got.manifestRef, forkSHA)
	}
	if !pinnedFullsendRef(testForkRepo, "v1.2.3", canonicalSHA, "v1.2.3") || pinnedFullsendRef("", "v1.2.3", canonicalSHA, "v1.2.3") {
		t.Error("pinnedFullsendRef must treat a fork's release-named tag as a pin and the canonical one as the release")
	}
}

// TestConverge_FullsendRepoTagMatchingRelease installs a fork whose tag
// has the running CLI's version but points to a different commit: callers
// reference the fork's commit, not the CLI's canonical one.
func TestConverge_FullsendRepoTagMatchingRelease(t *testing.T) {
	const canonicalSHA = "2222222222222222222222222222222222222222"
	const forkSHA = "6666666666666666666666666666666666666666"
	fc := newFakeClientForBatch("acme/api")
	serveGitHubScaffold(fc, testForkRepo, "v1.2.3")
	fc.Refs["myorg/fullsend-fork/tags/v1.2.3"] = forkSHA
	m := newConvergeManifest("acme/api")
	m.GitHub.FullsendRef = "v1.2.3"
	m.GitHub.FullsendRepo = testForkRepo

	cfg := convergeCfgWithDefaults(m)
	cfg.UpstreamRef, cfg.UpstreamTag = canonicalSHA, "v1.2.3"
	spy := &spyScaffoldCommit{}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), spy.fn(), noopProgress)
	if err != nil {
		t.Fatalf("Converge() error: %v", err)
	}
	if failed := result.Failed(); len(failed) != 0 {
		t.Fatalf("Converge() failed: %v", failed[0].Error)
	}
	callers := 0
	for _, f := range spy.files {
		if !strings.HasPrefix(f.Path, ".github/workflows/") || f.Path == scaffold.ForkPRStubPath {
			continue
		}
		assertCallersUse(t, f.Path, f.Content, testForkRepo, forkSHA)
		callers++
	}
	if callers == 0 {
		t.Fatal("install committed no callers")
	}
}
