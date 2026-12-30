Warning: truncated output (original token count: 114902)
Total output lines: 10382

package cli

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/binary"
	"github.com/fullsend-ai/fullsend/internal/botidentity"
	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/envfile"
	"github.com/fullsend-ai/fullsend/internal/evalmeasure"
	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/fetchsvc"
	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	gl "github.com/fullsend-ai/fullsend/internal/forge/gitlab"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/gitfetch"
	"github.com/fullsend-ai/fullsend/internal/harness"
	vertexinference "github.com/fullsend-ai/fullsend/internal/inference/vertex"
	"github.com/fullsend-ai/fullsend/internal/inference/vertexauth"
	"github.com/fullsend-ai/fullsend/internal/mintclient"
	"github.com/fullsend-ai/fullsend/internal/mintcore"
	"github.com/fullsend-ai/fullsend/internal/normevent"
	"github.com/fullsend-ai/fullsend/internal/oidcfetch"
	"github.com/fullsend-ai/fullsend/internal/pluginformat"
	"github.com/fullsend-ai/fullsend/internal/prescript"
	"github.com/fullsend-ai/fullsend/internal/randutil"
	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/fullsend-ai/fullsend/internal/resolve"
	"github.com/fullsend-ai/fullsend/internal/retry"
	agentruntime "github.com/fullsend-ai/fullsend/internal/runtime"
	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
	"github.com/fullsend-ai/fullsend/internal/security"
	"github.com/fullsend-ai/fullsend/internal/statuscomment"
	"github.com/fullsend-ai/fullsend/internal/telemetry"
	"github.com/fullsend-ai/fullsend/internal/tracker"
	"github.com/fullsend-ai/fullsend/internal/ui"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const (
	// maxContextScanDepth is the maximum directory depth for scanning context
	// files. Shared between host-side (scanRepoContextFiles) and sandbox-side
	// (buildScanContextCommand) scans to ensure parity.
	maxContextScanDepth = 5

	// metricsFile is the filename written to the run directory with behavioral metrics.
	metricsFile = "metrics.json"

	// Default agents repository for runtime fallback when an agent is not
	// registered in config. The binary resolves the commit SHA for the
	// version ref returned by resolveAgentsRef and fetches the harness
	// dynamically. See resolveAgentsRef for the ref selection logic.
	defaultAgentsRepoOwner = "fullsend-ai"
	defaultAgentsRepoName  = "agents"

	// maxSandboxNameLen is the maximum length of an OpenShell sandbox name.
	// OpenShell enforces this at creation time.
	maxSandboxNameLen = 19

	// validationFeedbackFile is the filename written to an iteration directory
	// with the validation script's output when feedback_mode is set. The next
	// iteration reads this to construct a prompt that includes the error.
	validationFeedbackFile = "validation-feedback.txt"

	// maxFeedbackBytes caps the validation output injected into the agent prompt
	// to avoid exceeding command-line or context limits. 10 KiB is enough for
	// lint/type-check diagnostics without overwhelming the model's context.
	maxFeedbackBytes = 10 * 1024

	// Over-long validation feedback keeps its first feedbackHeadBytes (2 KiB)
	// and last feedbackTailBytes (8 KiB), because its failures usually come
	// near the end. They add up to maxFeedbackBytes; the
	// "[truncated: N bytes omitted]" line is added on top of that limit.
	// See #9850.
	feedbackHeadBytes = 2 * 1024
	feedbackTailBytes = maxFeedbackBytes - feedbackHeadBytes

	// Fixed feedback keeps sandbox errors and paths out of the prompt.
	repoRejectedFeedback            = "Repository output was rejected because one or more repository requirements were not met. A plain directory is supported. For a checkout, keep a real root .git directory, avoid shared or redirected Git metadata such as commondir or alternate object stores, and do not introduce new shallow boundaries; if the needed history is missing, fetch full history when possible instead of editing shallow state directly. Downloaded .git/packed-refs must be at most 32 MiB and .git/shallow at most 4 MiB. Inspect the checkout, correct any requirement violation while preserving existing work, then retry."
	repoValidationUncertainFeedback = "Repository output could not be validated. The checkout may be invalid, or Git, the runner, or the filesystem may have failed. Check the checkout and retry."

	// Run-scoped inference providers resolved from the selected agent.
	runProviderVertex = "vertex"
	runProviderOpenAI = "openai"
	// runProviderGateway marks a pi or codex parent on the inference gateway route
	// (a gateway/ model, ADR 0137).
	runProviderGateway = "gateway"
	// runProviderNone marks runtimes that do no inference (dummy,
	// dummy-playback).
	runProviderNone = "none"
)

// prepareGitHubWIF is a seam so tests can stub the GitHub-to-Google
// credential exchange.
var prepareGitHubWIF = vertexauth.PrepareGitHubWIF

// preflightCheckTimeout bounds the execution time for a validation_loop
// preflight_check command. Mirrors the preflightGitHubTimeout pattern —
// these are fast host-side dependency checks that should never hang. A var
// (not const) so tests can shrink it to genuinely exercise deadline expiry
// without waiting out the real duration.
var preflightCheckTimeout = 30 * time.Second

// preflightWaitDelay bounds how long a preflight command's teardown may run
// after preflightCheckTimeout fires (#8861). Killing sh -c does not kill
// non-exec children (e.g. "sleep 300; true"), which keep the output pipe
// open; cmd.WaitDelay force-closes the pipe so CombinedOutput returns. A var
// so tests can shrink it.
var preflightWaitDelay = 5 * time.Second

// remintForPostScriptTimeout bounds the post-script token remint (#7231).
// It runs on a context derived from context.WithoutCancel so a parent-ctx
// cancellation near the run's own budget (e.g. a CI job-level timeout)
// cannot abort the remint before it gets a chance to complete — the same
// problem this remint exists to work around. The bound keeps a mint-service
// outage from hanging teardown indefinitely; remint failure is non-fatal.
//
// Set to mintclient.MaxMintDuration rather than an unrelated fixed number:
// mintclient.MintToken has its own retry schedule (fetchOIDCJWT for up to
// about a minute, callMint up to 5 attempts, both with exponential
// backoff — see that const's doc for the full accounting), which can
// already take longer than a shorter, arbitrarily-chosen bound. A bound
// shorter than the client's own schedule would routinely cut retries
// short mid-backoff and fall through to the expired token this remint
// exists to replace — the exact failure this remint exists to fix (#7231).
var remintForPostScriptTimeout = mintclient.MaxMintDuration

// defaultAgentsRepoURLPrefix is the base URL for fetching agent harnesses
// from the agents repository. It is a var (not const) to allow test overrides.
var defaultAgentsRepoURLPrefix = "https://raw.githubusercontent.com/fullsend-ai/agents/"

// defaultAgentsRepoKnownAgents lists first-party agents available in the
// fullsend-ai/agents repository. Only these agents are eligible for the
// runtime fallback — custom agents are never tried against the agents repo.
//
// This is a transitional mechanism to support agent extraction. It will
// be removed once all users have migrated to config-driven agent
// registration (ADR 0058 Phase 5).
var defaultAgentsRepoKnownAgents = func() map[string]bool {
	known := make(map[string]bool, len(config.ValidAgentNames()))
	for _, name := range config.ValidAgentNames() {
		known[name] = true
	}
	return known
}()

// statusMintToken is the test seam for minting tokens. Shared by both
// setupStatusNotifier (status comment tokens) and mintAgentToken (agent
// runtime tokens). Tests that override it affect both paths.
var statusMintToken = mintclient.MintToken

// statusNewForgeClientFn constructs the GitHub client for status comments.
// It stays on api.github.com unless GITHUB_SERVER_URL names another GitHub
// instance and GITHUB_API_URL is that instance's API
// (newConfiguredHostGitHubClient), so a run on such a host posts its status
// there while the write-scoped token can never be redirected by
// GITHUB_API_URL alone.
// Override in tests to capture status writes without calling GitHub.
var statusNewForgeClientFn = func(token string) forge.Client {
	return newConfiguredHostGitHubClient(token)
}

// agentWorkingDirExcludes lists fullsend-reserved directory patterns that
// must stay out of commits. They are appended to .git/info/exclude before
// the agent runs. Host run output (often named output/) is excluded only
// when it actually sits inside --target-repo — see outputDirExcludeRel.
var agentWorkingDirExcludes = []string{
	".agentready/",
	".fullsend-workspace/",
}

// resolveFlags groups CLI flags that control remote resource resolution.
type resolveFlags struct {
	offline      bool
	maxDepth     int
	maxResources int
	treeFetcher  gitfetch.TreeFetchFunc // injected by tests; nil means use default
	gitToken     string                 // injected by tests; empty means resolve from env

	// checkDefaultBranchKillSwitch also reads kill_switch at the head of
	// the default branch of GITHUB_REPOSITORY (#10393).
	checkDefaultBranchKillSwitch bool
	// defaultBranchClient builds the client for that read; injected by
	// tests, nil means newConfiguredHostGitHubClient.
	defaultBranchClient func(token string) forge.Client
}

// statusOpts holds the optional status notification parameters for a run.
type statusOpts struct {
	runURL        string
	statusRepo    string
	statusNum     int
	statusComment int
	mintURL       string

	// trackerSource is the event source system ("github", "gitlab",
	// "jira"), extracted from the normalized event's source.system field.
	// When set to "jira", status notifications route to Jira instead of
	// the code-hosting forge (ADR 0093). Empty means unset (falls back to
	// forgePlatform).
	trackerSource string
	// trackerProject is the Jira project key (e.g. "PROJ"), extracted
	// from the normalized event's entity.key. Only meaningful when
	// trackerSource is "jira".
	trackerProject string
}

// aggregateMetrics holds accumulated behavioral metrics across retry iterations.
type aggregateMetrics struct {
	NumTurns     int     `json:"num_turns"`
	TotalCostUSD float64 `json:"total_cost_usd"`
	// CostStatus says whether the runtime reported the cost of the
	// iterations aggregated: "reported" when every one reported all of it,
	// "partial" when only part was reported (TotalCostUSD covers that
	// part), "not_reported" for none, when TotalCostUSD is 0 because no
	// cost was reported, not because the run was free (#10006). Empty until
	// an iteration is aggregated.
	CostStatus CostStatus `json:"cost_status,omitempty"`
	TokenUsage struct {
		Input         int `json:"input"`
		Output        int `json:"output"`
		Reasoning     int `json:"reasoning"`
		CacheCreation int `json:"cache_creation"`
		CacheRead     int `json:"cache_read"`
	} `json:"token_usage"`
	Iterations int    `json:"iterations"`
	ToolCalls  int    `json:"tool_calls"`
	Model      string `json:"model,omitempty"`
	// Runtime is the backend that ran the iterations (claude, pi, codex,
	// dummy, dummy-playback), so artifacts record which runtime a per-repo
	// `runtime:` selected.
	Runtime string `json:"runtime,omitempty"`
	// RequestedRuntime is the runtime selected for the run (config file or a
	// --runtime/FULLSEND_RUNTIME override); Runtime is what actually ran.
	RequestedRuntime string `json:"requested_runtime,omitempty"`
	// RuntimeSource is where RequestedRuntime came from: "--runtime flag",
	// "FULLSEND_RUNTIME", the config file path, or "default (config not found)".
	RuntimeSource string `json:"runtime_source,omitempty"`
	// RequestedModel is the model handed to the runtime after the per-run
	// overrides (--model, FULLSEND_MODEL, and the runtime-scoped
	// FULLSEND_PI_MODEL / FULLSEND_CODEX_MODEL) were applied; Model is what
	// the provider reported.
	RequestedModel string `json:"requested_model,omitempty"`
	// OverrideSource records where RequestedModel came from ("--model flag",
	// "FULLSEND_MODEL", "FULLSEND_PI_MODEL", "FULLSEND_CODEX_MODEL",
	// "harness", "default") so a silent override is visible after the fact.
	OverrideSource string `json:"override_source,omitempty"`
	// PerModelUsage attributes the totals above to the model specs that
	// spent them. Only runtimes that dispatch sub-agents fill it: pi's
	// Agent tool on every iteration of such a run — including one that
	// dispatched nothing, whose parent entry is what keeps the breakdown
	// summing to the totals across a retry — and claude from each
	// iteration's result modelUsage. A run on a runtime without sub-agents
	// keeps metrics.json as it was.
	PerModelUsage map[string]agentruntime.ModelUsage `json:"per_model_usage,omitempty"`
	// FallbackFrom lists the models the run moved off before Model took
	// over (#8426; see agentruntime.RunMetrics.FallbackFrom), from the last
	// iteration that fell back. Absent when none did.
	FallbackFrom []string `json:"fallback_from,omitempty"`
	// FallbackReasons says why the run moved off each FallbackFrom entry,
	// at the same index (see agentruntime.RunMetrics.FallbackReasons), from
	// the same iteration. Absent when none fell back.
	FallbackReasons []string `json:"fallback_reasons,omitempty"`
	// costIterations counts the iterations aggregated that used tokens or
	// cost, costReportedIterations those whose whole cost the runtime
	// reported, and costNotReportedIterations those where it reported none;
	// CostStatus is derived from the three. emptyCostReported is whether an
	// iteration that used nothing reported a cost, which sets CostStatus
	// only while no iteration has used anything.
	costIterations, costReportedIterations, costNotReportedIterations int
	emptyCostReported                                                 bool
}

func writeMetricsJSON(dir string, m aggregateMetrics) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, metricsFile), append(data, '\n'), 0o644)
}

var (
	errParsingConfigRuntime = errors.New("parsing config for runtime selection")
	errResolvingRuntime     = errors.New("resolving runtime")
)

// resolveBackendForAgent applies the agents: entry's runtime for agentName
// (validated like the repo-wide key) before falling back to repoRuntime.
// The boolean reports whether the per-agent entry was the source.
func resolveBackendForAgent(agents []config.AgentEntry, repoRuntime, agentName string) (agentruntime.Backend, bool, error) {
	backend, perAgent, resolveErr := agentruntime.ResolveForAgent(agents, repoRuntime, agentName)
	if resolveErr != nil {
		return agentruntime.Backend{}, false, fmt.Errorf("%w: %w", errResolvingRuntime, resolveErr)
	}
	return backend, perAgent, nil
}

// agentSettingsSource is the source label for a value that came from the
// agents: entry for agentName in the config file at path; it appears in the
// plan block, the stderr selection line and metrics.json next to the
// flag/env labels. path is the effective (overlay) config file: an entry
// merged from config.base.yaml is reported through it.
func agentSettingsSource(configPath, agentName string) string {
	return fmt.Sprintf("%s agents.%s", configPath, agentName)
}

// runConfig is the config file consulted by `fullsend run` for runtime
// selection and per-agent settings: the file at the requested path, or the
// sibling .fullsend/config.yaml when that is absent. Configs are loaded
// layered (config.yaml over config.base.yaml, ADR 0069) so a preset base
// can carry runtime: or agents: entries.
type runConfig struct {
	// source is the file the values came from, or "" when none exists.
	source string
	// perRepo is the layered per-repo config; nil when no file exists.
	perRepo config.PerRepoConfigReader
}

// loadRunConfig reads the config for `fullsend run` (see runConfig). A
// missing file is not an error: the zero runConfig means "use defaults".
func loadRunConfig(path string) (runConfig, error) {
	_, readErr := os.ReadFile(path)
	source := path
	if readErr != nil && os.IsNotExist(readErr) {
		alt := filepath.Join(filepath.Dir(path), ".fullsend", config.OverlayConfigFile)
		_, readErr = os.ReadFile(alt)
		if readErr == nil {
			source = alt
		}
	}
	if readErr != nil {
		if !os.IsNotExist(readErr) {
			return runConfig{source: source}, fmt.Errorf("reading config.yaml for runtime selection: %w", readErr)
		}
		// No overlay anywhere: a base-only directory (config.base.yaml
		// without config.yaml) still counts, next to the requested path
		// or under the sibling .fullsend/.
		for _, dir := range []string{filepath.Dir(path), filepath.Join(filepath.Dir(path), ".fullsend")} {
			base := filepath.Join(dir, config.BaseConfigFile)
			if _, statErr := os.Stat(base); statErr != nil {
				continue
			}
			cfg, loadErr := config.LoadConfig(dir, config.LoadOpts{MissingOK: false})
			if loadErr != nil {
				return runConfig{source: base}, fmt.Errorf("%w: %w", errParsingConfigRuntime, loadErr)
			}
			if perRepoCfg, ok := cfg.(config.PerRepoConfigReader); ok {
				return runConfig{source: base, perRepo: perRepoCfg}, nil
			}
		}
		return runConfig{}, nil
	}
	cfg, loadErr := config.LoadConfig(filepath.Dir(source), config.LoadOpts{MissingOK: false})
	if loadErr != nil {
		return runConfig{source: source}, fmt.Errorf("%w: %w", errParsingConfigRuntime, loadErr)
	}
	perRepoCfg, ok := cfg.(config.PerRepoConfigReader)
	if !ok {
		return runConfig{source: source}, fmt.Errorf("%w: unexpected config type %T", errParsingConfigRuntime, cfg)
	}
	return runConfig{source: source, perRepo: perRepoCfg}, nil
}

// siblingConfigBlockError fails a run whose agents: entry has a harness:
// block in the sibling .fullsend/config.yaml that loadRunConfig falls back
// to. The entry's runtime, model and effort are read from there, but a block
// composes only from the config at the root of --fullsend-dir, and dropping
// it would run the agent without its settings.
func siblingConfigBlockError(path, agentName string) error {
	rc, err := loadRunConfig(path)
	if err != nil || rc.perRepo == nil {
		return nil // reported where the run loads this config
	}
	if filepath.Dir(rc.source) == filepath.Dir(path) {
		return nil // the config blocks compose from
	}
	if len(config.HarnessBlocksFor(rc.perRepo.AgentEntries(), agentName)) == 0 {
		return nil
	}
	return fmt.Errorf("%s: the %q agents entry has a harness: block, which applies only when --fullsend-dir is the directory that holds config.yaml; pass --fullsend-dir %s", rc.source, agentName, filepath.Dir(rc.source))
}

// backendFromConfigFile selects the runtime for agentName from the config
// file at path (see loadRunConfig for which file and layering). The
// returned source names the file, suffixed with agents.<agent>
// when the per-agent entry decided, or the built-in default when no file
// exists.
func backendFromConfigFile(path, agentName string) (agentruntime.Backend, string, error) {
	rc, err := loadRunConfig(path)
	if err != nil {
		return agentruntime.Backend{}, rc.source, err
	}
	return rc.backend(agentName)
}

// backend resolves the runtime for agentName from the loaded config.
func (rc runConfig) backend(agentName string) (agentruntime.Backend, string, error) {
	switch {
	case rc.perRepo != nil:
		backend, perAgent, resolveErr := resolveBackendForAgent(rc.perRepo.AgentEntries(), rc.perRepo.ConfigRuntime(), agentName)
		if resolveErr != nil {
			return agentruntime.Backend{}, rc.source, resolveErr
		}
		source := rc.source
		if perAgent {
			source = agentSettingsSource(rc.source, agentName)
		}
		return backend, source, nil
	default:
		return agentruntime.Default(), "default (config not found)", nil
	}
}

// agentSettings returns the effective agents: entry for agentName from the
// loaded config, after validating every entry, so a mistyped entry (a
// name-only entry for "coder") fails the run instead of silently running
// the agent without its settings. `fullsend run` never calls Validate() on
// the config it loads, so this is where those values get checked. Missing
// files carry no entries.
func (rc runConfig) agentSettings(agentName string) (config.AgentEntry, bool, error) {
	var (
		agents    []config.AgentEntry
		allowlist []string
	)
	switch {
	case rc.perRepo != nil:
		agents, allowlist = rc.perRepo.AgentEntries(), rc.perRepo.AllowedResources()
	default:
		return config.AgentEntry{}, false, nil
	}
	if len(agents) == 0 {
		return config.AgentEntry{}, false, nil
	}
	if err := config.ValidateAgentEntries(agents, config.EnsureDefaultAllowedRemoteResources(allowlist)); err != nil {
		return config.AgentEntry{}, false, fmt.Errorf("%s: %w", rc.source, err)
	}
	entry, found := config.AgentSettingsFor(agents, agentName)
	if !found || !entry.HasSettings() {
		return config.AgentEntry{}, false, nil
	}
	return entry, true, nil
}

