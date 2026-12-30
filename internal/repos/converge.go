package repos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/fullsend-ai/fullsend/internal/appsetup"
	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/mintcore"
	"github.com/fullsend-ai/fullsend/internal/preset"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
)

// ConvergeConfig holds all inputs for a convergence operation that
// processes every repo through a single pipeline: probe → diff → apply.
// It replaces the former two-phase architecture where BatchInstall
// handled new repos and Upgrade + Sync handled already-installed repos.
type ConvergeConfig struct {
	Manifest   *Manifest
	DryRun     bool
	RepoFilter []string
	// ExcludeRepos lists owner/repo names (case-insensitive) that Converge
	// skips entirely, such as repos whose GitLab trigger-account containment
	// failed: they take no scaffold, config, variable, or schedule write.
	ExcludeRepos   []string
	MaxConcurrency int

	// UpstreamRef is the git ref (SHA) used to pin scaffold workflow refs.
	UpstreamRef string
	// UpstreamTag is the version tag corresponding to UpstreamRef.
	UpstreamTag string

	// Direct controls scaffold delivery: true pushes directly to the
	// default branch; false creates a PR.
	Direct bool

	// Force allows downgrades when upgrading refs.
	Force bool

	// RequireManifestProtection refuses, before convergence writes, a
	// GitHub repository whose default branch no active ruleset protects
	// with a required code owner review, at least one approving review and
	// dismissal of stale approvals, or whose manifest declares no
	// code_owners (ADR 0101). repos install also runs the same check as a
	// preflight before its first write, making this per-repository check
	// defense in depth; the recovery of an interrupted GitLab
	// trigger-account bootstrap still runs before both (#8437). The
	// privileged apply workflow sets it.
	RequireManifestProtection bool

	// ReactivateSchedules opts in to reactivating a required GitLab
	// pipeline schedule (fullsend slash poll / fullsend event poll) that
	// exists but is disabled. Defaults to false: operators running
	// off-system polling (see "Off-system polling" in
	// configuring-gitlab.md) intentionally disable these schedules, so a
	// disabled-but-present schedule is reported as drift but left alone
	// unless this is set.
	ReactivateSchedules bool

	// InferenceProject is the --vertex-project input: the GCP project ID
	// written as FULLSEND_GCP_PROJECT_ID. A repository whose effective
	// configuration declares inference.project uses that value when this
	// is empty, and rejects a different value (see vertexCredentialInputs).
	// The region is never an input: FULLSEND_GCP_REGION comes from the
	// effective configuration (ResolvedConfig.InferenceRegion, #8220).
	InferenceProject string
	// InferenceProjectNumber is the numeric GCP project number of
	// InferenceProject, auto-derived when no WIF provider is supplied.
	InferenceProjectNumber string

	// WIFProvider is the --vertex-wif-provider input. When set (or when
	// a repository's effective configuration declares
	// inference.wif_provider) it is used verbatim instead of constructing
	// a per-repo provider ID via BuildRepoProviderID. This supports
	// org-scoped WIF providers (e.g., assertion.repository_owner ==
	// 'acme').
	WIFProvider string

	// ResolveProjectNumber, when set, derives the numeric project number
	// of a repository's effective GCP project when no WIF provider is
	// supplied. It is called at most once per project, and only when a
	// Vertex-using repository needs a derived WIF provider, so OpenAI-only
	// runs never perform GCP lookups.
	ResolveProjectNumber func(ctx context.Context, projectID string) (string, error)

	// OpenAIAPIKey is the static OpenAI API key written as
	// FULLSEND_OPENAI_API_KEY to repositories whose inference.auth is
	// openai-api-key. Command-line input only: never persisted to the
	// manifest and never logged or reported.
	OpenAIAPIKey string

	// JiraToken and JiraEmail are written as FULLSEND_JIRA_TOKEN and
	// FULLSEND_JIRA_EMAIL to repositories whose effective Jira discovery is
	// enabled: a Jira entity source with discovery enabled, including the
	// one normalized from tracker.jira.poll.enabled: true (#9076). The token is required
	// when the repository has no FULLSEND_JIRA_TOKEN yet; an omitted value
	// preserves the existing secret. Command-line input only: never
	// persisted to the manifest and never logged or reported.
	JiraToken string
	JiraEmail string
	// JiraClientID and JiraClientSecret are written as
	// FULLSEND_JIRA_CLIENT_ID and FULLSEND_JIRA_CLIENT_SECRET instead of
	// the token, for an Atlassian service account's OAuth 2.0 credential
	// (#9176). Supplying them removes an existing token and email, and
	// supplying a token removes existing client credentials. Command-line
	// input only: never persisted to the manifest
	// and never logged or reported.
	JiraClientID     string
	JiraClientSecret string

	// TraceKeyPlans holds the trace signing key writes planned by
	// EnsureTraceSigningKeys, keyed "owner/repo" (ADR 0154). A repository
	// with a plan gets FULLSEND_TRACE_SIGNING_KEY and
	// FULLSEND_TRACE_SIGNING_KEY_ID before its scaffold or config commit
	// (convergeTraceSigningKey). Never logged or reported.
	TraceKeyPlans map[string]*TraceKeyPlan

	// ReviewAppClientID is the OAuth client ID of the review agent's
	// GitHub App, pre-resolved by the caller for ReviewAppClientIDAppSet.
	// It seeds the per-repo resolution cache so repos on that app set
	// reuse it without a second lookup.
	ReviewAppClientID string

	// ReviewAppClientIDAppSet is the app set that ReviewAppClientID was
	// resolved for. Repos whose effective app set differs (via a per-repo
	// or platform app_set override) get their review client ID resolved
	// independently so FULLSEND_REVIEW_CLIENT_ID tracks the same app set
	// persisted as FULLSEND_APP_SET. Empty means ReviewAppClientID was
	// resolved for the built-in default app set.
	ReviewAppClientIDAppSet string

	// ReadVendoredWorkflow, when non-nil, returns the content of a reusable
	// workflow (for example .github/workflows/reusable-prioritize.yml) that
	// a vendored install copies from the resolved vendor source, or an error
	// matching forge.ErrNotFound when the source lacks it. It lets the
	// openai-wif readiness check validate the workflows actually installed
	// rather than those at a remote ref. When nil, vendored installs are
	// checked against the remote ref like any other.
	ReadVendoredWorkflow func(path string) ([]byte, error)
}

// ComponentAction describes an action taken (or planned) on a single
// installation component during convergence.
type ComponentAction struct {
	Component string // e.g., "workflow", "thin-caller:<path>", "var:MINT_URL", "schedule:<name>", "ref"
	Action    string // "none", "add", "update", "upgrade", "delete", "orphan", "error", ActionAdoptionRequired, ActionSafetyRejected
	Detail    string // human-readable detail

	// Current and New are the component's value before and after the
	// action for visible repository variables. Current is nil on add.
	// Neither field is set for sensitive variables or cloud identities.
	Current *string
	New     *string
}

// ActionAdoptionRequired marks a ComponentAction reporting that an existing
// managed .fullsend/config.yaml predates ADR-0122 adoption (missing the
// ownership marker) and was therefore left untouched. It is deliberately
// distinct from "none" so convergeRepo's hasAction check below still
// counts a pending adoption as outstanding work instead of classifying the
// repo AlreadyCurrent.
const ActionAdoptionRequired = "adoption-required"

// ConvergeResult holds the outcome of converging a single repo.
type ConvergeResult struct {
	Owner   string
	Repo    string
	Actions []ComponentAction

	// ManifestProtection is the ADR 0101 ruleset check, when it ran: for a
	// GitHub repository that declares code_owners or when
	// RequireManifestProtection is set.
	ManifestProtection *ManifestProtection

	// Installed is true when the repo was not previously installed and
	// received a full install.
	Installed bool

	// NeedsGitLabPostInstall is true when GitLab pipeline schedules did
	// not already exist on the repo before this run. GitLab post-install
	// schedule setup is destructive — it deletes and recreates pipeline
	// schedules — so it must run only when those artifacts are genuinely
	// missing. Re-running install while the initialization MR is still
	// open (#7417) keeps Installed true (workflow file still absent) but
	// must not re-trigger this destructive setup once the schedules
	// already exist from a prior run. This is deliberately narrower than
	// "any fullsend-managed component exists" — the GCP inference secrets
	// every Install() writes are unrelated to GitLab post-install and
	// must not mask it having failed or never run. Shared-token bot-PAT
	// setup is gone: role credentials are the only GitLab runtime path.
	NeedsGitLabPostInstall bool

	// NeedsGitLabPipelineSchedules is true when at least one pipeline
	// schedule component (see PipelineScheduleSpecs) was not already
	// present before this run. Callers must gate pipeline-schedule setup
	// on this field, so a retry where the schedules already exist does
	// not delete and recreate them.
	NeedsGitLabPipelineSchedules bool

	// NeedsGitLabWebhook is true when the GitLab webhook fast-path (the
	// project webhook and its pipeline trigger token, ADR 0125) is
	// missing or misconfigured. It is a convergence signal, not an enable
	// gate: callers run the idempotent EnsureGitLabWebhookFastPath when it
	// is set, which provisions or repairs only the gap (and still defers
	// while its readiness gates are unmet). It is also true when the
	// probe could not complete, so the post-install step surfaces the
	// error instead of silently skipping the fast-path.
	NeedsGitLabWebhook bool

	// Converged is true when the repo had drifted components that were
	// repaired (variables, refs, or missing scaffold files).
	Converged bool

	// AlreadyCurrent is true when all components matched and no action
	// was needed.
	AlreadyCurrent bool

	Error error

	// WIFProvider is the WIF provider resource name used during install.
	WIFProvider string
}

// ConvergeBatchResult holds the aggregate outcome of a batch convergence.
type ConvergeBatchResult struct {
	Results []ConvergeResult
}

// Installed returns results where repos were newly installed.
func (r *ConvergeBatchResult) Installed() []ConvergeResult {
	var out []ConvergeResult
	for _, cr := range r.Results {
		if cr.Installed {
			out = append(out, cr)
		}
	}
	return out
}

// Converged returns results where repos had drifted components repaired.
func (r *ConvergeBatchResult) Converged() []ConvergeResult {
	var out []ConvergeResult
	for _, cr := range r.Results {
		if cr.Converged {
			out = append(out, cr)
		}
	}
	return out
}

// AlreadyCurrent returns results where no action was needed.
func (r *ConvergeBatchResult) AlreadyCurrent() []ConvergeResult {
	var out []ConvergeResult
	for _, cr := range r.Results {
		if cr.AlreadyCurrent {
			out = append(out, cr)
		}
	}
	return out
}

// Failed returns results that errored.
func (r *ConvergeBatchResult) Failed() []ConvergeResult {
	var out []ConvergeResult
	for _, cr := range r.Results {
		if cr.Error != nil {
			out = append(out, cr)
		}
	}
	return out
}

func validateConcurrency(n int) error {
	if n < 1 || n > 32 {
		return fmt.Errorf("concurrency must be between 1 and 32, got %d", n)
	}
	return nil
}

// convergeDiscovery holds the probed state of a single repo before
// convergence actions are determined. Package-level so it can be
// shared across convergeRepo and convergeScaffoldFiles.
type convergeDiscovery struct {
	repo          ResolvedRepo
	resolved      ResolvedConfig
	components    []ComponentStatus
	preset        []byte
	managedConfig []byte
	// overlay is the installed .fullsend/config.yaml read once to select
	// the pinned fullsend_ref's configuration schema (#9292); nil when the
	// repository follows the running release, in which case the overlay
	// gates read it themselves.
	overlay *overlaySnapshot
	// appSet is the effective FULLSEND_APP_SET value to persist (GitHub
	// only). When app_set is explicitly configured it is the resolved
	// value; otherwise it preserves an existing repo variable, falling
	// back to the built-in default. Empty for GitLab.
	appSet string
	// reviewClientID is the FULLSEND_REVIEW_CLIENT_ID value to persist,
	// resolved for the same effective app set as appSet (GitHub only).
	// Empty when unavailable (best-effort) or for GitLab.
	reviewClientID string
	// configErr is a manifest configuration error for this repository
	// (e.g. no inference.auth selection). It is detected before any forge
	// call and reported verbatim, without discovery wrapping.
	configErr error
	err       error

	// staleVendored holds the Fullsend-owned assets an earlier vendored
	// install left in a GitHub repository whose vendor setting is false.
	// Read before any forge write so a malformed vendor manifest or a
	// failed read changes nothing.
	staleVendored *scaffold.StaleVendoredAssets

	// credsSupplied reports that the run supplied inputs for at least one
	// selected method, so those secrets are (re)written: openAISupplied
	// for FULLSEND_OPENAI_API_KEY, vertexSupplied for the GCP pair. A mix
	// may supply one group and reuse the other. Set by the serial
	// validation phase.
	credsSupplied  bool
	openAISupplied bool
	vertexSupplied bool
	// unsafeOpenAIKey reports that the existing GitLab
	// FULLSEND_OPENAI_API_KEY variable, which this run would reuse, is not
	// both masked and protected. Only set when no replacement key is supplied.
	unsafeOpenAIKey bool

	// vertexProject and vertexWIFProvider are this repository's effective
	// Vertex credential inputs (see vertexCredentialInputs): the
	// command-line values, else those its effective configuration declares.
	vertexProject     string
	vertexWIFProvider string
	// gcpRegionExists reports that FULLSEND_GCP_REGION existed before this
	// run, or that convergeVariables writes it (a declared region is
	// probed even when the variable is missing). Without a declared
	// region the probe does not report the variable, so discovery
	// records its presence separately.
	gcpRegionExists bool

	// jira is the repository's Jira polling state: the resolved Jira
	// discovery scope, whether polling is enabled, and whether the
	// Jira credential secrets exist (#9076).
	jira jiraPollState
}

// withVertexInputs returns cfg with this repository's effective Vertex
// credential inputs in InferenceProject and WIFProvider, so the
// per-repository convergence paths read them from the usual fields. A
// project number pre-resolved for the command-line project does not carry
// over to a different declared project.
func (d convergeDiscovery) withVertexInputs(cfg ConvergeConfig) ConvergeConfig {
	if d.vertexProject != cfg.InferenceProject {
		cfg.InferenceProjectNumber = ""
	}
	cfg.InferenceProject = d.vertexProject
	cfg.WIFProvider = d.vertexWIFProvider
	return cfg
}

// hasComponent returns true if the named component is present in the probe results.
func hasComponent(components []ComponentStatus, name string) bool {
	for _, c := range components {
		if c.Name == name {
			return c.Present
		}
	}
	return false
}

// openAIKeyDefect names why an existing FULLSEND_OPENAI_API_KEY cannot be
// reused as the agent job's credential, or returns "" when it can. Jobs
// receive only a masked, protected environment variable that is not
// limited to specific environments: anything else exposes the key to
// unprotected branches or job logs, is delivered as a file path, or never
// reaches the job. Probe/status and convergence share this check.
func openAIKeyDefect(p forge.SecretProtection) string {
	if !p.Exists {
		return ""
	}
	switch {
	case p.FileType:
		return "file-type variable"
	case p.EnvironmentScoped:
		return "environment-scoped variable"
	case !p.Masked && !p.Protected:
		return "unmasked and unprotected variable"
	case !p.Masked:
		return "unmasked variable"
	case !p.Protected:
		return "unprotected variable"
	}
	return ""
}

// missingInferenceCredentials returns the required inference secrets for
// auth that are absent and that this run supplies no inputs for, with the
// inputs that would supply each missing group. Every selected method is
// checked on its own, so in a mix supplying one method's inputs does not
// excuse another method's missing secret. Both results are empty when the
// repository's credentials are usable.
func missingInferenceCredentials(components []ComponentStatus, cfg ConvergeConfig, auth string) (missing, inputs []string) {
	groups := []struct {
		method   string
		supplied bool
	}{
		{InferenceAuthOpenAIAPIKey, openAIInputsSupplied(cfg, auth)},
		{InferenceAuthVertexWIF, vertexInputsSupplied(cfg, auth)},
	}
	for _, g := range groups {
		if !inferenceAuthHas(auth, g.method) || g.supplied {
			continue
		}
		var absent []string
		for _, name := range requiredInferenceSecretsForAuth(g.method) {
			if !hasComponent(components, "secret:"+name) {
				absent = append(absent, name)
			}
		}
		if len(absent) > 0 {
			missing = append(missing, absent...)
			inputs = append(inputs, inferenceInputFlags(g.method))
		}
	}
	return missing, inputs
}

// gitlabMaskableRe matches the values GitLab accepts for a masked CI/CD
// variable: a single line of at least 8 characters from the Base64 alphabet
// (including the URL-safe - and _) plus @ : . ~.
var gitlabMaskableRe = regexp.MustCompile(`^[A-Za-z0-9_+=/@:.~-]{8,}$`)

// openAIInputsSupplied reports whether this run supplies
// FULLSEND_OPENAI_API_KEY for auth: the selection includes openai-api-key
// and --openai-api-key was given.
func openAIInputsSupplied(cfg ConvergeConfig, auth string) bool {
	return inferenceAuthHas(auth, InferenceAuthOpenAIAPIKey) && cfg.OpenAIAPIKey != ""
}

// vertexInputsSupplied reports whether this run supplies the GCP pair for
// auth: the selection includes a Vertex-using method and a GCP project is
// supplied (--vertex-project or the inference.project the effective
// configuration declares; cfg carries the repository's effective inputs,
// see withVertexInputs). For openai-wif, the GCP project supplies the
// optional GCP pair used by Vertex sub-agents. A gateway-only repository
// (empty auth) consumes no credential inputs.
func vertexInputsSupplied(cfg ConvergeConfig, auth string) bool {
	return usesVertexCredentials(auth) && cfg.InferenceProject != ""
}

// inferenceInputFlags names the inputs that supply the credentials for
// auth.
func inferenceInputFlags(auth string) string {
	if auth == InferenceAuthOpenAIAPIKey {
		return "--openai-api-key"
	}
	return "--vertex-project, or declare config.inference.project in repos.yaml (plus --vertex-wif-provider or config.inference.wif_provider when the project number cannot be derived)"
}

// inferenceSecretValues returns the secret values to write for auth from
// the run's inputs: only the groups whose inputs were supplied, so a mix
// that supplies one method's inputs leaves the other method's existing
// secrets untouched. Values are secrets and must never be logged.
func inferenceSecretValues(cfg ConvergeConfig, auth, wifProvider string) map[string]string {
	values := make(map[string]string)
	if openAIInputsSupplied(cfg, auth) {
		values[forge.SecretOpenAIAPIKey] = cfg.OpenAIAPIKey
	}
	if vertexInputsSupplied(cfg, auth) {
		values[forge.SecretGCPProjectID] = cfg.InferenceProject
		values[forge.SecretGCPWIFProvider] = wifProvider
	}
	return values
}

// suppliedInferenceSecrets returns, in inferenceSecretsForAuth order, the
// inference secrets this run writes for the repository: those of the
// groups whose inputs the validation phase found supplied.
func (d convergeDiscovery) suppliedInferenceSecrets() []string {
	var names []string
	for _, name := range inferenceSecretsForAuth(d.resolved.InferenceAuth) {
		if name == forge.SecretOpenAIAPIKey && d.openAISupplied ||
			name != forge.SecretOpenAIAPIKey && d.vertexSupplied {
			names = append(names, name)
		}
	}
	return names
}

// scaffoldFilesOnDefaultBranch reports whether every file is already on the
// default branch with the delivered content (or, for deletions, absent).
// Scaffold delivery succeeds when it merely opens an unmerged PR/MR, so
// success of the commit step alone does not mean the files are live.
func scaffoldFilesOnDefaultBranch(ctx context.Context, client forge.Client, owner, repo string, files []forge.TreeFile) (bool, error) {
	for _, f := range files {
		existing, err := client.GetFileContent(ctx, owner, repo, f.Path)
		if err != nil && !forge.IsNotFound(err) {
			return false, fmt.Errorf("reading %s: %w", f.Path, err)
		}
		missing := err != nil
		if f.Delete {
			if !missing {
				return false, nil
			}
			continue
		}
		if missing || !bytes.Equal(existing, f.Content) {
			return false, nil
		}
	}
	return true, nil
}

// githubLegacyOpenAIConsumers inspects every installed GitHub inference
// credential consumer: the shim workflow and each per-repo thin caller (for
// example prioritize.yml). It reports whether the shim is missing or does not
// reference FULLSEND_OPENAI_API_KEY, and lists the installed thin callers that
// do not. A thin caller that is not installed is not a consumer.
func githubLegacyOpenAIConsumers(ctx context.Context, resolved ResolvedConfig, client forge.Client) (bool, []string, error) {
	content, _, err := readWorkflowContent(ctx, client, resolved.Owner, resolved.Repo, resolved.ForgeConfig)
	if err != nil {
		return false, nil, fmt.Errorf("reading %s: %w", githubOpenAIConsumerPath, err)
	}
	shimLegacy := content == nil || !bytes.Contains(content, []byte(forge.SecretOpenAIAPIKey))
	var legacyCallers []string
	for _, path := range scaffold.PerRepoThinCallerPaths() {
		callerContent, err := client.GetFileContent(ctx, resolved.Owner, resolved.Repo, path)
		if err != nil {
			if forge.IsNotFound(err) {
				continue
			}
			return false, nil, fmt.Errorf("reading %s: %w", path, err)
		}
		if !bytes.Contains(callerContent, []byte(forge.SecretOpenAIAPIKey)) {
			legacyCallers = append(legacyCallers, path)
		}
	}
	return shimLegacy, legacyCallers, nil
}

