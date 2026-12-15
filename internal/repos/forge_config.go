package repos

import (
	"regexp"
	"strings"
	"sync"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

var (
	// GitHub owner and repository names are case-insensitive, so the
	// repository part of a uses: line matches in any case (a configured
	// github.fullsend_repo such as Fullsend-AI/Fullsend renders verbatim).
	ghWorkflowRefPattern = regexp.MustCompile(
		`uses:\s+(?i:fullsend-ai/fullsend)/\.github/workflows/[^@]+@(\S+)`,
	)
	ghShimRefPattern = regexp.MustCompile(
		`(uses:\s+(?i:` + shimOwner + `/` + shimRepo + `)/[^@]+@)\S+([ \t]*#.*)?`,
	)
	// \b anchors the match to a bare ref: token so it does not match a
	// longer *_ref: key. The optional (?:\s+\(.*?\))? matches SHA
	// annotations like "(v0.34.0)". The GitLab version marker is a ref:
	// line injected into the pipeline wrapper at install time.
	glWorkflowRefPattern = regexp.MustCompile(
		`(?m)\bref:\s+['"]?(\S+?)['"]?(?:\s+\(.*?\))?[ \t]*$`,
	)
	glShimRefPattern = regexp.MustCompile(
		`(?m)(\bref:\s+)['"]?\S+?['"]?(?:\s+\(.*?\))?[ \t]*$`,
	)
)

// ForgeConfig holds forge-specific CI paths and regex patterns used by
// status and upgrade operations. Each forge has different workflow file
// conventions and ref syntax. When populated by a ForgeClientFactory,
// the Client field carries a live API client for the forge.
type ForgeConfig struct {
	// Client is the API client for this forge. Set by ForgeClientFactory;
	// nil when ForgeConfig is constructed by ForgeConfigFor (pattern-only).
	Client forge.Client

	// WorkflowPaths lists the shim workflow file paths to try, in order.
	WorkflowPaths []string

	// WorkflowRefPattern extracts the @ref from a fullsend shim workflow.
	WorkflowRefPattern *regexp.Regexp

	// ShimRefPattern matches all @ref occurrences in fullsend uses: lines
	// within a workflow file, used by upgrade to rewrite refs.
	ShimRefPattern *regexp.Regexp

	// UpstreamRepo is the configured reusable workflow repository
	// (github.fullsend_repo) set by ForUpstreamRepo when it differs from
	// fullsend-ai/fullsend; empty otherwise.
	UpstreamRepo string
}

// ForgeClientFactory creates ForgeConfig instances with a live Client.
// The CLI layer implements this with lazy client creation and caching.
type ForgeClientFactory interface {
	// ConfigFor returns a ForgeConfig with a live Client for the named forge.
	// The factory lazily creates and caches clients, so a GitLab token is
	// only required if the manifest actually contains GitLab entries.
	ConfigFor(forgeName string) (ForgeConfig, error)
}

// AnonymousUpstreamClientFactory is implemented by a ForgeClientFactory
// that can build a GitHub client without credentials. When no GitHub
// client is configured, the configuration schema of a pinned fullsend_ref
// is looked up through it on the public workflow repository (#10512).
type AnonymousUpstreamClientFactory interface {
	// AnonymousUpstreamClient returns an unauthenticated GitHub client,
	// or nil when none can be built.
	AnonymousUpstreamClient() forge.Client
}

// GitHubForgeConfig returns the ForgeConfig for GitHub repositories.
// GitHub Actions workflow files live under .github/workflows/ and use
// the "uses: owner/repo/.github/workflows/file@ref" syntax.
func GitHubForgeConfig() ForgeConfig {
	return ForgeConfig{
		WorkflowPaths: []string{
			".github/workflows/fullsend.yml",
			".github/workflows/fullsend.yaml",
		},
		WorkflowRefPattern: ghWorkflowRefPattern,
		ShimRefPattern:     ghShimRefPattern,
	}
}

// githubUpstreamPatterns caches the compiled patterns of
// ForUpstreamRepo, keyed by owner/repo slug.
var githubUpstreamPatterns sync.Map

type githubRefPatterns struct {
	workflow *regexp.Regexp
	shim     *regexp.Regexp
}

// ForUpstreamRepo returns fc with GitHub ref patterns that match uses:
// lines naming either fullsend-ai/fullsend or the configured reusable
// workflow repository slug (github.fullsend_repo), so status and upgrade
// read and rewrite the refs of callers that use the configured repository
// as well as those installed before it was configured. Content drift then
// rewrites callers that still name the previous repository. fc is
// returned unchanged for GitLab, or when slug is empty or names
// fullsend-ai/fullsend.
func (fc ForgeConfig) ForUpstreamRepo(forgeName, slug string) ForgeConfig {
	if forgeName == ForgeGitLab || slug == "" || strings.EqualFold(slug, shimOwner+"/"+shimRepo) || ValidateFullsendRepo(slug) != nil {
		return fc
	}
	p, ok := githubUpstreamPatterns.Load(slug)
	if !ok {
		repos := `(?i:` + regexp.QuoteMeta(shimOwner+"/"+shimRepo) + `|` + regexp.QuoteMeta(slug) + `)`
		p, _ = githubUpstreamPatterns.LoadOrStore(slug, githubRefPatterns{
			workflow: regexp.MustCompile(`uses:\s+` + repos + `/\.github/workflows/[^@]+@(\S+)`),
			shim:     regexp.MustCompile(`(uses:\s+` + repos + `/[^@]+@)\S+([ \t]*#.*)?`),
		})
	}
	patterns := p.(githubRefPatterns)
	fc.WorkflowRefPattern = patterns.workflow
	fc.ShimRefPattern = patterns.shim
	fc.UpstreamRepo = slug
	return fc
}

// GitLabForgeConfig returns the ForgeConfig for GitLab repositories.
// GitLab CI files live under .gitlab/ci/ and use include: directives
// with ref: fields. The pipeline wrapper carries the version marker
// (#7707). Native dispatch itself was removed in #7322 (see ADR 0067).
// ShimRefPattern matches the injected ref: marker line for upgrade
// drift detection.
func GitLabForgeConfig() ForgeConfig {
	return ForgeConfig{
		WorkflowPaths: []string{
			fullsendPipelineInclude,
		},
		WorkflowRefPattern: glWorkflowRefPattern,
		ShimRefPattern:     glShimRefPattern,
	}
}

// defaultForgeConfig is the GitHub forge config, used as a fallback
// when no forge is specified. This preserves backward compatibility
// with code paths that predate the multi-forge manifest support.
var defaultForgeConfig = GitHubForgeConfig()

// ForgeConfigFor returns the ForgeConfig for the given forge name.
// Unknown values (including empty string) default to GitHub. This is
// intentional: callers in legacy code paths may pass an empty forge,
// and Validate() catches invalid forge names before they reach here.
func ForgeConfigFor(forgeName string) ForgeConfig {
	switch forgeName {
	case ForgeGitLab:
		return GitLabForgeConfig()
	default:
		return GitHubForgeConfig()
	}
}