// applyAgentSettings applies the agents: entry's model/effort for the
// running agent to the composed harness, beneath the per-run flag/env
// overrides (which stay in charge when set). The entry was validated by
// agentSettings; the runtime part is applied by backendFromConfigFile.
func applyAgentSettings(h *harness.Harness, o *runOverrides, entry config.AgentEntry, agentName, configPath string) {
	source := agentSettingsSource(configPath, agentName)
	if o.model == "" && entry.Model != "" {
		h.Model = entry.Model
		o.modelSource = source
	}
	if o.effort == "" && entry.Effort != "" {
		h.Effort = entry.Effort
		o.effortSource = source
	}
}

func newRunCmd() *cobra.Command {
	var fullsendDir string
	var outputBase string
	var targetRepo string
	var fullsendBinary string
	var envFiles []string
	var noPostScript bool
	var debugFilter string
	var keepSandbox bool
	var forgeFlag string
	var eventFile string
	var rFlags resolveFlags
	var sOpts statusOpts
	var oFlags runOverrideFlags

	cmd := &cobra.Command{
		Use:   "run <agent-name>",
		Short: "Run an agent",
		Long:  "Execute an agent by name: read its harness YAML, set up the sandbox, and run the agent.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			agentName := args[0]
			printer := ui.New(os.Stdout)
			return runAgent(cmd.Context(), agentName, fullsendDir, outputBase, targetRepo, fullsendBinary, envFiles, noPostScript, debugFilter, forgeFlag, eventFile, rFlags, sOpts, printer, keepSandbox, oFlags, fixJiraDependencies{})
		},
	}

	addFullsendDirFlag(cmd, &fullsendDir)
	cmd.Flags().StringVar(&outputBase, "output-dir", "", "base directory for run output (default: /tmp/fullsend)")
	cmd.Flags().StringVar(&targetRepo, "target-repo", "", "path to the target repository")
	cmd.Flags().StringVar(&fullsendBinary, "fullsend-binary", "", "path to a Linux fullsend binary to copy into the sandbox (default: current executable)")
	cmd.Flags().StringArrayVar(&envFiles, "env-file", nil, "load environment variables from a dotenv file (repeatable)")
	cmd.Flags().BoolVar(&noPostScript, "no-post-script", false, "skip post-script execution (agent still runs full inference)")
	cmd.Flags().BoolVar(&keepSandbox, "keep-sandbox", false, "skip sandbox and download directory deletion after the run (useful for post-failure inspection)")
	cmd.Flags().StringVar(&debugFilter, "debug", "", `enable agent runtime debug logging with optional category filter (e.g. "api,hooks")`)
	cmd.Flags().Lookup("debug").NoOptDefVal = "*"
	cmd.Flags().StringVar(&forgeFlag, "forge", "", `forge platform to use (e.g. "github", "gitlab", "forgejo"); auto-detected from CI env vars when omitted`)
	cmd.Flags().StringVar(&eventFile, "event-file", "", "path to a normalized event JSON file for CEL overlay resolution (ADR 0088)")
	cmd.Flags().StringVar(&oFlags.artifactPolicyFile, "artifact-policy-file", "", "write the runner's artifact policy to a host-only file for prepare-artifacts")
	cmd.Flags().BoolVar(&rFlags.offline, "offline", false, "reject network fetches; only use cached remote resources")
	cmd.Flags().BoolVar(&rFlags.checkDefaultBranchKillSwitch, "check-default-branch-kill-switch", false, "GitHub only: also stop when kill_switch is on in .fullsend/ at the head of the default branch of $GITHUB_REPOSITORY, or when it cannot be read there")
	cmd.MarkFlagsMutuallyExclusive("offline", "check-default-branch-kill-switch")
	cmd.Flags().IntVar(&rFlags.maxDepth, "max-depth", resolve.DefaultMaxDepth, "maximum dependency depth for transitive resolution (0 disables)")
	cmd.Flags().IntVar(&rFlags.maxResources, "max-resources", resolve.DefaultMaxResources, "maximum total remote resources per harness")
	cmd.Flags().StringVar(&sOpts.runURL, "run-url", "", "URL of the CI/CD run for status comments")
	cmd.Flags().StringVar(&sOpts.statusRepo, "status-repo", "", "repository (owner/repo) for status comments")
	cmd.Flags().IntVar(&sOpts.statusNum, "status-number", 0, "issue/PR number for status comments")
	cmd.Flags().IntVar(&sOpts.statusComment, "status-comment-id", 0, "ID of the triggering comment, for comment-scoped reactions on slash-command runs (optional)")
	cmd.Flags().StringVar(&sOpts.mintURL, "mint-url", "", "mint service URL for agent and status tokens (default: layered mint_url from --fullsend-dir, then $FULLSEND_MINT_URL)")
	cmd.Flags().StringVar(&oFlags.runtime, "runtime", "", "override the agent runtime from config.yaml for this run (claude, pi, codex, opencode, dummy or dummy-playback; also $FULLSEND_RUNTIME)")
	cmd.Flags().StringVar(&oFlags.model, "model", "", "override the harness/agent model for this run (alias such as opus/sonnet/haiku, a model id, or provider/id on pi, codex, and opencode — codex takes OpenAI ids and gateway/<model> only; also $FULLSEND_MODEL)")
	cmd.Flags().StringVar(&oFlags.effort, "effort", "", "override the harness effort level for this run (low, medium, high, xhigh, max; also $FULLSEND_EFFORT)")
	_ = cmd.MarkFlagRequired("target-repo")

	return cmd
}