// selectedCredentialContractLive reports whether the default branch already
// carries a consumer of every selected method's credential. openai-wif needs
// a complete set of OpenAI WIF identifiers live on the default branch and,
// on GitHub, installed reusable workflows that forward them.
// openai-api-key needs a consumer: GitLab's agent job script maps
// FULLSEND_OPENAI_API_KEY, and on GitHub every installed consumer (the shim
// workflow and each per-repo thin caller) must forward that secret. A
// consumer that predates either would leave the job without credentials once
// the old secrets are deleted.
//
// vertexSupplied reports that the run supplies the GCP project (or the
// effective configuration declares it), so the GCP pair is written as
// repository secrets and shared organization secrets are never consulted.
func selectedCredentialContractLive(ctx context.Context, resolved ResolvedConfig, client forge.Client, vertexSupplied bool) (bool, error) {
	if inferenceAuthHas(resolved.InferenceAuth, InferenceAuthOpenAIWIF) {
		// The replacement route is usable only once a complete identifier
		// set is live on the default branch: configuration still in an
		// unmerged pull request does not count.
		ids, err := liveOpenAIWIFIdentifiers(ctx, client, resolved.Owner, resolved.Repo)
		if err != nil || !ids.complete() {
			return false, err
		}
		// Complete identifiers are only consumed by installed workflows
		// that forward them.
		gcp, err := liveGCPSecrets(ctx, client, resolved.Owner, resolved.Repo, credentialProbe{vertexSupplied: vertexSupplied}.mayInherit(resolved.Forge, resolved.InferenceAuth, forge.SecretGCPProjectID))
		if err != nil {
			return false, err
		}
		ok, err := installedOpenAIWIFWorkflowsForward(ctx, resolved, client, gcp)
		if err != nil || !ok {
			return false, err
		}
	}
	if !inferenceAuthHas(resolved.InferenceAuth, InferenceAuthOpenAIAPIKey) {
		return true, nil
	}
	if resolved.Forge != ForgeGitLab {
		shimLegacy, legacyCallers, err := githubLegacyOpenAIConsumers(ctx, resolved, client)
		if err != nil {
			return false, err
		}
		return !shimLegacy && len(legacyCallers) == 0, nil
	}
	content, err := client.GetFileContent(ctx, resolved.Owner, resolved.Repo, gitlabAgentJobScriptPath)
	if err != nil {
		if forge.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("reading %s: %w", gitlabAgentJobScriptPath, err)
	}
	return bytes.Contains(content, []byte(forge.SecretOpenAIAPIKey)), nil
}

// obsoleteInferenceItem is one Fullsend-managed inference secret or
// variable that the repo's selected method no longer uses.
type obsoleteInferenceItem struct {
	name     string
	variable bool
	reason   string
}

// kind is the noun used in messages ("secret" or "variable").
func (i obsoleteInferenceItem) kind() string {
	if i.variable {
		return "variable"
	}
	return "secret"
}

// component is the ComponentAction component name ("var:" or "secret:").
func (i obsoleteInferenceItem) component() string {
	if i.variable {
		return "var:" + i.name
	}
	return "secret:" + i.name
}

// removeObsoleteInferenceSecrets deletes the Fullsend-managed inference
// secrets and variables of the method the repo no longer selects. Callers
// invoke it only after the selected method's credentials were written
// successfully, so a failed setup keeps the old credentials. Dry runs
// report the deletions without performing them.
//
// scaffoldFiles are the files delivered in this run. Delivery can merely
// open an unmerged pull/merge request, so before the first deletion they
// must be observed on the default branch, and the default branch must
// carry a job script that consumes the selected credential even when
// nothing was delivered; until then the obsolete items are kept (a later
// run retries once the change is merged). Pass nil when nothing was
// delivered. deliveryPending keeps dry-run cleanup conservative when planned
// changes have not yet been delivered, including action-only collectors.
func removeObsoleteInferenceSecrets(ctx context.Context, resolved ResolvedConfig, vertexSupplied, dryRun bool, deliveryPending bool, scaffoldFiles []forge.TreeFile, progress ProgressFunc) []ComponentAction {
	repoFullName := resolved.Owner + "/" + resolved.Repo
	client := resolved.ForgeConfig.Client
	var items []obsoleteInferenceItem
	for _, name := range obsoleteInferenceSecrets(resolved.InferenceAuth) {
		items = append(items, obsoleteInferenceItem{name: name, reason: "inference.auth is " + resolved.InferenceAuth})
	}
	for _, v := range obsoleteInferenceVariables(resolved) {
		items = append(items, obsoleteInferenceItem{name: v.name, variable: true, reason: v.reason})
	}
	keepVerb := "kept"
	if dryRun {
		keepVerb = "would keep"
	}
	var actions []ComponentAction
	readinessChecked := false
	ready := true
	var unverifiedScopes []string
	for _, item := range items {
		name := item.name
		var exists bool
		var err error
		if item.variable {
			_, exists, err = client.GetRepoVariable(ctx, resolved.Owner, resolved.Repo, name)
		} else {
			exists, err = client.RepoSecretExists(ctx, resolved.Owner, resolved.Repo, name)
		}
		if err != nil {
			actions = append(actions, ComponentAction{
				Component: item.component(),
				Action:    "error",
				Detail:    fmt.Sprintf("checking obsolete %s %s: %v; delete it manually if it is no longer needed", item.kind(), name, err),
			})
			continue
		}
		if !exists {
			continue
		}
		if !readinessChecked {
			readinessChecked = true
			var readyErr error
			if dryRun && deliveryPending {
				ready = false
			} else {
				ready, readyErr = scaffoldFilesOnDefaultBranch(ctx, client, resolved.Owner, resolved.Repo, scaffoldFiles)
			}
			if readyErr == nil && ready {
				// Delivering no files proves nothing: an established
				// installation may already run a script that cannot read
				// the selected credential.
				ready, readyErr = selectedCredentialContractLive(ctx, resolved, client, vertexSupplied)
			}
			if readyErr == nil && ready && usesOpenAIKeyRoute(resolved.InferenceAuth) {
				// Inherited OpenAI WIF identifiers that cannot be read
				// would override the API key at runtime, so the effective
				// auth route is unverified: keep the old credentials.
				unverifiedScopes, readyErr = unverifiedOpenAIWIFScopes(ctx, client, resolved.Owner, resolved.Repo)
				ready = len(unverifiedScopes) == 0
			}
			if readyErr != nil {
				ready = false
				actions = append(actions, ComponentAction{
					Component: item.component(),
					Action:    "error",
					Detail:    fmt.Sprintf("%s obsolete %s: could not verify the replacement configuration on the default branch: %v", keepVerb, name, readyErr),
				})
				continue
			}
		}
		if len(unverifiedScopes) > 0 {
			actions = append(actions, ComponentAction{
				Component: item.component(),
				Action:    "none",
				Detail: fmt.Sprintf("%s obsolete %s: inherited variables could not be read (%s), so OpenAI WIF identifiers that would override the API key cannot be ruled out; delete it manually once verified",
					keepVerb, name, strings.Join(unverifiedScopes, ", ")),
			})
			continue
		}
		if !ready {
			actions = append(actions, ComponentAction{
				Component: item.component(),
				Action:    "none",
				Detail:    fmt.Sprintf("%s obsolete %s: the replacement configuration is not yet on the default branch; re-run after the scaffold change is merged", keepVerb, name),
			})
			progress(repoFullName, "sync", fmt.Sprintf("Keeping obsolete %s %s until the scaffold change is merged", item.kind(), name))
			continue
		}
		if dryRun {
			actions = append(actions, ComponentAction{
				Component: item.component(),
				Action:    "delete",
				Detail:    fmt.Sprintf("would delete obsolete %s (%s)", name, item.reason),
			})
			progress(repoFullName, "dry-run", fmt.Sprintf("Would delete obsolete %s %s", item.kind(), name))
			continue
		}
		if item.variable {
			err = client.DeleteRepoVariable(ctx, resolved.Owner, resolved.Repo, name)
		} else {
			err = client.DeleteRepoSecret(ctx, resolved.Owner, resolved.Repo, name)
		}
		if err != nil {
			actions = append(actions, ComponentAction{
				Component: item.component(),
				Action:    "error",
				Detail:    fmt.Sprintf("failed to delete obsolete %s: %v; delete it manually", name, err),
			})
			continue
		}
		actions = append(actions, ComponentAction{
			Component: item.component(),
			Action:    "delete",
			Detail:    fmt.Sprintf("deleted obsolete %s (%s)", name, item.reason),
		})
		progress(repoFullName, "sync", fmt.Sprintf("Deleted obsolete %s %s", item.kind(), name))
	}
	return actions
}

func shouldWarnRemotePreset(source, hash string, warned map[string]bool) bool {
	if hash != "" || !preset.IsRemote(source) || warned[source] {
		return false
	}
	warned[source] = true
	return true
}

// anyComponentPresent returns true when at least one probed component exists.
// Used by status to report a repo as installed once any fullsend resource
// has been written, including variables or secrets created before the
// initialization MR merges. Identifier readiness describes user-owned or
// inherited configuration and is not evidence of a Fullsend installation.
func anyComponentPresent(components []ComponentStatus) bool {
	for _, c := range components {
		if c.Present && !c.Inherited && c.Name != openAIWIFComponent && c.Name != openAIWIFResidualComponent {
			return true
		}
	}
	return false
}

// gitlabSchedulesPresent returns true when every pipeline-schedule
// component (see PipelineScheduleSpecs) is already present.
func gitlabSchedulesPresent(components []ComponentStatus) bool {
	for _, spec := range PipelineScheduleSpecs() {
		if !hasComponent(components, spec.ComponentName) {
			return false
		}
	}
	return true
}

// workflowPresent returns true when the forge-specific shim workflow file
// exists on the default branch. That file is the only component that cannot
// land until the initialization MR merges, so it is the signal that the repo
// is actually installed rather than mid-install.
func workflowPresent(components []ComponentStatus) bool {
	return hasComponent(components, "workflow")
}

// pristineInstallation reports whether the repository has no established
// Fullsend installation: either no component at all, or the credential-only
// state of a pending initialization. Install writes variables and secrets
// before it delivers the shim workflow and both configuration files through
// the initialization PR/MR, so a retry after a failure at any point in that
// sequence (a variable or secret write, branch creation, or the PR/MR itself)
// sees only credentials and no workflow. On GitLab the CLI additionally
// creates the pipeline schedules right after the initialization MR opens,
// before it merges, so those are pending-install resources too: they run
// nothing without the shim workflow and scaffold. That state is derived from
// the probed components alone, so it does not depend on the scaffold branch,
// which is shared with uninstall and can be stale: the retry exemption
// applies only when every present component is a variable, secret or
// pipeline schedule and the shim workflow is absent. Any other component
// (thin callers, scaffold files or auxiliary scripts) is evidence of a live
// or partially delivered installation and keeps the safety gate. Readiness
// diagnostics about user-owned or inherited OpenAI identifiers are not
// installation evidence and are ignored. Nothing executes from these
// resources alone, so there is no effective configuration to relax.
// FreshInstall additionally requires both layer files to be absent
// (pristineFirstInstall), so a repository with any committed configuration
// also keeps the gate.
func pristineInstallation(components []ComponentStatus) bool {
	for _, c := range components {
		if !c.Present || c.Name == openAIWIFComponent || c.Name == openAIWIFResidualComponent {
			continue
		}
		if !strings.HasPrefix(c.Name, "var:") && !strings.HasPrefix(c.Name, "secret:") &&
			scheduleSpecByComponent(c.Name) == nil {
			return false
		}
	}
	return true
}

