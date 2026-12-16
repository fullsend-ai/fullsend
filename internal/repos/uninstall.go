package repos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
)

// uninstallVariables are the variables uninstall deletes outside GitLab,
// including FULLSEND_TRACE_SIGNING_KEY_ID, which install writes next to the
// trace signing key (ADR 0154).
var uninstallVariables = slices.Concat([]string{forge.PerRepoGuardVar}, requiredVariables, []string{forge.VarGCPRegion, forge.VarReviewClientID, forge.VarTraceSigningKeyID})

// uninstallSecrets deletes every Fullsend-managed inference secret of
// every inference.auth method (managedInferenceSecrets), independent of
// the repository's current selection, so leftovers from an earlier
// selection are removed and a missing or invalid inference.auth does not
// block cleanup. Deleting an absent secret is a no-op, so repeating
// uninstall is safe. It must not become requiredSecrets — probe/converge
// require only the selected method's secrets.
//
// It also deletes the Jira polling credentials (FULLSEND_JIRA_TOKEN,
// FULLSEND_JIRA_EMAIL, FULLSEND_JIRA_CLIENT_ID and
// FULLSEND_JIRA_CLIENT_SECRET) that `repos install` provisions for repositories
// whose effective Jira discovery is enabled (a Jira entity source with
// discovery enabled, including tracker.jira.poll.enabled: true normalized in
// memory). Install deliberately
// keeps them while polling is disabled, but teardown must not leave a
// long-lived Jira credential behind.
//
// It also deletes the trace signing key (FULLSEND_TRACE_SIGNING_KEY,
// ADR 0154), so a torn-down repository keeps no private key. The GitHub
// dispatch signing key has its own ownership check.
var uninstallSecrets = slices.Concat(managedInferenceSecrets(), jiraManagedSecrets, []string{forge.SecretTraceSigningKey})

// jiraManagedSecrets are the Jira polling credentials written by install
// (convergeJiraPoll) outside installSecretsForForge.
var jiraManagedSecrets = []string{forge.SecretJiraToken, forge.SecretJiraEmail, forge.SecretJiraClientID, forge.SecretJiraClientSecret}

// gitlabUninstallVars intentionally does NOT include the legacy
// FULLSEND_FORGE_TOKEN shared secret. Uninstall no longer retires it
// automatically: a repository installed before the role-only rollout
// may require manual cleanup of that secret and its matching
// fullsend-bot project access token.
var gitlabUninstallVars = []string{
	forge.PerRepoGuardVar,
	forge.VarLegacyBotTokenSecret,
	forge.VarDispatchedKeysFast,
	forge.VarDispatchedKeysFull,
	forge.VarFailedKeysFast,
	forge.VarFailedKeysFull,
	forge.VarLegacyForge,
	forge.SecretDispatch,
	forge.VarGCPRegion,
	forge.VarGCPServiceAccount,
	forge.VarLabelState,
	forge.VarLastPollAtFast,
	forge.VarLastPollAtFull,
	forge.VarLegacySA,
	forge.VarLegacyWIFProvider,
	forge.VarGitLabRoleRegistry,
	forge.VarGitLabRoleRotation,
	forge.VarGitLabBotUserIDs,
	forge.SecretGitLabPollerToken,
	forge.SecretGitLabAnalystToken,
	forge.SecretGitLabCoderToken,
}

