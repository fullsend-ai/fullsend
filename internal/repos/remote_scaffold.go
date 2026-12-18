package repos

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
)

// Remote scaffold template paths within the fullsend-ai/fullsend repo.
const scaffoldGitHubShimPath = "internal/scaffold/fullsend-repo/templates/shim-per-repo.yaml"

// scaffoldGitHubForkPRStubPath is the fork pull request stub template.
const scaffoldGitHubForkPRStubPath = "internal/scaffold/fullsend-repo/" + scaffold.ForkPRStubTemplate

// scaffoldGitLabPaths lists the GitLab scaffold files fetched from a pinned
// ref. The pipeline wrapper must come first: the webhook dispatcher files
// (#7771) are fetched only when it references them, so refs that predate
// the dispatcher keep their original scaffold (see fetchRemoteGitLabScaffold).
var scaffoldGitLabPaths = []struct {
	repoPath string
	outPath  string
}{
	{"internal/scaffold/fullsend-repo-gitlab/.gitlab/ci/fullsend-pipeline.yml", ".gitlab/ci/fullsend-pipeline.yml"},
	{"internal/scaffold/fullsend-repo-gitlab/.gitlab/ci/fullsend-agent.yml", ".gitlab/ci/fullsend-agent.yml"},
	{"internal/scaffold/fullsend-repo-gitlab/.gitlab/ci/fullsend-poll.yml", ".gitlab/ci/fullsend-poll.yml"},
	{"internal/scaffold/fullsend-repo-gitlab/.gitlab/ci/fullsend-dispatcher.yml", ".gitlab/ci/fullsend-dispatcher.yml"},
	{"internal/scaffold/fullsend-repo-gitlab/.gitlab/ci/scripts/trust-ci-server-ca.sh", ".gitlab/ci/scripts/trust-ci-server-ca.sh"},
	{"internal/scaffold/fullsend-repo-gitlab/.gitlab/ci/scripts/pin-ci-job-identity.sh", ".gitlab/ci/scripts/pin-ci-job-identity.sh"},
	{"internal/scaffold/fullsend-repo-gitlab/.gitlab/ci/scripts/select-gitlab-role-token.sh", ".gitlab/ci/scripts/select-gitlab-role-token.sh"},
	{"internal/scaffold/fullsend-repo-gitlab/.gitlab/ci/scripts/install-fullsend-cli.sh", ".gitlab/ci/scripts/install-fullsend-cli.sh"},
	{"internal/scaffold/fullsend-repo-gitlab/.gitlab/ci/scripts/run-poll-job.sh", ".gitlab/ci/scripts/run-poll-job.sh"},
	{"internal/scaffold/fullsend-repo-gitlab/.gitlab/ci/scripts/run-dispatcher-job.sh", ".gitlab/ci/scripts/run-dispatcher-job.sh"},
	{"internal/scaffold/fullsend-repo-gitlab/.gitlab/ci/scripts/run-agent-job.sh", ".gitlab/ci/scripts/run-agent-job.sh"},
	{"internal/scaffold/fullsend-repo-gitlab/.gitlab/ci/scripts/checkout-mr-source.sh", ".gitlab/ci/scripts/checkout-mr-source.sh"},
}

// FetchRemoteScaffold fetches scaffold templates from fullsend-ai/fullsend
// at the given ref and renders them for the specified forge. This is used
// when fullsend_ref pins to a version that differs from the running
// binary, so embedded templates would be incorrect.
//
// Callers should skip this function when vendored is true: the running
// binary's embedded templates already match the binary being committed to
// the repo, so there is no version-skew concern and the remote fetch
// would add unnecessary API latency.
//
// Template paths (scaffoldGitHubShimPath, scaffoldGitLabPaths) are pinned
// to the current binary's layout. If the remote ref reorganises these
// paths, the fetch returns an error. Embedded templates can require a
// different dispatch contract from the pinned version.
func FetchRemoteScaffold(ctx context.Context, ghClient forge.Client,
	manifestRef, resolvedSHA, forgeName string,
	agentRunnerTags, controlRunnerTags []string,
	controlRunnerVariables map[string]string,
	vendored bool,
) (scaffold.InstallFiles, error) {
	return fetchRemoteScaffoldFrom(ctx, ghClient, shimOwner, shimRepo, manifestRef, resolvedSHA, forgeName, agentRunnerTags, controlRunnerTags, controlRunnerVariables, vendored)
}