// Converge processes every repo in the manifest through a single
// convergence pipeline: probe → diff → apply. For each repo it
// determines what components exist and what actions are needed, then
// applies only the necessary changes.
//
// This replaces the former two-phase architecture where BatchInstall
// handled new repos and a separate Upgrade + Sync pass handled
// already-installed repos.
func Converge(ctx context.Context, cfg ConvergeConfig,
	clients ForgeClientFactory,
	commitScaffold ScaffoldCommitFunc,
	progress ProgressFunc) (*ConvergeBatchResult, error) {

	if err := validateConcurrency(cfg.MaxConcurrency); err != nil {
		return nil, err
	}
	// ADR 0175: the GitLab restriction checks read the saved
	// allow_insecure_pipeline_variables opt-in from the context.
	ctx = WithGitLabPipelineVarOptIns(ctx, cfg.Manifest)

	if progress == nil {
		progress = func(_, _, _ string) {}
	}

	// Normalize the OpenAI key once so the value that is validated, written
	// and later read by the runner is identical. Surrounding whitespace
	// (e.g. a trailing newline from a pipe) would otherwise defeat GitLab
	// masking and be trimmed only at runtime.
	cfg.OpenAIAPIKey = strings.TrimSpace(cfg.OpenAIAPIKey)
	cfg.JiraToken = strings.TrimSpace(cfg.JiraToken)
	cfg.JiraEmail = strings.TrimSpace(cfg.JiraEmail)
	cfg.JiraClientID = strings.TrimSpace(cfg.JiraClientID)
	cfg.JiraClientSecret = strings.TrimSpace(cfg.JiraClientSecret)

	manifest := cfg.Manifest
	if err := manifest.Validate(); err != nil {
		return nil, fmt.Errorf("invalid manifest: %w", err)
	}

	repos, err := manifest.ExpandGlobsFor(ctx, clients, cfg.RepoFilter)
	if err != nil {
		return nil, fmt.Errorf("expanding globs: %w", err)
	}

	if len(cfg.RepoFilter) > 0 {
		// Every selector must select a declared repository, before any
		// probe or write (#8219).
		repos, err = selectDeclaredRepos(manifest, repos, cfg.RepoFilter)
		if err != nil {
			return nil, err
		}
	}
	store := newPresetCache()
	excludedUsesOpenAI, excludedUsesVertex, excludedUsesJira := false, false, false
	if len(cfg.ExcludeRepos) > 0 {
		excluded := make(map[string]bool, len(cfg.ExcludeRepos))
		for _, name := range cfg.ExcludeRepos {
			excluded[strings.ToLower(name)] = true
		}
		kept := make([]ResolvedRepo, 0, len(repos))
		for _, rr := range repos {
			if !excluded[strings.ToLower(rr.Owner+"/"+rr.Repo)] {
				kept = append(kept, rr)
				continue
			}
			// An excluded repo takes no write, but it is still part of the
			// selection the credential inputs are validated against, so a
			// skipped consumer does not fail the run for the others.
			excludedResolved := manifest.ResolveConfigForEntry(rr.Owner, rr.Repo, rr.Forge, rr.Entry)
			if inferenceAuthHas(excludedResolved.InferenceAuth, InferenceAuthOpenAIAPIKey) {
				excludedUsesOpenAI = true
			}
			if usesVertexCredentials(excludedResolved.InferenceAuth) {
				excludedUsesVertex = true
			}
			// Polling can be enabled by the declared preset alone, so the
			// preset is read (never written) to see the same effective
			// configuration a selected repo would. A preset that cannot be
			// loaded, or a configuration that does not resolve, counts the
			// repo as a consumer: the run is not failed on its account.
			var excludedPreset []byte
			var presetErr error
			if excludedResolved.Config != "" {
				excludedPreset, presetErr = store.Load(ctx, excludedResolved.Config, excludedResolved.ConfigHash)
			}
			if presetErr != nil {
				excludedUsesJira = true
			} else if st, jiraErr := effectiveJiraPollState(excludedResolved, excludedPreset); jiraErr != nil || st.enabled {
				excludedUsesJira = true
			}
		}
		repos = kept
	}
	if len(repos) == 0 {
		return &ConvergeBatchResult{}, nil
	}

	// Validate the command-line Vertex inputs up front. Each repository
	// combines them with the values its effective configuration declares
	// (vertexCredentialInputs); the region is never an input (#8220).
	if cfg.InferenceProject != "" && !IsValidGCPProjectID(cfg.InferenceProject) {
		return nil, fmt.Errorf("--vertex-project %q is not a valid GCP project ID (must be 6-30 lowercase letters, digits, hyphens; start with a letter)", cfg.InferenceProject)
	}
	if cfg.WIFProvider != "" && !WIFProviderPattern.MatchString(cfg.WIFProvider) {
		return nil, fmt.Errorf("--vertex-wif-provider %q is not a valid WIF provider (expected projects/{number}/locations/global/workloadIdentityPools/{pool}/providers/{id})", cfg.WIFProvider)
	}
	if cfg.InferenceProjectNumber != "" && !IsNumeric(cfg.InferenceProjectNumber) {
		return nil, fmt.Errorf("--vertex-project-number must be numeric, got %q", cfg.InferenceProjectNumber)
	}

	// Lazily derive project numbers, at most once per project and only for
	// a Vertex-using repository that needs a derived WIF provider. Called
	// from the serial validation loop below.
	projectNumbers := make(map[string]string)
	resolveProjectNumber := func(project string) (string, error) {
		if project == cfg.InferenceProject && cfg.InferenceProjectNumber != "" {
			return cfg.InferenceProjectNumber, nil
		}
		if n, ok := projectNumbers[project]; ok {
			return n, nil
		}
		if cfg.ResolveProjectNumber == nil {
			return "", fmt.Errorf("cannot derive the project number of GCP project %q: pass --vertex-wif-provider or declare config.inference.wif_provider in repos.yaml", project)
		}
		n, err := cfg.ResolveProjectNumber(ctx, project)
		switch {
		case err != nil:
			return "", fmt.Errorf("deriving project number for GCP project %q: %w (pass --vertex-wif-provider or declare config.inference.wif_provider to skip the lookup)", project, err)
		case !IsNumeric(n):
			return "", fmt.Errorf("derived project number for %q is not numeric: %q", project, n)
		}
		projectNumbers[project] = n
		progress("", "inference", fmt.Sprintf("Derived project number %s from project %s", n, project))
		return n, nil
	}

	// Create a ref resolver for SHA resolution and ancestry checks.
	// The resolver is anonymous when there is no GitHub client, so a
	// GitLab-only install still reads a public workflow repository
	// (#10512).
	var authenticatedResolver *RefResolver
	if ghFC, ghErr := clients.ConfigFor(ForgeGitHub); ghErr == nil {
		authenticatedResolver = NewRefResolver(ghFC.Client)
	}
	refResolver := upstreamRefResolver(clients, authenticatedResolver)

	// Phase 1: parallel discovery — probe all repos.

	// Per-app-set cache for review app client IDs. Seeded with the
	// caller's pre-resolved value so the common case (every repo on the
	// same app set) needs no extra lookups; repos on a different effective
	// app set resolve and memoize their own. Keyed by app set; the zero
	// key maps the caller's value to the built-in default app set.
	reviewIDSeed := cfg.ReviewAppClientIDAppSet
	if reviewIDSeed == "" {
		reviewIDSeed = appsetup.DefaultAppSet
	}
	var reviewIDMu sync.Mutex
	reviewIDCache := map[string]string{}
	if cfg.ReviewAppClientID != "" {
		reviewIDCache[reviewIDSeed] = cfg.ReviewAppClientID
	}
	// resolveReviewID is only ever called with a GitHub repo's effective
	// app set, which is always non-empty.
	resolveReviewID := func(ctx context.Context, client forge.Client, appSet string) string {
		reviewIDMu.Lock()
		cached, ok := reviewIDCache[appSet]
		reviewIDMu.Unlock()
		if ok {
			return cached
		}
		id := appsetup.ResolveReviewAppClientID(ctx, client, appSet)
		reviewIDMu.Lock()
		reviewIDCache[appSet] = id
		reviewIDMu.Unlock()
		return id
	}

	concurrency := cfg.MaxConcurrency
	discoveries := make([]convergeDiscovery, len(repos))
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup

	for i, r := range repos {
		wg.Add(1)
		go func(idx int, rr ResolvedRepo) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				resolved := manifest.ResolveConfigForEntry(rr.Owner, rr.Repo, rr.Forge, rr.Entry)
				discoveries[idx] = convergeDiscovery{repo: rr, resolved: resolved, err: ctx.Err()}
				return
			}
			defer func() { <-sem }()

			resolved := manifest.ResolveConfigForEntry(rr.Owner, rr.Repo, rr.Forge, rr.Entry)
			// Load the declared preset before any forge call so a hash
			// mismatch or invalid source fails the repo without applying
			// changes, and so the effective infrastructure values (mint
			// URL, region, Vertex inputs) and any inference.gateway route
			// come from the same layers that are committed (#8220).
			var presetData []byte
			if resolved.Config != "" {
				data, loadErr := store.Load(ctx, resolved.Config, resolved.ConfigHash)
				if loadErr != nil {
					discoveries[idx] = convergeDiscovery{repo: rr, resolved: resolved, configErr: fmt.Errorf("loading config preset: %w", loadErr)}
					return
				}
				presetData = data
				resolved.ProposedBase = data
			}
			// A missing inference.auth selection (without an
			// inference.gateway route) is a configuration error for this
			// repository only; report it before any forge call so nothing
			// is probed or written for it.
			if authErr := resolved.RequireInferenceAuth(); authErr != nil {
				discoveries[idx] = convergeDiscovery{repo: rr, resolved: resolved, configErr: authErr}
				return
			}
			if infraErr := resolved.applyEffectiveInfrastructure(); infraErr != nil {
				discoveries[idx] = convergeDiscovery{repo: rr, resolved: resolved, configErr: infraErr}
				return
			}
			vertexProject, vertexWIF, inputErr := vertexCredentialInputs(cfg, resolved)
			if inputErr != nil {
				discoveries[idx] = convergeDiscovery{repo: rr, resolved: resolved, configErr: inputErr}
				return
			}
			jiraState, jiraErr := effectiveJiraPollState(resolved, presetData)
			if jiraErr != nil {
				discoveries[idx] = convergeDiscovery{repo: rr, resolved: resolved, configErr: jiraErr}
				return
			}
			repoFullName := rr.Owner + "/" + rr.Repo
			progress(repoFullName, "discover", "Checking installation status")

			fc, fcErr := clients.ConfigFor(resolved.Forge)
			if fcErr != nil {
				discoveries[idx] = convergeDiscovery{repo: rr, resolved: resolved, err: fcErr}
				return
			}
			// Read and rewrite refs of callers naming the configured
			// github.fullsend_repo (see ForgeConfig.ForUpstreamRepo).
			fc = fc.ForUpstreamRepo(resolved.Forge, resolved.FullsendRepo)
			resolved.ForgeConfig = fc

			// Resolve the effective FULLSEND_APP_SET value to persist
			// (GitHub only). An explicitly configured app_set repairs
			// drift to that value; otherwise the existing repo variable
			// is preserved, falling back to the built-in default only
			// when absent (repairing older installs that predate it).
			effectiveAppSet, appSetErr := resolveConvergeAppSet(ctx, fc.Client, rr.Owner, rr.Repo, resolved)
			if appSetErr != nil {
				discoveries[idx] = convergeDiscovery{repo: rr, resolved: resolved, err: appSetErr}
				return
			}

			// Resolve FULLSEND_REVIEW_CLIENT_ID for the same effective app
			// set persisted as FULLSEND_APP_SET, so a per-repo or platform
			// app_set override points provenance matching at that app set's
			// review bot rather than the run-wide default. GitHub only.
			reviewClientID := cfg.ReviewAppClientID
			if resolved.Forge == ForgeGitHub {
				reviewClientID = resolveReviewID(ctx, fc.Client, effectiveAppSet)
			}

			// Build expected values for all static variables so
			// ProbeComponents can detect value drift — not just
			// FULLSEND_MINT_URL but also FULLSEND_GCP_REGION,
			// FULLSEND_REVIEW_CLIENT_ID, and FULLSEND_APP_SET. The mint
			// URL and region are the effective configuration's values.
			expectedVars, varValErr := staticExpectedVarValues(InstallConfig{
				Forge:                   resolved.Forge,
				MintURL:                 resolved.MintURL,
				InferenceRegion:         resolved.expectedInferenceRegion(),
				InferenceServiceAccount: resolved.DeclaredServiceAccount,
				ReviewAppClientID:       reviewClientID,
				AppSet:                  effectiveAppSet,
			}, resolved.MintURL)
			if varValErr != nil {
				discoveries[idx] = convergeDiscovery{repo: rr, resolved: resolved, err: varValErr}
				return
			}
			probed, probeErr := probeComponentsForConfig(ctx, fc.Client, resolved, fc, expectedVars, openAIInputsSupplied(cfg, resolved.InferenceAuth), vertexProject != "")
			if probeErr != nil {
				discoveries[idx] = convergeDiscovery{repo: rr, resolved: resolved, err: probeErr}
				return
			}
			// Without a declared region an existing FULLSEND_GCP_REGION is
			// preserved (see expectedInferenceRegion): it becomes the value
			// any write in this run uses, so the code default is written
			// only where the variable is missing.
			regionExists := hasComponent(probed, "var:"+forge.VarGCPRegion)
			// A declared region is probed even when the variable is
			// missing, so convergeVariables writes it; convergeSecrets
			// must not write it a second time.
			if resolved.InferenceRegionDeclared && inferenceRegionForAuth(resolved.InferenceAuth, resolved.InferenceRegion) != "" {
				regionExists = true
			}
			if resolved.InferenceRegion != "" && !resolved.InferenceRegionDeclared {
				existing, exists, regionErr := fc.Client.GetRepoVariable(ctx, rr.Owner, rr.Repo, forge.VarGCPRegion)
				if regionErr != nil {
					discoveries[idx] = convergeDiscovery{repo: rr, resolved: resolved, err: fmt.Errorf("checking variable %s: %w", forge.VarGCPRegion, regionErr)}
					return
				}
				if exists && existing != "" {
					resolved.InferenceRegion = existing
					regionExists = true
				}
			}

			// An existing GitLab OpenAI key that this run would reuse must
			// already be usable by jobs (see openAIKeyDefect): supplied
			// keys are written masked, protected and unscoped, reused ones
			// would otherwise bypass those controls. The probe reports an
			// existing but unusable key as present without a match.
			unsafeKey := false
			if resolved.Forge == ForgeGitLab && inferenceAuthHas(resolved.InferenceAuth, InferenceAuthOpenAIAPIKey) &&
				cfg.OpenAIAPIKey == "" {
				for _, c := range probed {
					if c.Name == "secret:"+forge.SecretOpenAIAPIKey {
						unsafeKey = c.Present && !c.Match
						break
					}
				}
			}

			jiraState, jiraErr = probeJiraPollSecrets(ctx, fc.Client, rr.Owner, rr.Repo, resolved.Forge, jiraState)
			if jiraErr != nil {
				discoveries[idx] = convergeDiscovery{repo: rr, resolved: resolved, err: jiraErr}
				return
			}

			discoveries[idx] = convergeDiscovery{
				jira:              jiraState,
				repo:              rr,
				resolved:          resolved,
				components:        probed,
				preset:            presetData,
				appSet:            effectiveAppSet,
				reviewClientID:    reviewClientID,
				unsafeOpenAIKey:   unsafeKey,
				vertexProject:     vertexProject,
				vertexWIFProvider: vertexWIF,
				gcpRegionExists:   regionExists,
			}
		}(i, r)
	}
	wg.Wait()

	// Reject credential inputs that no selected repository consumes, before
	// any write: silently ignoring them would leave the caller believing the
	// credentials were provisioned. Mixed fleets keep working because each
	// input group only needs one consumer. Excluded repos still count as
	// consumers (they remain selected) but receive no write.
	usesOpenAI, usesVertex := excludedUsesOpenAI, excludedUsesVertex
	for _, d := range discoveries {
		// A mix consumes the inputs of every method it selects.
		if inferenceAuthHas(d.resolved.InferenceAuth, InferenceAuthOpenAIAPIKey) {
			usesOpenAI = true
		}
		if usesVertexCredentials(d.resolved.InferenceAuth) {
			// openai-wif consumes the optional GCP pair for Vertex
			// sub-agents of an OpenAI parent.
			usesVertex = true
		}
	}
	if cfg.OpenAIAPIKey != "" && !usesOpenAI {
		return nil, fmt.Errorf("--openai-api-key was supplied but no selected repository uses inference.auth %s", InferenceAuthOpenAIAPIKey)
	}
	if cfg.InferenceProject != "" && !usesVertex {
		return nil, fmt.Errorf("--vertex-project was supplied but no selected repository uses inference.auth %s or %s", InferenceAuthVertexWIF, InferenceAuthOpenAIWIF)
	}
	if cfg.WIFProvider != "" && !usesVertex {
		return nil, fmt.Errorf("--vertex-wif-provider was supplied but no selected repository uses inference.auth %s or %s", InferenceAuthVertexWIF, InferenceAuthOpenAIWIF)
	}
	// A repository whose discovery failed may still enable Jira polling;
	// it is reported on its own rather than failing the whole run.
	usesJira := excludedUsesJira
	for _, d := range discoveries {
		if d.jira.enabled || d.configErr != nil || d.err != nil {
			usesJira = true
		}
	}
	if !usesJira {
		if cfg.JiraToken != "" {
			return nil, fmt.Errorf("--jira-token was supplied but no selected repository enables Jira discovery (tracker.jira.poll.enabled: true, or a Jira entity source with discovery enabled)")
		}
		if cfg.JiraEmail != "" {
			return nil, fmt.Errorf("--jira-email was supplied but no selected repository enables Jira discovery (tracker.jira.poll.enabled: true, or a Jira entity source with discovery enabled)")
		}
		if cfg.JiraClientID != "" {
			return nil, fmt.Errorf("--jira-client-id was supplied but no selected repository enables Jira discovery (tracker.jira.poll.enabled: true, or a Jira entity source with discovery enabled)")
		}
		if cfg.JiraClientSecret != "" {
			return nil, fmt.Errorf("--jira-client-secret was supplied but no selected repository enables Jira discovery (tracker.jira.poll.enabled: true, or a Jira entity source with discovery enabled)")
		}
	}

	// Phase 2: parallel convergence — apply needed actions.
	result := &ConvergeBatchResult{
		Results: make([]ConvergeResult, len(discoveries)),
	}

	// Pre-compute WIF providers for repos that need secrets.
	type candidateInfo struct {
		discovery   convergeDiscovery
		wifProvider string
		// cfg is the run's configuration with this repository's
		// effective Vertex credential inputs (withVertexInputs).
		cfg ConvergeConfig
	}
	candidates := make([]candidateInfo, len(discoveries))
	type wifEntry struct {
		repoFullName string
		index        int
	}
	wifSeen := make(map[string]wifEntry)
	warnedRemote := make(map[string]bool)

	for i, d := range discoveries {
		if d.configErr != nil {
			result.Results[i] = ConvergeResult{
				Owner: d.repo.Owner,
				Repo:  d.repo.Repo,
				Error: d.configErr,
			}
			continue
		}
		if d.err != nil {
			result.Results[i] = ConvergeResult{
				Owner: d.repo.Owner,
				Repo:  d.repo.Repo,
				Error: fmt.Errorf("checking installation status: %w", d.err),
			}
			continue
		}

		// A repository with no Fullsend component at all, or only the
		// credentials of a pending initialization whose shim workflow has not
		// merged, has no established installation; with neither configuration
		// file present it is pristine, and the layered safety gate has no
		// existing configuration to protect. Install, dry run and status
		// share this predicate (pristineInstallation), so a retry of the same
		// pending initialization is judged like its first run.
		d.resolved.FreshInstall = pristineInstallation(d.components)

		// The declared preset was loaded during discovery, before any
		// forge call (a load failure is reported as a configuration error).
		if d.resolved.Config != "" && shouldWarnRemotePreset(d.resolved.Config, d.resolved.ConfigHash, warnedRemote) {
			progress(d.repo.Owner+"/"+d.repo.Repo, "preset",
				"Remote preset fetched without config_base.sha256; content integrity is not verified")
		}
		// With no resolved preset the desired base layer is no file at
		// all: stop before any writes rather than silently keeping an
		// existing .fullsend/config.base.yaml outside management (#8218).
		if baseErr := checkUndeclaredBase(ctx, d.resolved); baseErr != nil {
			result.Results[i] = ConvergeResult{
				Owner: d.repo.Owner,
				Repo:  d.repo.Repo,
				Error: baseErr,
			}
			continue
		}
		// A declared preset must not replace an invalid base, or relax the
		// effective configuration without an explicit declaration. Both
		// layers are checked before any variable, secret or file write.
		if baseErr := checkDeclaredBase(ctx, d.resolved, d.preset); baseErr != nil {
			result.Results[i] = ConvergeResult{
				Owner: d.repo.Owner,
				Repo:  d.repo.Repo,
				Error: baseErr,
			}
			continue
		}

		// Render the managed configuration before any writes so a
		// validation failure fails the repo without applying changes.
		if d.resolved.ConfigManaged {
			// Render in the schema the repository's effective
			// fullsend_ref reads (#9292).
			// The installed overlay is read for a pinned ref only, as
			// status does, so a schema-neutral desired config still
			// resolves the schema when the overlay is schema-dependent.
			// A read error fails the repo before any write.
			// That read is kept as a snapshot the overlay gates reuse, so
			// it adds no forge read.
			var installedOverlay []byte
			if pinnedFullsendRef(d.resolved.FullsendRepo, d.resolved.FullsendRef, cfg.UpstreamRef, cfg.UpstreamTag) {
				data, found, readErr := readManagedConfigOverlayFile(ctx, d.resolved)
				if readErr != nil {
					result.Results[i] = ConvergeResult{
						Owner: d.repo.Owner,
						Repo:  d.repo.Repo,
						Error: fmt.Errorf("reading %s: %w", preset.OverlayPath, readErr),
					}
					continue
				}
				installedOverlay = data
				d.overlay = &overlaySnapshot{data: data, found: found}
			}
			d.resolved.ConfigSchema = selectManagedConfigSchema(ctx, d.resolved, installedOverlay, cfg.UpstreamRef, cfg.UpstreamTag, refResolver.ForRepo(d.resolved.FullsendRepo))
			body, _, configErr := desiredManagedConfig(d.resolved)
			if configErr != nil {
				result.Results[i] = ConvergeResult{
					Owner: d.repo.Owner,
					Repo:  d.repo.Repo,
					Error: fmt.Errorf("rendering managed config: %w", configErr),
				}
				continue
			}
			d.managedConfig = body
			// An installed repository is also gated on its overlay before
			// any variable, secret or schedule write: those run ahead of
			// the scaffold phase that plans the overlay, so the gate there
			// would fire only after they had changed the repository. A
			// fresh install is gated before Install in its own path.
			if workflowPresent(d.components) {
				if gateErr := checkEstablishedOverlayGateFrom(ctx, d.resolved, body, d.overlay); gateErr != nil {
					result.Results[i] = ConvergeResult{
						Owner: d.repo.Owner,
						Repo:  d.repo.Repo,
						Error: gateErr,
					}
					continue
				}
			}
		}

		// The openai-api-key route is unreachable while WIF identifiers
		// stay active, because the runtime prefers WIF. Reject before
		// writes; the identifiers are user-owned and never auto-deleted.
		// A mix that also selects openai-wif expects the identifiers; the
		// key is kept but the runtime does not use it while they are set.
		if usesOpenAIKeyRoute(d.resolved.InferenceAuth) {
			if residualErr := checkNoResidualOpenAIWIF(ctx, d); residualErr != nil {
				result.Results[i] = ConvergeResult{
					Owner: d.repo.Owner,
					Repo:  d.repo.Repo,
					Error: residualErr,
				}
				continue
			}
		}

		// openai-wif needs a complete identifier set from the sources the
		// runtime reads: repository variables, else the configuration that
		// will actually be in effect after this run (the managed config
		// only when adoption and the safety gate let it be written, the
		// preset, else what is already committed). Reject a missing or
		// partial set before writes.
		if inferenceAuthHas(d.resolved.InferenceAuth, InferenceAuthOpenAIWIF) {
			ids, idsErr := effectiveOpenAIWIFIdentifiers(ctx, d)
			if idsErr == nil && !ids.complete() {
				idsErr = fmt.Errorf("%s/%s uses inference.auth %s: %s", d.repo.Owner, d.repo.Repo, InferenceAuthOpenAIWIF, ids.problem())
			}
			if idsErr != nil {
				result.Results[i] = ConvergeResult{
					Owner: d.repo.Owner,
					Repo:  d.repo.Repo,
					Error: idsErr,
				}
				continue
			}
		}

		// Validate this repo's inference credentials before any writes:
		// each selected method's secrets must already exist or this run
		// must supply inputs for that method (which then replace them).
		auth := d.resolved.InferenceAuth
		repoCfg := d.withVertexInputs(cfg)
		d.openAISupplied = openAIInputsSupplied(repoCfg, auth)
		d.vertexSupplied = vertexInputsSupplied(repoCfg, auth)
		d.credsSupplied = d.openAISupplied || d.vertexSupplied
		if missing, inputs := missingInferenceCredentials(d.components, repoCfg, auth); len(missing) > 0 {
			result.Results[i] = ConvergeResult{
				Owner:   d.repo.Owner,
				Repo:    d.repo.Repo,
				Actions: missingSecretActions(cfg.DryRun, missing...),
				Error: fmt.Errorf("%s/%s uses inference.auth %s: missing %s and no credentials were supplied; supply %s",
					d.repo.Owner, d.repo.Repo, auth,
					strings.Join(missing, ", "),
					strings.Join(inputs, "; and ")),
			}
			continue
		}

		// A gateway-only repository in the api-key mode authenticates with
		// FULLSEND_INFERENCE_GATEWAY_API_KEY, which no flag supplies and
		// setup never writes: the repository admin sets it. Runs fail
		// without it, so report it before any writes.
		if d.resolved.requiresGatewayAPIKey() && !hasComponent(d.components, "secret:"+forge.SecretInferenceGatewayAPIKey) {
			result.Results[i] = ConvergeResult{
				Owner:   d.repo.Owner,
				Repo:    d.repo.Repo,
				Actions: missingSecretActions(cfg.DryRun, forge.SecretInferenceGatewayAPIKey),
				Error: fmt.Errorf("%s/%s routes inference through inference.gateway with auth %s: missing %s; install does not write it, so set it as a repository secret or, on GitHub, an organization secret shared with the repository (a masked CI/CD variable on GitLab)",
					d.repo.Owner, d.repo.Repo, config.GatewayAuthAPIKey, forge.SecretInferenceGatewayAPIKey),
			}
			continue
		}

		// The admin-set gateway key must also be usable by jobs; an
		// existing but unusable variable (file-type, unmasked, unprotected)
		// is rejected before any writes, without naming the value.
		gatewayKeyDefect := ""
		if d.resolved.requiresGatewayAPIKey() {
			for _, c := range d.components {
				if c.Name == "secret:"+forge.SecretInferenceGatewayAPIKey && c.Present && !c.Match {
					gatewayKeyDefect = c.Actual
					break
				}
			}
		}
		if gatewayKeyDefect != "" {
			result.Results[i] = ConvergeResult{
				Owner: d.repo.Owner,
				Repo:  d.repo.Repo,
				Error: fmt.Errorf("%s/%s: the existing %s variable is not a masked, protected environment variable available to all environments (%s); fix it before installing",
					d.repo.Owner, d.repo.Repo, forge.SecretInferenceGatewayAPIKey, gatewayKeyDefect),
			}
			continue
		}

		// Reusing an existing GitLab key that is unmasked or unprotected
		// would expose it to unprotected branches or job logs; reject it
		// without naming the value.
		if d.unsafeOpenAIKey {
			result.Results[i] = ConvergeResult{
				Owner: d.repo.Owner,
				Repo:  d.repo.Repo,
				Error: fmt.Errorf("%s/%s: the existing %s CI/CD variable is not a masked, protected environment variable available to all environments; fix it, or supply a replacement with --openai-api-key",
					d.repo.Owner, d.repo.Repo, forge.SecretOpenAIAPIKey),
			}
			continue
		}

		// GitLab silently stores a CI/CD variable unmasked when masking is
		// rejected; refuse an OpenAI key that cannot be masked rather than
		// storing the credential in the clear.
		if d.openAISupplied && d.resolved.Forge == ForgeGitLab && !gitlabMaskableRe.MatchString(cfg.OpenAIAPIKey) {
			result.Results[i] = ConvergeResult{
				Owner: d.repo.Owner,
				Repo:  d.repo.Repo,
				Error: fmt.Errorf("%s/%s: the OpenAI API key cannot be stored as a masked GitLab CI/CD variable (at least 8 characters from A-Z a-z 0-9 _ + = / @ : . ~ -, no whitespace); check the --openai-api-key value",
					d.repo.Owner, d.repo.Repo),
			}
			continue
		}

		// A repository with Jira polling enabled needs a usable Jira token
		// or OAuth 2.0 client credentials (existing or supplied) before
		// any write.
		if jiraErr := validateJiraPollInputs(d, cfg); jiraErr != nil {
			result.Results[i] = ConvergeResult{
				Owner: d.repo.Owner,
				Repo:  d.repo.Repo,
				Error: jiraErr,
			}
			continue
		}

		// Compute WIF for Vertex-using repos whose GCP secrets are written.
		var wif string
		if d.vertexSupplied {
			var number string
			if repoCfg.WIFProvider == "" {
				n, numErr := resolveProjectNumber(repoCfg.InferenceProject)
				if numErr != nil {
					// A lookup is shared by every repository on the same
					// project; fail the run before any write.
					return nil, numErr
				}
				number = n
			}
			switch {
			case repoCfg.WIFProvider != "":
				// Explicit WIF provider (command line or declared) — use it
				// verbatim. No per-repo derivation or collision check needed.
				wif = repoCfg.WIFProvider
			case d.resolved.Forge == ForgeGitHub && number != "":
				providerID := mintcore.BuildRepoProviderID(d.repo.Owner, d.repo.Repo)
				wif = fmt.Sprintf("projects/%s/locations/global/workloadIdentityPools/%s/providers/%s",
					number, mintcore.DefaultInferencePool, providerID)
				repoFullName := d.repo.Owner + "/" + d.repo.Repo
				if existing, ok := wifSeen[wif]; ok {
					collisionErr := fmt.Errorf("WIF provider collision: repos %s and %s produce the same provider ID %q (truncated to 32 chars)",
						existing.repoFullName, repoFullName, providerID)
					result.Results[i] = ConvergeResult{
						Owner: d.repo.Owner,
						Repo:  d.repo.Repo,
						Error: collisionErr,
					}
					result.Results[existing.index] = ConvergeResult{
						Owner: discoveries[existing.index].repo.Owner,
						Repo:  discoveries[existing.index].repo.Repo,
						Error: collisionErr,
					}
					continue
				}
				wifSeen[wif] = wifEntry{repoFullName: repoFullName, index: i}
			case d.resolved.Forge == ForgeGitLab && number != "":
				wif = fmt.Sprintf("projects/%s/locations/global/workloadIdentityPools/%s/providers/gitlab-oidc",
					number, mintcore.DefaultInferencePool)
			}
		}
		candidates[i] = candidateInfo{discovery: d, wifProvider: wif, cfg: repoCfg}
	}

	// Run convergence in parallel.
	var wg2 sync.WaitGroup
	var mu sync.Mutex

	for i, c := range candidates {
		if result.Results[i].Error != nil {
			// Already failed during WIF/validation above.
			continue
		}
		if c.discovery.err != nil {
			continue
		}

		wg2.Add(1)
		go func(idx int, ci candidateInfo) {
			defer wg2.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				mu.Lock()
				result.Results[idx] = ConvergeResult{
					Owner: ci.discovery.repo.Owner,
					Repo:  ci.discovery.repo.Repo,
					Error: fmt.Errorf("context cancelled: %w", ctx.Err()),
				}
				mu.Unlock()
				return
			}
			defer func() { <-sem }()

			// Each GitHub repository resolves refs against, and fetches
			// templates from, its configured github.fullsend_repo.
			cr := convergeRepo(ctx, ci.discovery, ci.wifProvider, ci.cfg,
				refResolver.ForRepo(ci.discovery.resolved.FullsendRepo), commitScaffold, progress)

			mu.Lock()
			result.Results[idx] = cr
			mu.Unlock()
		}(i, c)
	}
	wg2.Wait()

	if cfg.DryRun {
		for i, d := range discoveries {
			pin := d.resolved.FullsendRef
			if !isSemver(pin) {
				continue
			}
			r := &result.Results[i]
			switch {
			case !isSemver(cfg.UpstreamTag):
				r.Actions = append(r.Actions, ComponentAction{
					Component: "prerequisite:cli-version-unknown", Action: ActionPending,
					Detail: fmt.Sprintf("Could not verify the CLI version against fullsend_ref %s", pin),
				})
			case compareSemver(cfg.UpstreamTag, pin) < 0:
				r.Actions = append(r.Actions, ComponentAction{
					Component: "prerequisite:cli-version", Action: ActionPending,
					Detail: fmt.Sprintf("CLI %s is older than fullsend_ref %s", cfg.UpstreamTag, pin),
				})
			}
		}
	}
	return result, nil
}

// missingSecretActions exposes confirmed absences to dry-run consumers.
// A failed lookup is not evidence that a secret is missing. Never parse
// the human-readable error or include a credential value in the action.
func missingSecretActions(dryRun bool, names ...string) []ComponentAction {
	if !dryRun {
		return nil
	}
	actions := make([]ComponentAction, 0, len(names))
	for _, name := range names {
		actions = append(actions, ComponentAction{
			Component: "missing-secret:" + name, Action: "error",
			Detail: "required inference secret is missing",
		})
	}
	return actions
}