func runAgent(ctx context.Context, agentName, fullsendDir, outputBase, targetRepo, fullsendBinary string, envFiles []string, noPostScript bool, debug string, forgeFlag string, eventFile string, rFlags resolveFlags, sOpts statusOpts, printer *ui.Printer, keepSandbox bool, oFlags runOverrideFlags, fixDeps fixJiraDependencies) (runErr error) {
	printer.Banner(Version())
	printer.Blank()
	printer.Header("Running agent: " + agentName)
	printer.Blank()

	if rFlags.maxDepth < 0 {
		return fmt.Errorf("--max-depth must be >= 0, got %d", rFlags.maxDepth)
	}
	if rFlags.maxResources < 1 {
		return fmt.Errorf("--max-resources must be >= 1, got %d", rFlags.maxResources)
	}

	// 0. Load env files before anything else so vars are available for harness expansion.
	for _, ef := range envFiles {
		if err := envfile.Load(ef); err != nil {
			return fmt.Errorf("loading env file %s: %w", ef, err)
		}
	}

	// Take the runner secrets bundle (ADR 0136) out of the environment
	// before any child process starts: takeRunnerSecretsBundle deletes the
	// bundle file and removes both bundle variables from the environment.
	// The native contents are read and validated only once the source is
	// known, because a Vault connection (ADR 0155) may supply the bundle.
	nativeBundle := takeRunnerSecretsBundle()
	// A bundle that could not be removed from the environment or deleted
	// from disk stays readable by child processes, so fail closed whether
	// or not Vault supplies the bundle.
	if nativeBundle.cleanupErr != nil {
		printer.StepFail("Could not remove the runner secrets bundle")
		return nativeBundle.cleanupErr
	}

	absFullsendDir, err := filepath.Abs(fullsendDir)
	if err != nil {
		return fmt.Errorf("resolving fullsend dir: %w", err)
	}

	outputBase, err = resolveOutputBase(outputBase)
	if err != nil {
		return err
	}

	// 1. Resolve and load harness.
	harnessStart := time.Now()

	policy := fetch.DefaultPolicy
	policy.Offline = rFlags.offline

	// Best-effort org config loading — provides the allowlist for base
	// harness fetching and the agent registry for config-driven resolution.
	// If the file is missing or unparseable, resolveAgentSource falls back
	// to agents-repo resolution; a malformed file is warned by
	// tryLoadOrgConfig but not surfaced as a distinct error here.
	orgConfigPath := filepath.Join(absFullsendDir, "config.yaml")
	//
	// The layered config (config.yaml over config.base.yaml) is loaded
	// strictly: a layer that exists but cannot be loaded (malformed,
	// unreadable, or a rejected per-org format) must not be treated as
	// absent, and a base-only config must be honored. Substituting the
	// default allowlist for an explicit allowed_remote_resources
	// (including a deny-all) would allow remote fetching before the load
	// error surfaces. The config is absent only when neither layer exists.
	orgCfg, err := loadLockConfig(orgConfigPath)
	if err != nil {
		printer.StepFail("Failed to load fullsend config")
		// Best effort: the native bundle only feeds redaction here.
		failureSecrets, _ := nativeBundle.parse()
		reportConfigLoadFailure(ctx, agentName, absFullsendDir, forgeFlag, eventFile, sOpts, failureSecrets, err, printer)
		return err
	}

	if err := siblingConfigBlockError(orgConfigPath, agentName); err != nil {
		printer.StepFail("Failed to load fullsend config")
		return err
	}

	// Detect forge platform after config is loaded so config.forge can be consulted (ADR 0088).
	forgePlatform, err := detectForgePlatform(forgeFlag, orgCfg)
	if err != nil {
		printer.StepFail("Invalid --forge flag")
		return err
	}

	// Fallback for absent config; EnsureDefaultAllowedRemoteResources
	// handles the omitted-field case when a config is present.
	orgAllowlist := config.DefaultAllowedRemoteResources()
	if orgCfg != nil {
		orgAllowlist = orgCfg.AllowedResources()
	}

	// A Forgejo run never reads a GitHub token: its job's GITHUB_TOKEN is
	// the Forgejo run token, which must not be sent to GitHub.
	resolveRunGitHubToken := runGitHubTokenResolver(forgePlatform)
	composeGitToken := rFlags.gitToken
	if composeGitToken == "" {
		var tokenErr error
		composeGitToken, tokenErr = resolveRunGitHubToken()
		if tokenErr != nil {
			printer.StepWarn("Git token not available; private repo skill fetches may fail")
		}
	}

	// Load normalized event for CEL overlay resolution (ADR 0088).
	// When --event-file is provided, the event is passed to ComposeOpts.Event
	// so ResolveOverlays can evaluate overlay when expressions.
	var eventMap map[string]any
	// INVARIANT: the event file is read, and an unreadable one fails the
	// run, before resolveRunProgressVerbosity runs below; that function
	// still fails closed on its own when it cannot read the file.
	if eventFile != "" {
		ev, evMap, evErr := readRunEventFile(eventFile)
		if evErr != nil {
			return evErr
		}
		eventMap = evMap

		// Extract tracker provenance for status routing (ADR 0093).
		// When the event originated from Jira, status notifications
		// should be posted to Jira, not to the code-hosting forge.
		sOpts.trackerSource = string(ev.Source.System)
		if ev.Source.System == normevent.SystemJira {
			if ev.Entity.Key == "" {
				return fmt.Errorf("Jira event from --event-file is missing entity.key")
			}
			proj, num, ok := parseJiraKey(ev.Entity.Key)
			if !ok {
				return fmt.Errorf("Jira event from --event-file has unparseable entity.key %q", ev.Entity.Key)
			}
			sOpts.trackerProject = proj
			sOpts.statusNum = num
		}
	}
	// Fallback: extract _normalized_event from the dispatch event-payload
	// channel when --event-file is not provided. The Go dispatch path
	// (ProjectExecutionRef) embeds the complete normalized event in the
	// legacy event_payload as _normalized_event (#6748). Try the on-disk
	// dispatch file first (written by reusable-dispatch.yml), then
	// GITHUB_EVENT_PATH (workflow_call path where event_payload is nested
	// in inputs).
	if eventMap == nil {
		eventMap = extractNormalizedEventFromDispatch(absFullsendDir)
	}

	// For the fallback path, also extract tracker provenance from the
	// event map if not already set from --event-file.
	if sOpts.trackerSource == "" && eventMap != nil {
		sOpts.trackerSource = extractMapString(eventMap, "source", "system")
		if sOpts.trackerSource == "jira" {
			key := extractMapString(eventMap, "entity", "key")
			if key == "" {
				return fmt.Errorf("Jira event from dispatch payload is missing entity.key")
			}
			proj, num, ok := parseJiraKey(key)
			if !ok {
				return fmt.Errorf("Jira event from dispatch payload has unparseable entity.key %q", key)
			}
			sOpts.trackerProject = proj
			sOpts.statusNum = num
		}
	}

	// Fail closed when a dispatch payload declares a Jira source but its
	// normalized event did not validate. Falling through would route the
	// run as forge-originated and hand the numeric Jira entity ID to forge
	// issue/PR operations (#2264). The check also applies when the other
	// dispatch channel supplied a valid forge event, so a disagreement between
	// the channels cannot bypass the guard.
	if dispatchJiraClaimUnresolved(eventFile, sOpts.trackerSource, absFullsendDir) {
		return fmt.Errorf("dispatch payload declares a Jira source but its normalized event is missing required fields or is invalid; refusing to run without a valid Jira work-item identity")
	}
	workItemEnv, err := resolveWorkItemIdentity(eventMap, sOpts.trackerSource, forgePlatform, os.Getenv)
	if err != nil {
		return err
	}

	// The dispatch workflows and the Jira poller check the kill switch
	// before they start a run; checking it here too stops a run on any path
	// that reaches fullsend run (#5416). Status routing is known by now, but
	// the regular status notifier is not set up yet, so report the stop here.
	killSwitch := orgCfg != nil && orgCfg.IsKillSwitchActive()
	if !killSwitch {
		// Runtime selection reads its own config (loadRunConfig), which can
		// be the sibling .fullsend/ config when --fullsend-dir has no
		// config.yaml: honor a switch there too. One that cannot be loaded
		// stops the run here, as runtime selection would.
		rc, rcErr := loadRunConfig(orgConfigPath)
		if rcErr != nil {
			printer.StepFail("Failed to load config.yaml")
			return rcErr
		}
		killSwitch = rc.perRepo != nil && rc.perRepo.IsKillSwitchActive()
	}
	// A switch merged after a job was queued is not in its checkout, so a
	// shipped GitHub agent job also reads the default branch (#10393). A
	// read that fails stops the run too, reported apart from a switch that
	// is on.
	if !killSwitch && rFlags.checkDefaultBranchKillSwitch {
		if forgePlatform != repos.ForgeGitHub {
			return fmt.Errorf("--check-default-branch-kill-switch reads the default branch through the GitHub API; this run's forge is %q", forgePlatform)
		}
		newClient := rFlags.defaultBranchClient
		if newClient == nil {
			newClient = func(token string) forge.Client { return newConfiguredHostGitHubClient(token) }
		}
		active, readErr := readDefaultBranchKillSwitch(ctx, composeGitToken, newClient)
		if readErr != nil {
			printer.StepFail("Could not read the kill switch from the default branch")
			// A run cancelled during the read did not fail to read the
			// switch, so it posts no failure comment.
			if ctx.Err() == nil {
				// The detail lands on the issue or PR, where Actions log
				// masking does not apply, so it gets the same redaction as
				// a config load failure. Best effort: the native bundle
				// only feeds redaction here.
				failureSecrets, _ := nativeBundle.parse()
				detail := redactFeedback(readErr.Error(), failureSecrets)
				reportRunStoppedEarly(ctx, agentName, absFullsendDir, forgePlatform, sOpts, detail, "Kill switch read failure", printer)
			}
			return readErr
		}
		killSwitch = active
	}
	if killSwitch {
		printer.StepFail("Kill switch is active — all agent dispatch halted")
		killErr := errors.New("kill switch active; set kill_switch: false in config.yaml to resume")
		// Like the run's other status comments, this one takes its settings
		// from the config in --fullsend-dir.
		reportRunStoppedEarly(ctx, agentName, absFullsendDir, forgePlatform, sOpts, killErr.Error(), "Kill switch stop", printer)
		return killErr
	}

	// Resolve runner secrets the trusted config selects from Vault
	// (ADR 0155) before any consumer reads them, and after the kill switch
	// check, so a stopped run makes no Vault request. With no Vault
	// selection this makes no network request and native delivery is
	// unchanged.
	var secretCfg config.ConfigReader
	if orgCfg != nil {
		secretCfg = orgCfg
	}
	vaultValues, err := resolveVaultRunnerSecrets(ctx, secretCfg, forgePlatform)
	if err != nil {
		printer.StepFail("Failed to resolve Vault-backed runner secrets")
		return err
	}
	// A Vault-supplied bundle replaces the native one, so the native
	// contents are neither parsed nor required to be valid then.
	var runnerSecrets map[string]string
	if _, vaultBundle := vaultValues[forge.SecretGitHubRunnerSecrets]; !vaultBundle {
		runnerSecrets, err = nativeBundle.parse()
		if err != nil {
			printer.StepFail("Invalid runner secrets bundle")
			return err
		}
	}
	if len(vaultValues) > 0 {
		runnerSecrets, err = applyVaultRunnerSecrets(vaultValues, runnerSecrets)
		if err != nil {
			printer.StepFail("Invalid Vault-backed runner secret")
			return err
		}
		printer.StepDone("Resolved runner secrets from Vault: " + strings.Join(sortedStringKeys(vaultValues), ", "))
	}

	composeOpts := newRunComposeOpts(absFullsendDir, policy, forgePlatform, orgAllowlist, rFlags.treeFetcher, composeGitToken, eventMap, orgCfg)
	composeOpts.RunnerSecretNames = runnerSecretNameSet(runnerSecrets)

	// Pin-mismatch and offline-miss errors advise this command, which
	// names the harness and succeeds as written. It carries no --forge:
	// a plain lock pins every forge variant.
	composeOpts.LockUpdateCommand = lockUpdateHint(agentName, fullsendDir, "", true)

	// Resolve the agent source and compose the harness. fullsend prepare
	// composes through the same function, so the image it warms is the one
	// this run creates its sandbox from.
	composed, err := composeRunHarness(ctx, runHarnessInput{
		agentName:      agentName,
		fullsendDir:    fullsendDir,
		absFullsendDir: absFullsendDir,
		orgConfigPath:  orgConfigPath,
		orgCfg:         orgCfg,
		composeOpts:    composeOpts,
	}, printer)
	if err != nil {
		return err
	}
	h, harnessPath, fetchDeps, baseDeps, lockState := composed.h, composed.harnessPath, composed.fetchDeps, composed.baseDeps, composed.lockState
	orgCfg, composeOpts = composed.orgCfg, composed.composeOpts
	fallbackForgeClient := composed.fallbackForgeClient

	// Emit the harness-resolved role as a step output so the finalize step
	// in action.yml can pass it to reconcile-status --role instead of using
	// the raw agent name. Custom agents (e.g., "grillme") may declare a
	// role different from their name (e.g., "role: review"), and the mint
	// service rejects unrecognized role names. See #7000.
	//
	// Emitted immediately after the harness loads — h.Role is already
	// validated non-empty at this point — rather than later in this
	// function, so the output is still available if a subsequent
	// validation step aborts the run before reaching the pre-script relay.
	if h.Role != "" {
		if ghOutput := os.Getenv("GITHUB_OUTPUT"); ghOutput != "" && os.Getenv("GITHUB_ACTIONS") == "true" {
			if wErr := writeGitHubOutput(ghOutput, "role", h.Role); wErr != nil {
				printer.StepWarn("Could not relay harness role to GITHUB_OUTPUT: " + wErr.Error())
			}
		}
	}

	allDeps := append(fetchDeps, baseDeps...)
	for _, dep := range allDeps {
		if dep.CacheHit {
			printer.StepInfo(fmt.Sprintf("Base: %s (cache hit)", dep.URL))
		} else {
			printer.StepInfo(fmt.Sprintf("Base: %s (fetched)", dep.URL))
		}
		if dep.Warning != "" {
			printer.StepWarn(fmt.Sprintf("Base: %s", dep.Warning))
		}
	}

	if err := h.ResolveRelativeTo(absFullsendDir); err != nil {
		printer.StepFail("Path validation failed")
		return fmt.Errorf("resolving paths: %w", err)
	}

	// Declare result outside the URL references block so it's accessible
	// later for profile import and provider resolution.
	var result resolve.ResolveResult

	// The config-level subset check runs for URL-referencing harnesses (as
	// before) and for every harness whose runtime fetch service can start
	// (shouldStartFetchService: an explicit allow_runtime_fetch, URL-dir
	// resources, or a bare allowed_remote_resources declaration): a harness
	// whose fetch service starts would otherwise grant its agent fetch
	// prefixes the organization never allowed (#9291). The service start
	// below uses the same shouldStartFetchService, so the gate cannot drift
	// from it.
	if h.HasURLReferences() || shouldStartFetchService(h) {
		if orgCfg == nil {
			var err error
			if h.HasURLReferences() {
				orgCfg, err = requireOrgConfig(orgConfigPath, printer)
			} else {
				// A fetch-capable harness without URL references names its
				// own requirement when the config is missing; an unreadable
				// or unparsable config keeps its own error instead of being
				// reported as missing.
				orgCfg, err = requireOrgConfigFor(orgConfigPath, printer, "runtime fetch requires")
			}
			if err != nil {
				return err
			}
		}

		if err := h.ValidateAllowedRemoteResources(orgCfg.AllowedResources()); err != nil {
			printer.StepFail("Remote resource allowlist validation failed")
			return fmt.Errorf("validating allowed remote resources: %w", err)
		}
	}

	if h.HasURLReferences() {
		// Use a current lock entry for this harness; a stale entry or an
		// unreadable lock file was reported before composition.
		usedLock := false

		if entry := lockState.entry; entry != nil && !lockState.stale {
			printer.StepStart("Using pinned dependencies from lock file")
			lockResult, lockResolveErr := resolveFromLock(h, entry, composeOpts.LockUpdateCommand, absFullsendDir, orgAllowlist, policy.Offline, rFlags.maxDepth != 0, printer)
			if lockResolveErr != nil {
				printer.StepFail("Lock file resolution failed: " + lockResolveErr.Error())
				printer.StepWarn("Falling back to normal resolution")
			} else {
				result = lockResult
				usedLock = true
				printer.StepDone(fmt.Sprintf("Resolved %d dependencies from lock file", len(result.Deps)))
			}
		}

		if !usedLock {
			resolveGitToken := rFlags.gitToken
			if resolveGitToken == "" {
				var tokenErr error
				resolveGitToken, tokenErr = resolveRunGitHubToken()
				if tokenErr != nil {
					printer.StepWarn("Git token not available; private repo skill fetches may fail")
				}
			}

			var resolveErr error
			result, resolveErr = resolve.ResolveHarness(ctx, h, resolve.ResolveOpts{
				WorkspaceRoot: absFullsendDir,
				FetchPolicy:   policy,
				AuditLogPath:  filepath.Join(absFullsendDir, ".fullsend-cache", "fetch-audit.jsonl"),
				OrgAllowlist:  orgAllowlist,
				MaxDepth:      rFlags.maxDepth,
				MaxResources:  rFlags.maxResources,
				TreeFetcher:   rFlags.treeFetcher,
				GitToken:      resolveGitToken,
			})
			if resolveErr != nil {
				printer.StepFail("Remote resource resolution failed")
				return fmt.Errorf("resolving remote resources: %w", resolveErr)
			}
		}

		for _, dep := range result.Deps {
			if dep.CacheHit {
				printer.StepInfo(fmt.Sprintf("Resolved %s (cache hit)", dep.URL))
			} else {
				printer.StepInfo(fmt.Sprintf("Fetched %s -> %s", dep.URL, dep.LocalPath))
			}
			if dep.Warning != "" {
				printer.StepWarn(dep.Warning)
			}
		}
	}

	// When profiles or providers use local paths (from ResolveRelativeTo or
	// base composition), ResolveHarness must still run to parse them into
	// ResolvedProfile/ResolvedProvider — even without URL references.
	// The lock-file and URL-resolution paths strip entries they consume;
	// this pass handles whatever remains. Outputs are merged and deduped.
	if len(h.OpenShellProfiles()) > 0 || hasLocalProviders(h) {
		prev := result
		var resolveErr error
		result, resolveErr = resolve.ResolveHarness(ctx, h, resolve.ResolveOpts{
			WorkspaceRoot: absFullsendDir,
		})
		if resolveErr != nil {
			return fmt.Errorf("resolving local profiles/providers: %w", resolveErr)
		}
		result.Deps = append(prev.Deps, result.Deps...)
		result.Profiles = append(prev.Profiles, result.Profiles...)
		result.Providers = append(prev.Providers, result.Providers...)
		result.Warnings = append(prev.Warnings, result.Warnings...)

		// Strip path entries from h.Providers now that they've been resolved
		// into ResolvedProviders. Only bare names should remain for
		// sandboxProviderNames downstream.
		bare := h.Providers[:0]
		for _, p := range h.Providers {
			if !harness.IsURL(p) && !harness.IsProviderPath(p) {
				bare = append(bare, p)
			}
		}
		h.Providers = bare
	}
	for _, w := range result.Warnings {
		printer.StepWarn(w)
	}

	// 1a. Stage the skill trees (file overrides applied to per-run copies)
	// and write the persona manifest, on the lock-file and fresh paths
	// alike. It runs here so pi child routing below, the bootstrap and the
	// pre-script all see the merged trees (#6158). The sandbox name, and
	// so the run directory, is fixed this early for that reason; it must
	// also precede provider creation (#6689).
	sandboxName := generateSandboxName(agentName)
	if len(sandboxName) > maxSandboxNameLen {
		return fmt.Errorf("sandbox name %q is %d characters, exceeding the OpenShell limit of %d", sandboxName, len(sandboxName), maxSandboxNameLen)
	}
	// outputBase is already absolute (resolveOutputBase above).
	runDir := filepath.Join(outputBase, sandboxName)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return fmt.Errorf("creating run directory: %w", err)
	}
	runSkillDirs, err := stageRunSkills(h, runDir, absFullsendDir, agentName, printer)
	if err != nil {
		return err
	}

	if resolved, overridden := applySandboxImageOverride(h.Image); overridden {
		printer.StepInfo(fmt.Sprintf("Image override via FULLSEND_SANDBOX_IMAGE: %s -> %s", h.Image, resolved))
		h.Image = resolved
	}

	// Export flag values to the process environment so harness env
	// validation can resolve host-variable references for TARGET_REPO_DIR,
	// REPO_FULL_NAME, and ISSUE_NUMBER. On GitHub these are set by the
	// reusable workflow (setup-agent-env.sh); on GitLab the scaffold has
	// no equivalent, so run.go must provide them (forge-agnostic). #6865.
	//
	// NOTE: os.Setenv is not goroutine-safe. This is acceptable because
	// runAgent is only called from the single-threaded CLI path — the
	// fullsend binary never runs multiple agents concurrently within a
	// single process. If that invariant changes, these calls must move
	// behind a sync guard or be replaced with an env-passing mechanism
	// that avoids mutating the process environment.
	//
	// Save original values and restore on return so tests that don't
	// t.Setenv these vars aren't affected by leaked values (#6874).
	flagEnvOriginals := make(map[string]string)
	var flagEnvSet []string
	setFlagEnv := func(key, val string) {
		if _, ok := flagEnvOriginals[key]; !ok {
			if v, exists := os.LookupEnv(key); exists {
				flagEnvOriginals[key] = v
			}
			flagEnvSet = append(flagEnvSet, key)
		}
		os.Setenv(key, val)
	}
	defer func() {
		for _, k := range flagEnvSet {
			if orig, ok := flagEnvOriginals[k]; ok {
				os.Setenv(k, orig)
			} else {
				os.Unsetenv(k)
			}
		}
	}()
	if targetRepo != "" {
		// Export an absolute path: the pre-script, validation script and
		// post-script run in different working directories, so a relative
		// value such as "." would name a different directory in each (#9537).
		absTargetRepo, err := filepath.Abs(targetRepo)
		if err != nil {
			return fmt.Errorf("resolving target repo path: %w", err)
		}
		targetRepo = absTargetRepo
		setFlagEnv("TARGET_REPO_DIR", targetRepo)
	}
	if sOpts.statusRepo != "" {
		setFlagEnv("REPO_FULL_NAME", sOpts.statusRepo)
	}
	if issueNumber, ok := issueNumberFlagEnv(sOpts); ok {
		setFlagEnv("ISSUE_NUMBER", issueNumber)
	}
	for k, v := range workItemEnv {
		setFlagEnv(k, v)
	}
	// Jira consumers read connections.jira from the canonical entity-source
	// model (declared explicitly or translated from tracker.jira).
	runJiraConn := lookupJiraConn(orgCfg)
	jiraEnv, err := resolveJiraRunEnv(ctx, sOpts.trackerSource, runJiraConn, rFlags.offline, discoverJiraGatewayURL)
	if err != nil {
		return err
	}
	for k, v := range jiraEnv {
		setFlagEnv(k, v)
	}

	// Mint the runtime-stage token before env expansion so provider
	// credentials and host_files with expand:true capture the sandbox
	// privilege level (ADR 0073). Pre-script remints a different level
	// around the script, then restores; post-script remints separately
	// (#7231) so a full-budget run does not hand it an expired token.
	// Minting is GitHub-only. On GitLab, select the registered role
	// credential (Poller/Analyst/Coder or a custom role) and export
	// GITLAB_TOKEN / PUSH_TOKEN from that CI/CD variable. Missing role
	// credentials fail closed; there is no shared-token fallback. #6865 #7499.
	// Precedence: flag > config.yaml/config.base.yaml mint_url > env (#8192).
	mintURL, mintSource := resolveMintURL(sOpts.mintURL, orgCfg, os.Getenv)
	// A mint_url that only came from the file layer is an implicit default
	// meant to make CI convenient; it must not turn a previously-safe local
	// run into a hard failure by attempting a GitHub Actions OIDC exchange
	// that isn't available outside Actions. A flag or FULLSEND_MINT_URL is
	// an explicit signal from the operator, so those stay fail-closed below
	// (#8400). Two conditions narrow the downgrade to a genuine local run,
	// not just "OIDC env happens to be empty" (review feedback on #8400):
	//   - FULLSEND_MINT_URL must also be unset. The file wins the endpoint
	//     precedence either way, but an operator who separately set the
	//     env var still signalled real intent to mint, even though that
	//     value is shadowed, so a mint failure must stay loud.
	//   - GITHUB_ACTIONS must not be "true". Downgrading solely on missing
	//     OIDC env would also silently fall back to the ambient (often
	//     broader) GH_TOKEN inside Actions when a workflow is missing
	//     id-token: write — a misconfiguration that should fail loudly,
	//     not swap in unscoped credentials.
	mintSkipWarning := ""
	if mintSource == mintURLSourceFile &&
		os.Getenv("FULLSEND_MINT_URL") == "" &&
		os.Getenv("GITHUB_ACTIONS") != "true" &&
		!hasActionsOIDCEnv(os.Getenv) {
		mintSkipWarning = "config.yaml/config.base.yaml sets mint_url for a local run with no FULLSEND_MINT_URL, but GitHub Actions OIDC is unavailable; skipping token minting for role " + h.Role
		mintURL = ""
	}
	runtimeLevel := h.PrivilegeLevelForStage(harness.PrivilegeStageRuntime)
	var minted bool
	var mintCleanup func()
	// The Forgejo instance a Forgejo run's sandbox may reach; FORGEJO_TOKEN
	// is bound to it alone.
	var forgejoHost string
	var forgejoPort int
	switch forgePlatform {
	case repos.ForgeGitLab:
		mintCleanup = func() {}
		if roleErr := applyGitLabAgentCredentials(agentName, h.Role, os.Getenv, setFlagEnv, printer); roleErr != nil {
			return roleErr
		}
	case repos.ForgeForgejo:
		// Forgejo runs use the job's own run token (FORGEJO_TOKEN) and
		// never mint, so no mint_url or GitHub OIDC exchange applies.
		mintCleanup = func() {}
		// Keep the run token out of every sandbox-bound ${VAR} expansion
		// for this run; only the bound FORGEJO_TOKEN credential carries it.
		forgejoSandboxTokenRefused.Store(true)
		defer forgejoSandboxTokenRefused.Store(false)
		if tokenErr := requireForgejoRunToken(os.Getenv); tokenErr != nil {
			printer.StepFail("No Forgejo token for a Forgejo run")
			return tokenErr
		}
		// Register before any script or provider runs so an echoed token
		// is redacted from feedback, logs and telemetry.
		if regErr := registerForgejoRunToken(os.Getenv); regErr != nil {
			printer.StepFail("Forgejo token cannot be redacted")
			return regErr
		}
		var hostErr error
		if forgejoHost, forgejoPort, hostErr = resolveForgejoRunInstance(os.Getenv); hostErr != nil {
			printer.StepFail("No usable Forgejo instance for the sandbox to reach")
			return hostErr
		}
		printer.StepInfo(fmt.Sprintf("Forgejo run: using %s for %s; no token is minted", forgejoTokenEnv, forgejoEgressEntry(forgejoHost, forgejoPort)))
	default:
		var mintErr error
		minted, mintCleanup, mintErr = mintAgentTokenAtLevel(ctx, h.Role, mintURL, forgePlatform, runtimeLevel, printer)
		if mintErr != nil {
			return fmt.Errorf("agent token minting failed: %w", mintErr)
		}
		switch {
		case mintSkipWarning != "":
			printer.StepWarn(mintSkipWarning)
		case !minted && mintURL == "":
			printer.StepWarn("No --mint-url provided; skipping token minting for role " + h.Role)
		}
	}
	if mintCleanup != nil {
		defer mintCleanup()
	}

	// Look up the live origin with the selected runtime role credential,
	// before provider creation or harness environment expansion.
	deps := fixDeps
	if deps.newClient == nil {
		deps.newClient = func() (forge.Client, error) { return resolvePostReviewClient(forgePlatform, "", "") }
	}
	if deps.discover == nil {
		deps.discover = discoverJiraGatewayURL
	}
	fixOrigin, fixProviders, err := gateFixJiraProvider(ctx, agentName, forgePlatform, filepath.Join(absFullsendDir, "providers"), sOpts.statusNum, rFlags.offline, h, &result, runJiraConn, os.Getenv,
		deps.newClient, printer)
	if err != nil {
		return err
	}
	if fixOrigin != nil {
		printer.StepInfo("Fix Jira origin: " + fixOrigin.Status)
		if fixOrigin.Status == "available" {
			// Resolve metadata without changing event identity or status routing.
			jiraEnv, err = resolveJiraRunEnv(ctx, "jira", runJiraConn, rFlags.offline, deps.discover)
			if err != nil {
				return fmt.Errorf("Jira-enabled fix: required Jira connection initialization failed: %w", err)
			}
			for k, v := range jiraEnv {
				setFlagEnv(k, v)
			}
		}
	}

	// Resolve the per-run overrides (flag > env) and the runtime early so
	// both appear in the plan block. The full backend is used later (step
	// 5b) for sandbox setup. Overrides are resolved once, here; runtimes
	// never read FULLSEND_* themselves (#6526).
	overrides, err := resolveRunOverrides(oFlags, os.Getenv, "")
	if err != nil {
		printer.StepFail(err.Error())
		return err
	}
	// The config file is loaded once here and serves runtime selection, the
	// runtime-scoped model gate and the agents: settings application below.
	runCfg, runCfgErr := loadRunConfig(orgConfigPath)
	if runCfgErr != nil {
		if errors.Is(runCfgErr, errParsingConfigRuntime) {
			printer.StepFail("Failed to parse config.yaml")
		} else {
			printer.StepFail("Failed to load config.yaml")
		}
		return runCfgErr
	}
	if overrides.runtime == "" {
		// The runtime-scoped model aliases (FULLSEND_PI_MODEL,
		// FULLSEND_CODEX_MODEL) depend on which runtime the config
		// selects; resolve the config runtime first (including the
		// agents: entry's runtime), then re-run.
		if b, _, e := runCfg.backend(agentName); e == nil {
			overrides, err = resolveRunOverrides(oFlags, os.Getenv, b.Runtime.Name())
			if err != nil {
				printer.StepFail(err.Error())
				return err
			}
		}
	}
	runtimeBackend, runtimeConfigSource, runtimeErr := resolveRunBackendFn(overrides, runCfg, agentName)
	if runtimeErr != nil {
		switch {
		case errors.Is(runtimeErr, errParsingConfigRuntime):
			printer.StepFail("Failed to parse config.yaml")
		case errors.Is(runtimeErr, errResolvingRuntime):
			printer.StepFail("Failed to resolve runtime")
		default:
			printer.StepFail("Failed to load config.yaml")
		}
		return runtimeErr
	}
	if err := validateOpenCodeSecurity(runtimeBackend.Runtime.Name(), h.SecurityEnabled()); err != nil {
		printer.StepFail(err.Error())
		return err
	}

	// Apply the agents: entry's model/effort for this agent to the composed
	// harness: flag > env > agents: entry > harness. The same loaded config
	// object decided the runtime above, so all three settings of an entry
	// come from one place.
	entry, entryFound, entryErr := runCfg.agentSettings(agentName)
	if entryErr != nil {
		printer.StepFail(entryErr.Error())
		return entryErr
	}
	if entryFound {
		applyAgentSettings(h, &overrides, entry, agentName, runCfg.source)
	}

	// Apply the model/effort overrides to the composed harness so every
	// consumer (plan, runtime, metrics, status comment) sees one value.
	if overrides.model != "" {
		h.Model = overrides.model
	}

	// Resolve per-repo model aliases from config (#6882). The alias map
	// is passed to RunParams so each runtime can merge it into its own
	// alias table; the echo here shows the mapping for visibility.
	var configModelAliases map[string]string
	if runCfg.perRepo != nil {
		configModelAliases = runCfg.perRepo.ConfigModelAliases()
	}
	// The load path does not run Validate (only the write paths do, and
	// nothing writes this block through the CLI), so check the effective
	// map here: an unknown key must fail before the sandbox exists, not
	// become a working alias.
	if err := config.ValidateModelAliases(configModelAliases); err != nil {
		printer.StepFail(err.Error())
		return fmt.Errorf("%s: %w", runCfg.source, err)
	}
	// trace_context is checked the same way (ADR 0154): a malformed block
	// fails the run before the sandbox exists.
	if runCfg.perRepo != nil {
		if err := config.ValidateTraceContext(runCfg.perRepo.TraceContext()); err != nil {
			printer.StepFail(err.Error())
			return fmt.Errorf("%s: %w", runCfg.source, err)
		}
	}
	// The live progress log level (ADR 0163) gates what the renderer and
	// the runner's own transcript-error and validation lines print. It
	// fails closed to quiet, and leaves the log unchanged when it resolves
	// to full.
	jiraAccess := fixOrigin != nil && fixOrigin.Status == "available"
	progressVerbosity, progressRule := resolveRunProgressVerbosity(runCfg, absFullsendDir, eventFile, jiraAccess)
	if oFlags.artifactPolicyFile != "" {
		if err := writeRunArtifactPolicy(oFlags.artifactPolicyFile, absFullsendDir, eventFile, jiraAccess, printer); err != nil {
			return err
		}
	}
	if progressRule != "" {
		printer.StepInfo(progressRule)
	}
	// At quiet the run's final error leaves as a fixed message (ADR 0163):
	// main prints it as "Error: %v", and the wrapped text can quote sandbox
	// output or paths the agent chose. This defer is registered before the
	// telemetry and status defers, so it runs after them, and it swaps only
	// an error the root span has recorded in full. Setup errors from before
	// the root span starts carry no agent text and print as before.
	var runErrRecorded bool
	defer func() {
		runErr = quietRunError(runErr, runErrRecorded, progressVerbosity)
	}()
	// resolvedModel is the alias-table target when models.aliases remaps
	// h.Model, h.Model otherwise. It is what the echo and the Claude Code
	// warning look at; pi still prefixes a bare id with its provider.
	resolvedModel, modelRemapped := h.Model, false
	if id, ok := configModelAliases[h.Model]; ok {
		resolvedModel, modelRemapped = id, true
	}
	// Thread the agent's subagents config through early: both the
	// provider-creation gate below and BootstrapInput (#7031, #7981) need
	// it, and it is already known once the agents: entry is resolved.
	var agentSubagents map[string]*string
	if entryFound {
		agentSubagents = entry.Subagents
	}
	agentDefModel := agentruntime.AgentDefinitionModel(h.Agent)
	// parentNeedsOpenAIProvider decides which inference credential the
	// *parent's own call* needs (runInferenceProvider, just below) and must
	// stay parent-only: a Vertex parent with an OpenAI persona still needs
	// its own Vertex ADC validated, regardless of what its children run on.
	parentNeedsOpenAIProvider := agentruntime.NeedsOpenAIProvider(runtimeBackend.Runtime.Name(), h.Model, agentDefModel, configModelAliases)
	// parentNeedsGateway is the same parent-only decision for the inference
	// gateway route (ADR 0137): a pi parent on a gateway/ model calls no
	// Vertex, so it must not need Vertex credentials. It depends on the
	// model alone, not on an inference.gateway block: with no block the
	// harness may load the extension as a plugin (the local guide), which
	// is no Vertex call either. Its children are classified on their own,
	// as for openai (vertexGap below).
	parentNeedsGateway := agentruntime.NeedsGatewayRoute(runtimeBackend.Runtime.Name(), h.Model, agentDefModel, configModelAliases)
	provider := runInferenceProvider(runtimeBackend.Runtime.Name(), parentNeedsOpenAIProvider, parentNeedsGateway)
	// openAIChildren are the configured pi children (subagents.<persona>,
	// subagents.default, a persona's frontmatter model:) that resolve to
	// the openai provider. They need the run-scoped OpenAI provider even
	// when the parent does not (#7981), so they widen the provider gate
	// below; the parent's own credential path above stays parent-only.
	openAIChildren := agentruntime.OpenAIChildren(runtimeBackend.Runtime.Name(), h.Agent, agentSubagents, runSkillDirs, agentName, configModelAliases)
	needsOpenAIProvider := parentNeedsOpenAIProvider || len(openAIChildren) > 0
	// Prepare credentials before env validation and expansion, so harness
	// references to GOOGLE_APPLICATION_CREDENTIALS resolve to the prepared file.
	vertexSetupFailed := false
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		cleanup, failed, err := setupActionsVertexCredentials(ctx, provider, printer, setFlagEnv)
		if err != nil {
			printer.StepFail("Vertex credential setup failed")
			return err
		}
		vertexSetupFailed = failed
		defer cleanup()
	}
	// A required mount needs its credential file whatever the provider:
	// validateVertexGCPCredentials checks only optional mounts.
	if err := validateRequiredGCPHostFile(h, provider); err != nil {
		printer.StepFail("Inference credential validation failed")
		return err
	}
	if provider == runProviderVertex {
		if err := validateVertexGCPCredentials(h); err != nil {
			printer.StepFail("Inference credential validation failed")
			return err
		}
	}
	// A pi parent off Vertex can still dispatch Vertex children. When the
	// harness mounts ${GOOGLE_APPLICATION_CREDENTIALS} and the variable has
	// no usable file, a subagents entry on Vertex fails here; the Agent
	// extension refuses any other Vertex child at dispatch (#7980).
	vertexGap := ""
	if provider != runProviderVertex && provider != runProviderNone && runtimeBackend.Runtime.Name() == "pi" {
		vertexGap = vertexCredentialGap(h)
	}
	if vertexGap != "" && vertexSetupFailed {
		vertexGap += " (Vertex credential setup failed; see the warning above)"
	}
	if vertexGap != "" {
		var configured []string
		for _, c := range agentruntime.VertexChildren("pi", h.Agent, agentSubagents, runSkillDirs, agentName, configModelAliases) {
			// google-vertex also authenticates with an API key; dispatch decides for it.
			if strings.HasPrefix(c.Spec, "google-vertex/") {
				continue
			}
			if c.Configured {
				configured = append(configured, c.String())
			}
		}
		if len(configured) > 0 {
			printer.StepFail("Sub-agent model needs Vertex credentials")
			return fmt.Errorf("sub-agent model resolves to Vertex, but %s: %s; "+
				"set GOOGLE_APPLICATION_CREDENTIALS to a credential file mounted in host_files, or move the sub-agent off Vertex",
				vertexGap, strings.Join(configured, ", "))
		}
		printer.StepInfo("Vertex sub-agents need a credential file: " + vertexGap)
	}

	// Expand env vars in runner_env values. FULLSEND_DIR is injected so
	// harness configs can reference files relative to the fullsend directory
	// (e.g., ${FULLSEND_DIR}/schemas/triage-result.schema.json).
	expander := func(key string) string {
		if key == "FULLSEND_DIR" {
			return absFullsendDir
		}
		// Refuse OIDC credential vars and provider-only keys so ${VAR}
		// expansion in harness YAML cannot leak mint-usable or workflow
		// credentials (#5832, #6649).
		return harnessEnvExpand(key)
	}
	// env.runner values expand with the runner-secret bundle as well as the
	// process environment, so the Jira-filing opt-in must use the same
	// expander: FULLSEND_TRACKER: "${RETRO_TRACKER}" with RETRO_TRACKER=jira
	// supplied through the bundle still selects the strict credential path
	// (#9860 review).
	runnerExpander := withRunnerSecretExpander(runnerSecrets, expander)
	// validationSource adds the event-less Jira-forge case to the normalized
	// source: a run with no normalized event but a resolved forge platform of
	// "jira" is Jira-native, so its Jira credential stays required instead of
	// being treated as forge-originated (#9860 review). It also decides,
	// below, whether RETRO_MODE=summary_only may exempt the run.
	validationSource := validationSourceFor(sOpts.trackerSource, forgePlatform)
	// A harness that opts in to Jira filing (FULLSEND_TRACKER=jira) needs the
	// credential before it can authenticate, so a forge-originated run with
	// that overlay refuses validation instead of starting and then exiting in
	// the pre-script with no forge summary (#9860). A retro run whose
	// ORIGINATING_URL names the Jira issue it started from
	// (harnessOriginatesFromJiraIssue) carries the same credential
	// requirement on its own, with no opt-in: the summary is posted back to
	// that issue, so an absent token must fail validation naming it instead
	// of resolving empty, being dropped and exiting at the scripts' own token
	// check (#9860 review). RETRO_MODE=summary_only is the exception the
	// agents scripts document, scoped to what those scripts actually do:
	// only the retro agent's scripts read RETRO_MODE, and they skip every
	// Jira requirement in summary_only only on a run that originates from
	// the forge. A run that started from a Jira issue still authenticates in
	// that mode (the summary is posted back to the Jira issue, and
	// forge_require_token refuses summary_only with a Jira ORIGINATING_URL),
	// so a Jira validation source or a Jira-issue ORIGINATING_URL keeps the
	// summary_only exemption off, and so does a non-retro agent that merely
	// inherits RETRO_MODE (#9860 review). The retro check itself is the
	// harness role (retroRun) — the same field dispatch keys its Jira
	// credential forwarding on — so a retro-role harness under another name
	// is exempt and an agent named retro under another role is not. These
	// rules mirror the host-side retro scripts in fullsend-ai/agents,
	// verified at
	// fullsend-ai/agents@a2fd74b89d9965bd6b20471f7cc8c81015e64486
	// (scripts/lib/jira-retro-ops.lib.sh and scripts/pre-retro.src.sh,
	// 2026-12-09): the agents repo releases on its own schedule, so a change
	// there to the URL shape or to which Jira requirements summary_only
	// skips must be mirrored here — #10258 tracks a contract test against
	// the real scripts.
	//
	// A declared env.runner value expands with the runner-secret bundle
	// (runnerExpander), exactly as env.runner does. An undeclared name is
	// resolved from the process environment the scripts inherit (expander),
	// never from the bundle: a bundle entry reaches a script only through an
	// explicit env.runner mapping, so expanding the undeclared name through
	// the bundle would judge a value the scripts never receive (#9860 review).
	isRetro := retroRun(h, agentName)
	// Dispatch can set ORIGINATING_URL for any role, but only retro uses
	// it as an implicit request to post back to Jira.
	retroJiraOrigin := isRetro && harnessOriginatesFromJiraIssue(h, runnerExpander, expander)
	summaryOnlyExempt := isRetro &&
		harnessRetroSummaryOnly(h, runnerExpander, expander) &&
		!isJiraRunSource(validationSource) &&
		!retroJiraOrigin
	jiraFilingRequested := harnessRequestsJiraFiling(h, runnerExpander, expander) &&
		!summaryOnlyExempt
	// jiraCredentialRequired widens the filing opt-in with retro's Jira-issue
	// ORIGINATING_URL: both ask the host-side scripts to authenticate before
	// they post anything, so the ${VAR} reference lookup, the empty-entry
	// drop below and the pre-script credential gate all treat the Jira
	// credential as required. A Jira validation source requires it through
	// isOptionalHarnessEnvKeyForSource, not through this value (#9860
	// review).
	jiraCredentialRequired := jiraFilingRequested || retroJiraOrigin
	// The OAuth 2.0 client-credential alternative to FULLSEND_JIRA_TOKEN is
	// read by jira_auth_select under its FULLSEND_ names, and those names are
	// inheritedScriptDenyKeys, so only a mapping the harness declares reaches
	// the scripts. Judge it from the declared env.runner values, expanded like
	// env.runner so a pair mapped from the runner-secret bundle counts,
	// instead of the process environment: a runner-secret-mapped pair never
	// appears there, and a process-environment pair the harness does not map
	// never reaches a script (#9860 review).
	oauthPairConfigured := harnessJiraOAuthPairConfigured(h, runnerExpander)
	lookup := func(key string) (string, bool) {
		if key == "FULLSEND_DIR" {
			return absFullsendDir, true
		}
		// The forge summary_only exemption relaxes the JIRA_BASE_URL
		// reference too, not just the credential: the retro scripts
		// require a site URL only outside summary_only, so a repository
		// with neither the credential nor the JIRA_BASE_URL variable
		// keeps the documented overlay and still posts its forge summary
		// instead of failing validation before the pre-script (#9860
		// review). JIRA_BASE_URL is a workflow-set name, never an
		// expansion-denied key, so this bypasses no refusal.
		if summaryOnlyExempt && key == envJiraBaseURL {
			return os.Getenv(key), true
		}
		// Refuse OIDC credential vars and provider-only keys (#5832, #6649).
		// Unlike expander (which silently returns "" to produce an empty
		// expansion), lookup returns false so ValidateRunnerEnvWith treats
		// the reference as an unresolvable variable and fails validation.
		// The run source, the harness's Jira-filing opt-in and a Jira-issue
		// ORIGINATING_URL decide whether the Jira credential is required
		// (#9860 review).
		return harnessEnvLookupForSource(key, validationSource, jiraCredentialRequired, oauthPairConfigured)
	}
	// Runner secrets (ADR 0136) may be referenced only from env.runner.
	// Refuse every other reference first, so the secret-aware lookup below
	// can only ever resolve an env.runner reference.
	if err := validateRunnerSecretRefs(h, runnerSecrets); err != nil {
		printer.StepFail("Runner secret validation failed")
		return err
	}
	// Sandbox-bound sites expand sandboxDeniedKeys empty instead of failing,
	// so validation must resolve them there whether or not the host variable
	// is set (the action unsets FULLSEND_JIRA_TOKEN on non-Jira runs).
	sandboxLookup := func(key string) (string, bool) {
		if sandboxDeniedKeys[key] || sandboxRunTokenRefused(key) {
			return "", true
		}
		return lookup(key)
	}
	if err := h.ValidateRunnerEnvSites(withRunnerSecretLookup(runnerSecrets, lookup), sandboxLookup); err != nil {
		printer.StepFail("Environment validation failed")
		return fmt.Errorf("validating env: %w", err)
	}
	// Collect lint diagnostics before the ${VAR} expansion below: Lint()
	// scans env values for deprecated variable references (e.g.
	// GITHUB_ISSUE_URL) that os.Expand would rewrite before they can be
	// seen. Emission happens after ValidateFilesExist, further below.
	lintDiags := h.Lint()
	for k, v := range h.RunnerEnv {
		h.RunnerEnv[k] = expandRunnerEntry(k, v, expander)
	}
	// Collect the referenced bundle names before expansion replaces them.
	usedRunnerSecrets := referencedRunnerSecretNames(h, runnerSecrets)

	// Expand ${VAR} references in env.runner and env.sandbox (ADR 0055).
	// Only env.runner resolves runner secrets; keys of the bundle that the
	// harness does not reference reach nothing.
	if h.Env != nil {
		for k, v := range h.Env.Runner {
			h.Env.Runner[k] = expandRunnerEntry(k, v, runnerExpander)
		}
		for k, v := range h.Env.Sandbox {
			h.Env.Sandbox[k] = expandSandboxEnvValue(v, expander)
		}
	}

	// Expand ${VAR} references in validation_loop.schema so the path
	// resolves before ValidateFilesExist stat-checks it.
	if h.ValidationLoop != nil && strings.Contains(h.ValidationLoop.Schema, "${") {
		h.ValidationLoop.Schema = expandSandboxEnvValue(h.ValidationLoop.Schema, expander)
	}

	if err := h.ValidateFilesExist(); err != nil {
		// A command inlined in a path field (pre_script: "npm ci && npm
		// test") fails the stat check below before the lint diagnostics
		// are emitted further down. Print the field-type findings first so
		// the user sees the remedy (move the command into a script file)
		// rather than only "no such file" (#10184).
		for _, diag := range lintDiags {
			if diag.Code == harness.CodeFieldTypeViolation {
				emitDiagnostic(printer, diag)
			}
		}
		printer.StepFail("File validation failed")
		return fmt.Errorf("validating files: %w", err)
	}
	if err := validateRunnerSecretHostFiles(h, runnerSecrets); err != nil {
		printer.StepFail("Runner secret validation failed")
		return err
	}
	// Classify host_files sources on the host before upload, so a durable
	// credential reaches the sandbox only with allow_durable: true and the
	// run output records each one that does (#9508). Checked again after
	// the pre-script, which may write or replace a source.
	reportedHostFiles := map[string]bool{}
	if err := reportHostFileCredentials(h, printer, reportedHostFiles); err != nil {
		return err
	}
	// Ensure scripts are executable. The GitHub Contents API does not
	// preserve file permissions, so scripts written via admin install
	// may lack the execute bit.
	for _, script := range h.Scripts() {
		if script != "" {
			if chmodErr := os.Chmod(script, 0o755); chmodErr != nil {
				printer.StepWarn("Could not chmod " + script + ": " + chmodErr.Error())
			}
		}
	}
	printer.StepDone(fmt.Sprintf("Harness loaded (%.1fs)", time.Since(harnessStart).Seconds()))

	// Emit the lint diagnostics collected before ${VAR} expansion above.
	// Collected there (not here) so value-based deprecation checks still
	// see declared references; emitted here (before env.runner is merged
	// into RunnerEnv) so runner_env diagnostics reflect the declared YAML.
	// reservedSandboxEnvDiagnostics rides along: it names the env.sandbox
	// keys this run will drop instead of exporting them (#3373).
	for _, diag := range append(lintDiags, reservedSandboxEnvDiagnostics(h)...) {
		emitDiagnostic(printer, diag)
	}

	// ADR 0055: build effective runner env — start with runner_env,
	// overlay env.runner so the new field takes precedence.
	effectiveRunnerEnv := make(map[string]string)
	for k, v := range h.RunnerEnv {
		effectiveRunnerEnv[k] = v
	}
	if h.Env != nil {
		for k, v := range h.Env.Runner {
			effectiveRunnerEnv[k] = v
		}
	}
	// An optional key such as FULLSEND_JIRA_EMAIL that resolved empty is
	// omitted, so scripts see it absent rather than empty (#9079). On a
	// forge-originated run that does not opt in to Jira filing and did not
	// start from a Jira issue, FULLSEND_JIRA_TOKEN is optional too (#9860).
	dropEmptyOptionalRunnerEnv(effectiveRunnerEnv, validationSource, jiraCredentialRequired)
	// The summary_only exemption resolves an unset ${JIRA_BASE_URL}
	// reference empty; drop the entry the same way, so the pre-script sees
	// the variable absent rather than empty (#9860 review).
	if summaryOnlyExempt {
		dropEmptyJiraSiteURL(effectiveRunnerEnv)
	}
	// A harness that opts in to Jira filing — or a retro run that started from a
	// Jira issue — must actually carry a credential its host-side scripts can
	// read. Validation requires the token only when the overlay references
	// it, so an OAuth-only overlay with FULLSEND_TRACKER=jira and no
	// configured credential would otherwise start and then exit in the
	// pre-script, losing the forge summary too. Require one complete
	// credential, mapped into the script environment, here before the
	// pre-script (#9860 review).
	if jiraCredentialRequired && !jiraCredentialConfigured(effectiveRunnerEnv) {
		printer.StepFail("Jira credential required but none reaches the scripts")
		origin := "harness sets FULLSEND_TRACKER=jira"
		// Only the ORIGINATING_URL carries the requirement here — the run
		// started from a Jira issue, with no tracker opt-in — so the
		// remediation must name the URL, not a tracker the harness never
		// set (#9860 review).
		if !jiraFilingRequested {
			origin = "the run originates from a Jira issue (ORIGINATING_URL)"
		} else if _, declared := harnessRunnerEnvValue(h, "FULLSEND_TRACKER"); !declared {
			origin = "the inherited FULLSEND_TRACKER=jira"
		}
		return fmt.Errorf("%s but provides no Jira credential its scripts can read: map JIRA_TOKEN from a repository secret in env.runner (%s: \"${%s}\"), or both %s and %s",
			origin, "JIRA_TOKEN", jira.TokenEnvVar, jira.ClientIDEnvVar, jira.ClientSecretEnvVar)
	}
	// NOTE: after this point h.RunnerEnv contains the merged effective set
	// (runner_env + env.runner), not just the declared runner_env entries.
	h.RunnerEnv = effectiveRunnerEnv

	// Resolve where the agent's input text comes from (#9509). An external
	// source turns on the FULLSEND_DRY_RUN default for host-side scripts and
	// needs allow_forge_write for a forge-write provider. Decided here, on
	// the merged runner env, before any gateway change or the pre-script.
	inputSourceReport, err := applyInputSource(h, absFullsendDir, result.Providers, os.LookupEnv)
	if err != nil {
		printer.StepFail("Input source check failed")
		return err
	}
	printer.StepInfo(inputSourceReport)

	// provider/id is pi's model form; Claude Code takes an alias or an
	// Anthropic model id. The syntax is accepted for every runtime (ids are
	// not a closed set), so flag the likely mismatch instead of rejecting it.
	// Check the resolved value: an alias whose entry is a provider/id spec
	// reaches Claude Code as that spec. A gateway/ model is the exception:
	// it selects the inference gateway route, and Claude Code is given the
	// id after the prefix (planGatewayRoute refuses it without a block).
	if runtimeBackend.Runtime.Name() == "claude" && strings.Contains(resolvedModel, "/") && !isGatewayModel(resolvedModel) {
		printer.StepWarn(fmt.Sprintf("model %q has a provider/id form, which is pi's; Claude Code expects an alias (opus, sonnet, ...) or an Anthropic model id", resolvedModel))
	}
	if overrides.effort != "" {
		if !config.ValidEffort(overrides.effort) {
			err := fmt.Errorf("%s: invalid effort %q: must be one of %s", overrides.effortSource, overrides.effort, strings.Join(config.ValidEffortLevels(), ", "))
			printer.StepFail(err.Error())
			return err
		}
		h.Effort = overrides.effort
	}

	// Print plan.
	printer.KeyValue("Agent", h.Agent)
	if h.Role != "" {
		printer.KeyValue("Role", h.Role)
	}
	if h.Slug != "" {
		printer.KeyValue("Slug", h.Slug)
	}
	if h.Policy != "" {
		printer.KeyValue("Policy", h.Policy)
	}
	if h.Model != "" {
		modelDisplay := withSource(h.Model, overrides.modelSource)
		if modelRemapped {
			// Keep the alias's own source (e.g. "--model flag") and add
			// the remap, so neither decision is hidden.
			modelDisplay = fmt.Sprintf("%s → %s (from %s models.aliases)", modelDisplay, resolvedModel, runCfg.source)
		} else if id := agentruntime.BuiltinAliasModel(runtimeBackend.Runtime.Name(), h.Model, configModelAliases); id != "" {
			// The alias's built-in default (#8426), s…74902 tokens truncated…t review status before merging. If no review is queued or running, comment `/fs-review` to retry.**"

// builtInGitHubReviewSupersededGuidance identifies a review cancelled after a newer PR head appeared.
const builtInGitHubReviewSupersededGuidance = "**This review was superseded by a newer commit. Check the current pull request HEAD's review status before merging.**"

// resolveBuiltInGitHubReviewCancellationGuidance compares a verified reviewed SHA with the current PR head.
func resolveBuiltInGitHubReviewCancellationGuidance(
	ctx context.Context,
	client forge.Client,
	agentName, forgePlatform, trackerSource, project string,
	number int,
	reviewedSHA string,
) (string, error) {
	if !builtInGitHubReview(agentName, forgePlatform, trackerSource) || reviewedSHA == "" {
		return "", nil
	}
	parts := strings.SplitN(project, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", fmt.Errorf("invalid GitHub project %q", project)
	}
	currentSHA, err := client.GetPullRequestHeadSHA(ctx, parts[0], parts[1], number)
	if err != nil {
		return "", fmt.Errorf("fetching current pull request HEAD: %w", err)
	}
	if currentSHA == "" {
		return "", fmt.Errorf("current pull request HEAD is empty")
	}
	if !strings.EqualFold(reviewedSHA, currentSHA) {
		return builtInGitHubReviewSupersededGuidance, nil
	}
	return builtInGitHubReviewRetryGuidance, nil
}

// setupStatusNotifierGitHub creates a status notifier for GitHub. It mints
// a fresh token via the mint service for each API call and reads SHA/run ID
// from GitHub Actions environment variables.
func setupStatusNotifierGitHub(notifyCfg config.StatusNotificationConfig, orgCfg config.ConfigReader, owner, repo, role string, sOpts statusOpts, printer *ui.Printer) (*statuscomment.Notifier, error) {
	mintURL, _ := resolveMintURL(sOpts.mintURL, orgCfg, os.Getenv)
	if mintURL == "" {
		return nil, fmt.Errorf("no mint URL available (set --mint-url or FULLSEND_MINT_URL)")
	}

	sha := githubStatusSHA()
	runID := os.Getenv("GITHUB_RUN_ID")
	if runID == "" {
		runID = fmt.Sprintf("%d", time.Now().UnixNano())
	}

	project := owner + "/" + repo
	n := statuscomment.New(nil, notifyCfg, project, sOpts.statusNum, sOpts.runURL, sha, runID)
	n.SetWarnFunc(func(format string, args ...any) {
		printer.StepWarn(fmt.Sprintf(format, args...))
	})
	if sOpts.statusComment != 0 {
		n.SetTriggerCommentID(strconv.Itoa(sOpts.statusComment))
	}

	canonRole := resolveRole(role)
	n.SetClientFactory(func(ctx context.Context) (tracker.Client, error) {
		client, err := newStatusGitHubForgeClient(ctx, mintURL, canonRole, repo)
		if err != nil {
			return nil, err
		}
		return tracker.NewForgeClient(client), nil
	})

	return n, nil
}

// reviewedPRHeadSHA returns only an explicit or event-derived PR head.
// GITHUB_SHA may identify a merge or base commit on native PR events.
func reviewedPRHeadSHA() string {
	if prSHA := os.Getenv("PR_HEAD_SHA"); prSHA != "" {
		return prSHA
	}
	return prHeadSHAFromEventPath(os.Getenv("GITHUB_EVENT_PATH"))
}

// githubStatusSHA returns a PR head when available, or GITHUB_SHA for status display.
func githubStatusSHA() string {
	if prSHA := reviewedPRHeadSHA(); prSHA != "" {
		return prSHA
	}
	return os.Getenv("GITHUB_SHA")
}

// newStatusGitHubForgeClient mints a write-scoped token for status updates and returns a GitHub forge client.
func newStatusGitHubForgeClient(ctx context.Context, mintURL, role, repo string) (forge.Client, error) {
	if mintURL == "" {
		mintURL = os.Getenv("FULLSEND_MINT_URL")
	}
	result, err := statusMintToken(ctx, mintclient.MintRequest{
		MintURL: mintURL,
		Role:    resolveRole(role),
		Level:   mintcore.LevelWrite,
		Repos:   []string{repo},
	})
	if err != nil {
		return nil, fmt.Errorf("minting status token: %w", err)
	}
	if !mintTokenPattern.MatchString(result.Token) {
		return nil, fmt.Errorf("minted status token contains unexpected characters")
	}
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		fmt.Fprintf(os.Stderr, "::add-mask::%s\n", result.Token)
	}
	return statusNewForgeClientFn(result.Token), nil
}

// setupStatusNotifierGitLab creates a status notifier for GitLab. It uses
// GITLAB_TOKEN directly (no mint service required) and reads SHA/run ID
// from GitLab CI environment variables. Unlike the GitHub path, no token
// format validation or CI log masking is performed: GitLab uses
// pre-provisioned PATs (not minted tokens with a known prefix), and GitLab
// CI auto-masks variables that have the "masked" flag set at the runner level.
func setupStatusNotifierGitLab(notifyCfg config.StatusNotificationConfig, owner, repo string, sOpts statusOpts, printer *ui.Printer) (*statuscomment.Notifier, error) {
	client, err := newGitLabClientFromEnv("status comments")
	if err != nil {
		return nil, err
	}

	// Prefer CI_MERGE_REQUEST_SOURCE_BRANCH_SHA for merged-results pipelines
	// where CI_COMMIT_SHA points to the merged ref, not the source branch.
	sha := os.Getenv("CI_COMMIT_SHA")
	if mrSHA := os.Getenv("CI_MERGE_REQUEST_SOURCE_BRANCH_SHA"); mrSHA != "" {
		sha = mrSHA
	}

	runID := os.Getenv("CI_PIPELINE_ID")
	if runID == "" {
		runID = fmt.Sprintf("%d", time.Now().UnixNano())
	}

	project := owner + "/" + repo
	n := statuscomment.New(tracker.NewForgeClient(client), notifyCfg, project, sOpts.statusNum, sOpts.runURL, sha, runID)
	n.SetWarnFunc(func(format string, args ...any) {
		printer.StepWarn(fmt.Sprintf(format, args...))
	})

	return n, nil
}

// setupStatusNotifierJira creates a status notifier for Jira. Unlike the
// GitHub/GitLab paths, Jira has no commit SHA or CI run ID equivalents, so a
// synthetic run ID is generated from the current time when no CI run ID is
// available. The Jira client is built from the resolved connections.jira
// (jc) and the FULLSEND_JIRA_* credentials.
func setupStatusNotifierJira(notifyCfg config.StatusNotificationConfig, jc jiraConn, sOpts statusOpts, printer *ui.Printer) (*statuscomment.Notifier, error) {
	tc, err := newJiraTrackerClientFromConn(jc)
	if err != nil {
		return nil, err
	}

	// Prefer the CI run ID when available (e.g. GITHUB_RUN_ID) so the
	// status-comment marker matches the value passed to reconcile-status
	// --run-id, enabling orphan reconciliation to find the comment.
	// Fall back to a synthetic timestamp when no CI run ID is set.
	runID := os.Getenv("GITHUB_RUN_ID")
	if runID == "" {
		runID = fmt.Sprintf("%d", time.Now().UnixNano())
	}

	n := statuscomment.New(tc, notifyCfg, sOpts.trackerProject, sOpts.statusNum, sOpts.runURL, "", runID)
	n.SetWarnFunc(func(format string, args ...any) {
		printer.StepWarn(fmt.Sprintf(format, args...))
	})

	return n, nil
}

// parseJiraKey splits a Jira issue key like "PROJ-123" into the project
// key ("PROJ") and issue number (123). Returns false if the key is not
// in the expected format.
func parseJiraKey(key string) (string, int, bool) {
	i := strings.LastIndex(key, "-")
	if i < 1 || i >= len(key)-1 {
		return "", 0, false
	}
	num, err := strconv.Atoi(key[i+1:])
	if err != nil || num <= 0 {
		return "", 0, false
	}
	return key[:i], num, true
}

// extractMapString extracts a nested string value from a map[string]any.
// For example, extractMapString(m, "source", "system") returns
// m["source"].(map[string]any)["system"].(string).
func extractMapString(m map[string]any, keys ...string) string {
	var current any = m
	for i, k := range keys {
		mm, ok := current.(map[string]any)
		if !ok {
			return ""
		}
		v, exists := mm[k]
		if !exists {
			return ""
		}
		if i == len(keys)-1 {
			s, _ := v.(string)
			return s
		}
		current = v
	}
	return ""
}

// prHeadSHAFromEventPath extracts pull_request.head.sha from a native PR event
// or from the event_payload JSON string embedded in a workflow_dispatch event.
// It returns empty if the file is unreadable or the field is absent.
func prHeadSHAFromEventPath(path string) string {
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var event struct {
		PullRequest struct {
			Head struct {
				SHA string `json:"sha"`
			} `json:"head"`
		} `json:"pull_request"`
		Inputs struct {
			EventPayload string `json:"event_payload"`
		} `json:"inputs"`
	}
	if err := json.Unmarshal(data, &event); err != nil {
		return ""
	}
	if event.PullRequest.Head.SHA != "" {
		return event.PullRequest.Head.SHA
	}
	if event.Inputs.EventPayload == "" {
		return ""
	}
	var payload struct {
		PullRequest struct {
			Head struct {
				SHA string `json:"sha"`
			} `json:"head"`
		} `json:"pull_request"`
	}
	if err := json.Unmarshal([]byte(event.Inputs.EventPayload), &payload); err != nil {
		return ""
	}
	return payload.PullRequest.Head.SHA
}

// extractNormalizedEventFromDispatch recovers the complete normalized event
// embedded by ProjectExecutionRef in the legacy event_payload channel (#6748).
//
// It checks two locations in order:
//  1. <fullsendDir>/dispatch/event-payload.json — written by the
//     reusable-dispatch workflow before invoking the action.
//  2. GITHUB_EVENT_PATH → inputs.event_payload — the workflow_call path
//     where event_payload is a nested JSON string inside the
//     workflow_dispatch event file.
//
// In both cases, the function looks for a top-level "_normalized_event" key
// that was added by buildEventPayload. If found, the value is validated via
// normevent.ParseJSON and converted to a map for CEL evaluation. Returns nil
// if the normalized event is absent or invalid (best-effort; overlays fall
// back to the empty-map behavior documented in ResolveOverlays).
func extractNormalizedEventFromDispatch(fullsendDir string) map[string]any {
	for _, payload := range dispatchEventPayloads(fullsendDir) {
		if m := extractNormalizedEventFromPayload(payload); m != nil {
			return m
		}
	}
	return nil
}

// extractNormalizedEventFromFile reads a JSON file and extracts _normalized_event.
func extractNormalizedEventFromFile(path string) map[string]any {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return extractNormalizedEventFromPayload(data)
}

// extractNormalizedEventFromPayload extracts and validates the _normalized_event
// field from a legacy event-payload JSON blob.
func extractNormalizedEventFromPayload(payload []byte) map[string]any {
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil
	}
	normRaw, ok := raw["_normalized_event"]
	if !ok {
		return nil
	}
	// Re-serialize and validate through normevent.ParseJSON so we get
	// the same validation as --event-file, then convert to map.
	normBytes, err := json.Marshal(normRaw)
	if err != nil {
		return nil
	}
	ev, err := normevent.ParseJSON(normBytes)
	if err != nil {
		return nil
	}
	m, err := ev.ToMap()
	if err != nil {
		return nil
	}
	return m
}

