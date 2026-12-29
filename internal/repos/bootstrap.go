package repos

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/preset"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
)

// BootstrapManifestPath is where the first GitHub install PR proposes the
// manifest: the repository root, the only repos.yaml the managed caller
// watches.
const BootstrapManifestPath = "repos.yaml"

// bootstrapWorkflowsDir is the directory of the reviewed Fullsend commit
// whose files RenderReposCaller checks.
const bootstrapWorkflowsDir = ".github/workflows"

// gcpProjectIDPattern matches a GCP project ID: 6-30 characters, lowercase
// letters, digits and hyphens, starting with a letter and not ending with
// a hyphen.
var gcpProjectIDPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

// fullCommitSHAPattern matches the full lowercase commit SHA the managed
// caller pins its reusable workflows to.
var fullCommitSHAPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// GitHubBootstrapInput holds the inputs for the first install PR of a
// fresh GitHub repository. Exactly one source supplies the manifest: a
// pre-rendered repos.yaml (ManifestPath, the -f flag) or the paired
// VertexProject and VertexWIFProvider values (the --vertex-project and
// --vertex-wif-provider flags), from which a manifest for Repo pinned to
// FullsendRef is generated. Credentials never enter either source: the
// project ID and the WIF provider resource name are identifiers, not
// secrets.
type GitHubBootstrapInput struct {
	// ManifestPath is a local path or HTTPS URL to a pre-rendered
	// repos.yaml, proposed byte for byte.
	ManifestPath string
	// Repo is the owner/repo to bootstrap. Required with the Vertex
	// values; with ManifestPath it is optional and must name the
	// repository the manifest declares.
	Repo string
	// FullsendRef is the full commit SHA of fullsend-ai/fullsend to pin.
	// Required with the Vertex values; with ManifestPath it is optional
	// and must equal the manifest's effective fullsend_ref.
	FullsendRef string
	// VertexProject is the GCP project ID declared as
	// config.inference.project in the generated manifest.
	VertexProject string
	// VertexWIFProvider is the full Workload Identity Federation provider
	// resource name declared as config.inference.wif_provider in the
	// generated manifest.
	VertexWIFProvider string
}

// GitHubBootstrap is the validated content of the first install PR: the
// manifest and the managed caller pinned to the reviewed Fullsend commit.
// The managed CODEOWNERS block is not part of it yet.
type GitHubBootstrap struct {
	Owner     string
	Repo      string
	CommitSHA string
	Manifest  scaffold.InstallFile
	Caller    scaffold.InstallFile
}

// Files returns the files the bootstrap PR proposes, manifest first.
func (b *GitHubBootstrap) Files() []scaffold.InstallFile {
	return []scaffold.InstallFile{b.Manifest, b.Caller}
}

// PrepareGitHubBootstrap validates the bootstrap inputs and prepares the
// manifest and managed caller for one GitHub repository. The manifest must
// declare exactly one concrete GitHub repository, select an inference
// authentication method, and pin fullsend_ref to a full commit SHA of the
// canonical fullsend-ai/fullsend repository, which the caller references.
// client must read that repository; the caller is rendered only when every
// reusable workflow it calls exists at the pinned commit. Nothing is
// written. A declared config_base preset must be an https:// URL: the
// proposed files carry only the manifest and caller, so a local path would
// not resolve in the fresh repository.
func PrepareGitHubBootstrap(ctx context.Context, client forge.Client, in GitHubBootstrapInput) (*GitHubBootstrap, error) {
	return prepareGitHubBootstrap(ctx, client, in, newPresetCache().Load)
}