// loadPinnedScaffold pairs a pinned dispatcher with its own templates.
// In particular, an embedded GitHub shim can write fs:fix:no-fix to a
// dispatcher that only recognizes fullsend-no-fix. Vendored installs and
// the running release already have matching templates.
func (cfg *InstallConfig) loadPinnedScaffold(ctx context.Context, resolver *RefResolver, manifestRef string) error {
	if manifestRef == "" || cfg.VendorBinary {
		return nil
	}
	name := "GitHub"
	if cfg.Forge == ForgeGitLab {
		name = "GitLab"
	}
	if resolver == nil {
		return fmt.Errorf("pinned %s scaffold at %s requires an upstream client (configure upstream access and retry)", name, manifestRef)
	}
	files, err := resolver.fetchScaffold(ctx, manifestRef, cfg.UpstreamRef, cfg.Forge,
		cfg.AgentRunnerTags, cfg.ControlRunnerTags, cfg.ControlRunnerVariables, false)
	if err != nil {
		return fmt.Errorf("fetching pinned %s scaffold at %s: %w (verify access to the pinned ref and retry)", name, manifestRef, err)
	}
	cfg.PrebuiltScaffoldFiles = files
	return nil
}

// fetchScaffold is FetchRemoteScaffold for the repository r is bound to:
// GitHub templates are fetched from it and their callers reference it.
// GitLab templates always come from fullsend-ai/fullsend.
func (r *RefResolver) fetchScaffold(ctx context.Context,
	manifestRef, resolvedSHA, forgeName string,
	agentRunnerTags, controlRunnerTags []string,
	controlRunnerVariables map[string]string,
	vendored bool,
) (scaffold.InstallFiles, error) {
	files, err := fetchRemoteScaffoldFrom(r.requestContext(ctx), r, r.owner, r.repo, manifestRef, resolvedSHA, forgeName, agentRunnerTags, controlRunnerTags, controlRunnerVariables, vendored)
	if err != nil && r.anonymous && forge.IsRateLimited(err) {
		// An exhausted anonymous quota is a rate limit, not a broken
		// template: say so and how to get a quota of one's own.
		return nil, &anonymousRateLimitError{reason: anonymousRateLimitReason(r, err), err: err}
	}
	return files, err
}

// anonymousRateLimitError is a scaffold-fetch failure caused by an exhausted
// anonymous quota. It reads as anonymousRateLimitReason and still unwraps to
// the underlying rate-limit error.
type anonymousRateLimitError struct {
	reason string
	err    error
}

func (e *anonymousRateLimitError) Error() string { return e.reason }
func (e *anonymousRateLimitError) Unwrap() error { return e.err }

func fetchRemoteScaffoldFrom(ctx context.Context, ghClient templateReader,
	upOwner, upRepo, manifestRef, resolvedSHA, forgeName string,
	agentRunnerTags, controlRunnerTags []string,
	controlRunnerVariables map[string]string,
	vendored bool,
) (scaffold.InstallFiles, error) {
	switch forgeName {
	case ForgeGitHub:
		return fetchRemoteGitHubScaffold(ctx, ghClient, upOwner, upRepo, manifestRef, resolvedSHA, vendored)
	case ForgeGitLab:
		return fetchRemoteGitLabScaffold(ctx, ghClient, manifestRef, resolvedSHA, agentRunnerTags, controlRunnerTags, controlRunnerVariables)
	default:
		return nil, fmt.Errorf("unsupported forge %q for remote scaffold fetch", forgeName)
	}
}

func fetchRemoteGitHubScaffold(ctx context.Context, client templateReader,
	upOwner, upRepo, manifestRef, resolvedSHA string, vendored bool,
) (scaffold.InstallFiles, error) {
	content, err := client.GetFileContentAtRef(ctx, upOwner, upRepo, scaffoldGitHubShimPath, manifestRef)
	if err != nil {
		return nil, fmt.Errorf("fetching GitHub shim template at %s: %w", manifestRef, err)
	}

	opts := scaffold.RenderOptionsForInstall(vendored, resolvedSHA, manifestRef)
	opts.UpstreamRepo = upOwner + "/" + upRepo
	rendered, err := scaffold.RenderTemplate("templates/shim-per-repo.yaml", content, opts)
	if err != nil {
		return nil, fmt.Errorf("rendering remote GitHub shim: %w", err)
	}

	files := scaffold.InstallFiles{{
		Path:    ".github/workflows/fullsend.yaml",
		Content: scaffold.PrependManagedHeader(".github/workflows/fullsend.yaml", rendered),
		Mode:    "100644",
	}}

	// The fork pull request stub ships with the shim that triggers on it;
	// a release from before the stub has neither, so it is skipped.
	stubRaw, err := client.GetFileContentAtRef(ctx, upOwner, upRepo, scaffoldGitHubForkPRStubPath, manifestRef)
	switch {
	case err == nil:
		stub, renderErr := scaffold.RenderForkPRStub(stubRaw, opts)
		if renderErr != nil {
			return nil, fmt.Errorf("rendering remote fork pull request stub: %w", renderErr)
		}
		files = append(files, stub)
	case !forge.IsNotFound(err):
		return nil, fmt.Errorf("fetching fork pull request stub template at %s: %w", manifestRef, err)
	}

	for _, path := range scaffold.PerRepoThinCallerPaths() {
		remotePath := "internal/scaffold/fullsend-repo/" + path
		raw, fetchErr := client.GetFileContentAtRef(ctx, upOwner, upRepo, remotePath, manifestRef)
		if fetchErr != nil {
			if forge.IsNotFound(fetchErr) {
				continue
			}
			return nil, fmt.Errorf("fetching remote thin caller %s at %s: %w", path, manifestRef, fetchErr)
		}
		tcRendered, renderErr := scaffold.RenderTemplate(path, raw, opts)
		if renderErr != nil {
			return nil, fmt.Errorf("rendering remote thin caller %s: %w", path, renderErr)
		}
		files = append(files, scaffold.InstallFile{
			Path:    path,
			Content: scaffold.PrependManagedHeader(path, tcRendered),
			Mode:    "100644",
		})
	}

	return files, nil
}