// gitlabUninstallSecrets intentionally does NOT include GitLab's
// unprefixed OPENAI_API_KEY CI/CD variable. Unlike FULLSEND_OPENAI_API_KEY
// — a dedicated, FULLSEND_-namespaced variable — the unprefixed one
// shares no such namespace and may have been set by whoever manages the
// project for other jobs. The Fullsend CI job no longer reads it (it maps
// FULLSEND_OPENAI_API_KEY instead), and deleting an unprefixed,
// potentially-shared variable on uninstall risks destroying a credential
// unrelated jobs in the same project depend on. Like uninstallSecrets it
// is derived from managedInferenceSecrets so both forges and orphan
// detection share one classification.
//
// It also includes the webhook fast-path credentials (FULLSEND_TRIGGER_TOKEN
// and FULLSEND_WEBHOOK_SECRET). Secret deletion addresses only the
// wildcard-scoped variable, which is the one Fullsend creates.
//
// It also includes the Jira polling credentials, which GitLab injects into
// every protected-branch job while they exist, and the trace signing key.
var gitlabUninstallSecrets = slices.Concat(managedInferenceSecrets(), []string{forge.SecretTriggerToken, forge.SecretWebhookSecret}, jiraManagedSecrets, []string{forge.SecretTraceSigningKey})

// gitlabScaffoldPaths is the full set of files uninstall removes. It is
// a superset of the current install set: fullsend-dispatch.yml is no
// longer installed (#7707) but must still be deleted from repos enrolled
// before the version marker moved to fullsend-pipeline.yml.
var gitlabScaffoldPaths = []string{
	fullsendPipelineInclude,
	".gitlab/ci/fullsend-agent.yml",
	fullsendDispatchInclude,
	".gitlab/ci/fullsend-poll.yml",
	fullsendDispatcherTemplatePath,
	".gitlab/ci/scripts/trust-ci-server-ca.sh",
	".gitlab/ci/scripts/pin-ci-job-identity.sh",
	".gitlab/ci/scripts/select-gitlab-role-token.sh",
	".gitlab/ci/scripts/install-fullsend-cli.sh",
	".gitlab/ci/scripts/run-poll-job.sh",
	gitlabDispatcherJobScriptPath,
	".gitlab/ci/scripts/run-agent-job.sh",
	".gitlab/ci/scripts/checkout-mr-source.sh",
	".fullsend/config.yaml",
}

const gitlabTrustScriptPath = ".gitlab/ci/scripts/trust-ci-server-ca.sh"

const gitlabPinCIJobIdentityScriptPath = ".gitlab/ci/scripts/pin-ci-job-identity.sh"

const gitlabRoleTokenScriptPath = ".gitlab/ci/scripts/select-gitlab-role-token.sh"

const gitlabInstallCLIScriptPath = ".gitlab/ci/scripts/install-fullsend-cli.sh"

const gitlabPollJobScriptPath = ".gitlab/ci/scripts/run-poll-job.sh"

// gitlabDispatcherJobScriptPath is the webhook dispatcher job body (#7771)
// sourced by fullsendDispatcherTemplatePath.
const gitlabDispatcherJobScriptPath = ".gitlab/ci/scripts/run-dispatcher-job.sh"

const gitlabAgentJobScriptPath = ".gitlab/ci/scripts/run-agent-job.sh"

const gitlabCheckoutMRSourceScriptPath = ".gitlab/ci/scripts/checkout-mr-source.sh"

// gitlabAuxiliaryScriptPaths returns the CI helper scripts sourced by the
// generated poll and agent jobs. Probe and converge treat each as its own
// scaffold component so a missing script is detected and repaired. The
// webhook dispatcher files are version-dependent and listed separately by
// gitlabDispatcherPaths.
func gitlabAuxiliaryScriptPaths() []string {
	return []string{
		gitlabTrustScriptPath,
		gitlabPinCIJobIdentityScriptPath,
		gitlabRoleTokenScriptPath,
		gitlabInstallCLIScriptPath,
		gitlabPollJobScriptPath,
		gitlabAgentJobScriptPath,
		gitlabCheckoutMRSourceScriptPath,
	}
}

// gitlabJobTemplatePaths returns the poll and agent job templates the
// pipeline wrapper includes. Every scaffold version ships both, so probe
// and converge treat each as its own scaffold component and a missing
// template is detected and repaired.
func gitlabJobTemplatePaths() []string {
	return []string{
		fullsendPollTemplatePath,
		fullsendAgentTemplatePath,
	}
}