// blockedFreshInstall reports a fresh install that stopped before any forge
// write because the existing .fullsend/config.yaml needs adoption
// (ADR-0122) or the layered safety gate rejected the managed configuration.
// The repository is left untouched, so it is not Installed, and the block
// is an error: the install did not happen and the operator must act.
func blockedFreshInstall(cr ConvergeResult, repoFullName string, adoptionRequired bool, rejected *ComponentAction, dryRun bool, progress ProgressFunc) ConvergeResult {
	stage := "install"
	if dryRun {
		stage = "dry-run"
	}
	if adoptionRequired {
		detail := fmt.Sprintf("%s exists without the managed-configuration ownership marker; adoption required before this repository can be installed (ADR-0122); nothing was written", preset.OverlayPath)
		if rejected != nil && rejected.Action == ActionSafetyRejected {
			detail = detail + "; " + rejected.Detail
		}
		cr.Actions = append(cr.Actions, ComponentAction{
			Component: preset.OverlayPath,
			Action:    ActionAdoptionRequired,
			Detail:    detail,
		})
		progress(repoFullName, stage, detail)
		cr.Error = errors.New(detail)
		return cr
	}
	cr.Actions = append(cr.Actions, *rejected)
	progress(repoFullName, stage, rejected.Detail)
	cr.Error = errors.New(rejected.Detail)
	return cr
}

// convergeRepo processes a single repo through the convergence pipeline.
// It determines what action each component needs and applies only the
// necessary changes.
func convergeRepo(ctx context.Context,
	d convergeDiscovery,
	wifProvider string,
	cfg ConvergeConfig,
	refResolver *RefResolver,
	commitScaffold ScaffoldCommitFunc,
	progress ProgressFunc) ConvergeResult {

	rr := d.repo
	resolved := d.resolved
	repoFullName := rr.Owner + "/" + rr.Repo

	cr := ConvergeResult{
		Owner:       rr.Owner,
		Repo:        rr.Repo,
		WIFProvider: wifProvider,
	}
	if resolved.Forge == ForgeGitLab {
		if resolved.Vendor {
			cr.Error = fmt.Errorf("GitLab vendor mode is unsupported: its installer does not execute a matching vendored binary")
			return cr
		}
		// Only an explicit manifest fullsend_ref pin that actually differs
		// from the running release's own default ref requires a matching
		// upstream client: resolveTargetRef leaves manifestRef empty in
		// that case, since its embedded templates already match and no
		// remote fetch is attempted. A released CLI binary always has
		// cfg.UpstreamRef/UpstreamTag set, so comparing only for
		// non-emptiness here (instead of inequality) would reject every
		// GitLab-only convergence once a prior successful install writes
		// that same release-default ref back into the manifest as
		// gitlab.fullsend_ref (see runReposInstall's writeback) — even
		// though the recorded ref still matches the running release and
		// no GitHub client is actually needed.
		if refResolver == nil && resolved.FullsendRef != "" &&
			resolved.FullsendRef != cfg.UpstreamRef && resolved.FullsendRef != cfg.UpstreamTag {
			cr.Error = fmt.Errorf("matching pinned GitLab templates require an upstream GitHub client; refusing embedded-template fallback")
			return cr
		}
	}
	if err := checkJiraAuthorizationEnvSupport(ctx, d, cfg, refResolver); err != nil {
		cr.Error = err
		return cr
	}
	direct, err := checkGitHubJiraPollWorkflow(ctx, d, cfg, refResolver)
	if err != nil {
		cr.Error = err
		return cr
	}
	d.jira.directDispatch = direct
	if err := checkGitLabJiraOAuthSupport(ctx, d, cfg, refResolver); err != nil {
		cr.Error = err
		return cr
	}

	auth := resolved.InferenceAuth
	// A pinned scaffold that predates the OpenAI credential mapping cannot
	// consume FULLSEND_OPENAI_API_KEY; reject it before any credential is
	// written or any existing credential is removed.
	if inferenceAuthHas(auth, InferenceAuthOpenAIAPIKey) {
		if err := checkPinnedOpenAICredentialContract(ctx, resolved, cfg, refResolver); err != nil {
			cr.Error = err
			return cr
		}
		// With no ref at all nothing refreshes an established
		// installation's scaffold, so its current consumer must already
		// read the key. A fresh install renders the embedded templates.
		if workflowPresent(d.components) {
			if err := checkEstablishedOpenAICredentialContract(ctx, resolved, cfg, d.vertexSupplied); err != nil {
				cr.Error = err
				return cr
			}
		}
	}
	// A pinned scaffold whose agent job script predates service-account
	// impersonation would ignore FULLSEND_GCP_SERVICE_ACCOUNT; reject it
	// before any variable is written.
	if err := checkPinnedServiceAccountSupport(ctx, resolved, cfg.UpstreamRef, cfg.UpstreamTag, refResolver); err != nil {
		cr.Error = err
		return cr
	}
	// With no ref at all only an unstamped install or a missing script is
	// refreshed from the embedded templates, so any other established
	// installation's live agent job script must already read the
	// variable. A fresh install renders the embedded templates.
	if workflowPresent(d.components) {
		if err := checkEstablishedServiceAccountSupport(ctx, resolved, cfg.UpstreamRef, d.components); err != nil {
			cr.Error = err
			return cr
		}
	}
	// A release build supplies the target when an OpenAI WIF manifest is
	// unpinned, including migration from an existing github setup install.
	if inferenceAuthHas(auth, InferenceAuthOpenAIWIF) && resolved.FullsendRef == "" && cfg.UpstreamRef != "" {
		resolved.FullsendRef = cfg.UpstreamRef
		d.resolved = resolved
	}
	vendoredWIFSource, contractErr := checkOpenAIWIFContract(ctx, d, cfg, refResolver)
	if contractErr != nil {
		cr.Error = contractErr
		return cr
	}
	// Read stale vendored assets (GitHub, vendor: false) before any forge
	// write, so a malformed vendor manifest or a failed read changes
	// nothing.
	staleVendored, staleErr := findStaleVendored(ctx, resolved)
	if staleErr != nil {
		cr.Error = fmt.Errorf("checking stale vendored assets: %w", staleErr)
		return cr
	}
	d.staleVendored = staleVendored
	// ADR 0101: report the ruleset that protects repos.yaml, and refuse
	// before any write when privileged apply requires it.
	if prot := convergeManifestProtection(ctx, resolved, cfg, progress); prot != nil {
		cr.ManifestProtection = prot
		if cfg.RequireManifestProtection {
			if err := RequireManifestProtection(repoFullName, *prot); err != nil {
				cr.Error = err
				return cr
			}
		}
	}
	// Treat the repo as new until the workflow file is on the default
	// branch. Variables and secrets are written before the scaffold
	// commit (see Install), so anyComponentPresent is true while an
	// initialization MR is still open. Routing that state through the
	// upgrade path selects a version-specific bump branch and leaves
	// the original MR incomplete (#7417).
	isNew := !workflowPresent(d.components)
	// Snapshot whether GitLab pipeline schedules are already present
	// ahead of Install(), which is about to write variables/secrets.
	// Destructive GitLab post-install schedule setup must gate on this,
	// not on isNew/Installed alone, so it does not re-run on every
	// re-install while the initialization MR is still open (#7417). It
	// must also ignore unrelated components (the GCP inference secrets
	// Install() always writes) so their presence alone does not mask a
	// post-install step that failed or never ran.
	//
	// GitLab runtime authentication is role-only. Shared-token recovery
	// is intentionally not consulted during convergence. Leftover
	// FULLSEND_FORGE_TOKEN from a repository installed before the
	// role-only rollout is not cleaned up automatically by any path;
	// it requires manual cleanup.
	needsSchedules := !gitlabSchedulesPresent(d.components)
	cr.NeedsGitLabPostInstall = needsSchedules
	cr.NeedsGitLabPipelineSchedules = needsSchedules
	if resolved.Forge == ForgeGitLab {
		cr.NeedsGitLabWebhook = gitlabWebhookNeedsWork(ctx, resolved.ForgeConfig.Client, rr.Owner, rr.Repo)
	}

	// Case 1: Workflow not on the default branch — full install via
	// Install(), which always uses fresh-install PR metadata.
	if isNew {
		progress(repoFullName, "install", "Not installed, performing full install")

		// ADR-0122 adoption gate: this fresh-install path has no shim
		// workflow yet, but the repository may already carry a
		// hand-authored .fullsend/config.yaml — the exact "first write to
		// a pre-existing file" case the marker/adoption contract exists
		// for. convergeManagedConfigFiles enforces this gate on the
		// already-installed path; Install/BuildScaffoldFiles would
		// otherwise write ManagedConfig unconditionally here, so the
		// check is repeated for this path.
		var configAdoptionRequired bool
		var configSafetyRejected *ComponentAction
		var existingUnmanagedConfig []byte
		if resolved.ConfigManaged {
			existing, found, readErr := d.overlay.readOverlay(ctx, resolved)
			if readErr != nil {
				cr.Error = fmt.Errorf("reading existing %s: %w", preset.OverlayPath, readErr)
				return cr
			}
			// Validate every found overlay, marked or not, as the
			// established-path gate, status and preflight do: the safety
			// comparison does not check decoded values such as runtime.
			if found {
				if valErr := validateInstalledOverlay(resolved.Owner, resolved.Repo, existing, resolved.Forge); valErr != nil {
					cr.Error = fmt.Errorf("convergence errors: %w", valErr)
					return cr
				}
			}
			configAdoptionRequired = overlayNeedsAdoption(found, existing)
			configSafetyRejected = managedSafetyRejectedAction(ctx, resolved)
		} else if inferenceAuthHas(auth, InferenceAuthOpenAIWIF) {
			// Readiness above may have been satisfied by identifiers in an
			// unmanaged config.yaml already on the default branch. The
			// generated installer overlay would replace it and drop them,
			// so deliver the existing file unchanged.
			existing, readErr := readOptionalFile(ctx, resolved.ForgeConfig.Client, rr.Owner, rr.Repo, preset.OverlayPath)
			if readErr != nil {
				cr.Error = readErr
				return cr
			}
			if len(existing) > 0 {
				existingUnmanagedConfig = existing
			}
		}
		// A blocked fresh install stops here, before Install or any other
		// forge write (variables, secrets, scaffold files, the PR/MR), in a
		// dry run and a live run alike. Writing the credentials and
		// scaffold without the configuration they depend on would leave a
		// half-installed repository, and the previous runtime/model
		// configuration stays active until the adoption or safety
		// rejection is resolved.
		if configAdoptionRequired || configSafetyRejected != nil {
			return blockedFreshInstall(cr, repoFullName, configAdoptionRequired, configSafetyRejected, cfg.DryRun, progress)
		}

		// Resolve the target ref and scaffold inputs before branching on
		// DryRun, not after: a dry run must run the same pin-resolution,
		// remote-fetch, and (for GitLab) typed-contract/restriction/root-
		// merge preflight checks the real install below performs, so a
		// fresh-install plan that would actually fail is reported as an
		// error instead of "Would install (new)" (see the review finding
		// on preview fidelity).
		rref := resolveTargetRef(ctx, resolved.FullsendRef, cfg.UpstreamRef, cfg.UpstreamTag, refResolver)
		ref, tag, manifestRef := rref.ref, rref.tag, rref.manifestRef
		jiraRender := scaffold.RenderOptions{UpstreamRef: ref, UpstreamTag: tag, UpstreamRepo: resolved.FullsendRepo}

		vendor := resolved.Vendor
		if vendor && resolved.Forge == ForgeGitLab {
			progress(rr.Owner+"/"+rr.Repo, "vendor",
				"vendor enabled but GitLab CI templates do not yet reference the vendored binary")
		}

		// Roles are declared in the manifest (config.roles in repos.yaml)
		// and rendered from there. A declared base preset leaves Roles
		// unset so BuildScaffoldFiles writes a stub overlay and the
		// preset's own roles (or its code-default fallback) take effect
		// via the layered accessor chain, instead of the fleet-wide
		// default roles shadowing them.
		installRoles := config.PerRepoDefaultRoles()
		if len(d.preset) > 0 {
			installRoles = nil
		}

		// FULLSEND_GCP_REGION is written with the Vertex credentials,
		// whenever the effective configuration declares a region, or, for
		// vertex-wif backed by shared organization secrets, with the
		// effective default where the variable is missing (an existing
		// one is preserved).
		installRegion := ""
		if d.vertexSupplied || resolved.InferenceRegionDeclared ||
			(inferenceAuthHas(auth, InferenceAuthVertexWIF) && !d.gcpRegionExists) {
			installRegion = inferenceRegionForAuth(auth, resolved.InferenceRegion)
		}

		installCfg := InstallConfig{
			Owner:                  rr.Owner,
			Repo:                   rr.Repo,
			Forge:                  resolved.Forge,
			Roles:                  installRoles,
			MintURL:                resolved.MintURL,
			InferenceAuth:          auth,
			InferenceRegion:        installRegion,
			UpstreamRef:            ref,
			UpstreamTag:            tag,
			UpstreamRepo:           resolved.FullsendRepo,
			Pinned:                 manifestRef != "",
			WIFProvider:            wifProvider,
			ReviewAppClientID:      d.reviewClientID,
			AppSet:                 d.appSet,
			AgentRunnerTags:        gitlabAgentRunnerTags(cfg.Manifest),
			ControlRunnerTags:      gitlabControlRunnerTags(cfg.Manifest),
			ControlRunnerVariables: gitlabControlRunnerVariables(cfg.Manifest),
			Runtime:                resolved.Runtime,
			Direct:                 cfg.Direct,
			// GitLab existing-provider options (validated by
			// applyEffectiveInfrastructure and vertexCredentialInputs).
			InferenceWIFAudience:    resolved.DeclaredWIFAudience,
			InferenceServiceAccount: resolved.DeclaredServiceAccount,
			// Supplied inputs replace every secret of the methods they
			// supply; without inputs the existing secrets are reused
			// (validation already required them to be present).
			ReuseSecrets:   !d.credsSupplied,
			VendorBinary:   vendor,
			Preset:         d.preset,
			ManagedConfig:  d.managedConfig,
			ExistingConfig: existingUnmanagedConfig,
			CodeOwners:     resolved.CodeOwners,
		}
		if d.openAISupplied {
			installCfg.OpenAIAPIKey = cfg.OpenAIAPIKey
		}
		if d.vertexSupplied {
			installCfg.InferenceProject = cfg.InferenceProject
		}

		if err := installCfg.loadPinnedScaffold(ctx, refResolver, manifestRef); err != nil {
			cr.Error = err
			return cr
		}

		// Stale vendored assets from an earlier vendored install are
		// removed in the install commit. Plan against the files the
		// install delivers, before any forge write.
		var staleVendoredPlanned *staleVendoredPlan
		var staleVendoredActions []ComponentAction
		if d.staleVendored != nil && len(d.staleVendored.Paths) > 0 {
			installFiles, buildErr := BuildScaffoldFiles(installCfg)
			if buildErr != nil {
				cr.Error = fmt.Errorf("generating scaffold files: %w", buildErr)
				return cr
			}
			plan, planErr := planStaleVendoredCleanup(ctx, resolved, d.staleVendored, installFiles,
				freshCallerContent(resolved, staleVendoredDriftConfig(d, cfg)))
			if planErr != nil {
				cr.Error = fmt.Errorf("checking stale vendored assets: %w", planErr)
				return cr
			}
			staleVendoredPlanned = plan
			_, staleVendoredActions = applyStaleVendoredPlan(installFiles, plan, cfg.DryRun, repoFullName, progress)
		}

		// Code owners planning reads and parses any existing code owners
		// file. Run it before the first write, so a file install cannot
		// update stops the repository with nothing written.
		if err := preflightCodeOwners(ctx, resolved); err != nil {
			cr.Actions = append(cr.Actions, codeOwnersErrorAction(err))
			cr.Error = fmt.Errorf("convergence errors: %s", codeOwnersErrorAction(err).Detail)
			return cr
		}

		// The trace signing key is written before Install, so the seed never
		// trails the commit that delivers the config naming its key
		// (ADR 0154). A dry run reports it; a failure stops the repository
		// before Install.
		traceActions := convergeTraceSigningKey(ctx, d, cfg, progress)
		cr.Actions = append(cr.Actions, traceActions...)
		if actionsError(traceActions) != nil {
			cr.Error = actionsError(cr.Actions)
			return cr
		}

		if cfg.DryRun {
			cr.Installed = true
			if resolved.Forge == ForgeGitLab {
				if err := gitlabFreshInstallDryRunPreflight(ctx, resolved, installCfg); err != nil {
					cr.Error = err
					cr.Actions = append(cr.Actions, ComponentAction{
						Component: "gitlab-ci-inputs",
						Action:    "error",
						Detail:    err.Error(),
					})
					return cr
				}
			}
			cr.Actions = append(cr.Actions, ComponentAction{
				Component: "all",
				Action:    "add",
				Detail:    "Would install (new)",
			})
			cr.Actions = append(cr.Actions, staleVendoredActions...)
			cr.Actions = append(cr.Actions, plannedInferenceSecretActions(d, progress)...)
			dryCleanup := removeObsoleteInferenceSecrets(ctx, resolved, d.vertexSupplied, true, true, nil, progress)
			cr.Actions = append(cr.Actions, dryCleanup...)
			// A lookup failure means the removals cannot be determined, so
			// the preview must not be reported as successful.
			var dryCleanupErrors []string
			for _, a := range dryCleanup {
				if a.Action == "error" {
					dryCleanupErrors = append(dryCleanupErrors, a.Detail)
				}
			}
			dryJira := convergeJiraPoll(ctx, d, cfg, jiraPollDelivery{render: jiraRender}, progress)
			cr.Actions = append(cr.Actions, dryJira...)
			for _, a := range dryJira {
				if a.Action == "error" {
					dryCleanupErrors = append(dryCleanupErrors, a.Detail)
				}
			}
			if len(dryCleanupErrors) > 0 {
				cr.Error = fmt.Errorf("convergence errors: %s", strings.Join(dryCleanupErrors, "; "))
			}
			if len(d.preset) > 0 {
				cr.Actions = append(cr.Actions, ComponentAction{
					Component: preset.BasePath,
					Action:    "add",
					Detail:    "would write config preset as " + preset.BasePath,
				})
			}
			if d.resolved.ConfigManaged {
				cr.Actions = append(cr.Actions, ComponentAction{
					Component: preset.OverlayPath,
					Action:    "add",
					Detail:    "would write managed configuration as " + preset.OverlayPath,
				})
			}
			_, ownersActions, ownersErr := convergeCodeOwnersFile(ctx, resolved, true, progress)
			cr.Actions = append(cr.Actions, ownersActions...)
			if ownersErr != nil {
				cr.Error = ownersErr
				return cr
			}
			progress(repoFullName, "dry-run", "Would install (new)")
			return cr
		}

		installCommit := commitScaffold
		if staleVendoredPlanned.deletable() {
			installCommit = func(ctx context.Context, owner, repo string, files []forge.TreeFile, direct bool, installed bool) error {
				files, _ = applyStaleVendoredPlan(files, staleVendoredPlanned, false, repoFullName, func(string, string, string) {})
				return commitScaffold(ctx, owner, repo, files, direct, installed)
			}
		}

		// Jira polling converges when the install commits its scaffold:
		// its credentials are written after Install has written its own,
		// and a file-based poll resource joins the same scaffold commit.
		var jiraActions []ComponentAction
		scaffoldCommit := installCommit
		installCommit = func(ctx context.Context, owner, repo string, files []forge.TreeFile, direct bool, installed bool) error {
			jiraActions = convergeJiraPoll(ctx, d, cfg, jiraPollDelivery{
				render: jiraRender,
				stage:  func(f forge.TreeFile) { files = append(files, f) },
			}, progress)
			return scaffoldCommit(ctx, owner, repo, files, direct, installed)
		}

		installResult, installErr := Install(ctx, installCfg, resolved.ForgeConfig.Client, installCommit, progress)
		if installErr != nil {
			cr.Error = installErr
			cr.Actions = append(cr.Actions, jiraActions...)
			if installResult != nil {
				cr.WIFProvider = installResult.WIFProvider
			}
			return cr
		}

		cr.Installed = true
		cr.WIFProvider = installResult.WIFProvider
		cr.Actions = append(cr.Actions, ComponentAction{
			Component: "all",
			Action:    "add",
			Detail:    "Installed",
		})
		cr.Actions = append(cr.Actions, staleVendoredActions...)
		// The selected method's credentials were written before the
		// scaffold commit; only now remove the other method's secrets.
		// This runs on every successful install, including a retry after an
		// earlier run wrote the credentials but failed to complete setup or
		// to delete the obsolete secrets.
		cleanup := removeObsoleteInferenceSecrets(ctx, resolved, d.vertexSupplied, false, false, installResult.ScaffoldFiles, progress)
		cleanup = append(cleanup, jiraActions...)
		cr.Actions = append(cr.Actions, cleanup...)
		var cleanupErrors []string
		for _, a := range cleanup {
			if a.Action == "error" {
				cleanupErrors = append(cleanupErrors, a.Detail)
			}
		}
		if len(cleanupErrors) > 0 {
			cr.Error = fmt.Errorf("convergence errors: %s", strings.Join(cleanupErrors, "; "))
		}
		return cr
	}

	// Case 2: Workflow is on the default branch — converge component by component.

	allScaffoldFiles, scaffoldActions, orderedActions, phaseErr := convergeEstablishedPhases(ctx, d, wifProvider, cfg, refResolver, progress, vendoredWIFSource)
	cr.Actions = append(cr.Actions, orderedActions...)
	cr.Error = phaseErr
	if cr.Error != nil {
		return cr
	}

	// 2d': Converge Jira polling: credential secrets and the forge's poll
	// resources, or their removal when polling is disabled (#9076). A
	// file-based poll resource joins the scaffold commit below (#9109).
	jiraDelivery := jiraPollDelivery{
		stage: func(f forge.TreeFile) { allScaffoldFiles = append(allScaffoldFiles, f) },
	}
	if d.jira.enabled {
		rref := resolveTargetRef(ctx, resolved.FullsendRef, cfg.UpstreamRef, cfg.UpstreamTag, refResolver)
		jiraDelivery.render = scaffold.RenderOptions{UpstreamRef: rref.ref, UpstreamTag: rref.tag, UpstreamRepo: resolved.FullsendRepo}
	}
	cr.Actions = append(cr.Actions, convergeJiraPoll(ctx, d, cfg, jiraDelivery, progress)...)

	// 2d'': The trace signing key (ADR 0154), before the commit that delivers
	// the config naming it. A failure stops the repository here. Until that
	// commit is on the default branch, the default branch's config does not
	// list the key the secret holds.
	traceActions := convergeTraceSigningKey(ctx, d, cfg, progress)
	cr.Actions = append(cr.Actions, traceActions...)
	if actionsError(traceActions) != nil {
		cr.Error = actionsError(cr.Actions)
		return cr
	}

	// 2e: Commit all scaffold file changes in one atomic commit.
	// Variable/secret writes above are not rolled back on commit failure;
	// the next Converge run self-heals (writes become no-ops, commit retries).
	// Collapse duplicate paths here so a future phase cannot re-queue a
	// path already produced by ref-upgrade, root-CI migration, repair,
	// content drift, or preset application. GitLab rejects two create
	// actions for the same path in one commit (#7645, #7651).
	if len(allScaffoldFiles) > 0 && !cfg.DryRun {
		allScaffoldFiles = uniqueScaffoldFiles(allScaffoldFiles)
		// The actions so far (variables and secrets already written, among
		// others) let the commit callback describe the change (#10528).
		commitCtx := withScaffoldActions(ctx, slices.Clone(cr.Actions))
		if err := commitScaffold(commitCtx, rr.Owner, rr.Repo, allScaffoldFiles, cfg.Direct, true); err != nil {
			cr.Actions = append(cr.Actions, ComponentAction{
				Component: "scaffold",
				Action:    "error",
				Detail:    fmt.Sprintf("failed to commit scaffold changes: %v", err),
			})
		} else if resolved.Forge == ForgeGitLab {
			// commitScaffold can fall back to opening a merge/pull request
			// instead of landing a direct commit; activateGitLabTypedDispatch
			// independently re-reads the wrapper and only activates once
			// it actually observes the typed contract, so an unmerged
			// upgrade MR correctly leaves activation for a later run.
			cr.Actions = append(cr.Actions, activateGitLabTypedDispatch(ctx, resolved.ForgeConfig.Client, rr.Owner, rr.Repo)...)
		}
	} else if !cfg.DryRun && resolved.Forge == ForgeGitLab {
		// Nothing needed to be committed to deliver compatible templates
		// (e.g. the root CI contract and scaffold were already current),
		// so it's already safe to check activation — there is nothing
		// pending for a commit failure to leave stranded.
		cr.Actions = append(cr.Actions, activateGitLabTypedDispatch(ctx, resolved.ForgeConfig.Client, rr.Owner, rr.Repo)...)
	}

	// 2f: Remove the other inference method's Fullsend-managed secrets, but
	// only once every earlier step succeeded (variables, secrets, schedules,
	// scaffold commit) so a failed setup keeps the previous credentials. It
	// runs whenever the selected method is established, including reuse and
	// retries, so a deletion that failed earlier is attempted again.
	setupFailed := false
	for _, a := range cr.Actions {
		// A markerless managed configuration awaiting adoption is left
		// untouched, so the previous runtime/model configuration is still
		// active and still needs the old credentials.
		if a.Action == "error" || a.Action == ActionAdoptionRequired {
			setupFailed = true
			break
		}
	}
	if !setupFailed {
		// Only files committed in this run can still be pending; when the
		// commit was skipped nothing was delivered.
		var delivered []forge.TreeFile
		if !cfg.DryRun {
			delivered = allScaffoldFiles
		}
		cr.Actions = append(cr.Actions, removeObsoleteInferenceSecrets(ctx, resolved, d.vertexSupplied, cfg.DryRun, scaffoldDeliveryPlanned(allScaffoldFiles, scaffoldActions, cfg.DryRun), delivered, progress)...)
	}

	// Determine result state.
	hasAction := false
	var errDetails []string
	for _, a := range cr.Actions {
		if a.Action == "error" {
			errDetails = append(errDetails, a.Detail)
		} else if a.Action != "none" && a.Action != "orphan" {
			hasAction = true
		}
	}
	if len(errDetails) > 0 {
		cr.Error = fmt.Errorf("convergence errors: %s", strings.Join(errDetails, "; "))
	} else if hasAction {
		cr.Converged = true
	} else {
		cr.AlreadyCurrent = true
	}

	return cr
}