// prepareGitHubBootstrap is PrepareGitHubBootstrap with the preset loader
// injected so tests need no network.
func prepareGitHubBootstrap(ctx context.Context, client forge.Client, in GitHubBootstrapInput, loadPreset func(ctx context.Context, source, hash string) ([]byte, error)) (*GitHubBootstrap, error) {
	data, m, err := loadBootstrapManifest(ctx, in)
	if err != nil {
		return nil, err
	}
	if err := m.Validate(); err != nil {
		return nil, fmt.Errorf("invalid bootstrap manifest: %w", err)
	}
	owner, repo, err := bootstrapTarget(m, in.Repo)
	if err != nil {
		return nil, err
	}
	cfg, _ := m.ResolveConfig(owner, repo)
	// The declared preset may supply the inference.gateway route, so load
	// and validate it before the inference check, as convergence and status
	// do.
	if cfg.Config != "" {
		// The bootstrap PR proposes only the manifest and caller, so a
		// local preset (relative or absolute) would validate here but be
		// missing from, or name a path on the initiating machine in, the
		// fresh repository.
		if !preset.IsRemote(cfg.Config) {
			return nil, fmt.Errorf("bootstrap requires config_base for %s/%s to be an https:// URL, got the local path %q, which the proposed files do not include", owner, repo, cfg.Config)
		}
		base, err := loadPreset(ctx, cfg.Config, cfg.ConfigHash)
		if err != nil {
			return nil, fmt.Errorf("loading config preset for %s/%s: %w", owner, repo, err)
		}
		cfg.ProposedBase = base
	}
	if err := cfg.RequireInferenceAuth(); err != nil {
		return nil, err
	}
	if !isCanonicalWorkflowRepo(cfg.FullsendRepo) {
		return nil, fmt.Errorf("bootstrap requires the reusable workflows from %s/%s, which the managed caller references; %s/%s resolves fullsend_repo %q", shimOwner, shimRepo, owner, repo, cfg.FullsendRepo)
	}
	sha := cfg.FullsendRef
	if !fullCommitSHAPattern.MatchString(sha) {
		return nil, fmt.Errorf("bootstrap requires fullsend_ref for %s/%s to be a full lowercase commit SHA of %s/%s, got %q", owner, repo, shimOwner, shimRepo, sha)
	}
	if in.FullsendRef != "" && in.FullsendRef != sha {
		return nil, fmt.Errorf("the manifest pins fullsend_ref %s for %s/%s, not the requested %s", sha, owner, repo, in.FullsendRef)
	}

	entries, err := client.ListDirectoryContents(ctx, shimOwner, shimRepo, bootstrapWorkflowsDir, sha, false)
	if err != nil {
		if forge.IsNotFound(err) {
			return nil, fmt.Errorf("cannot find %s at %s/%s@%s; check that the commit exists: %w", bootstrapWorkflowsDir, shimOwner, shimRepo, sha, err)
		}
		return nil, fmt.Errorf("listing %s at %s/%s@%s: %w", bootstrapWorkflowsDir, shimOwner, shimRepo, sha, err)
	}
	var paths []string
	for _, e := range entries {
		if e.Type == "file" {
			paths = append(paths, bootstrapWorkflowsDir+"/"+e.Path)
		}
	}
	caller, err := scaffold.RenderReposCaller(sha, paths)
	if err != nil {
		return nil, err
	}

	return &GitHubBootstrap{
		Owner:     owner,
		Repo:      repo,
		CommitSHA: sha,
		Manifest:  scaffold.InstallFile{Path: BootstrapManifestPath, Content: data, Mode: "100644"},
		Caller:    caller,
	}, nil
}