// gitlabDispatcherPaths returns the webhook dispatcher scaffold files (#7771):
// the job template the pipeline wrapper includes and the script it sources.
// Scaffold versions that predate the dispatcher ship neither, so they are
// required only when the pipeline wrapper references the template (see
// gitlabWrapperReferencesDispatcher).
func gitlabDispatcherPaths() []string {
	return []string{
		fullsendDispatcherTemplatePath,
		gitlabDispatcherJobScriptPath,
	}
}

// gitlabWrapperReferencesDispatcher reports whether pipeline wrapper content
// includes the webhook dispatcher template, i.e. the scaffold version that
// produced it requires the dispatcher files.
func gitlabWrapperReferencesDispatcher(wrapper []byte) bool {
	return bytes.Contains(wrapper, []byte(fullsendDispatcherTemplatePath))
}

// UninstallVarsForForge returns the CI/CD variable names to delete for
// the given forge during uninstall.
func UninstallVarsForForge(forgeName string) []string {
	if forgeName == ForgeGitLab {
		return gitlabUninstallVars
	}
	return uninstallVariables
}

// UninstallSecretsForForge returns the CI/CD secret names to delete for
// the given forge during uninstall.
func UninstallSecretsForForge(forgeName string) []string {
	if forgeName == ForgeGitLab {
		return gitlabUninstallSecrets
	}
	return uninstallSecrets
}

// ScaffoldPathsForForge returns the scaffold file paths to delete for
// the given forge during uninstall.
func ScaffoldPathsForForge(forgeName string) []string {
	if forgeName == ForgeGitLab {
		return gitlabScaffoldPaths
	}
	return nil
}

// UninstallConfig holds all inputs for a multi-repo uninstall operation.
type UninstallConfig struct {
	Manifest *Manifest
	Repos    []string
	DryRun   bool
	// Direct controls scaffold file removal: true pushes deletions
	// directly to the default branch; false creates a PR. Variable
	// and secret deletions are API-only and always happen immediately.
	Direct         bool
	MaxConcurrency int
	// GitLabTokens, when set, revokes GitLab role and shared-bot project
	// access tokens during uninstall. Nil skips PAT revocation; CI/CD
	// variables and secrets are still deleted. A revocation failure
	// fails the uninstall so the manifest entry remains for retry. A
	// client that also implements GitLabPollerUninstallReconciler
	// reconciles the managed Poller under the project lease first.
	GitLabTokens ProjectAccessTokenClient
}

// UninstallResult holds the outcome of uninstalling fullsend from a single repo.
type UninstallResult struct {
	Owner           string
	Repo            string
	Success         bool
	Error           error
	WorkflowDeleted bool
	VarsDeleted     int
	SecretsDeleted  int
	TokensRevoked   int
}