// emitDiagnostic prints a harness lint diagnostic with severity-appropriate formatting.
// Warnings use StepWarn, errors use StepFail. This ensures future SeverityError
// diagnostics are visually distinct from warnings.
func emitDiagnostic(printer *ui.Printer, diag harness.Diagnostic) {
	switch diag.Severity {
	case harness.SeverityError:
		printer.StepFail(diag.String())
	default:
		printer.StepWarn(diag.String())
	}
}

// emitDiagnosticWithContext prints a diagnostic with additional context (e.g., agent name).
// Used by lock --all where multiple harnesses are processed and context helps identify which.
func emitDiagnosticWithContext(printer *ui.Printer, context string, diag harness.Diagnostic) {
	msg := fmt.Sprintf("%s: %s", context, diag.String())
	switch diag.Severity {
	case harness.SeverityError:
		printer.StepFail(msg)
	default:
		printer.StepWarn(msg)
	}
}

type tokenVar struct {
	Name  string
	Value string // empty = use minted token
}

// agentTokenEnvVars are the process env vars mintAgentTokenAtLevel sets to
// the minted token for every role. GITHUB_TOKEN is included so a caller
// workflow that exports it does not leave the job token in place for tools
// that read it instead of GH_TOKEN, or for pre/post scripts (#8530).
// GH_ENTERPRISE_TOKEN and GITHUB_ENTERPRISE_TOKEN are included because gh
// reads those instead of GH_TOKEN/GITHUB_TOKEN for any host other than
// github.com and *.ghe.com (GitHub Enterprise Server); without them gh on
// such a host keeps the caller's credential after the mint (#8952). They
// are set unconditionally, so no host detection is needed; gh ignores them
// for github.com.
var agentTokenEnvVars = []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}