func fetchRemoteGitLabScaffold(ctx context.Context, client templateReader,
	manifestRef, resolvedSHA string, agentRunnerTags, controlRunnerTags []string,
	controlRunnerVariables map[string]string,
) (scaffold.InstallFiles, error) {
	agentTagYAML := scaffold.FormatRunnerTags(agentRunnerTags)
	controlTagYAML := scaffold.FormatRunnerTags(controlRunnerTags)
	versionMarker := scaffold.FormatVersionMarker(resolvedSHA, manifestRef)
	fullsendVersion := scaffold.ResolveFullsendVersion(resolvedSHA, manifestRef)
	runnerImageTag := scaffold.ResolveRunnerImageTag(resolvedSHA, manifestRef)
	controlOnAgentRunners := scaffold.ControlJobsOnAgentRunners(agentRunnerTags, controlRunnerTags)

	var files scaffold.InstallFiles
	// dispatcherRequired is set from the fetched pipeline wrapper: a ref
	// whose wrapper does not include the webhook dispatcher template
	// predates it, so its dispatcher files are skipped rather than
	// synthesized from newer embedded content. A wrapper that does
	// reference them must have both, or the fetch fails.
	dispatcherRequired := false
	for _, sp := range scaffoldGitLabPaths {
		isDispatcherFile := slices.Contains(gitlabDispatcherPaths(), sp.outPath)
		if isDispatcherFile && !dispatcherRequired {
			continue
		}
		content, err := client.GetFileContentAtRef(ctx, shimOwner, shimRepo, sp.repoPath, manifestRef)
		if err != nil {
			return nil, fmt.Errorf("fetching GitLab template %s at %s: %w", sp.repoPath, manifestRef, err)
		}

		if sp.outPath == fullsendPipelineInclude {
			dispatcherRequired = gitlabWrapperReferencesDispatcher(content)
		}

		rendered := strings.ReplaceAll(string(content), "__AGENT_RUNNER_TAGS__", agentTagYAML)
		rendered = strings.ReplaceAll(rendered, "__CONTROL_RUNNER_TAGS__", controlTagYAML)
		// Older pinned refs still ship the pre-split placeholder; stamp
		// remaining occurrences with agent tags so fetch does not leave
		// a literal __RUNNER_TAGS__ in generated CI.
		rendered = strings.ReplaceAll(rendered, "__RUNNER_TAGS__", agentTagYAML)
		rendered = strings.ReplaceAll(rendered, "__FULLSEND_VERSION__", fullsendVersion)
		// Refs that predate the runner image placeholder hardcode the
		// moving ":dev" image; RenderRunnerImageTag rewrites that too so
		// the pinned release runs its own image, not main's.
		rendered = scaffold.RenderRunnerImageTag(rendered, runnerImageTag, controlOnAgentRunners)
		// A ref that predates gitlab.control_runner_variables has no
		// placeholder for them; fail rather than silently drop them.
		rendered, err = scaffold.RenderControlRunnerVariables(sp.outPath, rendered, controlRunnerVariables)
		if err != nil {
			return nil, fmt.Errorf("rendering GitLab template %s at %s: %w", sp.repoPath, manifestRef, err)
		}
		if sp.outPath == fullsendPipelineInclude && versionMarker != "" {
			rendered = scaffold.InsertAfterDocStart(rendered, versionMarker)
		}
		files = append(files, scaffold.InstallFile{
			Path:    sp.outPath,
			Content: []byte(rendered),
			Mode:    scaffold.FileMode(sp.outPath),
		})
	}
	return files, nil
}