// Uninstall tears down fullsend from the specified repos.
//
// It runs in a single phase: parallel per-repo cleanup (bounded by
// MaxConcurrency) removes scaffold files via commitScaffold (PR by
// default, or a direct push when cfg.Direct is true), then deletes
// variables and secrets via the forge API.
//
// GCP WIF cleanup is handled separately via `inference deprovision`.
//
// Does NOT modify repos.yaml — use RemoveFromManifest for that.
func Uninstall(ctx context.Context, cfg UninstallConfig,
	clients ForgeClientFactory,
	commitScaffold ScaffoldCommitFunc,
	progress ProgressFunc) ([]UninstallResult, error) {

	if len(cfg.Repos) == 0 {
		return nil, fmt.Errorf("at least one repo is required")
	}
	if cfg.MaxConcurrency <= 0 || cfg.MaxConcurrency > 32 {
		return nil, fmt.Errorf("MaxConcurrency must be between 1 and 32, got %d", cfg.MaxConcurrency)
	}
	if progress == nil {
		progress = func(_, _, _ string) {}
	}

	parsed := make([]struct{ owner, repo string }, len(cfg.Repos))
	for i, r := range cfg.Repos {
		owner, name, err := splitOwnerRepo(r)
		if err != nil {
			return nil, err
		}
		parsed[i].owner = owner
		parsed[i].repo = name
	}

	if cfg.DryRun {
		results := make([]UninstallResult, len(parsed))
		for i, p := range parsed {
			results[i] = UninstallResult{
				Owner:   p.owner,
				Repo:    p.repo,
				Success: true,
			}
			progress(p.owner+"/"+p.repo, "dry-run", "Would uninstall")
		}
		return results, nil
	}
	if commitScaffold == nil {
		return nil, fmt.Errorf("scaffold commit function is required")
	}

	// Parallel per-repo cleanup.
	results := make([]UninstallResult, len(parsed))
	sem := make(chan struct{}, cfg.MaxConcurrency)
	var wg sync.WaitGroup

	for i, p := range parsed {
		wg.Add(1)
		go func(idx int, owner, repo string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				results[idx] = UninstallResult{
					Owner: owner,
					Repo:  repo,
					Error: ctx.Err(),
				}
				return
			}
			defer func() { <-sem }()

			forgeName := ""
			if cfg.Manifest != nil {
				if rc, ok := cfg.Manifest.ResolveConfigWithGlobs(owner, repo); ok {
					forgeName = rc.Forge
				}
			}
			fc, fcErr := clients.ConfigFor(forgeName)
			if fcErr != nil {
				results[idx] = UninstallResult{Owner: owner, Repo: repo, Error: fcErr}
				return
			}
			results[idx] = uninstallRepoResources(ctx, ResolvedConfig{Owner: owner, Repo: repo, Forge: forgeName, ForgeConfig: fc}, cfg.Direct, commitScaffold, progress, cfg.GitLabTokens)
		}(i, p.owner, p.repo)
	}
	wg.Wait()

	for i := range results {
		if results[i].Error == nil {
			results[i].Success = true
		}
	}

	return results, nil
}