// uniqueScaffoldFiles collapses files so each path appears at most once.
// The first entry wins, matching GitLab's commit builder (first actionable
// entry) and protecting both forges from a duplicate-path commit batch.
// Later converge phases that re-queue a path already produced by an
// earlier phase are dropped rather than submitted as a second action.
func uniqueScaffoldFiles(files []forge.TreeFile) []forge.TreeFile {
	if len(files) < 2 {
		return files
	}
	seen := make(map[string]struct{}, len(files))
	out := make([]forge.TreeFile, 0, len(files))
	for _, f := range files {
		if _, dup := seen[f.Path]; dup {
			continue
		}
		seen[f.Path] = struct{}{}
		out = append(out, f)
	}
	return out
}

// resolveConvergeAppSet returns the effective FULLSEND_APP_SET value to
// persist for a repo during convergence. GitLab repos never carry the
// variable, so it returns "". For GitHub, an explicitly configured app_set
// (per-repo override or manifest default) wins so drift is repaired to the
// configured value; otherwise the value already present on the repo is
// preserved, falling back to the built-in default only when the variable is
// absent (repairing older installs created before FULLSEND_APP_SET existed).
func resolveConvergeAppSet(ctx context.Context, client forge.Client, owner, repo string, resolved ResolvedConfig) (string, error) {
	if resolved.Forge != ForgeGitHub {
		return "", nil
	}
	if resolved.AppSetExplicit {
		return appsetup.ResolvePersistedAppSet(resolved.AppSet, ""), nil
	}
	existing, _, err := client.GetRepoVariable(ctx, owner, repo, forge.VarAppSet)
	if err != nil {
		return "", fmt.Errorf("reading variable %s for %s/%s: %w", forge.VarAppSet, owner, repo, err)
	}
	// The existing variable comes from the repo, not from a validated CLI
	// or manifest source — unlike the AppSetExplicit branch above, it was
	// never passed through appsetup.ValidateAppSet. Validate it here
	// before it is preserved and later used to build a GitHub App slug
	// (appsetup.ResolveReviewAppClientID), so a malformed value falls
	// back to the built-in default instead of flowing through unchecked.
	if existing != "" && appsetup.ValidateAppSet(existing) != nil {
		existing = ""
	}
	return appsetup.ResolvePersistedAppSet("", existing), nil
}

// githubOpenAIConsumerPath is the GitHub shim workflow that forwards the
// repository's FULLSEND_OPENAI_API_KEY secret to the reusable workflows.
const githubOpenAIConsumerPath = ".github/workflows/fullsend.yaml"

// openAIConsumerPath returns the scaffold file that must read or forward
// FULLSEND_OPENAI_API_KEY for the forge to deliver the credential to agents.
func openAIConsumerPath(forgeName string) string {
	if forgeName == ForgeGitLab {
		return gitlabAgentJobScriptPath
	}
	return githubOpenAIConsumerPath
}

// validateOpenAICredentialContract rejects a scaffold whose credential
// consumer (the GitLab agent job script, or the GitHub shim workflow's
// secret forwarding) does not reference FULLSEND_OPENAI_API_KEY. Scaffolds
// that predate that mapping would accept the new secret but never deliver it
// to the agent, and cleanup of the previous credentials would then break the
// installation.
func validateOpenAICredentialContract(forgeName string, files scaffold.InstallFiles) error {
	consumer := openAIConsumerPath(forgeName)
	for _, f := range files {
		if f.Path != consumer {
			continue
		}
		if bytes.Contains(f.Content, []byte(forge.SecretOpenAIAPIKey)) {
			return nil
		}
		break
	}
	return fmt.Errorf("the pinned %s scaffold does not support inference.auth %s: its %s does not reference %s; "+
		"upgrade the pinned fullsend_ref to a release that supports it (existing credentials were left unchanged)",
		forgeName, InferenceAuthOpenAIAPIKey, consumer, forge.SecretOpenAIAPIKey)
}

// checkPinnedOpenAICredentialContract fetches the scaffold of an explicit
// manifest pin and validates its OpenAI credential contract. An unpinned
// manifest renders the running binary's embedded templates, which always
// satisfy it. The fetch is read-only.
func checkPinnedOpenAICredentialContract(ctx context.Context, resolved ResolvedConfig, cfg ConvergeConfig, refResolver *RefResolver) error {
	rref := resolveTargetRef(ctx, resolved.FullsendRef, cfg.UpstreamRef, cfg.UpstreamTag, refResolver)
	if rref.manifestRef == "" || refResolver == nil {
		return nil
	}
	if resolved.Vendor {
		// A vendored install commits the running binary's embedded
		// templates, which always satisfy the contract.
		return nil
	}
	files, err := refResolver.fetchScaffold(ctx,
		rref.manifestRef, rref.ref, resolved.Forge,
		gitlabAgentRunnerTags(cfg.Manifest), gitlabControlRunnerTags(cfg.Manifest), gitlabControlRunnerVariables(cfg.Manifest), false)
	if err != nil {
		// Verify the pinned workflow declares FULLSEND_OPENAI_API_KEY
		// before changing any credentials.
		return fmt.Errorf("fetching pinned %s scaffold to verify %s support (existing credentials were left unchanged): %w",
			resolved.Forge, InferenceAuthOpenAIAPIKey, err)
	}
	return validateOpenAICredentialContract(resolved.Forge, files)
}

// checkEstablishedOpenAICredentialContract covers an established installation
// for which no convergence will refresh scaffold content (neither a manifest
// ref nor a build-time upstream ref): the consumer on the default branch is
// all there is, so a legacy one must be rejected before any credential is
// written rather than left unable to read the new key.
func checkEstablishedOpenAICredentialContract(ctx context.Context, resolved ResolvedConfig, cfg ConvergeConfig, vertexSupplied bool) error {
	if resolved.FullsendRef != "" || cfg.UpstreamRef != "" {
		return nil
	}
	live, err := selectedCredentialContractLive(ctx, resolved, resolved.ForgeConfig.Client, vertexSupplied)
	if err != nil {
		return err
	}
	if live {
		return nil
	}
	consumers := openAIConsumerPath(resolved.Forge)
	if resolved.Forge != ForgeGitLab {
		consumers = strings.Join(append([]string{consumers}, scaffold.PerRepoThinCallerPaths()...), ", ")
	}
	return fmt.Errorf("the installed %s scaffold does not support inference.auth %s: not every credential consumer (%s) references %s and no scaffold ref is configured to refresh it; "+
		"set fullsend_ref (or run a release build) so the scaffold can be upgraded (existing credentials were left unchanged)",
		resolved.Forge, InferenceAuthOpenAIAPIKey, consumers, forge.SecretOpenAIAPIKey)
}

// scaffoldDeliveryPlanned reports whether a scaffold commit is, or in a dry
// run would be, pending. A live run answers from the collected files. A dry
// run returns planned changes as actions, not files, for some collectors
// (repair, preset, managed configuration), so any action that plans work
// counts; this keeps a dry run in step with the real run it previews.
func scaffoldDeliveryPlanned(files []forge.TreeFile, actions []ComponentAction, dryRun bool) bool {
	if len(files) > 0 {
		return true
	}
	if !dryRun {
		return false
	}
	for _, a := range actions {
		switch a.Action {
		case "none", "orphan", "error", ActionAdoptionRequired, ActionSafetyRejected, ActionPending:
		default:
			return true
		}
	}
	return false
}

// githubIncompatibleOpenAIWIFCallers inspects every installed GitHub inference
// credential consumer: the shim workflow and each per-repo thin caller. It
// reports whether the shim is missing or structurally cannot serve openai-wif
// (it does not parse, has no reusable-workflow job, or a calling job denies
// id-token: write, which the callee cannot raise), and lists the installed thin
// callers that cannot. A ref upgrade does not change caller permissions, so
// only the caller itself is inspected here. A thin caller that is not
// installed is not a consumer.
func githubIncompatibleOpenAIWIFCallers(ctx context.Context, resolved ResolvedConfig, client forge.Client) (bool, []string, error) {
	content, _, err := readWorkflowContent(ctx, client, resolved.Owner, resolved.Repo, resolved.ForgeConfig)
	if err != nil {
		return false, nil, fmt.Errorf("reading %s: %w", githubOpenAIConsumerPath, err)
	}
	shimBad := content == nil || !callerGrantsIDToken(content)
	var badCallers []string
	for _, path := range scaffold.PerRepoThinCallerPaths() {
		callerContent, err := client.GetFileContent(ctx, resolved.Owner, resolved.Repo, path)
		if err != nil {
			if forge.IsNotFound(err) {
				continue
			}
			return false, nil, fmt.Errorf("reading %s: %w", path, err)
		}
		if !callerGrantsIDToken(callerContent) {
			badCallers = append(badCallers, path)
		}
	}
	return shimBad, badCallers, nil
}

// withoutLegacyOpenAIConsumer drops the marker-only ref rewrite of every
// installed GitHub inference credential consumer from files when that
// consumer cannot yet use the selected credential: with openai-api-key, one
// that does not reference FULLSEND_OPENAI_API_KEY; with openai-wif, one whose
// calling job cannot obtain an OIDC token. The consumers are the shim
// workflow and each per-repo thin caller such as prioritize.yml, each checked
// independently. A dropped consumer is then repaired in full by
// convergeContentDriftFiles, so the first delivered copy serves the selected
// route. GitLab ref upgrades already rewrite the consumer wholesale, so its
// files are returned unchanged.
func withoutLegacyOpenAIConsumer(ctx context.Context, resolved ResolvedConfig, files []forge.TreeFile) ([]forge.TreeFile, error) {
	if len(files) == 0 || resolved.Forge == ForgeGitLab {
		return files, nil
	}
	var (
		shimLegacy    bool
		legacyCallers []string
	)
	// A mix that selects both OpenAI methods needs consumers that serve
	// both routes, so a consumer either check rejects is dropped.
	if inferenceAuthHas(resolved.InferenceAuth, InferenceAuthOpenAIAPIKey) {
		shim, callers, err := githubLegacyOpenAIConsumers(ctx, resolved, resolved.ForgeConfig.Client)
		if err != nil {
			return nil, err
		}
		shimLegacy = shimLegacy || shim
		legacyCallers = append(legacyCallers, callers...)
	}
	if inferenceAuthHas(resolved.InferenceAuth, InferenceAuthOpenAIWIF) {
		shim, callers, err := githubIncompatibleOpenAIWIFCallers(ctx, resolved, resolved.ForgeConfig.Client)
		if err != nil {
			return nil, err
		}
		shimLegacy = shimLegacy || shim
		for _, c := range callers {
			if !slices.Contains(legacyCallers, c) {
				legacyCallers = append(legacyCallers, c)
			}
		}
	}
	if !shimLegacy && len(legacyCallers) == 0 {
		return files, nil
	}
	kept := make([]forge.TreeFile, 0, len(files))
	for _, f := range files {
		if shimLegacy && slices.Contains(resolved.ForgeConfig.WorkflowPaths, f.Path) {
			continue
		}
		if slices.Contains(legacyCallers, f.Path) {
			continue
		}
		kept = append(kept, f)
	}
	return kept, nil
}

// gitlabFreshInstallDryRunPreflight runs the read-only portion of the
// GitLab-specific fresh-install checks Install performs before writes:
// resolving the effective wrapper, validating the typed pipeline-input
// contract (rejecting an incomplete or legacy one) and the live
// pipeline-variable override restriction, and confirming the root .gitlab-ci.yml would merge cleanly (e.g. no STAGE
// conflict), and confirming the project's push rule would let the
// poll-state branches be created. It performs no writes and never mutates
// project state. A fresh-install dry run that skips these checks can report
// "Would install (new)" for a plan the real installation would reject — see
// the review finding on preview fidelity.
func gitlabFreshInstallDryRunPreflight(ctx context.Context, resolved ResolvedConfig, installCfg InstallConfig) error {
	client := resolved.ForgeConfig.Client
	owner, repo := installCfg.Owner, installCfg.Repo

	files, err := BuildScaffoldFiles(installCfg)
	if err != nil {
		return fmt.Errorf("generating scaffold files: %w", err)
	}

	existing, err := client.GetFileContent(ctx, owner, repo, ".gitlab-ci.yml")
	if err != nil && !forge.IsNotFound(err) {
		return fmt.Errorf("reading existing .gitlab-ci.yml: %w", err)
	}
	wrapper, err := effectiveGitLabWrapper(ctx, client, owner, repo, files)
	if err != nil {
		return fmt.Errorf("reading effective GitLab wrapper: %w", err)
	}

	if err := requireTypedGitLabWrapper(wrapper); err != nil {
		return err
	}
	if err := requireGitLabRestrictionBeforeDelivery(ctx, client, owner, repo); err != nil {
		return err
	}
	if err := requireGitLabPipelineVariableRestriction(ctx, client, owner, repo, true); err != nil {
		return err
	}
	if _, err := mergeGitLabCIWithWrapper(existing, wrapper); err != nil {
		return fmt.Errorf("merging .gitlab-ci.yml: %w", err)
	}
	return requireGitLabPushRuleAllowsPollStateBranches(ctx, client, owner, repo)
}

// convergeVariables checks and repairs variable drift for an installed repo.
func convergeVariables(ctx context.Context,
	resolved ResolvedConfig,
	components []ComponentStatus,
	dryRun bool,
	progress ProgressFunc) []ComponentAction {

	owner, repo := resolved.Owner, resolved.Repo
	client := resolved.ForgeConfig.Client
	repoFullName := owner + "/" + repo
	var actions []ComponentAction

	for _, c := range components {
		if !strings.HasPrefix(c.Name, "var:") {
			continue
		}
		if c.Match {
			actions = append(actions, ComponentAction{
				Component: c.Name,
				Action:    "none",
				Detail:    fmt.Sprintf("%s matches", DriftFieldName(c.Name)),
			})
			continue
		}

		varName := DriftFieldName(c.Name)
		expected := c.Expected
		if expected == "" {
			continue
		}

		// Apply the same disclosure rules to structured output as to the
		// progress message. Omit both fields when values must stay private.
		action := "update"
		if !c.Present {
			action = "add"
		}
		change := ComponentAction{Component: c.Name, Action: action}
		if varName != forge.VarGCPServiceAccount && !c.ActualSensitive {
			if c.Present {
				change.Current = &c.Actual
			}
			change.New = &expected
		}

		if dryRun {
			current, next := c.Actual, expected
			if c.ActualSensitive {
				current, next = redactedVariableValue, redactedVariableValue
			}
			detail := fmt.Sprintf("would %s %s: %s → %s", action, varName, current, next)
			if varName == forge.VarGCPServiceAccount {
				detail = fmt.Sprintf("would %s %s", action, varName)
			}
			change.Detail = detail
			actions = append(actions, change)
			progress(repoFullName, "dry-run", dryRunVariableMessage(varName, c.Present, c.ActualSensitive, c.Actual, expected))
			continue
		}

		// Apply the variable change.
		if err := client.CreateOrUpdateRepoVariable(ctx, owner, repo, varName, expected); err != nil {
			actions = append(actions, ComponentAction{
				Component: c.Name,
				Action:    "error",
				Detail:    fmt.Sprintf("failed to update %s: %v", varName, err),
			})
			continue
		}
		detail := fmt.Sprintf("set %s = %s", varName, expected)
		if varName == forge.VarGCPServiceAccount || c.ActualSensitive {
			detail = fmt.Sprintf("set %s", varName)
		}
		change.Detail = detail
		actions = append(actions, change)
		progress(repoFullName, "sync", fmt.Sprintf("Set variable %s", varName))
	}

	return actions
}

// redactedVariableValue replaces a variable's current and new value in
// dry-run output when the forge reports the stored value as masked or
// file-delivered. The raw value still drives drift comparison; only the
// display is redacted.
const redactedVariableValue = "(redacted)"

// dryRunVariableMessage returns the dry-run progress line for a managed
// repository variable that would change, naming its current and new value
// so a reviewer can see the effect before it is applied. Only variables
// use it: managed variables hold configuration (mint URL, region, review
// client ID, app set) that is already readable on the forge and declared in
// the reviewed configuration. FULLSEND_GCP_SERVICE_ACCOUNT names a cloud
// identity, which dry-run output posted to a PR comment should not expose,
// so it is reported by name only. A stored value the forge reports as
// masked or file-delivered hides both values: an administrator who masked
// the variable expects its value to stay out of logs and PR comments, even
// though the new value also appears in the reviewed configuration.
// Secrets are reported by name only and must never go through this helper.
func dryRunVariableMessage(name string, present bool, currentSensitive bool, current, next string) string {
	action := "update"
	if !present {
		action = "add"
	}
	if name == forge.VarGCPServiceAccount {
		return fmt.Sprintf("Would %s variable %s", action, name)
	}
	if !present {
		return fmt.Sprintf("Would add variable %s: %s", name, next)
	}
	if currentSensitive {
		current, next = redactedVariableValue, redactedVariableValue
	}
	return fmt.Sprintf("Would update variable %s: %s → %s", name, current, next)
}

// convergeSecrets converges the inference secrets for the repo's
// inference.auth. Secrets are write-only (values cannot be read back from
// the forge API), so without supplied inputs convergence only confirms
// presence; validation already rejected repos missing them. Supplied
// inputs replace every secret of the methods they supply; in a mix, the
// secrets of a method without supplied inputs are reused. Removing the
// unselected methods' Fullsend-managed secrets is not done here: Converge
// does it after every convergence step succeeded, so a failed setup keeps
// the old credentials.
func convergeSecrets(ctx context.Context,
	d convergeDiscovery,
	wifProvider string,
	cfg ConvergeConfig,
	progress ProgressFunc) []ComponentAction {

	resolved := d.resolved
	auth := resolved.InferenceAuth
	repoFullName := resolved.Owner + "/" + resolved.Repo
	client := resolved.ForgeConfig.Client
	var actions []ComponentAction

	// FULLSEND_GCP_REGION is probed only when present; establish it with
	// the Vertex credentials (e.g. after switching from openai-api-key), or
	// whenever vertex-wif is selected and the variable is missing (credentials
	// shared as organization secrets supply no inputs), using the effective
	// configuration's region. An existing region is preserved.
	region := inferenceRegionForAuth(auth, resolved.InferenceRegion)
	if region != "" && !d.gcpRegionExists && (d.vertexSupplied || inferenceAuthHas(auth, InferenceAuthVertexWIF)) {
		change := ComponentAction{Component: "var:" + forge.VarGCPRegion, Action: "add", New: &region}
		if cfg.DryRun {
			change.Detail = fmt.Sprintf("would add %s: %s", forge.VarGCPRegion, region)
			progress(repoFullName, "dry-run", dryRunVariableMessage(forge.VarGCPRegion, false, false, "", region))
		} else if err := client.CreateOrUpdateRepoVariable(ctx, resolved.Owner, resolved.Repo, forge.VarGCPRegion, region); err != nil {
			actions = append(actions, ComponentAction{
				Component: "var:" + forge.VarGCPRegion,
				Action:    "error",
				Detail:    fmt.Sprintf("failed to set %s: %v", forge.VarGCPRegion, err),
			})
			return actions
		} else {
			change.Detail = fmt.Sprintf("set %s = %s", forge.VarGCPRegion, region)
			progress(repoFullName, "sync", fmt.Sprintf("Set variable %s", forge.VarGCPRegion))
		}
		actions = append(actions, change)
	}

	if !d.credsSupplied {
		for _, c := range d.components {
			if strings.HasPrefix(c.Name, "secret:") {
				actions = append(actions, ComponentAction{
					Component: c.Name,
					Action:    "none",
					Detail:    fmt.Sprintf("%s exists", DriftFieldName(c.Name)),
				})
			}
		}
		return actions
	}

	if cfg.DryRun {
		actions = append(actions, plannedInferenceSecretActions(d, progress)...)
		return actions
	}

	values := inferenceSecretValues(cfg, auth, wifProvider)
	for _, name := range d.suppliedInferenceSecrets() {
		action := secretWriteAction(d.components, name)
		if err := client.CreateRepoSecret(ctx, resolved.Owner, resolved.Repo, name, values[name]); err != nil {
			actions = append(actions, ComponentAction{
				Component: "secret:" + name,
				Action:    "error",
				Detail:    fmt.Sprintf("failed to set %s: %s", name, redactSecretValues(err.Error(), values)),
			})
			continue
		}
		actions = append(actions, ComponentAction{
			Component: "secret:" + name,
			Action:    action,
			Detail:    fmt.Sprintf("set %s", name),
		})
		progress(repoFullName, "sync", fmt.Sprintf("Set secret %s", name))
	}
	return actions
}

