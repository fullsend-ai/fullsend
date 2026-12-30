package repos

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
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
	// ServerURL is the HTTPS origin of the GitHub server the repository
	// lives on, such as https://ghe.example.com. Empty means github.com.
	// The manifest's github.url must name the same origin: managed Apply
	// rejects a manifest for a different server. A generated manifest
	// declares it when it is not github.com.
	ServerURL string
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
// written. The manifest must be a single YAML document that resolves
// neither a config_base preset nor vendor: true: managed Apply rejects both
// for now, so a bootstrap PR declaring them would fail right after merge.
func PrepareGitHubBootstrap(ctx context.Context, client forge.Client, in GitHubBootstrapInput) (*GitHubBootstrap, error) {
	server, err := bootstrapServerURL(in.ServerURL)
	if err != nil {
		return nil, err
	}
	in.ServerURL = server
	data, m, err := loadBootstrapManifest(ctx, in)
	if err != nil {
		return nil, err
	}
	count, err := yamlDocumentCount(data)
	if err != nil {
		return nil, fmt.Errorf("invalid bootstrap manifest: %w", err)
	}
	if count != 1 {
		return nil, fmt.Errorf("a bootstrap manifest must be a single YAML document, got %d", count)
	}
	if err := m.Validate(); err != nil {
		return nil, fmt.Errorf("invalid bootstrap manifest: %w", err)
	}
	owner, repo, err := bootstrapTarget(m, in.Repo)
	if err != nil {
		return nil, err
	}
	// Managed Apply compares the whole origin (scheme, host and port) with
	// the server running the workflow, ignoring host case.
	target := m.GitHub.URL
	if target == "" {
		target = DefaultGitHubURL
	}
	if !strings.EqualFold(strings.TrimSuffix(target, "/"), server) {
		return nil, fmt.Errorf("the manifest github.url %q does not match the GitHub server %q; managed apply only accepts a manifest for the server it runs on", target, server)
	}
	cfg, _ := m.ResolveConfig(owner, repo)
	// Managed Apply rejects a manifest that resolves a config_base preset
	// (local or remote) or vendor: true. Support can follow once Apply has it.
	if cfg.Config != "" {
		return nil, fmt.Errorf("bootstrap does not support config_base for %s/%s yet, got %q; managed apply does not accept a config preset", owner, repo, cfg.Config)
	}
	if cfg.Vendor {
		return nil, fmt.Errorf("bootstrap does not support vendor: true for %s/%s yet; managed apply has no release bundle to vendor", owner, repo)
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
		return nil, fmt.Errorf("the manifest pins fullsend_ref %q for %s/%s, not the requested %q", sha, owner, repo, in.FullsendRef)
	}
	// The checks above give specific guidance. Validate the exact bytes to
	// propose with managed Apply's own validator last, so the two cannot
	// drift: whatever it would reject after merge is rejected here.
	managed := ManagedTarget{Owner: owner, Repo: repo, Revision: sha, ServerURL: server}
	if err := managed.ValidateManifest(data); err != nil {
		return nil, fmt.Errorf("the bootstrap manifest for %s/%s would be rejected by managed apply: %w", owner, repo, err)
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

// bootstrapServerURL returns the normalized HTTPS origin of the GitHub
// server the bootstrap targets, github.com when raw is empty.
func bootstrapServerURL(raw string) (string, error) {
	if raw == "" {
		return DefaultGitHubURL, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return "", fmt.Errorf("the GitHub server must be a valid HTTPS URL, got %q", raw)
	}
	if err := RejectExtraneousURLParts(u, "the GitHub server"); err != nil {
		return "", err
	}
	return strings.TrimSuffix(raw, "/"), nil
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
	githubURL := ""
	if !strings.EqualFold(in.ServerURL, DefaultGitHubURL) {
		githubURL = "  url: " + strconv.Quote(in.ServerURL) + "\n"
	}
	return fmt.Appendf(nil, `# Generated by fullsend repos init. Review before merging.
version: 1
defaults:
  inference:
    auth: %s
github:
%s  fullsend_ref: %s
  repos:
    - name: %s
      config:
        inference:
          project: %s
          wif_provider: %s
`, InferenceAuthVertexWIF, githubURL, strconv.Quote(in.FullsendRef), strconv.Quote(in.Repo),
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
		return "", "", fmt.Errorf("the manifest declares %q, not the requested %q", name, want)
	}
	owner, repo, _ := strings.Cut(name, "/")
	return owner, repo, nil
}