func uninstallRepoResources(ctx context.Context, cfg ResolvedConfig, direct bool, commitScaffold ScaffoldCommitFunc, progress ProgressFunc, tokens ProjectAccessTokenClient) UninstallResult {
	owner, repo := cfg.Owner, cfg.Repo
	client := cfg.ForgeConfig.Client
	fullName := owner + "/" + repo
	result := UninstallResult{Owner: owner, Repo: repo}

	// Collect scaffold file removals. For GitHub this is the workflow
	// paths from ForgeConfig plus any per-repo thin callers; for GitLab
	// the full scaffold set is needed. Delivery goes through
	// commitScaffold so the caller can open a PR (default) or push
	// directly (--direct), matching repos install.
	deletePaths := ScaffoldPathsForForge(cfg.Forge)
	if len(deletePaths) == 0 {
		deletePaths = cfg.ForgeConfig.WorkflowPaths
	}
	if cfg.Forge == ForgeGitHub || cfg.Forge == "" {
		deletePaths = slices.Concat(deletePaths, scaffold.PerRepoThinCallerPaths(), []string{scaffold.ForkPRStubPath})
	}
	files := make([]forge.TreeFile, 0, len(deletePaths)+1)
	for _, p := range deletePaths {
		files = append(files, forge.TreeFile{Path: p, Delete: true})
	}

	// The managed Jira poll caller (#9109) is removed with the rest of the
	// scaffold, since uninstall also deletes the Jira credentials it uses.
	// A user-owned workflow at the same path is left alone.
	if cfg.Forge == ForgeGitHub || cfg.Forge == "" {
		actions, err := githubJiraPollReconciler{}.Remove(ctx, jiraPollRequest{
			Client:    client,
			Owner:     owner,
			Repo:      repo,
			StageFile: func(f forge.TreeFile) { files = append(files, f) },
		})
		if err != nil {
			result.Error = fmt.Errorf("checking managed Jira poll workflow before uninstall: %w", err)
			progress(fullName, "workflow", fmt.Sprintf("Failed: %v", result.Error))
			return result
		}
		for _, a := range actions {
			progress(fullName, "workflow", a.Detail)
		}
	}

	// For GitLab, clean fullsend entries from the root .gitlab-ci.yml
	// in the same commit as the scaffold deletes. The root file is
	// user-owned: we remove only fullsend's include directive and
	// workflow:rules entries rather than deleting the entire file.
	// If the file is empty after cleanup, delete it.
	if cfg.Forge == ForgeGitLab {
		cleaned, cleanErr := unmergeGitLabRootCI(ctx, client, owner, repo)
		if cleanErr != nil {
			// Best-effort: log and continue. The fullsend-owned files
			// are still removed below, so the root include will be
			// broken but harmless until the user cleans it up.
			progress(fullName, "workflow", fmt.Sprintf("Warning: could not clean .gitlab-ci.yml: %v", cleanErr))
		} else if cleaned == nil {
			files = append(files, forge.TreeFile{Path: ".gitlab-ci.yml", Delete: true})
		} else {
			files = append(files, forge.TreeFile{
				Path:    ".gitlab-ci.yml",
				Content: cleaned,
				Mode:    "100644",
			})
		}
	}

	// Tear down the webhook fast-path before the scaffold goes: it stops
	// the webhook from requesting pipelines against a repository whose
	// dispatcher is being removed, and revokes the separately minted
	// trigger token. A failure stops uninstall here so the manifest entry
	// is retained and a retry repeats the (idempotent) teardown.
	//
	// The project lease serializes this whole resource transaction (webhook
	// teardown through the final GitLab deletions) against concurrent
	// installers, so none can publish a replacement hook, trigger, or role
	// credential between discovery and deletion and leave it behind after a
	// successful uninstall. A lease that cannot be taken stops uninstall
	// before anything is removed. The lease is not reentrant, so the steps
	// below call the already-locked helpers.
	var triggersRevoked int
	// cleanupPlan is the ownership resolution frozen under the project lease;
	// the destructive role-identity cleanup reuses it rather than resolving
	// supplied owners a second time.
	var cleanupPlan *GitLabRoleCleanupPreflight
	// pollerErr is the outcome of reconciling the managed Poller under the
	// lease. When it is set, role-identity cleanup is skipped and that state
	// is left in place for a retried uninstall.
	var pollerErr error
	unlockProject := func() error { return nil }
	if cfg.Forge == ForgeGitLab {
		lease, release, lockErr := LockGitLabProjectLease(ctx, client, owner, repo)
		if lockErr != nil {
			result.Error = fmt.Errorf("serializing uninstall with other installers: %w", lockErr)
			progress(fullName, "cleanup", fmt.Sprintf("Failed: %v", lockErr))
			return result
		}
		var leaseErr error
		held := true
		unlockProject = func() error {
			if held {
				held = false
				release(&leaseErr)
			}
			return leaseErr
		}
		defer func() { _ = unlockProject() }()

		// An interrupted trigger-account bootstrap can leave that account
		// elevated with a live bootstrap PAT. Contain it first, with no Poller
		// inventory and before any gate below can return early, on a bounded,
		// cancellation-detached context so a canceled uninstall still demotes.
		// Removal later still needs the verified inventory. A failure stops
		// uninstall with the ledger kept, so a retry resumes containment.
		if containTokens, ok := tokens.(GitLabTriggerAccountUninstaller); ok {
			progress(fullName, "cleanup", "Containing the GitLab trigger account")
			cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), 3*gitlabCleanupTimeout)
			containErr := containTokens.ContainGitLabTriggerAccountForUninstall(cctx, client, lease, owner, repo)
			ccancel()
			if containErr != nil {
				result.Error = errors.Join(fmt.Errorf("containing the GitLab trigger account before uninstall: %w", containErr), unlockProject())
				progress(fullName, "cleanup", fmt.Sprintf("Failed: %v", containErr))
				return result
			}
		}

		// An interrupted trigger-creation transaction can leave the Poller
		// elevated or holding its bootstrap credential. Restore and revoke
		// those right after the lease is held, before any step below can
		// return early, so a preflight, webhook, or scaffold failure never
		// leaves them unaddressed. The reconciler also records supplied-
		// credential ownership, which the ownership preflight then reads. The
		// bounded, cancellation-detached context lets a canceled uninstall
		// still demote. A token client without the capability is skipped.
		if reconciler, ok := tokens.(GitLabPollerUninstallReconciler); ok {
			progress(fullName, "cleanup", "Reconciling the GitLab Poller identity")
			rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 3*gitlabCleanupTimeout)
			pollerErr = reconciler.ReconcileGitLabPollersForUninstall(rctx, client, owner, repo)
			rcancel()
		}

		teardownCtx := ctx
		if pollerErr == nil {
			// Ownership state must be verifiable before any teardown step runs:
			// the webhook, scaffold, variables and secrets are removed only if
			// role-identity cleanup can later proceed fail-closed.
			var preflightErr error
			cleanupPlan, preflightErr = PlanGitLabRoleCleanup(ctx, client, owner, repo, tokens)
			if preflightErr != nil {
				result.Error = errors.Join(fmt.Errorf("verifying managed-account ownership before uninstall: %w", preflightErr), unlockProject())
				progress(fullName, "cleanup", fmt.Sprintf("Failed: %v", preflightErr))
				return result
			}
		} else {
			// Role-identity cleanup is skipped below, so there is no cleanup
			// plan to verify. The Poller may still be elevated and own a
			// managed trigger: tear the hook and trigger down on a bounded
			// context detached from cancellation so a canceled uninstall cannot
			// leave them usable with the elevated account's permissions.
			var tcancel context.CancelFunc
			teardownCtx, tcancel = context.WithTimeout(context.WithoutCancel(ctx), 3*gitlabCleanupTimeout)
			defer tcancel()
		}

		progress(fullName, "cleanup", "Removing GitLab webhook fast-path")
		teardown, teardownErr := TeardownGitLabWebhookFastPathLocked(teardownCtx, client, owner, repo)
		triggersRevoked = teardown.TriggersRevoked
		if teardownErr != nil {
			result.TokensRevoked = triggersRevoked
			result.Error = errors.Join(fmt.Errorf("removing webhook fast-path: %w", teardownErr), pollerErr, unlockProject())
			progress(fullName, "cleanup", fmt.Sprintf("Failed: %v", teardownErr))
			return result
		}

		// Remove the trigger-only service account and its protected-branch
		// resources before role-identity cleanup retires the Poller
		// generation state that proves the account is not a Poller. Skipped
		// when the Poller could not be reconciled: the inventory is then
		// unverified, and FULLSEND_GITLAB_TRIGGER_ACCOUNT stays as the durable
		// cleanup obligation for the retried uninstall. A failure stops
		// uninstall here, keeping the manifest entry and the ledger.
		if pollerErr == nil {
			remover, ok := tokens.(GitLabTriggerAccountUninstaller)
			if !ok {
				// Without the dedicated removal capability a ledger cannot be
				// cleaned up, and nothing else may forget it: stop here with
				// the ledger and the token sink in place.
				_, ledgerExists, ledgerErr := client.GetRepoVariable(ctx, owner, repo, forge.VarGitLabTriggerAccount)
				switch {
				case ledgerErr != nil:
					err := SafeAPIError("reading "+forge.VarGitLabTriggerAccount, ledgerErr)
					result.TokensRevoked = triggersRevoked
					result.Error = errors.Join(fmt.Errorf("checking for a GitLab trigger account: %w", err), unlockProject())
					progress(fullName, "cleanup", fmt.Sprintf("Failed: %v", err))
					return result
				case ledgerExists:
					err := fmt.Errorf("%s exists but this uninstall client cannot remove the GitLab trigger account; %s is kept so a retried uninstall with that capability resumes", forge.VarGitLabTriggerAccount, forge.VarGitLabTriggerAccount)
					result.TokensRevoked = triggersRevoked
					result.Error = errors.Join(err, unlockProject())
					progress(fullName, "cleanup", fmt.Sprintf("Failed: %v", err))
					return result
				}
			} else {
				progress(fullName, "cleanup", "Removing the GitLab trigger account")
				rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 3*gitlabCleanupTimeout)
				triggerErr := remover.RemoveGitLabTriggerAccountForUninstall(rctx, client, lease, owner, repo)
				rcancel()
				if triggerErr != nil {
					result.TokensRevoked = triggersRevoked
					result.Error = errors.Join(fmt.Errorf("removing the GitLab trigger account (%s is kept so a retried uninstall resumes): %w", forge.VarGitLabTriggerAccount, triggerErr), unlockProject())
					progress(fullName, "cleanup", fmt.Sprintf("Failed: %v", triggerErr))
					return result
				}
			}
		}
	}

	progress(fullName, "workflow", "Removing scaffold files")
	if err := commitScaffold(ctx, owner, repo, files, direct, true); err != nil {
		result.Error = errors.Join(fmt.Errorf("removing scaffold files: %w", err), pollerErr, unlockProject())
		progress(fullName, "workflow", fmt.Sprintf("Failed: %v", err))
		return result
	}
	result.WorkflowDeleted = true
	progress(fullName, "workflow", "Scaffold files removed")

	forgeVars := UninstallVarsForForge(cfg.Forge)
	var identityErr error
	if cfg.Forge == ForgeGitLab {
		// The lease taken before webhook teardown is still held, and stays
		// held through the remaining variable, webhook credential secret,
		// and poll-state branch deletions below.
		var cleanup GitLabRoleCleanupResult
		if pollerErr != nil {
			// Reconciliation failed. When a supplied credential's owner is
			// unresolved, cleanup could revoke an administrator's same-named
			// account credentials. Otherwise the managed Poller's Developer
			// membership was not restored or verified, and cleanup would
			// revoke its tokens and retire the rotation state a retry
			// reconciles from. Either way, leave the role identity state in
			// place so a retried uninstall can complete the reconciliation.
			if errors.Is(pollerErr, ErrPollerSuppliedUnresolved) {
				progress(fullName, "cleanup", "Skipping GitLab role identity cleanup: the owner of a supplied GitLab role credential is unresolved")
			} else {
				progress(fullName, "cleanup", "Skipping GitLab role identity cleanup: the Poller identity could not be reconciled; retry the uninstall")
			}
			identityErr = pollerErr
		} else {
			progress(fullName, "cleanup", "Removing GitLab role identity state")
			var cleanupErr error
			cleanup, cleanupErr = CleanupGitLabRoleIdentityLocked(ctx, GitLabRoleCleanupConfig{
				Owner: owner, Repo: repo, Client: client, Tokens: tokens,
				Preflight: cleanupPlan,
			})
			identityErr = cleanupErr
		}
		result.TokensRevoked = cleanup.TokensRevoked + triggersRevoked
		result.VarsDeleted += cleanup.VarsDeleted
		for _, d := range cleanup.Diagnostics {
			progress(fullName, "cleanup", d)
		}
		rest := make([]string, 0, len(forgeVars))
		for _, name := range forgeVars {
			if isGitLabIdentityUninstallVar(name) {
				continue
			}
			rest = append(rest, name)
		}
		forgeVars = rest
	}
	forgeSecrets := UninstallSecretsForForge(cfg.Forge)

	var varsDeleted, secretsDeleted int
	var varErr, secretErr error
	var innerWg sync.WaitGroup

	innerWg.Add(2)
	go func() {
		defer innerWg.Done()
		for _, name := range forgeVars {
			if delErr := client.DeleteRepoVariable(ctx, owner, repo, name); delErr != nil {
				varErr = fmt.Errorf("deleting variable %s: %w", name, delErr)
				return
			}
			varsDeleted++
		}
	}()
	go func() {
		defer innerWg.Done()
		for _, name := range forgeSecrets {
			if delErr := client.DeleteRepoSecret(ctx, owner, repo, name); delErr != nil {
				if name == forge.SecretTriggerToken || name == forge.SecretWebhookSecret || name == forge.SecretTraceSigningKey {
					// The webhook credentials and the trace signing key are
					// not known to any redactor at this point, so an error
					// echoing one must not reach uninstall output; withhold
					// the server text.
					secretErr = safeAPIError("deleting secret "+name, delErr)
				} else {
					secretErr = fmt.Errorf("deleting secret %s: %w", name, delErr)
				}
				return
			}
			secretsDeleted++
		}
	}()
	innerWg.Wait()

	result.VarsDeleted += varsDeleted
	result.SecretsDeleted = secretsDeleted

	var branchErr error
	var dispatchKeyErr error
	if cfg.Forge == ForgeGitLab {
		branchErr = deleteGitLabPollStateBranches(ctx, client, owner, repo)
	} else if cfg.Forge == ForgeGitHub || cfg.Forge == "" {
		keys, markers, err := removeOwnedGitHubDispatchSecret(ctx, client, owner, repo)
		result.SecretsDeleted += keys
		result.VarsDeleted += markers
		dispatchKeyErr = err
	}

	// Release the project lease only after every GitLab resource deletion;
	// a failed release is reported with the cleanup result.
	if joined := errors.Join(identityErr, varErr, secretErr, branchErr, dispatchKeyErr, unlockProject()); joined != nil {
		result.Error = joined
		progress(fullName, "cleanup", fmt.Sprintf("Failed: %v", joined))
		return result
	}

	progress(fullName, "done", fmt.Sprintf("Removed: %d vars, %d secrets", result.VarsDeleted, result.SecretsDeleted))
	return result
}