// roleTokenVars maps canonical role names to the additional env vars they
// require beyond agentTokenEnvVars. These match the vars declared in
// forge.github.runner_env across the harness YAML files.
var roleTokenVars = map[string][]tokenVar{
	"coder":  {{Name: "PUSH_TOKEN"}, {Name: "PUSH_TOKEN_SOURCE", Value: "github-app"}},
	"review": {{Name: "REVIEW_TOKEN"}},
}

// remintAgentTokenForPostScript re-mints a GitHub App installation token
// after the sandbox is torn down so the post-script authenticates with a
// live token. Installation tokens expire after 60 minutes, matching the
// code agent's budget, so a full-budget run's original token is already
// expired by post-script time (#7231). GitLab is skipped (no App mint).
//
// A remint failure is non-fatal only when it is a pure expiry refresh —
// the configured post-script level matches currentLevel (the privilege
// level of the token already in the process environment). Whenever the
// configured post-script level differs from currentLevel at all (e.g.
// runtime: write, post_script: read — or a custom level name that cannot
// be ranked against currentLevel), leaving the leftover runtime-stage
// token active for the post-script would not match what the harness
// author configured, so a remint failure is treated as fatal instead —
// the returned error is non-nil and the post-script must not run. This
// covers custom level names as well as the built-in read/write/admin
// levels: ranking (mintcore.PermissionLevelAtLeast) is not needed because
// any mismatch, not just a provable downgrade, is treated as fatal. The
// returned cleanup restores process env after the post-script; it is a
// no-op when remint is skipped, fails non-fatally, or fails fatally.
//
// ctx is the caller's own run ctx, not yet bounded or decoupled from
// cancellation — remintAgentTokenForPostScript does that itself (rather
// than requiring the caller to pre-wrap it) so a cancelled or
// soon-to-cancel parent ctx (e.g. a CI job-level timeout close to the
// agent's budget) cannot abort the remint before it gets a chance to
// complete, mirroring the completion-notification defer's
// context.WithoutCancel pattern elsewhere in this file. Wrapping inside
// the function, instead of at the call site, also means a test can pass
// an already-cancelled ctx directly and still observe the remint run.
func remintAgentTokenForPostScript(ctx context.Context, h *harness.Harness, mintURL, forgePlatform, currentLevel string, printer *ui.Printer) (func(), error) {
	if forgeUsesDirectToken(forgePlatform) || mintURL == "" {
		return func() {}, nil
	}
	remintCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), remintForPostScriptTimeout)
	defer cancel()
	role := ""
	level := mintcore.LevelWrite
	if h != nil {
		role = h.Role
		level = h.PrivilegeLevelForStage(harness.PrivilegeStagePostScript)
	}
	_, cleanup, err := mintAgentTokenAtLevel(remintCtx, role, mintURL, forgePlatform, level, printer)
	if err != nil {
		if level != currentLevel {
			// The configured post-script level differs from the leftover
			// runtime-stage token's level — not just a provable downgrade,
			// but any mismatch, including custom level names that cannot
			// be ranked against currentLevel. Fail the run rather than
			// silently hand the post-script a token at a level the
			// harness author did not configure for it.
			return func() {}, fmt.Errorf("refreshing agent token for post-script at configured level %q (active level %q differs): %w", level, currentLevel, err)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			// Distinct from a genuine mint rejection: the client's own
			// retry schedule (see mintclient.MaxMintDuration) did not get
			// to run to completion within remintForPostScriptTimeout, so
			// this is a truncated retry, not a confirmed failure.
			printer.StepWarn(fmt.Sprintf("Refreshing agent token for post-script timed out after %s; continuing with existing token", remintForPostScriptTimeout))
		} else {
			printer.StepWarn("Failed to refresh agent token for post-script: " + err.Error() + "; continuing with existing token")
		}
		return func() {}, nil
	}
	syncRunnerEnvTokens(h)
	if cleanup == nil {
		return func() {}, nil
	}
	return cleanup, nil
}

// syncRunnerEnvTokens copies the current process-env token vars into
// h.RunnerEnv so childScriptEnv's last-wins merge does not restore the
// values expanded at the start of the run. Without this, a remint would
// update os.Environ() while postScriptEnv still appended the stale
// PUSH_TOKEN snapshotted from the first mint (#7231).
func syncRunnerEnvTokens(h *harness.Harness) {
	if h == nil || h.RunnerEnv == nil {
		return
	}
	names := append([]string(nil), agentTokenEnvVars...)
	for _, tv := range roleTokenVars[resolveRole(h.Role)] {
		names = append(names, tv.Name)
	}
	for _, name := range names {
		if _, ok := h.RunnerEnv[name]; !ok {
			continue
		}
		if v, found := os.LookupEnv(name); found {
			h.RunnerEnv[name] = v
		}
	}
}

// maybeRemintAgentTokenForStage remints at stage's privilege level when it
// differs from currentLevel (the token already in the process environment).
// The returned cleanup restores the previous token and syncs RunnerEnv.
// No-op when levels match, mintURL is empty, or the forge is GitLab or
// Forgejo (forgeUsesDirectToken).
func maybeRemintAgentTokenForStage(ctx context.Context, h *harness.Harness, mintURL, forgePlatform, stage, currentLevel string, printer *ui.Printer) (func(), error) {
	noop := func() {}
	if h == nil || mintURL == "" || forgeUsesDirectToken(forgePlatform) {
		return noop, nil
	}
	level := h.PrivilegeLevelForStage(stage)
	if level == currentLevel {
		return noop, nil
	}
	_, cleanup, err := mintAgentTokenAtLevel(ctx, h.Role, mintURL, forgePlatform, level, printer)
	if err != nil {
		return noop, err
	}
	syncRunnerEnvTokens(h)
	if cleanup == nil {
		return noop, nil
	}
	return func() {
		cleanup()
		syncRunnerEnvTokens(h)
	}, nil
}

// mintURLSource identifies where resolveMintURL's returned value came
// from. Callers with a fail-closed mint path (e.g. runAgent) use this to
// distinguish an explicit signal — a flag or FULLSEND_MINT_URL, where an
// operator deliberately asked for minting — from the implicit file layer,
// so a config.yaml/config.base.yaml-sourced mint_url does not turn a
// previously-safe local run into a hard failure when GitHub Actions OIDC
// isn't available (#8400).
type mintURLSource int

const (
	mintURLSourceNone mintURLSource = iota
	mintURLSourceFlag
	mintURLSourceFile
	mintURLSourceEnv
)

// resolveMintURL resolves the token mint URL with the precedence order
// documented in docs/contributing/config-source-inventory.md's mint_url
// row: an explicit flag value wins outright (one-run override); then
// config.yaml/config.base.yaml's mint_url ("file should win" over the
// variable kept for older workflows/binaries); then FULLSEND_MINT_URL;
// then "" so callers keep today's warn-and-skip-minting behavior. The
// compiled default (DefaultPerRepoMintURL) is deliberately not consulted
// here — ConfigMintURLFromFile stops short of it, so an installed repo
// that never configured mint_url anywhere still resolves to "".
//
// orgCfg may be nil (no config loaded) or may not implement
// PerRepoConfigReader (e.g. deprecated org-mode config); both cases
// simply skip the file layer and fall through to the environment.
func resolveMintURL(flagValue string, orgCfg config.ConfigReader, getenv func(string) string) (string, mintURLSource) {
	if flagValue != "" {
		return flagValue, mintURLSourceFlag
	}
	if prc, ok := orgCfg.(config.PerRepoConfigReader); ok {
		if u := prc.ConfigMintURLFromFile(); u != "" {
			return u, mintURLSourceFile
		}
	}
	if u := getenv("FULLSEND_MINT_URL"); u != "" {
		return u, mintURLSourceEnv
	}
	return "", mintURLSourceNone
}

// hasActionsOIDCEnv reports whether the GitHub Actions OIDC request
// environment variables are present. mintclient.MintToken's only
// credential path is exchanging a GitHub Actions OIDC JWT
// (ACTIONS_ID_TOKEN_REQUEST_URL / ACTIONS_ID_TOKEN_REQUEST_TOKEN), so
// their absence means any mint attempt is guaranteed to fail with a
// generic "is this running in GitHub Actions" error. Callers use this to
// decide whether to downgrade an implicit (file-sourced) mint attempt to
// a warn-and-skip instead of a hard failure (#8400).
func hasActionsOIDCEnv(getenv func(string) string) bool {
	return getenv("ACTIONS_ID_TOKEN_REQUEST_URL") != "" && getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN") != ""
}

// mintAgentToken mints a write-level GitHub App installation token for the
// agent's role. Callers that select a privilege level (ADR 0073) should use
// mintAgentTokenAtLevel instead. Existing tests and status-adjacent helpers
// keep the write default so omitting privilege_levels is a no-op.
func mintAgentToken(ctx context.Context, role, mintURL, forgePlatform string, printer *ui.Printer) (bool, func(), error) {
	return mintAgentTokenAtLevel(ctx, role, mintURL, forgePlatform, mintcore.LevelWrite, printer)
}