// secretWriteAction returns "update" when the secret already exists and
// "add" otherwise.
func secretWriteAction(components []ComponentStatus, name string) string {
	if hasComponent(components, "secret:"+name) {
		return "update"
	}
	return "add"
}

// plannedInferenceSecretActions reports the inference secret writes a dry
// run would perform. Only names are reported, never values.
func plannedInferenceSecretActions(d convergeDiscovery, progress ProgressFunc) []ComponentAction {
	if !d.credsSupplied {
		return nil
	}
	repoFullName := d.resolved.Owner + "/" + d.resolved.Repo
	var actions []ComponentAction
	for _, name := range d.suppliedInferenceSecrets() {
		action := secretWriteAction(d.components, name)
		actions = append(actions, ComponentAction{
			Component: "secret:" + name,
			Action:    action,
			Detail:    fmt.Sprintf("would %s %s", action, name),
		})
		progress(repoFullName, "dry-run", fmt.Sprintf("Would %s secret %s", action, name))
	}
	return actions
}

// convergeSchedules checks for missing or inactive pipeline schedules on
// GitLab repos and creates or reactivates them. This repairs the gap
// where a partial install committed scaffold and variables but failed
// before schedule creation, and the gap where a required schedule exists
// but was disabled. Reactivating a disabled-but-present schedule is
// opt-in via reactivate (see ConvergeConfig.ReactivateSchedules):
// operators running off-system polling intentionally disable these
// schedules, so by default a disabled schedule is only reported as
// drift, not silently re-enabled.
// scheduleErrorActions builds a uniform "error" ComponentAction for each
// named schedule component, used when a check that gates all pending
// schedule mutations (the effective dispatch transport, or the
// pipeline-variable override restriction) fails before any of them run.
func scheduleErrorActions(names []string, detail string) []ComponentAction {
	actions := make([]ComponentAction, 0, len(names))
	for _, name := range names {
		actions = append(actions, ComponentAction{
			Component: name,
			Action:    "error",
			Detail:    detail,
		})
	}
	return actions
}

// scheduleDeferredActions builds a uniform "none" ComponentAction for each
// named schedule component, used when compatible templates have not yet
// landed on the default branch. This is a benign, expected wait state —
// not a failure — so it must not surface as an "error" action: convergeRepo
// treats any "error" action as a reason to bail out before collecting or
// committing scaffold file changes, which would otherwise repair the very
// templates this deferral is waiting on. Mirrors the "none" action already
// used above for a disabled schedule that is intentionally left untouched.
func scheduleDeferredActions(names []string, detail string) []ComponentAction {
	actions := make([]ComponentAction, 0, len(names))
	for _, name := range names {
		actions = append(actions, ComponentAction{
			Component: name,
			Action:    "none",
			Detail:    detail,
		})
	}
	return actions
}

func convergeSchedules(ctx context.Context,
	resolved ResolvedConfig,
	components []ComponentStatus,
	dryRun bool,
	reactivate bool,
	progress ProgressFunc) []ComponentAction {

	var actions []ComponentAction

	owner, repo := resolved.Owner, resolved.Repo
	repoFullName := owner + "/" + repo

	var missingSchedules []string
	var inactiveSchedules []string
	for _, c := range components {
		if !strings.HasPrefix(c.Name, "schedule:") {
			continue
		}
		if c.Match {
			actions = append(actions, ComponentAction{
				Component: c.Name,
				Action:    "none",
				Detail:    fmt.Sprintf("%s exists", DriftFieldName(c.Name)),
			})
			continue
		}
		if c.Present {
			inactiveSchedules = append(inactiveSchedules, c.Name)
			continue
		}
		missingSchedules = append(missingSchedules, c.Name)
	}

	if !reactivate {
		for _, name := range inactiveSchedules {
			actions = append(actions, ComponentAction{
				Component: name,
				Action:    "none",
				Detail:    fmt.Sprintf("%s is disabled; not reactivating (pass --reactivate-schedules to repair)", DriftFieldName(name)),
			})
			progress(repoFullName, "warning",
				fmt.Sprintf("Schedule %s is disabled (not reactivating; pass --reactivate-schedules to repair)", DriftFieldName(name)))
		}
		inactiveSchedules = nil
	}

	if len(missingSchedules) == 0 && len(inactiveSchedules) == 0 {
		return actions
	}

	client := resolved.ForgeConfig.Client

	if dryRun {
		for _, name := range inactiveSchedules {
			actions = append(actions, ComponentAction{
				Component: name,
				Action:    "update",
				Detail:    fmt.Sprintf("would activate %s", DriftFieldName(name)),
			})
		}
		for _, name := range missingSchedules {
			actions = append(actions, ComponentAction{
				Component: name,
				Action:    "add",
				Detail:    fmt.Sprintf("would add %s", DriftFieldName(name)),
			})
		}
		progress(repoFullName, "dry-run",
			fmt.Sprintf("Would repair %d pipeline schedule(s)", len(missingSchedules)+len(inactiveSchedules)))
		return actions
	}

	// The installed wrapper must be on the typed pipeline-input contract;
	// a legacy variable-based or otherwise incompatible wrapper defers
	// schedule mutations until a scaffold repair lands. Checked once per
	// call against the currently effective wrapper — not any scaffold
	// queued by this same convergence run, which hasn't committed yet.
	// Checked before either mutation below (reactivating or creating),
	// not just before creating: both actions resume scheduled polling, and
	// resuming it ahead of the required pipeline-variable override
	// restriction would let credential-bearing polling run under a weaker
	// policy with no rollback once convergeGitLabRootCIFiles reports the
	// restriction error later in this same convergence pass — see the
	// review finding on this ordering.
	//
	// A typed wrapper alone is not sufficient evidence that scheduled
	// polling is actually safe to resume: the root .gitlab-ci.yml may not
	// yet declare/forward the dispatch-input contract, or a sibling agent
	// or poll template repair may still be unmerged, leaving the legacy
	// template's event-based polling in place. Gate typed schedule
	// creation and reactivation on the same committed-template readiness
	// checks ActivateGitLabTypedDispatch uses before activation, so a
	// missing schedule can't start (or a disabled one resume) polling
	// under a stale template ahead of compatible scaffold delivery.
	typed, typedErr := GitLabUsesTypedDispatch(ctx, client, owner, repo)
	if errors.Is(typedErr, errGitLabIncompatibleWrapper) {
		// The installed wrapper's content is incompatible; a scaffold
		// repair (collected by convergeRepo only when no action is an
		// "error") is what fixes it. Defer schedule mutations instead of
		// failing, so the repair can land. API/read failures below stay
		// hard errors.
		detail := fmt.Sprintf("deferring pipeline schedule creation/reactivation until the installed GitLab wrapper is repaired: %v", typedErr)
		return append(actions, scheduleDeferredActions(append(append([]string{}, inactiveSchedules...), missingSchedules...), detail)...)
	}
	if typedErr != nil {
		detail := fmt.Sprintf("checking effective GitLab dispatch transport for schedule creation: %v", typedErr)
		return append(actions, scheduleErrorActions(append(append([]string{}, inactiveSchedules...), missingSchedules...), detail)...)
	}
	if typed {
		rootReady, rootErr := gitlabRootDeclaresDispatchInputs(ctx, client, owner, repo)
		if rootErr != nil {
			detail := fmt.Sprintf("checking committed GitLab root CI input contract for schedule creation: %v", rootErr)
			return append(actions, scheduleErrorActions(append(append([]string{}, inactiveSchedules...), missingSchedules...), detail)...)
		}
		if !rootReady {
			detail := "deferring pipeline schedule creation/reactivation until the root .gitlab-ci.yml declares and forwards the pipeline-input contract"
			return append(actions, scheduleDeferredActions(append(append([]string{}, inactiveSchedules...), missingSchedules...), detail)...)
		}
		landed, landedErr := gitlabPollAndAgentTemplatesLanded(ctx, client, owner, repo)
		if landedErr != nil {
			detail := fmt.Sprintf("checking committed GitLab agent/poll templates for schedule creation: %v", landedErr)
			return append(actions, scheduleErrorActions(append(append([]string{}, inactiveSchedules...), missingSchedules...), detail)...)
		}
		if !landed {
			detail := "deferring pipeline schedule creation/reactivation until compatible agent and poll templates land"
			return append(actions, scheduleDeferredActions(append(append([]string{}, inactiveSchedules...), missingSchedules...), detail)...)
		}
		if err := requireGitLabRestrictionBeforeDelivery(ctx, client, owner, repo); err != nil {
			detail := fmt.Sprintf("refusing to create or reactivate pipeline schedules before the GitLab pipeline-variable override restriction is established: %v", err)
			return append(actions, scheduleErrorActions(append(append([]string{}, inactiveSchedules...), missingSchedules...), detail)...)
		}
	}

	if len(inactiveSchedules) > 0 {
		actions = append(actions, activatePipelineSchedules(
			ctx, client, owner, repo, repoFullName, inactiveSchedules, progress)...)
	}

	if len(missingSchedules) == 0 {
		return actions
	}

	// Need the default branch for the schedule ref.
	repoInfo, err := client.GetRepo(ctx, owner, repo)
	if err != nil {
		for _, name := range missingSchedules {
			actions = append(actions, ComponentAction{
				Component: name,
				Action:    "error",
				Detail:    fmt.Sprintf("failed to get repo info for schedule creation: %v", err),
			})
		}
		return actions
	}
	defaultBranch := repoInfo.DefaultBranch
	if defaultBranch == "" {
		defaultBranch = "main"
	}

	for _, name := range missingSchedules {
		spec := scheduleSpecByComponent(name)
		if spec == nil {
			actions = append(actions, ComponentAction{
				Component: name,
				Action:    "error",
				Detail:    fmt.Sprintf("unrecognized schedule component %s", DriftFieldName(name)),
			})
			continue
		}

		_, createErr := client.CreatePipelineSchedule(
			ctx, owner, repo, defaultBranch, spec.Description, spec.ForRepo(owner, repo).Cron, spec.Variables)
		if createErr != nil {
			actions = append(actions, ComponentAction{
				Component: name,
				Action:    "error",
				Detail:    fmt.Sprintf("failed to create %s: %v", DriftFieldName(name), createErr),
			})
			continue
		}
		actions = append(actions, ComponentAction{
			Component: name,
			Action:    "add",
			Detail:    fmt.Sprintf("created %s", DriftFieldName(name)),
		})
		progress(repoFullName, "sync",
			fmt.Sprintf("Created pipeline schedule %s", DriftFieldName(name)))
	}

	return actions
}

// recordedTriggerScheduleOwner reports whether the schedule belongs to an
// account generation in the validated trigger-account ledger.
// A forbidden update is delegated only when GitLab reports that the owner is
// one of the recorded trigger-account generations. Unknown or human owners
// retain the update error.
func recordedTriggerScheduleOwner(ctx context.Context, client forge.Client, owner, repo string, scheduleOwnerID int64) bool {
	if scheduleOwnerID <= 0 {
		return false
	}
	raw, exists, err := client.GetRepoVariable(ctx, owner, repo, forge.VarGitLabTriggerAccount)
	if err != nil || !exists {
		return false
	}
	state, err := decodeGitLabTriggerAccountState(raw)
	if err != nil {
		return false
	}
	if int64(state.AccountID) == scheduleOwnerID {
		return true
	}
	for _, retired := range state.Retired {
		if int64(retired.AccountID) == scheduleOwnerID {
			return true
		}
	}
	return false
}

// activatePipelineSchedules reactivates existing GitLab pipeline schedules
// that match the given component names but are currently disabled.
func activatePipelineSchedules(ctx context.Context, client forge.Client,
	owner, repo, repoFullName string, inactiveSchedules []string,
	progress ProgressFunc) []ComponentAction {

	var actions []ComponentAction
	schedules, listErr := client.ListPipelineSchedules(ctx, owner, repo)
	if listErr != nil {
		for _, name := range inactiveSchedules {
			actions = append(actions, ComponentAction{
				Component: name,
				Action:    "error",
				Detail:    fmt.Sprintf("failed to list schedules for activation: %v", listErr),
			})
		}
		return actions
	}

	for _, name := range inactiveSchedules {
		spec := scheduleSpecByComponent(name)
		if spec == nil {
			actions = append(actions, ComponentAction{
				Component: name,
				Action:    "error",
				Detail:    fmt.Sprintf("unrecognized schedule component %s", DriftFieldName(name)),
			})
			continue
		}

		foundInactive := false
		var activateErr error
		forbidden := false
		for _, s := range schedules {
			if s.Description != spec.Description || s.Active {
				continue
			}
			foundInactive = true
			if err := client.UpdatePipelineSchedule(ctx, owner, repo, s.ID, true); err != nil {
				if forge.IsForbidden(err) {
					if recordedTriggerScheduleOwner(ctx, client, owner, repo, s.OwnerID) {
						// The following trigger-account stage reactivates this
						// recorded account generation's schedule.
						forbidden = true
						continue
					}
				}
				activateErr = err
				break
			}
		}
		if activateErr == nil && forbidden {
			actions = append(actions, ComponentAction{
				Component: name,
				Action:    "none",
				Detail:    fmt.Sprintf("%s is owned by the recorded GitLab trigger account and will be reactivated by the trigger-account stage", DriftFieldName(name)),
			})
			continue
		}
		if !foundInactive {
			actions = append(actions, ComponentAction{
				Component: name,
				Action:    "error",
				Detail:    fmt.Sprintf("inactive %s not found on re-list", DriftFieldName(name)),
			})
			continue
		}
		if activateErr != nil {
			actions = append(actions, ComponentAction{
				Component: name,
				Action:    "error",
				Detail:    fmt.Sprintf("failed to activate %s: %v", DriftFieldName(name), activateErr),
			})
			continue
		}
		actions = append(actions, ComponentAction{
			Component: name,
			Action:    "update",
			Detail:    fmt.Sprintf("activated %s", DriftFieldName(name)),
		})
		progress(repoFullName, "sync",
			fmt.Sprintf("Activated pipeline schedule %s", DriftFieldName(name)))
	}
	return actions
}

// convergeGitLabRootCIFiles backfills entries a newer fullsend version
// requires in an already-enrolled GitLab repo's root .gitlab-ci.yml but
// that an older enrollment never received (the CI_DEBUG_TRACE
// deny-before-admit rule added by ADR 0125, and the typed pipeline-input
// contract). The root file is user-owned and is otherwise only touched by
// the install merge path (fresh installs, or installs onto a repo
// HasFullsendEntries judges incompletely migrated) and the uninstall
// unmerge path (teardown) — neither runs during upgrade/converge, so
// without this step a missing entry would never be added.
// MergeMissingGitLabDebugTraceRule only rewrites the file when it can
// prove fullsend owns the workflow block (see
// gitlabCIWorkflowIsFullsendOwned), so merge-path enrollments without the
// fullsend workflow.name are intentionally left for manual repair rather
// than risking a user's own configuration. It does not commit — the
// caller batches all scaffold file changes into a single atomic commit.
func convergeGitLabRootCIFiles(ctx context.Context,
	resolved ResolvedConfig,
	cfg ConvergeConfig,
	progress ProgressFunc, pending []forge.TreeFile) ([]forge.TreeFile, []ComponentAction) {

	var actions []ComponentAction
	if resolved.Forge != ForgeGitLab {
		return nil, actions
	}

	owner, repo := resolved.Owner, resolved.Repo
	client := resolved.ForgeConfig.Client
	repoFullName := owner + "/" + repo

	existing, err := client.GetFileContent(ctx, owner, repo, ".gitlab-ci.yml")
	if err != nil && !forge.IsNotFound(err) {
		actions = append(actions, ComponentAction{
			Component: "gitlab-ci-rules",
			Action:    "error",
			Detail:    fmt.Sprintf("error reading .gitlab-ci.yml: %v", err),
		})
		return nil, actions
	}

	content := existing
	changed := false
	wrapper, wrapperErr := effectiveGitLabWrapper(ctx, client, owner, repo, pending)
	if wrapperErr != nil {
		return nil, []ComponentAction{{Component: "gitlab-ci-inputs", Action: "error",
			Detail: fmt.Sprintf("error reading effective GitLab wrapper: %v", wrapperErr)}}
	}

	merged, debugTraceRuleAdded, mergeErr := MergeMissingGitLabDebugTraceRule(content)
	if mergeErr != nil {
		actions = append(actions, ComponentAction{
			Component: "gitlab-ci-rules",
			Action:    "error",
			Detail:    fmt.Sprintf("error checking .gitlab-ci.yml for missing CI_DEBUG_TRACE workflow rule: %v", mergeErr),
		})
		return nil, actions
	}
	if debugTraceRuleAdded {
		content = merged
		changed = true
		if cfg.DryRun {
			actions = append(actions, ComponentAction{
				Component: "gitlab-ci-rules",
				Action:    "update",
				Detail:    "would add missing CI_DEBUG_TRACE deny-before-admit workflow rule to .gitlab-ci.yml",
			})
			progress(repoFullName, "dry-run", "Would add missing CI_DEBUG_TRACE deny-before-admit workflow rule to .gitlab-ci.yml")
		} else {
			actions = append(actions, ComponentAction{
				Component: "gitlab-ci-rules",
				Action:    "update",
				Detail:    "added missing CI_DEBUG_TRACE deny-before-admit workflow rule to .gitlab-ci.yml",
			})
			progress(repoFullName, "repair", "Adding missing CI_DEBUG_TRACE deny-before-admit workflow rule to .gitlab-ci.yml")
		}
	}

	// Dispatch now uses typed pipeline inputs. Existing installations were
	// merged from the user's root file rather than the embedded root
	// scaffold, so converge the root contract before an upgraded poller can
	// create an inputs-only pipeline.
	if gitlabWrapperHasDispatchInputs(wrapper) {
		if err := validateGitLabTypedContract(wrapper); err != nil {
			return nil, append(actions, ComponentAction{Component: "gitlab-ci-inputs", Action: "error", Detail: err.Error()})
		}
		if err := requireGitLabRestrictionBeforeDelivery(ctx, client, owner, repo); err != nil {
			return nil, append(actions, ComponentAction{Component: "gitlab-ci-inputs", Action: "error", Detail: err.Error()})
		}
		// Validate only — never mutate — here. The wrapper checked above
		// may still be queued in pending rather than already committed
		// (see effectiveGitLabWrapper), so changing the project
		// restriction at this point can activate typed dispatch before
		// compatible templates actually reach the protected default
		// branch. The real activation runs from convergeRepo only after
		// commitScaffold succeeds, re-checking the now-committed wrapper.
		if err := requireGitLabPipelineVariableRestriction(ctx, client, owner, repo, true); err != nil {
			return nil, append(actions, ComponentAction{Component: "gitlab-ci-inputs", Action: "error", Detail: err.Error()})
		}
		migrated, mergeErr := mergeGitLabCIWithWrapper(content, wrapper)
		if mergeErr != nil {
			actions = append(actions, ComponentAction{
				Component: "gitlab-ci-inputs",
				Action:    "error",
				Detail:    fmt.Sprintf("error migrating .gitlab-ci.yml to the pipeline-input contract: %v", mergeErr),
			})
			return nil, actions
		}
		if !bytes.Equal(migrated, content) {
			content = migrated
			changed = true
			detail := "migrated .gitlab-ci.yml to the typed pipeline-input contract"
			progressText, progressAction := "Migrating .gitlab-ci.yml to the typed pipeline-input contract", "repair"
			if cfg.DryRun {
				detail = "would migrate .gitlab-ci.yml to the typed pipeline-input contract"
				progressText, progressAction = "Would migrate .gitlab-ci.yml to the typed pipeline-input contract", "dry-run"
			}
			actions = append(actions, ComponentAction{Component: "gitlab-ci-inputs", Action: "update", Detail: detail})
			progress(repoFullName, progressAction, progressText)
		}
	} else if wrapper != nil {
		// An incomplete or legacy variable-based wrapper (e.g. from a
		// fullsend_ref pinned before typed dispatch) is not supported.
		return nil, append(actions, ComponentAction{Component: "gitlab-ci-inputs", Action: "error", Detail: requireTypedGitLabWrapper(wrapper).Error()})
	}

	if !changed {
		return nil, actions
	}
	if cfg.DryRun {
		return nil, actions
	}

	return []forge.TreeFile{{
		Path:    ".gitlab-ci.yml",
		Content: content,
		Mode:    "100644",
	}}, actions
}