// deleteGitLabPollStateBranches removes the two poll-state branches created
// at install. A missing branch (never seeded, or already deleted) is not
// an error so uninstall stays idempotent on older installs.
func deleteGitLabPollStateBranches(ctx context.Context, client forge.Client, owner, repo string) error {
	var errs []error
	for _, branch := range gitlabPollStateBranches {
		if err := client.DeleteRef(ctx, owner, repo, "heads/"+branch); err != nil && !errors.Is(err, forge.ErrNotFound) {
			errs = append(errs, fmt.Errorf("deleting poll-state branch %s: %w", branch, err))
		}
	}
	return errors.Join(errs...)
}

// splitOwnerRepo splits "owner/repo" (or "group/subgroup/project" for
// GitLab nested paths) and rejects glob characters. The first segment
// becomes owner; everything after the first "/" becomes repo. Callers
// that accept glob patterns must filter them out before calling this.
//
// Validation uses gitlabRepoNamePattern (2+ segments) rather than the
// stricter two-segment GitHub owner/repo format because splitOwnerRepo
// runs before the forge is resolved; forge-specific validation already
// occurs at install time.
func splitOwnerRepo(fullName string) (string, string, error) {
	if !gitlabRepoNamePattern.MatchString(fullName) {
		return "", "", fmt.Errorf("invalid repo format %q: expected owner/repo[/subgroup/...] using alphanumeric, dash, dot, or underscore characters", fullName)
	}
	parts := strings.SplitN(fullName, "/", 2)
	return parts[0], parts[1], nil
}