// mintAgentTokenAtLevel mints a GitHub App installation token at the given
// privilege level and sets the appropriate env vars so RunnerEnv expansion
// and host_files expansion pick them up. An empty level defaults to write
// (harness omitted-field default). Returns (minted bool, cleanup func, err).
// The caller should defer cleanup() to clear tokens from the process env.
// forgePlatform controls platform-specific env vars: PUSH_TOKEN_SOURCE is
// set to "github-app" for GitHub and "pat" for GitLab.
// The minted token replaces every agentTokenEnvVars name (GH_TOKEN,
// GITHUB_TOKEN, GH_ENTERPRISE_TOKEN and GITHUB_ENTERPRISE_TOKEN); cleanup
// restores each to its value before this call, or unsets it if it was
// unset (#8530, #8952).
// On GitHub Actions the pre-mint GH_TOKEN (or, when that is unset or empty,
// the pre-mint GITHUB_TOKEN) is copied to GH_WORKFLOW_TOKEN for provider
// credential expansion (#6649) and the runner's ghcr.io image pull (#9019);
// cleanup unsets it. Remint-safe:
// if GH_WORKFLOW_TOKEN is already set (remintAgentTokenForPostScript's
// second call, after the first mint replaced GH_TOKEN with the App token),
// the copy is skipped so the already-preserved workflow token is left alone.
func mintAgentTokenAtLevel(ctx context.Context, role, mintURL, forgePlatform, level string, printer *ui.Printer) (bool, func(), error) {
	if mintURL == "" || role == "" {
		return false, func() {}, nil
	}
	if level == "" {
		level = mintcore.LevelWrite
	}
	if err := mintcore.ValidateLevelName(level); err != nil {
		return false, nil, fmt.Errorf("invalid privilege level: %w", err)
	}

	repos, err := resolveMintRepos()
	if err != nil {
		return false, nil, fmt.Errorf("resolving mint repos for role %s: %w", role, err)
	}

	role = resolveRole(role)
	if err := mintcore.ValidateRoleName(role); err != nil {
		return false, nil, fmt.Errorf("invalid role: %w", err)
	}
	printer.StepStart("Minting agent token (role: " + role + ", level: " + level + ")")

	result, err := mintAgentTokenWithRetry(ctx, role, mintURL, repos, level, printer)
	if err != nil {
		return false, nil, err
	}

	// TODO(ADR-0045 R22): use forge platform context instead of raw env check.
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		fmt.Fprintf(os.Stderr, "::add-mask::%s\n", result.Token)
	}

	// NOTE: os.Setenv is not goroutine-safe. Minting MUST complete
	// before any goroutines that read env vars (sandbox streaming,
	// post-script execution) are launched.
	//
	// Record each agentTokenEnvVars name as it was before this call so
	// cleanup restores exactly that value, or unsets a name that was unset.
	// A nested remint records the outer mint's token and so restores it.
	originals := make(map[string]string)
	envVars := append([]string(nil), agentTokenEnvVars...)
	for _, name := range agentTokenEnvVars {
		if v, ok := os.LookupEnv(name); ok {
			originals[name] = v
		}
	}
	// Preserve the Actions workflow token before GH_TOKEN and GITHUB_TOKEN
	// are replaced so provider credentials can authenticate to GitHub
	// Packages. The pre-mint GH_TOKEN is preferred; a caller that exports
	// only GITHUB_TOKEN falls back to that (#8530). Outside Actions leave a
	// caller-set value alone and never derive one from a local PAT (#6649).
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		// A non-empty existing value means either a prior mintAgentToken
		// call in this process already preserved the real workflow token
		// (remintAgentTokenForPostScript's second call, after the first
		// mint replaced GH_TOKEN with the App installation token — at that
		// point originals["GH_TOKEN"] is the App token, not the real
		// pre-mint value, so copying it here would clobber the already-
		// preserved token) or a caller deliberately set one. Either way,
		// leave it alone; this call's cleanup must not touch it either, so
		// it stays untouched in envVars/originals. Empty-string values
		// (test fixtures resetting state with a blank sentinel, or a var
		// that is merely declared but never populated) are treated as
		// "not preserved yet" so the normal preserve path below still runs.
		// See review finding on run.go:5357 (#6649).
		existing, alreadyPreserved := os.LookupEnv(workflowTokenEnv)
		alreadyPreserved = alreadyPreserved && existing != ""
		if !alreadyPreserved {
			preMintName := "GH_TOKEN"
			preMint := originals[preMintName]
			if preMint == "" {
				preMintName = "GITHUB_TOKEN"
				preMint = originals[preMintName]
			}
			switch {
			case preMint == "":
				// A future caller could override the workflow's github_token
				// input to empty; fail loud instead of silently skipping the
				// preserve step (#6649).
				printer.StepWarn("GITHUB_ACTIONS is set but no pre-mint GH_TOKEN or GITHUB_TOKEN was found; GH_WORKFLOW_TOKEN will not be preserved (provider credentials and the ghcr.io image pull get no token)")
			case !mintTokenPattern.MatchString(preMint):
				// Gate the same as result.Token below before it reaches
				// Setenv/add-mask/RegisterRuntimeSecret: fail closed rather
				// than trust an unvalidated value (#6649).
				printer.StepWarn("pre-mint " + preMintName + " has an unexpected format; GH_WORKFLOW_TOKEN will not be preserved (provider credentials and the ghcr.io image pull get no token)")
			default:
				os.Setenv(workflowTokenEnv, preMint)
				envVars = append(envVars, workflowTokenEnv)
				security.RegisterRuntimeSecret(preMint)
				fmt.Fprintf(os.Stderr, "::add-mask::%s\n", preMint)
			}
		}
	}
	// GITHUB_TOKEN and the enterprise names are set even when the caller
	// did not export them, so no tool that reads one instead of GH_TOKEN
	// keeps the job token (#8530), whichever host gh targets (#8952).
	for _, name := range agentTokenEnvVars {
		os.Setenv(name, result.Token)
	}

	for _, tv := range roleTokenVars[role] {
		if v, ok := os.LookupEnv(tv.Name); ok {
			originals[tv.Name] = v
		}
		val := tv.Value
		// PUSH_TOKEN_SOURCE is platform-dependent: GitHub uses minted
		// app installation tokens, GitLab uses pre-provisioned PATs.
		if tv.Name == "PUSH_TOKEN_SOURCE" && forgePlatform == "gitlab" {
			val = "pat"
		}
		if val != "" {
			os.Setenv(tv.Name, val)
		} else {
			os.Setenv(tv.Name, result.Token)
		}
		envVars = append(envVars, tv.Name)
	}

	cleanup := func() {
		for _, v := range envVars {
			if orig, ok := originals[v]; ok {
				os.Setenv(v, orig)
			} else {
				os.Unsetenv(v)
			}
		}
	}

	expiresAt := strings.Map(func(r rune) rune {
		if (r >= '0' && r <= '9') || r == '-' || r == ':' || r == 'T' || r == 'Z' || r == '+' || r == '.' {
			return r
		}
		return -1
	}, result.ExpiresAt)
	printer.StepDone("Agent token minted (expires " + expiresAt + ")")
	return true, cleanup, nil
}

// mintTokenMaxAttempts is the total number of minting attempts — the initial
// attempt plus mintTokenMaxAttempts-1 retries — before mintAgentTokenWithRetry
// gives up.
const mintTokenMaxAttempts = 4

// mintTokenMaxBackoff caps the delay mintTokenBackoff can return, guarding
// against overflow or runaway waits if mintTokenMaxAttempts ever grows.
const mintTokenMaxBackoff = 8 * time.Second

// mintTokenBackoff computes the delay before the retry that follows the
// given failed attempt (1-indexed), doubling each time: 2s, 4s, 8s for the
// default mintTokenMaxAttempts of 4. It is a package variable so tests can
// shorten it and avoid real sleeps.
var mintTokenBackoff = func(attempt int) time.Duration {
	shift := attempt - 1
	if shift > 10 {
		shift = 10
	}
	backoff := 2 * time.Second * time.Duration(uint64(1)<<uint(shift))
	if backoff > mintTokenMaxBackoff {
		backoff = mintTokenMaxBackoff
	}
	return backoff
}