// convergeRefFiles checks for ref drift and returns the scaffold files
// needed to upgrade the workflow ref. It does not commit — the caller
// batches all scaffold file changes into a single atomic commit.
func convergeRefFiles(ctx context.Context,
	resolved ResolvedConfig,
	cfg ConvergeConfig,
	resolver *RefResolver,
	progress ProgressFunc) ([]forge.TreeFile, []ComponentAction) {

	owner := resolved.Owner
	repo := resolved.Repo
	client := resolved.ForgeConfig.Client
	fc := resolved.ForgeConfig
	repoFullName := owner + "/" + repo
	var actions []ComponentAction

	targetRef := resolved.FullsendRef
	if targetRef == "" {
		return nil, actions
	}
	if !IsValidRef(targetRef) {
		actions = append(actions, ComponentAction{
			Component: "ref",
			Action:    "error",
			Detail:    fmt.Sprintf("ref %q contains invalid characters", targetRef),
		})
		return nil, actions
	}

	content, workflowPath, readErr := readWorkflowContent(ctx, client, owner, repo, fc)
	if readErr != nil {
		actions = append(actions, ComponentAction{
			Component: "ref",
			Action:    "error",
			Detail:    fmt.Sprintf("error reading workflow: %v", readErr),
		})
		return nil, actions
	}
	if content == nil {
		return nil, actions
	}

	currentRef := extractWorkflowRef(content, fc)

	// Semver downgrade check.
	if !cfg.Force && isSemver(currentRef) && isSemver(targetRef) {
		if compareSemver(currentRef, targetRef) > 0 {
			actions = append(actions, ComponentAction{
				Component: "ref",
				Action:    "none",
				Detail:    fmt.Sprintf("%s → %s is a downgrade (use --force to allow)", currentRef, targetRef),
			})
			return nil, actions
		}
	}

	// SHA downgrade check.
	if !cfg.Force && resolver != nil && (isSHARef(currentRef) || isSHARef(targetRef)) {
		currentSHA := currentRef
		targetSHA := targetRef
		if !isSHARef(currentSHA) {
			currentSHA = resolver.Resolve(ctx, currentSHA)
		}
		if !isSHARef(targetSHA) {
			targetSHA = resolver.Resolve(ctx, targetSHA)
		}
		if isSHARef(currentSHA) && isSHARef(targetSHA) && currentSHA != targetSHA {
			isAnc, ancErr := resolver.IsAncestor(ctx, targetSHA, currentSHA)
			if ancErr != nil {
				progress(repoFullName, "warning", fmt.Sprintf("ancestry check failed for %s → %s: %v; proceeding with upgrade", currentRef, targetRef, ancErr))
			}
			if ancErr == nil && isAnc {
				actions = append(actions, ComponentAction{
					Component: "ref",
					Action:    "none",
					Detail:    fmt.Sprintf("%s → %s is a downgrade (use --force to allow)", currentRef, targetRef),
				})
				return nil, actions
			}
		}
	}

	// A targetRef matching the running release's own upstream ref/tag is
	// the generated release-default baseline (see resolveTargetRef's doc
	// comment and the matching guard in convergeRepo), not an explicit
	// pin to a different release. Its installed/rendered ref and tag
	// annotation must render as exactly cfg.UpstreamRef/cfg.UpstreamTag —
	// not whatever the generic SHA-resolution logic below would produce
	// from targetRef alone — so the marker comparison against the
	// previously installed content stays idempotent across repeated
	// convergence runs even when UpstreamRef (e.g. a release SHA) and
	// UpstreamTag (its distinct version tag) differ. Applied in both the
	// dry-run and real paths, and reused by the GitLab template-rendering
	// decision below.
	// Only on the canonical workflow repository: a configured fork's tag
	// of the same name is an explicit pin resolved against the fork.
	isExplicitPin := !matchesRunningRelease(resolved.FullsendRepo, targetRef, cfg.UpstreamRef, cfg.UpstreamTag)

	// DryRun path.
	if cfg.DryRun {
		dryRef := targetRef
		dryTag := ""
		if !isExplicitPin {
			dryRef, dryTag = matchingReleaseRefTag(targetRef, cfg.UpstreamRef, cfg.UpstreamTag)
		} else if !isSHARef(targetRef) && isSHARef(currentRef) && isSemver(targetRef) {
			// Only resolve to SHA for semver tags. Branch refs are used
			// directly to match resolveTargetRef and avoid non-idempotent
			// SHA pinning. See #6553.
			if resolver != nil {
				if sha := resolver.Resolve(ctx, targetRef); sha != "" && sha != targetRef {
					dryRef = sha
					dryTag = targetRef
				}
			}
			if dryTag == "" && (resolved.Forge == ForgeGitHub || resolved.Forge == "") {
				upOwner, upRepo := upstreamOwnerRepo(resolved.FullsendRepo)
				sha, getRefErr := client.GetRef(ctx, upOwner, upRepo, "tags/"+targetRef)
				if getRefErr != nil {
					actions = append(actions, ComponentAction{
						Component: "ref",
						Action:    "error",
						Detail:    fmt.Sprintf("error resolving ref %s to SHA: %v", targetRef, getRefErr),
					})
					return nil, actions
				}
				if sha != "" {
					dryRef = sha
					dryTag = targetRef
				}
			}
		}
		_, changed := replaceShimRef(content, dryRef, dryTag, fc, resolved.Forge)
		if !changed && (resolved.Forge == ForgeGitHub || resolved.Forge == "") {
			for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
				tcContent, tcErr := client.GetFileContent(ctx, owner, repo, tcPath)
				if tcErr != nil {
					if forge.IsNotFound(tcErr) {
						continue
					}
					actions = append(actions, ComponentAction{
						Component: "ref",
						Action:    "error",
						Detail:    fmt.Sprintf("error reading thin caller %s: %v", tcPath, tcErr),
					})
					continue
				}
				_, tcChanged := replaceShimRef(tcContent, dryRef, dryTag, fc, resolved.Forge)
				if tcChanged {
					changed = true
					break
				}
			}
		}
		if !changed {
			actions = append(actions, ComponentAction{
				Component: "ref",
				Action:    "none",
				Detail:    skipReasonForNoChange(currentRef, targetRef),
			})
			return nil, actions
		}
		actions = append(actions, ComponentAction{
			Component: "ref",
			Action:    "upgrade",
			Detail:    fmt.Sprintf("would upgrade %s → %s", currentRef, targetRef),
		})
		progress(repoFullName, "dry-run", fmt.Sprintf("Would upgrade %s → %s", currentRef, targetRef))
		return nil, actions
	}

	// Determine new ref based on pinning style.
	//
	// SHA pinning is preserved only for semver tag targets (e.g.
	// v1.0.0 → v2.0.0). For branch targets like "main", the branch
	// ref is written directly — resolving a branch to its HEAD SHA
	// makes the write non-idempotent because each convergence commit
	// shifts the branch HEAD. See #6553.
	var newRef, newTag string
	if !isExplicitPin {
		newRef, newTag = matchingReleaseRefTag(targetRef, cfg.UpstreamRef, cfg.UpstreamTag)
	} else if isSHARef(targetRef) {
		newRef = targetRef
	} else if isSHARef(currentRef) && isSemver(targetRef) {
		var sha string
		if resolver != nil {
			sha = resolver.Resolve(ctx, targetRef)
		}
		if sha != "" && sha != targetRef {
			newRef, newTag = sha, targetRef
		} else if resolved.Forge == ForgeGitHub || resolved.Forge == "" {
			upOwner, upRepo := upstreamOwnerRepo(resolved.FullsendRepo)
			sha, err := client.GetRef(ctx, upOwner, upRepo, "tags/"+targetRef)
			if err != nil {
				actions = append(actions, ComponentAction{
					Component: "ref",
					Action:    "error",
					Detail:    fmt.Sprintf("error resolving ref %s to SHA: %v", targetRef, err),
				})
				return nil, actions
			}
			newRef, newTag = sha, targetRef
		} else {
			progress(repoFullName, "warning",
				fmt.Sprintf("Cannot preserve SHA pinning on %s forge; writing %s as tag ref", resolved.Forge, targetRef))
			newRef = targetRef
		}
	} else {
		newRef = targetRef
	}

	var newContent []byte
	var changed bool
	newContent, changed = replaceShimRef(content, newRef, newTag, fc, resolved.Forge)

	var files []forge.TreeFile
	// GitLab CI templates are rewritten wholesale on ref change
	// (pipeline wrapper, agent, poll, helper scripts). replaceShimRef
	// only rewrites the version-marker line, so skip the marker-only
	// rewrite here.
	if changed && resolved.Forge != ForgeGitLab {
		files = append(files, forge.TreeFile{
			Path:    workflowPath,
			Content: newContent,
			Mode:    "100644",
		})
	}

	// GitLab CI templates — include only when the ref changed.
	// Unchanged-ref structural drift is repaired by convergeContentDriftFiles.
	if changed && resolved.Forge == ForgeGitLab {
		// A release-default targetRef (!isExplicitPin, computed above)
		// already has newRef/newTag normalized to
		// cfg.UpstreamRef/cfg.UpstreamTag. Its embedded templates already
		// match the running binary, so render them directly instead of
		// fetching remotely — a failed remote template read must not
		// abort an upgrade that the embedded templates already satisfy.
		templateRef, templateTag := newRef, newTag
		templateFiles, tplErr := collectGitLabUpgradeTemplates(
			gitlabAgentRunnerTags(cfg.Manifest), gitlabControlRunnerTags(cfg.Manifest), gitlabControlRunnerVariables(cfg.Manifest), templateRef, templateTag,
		)
		if resolver != nil && !resolved.Vendor && isExplicitPin {
			remote, remoteErr := resolver.fetchScaffold(ctx, targetRef, newRef, ForgeGitLab,
				gitlabAgentRunnerTags(cfg.Manifest), gitlabControlRunnerTags(cfg.Manifest), gitlabControlRunnerVariables(cfg.Manifest), false)
			if remoteErr != nil {
				return nil, []ComponentAction{{Component: "ref", Action: "error",
					Detail: fmt.Sprintf("fetching pinned GitLab scaffold: %v", remoteErr)}}
			}
			templateFiles = nil
			for _, file := range remote {
				templateFiles = append(templateFiles, forge.TreeFile{Path: file.Path, Content: file.Content, Mode: file.Mode})
			}
		}
		if tplErr == nil {
			templateFiles, tplErr = applyGitLabExistingWIFTemplates(templateFiles, resolved.DeclaredWIFAudience, resolved.DeclaredServiceAccount)
		}
		if tplErr != nil {
			actions = append(actions, ComponentAction{
				Component: "ref",
				Action:    "error",
				Detail:    fmt.Sprintf("error collecting GitLab CI templates: %v", tplErr),
			})
			return nil, actions
		}
		files = append(files, templateFiles...)
	}

	// Thin caller ref updates (GitHub).
	if resolved.Forge == ForgeGitHub || resolved.Forge == "" {
		for _, tcPath := range scaffold.PerRepoThinCallerPaths() {
			tcContent, tcErr := client.GetFileContent(ctx, owner, repo, tcPath)
			if tcErr != nil {
				if forge.IsNotFound(tcErr) {
					continue
				}
				actions = append(actions, ComponentAction{
					Component: "ref",
					Action:    "error",
					Detail:    fmt.Sprintf("error reading thin caller %s: %v", tcPath, tcErr),
				})
				continue
			}
			tcNew, tcChanged := replaceShimRef(tcContent, newRef, newTag, fc, resolved.Forge)
			if tcChanged {
				files = append(files, forge.TreeFile{
					Path:    tcPath,
					Content: tcNew,
					Mode:    "100644",
				})
			}
		}
	}

	if len(files) == 0 {
		actions = append(actions, ComponentAction{
			Component: "ref",
			Action:    "none",
			Detail:    skipReasonForNoChange(currentRef, targetRef),
		})
		return nil, actions
	}

	progress(repoFullName, "upgrade", fmt.Sprintf("Upgrading %s → %s", currentRef, targetRef))
	actions = append(actions, ComponentAction{
		Component: "ref",
		Action:    "upgrade",
		Detail:    fmt.Sprintf("upgraded %s → %s", currentRef, targetRef),
	})
	return files, actions
}

// convergeScaffoldFiles returns the scaffold files needed to repair
// missing components (workflow file, thin callers). It does not commit —
// the caller batches all scaffold file changes into a single atomic commit.
func convergeScaffoldFiles(ctx context.Context,
	d convergeDiscovery,
	resolved ResolvedConfig,
	cfg ConvergeConfig,
	refResolver *RefResolver,
	progress ProgressFunc) ([]forge.TreeFile, []ComponentAction) {

	repoFullName := resolved.Owner + "/" + resolved.Repo
	var actions []ComponentAction

	var missingComponents []string
	for _, c := range d.components {
		if c.Match {
			continue
		}
		if c.Name == "workflow" || strings.HasPrefix(c.Name, "thin-caller:") || strings.HasPrefix(c.Name, "scaffold:") {
			field := DriftFieldName(c.Name)
			if !c.Present {
				missingComponents = append(missingComponents, field)
			}
		}
	}

	if len(missingComponents) == 0 {
		return nil, actions
	}

	if cfg.DryRun {
		for _, mc := range missingComponents {
			actions = append(actions, ComponentAction{
				Component: mc,
				Action:    "add",
				Detail:    fmt.Sprintf("would add %s", mc),
			})
		}
		progress(repoFullName, "dry-run", fmt.Sprintf("Would repair: %s", strings.Join(missingComponents, ", ")))
		return nil, actions
	}

	rref := resolveTargetRef(ctx, resolved.FullsendRef, cfg.UpstreamRef, cfg.UpstreamTag, refResolver)
	ref, tag, manifestRef := rref.ref, rref.tag, rref.manifestRef

	repairVendor := resolved.Vendor

	installCfg := InstallConfig{
		Owner:                  resolved.Owner,
		Repo:                   resolved.Repo,
		Forge:                  resolved.Forge,
		Roles:                  config.PerRepoDefaultRoles(),
		MintURL:                resolved.MintURL,
		UpstreamRef:            ref,
		UpstreamTag:            tag,
		UpstreamRepo:           resolved.FullsendRepo,
		AgentRunnerTags:        gitlabAgentRunnerTags(cfg.Manifest),
		ControlRunnerTags:      gitlabControlRunnerTags(cfg.Manifest),
		ControlRunnerVariables: gitlabControlRunnerVariables(cfg.Manifest),
		Runtime:                resolved.Runtime,
		VendorBinary:           repairVendor,
	}

	if err := installCfg.loadPinnedScaffold(ctx, refResolver, manifestRef); err != nil {
		return nil, []ComponentAction{{Component: "scaffold", Action: "error", Detail: err.Error()}}
	}

	allFiles, buildErr := BuildScaffoldFiles(installCfg)
	if buildErr != nil {
		actions = append(actions, ComponentAction{
			Component: "scaffold",
			Action:    "error",
			Detail:    fmt.Sprintf("failed to build scaffold files: %v", buildErr),
		})
		return nil, actions
	}

	missingSet := make(map[string]bool)
	for _, mc := range missingComponents {
		missingSet[mc] = true
	}

	var repairFiles []forge.TreeFile
	for _, f := range allFiles {
		if missingSet[f.Path] {
			repairFiles = append(repairFiles, f)
			continue
		}
		if missingSet["workflow"] {
			// When workflow is missing, also include the workflow file,
			// config.yaml (unmanaged only), and GitLab auxiliary CI
			// templates — they are part of the scaffold and won't
			// self-heal otherwise. Config-managed config.yaml is
			// rewritten by convergeManagedConfigFiles instead.
			if slices.Contains(resolved.ForgeConfig.WorkflowPaths, f.Path) ||
				(f.Path == preset.OverlayPath && !resolved.ConfigManaged) {
				repairFiles = append(repairFiles, f)
			}
		}
	}
	// GitLab auxiliary CI templates (agent, poll) are not in
	// BuildScaffoldFiles output — add them via the upgrade template
	// collector when repairing a missing workflow.
	if missingSet["workflow"] && resolved.Forge == ForgeGitLab {
		templateRef := rref.tag
		if templateRef == "" {
			templateRef = rref.ref
		}
		templateFiles, tplErr := collectGitLabUpgradeTemplates(
			gitlabAgentRunnerTags(cfg.Manifest), gitlabControlRunnerTags(cfg.Manifest), gitlabControlRunnerVariables(cfg.Manifest), templateRef, "",
		)
		if tplErr == nil {
			templateFiles, tplErr = applyGitLabExistingWIFTemplates(templateFiles, resolved.DeclaredWIFAudience, resolved.DeclaredServiceAccount)
		}
		if tplErr != nil {
			actions = append(actions, ComponentAction{
				Component: "scaffold",
				Action:    "error",
				Detail:    fmt.Sprintf("error collecting GitLab CI templates for repair: %v", tplErr),
			})
			return nil, actions
		}
		repairFiles = append(repairFiles, templateFiles...)
	}

	if len(repairFiles) == 0 {
		return nil, actions
	}

	progress(repoFullName, "repair", fmt.Sprintf("Repairing %d missing components", len(repairFiles)))
	for _, mc := range missingComponents {
		actions = append(actions, ComponentAction{
			Component: mc,
			Action:    "add",
			Detail:    fmt.Sprintf("added %s", mc),
		})
	}
	return repairFiles, actions
}

// convergeContentDriftFiles detects scaffold files that exist on the forge
// but whose content differs from the current template output. It
// renders expected scaffold files using the same inputs as the full
// install path, then compares each file against the installed version
// using CheckFileContentDrift (shared with the status path).
//
// Files already covered by ref upgrade or missing-component repair
// (tracked by coveredPaths) are skipped to avoid duplicates. Both the
// template path and installed path are checked against coveredPaths
// because extension differences (.yml vs .yaml) can cause them to
// diverge.
//
// unstampedInstall reports whether the installed workflow shows that a
// build without a release ref wrote the scaffold (see
// isUnstampedInstallRef). When neither fullsend_ref nor a release ref is
// available, the expected content is then still rendered, at
// config.DefaultUpstreamRef, exactly as that install rendered it.
//
// On a GitHub ref upgrade a failed fetch leaves the installed template
// intact and the caller can still deliver its queued pin-only rewrite.
func convergeContentDriftFiles(ctx context.Context,
	resolved ResolvedConfig,
	cfg ConvergeConfig,
	refResolver *RefResolver,
	coveredPaths map[string]bool,
	dcfg DriftConfig,
	unstampedInstall bool,
	pinUpgrade bool,
	progress ProgressFunc) (files []forge.TreeFile, actions []ComponentAction) {

	repoFullName := resolved.Owner + "/" + resolved.Repo

	targetRef := resolved.FullsendRef
	if targetRef == "" && cfg.UpstreamRef == "" && !unstampedInstall {
		// No ref configured and the installed scaffold is pinned to
		// some other ref: rendering at the default ref would repoint
		// it, so the expected content is unknown. Say so rather than
		// silently reporting the scaffold as current (#8689).
		progress(repoFullName, "content-drift",
			fmt.Sprintf("scaffold content drift not checked: %s.fullsend_ref is not set and this build has no release ref; "+
				"set %s.fullsend_ref to converge template changes such as runner tags", resolved.Forge, resolved.Forge))
		return nil, actions
	}

	rref := resolveTargetRef(ctx, resolved.FullsendRef, cfg.UpstreamRef, cfg.UpstreamTag, refResolver)
	ref, tag, manifestRef := rref.ref, rref.tag, rref.manifestRef

	// Use the shared driftInstallConfig builder, then overlay the
	// converge-specific resolved ref and tag.
	installCfg := driftInstallConfig(resolved, dcfg)
	installCfg.Roles = config.PerRepoDefaultRoles()
	installCfg.UpstreamRef = ref
	installCfg.UpstreamTag = tag

	if err := installCfg.loadPinnedScaffold(ctx, refResolver, manifestRef); err != nil {
		if pinUpgrade && resolved.Forge == ForgeGitHub {
			progress(repoFullName, "content-drift", fmt.Sprintf("%v: delivering the pin upgrade only; run install again to deliver template changes", err))
			return nil, nil
		}
		return nil, []ComponentAction{{Component: "scaffold", Action: "error", Detail: err.Error()}}
	}

	expectedFiles, buildErr := BuildScaffoldFiles(installCfg)
	if buildErr != nil {
		actions = append(actions, ComponentAction{
			Component: "scaffold",
			Action:    "error",
			Detail:    fmt.Sprintf("failed to build expected scaffold for content drift check: %v", buildErr),
		})
		return nil, actions
	}

	// Content drift detection — shared between dry-run and live paths.
	drifted, driftErr := CheckFileContentDrift(
		ctx, resolved.ForgeConfig.Client,
		resolved.Owner, resolved.Repo,
		resolved.ForgeConfig, resolved.Forge,
		expectedFiles,
	)
	if driftErr != nil {
		actions = append(actions, ComponentAction{
			Component: "scaffold",
			Action:    "error",
			Detail:    fmt.Sprintf("content drift check failed: %v", driftErr),
		})
		return nil, actions
	}

	var repairFiles []forge.TreeFile
	for _, df := range drifted {
		if coveredPaths[df.Path] || coveredPaths[df.InstalledPath] {
			continue
		}
		if cfg.DryRun {
			repairFiles = append(repairFiles, forge.TreeFile{Path: df.Path, Content: df.Expected, Mode: "100644"})
			actions = append(actions, ComponentAction{
				Component: df.Path,
				Action:    "update",
				Detail:    fmt.Sprintf("would update %s (content differs from template)", df.Path),
			})
		} else {
			repairFiles = append(repairFiles, forge.TreeFile{
				Path:    df.Path,
				Content: df.Expected,
				Mode:    "100644",
			})
			actions = append(actions, ComponentAction{
				Component: df.Path,
				Action:    "update",
				Detail:    fmt.Sprintf("updated %s (content differs from template)", df.Path),
			})
		}
	}

	// The caller reports the repair count after it filters the repairs
	// (collectConvergeScaffoldFiles), so the count matches what is
	// committed or previewed.

	// Orphan file detection: check for managed scaffold files that
	// exist on the forge but are no longer produced by the current
	// template. Orphans are reported but not deleted — removal is a
	// destructive action that requires explicit user intent (uninstall).
	// Runs in both dry-run and live modes so that --dry-run previews the
	// same information as the live path and repos status.
	orphanFiles, orphanErr := CheckOrphanFiles(
		ctx, resolved.ForgeConfig.Client,
		resolved.Owner, resolved.Repo,
		resolved.ForgeConfig, resolved.Forge,
		expectedFiles,
	)
	if orphanErr != nil {
		actions = append(actions, ComponentAction{
			Component: "scaffold",
			Action:    "error",
			Detail:    fmt.Sprintf("orphan file check failed: %v", orphanErr),
		})
		return repairFiles, actions
	}
	for _, o := range orphanFiles {
		if coveredPaths[o.Path] {
			continue
		}
		actions = append(actions, ComponentAction{
			Component: o.Path,
			Action:    "orphan",
			Detail:    fmt.Sprintf("orphan file %s exists on forge but is no longer in template", o.Path),
		})
		progress(repoFullName, "warning",
			fmt.Sprintf("Orphan file %s (not in current template)", o.Path))
	}

	// Orphan variable detection: check for FULLSEND_-prefixed variables
	// on the forge that are not in the managed variable set. Runs in
	// both dry-run and live modes for consistency.
	orphanVars, orphanVarErr := CheckOrphanVars(
		ctx, resolved.ForgeConfig.Client,
		resolved.Owner, resolved.Repo,
		installCfg, resolved.MintURL,
	)
	if orphanVarErr != nil {
		actions = append(actions, ComponentAction{
			Component: "variables",
			Action:    "error",
			Detail:    fmt.Sprintf("orphan variable check failed: %v", orphanVarErr),
		})
		return repairFiles, actions
	}
	for _, o := range orphanVars {
		actions = append(actions, ComponentAction{
			Component: "var:" + o.Name,
			Action:    "orphan",
			Detail:    fmt.Sprintf("orphan variable %s exists on forge but is not in managed set", o.Name),
		})
		progress(repoFullName, "warning",
			fmt.Sprintf("Orphan variable %s (not in managed set)", o.Name))
	}

	return repairFiles, actions
}