// loadBootstrapManifest returns the manifest bytes to propose and their
// parsed form, from the pre-rendered file or generated from the Vertex
// values.
func loadBootstrapManifest(ctx context.Context, in GitHubBootstrapInput) ([]byte, *Manifest, error) {
	vertex := in.VertexProject != "" || in.VertexWIFProvider != ""
	switch {
	case in.ManifestPath != "" && vertex:
		return nil, nil, fmt.Errorf("use either -f repos.yaml or --vertex-project with --vertex-wif-provider, not both")
	case in.ManifestPath != "":
		m, err := LoadManifest(ctx, in.ManifestPath)
		if err != nil {
			return nil, nil, err
		}
		return m.LoadedBytes(), m, nil
	case !vertex:
		return nil, nil, fmt.Errorf("supply a pre-rendered manifest with -f repos.yaml, or --vertex-project with --vertex-wif-provider")
	}

	if in.VertexProject == "" || in.VertexWIFProvider == "" {
		return nil, nil, fmt.Errorf("--vertex-project and --vertex-wif-provider must be used together")
	}
	if !gcpProjectIDPattern.MatchString(in.VertexProject) {
		return nil, nil, fmt.Errorf("--vertex-project must be a GCP project ID (6-30 lowercase letters, digits or hyphens, starting with a letter), got %q", in.VertexProject)
	}
	if !WIFProviderPattern.MatchString(in.VertexWIFProvider) {
		return nil, nil, fmt.Errorf("--vertex-wif-provider must be a full WIF provider resource name (projects/{number}/locations/global/workloadIdentityPools/{pool}/providers/{id}), got %q", in.VertexWIFProvider)
	}
	if in.Repo == "" {
		return nil, nil, fmt.Errorf("the repository to bootstrap (owner/repo) is required with --vertex-project and --vertex-wif-provider")
	}
	if err := ValidateFullsendRepo(in.Repo); err != nil {
		return nil, nil, fmt.Errorf("invalid repository: %w", err)
	}
	if !fullCommitSHAPattern.MatchString(in.FullsendRef) {
		return nil, nil, fmt.Errorf("the Fullsend commit to pin must be a full lowercase commit SHA of %s/%s, got %q", shimOwner, shimRepo, in.FullsendRef)
	}

	data := renderBootstrapManifest(in)
	var m Manifest
	if err := parseManifestBytes(data, &m); err != nil {
		return nil, nil, fmt.Errorf("parsing generated manifest: %w", err)
	}
	return data, &m, nil
}

// renderBootstrapManifest generates a repos.yaml for one repository that
// authenticates inference with vertex-wif. Every value is validated before
// rendering and quoted, so none can change the document's structure.
func renderBootstrapManifest(in GitHubBootstrapInput) []byte {
	return fmt.Appendf(nil, `# Generated by fullsend repos init. Review before merging.
version: 1
defaults:
  inference:
    auth: %s
github:
  fullsend_ref: %s
  repos:
    - name: %s
      config:
        inference:
          project: %s
          wif_provider: %s
`, InferenceAuthVertexWIF, strconv.Quote(in.FullsendRef), strconv.Quote(in.Repo),
		strconv.Quote(in.VertexProject), strconv.Quote(in.VertexWIFProvider))
}

// bootstrapTarget returns the single concrete GitHub repository the
// manifest declares. A bootstrap PR installs one repository, so other
// forges, globs and additional entries are rejected. want, when set, must
// name that repository.
func bootstrapTarget(m *Manifest, want string) (string, string, error) {
	if m.GitLab != nil || m.Forgejo != nil {
		return "", "", fmt.Errorf("a bootstrap manifest declares one GitHub repository; remove the gitlab and forgejo sections")
	}
	if m.GitHub == nil || len(m.GitHub.Repos) != 1 {
		return "", "", fmt.Errorf("a bootstrap manifest must declare exactly one repository under github.repos")
	}
	name := m.GitHub.Repos[0].Name
	if strings.ContainsAny(name, "*?[") {
		return "", "", fmt.Errorf("a bootstrap manifest must name a concrete repository, not the glob %q", name)
	}
	if err := ValidateFullsendRepo(name); err != nil {
		return "", "", fmt.Errorf("invalid repository in bootstrap manifest: %w", err)
	}
	if want != "" && !strings.EqualFold(want, name) {
		return "", "", fmt.Errorf("the manifest declares %s, not the requested %s", name, want)
	}
	owner, repo, _ := strings.Cut(name, "/")
	return owner, repo, nil
}