// mintAgentTokenWithRetry retries only the token-shape validation performed
// on top of statusMintToken's response — a malformed token on an otherwise
// successful mint call, the exact failure reported in issue #5377 ("minted
// agent token contains unexpected characters"). Issue #5377 suspects, but
// never confirms, that this is a transient response glitch; retrying it
// tests that suspicion without re-litigating it. statusMintToken
// (mintclient.MintToken) already retries transient request failures (5xx,
// network errors) internally and fails fast on permanent ones (4xx), so its
// errors are returned as-is rather than retried a second time here — doing
// so would retry permanent failures pointlessly and compound latency on
// persistent transient ones.
func mintAgentTokenWithRetry(ctx context.Context, role, mintURL string, repos []string, level string, printer *ui.Printer) (*mintclient.MintResult, error) {
	var lastErr error
	for attempt := 1; attempt <= mintTokenMaxAttempts; attempt++ {
		result, err := statusMintToken(ctx, mintclient.MintRequest{
			MintURL: mintURL,
			Role:    role,
			Level:   level,
			Repos:   repos,
		})
		if err != nil {
			return nil, fmt.Errorf("minting agent token for role %s: %w", role, err)
		}
		if mintTokenPattern.MatchString(result.Token) {
			return result, nil
		}
		lastErr = fmt.Errorf("minted agent token contains unexpected characters")

		if attempt < mintTokenMaxAttempts {
			backoff := mintTokenBackoff(attempt)
			printer.StepWarn(fmt.Sprintf("Minting agent token failed (attempt %d/%d): %v — retrying in %s", attempt, mintTokenMaxAttempts, lastErr, backoff))
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil, fmt.Errorf("minting agent token for role %s failed after %d attempts: %w", role, mintTokenMaxAttempts, lastErr)
}

// resolveMintRepos determines which repos to request token access for.
// MINT_REPOS (comma-separated) takes precedence, falling back to extracting
// the repo name from REPO_FULL_NAME (owner/repo → repo).
func resolveMintRepos() ([]string, error) {
	if v := os.Getenv("MINT_REPOS"); v != "" {
		var repos []string
		for _, r := range strings.Split(v, ",") {
			if trimmed := strings.TrimSpace(r); trimmed != "" {
				repos = append(repos, trimmed)
			}
		}
		if len(repos) > 0 {
			if err := validateRepoNames(repos); err != nil {
				return nil, err
			}
			return repos, nil
		}
	}

	fullName := os.Getenv("REPO_FULL_NAME")
	if fullName == "" {
		return nil, fmt.Errorf("MINT_REPOS or REPO_FULL_NAME must be set for token minting")
	}

	parts := strings.SplitN(fullName, "/", 2)
	if len(parts) != 2 || parts[1] == "" {
		return nil, fmt.Errorf("REPO_FULL_NAME must be in owner/repo format, got %q", fullName)
	}
	repo := parts[1]
	if !mintcore.RepoNamePattern.MatchString(repo) {
		return nil, fmt.Errorf("invalid repo name %q from REPO_FULL_NAME: must match %s", repo, mintcore.RepoNamePattern.String())
	}
	return []string{repo}, nil
}

func validateRepoNames(repos []string) error {
	for _, r := range repos {
		if !mintcore.RepoNamePattern.MatchString(r) {
			return fmt.Errorf("invalid repo name %q in MINT_REPOS: must match %s", r, mintcore.RepoNamePattern.String())
		}
	}
	return nil
}

// resolveAgentSource resolves the harness path for an agent, checking
// config-registered agents first, then falling back to the agents repo
// (fullsend-ai/agents).
// Returns the local filesystem path to the harness (cached for URL sources)
// and any fetch dependencies from URL-based agent resolution.
func resolveAgentSource(ctx context.Context, fullsendDir, agentName string, forgeClient forge.Client, orgCfg config.ConfigReader, composeOpts harness.ComposeOpts, printer *ui.Printer) (string, []harness.Dependency, error) {
	if orgCfg == nil || len(orgCfg.AgentEntries()) == 0 {
		if path, deps, ok, err := agentsRepoFallback(ctx, agentName, forgeClient, composeOpts, printer); err != nil || ok {
			return path, deps, wrapAgentsRepoFallbackErr(agentName, err)
		}
		return "", nil, fmt.Errorf("resolving agent %q: no config and agents-repo fallback unavailable", agentName)
	}

	// A caller may hand a raw layered config (dispatch --route); the
	// helper resolves the same list as the loaders that ensure the
	// defaults.
	allowlist := config.EffectiveAllowedResources(orgCfg)
	if err := config.ValidateAgentEntries(orgCfg.AgentEntries(), allowlist); err != nil {
		return "", nil, fmt.Errorf("invalid agent config: %w", err)
	}

	if config.IsAgentExplicitlyDisabled(orgCfg.AgentEntries(), agentName) {
		printer.StepFail(fmt.Sprintf("Agent %s is disabled in config", agentName))
		return "", nil, fmt.Errorf("agent %q is explicitly disabled in config", agentName)
	}

	entry := findConfigAgentEntry(orgCfg.AgentEntries(), agentName)
	if entry == nil {
		if path, deps, ok, err := agentsRepoFallback(ctx, agentName, forgeClient, composeOpts, printer); err != nil || ok {
			return path, deps, wrapAgentsRepoFallbackErr(agentName, err)
		}
		return "", nil, fmt.Errorf("resolving agent %q: not in config and agents-repo fallback unavailable", agentName)
	}
	if entry.Source == "" {
		// An override-only entry tunes a built-in agent (any setting
		// HasSettings counts) but registers no harness: the built-in still
		// comes from the agents repo, exactly as if the entry were absent.
		if path, deps, ok, err := agentsRepoFallback(ctx, agentName, forgeClient, composeOpts, printer); err != nil || ok {
			return path, deps, wrapAgentsRepoFallbackErr(agentName, err)
		}
		return "", nil, fmt.Errorf("resolving agent %q: config entry has no source (it only tunes the built-in agent) and agents-repo fallback unavailable", agentName)
	}

	if harness.IsURL(entry.Source) {
		printer.StepStart(fmt.Sprintf("Fetching agent harness: %s", agentName))
	}
	resolved, err := harness.ResolveRegisteredPath(ctx, fullsendDir, *entry, allowlist, composeOpts)
	if err != nil {
		if harness.IsURL(entry.Source) {
			printer.StepFail("Failed to fetch agent harness")
		}
		return "", nil, fmt.Errorf("resolving config agent %q: %w", agentName, err)
	}
	if harness.IsURL(entry.Source) {
		printer.StepDone(fmt.Sprintf("Agent %s resolved from config (URL)", agentName))
		return resolved.Path, []harness.Dependency{resolved.Dep}, nil
	}
	printer.StepDone(fmt.Sprintf("Agent %s resolved from config (local path)", agentName))
	return resolved.Path, nil, nil
}

// wrapAgentsRepoFallbackErr names agentName in an agentsRepoFallback error,
// and returns nil for a nil error.
func wrapAgentsRepoFallbackErr(agentName string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("resolving agent %q: %w", agentName, err)
}

func findConfigAgentEntry(agents []config.AgentEntry, name string) *config.AgentEntry {
	lower := strings.ToLower(name)
	for i := len(agents) - 1; i >= 0; i-- {
		if strings.ToLower(agents[i].DerivedName()) == lower && agents[i].IsEnabled() {
			return &agents[i]
		}
	}
	return nil
}

// resolveAgentsRef returns the display ref and fully-qualified git ref path
// for fetching agent harnesses from fullsend-ai/agents. Release builds
// (identified by commitSHA being set by GoReleaser) use their own version
// tag; all other builds use the main branch.
func resolveAgentsRef() (displayRef, gitRef string) {
	_, tag := resolveBuildVersion()
	if tag != "" {
		return tag, "tags/" + tag
	}
	return "main", "heads/main"
}

// tryAgentsRepoFallback attempts to resolve an agent from the default agents
// repository (fullsend-ai/agents) at the ref returned by resolveAgentsRef().
// This is a transitional mechanism to support the extraction of first-party
// agents into a separate repository (fullsend-ai/agents) without requiring
// config changes from existing users.
//
// Returns (path, deps, true) on success, or ("", nil, false) if the fallback
// should be skipped (offline with no cached copy, no forge client, agent not
// known, not allowlisted, etc.).
// All errors are non-fatal — returns false to signal that this fallback path was not usable.
func tryAgentsRepoFallback(ctx context.Context, agentName string, forgeClient forge.Client, composeOpts harness.ComposeOpts, printer *ui.Printer) (string, []harness.Dependency, bool) {
	normalizedName := strings.ToLower(agentName)
	if !defaultAgentsRepoKnownAgents[normalizedName] {
		return "", nil, false
	}
	path, dep, ok := fetchPinnedAgentsRepoFile(ctx, "harness/"+normalizedName+".yaml", forgeClient, composeOpts, printer, "agent "+agentName)
	if !ok {
		return "", nil, false
	}
	return path, []harness.Dependency{dep}, true
}

// tryAgentsRepoMeasurementManifest SHA-pins eval/measurements/<agent>.yaml
// from fullsend-ai/agents (same pin, allowlist, hash, and audit as harness
// fallback). Missing manifests (HTTP 404) skip; network errors warn.
func tryAgentsRepoMeasurementManifest(ctx context.Context, agentName string, forgeClient forge.Client, composeOpts harness.ComposeOpts, printer *ui.Printer) (string, bool) {
	normalizedName := strings.ToLower(agentName)
	if !defaultAgentsRepoKnownAgents[normalizedName] {
		return "", false
	}
	// A configured Forgejo source replaces fullsend-ai/agents on GitHub.
	if src, err := forgejoAgentsSourceFn(); err != nil {
		printer.StepWarn(fmt.Sprintf("Forgejo agent definitions: %v", err))
		return "", false
	} else if src != nil {
		return forgejoMeasurementManifest(ctx, src, agentName, composeOpts, printer)
	}
	path, _, ok := fetchPinnedAgentsRepoFile(ctx, "eval/measurements/"+normalizedName+".yaml", forgeClient, composeOpts, printer, "eval measurement manifest for "+agentName)
	return path, ok
}

// fetchPinnedAgentsRepoFile resolves the agents ref to a commit SHA and
// fetches relPath from fullsend-ai/agents. In offline mode it resolves
// relPath from the cache instead (see cachedPinnedAgentsRepoFile). All
// errors are non-fatal.
func fetchPinnedAgentsRepoFile(ctx context.Context, relPath string, forgeClient forge.Client, composeOpts harness.ComposeOpts, printer *ui.Printer, noun string) (string, harness.Dependency, bool) {
	var none harness.Dependency
	if strings.Contains(relPath, "..") || strings.HasPrefix(relPath, "/") {
		return "", none, false
	}
	if composeOpts.FetchPolicy.Offline {
		return cachedPinnedAgentsRepoFile(relPath, composeOpts, printer, noun)
	}
	if forgeClient == nil {
		return "", none, false
	}
	pin, ok := resolveAgentsRepoPin(ctx, forgeClient, printer)
	if !ok {
		return "", none, false
	}
	return fetchAgentsRepoFileAtPin(ctx, relPath, pin, forgeClient, composeOpts, printer, noun)
}

// agentsRepoPin is the fullsend-ai/agents commit a fallback fetch reads
// from: the commit SHA resolveAgentsRef's ref pointed at, and that ref for
// messages.
type agentsRepoPin struct {
	displayRef string
	sha        string
}

// agentsRepoPinTimeout is the total budget for the agents ref lookup in
// resolveAgentsRepoPin, covering every lookup method it tries. Without a
// deadline the GitHub client waits out an exhausted primary rate limit
// until X-RateLimit-Reset (up to about an hour), which an unauthenticated
// lookup behind shared egress can hit easily (#10214). With the deadline
// the client fails at once when the reset is further away.
// A variable so tests can shorten it.
var agentsRepoPinTimeout = 30 * time.Second

// agentsRefLookup is one way of resolving the agents ref to a commit SHA.
type agentsRefLookup struct {
	name string
	run  func(ctx context.Context) (string, error)
}

// agentsRefLookups returns the lookups resolveAgentsRepoPin tries for
// gitRef, in order. The GitHub REST API (GetRef) is subject to a request
// quota; for an unauthenticated client that quota is 60 per hour per egress
// IP address, shared with every other job there (#10196, #10214). Git's
// smart-HTTP protocol is not, so a client without a token tries it first,
// to leave the quota alone, and a client with a token uses it only as the
// fallback. A client the git protocol cannot reach has the API lookup only.
func agentsRefLookups(forgeClient forge.Client, gitRef string) []agentsRefLookup {
	// The REST lookup fails at once on a rate limit instead of waiting it
	// out, so the wait cannot spend the budget the git lookup needs.
	api := agentsRefLookup{name: "GitHub API", run: func(ctx context.Context) (string, error) {
		return forgeClient.GetRef(forge.WithoutRateLimitWait(ctx), defaultAgentsRepoOwner, defaultAgentsRepoName, gitRef)
	}}
	client, ok := forgeClient.(gitProtocolRefResolver)
	if !ok || agentsRepoGitHostURL(forgeClient) == "" {
		return []agentsRefLookup{api}
	}
	git := agentsRefLookup{name: "git protocol", run: func(ctx context.Context) (string, error) {
		return resolveAgentsRefViaGitProtocol(ctx, forgeClient, gitRef)
	}}
	if client.PrefersGitProtocolRefLookup() {
		return []agentsRefLookup{git, api}
	}
	return []agentsRefLookup{api, git}
}

// resolveAgentsRepoPin resolves the agents ref (resolveAgentsRef: the
// release tag of a release build, main otherwise) to a commit SHA. A caller
// that fetches several files resolves the pin once and passes it to
// fetchAgentsRepoFileAtPin for each. The lookups (agentsRefLookups) share
// one agentsRepoPinTimeout budget; when the first fails, the next is tried
// unless the caller's context is done or the budget is spent. Errors are
// non-fatal and reported as warnings.
func resolveAgentsRepoPin(ctx context.Context, forgeClient forge.Client, printer *ui.Printer) (agentsRepoPin, bool) {
	displayRef, gitRef := resolveAgentsRef()
	lookupCtx, cancel := context.WithTimeout(ctx, agentsRepoPinTimeout)
	defer cancel()
	lookups := agentsRefLookups(forgeClient, gitRef)
	var failures []string
	var firstFailure string
	for i, lookup := range lookups {
		if i > 0 && lookupCtx.Err() != nil {
			break
		}
		sha, err := lookup.run(lookupCtx)
		if err == nil && !commitSHAPattern.MatchString(sha) {
			err = fmt.Errorf("invalid SHA %q", sha)
		}
		if err == nil {
			if i > 0 {
				printer.StepWarn(fmt.Sprintf("%s lookup of %s/%s@%s failed (%s); resolved via %s",
					lookups[0].name, defaultAgentsRepoOwner, defaultAgentsRepoName, displayRef, firstFailure, lookup.name))
			}
			return agentsRepoPin{displayRef: displayRef, sha: sha}, true
		}
		if i == 0 {
			firstFailure = err.Error()
		}
		if len(lookups) > 1 {
			failures = append(failures, fmt.Sprintf("%s: %v", lookup.name, err))
		} else {
			failures = append(failures, err.Error())
		}
	}
	reason := strings.Join(failures, "; ")
	if ctx.Err() == nil && lookupCtx.Err() != nil {
		reason = fmt.Sprintf("lookup did not finish within %s: %s", agentsRepoPinTimeout, reason)
	}
	printer.StepWarn(fmt.Sprintf("Could not resolve %s/%s@%s: %s", defaultAgentsRepoOwner, defaultAgentsRepoName, displayRef, reason))
	return agentsRepoPin{}, false
}

// fetchAgentsRepoFileAtPin fetches relPath from fullsend-ai/agents at the
// pinned commit, subject to the allowlist in composeOpts. All errors are
// non-fatal.
func fetchAgentsRepoFileAtPin(ctx context.Context, relPath string, pin agentsRepoPin, forgeClient forge.Client, composeOpts harness.ComposeOpts, printer *ui.Printer, noun string) (string, harness.Dependency, bool) {
	var none harness.Dependency
	if strings.Contains(relPath, "..") || strings.HasPrefix(relPath, "/") {
		return "", none, false
	}
	allowlist := composeOpts.OrgAllowlist
	displayRef, resolvedSHA := pin.displayRef, pin.sha

	hostPrefix := agentsRepoHostURLPrefix(forgeClient)
	rawURL := defaultAgentsRepoURLPrefix + resolvedSHA + "/" + relPath
	if hostPrefix != "" {
		rawURL = hostPrefix + resolvedSHA + "/" + relPath
	}

	if harness.MatchingAllowedPrefixInList(rawURL, allowlist) == "" {
		printer.StepWarn(fmt.Sprintf("Agents repo fallback skipped for %s: URL not in allowed_remote_resources", noun))
		return "", none, false
	}

	shortSHA := resolvedSHA
	if len(shortSHA) > 12 {
		shortSHA = shortSHA[:12]
	}
	printer.StepStart(fmt.Sprintf("Fetching %s from %s/%s@%s", noun, defaultAgentsRepoOwner, defaultAgentsRepoName, shortSHA))

	var content []byte
	var err error
	if hostPrefix != "" {
		// A host other than github.com has no raw.githubusercontent.com,
		// so read the file through the same client that resolved the ref.
		content, err = readAgentsRepoFileAtRef(ctx, forgeClient, relPath, resolvedSHA, composeOpts.FetchPolicy)
	} else {
		content, err = fetch.FetchURL(ctx, rawURL, composeOpts.FetchPolicy)
	}
	if err != nil {
		if isFetchHTTPStatus(err, http.StatusNotFound) || forge.IsNotFound(err) {
			printer.StepInfo(fmt.Sprintf("No %s at %s/%s@%s (HTTP 404); skipping", noun, defaultAgentsRepoOwner, defaultAgentsRepoName, shortSHA))
		} else {
			printer.StepWarn(fmt.Sprintf("Failed to fetch %s from agents repo: %v", noun, err))
		}
		return "", none, false
	}

	// Content is fetched once and used directly — no self-referential hash
	// verification. Supply-chain integrity relies on the commit-pinned URL,
	// TLS transport, and the org allowlist. Config-registered agents get
	// stronger pinning because their hashes are set at enrollment time.
	contentHash := fetch.ComputeSHA256(content)

	if err := fetch.CachePut(composeOpts.WorkspaceRoot, rawURL, content); err != nil {
		printer.StepWarn(fmt.Sprintf("Failed to cache agents repo content: %v", err))
		return "", none, false
	}

	cachePath, err := fetch.CachePath(composeOpts.WorkspaceRoot, contentHash)
	if err != nil {
		printer.StepWarn(fmt.Sprintf("Failed to resolve cache path for %s: %v", noun, err))
		return "", none, false
	}
	localPath := filepath.Join(cachePath, "content")

	if composeOpts.AuditLogPath != "" {
		if err := fetch.AppendFetchAudit(composeOpts.AuditLogPath, fetch.FetchAuditEntry{
			TraceID:   composeOpts.TraceID,
			FetchTime: time.Now().UTC(),
			URL:       rawURL,
			SHA256:    contentHash,
			FetchType: "static",
			AllowedBy: harness.MatchingAllowedPrefixInList(rawURL, allowlist),
			CacheHit:  false,
		}); err != nil {
			printer.StepWarn(fmt.Sprintf("Failed to write fetch audit log: %v", err))
		}
	}

	dep := harness.Dependency{
		Field:     "base",
		URL:       rawURL,
		LocalPath: localPath,
		SHA256:    contentHash,
		FetchedAt: time.Now().UTC(),
		Type:      "file",
	}

	printer.StepDone(fmt.Sprintf("%s resolved from %s/%s@%s", noun, defaultAgentsRepoOwner, defaultAgentsRepoName, displayRef))
	return localPath, dep, true
}

// agentsRepoHostURLPrefix returns the raw-content URL prefix of
// fullsend-ai/agents on the GitHub host forgeClient addresses, in the
// https://<host>/<owner>/<repo>/raw/ form that host serves raw files from.
// The host is the GITHUB_SERVER_URL instance (githubServerBaseURLFn), the
// same value the default allowed_remote_resources entries are built from,
// so the prefix, the fetch-policy host and the allowlist agree. It returns
// "" — the agents repo is then fetched from defaultAgentsRepoURLPrefix —
// when no non-github.com instance is configured, when forgeClient is not a
// GitHub API client, or when the client's API is not that instance's API
// (<server>/api/v3 or api.<host>).
func agentsRepoHostURLPrefix(forgeClient forge.Client) string {
	client, ok := forgeClient.(*gh.LiveClient)
	if !ok || client == nil {
		return ""
	}
	server := githubServerBaseURLFn()
	if githubAPIURLForServer(server, client.BaseURL()) == "" {
		return ""
	}
	return server + "/" + defaultAgentsRepoOwner + "/" + defaultAgentsRepoName + "/raw/"
}

// withAgentsRepoHostAllowed returns policy extended to permit fetching from
// the GitHub host forgeClient addresses, when that host is not github.com. The
// host serves raw content from itself, so without this the default policy
// (github.com and raw.githubusercontent.com only) refuses a base harness or
// companion file whose URL is on it. A host with an explicit port also has
// that port allowed. The returned policy does not share slices with policy,
// and policy is returned unchanged for github.com or a non-GitHub client.
func withAgentsRepoHostAllowed(policy fetch.FetchPolicy, forgeClient forge.Client) fetch.FetchPolicy {
	hostPrefix := agentsRepoHostURLPrefix(forgeClient)
	if hostPrefix == "" {
		return policy
	}
	u, err := url.Parse(hostPrefix)
	if err != nil || u.Hostname() == "" {
		return policy
	}
	policy.AllowedDomains = append(slices.Clone(policy.AllowedDomains), u.Hostname())
	if port := u.Port(); port != "" {
		ports := policy.AllowedPorts
		if len(ports) == 0 {
			ports = []string{"443"}
		}
		policy.AllowedPorts = append(slices.Clone(ports), port)
	}
	return policy
}

// rawFileContentReader is implemented by forge clients that can read a
// file in full through the contents API's raw media type
// (gh.LiveClient.GetRawFileContentAtRef). It is kept local to this package,
// for the agents-repo host path and the default-branch kill switch read,
// rather than added to forge.Client.
type rawFileContentReader interface {
	GetRawFileContentAtRef(ctx context.Context, owner, repo, path, ref string) ([]byte, error)
}

// readAgentsRepoFileAtRef reads relPath of fullsend-ai/agents at sha through
// forgeClient. It bypasses fetch.FetchURL, so it applies the same size bound.
// A client that can read raw media (the GitHub client this path is used
// with) reads the file that way, so files over the contents API's 1 MiB
// JSON limit are returned and non-file paths fail; any other client falls
// back to GetFileContentAtRef.
func readAgentsRepoFileAtRef(ctx context.Context, forgeClient forge.Client, relPath, sha string, policy fetch.FetchPolicy) ([]byte, error) {
	read := forgeClient.GetFileContentAtRef
	if raw, ok := forgeClient.(rawFileContentReader); ok {
		read = raw.GetRawFileContentAtRef
	}
	content, err := read(ctx, defaultAgentsRepoOwner, defaultAgentsRepoName, relPath, sha)
	if err != nil {
		return nil, err
	}
	if int64(len(content)) > policy.MaxSizeBytes {
		return nil, fmt.Errorf("response exceeds the %d-byte fetch size limit", policy.MaxSizeBytes)
	}
	return content, nil
}

// useAgentsRepoHostFetch makes opts read the companion files and directory
// resources of a harness whose SourceURL is on the configured non-github.com
// host through that host (see agentsRepoHostFileFetcher and
// agentsRepoHostTreeFetcher). It leaves opts unchanged otherwise.
func useAgentsRepoHostFetch(opts *harness.ComposeOpts, forgeClient forge.Client) {
	if useConfiguredForgejoAgentsRepoFetch(opts) {
		return
	}
	hostPrefix := agentsRepoHostURLPrefix(forgeClient)
	if hostPrefix != "" && strings.HasPrefix(opts.SourceURL, hostPrefix) {
		opts.FetchFile = agentsRepoHostFileFetcher(forgeClient, hostPrefix, opts.FetchPolicy)
		opts.ParseRawURL = agentsRepoHostURLParser(hostPrefix, opts.GitHubURL)
		opts.TreeFetcher = agentsRepoHostTreeFetcher(forgeClient, hostPrefix, opts.FetchPolicy, opts.TreeFetcher)
	}
}

// parseAgentsRepoHostURL splits a URL under hostPrefix
// (<prefix><sha>/<path>) into its commit SHA and repo-relative path. It
// accepts only a full commit SHA and a clean path with no traversal, query, or
// fragment, so what it returns is safe to hand to the forge API.
func parseAgentsRepoHostURL(rawURL, hostPrefix string) (sha, relPath string, err error) {
	rest, ok := strings.CutPrefix(rawURL, hostPrefix)
	if !ok {
		return "", "", fmt.Errorf("not an agents repo URL on this host: %q", rawURL)
	}
	sha, relPath, found := strings.Cut(rest, "/")
	if !found || !commitSHAPattern.MatchString(sha) || relPath == "" ||
		strings.ContainsAny(relPath, "?#") || strings.HasPrefix(relPath, "/") {
		return "", "", fmt.Errorf("unsupported agents repo URL %q", rawURL)
	}
	for _, seg := range strings.Split(relPath, "/") {
		if seg == ".." || seg == "." || seg == "" {
			return "", "", fmt.Errorf("unsupported agents repo URL %q", rawURL)
		}
	}
	return sha, relPath, nil
}

// agentsRepoHostFileFetcher returns the harness.ComposeOpts.FetchFile hook for
// a harness fetched from fullsend-ai/agents on a GitHub host other than
// github.com. URLs under hostPrefix (<prefix><sha>/<path>, as recorded for the
// harness itself) are read through forgeClient at the commit they name, so
// companion files stay pinned to the harness's commit and are fetched from the
// configured host with its token. The caller's allowlist check has already
// run. Any other URL goes through fetch.FetchURL under policy.
func agentsRepoHostFileFetcher(forgeClient forge.Client, hostPrefix string, policy fetch.FetchPolicy) func(context.Context, string) ([]byte, error) {
	return func(ctx context.Context, rawURL string) ([]byte, error) {
		if !strings.HasPrefix(rawURL, hostPrefix) {
			return fetch.FetchURL(ctx, rawURL, policy)
		}
		sha, relPath, err := parseAgentsRepoHostURL(rawURL, hostPrefix)
		if err != nil {
			return nil, err
		}
		return readAgentsRepoFileAtRef(ctx, forgeClient, relPath, sha, policy)
	}
}

// agentsRepoHostForgeInfo describes a path of the agents repo on the
// configured host. Its Forge is the host itself, so CloneURL names that host;
// the clone URL is how agentsRepoHostTreeFetcher recognises the requests that
// are for it.
func agentsRepoHostForgeInfo(hostPrefix, ref, relPath string) (*forge.ForgeURLInfo, error) {
	u, err := url.Parse(hostPrefix)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid agents repo host prefix %q", hostPrefix)
	}
	return &forge.ForgeURLInfo{
		Forge:    u.Host,
		Owner:    defaultAgentsRepoOwner,
		Repo:     defaultAgentsRepoName,
		Path:     relPath,
		Ref:      ref,
		PathType: "tree",
	}, nil
}

// agentsRepoHostURLParser returns the harness.ComposeOpts.ParseRawURL hook for
// a harness fetched from fullsend-ai/agents on a GitHub host other than
// github.com: URLs under hostPrefix describe a path of the agents repo at the
// commit they name, and any other URL is parsed by
// forge.ParseRawContentURLOnHost with githubURL, the run's configured GitHub
// host, so other repositories on that host still parse.
func agentsRepoHostURLParser(hostPrefix, githubURL string) func(string) (*forge.ForgeURLInfo, error) {
	return func(rawURL string) (*forge.ForgeURLInfo, error) {
		if !strings.HasPrefix(rawURL, hostPrefix) {
			return forge.ParseRawContentURLOnHost(rawURL, githubURL)
		}
		sha, relPath, err := parseAgentsRepoHostURL(rawURL, hostPrefix)
		if err != nil {
			return nil, err
		}
		return agentsRepoHostForgeInfo(hostPrefix, sha, relPath)
	}
}

// maxAgentsRepoHostTreeBytes bounds the total size of a directory read from
// the configured host, matching the limit git sparse checkout applies.
const maxAgentsRepoHostTreeBytes = 50 << 20

// agentsRepoHostTreeFetcher returns the harness.ComposeOpts.TreeFetcher hook
// for a harness fetched from fullsend-ai/agents on a GitHub host other than
// github.com. A directory of the agents repo (a skill, plugin, or script
// directory) is listed and read through forgeClient at the commit it is
// pinned to, so it is fetched from the configured host with its token rather
// than by git sparse checkout from github.com. Entries are bounded in count,
// per-file size (policy.MaxSizeBytes), and total size. Any other repository
// goes to next, or to git sparse checkout when next is nil.
func agentsRepoHostTreeFetcher(forgeClient forge.Client, hostPrefix string, policy fetch.FetchPolicy, next gitfetch.TreeFetchFunc) gitfetch.TreeFetchFunc {
	if next == nil {
		next = gitfetch.FetchTree
	}
	hostInfo, infoErr := agentsRepoHostForgeInfo(hostPrefix, "", "")
	return func(ctx context.Context, cloneURL, dirPath, ref, token string) (map[string][]byte, error) {
		if infoErr != nil || cloneURL != hostInfo.CloneURL() {
			return next(ctx, cloneURL, dirPath, ref, token)
		}
		if !commitSHAPattern.MatchString(ref) || dirPath == "" {
			return nil, fmt.Errorf("unsupported agents repo directory %q at %q", dirPath, ref)
		}
		for _, seg := range strings.Split(dirPath, "/") {
			if seg == ".." || seg == "." || seg == "" {
				return nil, fmt.Errorf("unsupported agents repo directory %q", dirPath)
			}
		}
		entries, err := forgeClient.ListDirectoryContents(ctx, defaultAgentsRepoOwner, defaultAgentsRepoName, dirPath, ref, true)
		if err != nil {
			return nil, err
		}
		if len(entries) > gitfetch.MaxFiles {
			return nil, fmt.Errorf("directory %q exceeds the %d-file limit", dirPath, gitfetch.MaxFiles)
		}
		files := make(map[string][]byte, len(entries))
		total := 0
		for _, e := range entries {
			if e.Type != "file" {
				continue
			}
			for _, seg := range strings.Split(e.Path, "/") {
				if seg == ".." || seg == "." || seg == "" {
					return nil, fmt.Errorf("unsupported path %q in agents repo directory %q", e.Path, dirPath)
				}
			}
			content, err := readAgentsRepoFileAtRef(ctx, forgeClient, dirPath+"/"+e.Path, ref, policy)
			if err != nil {
				return nil, fmt.Errorf("reading %q/%q: %w", dirPath, e.Path, err)
			}
			total += len(content)
			if total > maxAgentsRepoHostTreeBytes {
				return nil, fmt.Errorf("directory %q exceeds the %d MiB total size limit", dirPath, maxAgentsRepoHostTreeBytes>>20)
			}
			files[e.Path] = content
		}
		return files, nil
	}
}

// cachedPinnedAgentsRepoFile is the offline counterpart of
// fetchPinnedAgentsRepoFile. The online path pins relPath to the commit SHA
// of the agents ref, which needs a network call, so offline the URL cannot be
// reconstructed. Instead the cache metadata is scanned for the most recently
// fetched entry recorded under a SHA-pinned agents-repo URL for relPath. The
// returned dependency carries that original URL, so companion files resolve
// through the URL index exactly as they did online. The newest cached
// revision need not match the ref this build pins online; the resolved short
// SHA is printed so the revision is visible. All errors are non-fatal.
func cachedPinnedAgentsRepoFile(relPath string, composeOpts harness.ComposeOpts, printer *ui.Printer, noun string) (string, harness.Dependency, bool) {
	var none harness.Dependency
	allowlist := composeOpts.OrgAllowlist

	notAllowed := false
	match := func(rawURL string) bool {
		rest, ok := strings.CutPrefix(rawURL, defaultAgentsRepoURLPrefix)
		if !ok {
			return false
		}
		sha, tail, ok := strings.Cut(rest, "/")
		if !ok || tail != relPath || !commitSHAPattern.MatchString(sha) {
			return false
		}
		// Offline resolution honors the same allowlist the online path
		// checks before fetching.
		if harness.MatchingAllowedPrefixInList(rawURL, allowlist) == "" {
			notAllowed = true
			return false
		}
		return true
	}

	// CacheFindNewest re-verifies the content hash before returning a hit.
	_, entry, err := fetch.CacheFindNewest(composeOpts.WorkspaceRoot, match)
	if err != nil {
		printer.StepWarn(fmt.Sprintf("Failed to search cache for %s: %v", noun, err))
		return "", none, false
	}
	if entry == nil {
		if notAllowed {
			printer.StepWarn(fmt.Sprintf("Agents repo fallback skipped for %s: cached URL not in allowed_remote_resources", noun))
		} else {
			printer.StepInfo(fmt.Sprintf("No cached %s from %s/%s; offline mode cannot fetch it", noun, defaultAgentsRepoOwner, defaultAgentsRepoName))
		}
		return "", none, false
	}

	cachePath, err := fetch.CachePath(composeOpts.WorkspaceRoot, entry.SHA256)
	if err != nil {
		printer.StepWarn(fmt.Sprintf("Failed to resolve cache path for %s: %v", noun, err))
		return "", none, false
	}
	localPath := filepath.Join(cachePath, "content")

	if composeOpts.AuditLogPath != "" {
		if err := fetch.AppendFetchAudit(composeOpts.AuditLogPath, fetch.FetchAuditEntry{
			TraceID:   composeOpts.TraceID,
			FetchTime: entry.FetchTime,
			URL:       entry.URL,
			SHA256:    entry.SHA256,
			FetchType: "static",
			AllowedBy: harness.MatchingAllowedPrefixInList(entry.URL, allowlist),
			CacheHit:  true,
		}); err != nil {
			printer.StepWarn(fmt.Sprintf("Failed to write fetch audit log: %v", err))
		}
	}

	sha, _, _ := strings.Cut(strings.TrimPrefix(entry.URL, defaultAgentsRepoURLPrefix), "/")
	printer.StepDone(fmt.Sprintf("%s resolved from cache (%s/%s@%s, offline)", noun, defaultAgentsRepoOwner, defaultAgentsRepoName, sha[:12]))

	return localPath, harness.Dependency{
		Field:     "base",
		URL:       entry.URL,
		LocalPath: localPath,
		SHA256:    entry.SHA256,
		FetchedAt: entry.FetchTime,
		CacheHit:  true,
		Type:      "file",
	}, true
}

func isFetchHTTPStatus(err error, code int) bool {
	var httpErr fetch.HTTPStatusError
	return errors.As(err, &httpErr) && httpErr.Status == code
}

// containedLocalPath resolves a relative source path against baseDir and
// verifies the result stays within baseDir. Returns an error for absolute
// paths or paths that escape via traversal.
func containedLocalPath(baseDir, source string) (string, error) {
	if filepath.IsAbs(source) {
		return "", fmt.Errorf("local path must be relative, not absolute")
	}
	resolved := filepath.Clean(filepath.Join(baseDir, source))
	if rel, err := filepath.Rel(baseDir, resolved); err != nil || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("local path %q escapes fullsend directory", source)
	}
	// Resolve symlinks and re-check containment to prevent symlink escape.
	real, err := filepath.EvalSymlinks(resolved)
	if err != nil {
		return "", err
	}
	realBase, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(realBase, real); err != nil || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("local path %q escapes fullsend directory via symlink", source)
	}
	return real, nil
}