// resolvedRef holds the result of resolving a manifest's fullsend_ref
// into a concrete ref, tag, and manifest ref for scaffold generation.
type resolvedRef struct {
	ref         string
	tag         string
	manifestRef string
}

// resolveTargetRef resolves the target ref for scaffold generation.
// It centralises the ref-resolution logic shared by convergeRepo and
// convergeScaffoldFiles.
//
// Only semver tag refs (vX.Y.Z) are resolved to SHAs for pinning.
// Branch refs like "main" are used as-is because their HEAD moves
// with each commit, making SHA resolution non-idempotent — each
// convergence commit shifts the branch, causing the next run to
// resolve a different SHA and re-converge. See #6553.
//
// fullsendRef matching upstreamRef or upstreamTag is treated the same
// as an empty fullsendRef (manifestRef left empty, no "pin"): a
// successful unpinned install writes the resolved release-default ref
// back into the manifest as gitlab.fullsend_ref/github.fullsend_ref
// (runReposInstall), so a subsequent run's resolved.FullsendRef is
// that generated baseline, not an explicit pin to a different release.
// Its embedded templates already match the running binary, so no
// remote fetch or upstream client is required — see the GitLab-only
// guard in convergeRepo and InstallConfig.Pinned.
//
// That shortcut applies only when the resolver is bound to the canonical
// fullsend-ai/fullsend (or is nil): the running release is a commit of
// that repository, so a configured fork's same-named tag is an explicit
// pin, resolved against the fork with its templates fetched from it.
func resolveTargetRef(ctx context.Context, fullsendRef, upstreamRef, upstreamTag string, resolver *RefResolver) resolvedRef {
	ref := fullsendRef
	tag := upstreamTag
	var manifestRef string

	if ref == "" && upstreamRef != "" {
		ref = upstreamRef
	} else if ref != "" && matchesRunningRelease(resolver.workflowRepo(), ref, upstreamRef, upstreamTag) {
		// The manifest's fullsendRef is the generated release-default
		// baseline, not a differing explicit pin (see doc comment
		// above). Resolve to upstreamRef exactly as the unpinned branch
		// above does, so status/drift comparisons against the actually
		// committed workflow ref stay consistent regardless of whether
		// resolved.FullsendRef happens to be populated yet.
		ref, tag = matchingReleaseRefTag(fullsendRef, upstreamRef, upstreamTag)
	} else if ref != "" {
		manifestRef = ref
		// Only SHA-pin semver tags. Branch names are used directly
		// so that both convergeScaffoldFiles (new components) and
		// convergeRefFiles (existing components) produce the same
		// ref form, and repeated runs are idempotent.
		if isSemver(ref) {
			tag = ref
			if resolver != nil {
				if sha := resolver.Resolve(ctx, ref); sha != ref {
					ref = sha
				}
			}
		}
	}
	return resolvedRef{ref: ref, tag: tag, manifestRef: manifestRef}
}

// matchingReleaseRefTag returns the (ref, tag) pair to render for a
// fullsendRef that matches the running release's upstreamRef or
// upstreamTag. It is the single normalization shared by resolveTargetRef,
// convergeRefFiles, and ExpectedScaffoldContent so install, convergence,
// and status agree on what a matching pin renders.
//
// When fullsendRef is the release tag, the release's own (ref, tag) pair
// is used. When it is the commit SHA, the tag is dropped: any other CLI
// treats that SHA as an explicit pin with no tag, so the same manifest
// then renders the same runner image (dev) under every CLI version.
func matchingReleaseRefTag(fullsendRef, upstreamRef, upstreamTag string) (ref, tag string) {
	if fullsendRef != upstreamTag {
		return upstreamRef, ""
	}
	return upstreamRef, upstreamTag
}

// isUnstampedInstallRef reports whether installedRef is what a build
// without a release ref commits when no fullsend_ref is set: scaffold
// rendering falls back to config.DefaultUpstreamRef, which pins GitHub
// callers to that ref and leaves the GitLab wrapper without a version
// marker (an empty ref). Rendering the expected scaffold at the default
// ref then reproduces what that install wrote, so content drift — for
// example changed GitLab runner tags — can be detected and repaired
// without repointing a scaffold pinned to another ref.
//
// The check is forge-specific. An empty GitHub ref is not unstamped:
// vendored callers use local workflow paths that carry no ref at all. A
// GitLab wrapper marked config.DefaultUpstreamRef is not unstamped either:
// it was rendered with an explicit "main" ref, which writes the
// fullsend-ref marker and a main source build, whereas an empty ref writes
// no marker and a latest-release download. Re-rendering it with empty refs
// would silently change its runtime target.
func isUnstampedInstallRef(forgeName, installedRef string) bool {
	if forgeName == ForgeGitLab {
		return installedRef == ""
	}
	return installedRef == config.DefaultUpstreamRef
}

// unstampedWorkflow reports whether the probed workflow component is
// present and carries an unstamped install ref. A missing workflow has no
// known ref, so it is not treated as unstamped.
func unstampedWorkflow(forgeName string, components []ComponentStatus) bool {
	for _, c := range components {
		if c.Name == "workflow" {
			return c.Present && isUnstampedInstallRef(forgeName, c.Actual)
		}
	}
	return false
}

// convergeRepoCredentials applies variable, credential, and schedule changes.
func convergeRepoCredentials(ctx context.Context, d convergeDiscovery, wifProvider string, cfg ConvergeConfig, progress ProgressFunc) ([]ComponentAction, error) {
	var actions []ComponentAction
	resolved := d.resolved
	// 2a: Check for variable drift.
	varActions := convergeVariables(ctx, resolved, d.components, cfg.DryRun, progress)
	actions = append(actions, varActions...)

	// 2b: Converge secrets (existence-only — values cannot be read back).
	secretActions := convergeSecrets(ctx, d, wifProvider, cfg, progress)
	actions = append(actions, secretActions...)

	// 2c: Converge pipeline schedules (GitLab only).
	if resolved.Forge == ForgeGitLab {
		schedActions := convergeSchedules(ctx, resolved, d.components, cfg.DryRun, cfg.ReactivateSchedules, progress)
		actions = append(actions, schedActions...)
	}

	// Bail out before scaffold commit if variable, secret, or schedule writes failed.
	var earlyErrors []string
	for _, a := range actions {
		if a.Action == "error" {
			earlyErrors = append(earlyErrors, a.Detail)
		}
	}
	if len(earlyErrors) > 0 {
		return actions, fmt.Errorf("convergence errors: %s", strings.Join(earlyErrors, "; "))
	}
	return actions, nil
}

// supersedePinOnlyRefFiles merges content-drift repairs into files, the
// scaffold files already queued. A repair for a pin-only ref path (see
// collectConvergeScaffoldFiles) replaces that queued file in place, so one
// run delivers both the new pin and any template change shipped with it,
// such as a changed shim trigger (#9714). The replacement keeps the pin the
// ref upgrade wrote (withQueuedPin), so the repository's pinning style
// (SHA with tag comment, plain tag or branch) does not change. A shim
// repair rendered at the other workflow extension (.yml vs .yaml) replaces
// the queued shim at its installed path instead of adding a second shim.
// Other repairs are appended.
func supersedePinOnlyRefFiles(files, driftFiles []forge.TreeFile, pinOnly map[string]bool, fc ForgeConfig) []forge.TreeFile {
	workflowPaths := fc.WorkflowPaths
	for _, df := range driftFiles {
		idx := slices.IndexFunc(files, func(f forge.TreeFile) bool {
			if !pinOnly[f.Path] {
				return false
			}
			return f.Path == df.Path ||
				(slices.Contains(workflowPaths, f.Path) && slices.Contains(workflowPaths, df.Path))
		})
		if idx < 0 {
			files = append(files, df)
			continue
		}
		files[idx].Content = withQueuedPin(df.Content, files[idx].Content, fc)
	}
	return files
}

// countUpdates counts the update actions in actions.
func countUpdates(actions []ComponentAction) int {
	n := 0
	for _, a := range actions {
		if a.Action == "update" {
			n++
		}
	}
	return n
}

// withQueuedPin returns full with every fullsend workflow pin replaced by
// the pin in queued, the pin-only rewrite convergeRefFiles produced. The
// content-drift template always renders a semver target as "<sha>  # tag",
// while the ref upgrade keeps a repository's own style (a plain tag stays
// a plain tag). When queued has no pin, full is returned unchanged.
func withQueuedPin(full, queued []byte, fc ForgeConfig) []byte {
	if fc.ShimRefPattern == nil {
		return full
	}
	m := fc.ShimRefPattern.FindSubmatchIndex(queued)
	if len(m) < 4 || m[3] < 0 {
		return full
	}
	pin := strings.ReplaceAll(string(queued[m[3]:m[1]]), "$", "$$")
	return []byte(fc.ShimRefPattern.ReplaceAllString(string(full), "${1}"+pin))
}

// collectConvergeScaffoldFiles plans atomic scaffold and configuration delivery.
// It returns the planned files and actions without writing credentials.
func collectConvergeScaffoldFiles(ctx context.Context, d convergeDiscovery, cfg ConvergeConfig, refResolver *RefResolver, progress ProgressFunc) ([]forge.TreeFile, []ComponentAction, error) {
	var actions []ComponentAction
	resolved := d.resolved
	var allScaffoldFiles []forge.TreeFile
	refFiles, refActions := convergeRefFiles(ctx, resolved, cfg, refResolver, progress)
	actions = append(actions, refActions...)

	// Bail out before scaffold commit if ref operations failed.
	var refErrors []string
	for _, a := range refActions {
		if a.Action == "error" {
			refErrors = append(refErrors, a.Detail)
		}
	}
	if len(refErrors) > 0 {
		return allScaffoldFiles, actions, fmt.Errorf("convergence errors: %s", strings.Join(refErrors, "; "))
	}

	// A ref upgrade only rewrites the shim's version marker. When the
	// installed GitHub shim cannot forward FULLSEND_OPENAI_API_KEY, that
	// marker-only rewrite would deliver a shim that still cannot use the
	// selected credential. Leave the shim to content-drift repair, which
	// renders the full template at the target ref.
	refFiles, legacyErr := withoutLegacyOpenAIConsumer(ctx, resolved, refFiles)
	if legacyErr != nil {
		return allScaffoldFiles, actions, legacyErr
	}
	allScaffoldFiles = append(allScaffoldFiles, refFiles...)

	// 2d-i: Migrate obsolete GitLab root .gitlab-ci.yml entries
	// (workflow rules from #7322, the empty dispatch stage from #7337).
	// This is independent of ref drift — it must run even when the
	// workflow ref is already current, since the root file is only
	// otherwise touched by the install (fresh install) and uninstall
	// (teardown) paths.
	// Track paths already queued so missing-component repair and
	// content-drift detection skip duplicates. GitLab rejects two
	// create actions for the same path in one commit (#7645).
	refFileSet := make(map[string]bool, len(refFiles))
	for _, f := range refFiles {
		refFileSet[f.Path] = true
	}

	scaffoldNeedsRepair := false
	for _, c := range d.components {
		if !c.Match && (c.Name == "workflow" || strings.HasPrefix(c.Name, "thin-caller:") || strings.HasPrefix(c.Name, "scaffold:")) {
			scaffoldNeedsRepair = true
			break
		}
	}
	if scaffoldNeedsRepair {
		repairFiles, repairActions := convergeScaffoldFiles(ctx, d, resolved, cfg, refResolver, progress)
		actions = append(actions, repairActions...)

		var repairErrors []string
		for _, a := range repairActions {
			if a.Action == "error" {
				repairErrors = append(repairErrors, a.Detail)
			}
		}
		if len(repairErrors) > 0 {
			return allScaffoldFiles, actions, fmt.Errorf("convergence errors: %s", strings.Join(repairErrors, "; "))
		}
		for _, f := range repairFiles {
			if refFileSet[f.Path] {
				continue
			}
			allScaffoldFiles = append(allScaffoldFiles, f)
			refFileSet[f.Path] = true
		}
	}

	// 2d-ii: Content drift — detect scaffold files that exist but
	// whose content differs from the current template (e.g., template
	// structure changed between releases while the ref stayed the
	// same). This is the gap that caused #6576: converge only checked
	// presence, not content, so stale-but-present files were skipped.
	//
	// On GitHub every ref file is a pin-only rewrite (see
	// convergeRefFiles), so content drift still checks those paths and
	// may supersede them with the full template at the target ref. The
	// dry run queues no ref files, so this also gives both runs the same
	// skip set (#9714).
	driftCoveredPaths := refFileSet
	var pinOnlyPaths map[string]bool
	if resolved.Forge != ForgeGitLab && len(refFiles) > 0 {
		pinOnlyPaths = make(map[string]bool, len(refFiles))
		for _, f := range refFiles {
			pinOnlyPaths[f.Path] = true
		}
		driftCoveredPaths = make(map[string]bool, len(refFileSet))
		for p := range refFileSet {
			if !pinOnlyPaths[p] {
				driftCoveredPaths[p] = true
			}
		}
	}
	pinUpgrade := slices.ContainsFunc(refActions, func(a ComponentAction) bool {
		return a.Component == "ref" && a.Action == "upgrade"
	})
	contentDriftFiles, contentDriftActions := convergeContentDriftFiles(
		ctx, resolved, cfg, refResolver, driftCoveredPaths,
		DriftConfig{
			ReviewAppClientID:      d.reviewClientID,
			AgentRunnerTags:        gitlabAgentRunnerTags(cfg.Manifest),
			ControlRunnerTags:      gitlabControlRunnerTags(cfg.Manifest),
			ControlRunnerVariables: gitlabControlRunnerVariables(cfg.Manifest),
		},
		unstampedWorkflow(resolved.Forge, d.components),
		pinUpgrade,
		progress,
	)
	if n := countUpdates(contentDriftActions); n > 0 {
		if cfg.DryRun {
			progress(resolved.Owner+"/"+resolved.Repo, "dry-run", fmt.Sprintf("Would repair %d files with content drift", n))
		} else {
			progress(resolved.Owner+"/"+resolved.Repo, "repair", fmt.Sprintf("Repairing %d files with content drift", n))
		}
	}
	actions = append(actions, contentDriftActions...)

	var contentErrors []string
	for _, a := range contentDriftActions {
		if a.Action == "error" {
			contentErrors = append(contentErrors, a.Detail)
		}
	}
	if len(contentErrors) > 0 {
		return allScaffoldFiles, actions, fmt.Errorf("convergence errors: %s", strings.Join(contentErrors, "; "))
	}
	allScaffoldFiles = supersedePinOnlyRefFiles(allScaffoldFiles, contentDriftFiles,
		pinOnlyPaths, resolved.ForgeConfig)

	// Root input migration uses the wrapper that will actually be committed,
	// including ref upgrades, repairs and remote pinned templates.
	rootCIFiles, rootCIActions := convergeGitLabRootCIFiles(ctx, resolved, cfg, progress, allScaffoldFiles)
	actions = append(actions, rootCIActions...)
	for _, action := range rootCIActions {
		if action.Action == "error" {
			return allScaffoldFiles, actions, fmt.Errorf("convergence errors: %s", action.Detail)
		}
	}
	allScaffoldFiles = append(allScaffoldFiles, rootCIFiles...)

	// 2d-iii: Configuration preset — replace .fullsend/config.base.yaml
	// wholesale when a preset is declared and the installed bytes differ.
	// With no declared preset the desired state is no base file; an
	// existing one was already rejected by the pre-write check
	// (checkUndeclaredBase), so this is a no-op. Managed-configuration
	// handling is independent (2d-iv).
	presetFiles, presetActions := convergePresetFiles(ctx, resolved, d.preset, cfg.DryRun, progress)
	actions = append(actions, presetActions...)
	var presetErrors []string
	for _, a := range presetActions {
		if a.Action == "error" {
			presetErrors = append(presetErrors, a.Detail)
		}
	}
	if len(presetErrors) > 0 {
		return allScaffoldFiles, actions, fmt.Errorf("convergence errors: %s", strings.Join(presetErrors, "; "))
	}
	allScaffoldFiles = append(allScaffoldFiles, presetFiles...)

	// 2d-iv: Managed configuration — replace .fullsend/config.yaml
	// wholesale when the repository is config-managed and the installed
	// bytes differ. Unmanaged repositories leave the file untouched.
	configFiles, configActions := convergeManagedConfigFiles(ctx, resolved, d.managedConfig, cfg.DryRun, progress)
	actions = append(actions, configActions...)
	var configErrors []string
	for _, a := range configActions {
		switch a.Action {
		case "error", ActionSafetyRejected:
			configErrors = append(configErrors, a.Detail)
		}
	}
	if len(configErrors) > 0 {
		return allScaffoldFiles, actions, fmt.Errorf("convergence errors: %s", strings.Join(configErrors, "; "))
	}
	allScaffoldFiles = append(allScaffoldFiles, configFiles...)

	// 2d-v: Stale vendored assets — with vendoring off, delete the
	// Fullsend-owned files an earlier vendored install committed in this
	// same scaffold commit, after rewriting Fullsend's callers away from
	// the local reusable workflows being deleted.
	if d.staleVendored != nil && len(d.staleVendored.Paths) > 0 {
		plan, planErr := planStaleVendoredCleanup(ctx, resolved, d.staleVendored, allScaffoldFiles,
			establishedCallerContent(ctx, resolved, staleVendoredDriftConfig(d, cfg), refResolver))
		if planErr != nil {
			detail := fmt.Sprintf("checking stale vendored assets: %v", planErr)
			actions = append(actions, ComponentAction{Component: staleVendoredComponent, Action: "error", Detail: detail})
			return allScaffoldFiles, actions, fmt.Errorf("convergence errors: %s", detail)
		}
		var staleActions []ComponentAction
		allScaffoldFiles, staleActions = applyStaleVendoredPlan(allScaffoldFiles, plan, cfg.DryRun, resolved.Owner+"/"+resolved.Repo, progress)
		actions = append(actions, staleActions...)
	}

	// 2d-vi: Code owners (ADR 0101) — rewrite the managed block of the
	// code owners file when repos.yaml declares code_owners.
	ownersFiles, ownersActions, ownersErr := convergeCodeOwnersFile(ctx, resolved, cfg.DryRun, progress)
	actions = append(actions, ownersActions...)
	if ownersErr != nil {
		return allScaffoldFiles, actions, ownersErr
	}
	allScaffoldFiles = append(allScaffoldFiles, ownersFiles...)
	return allScaffoldFiles, actions, nil
}

// convergeEstablishedPhases collects scaffold changes once, preserving the
// credential-before-planning order except where planning must finish before
// any credential can change: vendored WIF preflight must establish usable
// delivery, and stale vendored asset cleanup must complete its caller reads,
// rendering and planning so a failure there leaves variables and secrets
// untouched. The one plan is then reused for the scaffold commit. Code
// owners planning always runs before credentials, for the same reason.
func convergeEstablishedPhases(ctx context.Context, d convergeDiscovery, wifProvider string, cfg ConvergeConfig, refResolver *RefResolver, progress ProgressFunc, vendoredWIFSource bool) ([]forge.TreeFile, []ComponentAction, []ComponentAction, error) {
	var orderedActions []ComponentAction
	resolved := d.resolved
	// Code owners planning reads and parses the live code owners file. Run
	// it before any credential changes, so a file install cannot update
	// stops the repository with variables and secrets untouched. The
	// scaffold phase plans it again and uses that result.
	if err := preflightCodeOwners(ctx, resolved); err != nil {
		actions := []ComponentAction{codeOwnersErrorAction(err)}
		return nil, actions, actions, fmt.Errorf("convergence errors: %s", actions[0].Detail)
	}
	planFirst := vendoredWIFSource || (d.staleVendored != nil && len(d.staleVendored.Paths) > 0)
	if !planFirst {
		actions, err := convergeRepoCredentials(ctx, d, wifProvider, cfg, progress)
		orderedActions = append(orderedActions, actions...)
		if err != nil {
			return nil, nil, orderedActions, err
		}
	}
	files, scaffoldActions, err := collectConvergeScaffoldFiles(ctx, d, cfg, refResolver, progress)
	orderedActions = append(orderedActions, scaffoldActions...)
	if err != nil {
		return files, scaffoldActions, orderedActions, err
	}
	if vendoredWIFSource && !scaffoldDeliveryPlanned(files, scaffoldActions, cfg.DryRun) {
		ok, err := installedOpenAIWIFWorkflowsForward(ctx, resolved, resolved.ForgeConfig.Client, plannedGCPSecrets(d.components, cfg))
		if err != nil {
			return files, scaffoldActions, orderedActions, err
		}
		if !ok {
			err = fmt.Errorf("the installed reusable workflows do not support inference.auth %s: they must forward %s to the agent without requiring GCP secrets the repository will not have, "+
				"and no scaffold commit is pending to replace them with the vendored copies; "+
				"upgrade the scaffold so the vendored workflows are redelivered (existing credentials were left unchanged)",
				InferenceAuthOpenAIWIF, strings.Join(openAIWIFVariables, ", "))
			return files, scaffoldActions, orderedActions, err
		}
	}

	if planFirst {
		actions, err := convergeRepoCredentials(ctx, d, wifProvider, cfg, progress)
		orderedActions = append(orderedActions, actions...)
		return files, scaffoldActions, orderedActions, err
	}
	return files, scaffoldActions, orderedActions, nil
}