// dedupResolvedProviders removes duplicate providers by Name, keeping the last
// occurrence (child overrides base, since base entries come first from
// composition).
func dedupResolvedProviders(providers []resolve.ResolvedProvider) []resolve.ResolvedProvider {
	if len(providers) <= 1 {
		return providers
	}
	seen := make(map[string]int, len(providers))
	for i, rp := range providers {
		seen[rp.Def.Name] = i
	}
	deduped := make([]resolve.ResolvedProvider, 0, len(seen))
	for i, rp := range providers {
		if seen[rp.Def.Name] == i {
			deduped = append(deduped, rp)
		}
	}
	return deduped
}

func dedupResolvedProfiles(profiles []resolve.ResolvedProfile) []resolve.ResolvedProfile {
	if len(profiles) <= 1 {
		return profiles
	}
	seen := make(map[string]int, len(profiles))
	for i, rp := range profiles {
		seen[rp.ID] = i
	}
	deduped := make([]resolve.ResolvedProfile, 0, len(seen))
	for i, rp := range profiles {
		if seen[rp.ID] == i {
			deduped = append(deduped, rp)
		}
	}
	return deduped
}

// mergeProviderDefs merges local and URL-resolved provider definitions.
// Local defs have highest precedence. URL-resolved defs must already be
// deduplicated by the caller using dedupResolvedProviders (child over base).
// allDefs is deterministically ordered: local defs first, then URL-resolved
// names in sorted order. selectedResolved contains the included resolved defs.
// shadowed returns the names of URL-resolved providers that were overridden
// by a local provider of the same name.
func mergeProviderDefs(localDefs []harness.ProviderDef, resolvedProviders []resolve.ResolvedProvider) (allDefs []harness.ProviderDef, selectedResolved []resolve.ResolvedProvider, shadowed []string) {
	localNames := make(map[string]struct{}, len(localDefs))
	for _, ld := range localDefs {
		localNames[ld.Name] = struct{}{}
	}

	sortedResolved := append([]resolve.ResolvedProvider(nil), resolvedProviders...)
	sort.Slice(sortedResolved, func(i, j int) bool {
		return sortedResolved[i].Def.Name < sortedResolved[j].Def.Name
	})

	selectedResolved = make([]resolve.ResolvedProvider, 0, len(sortedResolved))
	for _, rp := range sortedResolved {
		if _, isShadowed := localNames[rp.Def.Name]; isShadowed {
			shadowed = append(shadowed, rp.Def.Name)
		} else {
			selectedResolved = append(selectedResolved, rp)
		}
	}

	allDefs = make([]harness.ProviderDef, 0, len(localDefs)+len(selectedResolved))
	allDefs = append(allDefs, localDefs...)
	for _, rp := range selectedResolved {
		allDefs = append(allDefs, rp.Def)
	}
	return allDefs, selectedResolved, shadowed
}

// wrapEnsureProviderError preserves the existing provider context and error
// chain while adding migration guidance only for reserved provider/profile
// copies that actually participate in the failed provider operation.
func wrapEnsureProviderError(pd harness.ProviderDef, providerOverrides, profileOverrides map[string]string, err error) error {
	wrapped := fmt.Errorf("ensuring provider %q: %w", pd.Name, err)
	hint := providerMigrationHint(pd, providerOverrides, profileOverrides)
	if hint == "" {
		return wrapped
	}
	return fmt.Errorf("%w\n\n%s\n", wrapped, hint)
}

func providerMigrationHint(pd harness.ProviderDef, providerOverrides, profileOverrides map[string]string) string {
	providerPath, hasProviderOverride := providerOverrides[pd.Name]
	profilePath, hasProfileOverride := profileOverrides[pd.Type]
	if !hasProviderOverride && !hasProfileOverride {
		return ""
	}

	var definitions []string
	if hasProviderOverride {
		label := pd.Name
		if providerPath != "" {
			label = providerPath
		}
		definitions = append(definitions, fmt.Sprintf("provider %s", quotePathForLog(label)))
	}
	if hasProfileOverride {
		label := pd.Type
		if profilePath != "" {
			label = profilePath
		}
		definitions = append(definitions, fmt.Sprintf("profile %s", quotePathForLog(label)))
	}
	return fmt.Sprintf(`Note: %s may be outdated; use fullsend's corresponding built-in definitions instead (see "Upgrading agents generated before built-in providers" in docs/guides/user/bring-your-own-agent.md).`,
		strings.Join(definitions, " and "))
}

// quotePathForLog prevents repository file names from injecting log lines
// (%q escapes newlines and control characters) or a legacy "##[" workflow
// command, which the runner matches anywhere in a line.
func quotePathForLog(path string) string {
	return agentruntime.QuoteForLog(path)
}

// builtinProviderNames are the provider names fullsend ships an embedded
// definition and profile for (internal/scaffold/fullsend-repo/providers,
// internal/scaffold/fullsend-repo/profiles). A bare name in a harness's
// providers: list that matches one of these resolves to the embedded
// provider definition (appendEmbeddedProviderDefs); the profile id the
// definition declares, "fullsend-"+name, is reserved for the embedded copy
// of the profile (#7268 — see isReservedProfileID, rejectReservedProfileID,
// warnReservedProviderNameOverrides, ensureEmbeddedProfile).
var builtinProviderNames = []string{
	"vertex-ai", "github", "github-ro", "github-artifacts",
	"gitleaks", "package-registries", "atlassian-cloud", "openai", "jira",
}

// isBuiltinProviderName reports whether name is one fullsend ships an
// embedded provider definition for.
func isBuiltinProviderName(name string) bool {
	return slices.Contains(builtinProviderNames, name)
}

// isReservedProfileID reports whether id is the profile id fullsend's
// embedded copy of a builtin provider's profile declares.
func isReservedProfileID(id string) bool {
	for _, n := range builtinProviderNames {
		if "fullsend-"+n == id {
			return true
		}
	}
	return false
}

// warnReservedProviderNameOverrides warns about every provider definition
// the run uses under a name fullsend ships an embedded definition for:
// a file in the workspace's providers/ directory, a path-form harness entry
// (what agent new wrote on v0.44.0), or a URL-resolved one. The name is
// reserved so a stale copy can never silently shadow a fix shipped in the
// binary (#7268, #7973). For one release the copy is still used and this
// only warns; a later release makes it an error.
func warnReservedProviderNameOverrides(localDefs []harness.ProviderDef, resolved []resolve.ResolvedProvider, printer *ui.Printer) {
	warn := func(name, source string) {
		if isBuiltinProviderName(name) {
			printer.StepWarn(fmt.Sprintf("provider %q: the name is reserved for the definition built into fullsend, and a future release rejects %s. It is still used for now. Declare the bare name %q and delete the copy, or rename it to a name fullsend does not ship", name, source, name))
		}
	}
	for _, d := range localDefs {
		warn(d.Name, "the copy in the workspace providers/ directory")
	}
	for _, rp := range resolved {
		if rp.FromURL {
			warn(rp.Def.Name, "the URL-resolved copy")
		} else {
			warn(rp.Def.Name, "the copy at "+quotePathForLog(rp.LocalPath))
		}
	}
}

// providerOverridePaths records reserved local and selected resolved copies
// for failure hints.
func providerOverridePaths(localDefs []harness.ProviderDef, selectedResolved []resolve.ResolvedProvider) map[string]string {
	paths := make(map[string]string, len(localDefs)+len(selectedResolved))
	for _, def := range localDefs {
		if isBuiltinProviderName(def.Name) {
			paths[def.Name] = ""
		}
	}
	for _, rp := range selectedResolved {
		if !isBuiltinProviderName(rp.Def.Name) {
			continue
		}
		localPath := ""
		if !rp.FromURL {
			localPath = rp.LocalPath
		}
		paths[rp.Def.Name] = localPath
	}
	return paths
}

// rejectReservedProfileID fails when the run resolved a provider profile
// whose id the runner reserves for its embedded copy. Directory profiles
// are not checked because they are no longer imported (#7095).
func rejectReservedProfileID(id string, resolved []resolve.ResolvedProfile) error {
	for _, rp := range resolved {
		if rp.ID == id {
			return fmt.Errorf("provider profile %q is reserved for the copy built into fullsend; remove it from the harness/openshell profiles", id)
		}
	}
	return nil
}

// warnReservedProfileCopies warns for each reserved profile id that the
// harness lists its own copy of (openshell.profiles, by path or URL), whether
// or not a provider in this run uses it. Resolved profiles must already be
// deduplicated by the caller using dedupResolvedProfiles. For one release the
// listed copy stays live: the caller does not import the embedded profile over
// it. fullsend-openai is skipped here because it is already an error
// (rejectReservedProfileID) (#7268). fullsend-jira is an error only when the
// run mints the Jira token, which the caller checks first (#9220).
func warnReservedProfileCopies(resolved []resolve.ResolvedProfile, printer *ui.Printer) {
	for _, rp := range resolved {
		if rp.ID == openAIProviderType || !isReservedProfileID(rp.ID) {
			continue
		}
		printer.StepWarn(fmt.Sprintf("provider profile %q will be rejected in a future release: the id is reserved for the copy built into fullsend. Your copy is still used for now. Remove it from openshell.profiles and declare the bare provider name %q instead", rp.ID, strings.TrimPrefix(rp.ID, "fullsend-")))
	}
}

// profileOverridePaths collects reserved profiles for provider failure hints
// and marks copies that should remain live for this run. Empty values are
// retained for URL copies so map membership still prevents the embedded
// profile from replacing a listed copy.
func profileOverridePaths(resolved []resolve.ResolvedProfile) map[string]string {
	overrides := make(map[string]string)
	for _, rp := range resolved {
		if rp.ID == openAIProviderType || !isReservedProfileID(rp.ID) {
			continue
		}
		localPath := ""
		if !rp.FromURL {
			localPath = rp.LocalPath
		}
		overrides[rp.ID] = localPath
	}
	return overrides
}

// appendEmbeddedProviderDefs adds the scaffold's embedded definition for
// every bare provider name the harness declares that neither the local
// providers/ directory nor a URL-resolved entry defines.
// openAIConfigIDs returns the committed inference.openai identifiers, or
// a zero value when the run has no per-repo config.
func openAIConfigIDs(rc runConfig) config.OpenAIWIFConfig {
	if rc.perRepo == nil {
		return config.OpenAIWIFConfig{}
	}
	return rc.perRepo.ConfigInferenceOpenAI()
}

func appendEmbeddedProviderDefs(localDefs []harness.ProviderDef, resolved []resolve.ResolvedProvider, declared []string, printer *ui.Printer) []harness.ProviderDef {
	have := make(map[string]bool, len(localDefs)+len(resolved))
	for _, d := range localDefs {
		have[d.Name] = true
	}
	for _, rp := range resolved {
		have[rp.Def.Name] = true
	}
	for _, name := range declared {
		if have[name] || harness.IsURL(name) || harness.IsProviderPath(name) {
			continue
		}
		data, err := scaffold.FullsendRepoFile("providers/" + name + ".yaml")
		if err != nil {
			continue // not a scaffold-shipped provider; the caller warns
		}
		def, err := harness.ParseProviderDef(data)
		if err != nil || def.Name != name {
			continue
		}
		// Filling in an embedded definition is safe even when it carries a
		// ${VAR} credential reference (github, github-ro: GH_TOKEN). The
		// reference is fixed in this binary, not supplied by the repository
		// or a URL, so it is created with fromURL=false like any local
		// definition; it expands from the operator's own environment; and in
		// CI it is byte-identical to the copy workspace preparation used to
		// layer in. OpenAI's credential is resolved in process instead
		// (ensureOpenAIProvider) (#7268).
		printer.StepInfo(fmt.Sprintf("Provider %q: using the definition shipped with fullsend (no providers/%s.yaml in the workspace)", name, name))
		localDefs = append(localDefs, def)
		have[name] = true
	}
	return localDefs
}

// hasLocalProviders reports whether the harness has any provider entries that
// are local file paths (not URLs and not bare provider names).
func hasLocalProviders(h *harness.Harness) bool {
	for _, p := range h.Providers {
		if !harness.IsURL(p) && harness.IsProviderPath(p) {
			return true
		}
	}
	return false
}

// sandboxProviderNames returns the provider names that should be attached to
// the sandbox: harness-declared (local) names plus URL-resolved names.
// Directory providers not declared in the harness are excluded — they may
// exist on the gateway for other harnesses but must not widen this sandbox's
// credential scope.
func sandboxProviderNames(harnessProviders []string, resolved []resolve.ResolvedProvider) []string {
	seen := make(map[string]bool, len(harnessProviders)+len(resolved))
	names := make([]string, 0, len(harnessProviders)+len(resolved))
	for _, n := range harnessProviders {
		if !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	for _, rp := range resolved {
		if !seen[rp.Def.Name] {
			seen[rp.Def.Name] = true
			names = append(names, rp.Def.Name)
		}
	}
	return names
}

// forceRemoveAll restores owner-write permission on all directories under
// path, then removes the entire tree. This handles directories left read-only
// by the readonly_repo sandbox enforcement — os.RemoveAll alone fails with
// EACCES when parent directories lack write permission (the unlinkat syscall
// requires write permission on the containing directory).
//
// Assumption: the readonly_repo enforcement only strips write permission
// (chmod a-w), preserving read and execute bits. WalkDir performs a
// single-pass traversal and cannot retry children after fixing a parent, so
// if a directory also lacked read+execute permissions its children would be
// silently skipped. This is currently unreachable, but callers should be
// aware of the limitation if the permission model changes.
func forceRemoveAll(path string) error {
	// Best-effort permission restore; if WalkDir itself fails on a
	// directory it cannot read, we fix the parent and continue.
	// Chmod errors are logged for operator visibility — if chmod fails
	// for an unexpected reason (e.g. TOCTOU race), the subsequent
	// os.RemoveAll error alone may not indicate the root cause.
	filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error { //nolint:errcheck // best-effort walk; errors are logged individually and the final os.RemoveAll is the authoritative result
		if err != nil {
			// Can't stat p — likely the parent directory lacks +rx.
			// Restore the parent so the next iteration can proceed.
			// Lstat guard: verify the parent is a real directory before
			// chmod to avoid following symlinks (defense-in-depth;
			// SafeDownload already strips dangerous symlinks).
			parent := filepath.Dir(p)
			if fi, lstatErr := os.Lstat(parent); lstatErr == nil && fi.IsDir() {
				if chmodErr := os.Chmod(parent, 0o755); chmodErr != nil {
					fmt.Fprintf(os.Stderr, "WARNING: forceRemoveAll: chmod parent %s: %v\n", parent, chmodErr)
				}
			}
			return nil
		}
		if d.IsDir() {
			if chmodErr := os.Chmod(p, 0o755); chmodErr != nil {
				fmt.Fprintf(os.Stderr, "WARNING: forceRemoveAll: chmod %s: %v\n", p, chmodErr)
			}
		}
		return nil
	})
	return os.RemoveAll(path)
}

// checkProviderProfileIntegrity validates that every provider references a
// known profile type. Profile types are collected from harness-resolved
// profiles (URL and local-path). Directory-only profiles are not considered;
// they must be listed on the harness to count (#7095). Returns an error
// describing the first mismatch, or nil if all references are valid.
func checkProviderProfileIntegrity(providers []resolve.ResolvedProvider, profiles []resolve.ResolvedProfile) error {
	if len(providers) == 0 {
		return nil
	}
	profileIDs := make(map[string]bool, len(profiles))
	for _, rp := range profiles {
		profileIDs[rp.ID] = true
	}
	var mismatches []string
	for _, rp := range providers {
		// Profile types the runner imports from its embedded scaffold
		// itself (ensureEmbeddedProfile) are known even when nothing on disk
		// declares them.
		// The OpenAI path normalizes the spelling; the others must match.
		if strings.EqualFold(rp.Def.Type, openAIProviderType) || isReservedProfileID(rp.Def.Type) {
			continue
		}
		if !profileIDs[rp.Def.Type] {
			mismatches = append(mismatches, fmt.Sprintf("%q (type %q)", rp.Def.Name, rp.Def.Type))
		}
	}
	if len(mismatches) > 0 {
		return fmt.Errorf(
			"providers reference unknown profile types: %s",
			strings.Join(mismatches, ", "))
	}
	return nil
}

// withSource appends the override source to a plan value when the value came
// from a per-run override rather than the config/harness.
func withSource(value, source string) string {
	if source == "" {
		return value
	}
	return fmt.Sprintf("%s (from %s)", value, source)
}

// runInfoFor builds the status-comment/annotation footer input from the
// aggregated metrics and the effective effort.
func runInfoFor(m aggregateMetrics, effort string) statuscomment.RunInfo {
	return statuscomment.RunInfo{
		Runtime:        m.Runtime,
		RequestedModel: m.RequestedModel,
		ReportedModel:  m.Model,
		Effort:         effort,
		CostUSD:        m.TotalCostUSD,
	}
}

// emitRunInfoNotice writes the run-info footer as a GitHub Actions
// `::notice::` annotation when running in CI; a no-op elsewhere or when
// nothing is known.
func emitRunInfoNotice(w io.Writer, inCI bool, info statuscomment.RunInfo) {
	if !inCI {
		return
	}
	if footer := statuscomment.BuildRunInfoFooter(&info); footer != "" {
		fmt.Fprintf(w, "::notice::%s\n", footer)
	}
}
