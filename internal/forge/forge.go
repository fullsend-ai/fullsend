// Package forge defines the interface for interacting with git forges
// (GitHub, GitLab, Forgejo). All forge-specific operations flow through
// the Client interface, keeping the rest of the codebase forge-agnostic.
package forge

import (
	"context"
	"crypto/sha1" //nolint:gosec // Git's blob hash algorithm, not used for security
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// ConfigRepoName is the conventional name for the org-level fullsend
// configuration repository. See ADR-0003.
const ConfigRepoName = ".fullsend"

// PerRepoGuardVar is the repo variable set by per-repo install to mark the
// repository as installed.
const PerRepoGuardVar = "FULLSEND_PER_REPO_INSTALL"

// ChangesRequestedMarker is the hidden HTML comment the GitLab review
// bot embeds in REQUEST_CHANGES MR notes. The poller retains bot-authored
// notes that contain this marker, and the dispatch router routes them to
// the fix stage. GitHub uses the native pull_request_review event instead.
// Keep this value in one place so the poster, poller, and router cannot
// silently diverge.
const ChangesRequestedMarker = "<!-- fullsend:changes-requested -->"

// Log-note markers the forge clients embed in the text returned by
// GetWorkflowRunLogs (the behaviour-test ci.Driver exposes the same
// call as GetRunLogs), in band and without an error, when a single job's log (or
// the whole aggregate) could not be fetched in full. The GitHub and
// GitLab clients write these prefixes and pkg/behaviourtest/steps
// matches them (partialLogNotes) to tell a fetch failure or size cap
// from a complete snapshot, so the markers live in this package — the
// one both the writers and the reader import — to keep them from
// drifting apart: a renamed marker is a compile error, not a silent
// misdiagnosis of a run's logs.
const (
	// GitHub job-log notes.
	LogNoteFailedToFetchLogs = "[failed to fetch logs:" // a job's logs could not be fetched
	LogNoteLogsUnavailable   = "[logs unavailable:"     // the log endpoint answered non-200
	LogNoteFailedToReadLogs  = "[failed to read logs:"  // the fetched body could not be read
	LogNoteJobListTruncated  = "[job list truncated:"   // only one page of jobs was read
	LogNoteLogTruncated      = "[log truncated:"        // a job log was cut at the byte cap

	// GitLab trace notes.
	LogNoteErrorFetchingTrace  = "error fetching trace:" // a job's trace could not be fetched
	LogNoteErrorReadingTrace   = "error reading trace:"  // the fetched trace could not be read
	LogNoteAggregateTraceLimit = "aggregate trace limit" // the aggregate byte cap was reached
	LogNoteTraceTruncated      = "trace truncated at"    // a trace was cut at the remaining budget
)

// Repo management variable and secret names.
//
// These constants cover every FULLSEND_* name used by repos install,
// repos status, repos converge, uninstall, and the GitLab poller.
// Using constants instead of bare string literals ensures that
// additions, renames, or typos are caught at compile time.
const (
	// Managed variables — GitHub.
	VarMintURL        = "FULLSEND_MINT_URL"
	VarGCPRegion      = "FULLSEND_GCP_REGION"
	VarReviewClientID = "FULLSEND_REVIEW_CLIENT_ID"
	VarAppSet         = "FULLSEND_APP_SET"

	// VarGCPServiceAccount is the GitLab CI/CD variable naming the
	// service account the agent job impersonates for Vertex inference
	// (config.inference.service_account). Written only when configured;
	// unset keeps direct federated identity.
	VarGCPServiceAccount = "FULLSEND_GCP_SERVICE_ACCOUNT"

	// User-managed OpenAI Workload Identity identifier variables.
	VarOpenAIAudience           = "FULLSEND_OPENAI_AUDIENCE"
	VarOpenAIIdentityProviderID = "FULLSEND_OPENAI_IDENTITY_PROVIDER_ID"
	VarOpenAIServiceAccountID   = "FULLSEND_OPENAI_SERVICE_ACCOUNT_ID"

	// Retired GitLab poller state variables. Superseded by HMAC-signed
	// state.json on fullsend-poll-state-slash / fullsend-poll-state-events.
	// Install and converge neither seed nor migrate them; uninstall
	// deletes any leftovers.
	VarLastPollAtFast     = "FULLSEND_LAST_POLL_AT_FAST"
	VarLastPollAtFull     = "FULLSEND_LAST_POLL_AT_FULL"
	VarLabelState         = "FULLSEND_LABEL_STATE"
	VarDispatchedKeysFast = "FULLSEND_DISPATCHED_KEYS_FAST"
	VarDispatchedKeysFull = "FULLSEND_DISPATCHED_KEYS_FULL"
	VarFailedKeysFast     = "FULLSEND_FAILED_KEYS_FAST"
	VarFailedKeysFull     = "FULLSEND_FAILED_KEYS_FULL"

	// Secrets — both forges.
	SecretGCPProjectID   = "FULLSEND_GCP_PROJECT_ID"
	SecretGCPWIFProvider = "FULLSEND_GCP_WIF_PROVIDER"

	// Secrets — GitLab only.
	SecretForgeToken = "FULLSEND_FORGE_TOKEN"

	// Optional GitLab role credentials (docs/contributing/gitlab-role-credentials.md).
	// These are absent on an installation that has not yet completed role
	// provisioning; FULLSEND_FORGE_TOKEN may still be present as leftover
	// state from an installation predating the role-only model, but current
	// runtime jobs require their selected role credential and fail closed
	// when it is missing: gitlabroles.Resolve returns ErrUnconfigured, and
	// select-gitlab-role-token.sh errors out rather than falling back to
	// FULLSEND_FORGE_TOKEN. requiredSecretsForForge (internal/repos)
	// deliberately omits these secrets, so probe/converge do not treat
	// their absence as health drift; GitLab role readiness is tracked
	// separately through the role registry/status path
	// (gitlabroles.CheckBuiltinReadiness, `repos status`). Built-in names
	// are fixed; custom roles derive FULLSEND_GITLAB_ROLE_<NAME>_TOKEN.
	// Provisioning is #7498; job routing is #7499
	// (`internal/gitlabroles.Select`).
	SecretGitLabPollerToken  = "FULLSEND_GITLAB_POLLER_TOKEN"
	SecretGitLabAnalystToken = "FULLSEND_GITLAB_ANALYST_TOKEN"
	SecretGitLabCoderToken   = "FULLSEND_GITLAB_CODER_TOKEN"

	// SecretDispatch is the shared HMAC secret used to sign dispatch
	// variables and poll-state documents. GitLab install/converge
	// auto-provisions it as a masked, protected CI/CD variable so
	// signing is on by default; see poll.EnsureDispatchSecret.
	SecretDispatch = "FULLSEND_DISPATCH_SECRET"
	// VarDispatchSecretCreatedAt records when Fullsend created the GitHub
	// dispatch secret. Uninstall compares it with the live secret metadata.
	VarDispatchSecretCreatedAt = "FULLSEND_DISPATCH_SECRET_CREATED_AT"

	// SecretTriggerToken is the GitLab pipeline trigger token used by
	// the webhook fast-path dispatcher. Provisioned as a masked,
	// protected CI/CD variable. Never logged.
	SecretTriggerToken = "FULLSEND_TRIGGER_TOKEN"

	// SecretWebhookSecret is the GitLab project-webhook secret
	// (X-Gitlab-Token) used by the webhook fast-path. Provisioned as a
	// masked, protected CI/CD variable. Never logged.
	SecretWebhookSecret = "FULLSEND_WEBHOOK_SECRET"

	// OpenAI static-key secret (ADR 0092). `fullsend repos install`
	// writes it on GitHub and GitLab for repositories whose inference.auth
	// is openai-api-key, and probe/converge require it for those repos
	// only — it is never part of requiredSecrets/requiredSecretsForForge.
	// GitHub uninstall deletes it if present so a torn-down repo doesn't
	// keep a long-lived key around. GitLab CI maps it to OPENAI_API_KEY
	// for the job. GitLab uninstall deletes this prefixed key too;
	// GitLab's unprefixed, potentially-shared OPENAI_API_KEY CI/CD
	// variable is no longer read by the job and is never deleted — see
	// gitlabUninstallSecrets in internal/repos/uninstall.go.
	SecretOpenAIAPIKey = "FULLSEND_OPENAI_API_KEY"
	// SecretInferenceGatewayAPIKey is the inference gateway's API key for
	// inference.gateway.auth api-key (ADR 0138): a forge secret (GitHub) or
	// masked CI/CD variable (GitLab) the runner reads under this name.
	// Setup does not write it; the repository admin sets it.
	SecretInferenceGatewayAPIKey = "FULLSEND_INFERENCE_GATEWAY_API_KEY"
	// SecretGitHubRunnerSecrets carries runner secrets to host-side scripts on
	// GitHub (ADR 0136): a JSON object of name → value that the shim forwards
	// and the composite action stages for the run step. It is optional; setup
	// does not write it, and an admin sets it as a repository or organization
	// secret.
	SecretGitHubRunnerSecrets = "FULLSEND_GITHUB_RUNNER_SECRETS"

	// Jira credentials (#9076). `fullsend repos install` writes them on
	// GitHub and GitLab from --jira-token and --jira-email for
	// repositories whose effective Jira discovery is enabled (a Jira
	// entity source with discovery enabled, including
	// tracker.jira.poll.enabled: true normalized in memory). An
	// omitted flag preserves the existing secret. Disabling polling does
	// not delete them, since other Jira consumers may still need them.
	// The token is a bearer credential and is never stored unmasked; the
	// account email is optional.
	SecretJiraToken = "FULLSEND_JIRA_TOKEN"
	SecretJiraEmail = "FULLSEND_JIRA_EMAIL"
	// Jira OAuth 2.0 client credentials of an Atlassian service account
	// (#9176), written by `fullsend repos install` from --jira-client-id
	// and --jira-client-secret instead of the token. The client secret is
	// never stored unmasked.
	SecretJiraClientID     = "FULLSEND_JIRA_CLIENT_ID"
	SecretJiraClientSecret = "FULLSEND_JIRA_CLIENT_SECRET"

	// SecretTraceSigningKey is the trace-context signing key (ADR 0154).
	// config.TraceSigningKeySecret is the same literal.
	SecretTraceSigningKey = "FULLSEND_TRACE_SIGNING_KEY"
	// VarTraceSigningKeyID is the repository variable in which repos install
	// records which key SecretTraceSigningKey holds, because a secret cannot
	// be read back: the key ID (tracecontext.FormatKeyID) of the seed install
	// last confirmed writing (ADR 0154). Install deletes it before a seed
	// write and sets it after, so it never names a key whose seed the secret
	// no longer holds, apart from overlapping installs. It holds no key
	// material. Install writes it on GitHub only.
	VarTraceSigningKeyID = "FULLSEND_TRACE_SIGNING_KEY_ID"

	// Legacy uninstall-only variables — GitLab.
	VarLegacyBotTokenSecret = "FULLSEND_BOT_TOKEN_SECRET"
	VarLegacySA             = "FULLSEND_SA"
	VarLegacyWIFProvider    = "FULLSEND_WIF_PROVIDER"
	VarLegacyForge          = "FULLSEND_FORGE"

	// Poll/CI runtime variables.
	VarDispatchHMAC   = "FULLSEND_DISPATCH_HMAC"
	VarPollJobURL     = "FULLSEND_POLL_JOB_URL"
	VarPollMode       = "FULLSEND_POLL_MODE"
	VarGitLabBotToken = "FULLSEND_GITLAB_BOT_TOKEN"

	// VarGitLabDispatchRoute is the job-local selector the GitLab poll and
	// dispatcher job scripts export for `fullsend poll` (#8438). It is never
	// a CI/CD variable: the scripts derive it from the pinned pipeline's
	// creator. "child-pipeline" starts agent pipelines with CI_JOB_TOKEN
	// through the pipeline trigger API (source "pipeline"); unset or "api"
	// keeps the Poller credential and the pipelines API (source "api").
	VarGitLabDispatchRoute = "FULLSEND_GITLAB_DISPATCH_ROUTE"
	// GitLabDispatchRouteChildPipeline is the VarGitLabDispatchRoute value
	// that selects the CI_JOB_TOKEN child-pipeline dispatch route.
	GitLabDispatchRouteChildPipeline = "child-pipeline"
	// GitLabDispatchRouteAPI is the VarGitLabDispatchRoute value that keeps
	// the Poller-credential pipelines API dispatch route.
	GitLabDispatchRouteAPI = "api"
	// VarGitLabAnalystUserID is the job-local numeric GitLab user ID of the
	// registered Analyst identity, which the GitLab poll and dispatcher job
	// scripts resolve with the Analyst credential before blanking it and
	// export for `fullsend poll` (#8807). It is never a CI/CD variable.
	// Unset means unknown: no changes-requested marker reaches the fix
	// stage.
	VarGitLabAnalystUserID = "FULLSEND_GITLAB_ANALYST_USER_ID"

	// VarGitLabBotUserIDs is the protected, unmasked, comma-separated list of
	// numeric GitLab user IDs of the managed accounts whose notes the
	// dispatcher driver always ignores as bot-authored: the Poller (the job's
	// own credential) and the Analyst. `repos install` writes it on every run
	// (#10174). The dispatcher job script reads it before the CLI install to
	// end the job early for such a note create. It is a drop-only hint, never
	// a routing or admission input: a missing, empty or malformed value drops
	// nothing, and a trigger or pipeline variable can override it.
	VarGitLabBotUserIDs = "FULLSEND_GITLAB_BOT_USER_IDS"

	// VarGitLabCoderUserID is the job-local numeric GitLab user ID of the
	// registered Coder identity, which the GitLab poll and dispatcher job
	// scripts resolve with the Coder credential before blanking it and
	// export for `fullsend poll` (#7421). It is never a CI/CD variable.
	// Unset means unknown: the poller classifies no MR author as the
	// coder, so every bot-triggered changes-requested marker requires the
	// fullsend-fix opt-in label (fail closed).
	VarGitLabCoderUserID = "FULLSEND_GITLAB_CODER_USER_ID"

	// VarGitLabRoleRegistry is the administrator-controlled GitLab role
	// registry (JSON policy and credential *references*, never raw
	// secret values). Absent or empty means built-in roles only. Must
	// be a protected CI/CD variable, not repository or merge-request
	// content. See internal/gitlabroles.
	VarGitLabRoleRegistry = "FULLSEND_GITLAB_ROLE_REGISTRY"

	// VarGitLabRoleRotation is the protected, unmasked rotation-state
	// document (per-role lock, token IDs, expiry dates, phase). It
	// never stores token values. See internal/gitlabroles and #7500.
	VarGitLabRoleRotation = "FULLSEND_GITLAB_ROLE_ROTATION"

	// VarGitLabPollerGenerations is the protected, unmasked Poller
	// identity-generation document (current, pending, and retiring Poller
	// account IDs and the pending generation's handoff phase). It never
	// stores token values. Not yet written by any command. See #8210.
	VarGitLabPollerGenerations = "FULLSEND_GITLAB_POLLER_GENERATIONS"

	// VarGitLabTriggerAccount is the protected, unmasked ledger for the
	// trigger-only GitLab service account (account, bootstrap PAT,
	// deploy-key and branch-grant, and pipeline trigger token IDs, plus
	// the lifecycle phase). It never stores token values or private keys.
	// Written by repos install and removed by repos uninstall only after
	// every resource it records is gone; see #8437 and #8438.
	VarGitLabTriggerAccount = "FULLSEND_GITLAB_TRIGGER_ACCOUNT"

	// VarGitLabDispatchActivation is the protected, unmasked activation record
	// for the trigger-account dispatch route (#8438). It is a separate variable
	// rather than a ledger field because every released decoder of
	// FULLSEND_GITLAB_TRIGGER_ACCOUNT rejects unknown fields before it reads the
	// ledger version, so a new ledger field would make an older CLI fail on an
	// activated project. The record binds to the exact ledger generation (nonce
	// and resource IDs) it was written for, so any lifecycle change, including
	// one made by an older CLI that does not know this variable, leaves it
	// stale and the scaffold falls back to the Poller route. It never stores
	// token values.
	VarGitLabDispatchActivation = "FULLSEND_GITLAB_DISPATCH_ACTIVATION"

	// SecretGitLabTriggerAccountToken is the pipeline trigger token owned by
	// the trigger-only service account. It is stored as a masked, protected
	// CI/CD variable. While the dispatch route of #8438 is activated, the
	// managed webhook embeds it in its trigger URL in place of
	// FULLSEND_TRIGGER_TOKEN (#8509). Never logged and never written to the
	// ledger.
	SecretGitLabTriggerAccountToken = "FULLSEND_GITLAB_TRIGGER_ACCOUNT_TOKEN"
)

// GitLab CI pipeline-variable minimum-override roles.
//
// These are the documented values of GitLab's
// ci_pipeline_variables_minimum_override_role project setting
// (GitLab >= 17.1). The setting is a minimum-role gate: only identities
// at that role or above may pass user-defined variables on pipeline
// create/trigger. GitHub has no equivalent; its client returns
// ErrNotSupported.
const (
	// PipelineVarOverrideNoOneAllowed rejects every user-defined pipeline
	// variable, including those sent by an Owner PAT via CreatePipeline.
	PipelineVarOverrideNoOneAllowed = "no_one_allowed"
	PipelineVarOverrideDeveloper    = "developer"
	PipelineVarOverrideMaintainer   = "maintainer"
	PipelineVarOverrideOwner        = "owner"
)

// ErrInvalidPipelineVarOverrideRole indicates that a caller supplied a
// value for ci_pipeline_variables_minimum_override_role that is not one of
// the four documented roles.
var ErrInvalidPipelineVarOverrideRole = errors.New("invalid pipeline variable override role")

// ValidatePipelineVarOverrideRole reports an error if role is not one of
// the documented ci_pipeline_variables_minimum_override_role values
// (PipelineVarOverrideNoOneAllowed, PipelineVarOverrideDeveloper,
// PipelineVarOverrideMaintainer, PipelineVarOverrideOwner). Shared by the
// GitLab LiveClient and FakeClient so both reject typos and unknown values
// the same way before persisting or sending them.
func ValidatePipelineVarOverrideRole(role string) error {
	switch role {
	case PipelineVarOverrideNoOneAllowed, PipelineVarOverrideDeveloper, PipelineVarOverrideMaintainer, PipelineVarOverrideOwner:
		return nil
	default:
		return fmt.Errorf("%w: %q", ErrInvalidPipelineVarOverrideRole, role)
	}
}

// ErrNotFound indicates a requested resource was not found on the forge.
var ErrNotFound = errors.New("not found")

// IsNotFound reports whether err indicates a resource was not found.
func IsNotFound(err error) bool {
	return errors.Is(err, ErrNotFound)
}

// ErrJobsListingNotFoundFirstPage reports that a workflow run's jobs
// listing returned not found on its first page. Forges have been observed
// to do this for runs that have not started; the cause is unverified (see
// https://github.com/fullsend-ai/fullsend/issues/9124). The sentinel
// describes the response shape only and does not establish that the
// listing — or the run — is absent: callers may treat it as absence only
// when the run status independently shows the run has not started.
//
// Adapters attach it only to first-page not-founds. A not-found on a later
// page means the listing was already partially readable and may hold a
// completed job, so it never carries this sentinel.
var ErrJobsListingNotFoundFirstPage = errors.New("workflow run jobs listing not found on first page")

// ErrAlreadyExists indicates that the resource already exists.
var ErrAlreadyExists = errors.New("already exists")

// IsAlreadyExists reports whether err indicates a duplicate resource.
func IsAlreadyExists(err error) bool {
	return errors.Is(err, ErrAlreadyExists)
}

// ErrConflict indicates that a conditional write was rejected because
// the target changed since the caller read it (see UpdateFileIfMatch).
var ErrConflict = errors.New("conflict")

// IsConflict reports whether err indicates a rejected conditional write.
func IsConflict(err error) bool {
	return errors.Is(err, ErrConflict)
}

// GitBlobSHA returns the Git blob object ID (SHA-1) of content: the
// expectedSHA UpdateFileIfMatch compares against the stored file.
func GitBlobSHA(content []byte) string {
	// Git blob IDs use SHA-1 for compatibility with forge APIs.
	// nosemgrep: go.lang.security.audit.crypto.use-of-sha1
	h := sha1.New() //nolint:gosec // Git's blob hash algorithm, not used for security
	fmt.Fprintf(h, "blob %d\x00", len(content))
	h.Write(content)
	return hex.EncodeToString(h.Sum(nil))
}

// ErrBranchProtected indicates that a ref update failed because the
// target branch has protection rules that prevent direct pushes.
var ErrBranchProtected = errors.New("branch is protected")

// IsBranchProtected reports whether err indicates a branch protection failure.
func IsBranchProtected(err error) bool {
	return errors.Is(err, ErrBranchProtected)
}

// ErrNonFastForward indicates that a commit-files operation failed due to
// a concurrent modification race. This includes ref updates rejected as
// non-fast-forward and stale-object errors (e.g. "Tree SHA does not exist")
// that occur when the base tree changes between read and write.
// commitFilesWithRetry uses this as the canonical retriable signal.
var ErrNonFastForward = errors.New("non-fast-forward update")

// IsNonFastForward reports whether err indicates a non-fast-forward rejection.
func IsNonFastForward(err error) bool {
	return errors.Is(err, ErrNonFastForward)
}

// ErrForbidden indicates that the operation was denied due to
// insufficient permissions (e.g., the user lacks push access).
var ErrForbidden = errors.New("forbidden")

// IsForbidden reports whether err indicates a permission denial.
func IsForbidden(err error) bool {
	return errors.Is(err, ErrForbidden)
}

// ErrSignedCommitsRequired indicates that a commit was rejected because
// the repository's rules require verified signatures and the commit is
// not signed. Implementations wrap it together with ErrBranchProtected so
// existing protection handling still applies, while callers can name the
// actual rule instead of a generic protection message.
var ErrSignedCommitsRequired = errors.New("signed commits required")

// IsSignedCommitsRequired reports whether err indicates a rejection by a
// rule that requires signed commits.
func IsSignedCommitsRequired(err error) bool {
	return errors.Is(err, ErrSignedCommitsRequired)
}

// UnverifiedScopesError is returned by ListInheritedRepoVariables together
// with the variables that could be read when some inherited scopes (ancestor
// groups, the instance) could not be inspected. Those scopes are unknown, not
// verified empty: a caller that needs the effective variable set must not
// treat their variables as absent.
type UnverifiedScopesError struct {
	// Scopes names each scope that could not be inspected.
	Scopes []string
}

// Error implements error.
func (e *UnverifiedScopesError) Error() string {
	return "could not inspect inherited variable scopes: " + strings.Join(e.Scopes, ", ")
}

// UnverifiedScopes returns the scopes named by an UnverifiedScopesError in
// err's chain, or nil when there is none.
func UnverifiedScopes(err error) []string {
	var scopesErr *UnverifiedScopesError
	if errors.As(err, &scopesErr) {
		return scopesErr.Scopes
	}
	return nil
}

// ErrTreeTruncated indicates that the repository's Git tree is too large
// to retrieve in a single API call. Callers that receive this error should
// fall back to per-path existence checks.
var ErrTreeTruncated = errors.New("tree truncated")

// IsTreeTruncated reports whether err indicates a truncated tree response.
func IsTreeTruncated(err error) bool {
	return errors.Is(err, ErrTreeTruncated)
}

// ErrDiffListingTruncated indicates that a forge returned a safety-capped
// file-diff listing. Callers that need a complete diff must fail open, while
// callers that only need the available hunks may still use the returned
// entries.
var ErrDiffListingTruncated = errors.New("pull request file diff listing truncated")

// ErrPaginationLimit indicates that a listing reached its safety page cap
// before the complete result could be retrieved.
var ErrPaginationLimit = errors.New("pagination limit reached")

// ErrNoChanges indicates that a change proposal could not be created
// because there are no differences between the head and base branches.
var ErrNoChanges = errors.New("no changes between branches")

// IsNoChanges reports whether err indicates a no-diff PR creation attempt.
func IsNoChanges(err error) bool {
	return errors.Is(err, ErrNoChanges)
}

// ErrNotFork indicates that a repository with the requested fork name
// already exists but is not a fork of the expected source repository.
var ErrNotFork = errors.New("repository exists but is not a fork of the source")

// IsNotFork reports whether err indicates a non-fork name collision.
func IsNotFork(err error) bool {
	return errors.Is(err, ErrNotFork)
}

// IsTransient reports whether err represents a transient failure that
// may succeed on retry. It checks for:
//   - non-fast-forward race conditions (ErrNonFastForward)
//   - forge-specific API errors that self-report transient-ness via the
//     transientReporter interface (e.g., HTTP 429, 500–504)
//   - HTTP client/network timeouts
//   - unexpected connection closures (io.EOF, io.ErrUnexpectedEOF)
//
// Callers can use this to decide whether retrying an operation is
// worthwhile before falling back to a log-and-continue strategy.
func IsTransient(err error) bool {
	if err == nil {
		return false
	}
	if IsNonFastForward(err) {
		return true
	}
	// Forge-specific error types (github.APIError, gitlab.APIError,
	// jira.APIError) implement this interface to self-report whether
	// the status code indicates a transient server-side failure.
	type transientReporter interface {
		IsTransient() bool
	}
	var te transientReporter
	if errors.As(err, &te) {
		return te.IsTransient()
	}
	// Context cancellation / deadline errors are not transient —
	// they reflect caller intent, not a server-side failure.
	// context.DeadlineExceeded implements Timeout() bool (returning
	// true), so this guard must come before the Timeout() check.
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	// HTTP client timeout (e.g. net/http.Client.Timeout exceeded).
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return true
	}
	// Unexpected connection closure — the server dropped the connection
	// before a full response was read. Common under load or during
	// transient GCP/GitHub infrastructure issues.
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	return false
}

// IsDefinitiveRejection reports whether err shows the forge rejected a
// request before acting on it (for example an HTTP 4xx response), so the
// operation certainly did not happen. Any other failure of a mutating call
// (a timeout, a dropped connection, a 5xx, an undecodable response) is
// ambiguous: the forge may have completed the operation before the caller
// lost the answer. Forge-specific error types implement
// IsDefinitiveRejection() bool to report this.
func IsDefinitiveRejection(err error) bool {
	if err == nil {
		return false
	}
	type rejectionReporter interface {
		IsDefinitiveRejection() bool
	}
	var re rejectionReporter
	if errors.As(err, &re) {
		return re.IsDefinitiveRejection()
	}
	return false
}

// ErrNotSupported indicates that the forge implementation does not
// support the requested operation.
var ErrNotSupported = errors.New("operation not supported by this forge")

// IsNotSupported reports whether err indicates an unsupported operation.
func IsNotSupported(err error) bool {
	return errors.Is(err, ErrNotSupported)
}

// ProjectLeaser is implemented by clients that can take a project-scoped
// lease shared by every installer process, whatever host it runs on. A lease
// is a named record the forge creates atomically only when it is absent, so
// two holders can never both succeed. Callers use it to serialize
// multi-request transactions that a process-local mutex cannot protect.
type ProjectLeaser interface {
	// AcquireProjectLease creates the lease named name with the given holder
	// value. It reports false, without error, when the lease already exists.
	AcquireProjectLease(ctx context.Context, owner, repo, name, holder string) (bool, error)
	// ReleaseProjectLease removes the lease only while it still carries
	// holder. A lease that is gone or held by someone else is left alone.
	// The holder check and the removal are not guaranteed to be atomic: a
	// backend without a conditional delete (GitLab CI variables) can remove a
	// newer holder's lease if the lease is replaced and re-acquired between
	// the check and the removal. Callers must therefore never take over a
	// lease while a previous holder may still release it.
	ReleaseProjectLease(ctx context.Context, owner, repo, name, holder string) error
}

// SecretProtection describes the exposure controls on an existing repo
// secret. Forges that always encrypt and mask secrets report both true.
type SecretProtection struct {
	// Exists reports whether the secret is present.
	Exists bool
	// Masked reports that the forge redacts the value in job logs.
	Masked bool
	// Protected reports that the value is only exposed to jobs on
	// protected branches and tags.
	Protected bool
	// FileType reports that the secret is a file-type variable, whose
	// value jobs receive as a temporary file path rather than the value.
	// Forges without variable types always report false.
	FileType bool
	// EnvironmentScoped reports that the secret is limited to specific
	// environments, so jobs that declare no environment do not receive
	// it. Forges without environment scopes always report false.
	EnvironmentScoped bool
	// CreatedAt and UpdatedAt are the forge's timestamps when available.
	CreatedAt time.Time
	UpdatedAt time.Time
}

// RepoSecretCreationReporter is implemented by forges that distinguish a
// new secret from an update in the write response.
type RepoSecretCreationReporter interface {
	CreateOrUpdateRepoSecret(ctx context.Context, owner, repo, name, value string) (created bool, err error)
}

// Repository represents a repository on a git forge.
type Repository struct {
	ID            int64
	Name          string
	FullName      string
	DefaultBranch string
	Private       bool
	Archived      bool
	Fork          bool
	// ParentFullName is the immediate upstream owner/repo for a GitHub fork returned by GetRepo.
	ParentFullName string
	// Visibility is the forge's own visibility level. GitLab reports
	// "private", "internal" or "public", and its adapter sets Private for
	// internal projects too, so a caller that needs members-only access must
	// check Visibility. Populated by the GitLab adapter; other forges leave
	// it empty.
	Visibility string
	// Description is the repository description. Populated by CreateRepo
	// and GetRepo; list operations may leave it empty.
	Description string
	// CIConfigPath is the project's configured CI configuration path, as
	// reported by GitLab (ci_config_path). Empty means the default
	// .gitlab-ci.yml at the repository root. Other forges leave it empty.
	CIConfigPath string
	// CreatedAt is when the repository was created. Populated by the
	// GitHub CreateRepo and GetRepo; zero when the forge did not report it.
	CreatedAt time.Time
}

// ChangeProposal represents a pull request or merge request.
type ChangeProposal struct {
	URL   string
	Title string
	// Number is the display number: GitHub's per-repo PR number or
	// GitLab's per-project MR IID. It is not a stable identity.
	Number int
	// ID is the immutable forge database ID of the change proposal:
	// GitHub's REST pull-request id or GitLab's database merge-request
	// id (not the IID). It is 0 when the adapter did not capture one.
	// A GitHub PR's issue-space id is not its change-proposal identity.
	ID   int64
	Head string
	// HeadRepo identifies the repository the head branch lives in, as
	// "owner/repo" on both GitHub and GitLab (GitLab resolves a fork's
	// numeric source project ID to its path_with_namespace). Empty when
	// the forge doesn't report it (e.g. a deleted fork, or a GitLab fork
	// the caller cannot read). Used to tell a
	// same-named branch in an unrelated fork apart from one in the repo
	// actually being checked, since Head alone is just a bare ref name.
	HeadRepo string
	Base     string
	Author   string // login of the user who opened the PR/MR
}

// PullRequestInfo carries branch/repo context for dispatch enrichment.
type PullRequestInfo struct {
	Number   int
	HTMLURL  string
	HeadRepo string
	BaseRepo string
	HeadRef  string
	BaseRef  string
	HeadSHA  string
	BaseSHA  string
	// ChangedFiles is the forge-reported total used to prove that a paginated
	// file-diff listing is complete. Zero means the forge did not report it.
	ChangedFiles int
	AuthorID     string
	IsFork       bool
}

// WorkflowRun represents a CI/CD workflow execution.
type WorkflowRun struct {
	ID         int
	RunAttempt int // Attempt number for a rerunnable execution; zero when unavailable.
	Name       string
	Event      string // GitHub trigger event, e.g. "issues", "issue_comment"
	Status     string // "queued", "in_progress", "completed"
	Conclusion string // "success", "failure", "cancelled", etc.
	HTMLURL    string
	CreatedAt  string
	// Path is the run's workflow file, e.g. ".github/workflows/fullsend.yaml".
	// Only populated by ListRecentWorkflowRuns, which lists runs of every
	// workflow; other run reads leave it empty.
	Path string
}

// WorkflowJob represents a job within a workflow run.
type WorkflowJob struct {
	ID         int
	RunAttempt int // Execution attempt containing this job; zero when unavailable.
	Name       string
	Status     string // "queued", "in_progress", "completed"
	Conclusion string // "success", "failure", "cancelled", etc.
}

// WorkflowArtifact is a file bundle uploaded by a workflow run.
type WorkflowArtifact struct {
	ID   int
	Name string
}

// RepositoryArtifact is an artifact stored for a repository, with metadata.
type RepositoryArtifact struct {
	ID            int
	Name          string
	CreatedAt     string
	WorkflowRunID int
}

// Workflow represents a workflow definition registered with the forge.
type Workflow struct {
	ID    int
	Name  string
	Path  string
	State string // "active", "disabled", etc.
}

// Annotation represents a check-run annotation (e.g. from ::notice:: or
// ::warning:: workflow commands).
type Annotation struct {
	Level   string // "notice", "warning", "failure"
	Message string
}

// Issue represents a forge issue.
type Issue struct {
	// IsPullRequest identifies pull requests returned by GitHub's issues
	// endpoint. Populated by GetIssue; issue lifecycle operations must reject them.
	IsPullRequest bool
	// Number is the display number: GitHub's per-repo issue number or
	// GitLab's per-project IID. It is not a stable identity.
	Number int
	// ID is the immutable forge database ID of the issue: GitHub's REST
	// id or GitLab's database id (not the IID). It is 0 when the adapter
	// did not capture one; trace admission treats that as unresolved
	// identity rather than guessing.
	// For a GitHub PR number, GetIssue returns the issue-space id, not the
	// pull-request id. Never use it as KindChangeProposal identity; resolve
	// the pull-request id through a trusted pull-request read instead.
	ID     int64
	Title  string
	Body   string
	URL    string
	Labels []string
	// State is "open" or "closed". It is only populated by GetIssue and
	// SearchIssuesByTitle; other issue reads leave it empty.
	State string
	// StateReason is GitHub's state_reason: "completed", "not_planned"
	// or "duplicate" for a closed issue, "reopened" or empty otherwise.
	// GitLab does not report one. Only populated by GetIssue.
	StateReason string
	// CreatedAt is the issue's creation time as the forge reports it
	// (RFC 3339). Only populated by GetIssue.
	CreatedAt string
	// Confidential is GitLab's per-issue restriction. GitHub issues
	// follow repository visibility, so this is always false there.
	// Populated by GetIssue.
	Confidential bool
	// UpdatedAt is the issue's last update time as the forge reports it
	// (RFC 3339). Only populated by GetIssue.
	UpdatedAt string
	// Author is the login (GitHub) or username (GitLab) of the account
	// that opened the issue; empty when the forge did not report one.
	// Only populated by GetIssue.
	Author string
	// Assignees are the logins (GitHub) or usernames (GitLab) of the
	// issue's assignees. Only populated by GetIssue.
	Assignees []string
}

// Issue states accepted by IssueTitleQuery.State.
const (
	IssueStateOpen   = "open"
	IssueStateClosed = "closed"
	IssueStateAll    = "all"
)

// IssueTitleQuery describes a bounded issue search by title words (see
// Client.SearchIssuesByTitle). It carries plain words, never provider
// query syntax: implementations build, quote, and escape the provider
// query themselves.
type IssueTitleQuery struct {
	// Terms are words every candidate's title must contain. Callers pass
	// lowercase words made only of letters and digits, so no provider
	// tokenizes them differently from the title it indexed. An empty
	// Terms lists every issue in State.
	Terms []string
	// State is IssueStateOpen, IssueStateClosed, or IssueStateAll.
	State string
	// MaxResults bounds the candidates read. It must be positive.
	MaxResults int
}

// IssueSearchResult is the outcome of Client.SearchIssuesByTitle.
type IssueSearchResult struct {
	// Issues are the candidates read, excluding pull and merge requests,
	// with Number, ID, Title, URL, and State populated. They are
	// candidates, not matches: callers compare titles themselves.
	Issues []Issue
	// Complete is true only when the forge reported that no candidate
	// exists beyond Issues. A search stopped by MaxResults, by a
	// provider result cap, or reported incomplete by the provider is not
	// complete, and its Issues cannot prove that a title is absent.
	Complete bool
}

// LabelDefinition describes a repository (GitHub) or project (GitLab) label
// for CreateLabel.
type LabelDefinition struct {
	Name string
	// Color is six hexadecimal digits without a leading "#" (e.g.
	// "0e8a16"). Empty uses the forge's default label color.
	Color string
	// Description is the label's description. Empty sets none.
	Description string
}

// PullRequestAuthorizationContext carries PR fields used by the e2e CI
// authorization gate (author identity, label set, frozen updated_at).
type PullRequestAuthorizationContext struct {
	AuthorLogin string
	UpdatedAt   string
	Labels      []string
}

// IssueLabelEvent is a labeled timeline event on an issue or pull request.
type IssueLabelEvent struct {
	LabelName  string
	ActorLogin string
	CreatedAt  string
}

// GitHubCollaboratorPermissionDetail is the raw collaborator permission API
// subset used by the e2e gate's strict role_name/permission cross-check.
type GitHubCollaboratorPermissionDetail struct {
	RoleName   string
	Permission string
}

// IssueComment represents a comment on an issue.
type IssueComment struct {
	ID      int
	NodeID  string
	HTMLURL string
	Body    string
	Author  string
	// AppClientID is populated when the forge identifies the GitHub App that
	// authored the comment. It is empty for other forges or ordinary users.
	AppClientID string
	CreatedAt   string
	// IssueNumber is the issue or pull request number the comment belongs to.
	// GitHub populates this from the comment's issue_url field.
	IssueNumber int
}

// Reaction represents an emoji reaction on an issue, pull request,
// or comment.
type Reaction struct {
	ID      int64
	Content string // e.g. "+1", "-1", "laugh", "confused", "heart", "hooray", "rocket", "eyes"
	User    string // login of the user who added the reaction
}

// PullRequestReview represents a formal review on a pull request.
type PullRequestReview struct {
	ID          int
	NodeID      string
	User        string
	State       string // "APPROVED", "CHANGES_REQUESTED", "COMMENTED", "DISMISSED"
	Body        string
	SubmittedAt string
	// CommitID is the commit the review was submitted against, when the forge
	// reports it.
	CommitID string
}

// ReviewComment represents an inline comment on a specific line of a
// pull request diff. These are submitted as part of a formal PR review
// via the GitHub "Create a review" API.
//
// When Line is 0, the comment is attached to the file as a whole rather
// than a specific line. This is used for findings that reference a file
// in the diff but a line outside any diff hunk. Forge implementations
// translate Line==0 into the appropriate API representation (e.g.,
// GitHub's subject_type: "file").
type ReviewComment struct {
	Path string // relative file path in the repository
	Line int    // line number in the diff (right side); 0 for file-level comments
	Body string // comment body (Markdown)
}

// ReviewThreadComment is a comment belonging to a pull-request review thread.
// AuthorType is the forge's actor type (for example, "Bot" or "User").
type ReviewThreadComment struct {
	Author             string              `json:"author"`
	AuthorType         string              `json:"author_type"`
	AuthorRole         normevent.ActorRole `json:"author_role"`
	AuthorRoleVerified bool                `json:"author_role_verified"`
	Body               string              `json:"body"`
	CreatedAt          string              `json:"created_at"`
}

// DiffSide identifies which side of a diff a review-thread position refers to.
// Left is the old (base) version of the file; right is the new (head)
// version.
type DiffSide string

const (
	// DiffSideLeft is the old (base) side of the diff.
	DiffSideLeft DiffSide = "left"
	// DiffSideRight is the new (head) side of the diff.
	DiffSideRight DiffSide = "right"
)

// ReviewThread represents the resolution state and comments of a pull-request
// review thread. Forges that do not expose review threads return
// ErrNotSupported.
//
// Position fields use one contract across forges; a nil value means the forge
// did not report that value. Line numbers on a side are line numbers in that
// side's version of the file.
type ReviewThread struct {
	ID         string `json:"id"`
	IsResolved bool   `json:"is_resolved"`
	Path       string `json:"path"`
	// Side is the diff side Line (and OriginalLine) refers to. Nil when the
	// thread has no diff position.
	Side *DiffSide `json:"side"`
	// Line is the last line of the thread's range on Side in the current
	// diff. Nil when the thread no longer maps onto the current diff (for
	// example an outdated GitHub thread) or has no line position.
	Line *int `json:"line"`
	// StartSide and StartLine give the first line of a multi-line range.
	// Both are nil for single-line threads. StartLine is nil for an outdated
	// multi-line thread, while StartSide may still be set.
	StartSide *DiffSide `json:"start_side"`
	StartLine *int      `json:"start_line"`
	// OriginalLine is the line on Side, and OriginalStartLine is the start
	// line on StartSide, in the diff the thread was created against. For
	// cross-side ranges the two belong to different file versions. Nil when
	// the forge does not report the original position (GitLab).
	OriginalLine      *int `json:"original_line"`
	OriginalStartLine *int `json:"original_start_line"`
	// OldLine and NewLine are the current position's line numbers in the
	// old (left) and new (right) file. A removed line has only OldLine, an
	// added line only NewLine, and an unchanged context line may have both
	// when the forge reports them (GitLab). GitHub reports one side only.
	OldLine *int `json:"old_line"`
	NewLine *int `json:"new_line"`
	// IsOutdated reports whether the forge marks the thread as outdated by
	// later pushes. Nil when the forge does not expose outdated state
	// (GitLab); a nil NewLine alone never implies an outdated thread.
	IsOutdated             *bool                 `json:"is_outdated"`
	ResolvedBy             string                `json:"resolved_by"`
	ResolvedByType         string                `json:"resolved_by_type"`
	ResolvedByRole         normevent.ActorRole   `json:"resolved_by_role"`
	ResolvedByRoleVerified bool                  `json:"resolved_by_role_verified"`
	Comments               []ReviewThreadComment `json:"comments"`
	CommentsTruncated      bool                  `json:"comments_truncated"`
}

// ReviewThreadPage contains a complete fetch of a pull request's review
// threads. Truncated is true when the implementation hit its safety cap.
type ReviewThreadPage struct {
	Threads   []ReviewThread `json:"threads"`
	Truncated bool           `json:"truncated"`
}

// PullRequestFileDiff represents a file changed in a pull request along
// with its unified diff patch. The patch may be empty for binary files,
// rename-only changes, or when the forge cannot represent the full diff.
// PreviousPath is populated only for renames. Status is normalized across
// forges to added, removed, renamed, or modified.
type PullRequestFileDiff struct {
	Path string
	// PreviousPath is set only when the file was renamed.
	PreviousPath string
	// Status is normalized across forges to added, removed, renamed, or modified.
	Status string
	// OldMode and NewMode are the Git tree modes for the old and new paths.
	// ModesVerified is false when the forge could not provide mode metadata;
	// hash consumers must fail open in that case.
	OldMode       string
	NewMode       string
	ModesVerified bool
	// Patch is the unified diff, when the forge can represent it.
	Patch string
}

// RateLimit is the most recent GitHub REST rate-limit state a client
// observed, taken from the X-RateLimit-* response headers.
type RateLimit struct {
	Limit     int
	Remaining int
	Reset     time.Time
	Resource  string
	Observed  time.Time
}

// String renders the state for log lines and error messages. Fields
// the response did not carry are rendered as unknown rather than as
// plausible-looking zero values.
func (r RateLimit) String() string {
	remaining := fmt.Sprintf("remaining=%d", r.Remaining)
	if r.Limit > 0 {
		remaining += fmt.Sprintf("/%d", r.Limit)
	}
	reset := "unknown"
	if !r.Reset.IsZero() {
		reset = r.Reset.UTC().Format(time.RFC3339)
	}
	resource := r.Resource
	if resource == "" {
		resource = "unknown"
	}
	return fmt.Sprintf("%s reset=%s resource=%s", remaining, reset, resource)
}

// RateLimitReporter is implemented by clients that track RateLimit.
// ok is false until the client has seen a response carrying the headers.
type RateLimitReporter interface {
	RateLimit() (state RateLimit, ok bool)
}

// APICallerOther is the caller name of API calls made with a context that
// carries no WithAPICaller label.
const APICallerOther = "other"

type apiCallerKey struct{}

// WithAPICaller returns a context whose forge API calls are counted under
// caller by clients that implement APICallReporter. An inner label replaces
// an outer one, so a shared client can tell apart the parts of a program
// that spend its quota.
func WithAPICaller(ctx context.Context, caller string) context.Context {
	return context.WithValue(ctx, apiCallerKey{}, caller)
}

// APICaller returns ctx's WithAPICaller label, or APICallerOther.
func APICaller(ctx context.Context) string {
	if caller, ok := ctx.Value(apiCallerKey{}).(string); ok {
		return caller
	}
	return APICallerOther
}

// APICallReporter is implemented by clients that count their API calls by
// caller (see WithAPICaller). APICalls returns a copy of the counts. A key
// of the form "caller/resource" holds calls charged to a quota other than
// the client's main one.
type APICallReporter interface {
	APICalls() map[string]int64
}

// APIQuotaCounter is one group of core rate-limit readings a client saw,
// identified by reset time. GitHub processes requests in multiple regions and
// its rate-limit values can vary between responses, so a token can show more
// than one reset time at once, and one remaining value describes only the
// response that answered last.
type APIQuotaCounter struct {
	// Reset identifies the group within a client.
	Reset time.Time
	Limit int
	// Highest and Lowest bound the remaining values seen. Their difference
	// is a spread of readings, not a measure of quota spent.
	Highest int
	Lowest  int
	// Calls counts this client's responses in the group by "caller/METHOD".
	Calls map[string]int64
}

// APIQuotaReporter is implemented by clients that attribute their core API
// calls to quota counters. APIQuotaCounters returns a copy, ordered by Reset.
type APIQuotaReporter interface {
	APIQuotaCounters() []APIQuotaCounter
}

// Installation represents an app installation on an org.
type Installation struct {
	ID            int
	AppID         int
	AppSlug       string
	AppOwnerLogin string // GitHub login of the app owner (org or user)
	Permissions   map[string]string
}

// RepoVariable describes stored contents and the runtime delivery type.
type RepoVariable struct {
	Value    string
	FileType bool
	// Masked reports whether the forge hides the value from job logs
	// (GitLab CI/CD masked flag). GitHub variables are never masked.
	Masked bool
}

// OrgVariable is a GitHub organization variable or an inherited GitLab group variable.
type OrgVariable struct {
	Name  string
	Value string
	// NonBlank reports effective value presence without disclosing a GitLab
	// group/instance variable's potentially sensitive value. Nil means that
	// metadata was unavailable; Value remains the source on other forges.
	NonBlank *bool
}

// UserIdentity holds a forge user's display name and email, used for
// constructing Signed-off-by trailers in commit messages.
type UserIdentity struct {
	Name  string // display name (may equal login if no name is set)
	Email string // primary or noreply email
}

// SignOffTrailer returns a "Signed-off-by: Name <email>" string for this
// identity. Newline characters are stripped from both fields to prevent
// trailer injection via crafted profile names. Returns an error if name
// or email is empty after sanitization.
func (id *UserIdentity) SignOffTrailer() (string, error) {
	return FormatSignOffTrailer(id.Name, id.Email)
}

// FormatSignOffTrailer builds a "Signed-off-by: name <email>" string.
// Newline characters (\n, \r) and angle brackets (< and >) are stripped
// from both fields to prevent trailer injection via crafted forge profile
// names and malformed trailers. Returns an error if name or email is
// empty after sanitization.
func FormatSignOffTrailer(name, email string) (string, error) {
	sanitize := strings.NewReplacer("\n", "", "\r", "", "<", "", ">", "")
	name = strings.TrimSpace(sanitize.Replace(name))
	email = strings.TrimSpace(sanitize.Replace(email))
	if name == "" || email == "" {
		return "", fmt.Errorf("sign-off identity must have non-empty name and email after sanitization (got name=%q, email=%q)", name, email)
	}
	return fmt.Sprintf("Signed-off-by: %s <%s>", name, email), nil
}

// TreeFile represents a file to be committed via the Git Trees API.
// Mode controls file permissions: "100644" for regular files,
// "100755" for executable files (e.g., shell scripts).
// When Delete is true, the file is removed from the tree.
//
// Large binaries (e.g. a vendored CLI) should set LocalPath instead of
// Content so callers do not hold the full payload in memory between
// collection and CommitFiles. Forge clients stream or read LocalPath at
// commit time. When LocalPath is set, Content is ignored.
type TreeFile struct {
	Path      string
	Content   []byte
	LocalPath string // stream from this filesystem path instead of Content
	Mode      string // "100644" or "100755"
	Delete    bool   // remove file from tree instead of adding/updating
}

// Bytes returns the file payload. LocalPath, when set, is read from disk
// so callers can keep large binaries out of TreeFile.Content. Delete
// entries have no payload.
func (f TreeFile) Bytes() ([]byte, error) {
	if f.Delete {
		return nil, nil
	}
	if f.LocalPath != "" {
		data, err := os.ReadFile(f.LocalPath)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", f.LocalPath, err)
		}
		return data, nil
	}
	return f.Content, nil
}

// DirectoryEntry represents a file or subdirectory in a repository directory listing.
type DirectoryEntry struct {
	Path string // relative path within the listed directory
	Type string // "file" or "dir"
	Size int    // file size in bytes (0 for directories)
}

// Client abstracts all git forge operations.
// Implementations exist for GitHub (and eventually GitLab, Forgejo).
type Client interface {
	// Repository operations
	// ListOrgRepos returns repositories eligible for fullsend enrollment.
	// It excludes archived repos (no active development) and forks.
	//
	// When includePrivate is false, private repos are also excluded.
	//
	// When includePrivate is true, private repos are included in the
	// result. This is appropriate for per-repo installs where agents run
	// on the target repo itself, so public log exposure does not apply.
	//
	// Forks are excluded because fullsend's trust model is org-centric:
	// trust derives from org repository permissions and CODEOWNERS
	// governance. Forks may live outside the org's permission boundary
	// or lack the same CODEOWNERS configuration, which could bypass
	// human-approval gates. Installing on both a fork and its upstream
	// also risks duplicate agent PRs and conflicting changes.
	ListOrgRepos(ctx context.Context, org string, includePrivate bool) ([]Repository, error)
	GetRepo(ctx context.Context, owner, repo string) (*Repository, error)
	CreateRepo(ctx context.Context, org, name, description string, private bool) (*Repository, error)
	// UpdateRepoVisibility sets a repository's visibility to public or private.
	UpdateRepoVisibility(ctx context.Context, owner, repo string, private bool) error
	DeleteRepo(ctx context.Context, owner, repo string) error

	// FindExistingFork checks whether the authenticated user already has
	// a fork of owner/repo. It returns the fork owner login and repo
	// name if found, or empty strings when no fork exists. The repo
	// name may differ from the upstream name when the user already has
	// an unrelated repo with the same name (GitHub appends a suffix
	// like "-1"). Only actual API errors are returned as err; "not
	// found" is not an error.
	//
	// Cross-forge contract: implementations must check for an existing
	// fork owned by the authenticated user. The semantics of "fork" are
	// platform-specific (e.g., GitHub forks vs GitLab project forks).
	// Returning ("", "", nil) signals no fork exists. Implementations
	// must not return ErrNotFound for missing forks — that is the
	// empty-string convention.
	FindExistingFork(ctx context.Context, owner, repo string) (forkOwner, forkRepo string, err error)

	// CreateFork creates a fork of the given repository under the
	// authenticated user's account. It returns the fork owner login
	// and the actual repo name of the fork. The repo name may differ
	// from the upstream name when the user already has an unrelated
	// repo with the same name (GitHub appends a suffix like "-1").
	// If a fork already exists, it returns the existing fork's owner
	// and repo name without error (idempotent).
	//
	// Cross-forge contract: implementations must create a personal
	// fork of the upstream repo. The call must be idempotent — if the
	// fork already exists, return its metadata without error.
	// Implementations should return both owner and repo name from the
	// API response, not assume the repo name matches the upstream.
	CreateFork(ctx context.Context, owner, repo string) (forkOwner, forkRepo string, err error)

	// CreateForkInOrg creates a fork of the given repository under
	// the specified organization with the given name. It returns the
	// actual repo name of the created fork. The call is idempotent —
	// if a fork of the source with the given name already exists
	// under the org, it returns without error.
	//
	// If a repository with the given name already exists under the
	// org but is not a fork of the source repository, the call
	// returns ErrNotFork. This prevents silent name collisions
	// with unrelated repositories.
	//
	// Cross-forge contract: implementations must create an
	// organization-scoped fork of the upstream repo. Unlike
	// CreateFork (which targets the authenticated user's account),
	// this targets a specific org and allows the caller to choose
	// the fork name. Implementations should return the repo name
	// from the API response, not assume it matches the requested
	// name. Implementations must check for existing non-fork repos
	// with the target name and return ErrNotFork when found.
	CreateForkInOrg(ctx context.Context, owner, repo, org, forkName string) (forkRepo string, err error)

	// DeleteProjectServiceAccount deletes a project-owned service account,
	// preserving its contributions. The caller must verify Fullsend ownership.
	// This destructive uninstall operation stays on Client so all forge writes
	// use the shared abstraction; the other GitLab service-account methods
	// (creation, personal access tokens, project members) are concrete
	// gitlab.LiveClient methods and are not part of Client.
	DeleteProjectServiceAccount(ctx context.Context, owner, repo string, userID int) error

	// File operations
	CreateFile(ctx context.Context, owner, repo, path, message string, content []byte) error

	// CreateOrUpdateFile creates a file or updates it if it already exists.
	// On GitHub, updating an existing file requires the current file's SHA
	// (optimistic concurrency control). The GitHub implementation handles
	// this by fetching the existing SHA before writing. Without it, the
	// API returns a 422 "sha wasn't supplied" error.
	CreateOrUpdateFile(ctx context.Context, owner, repo, path, message string, content []byte) error

	GetFileContent(ctx context.Context, owner, repo, path string) ([]byte, error)

	// ReadFirstRegularFile returns the first existing path on the default branch
	// and its complete contents at the same commit. A non-regular entry or
	// an incomplete lookup is an error. An empty path means none exist.
	// Used for GitHub CODEOWNERS. GitLab returns ErrNotSupported.
	ReadFirstRegularFile(ctx context.Context, owner, repo string, paths []string) (string, []byte, error)

	// UpdateFileIfMatch writes content to path on the default branch only
	// if the file's current Git blob SHA equals expectedSHA (GitBlobSHA of
	// the content the caller read). An empty expectedSHA creates the file
	// only if it does not exist yet. When the file changed, was deleted,
	// or (for an empty expectedSHA) already exists, it returns an error
	// wrapping ErrConflict. The write is attempted once: implementations
	// must not retry it after a conflict or an ambiguous failure. The
	// caller decides whether to reread and try again. GitLab returns
	// ErrNotSupported.
	UpdateFileIfMatch(ctx context.Context, owner, repo, path, message string, content []byte, expectedSHA string) error

	DeleteFile(ctx context.Context, owner, repo, path, message string) error

	// DeleteFiles atomically removes multiple paths in a single commit.
	// Missing paths are skipped. Returns the number of paths removed, or
	// (0, nil) when none of the paths exist. On GitHub the commit is
	// created with the createCommitOnBranch mutation and is therefore
	// signed by GitHub (see CommitFiles).
	DeleteFiles(ctx context.Context, owner, repo, message string, paths []string) (deleted int, err error)

	// ListDirectoryContents returns all files and subdirectories at the given
	// path in a repository at the specified ref (commit SHA, branch, or tag).
	// When recursive is true, nested subdirectories are flattened into the
	// result with paths relative to the listed directory.
	// Returns forge.ErrNotFound if the path does not exist or is not a directory.
	ListDirectoryContents(ctx context.Context, owner, repo, path, ref string, recursive bool) ([]DirectoryEntry, error)

	// ListRepositoryFiles returns all file paths in the repository's default
	// branch. This retrieves the entire tree in a single API call, making it
	// efficient for batch path-existence checks.
	// Returns ErrNotFound if the repository does not exist.
	// Returns ErrTreeTruncated if the repository tree is too large to retrieve
	// in a single call; callers should fall back to per-path checks.
	ListRepositoryFiles(ctx context.Context, owner, repo string) ([]string, error)

	// GetFileContentAtRef retrieves the content of a file at a specific ref
	// (commit SHA, branch, or tag). Unlike GetFileContent which reads from
	// the default branch, this reads from the specified ref.
	// Returns forge.ErrNotFound if the file or ref does not exist.
	GetFileContentAtRef(ctx context.Context, owner, repo, path, ref string) ([]byte, error)

	// ReadVersionedFile reads a file and the revision of its last modification.
	// The revision binds the complete file, not the repository's current head.
	// GitLab supports this contract; other backends may return ErrNotSupported.
	ReadVersionedFile(ctx context.Context, owner, repo, branch, path string) (content []byte, revision string, err error)

	// WriteFileIfRevision replaces the whole file once, guarded by the
	// supplied revision. An empty revision creates only if absent; otherwise
	// the revision must match the file's last modification. Conflicts wrap
	// ErrConflict. The request is never retried after an ambiguous result.
	// Callers authorize the control repository and path before invoking this
	// operation.
	//
	// The guard is only as strong as the backend's own check: this method
	// does not promise an atomic compare-and-swap. GitLab compares the
	// revision before, and separately from, the branch update, so a
	// concurrent write that lands between the two can be overwritten
	// without a conflict. Callers must serialize every writer of a file
	// outside the forge, under one lock per file.
	WriteFileIfRevision(ctx context.Context, owner, repo, branch, path, revision, message string, content []byte) error

	// CommitFiles atomically commits multiple files to the repository's
	// default branch in a single commit. It is idempotent: if all files
	// already have the expected content and mode, no commit is created
	// and it returns (false, nil).
	//
	// On GitHub, a commit whose changed files are all regular inline files
	// (mode 100644, no LocalPath) is created with createCommitOnBranch and
	// signed by GitHub for any credential; it cannot change an existing
	// file's mode, so a mode-only difference counts as unchanged. Other
	// commits (the vendored bundle) use the Git Data REST API, signed only
	// for App installation tokens. GitLab commits count as web-based
	// commits and are signed only where web-based commit signing is set
	// up: the group or project setting on GitLab.com, the instance's
	// signing key on Self-Managed and Dedicated.
	//
	// Returns ErrBranchProtected when a rule rejects the commit, also
	// wrapping ErrSignedCommitsRequired for a signature rule.
	CommitFiles(ctx context.Context, owner, repo, message string, files []TreeFile) (committed bool, err error)

	// CommitFilesToBranch atomically commits multiple files to a specific
	// branch. Like CommitFiles, it is idempotent: if all files already
	// have the expected content, no commit is created. The signing rules
	// documented on CommitFiles apply.
	CommitFilesToBranch(ctx context.Context, owner, repo, branch, message string, files []TreeFile) (committed bool, err error)

	// ForceCommitFileToBranch force-updates branch to a single-file commit
	// re-rooted on a fixed base SHA (the repository's root commit). The
	// target branch is created if it does not exist. History is pruned:
	// each call leaves the branch at base + 1 commit. The commit message
	// is suffixed with [skip ci] if not already present.
	//
	// This is used for GitLab poll-state branch seeding on Developer-writable
	// unprotected branches. Runtime persist uses a conflict-detecting commit
	// (poll.GitLabClient.CommitFileToBranch). GitHub returns ErrNotSupported.
	ForceCommitFileToBranch(ctx context.Context, owner, repo, branch, path, message string, content []byte) error

	// Ref operations
	// GetRef returns the commit SHA for the given ref path (e.g., "heads/main", "tags/v0").
	// Returns forge.ErrNotFound if the ref does not exist.
	GetRef(ctx context.Context, owner, repo, refPath string) (sha string, err error)

	// Branch operations
	// GetBranchRef returns the HEAD commit SHA for the named branch.
	// Returns forge.ErrNotFound if the branch does not exist.
	GetBranchRef(ctx context.Context, owner, repo, branch string) (sha string, err error)
	CreateBranch(ctx context.Context, owner, repo, branchName string) error

	// CreateBranchFromSHA creates a new branch pointing at the given commit
	// SHA. Unlike CreateBranch (which resolves the repo's default branch),
	// this allows the caller to specify an explicit starting point — for
	// example, an upstream HEAD when creating a branch on a stale fork.
	// Returns forge.ErrAlreadyExists if the branch already exists,
	// and forge.ErrForbidden on insufficient permissions. Returns
	// forge.ErrNotFound when the target repository is missing or
	// inaccessible (HTTP 404), and, on GitLab, when the commit SHA does not
	// exist in the target project (a 400 "invalid reference name", as seen
	// for an upstream commit on a fork that has not been synced). Other
	// implementations, such as GitHub, are not guaranteed to return
	// ErrNotFound for an unknown commit SHA.
	CreateBranchFromSHA(ctx context.Context, owner, repo, branchName, sha string) error

	// DeleteBranch deletes the named git branch.
	// Returns forge.ErrNotFound if the branch does not exist.
	//
	// This is a destructive operation. Callers must verify ownership
	// or authorization at the call site before invoking it, especially
	// when the branch name is predictable (for example
	// fullsend/scaffold-install).
	DeleteBranch(ctx context.Context, owner, repo, branchName string) error

	// DeleteRef deletes a git ref (e.g., "heads/my-branch", "tags/v1.0").
	// Returns forge.ErrNotFound if the ref does not exist.
	DeleteRef(ctx context.Context, owner, repo, refPath string) error
	CreateFileOnBranch(ctx context.Context, owner, repo, branch, path, message string, content []byte) error
	// CreateOrUpdateFileOnBranch creates or updates a file on a specific branch.
	// Combines SHA-aware upsert with branch targeting.
	CreateOrUpdateFileOnBranch(ctx context.Context, owner, repo, branch, path, message string, content []byte) error

	// Change proposals (PRs/MRs)
	CreateChangeProposal(ctx context.Context, owner, repo, title, body, head, base string) (*ChangeProposal, error)

	// CreateCrossRepoChangeProposal opens a pull request where the head
	// branch lives in a different repository than the base. This is
	// necessary for same-owner forks where the REST API's "owner:branch"
	// head format is ambiguous. Implementations should use a mechanism
	// that can explicitly identify the head repository (e.g., GraphQL
	// createPullRequest with headRepositoryId on GitHub).
	CreateCrossRepoChangeProposal(ctx context.Context, baseOwner, baseRepo, headOwner, headRepo, title, body, headBranch, baseBranch string) (*ChangeProposal, error)

	ListRepoPullRequests(ctx context.Context, owner, repo string) ([]ChangeProposal, error)

	// CloseChangeProposal closes an open pull request / merge request by
	// number without merging it. This is used to clean up stale PRs
	// (e.g., scaffold PRs left over from a previous install mode).
	CloseChangeProposal(ctx context.Context, owner, repo string, number int) error

	// Organization metadata
	// GetOrgPlan returns the billing plan name for the org (e.g. "free", "team", "enterprise").
	GetOrgPlan(ctx context.Context, org string) (string, error)

	// Authentication
	GetAuthenticatedUser(ctx context.Context) (string, error)

	// GetAuthenticatedUserIdentity returns the display name and email of
	// the authenticated user. This is used to construct Signed-off-by
	// trailers for commits created via the forge API.
	//
	// Returns ErrNotFound when the identity cannot be determined (e.g.,
	// GitHub App installation tokens that cannot call /user).
	GetAuthenticatedUserIdentity(ctx context.Context) (*UserIdentity, error)

	// GetTokenScopes returns the OAuth scopes granted to the current token.
	// On GitHub, this is read from the X-OAuth-Scopes response header.
	// Returns nil (not an error) if the forge doesn't support scope introspection.
	GetTokenScopes(ctx context.Context) ([]string, error)

	// IsInstallationToken reports whether the current token is a GitHub App
	// installation access token (as opposed to a user PAT or OAuth token).
	// Used to skip OAuth scope preflight, which does not apply to installation tokens.
	IsInstallationToken(ctx context.Context) (bool, error)

	// Secrets and variables
	//
	// On GitLab, RepoSecretExists, GetRepoSecretProtection, and
	// DeleteRepoSecret and all individual repository-variable operations address
	// only the wildcard-scoped (environment_scope
	// "*") variable; an environment-specific variable with the same key is
	// ignored and left untouched. ListRepoVariables returns the
	// wildcard-scoped value when a key exists for several scopes. Listing
	// inventories all scopes: a name defined only for a named environment is
	// included in the list but is absent from the individual wildcard lookups.
	// Its listed value must not be treated as evidence of a wildcard definition.
	CreateRepoSecret(ctx context.Context, owner, repo, name, value string) error
	RepoSecretExists(ctx context.Context, owner, repo, name string) (bool, error)
	// GetRepoSecretProtection reports whether a repo secret exists and the
	// masking/protection controls applied to it. It never returns the value.
	GetRepoSecretProtection(ctx context.Context, owner, repo, name string) (SecretProtection, error)
	DeleteRepoSecret(ctx context.Context, owner, repo, name string) error
	// CreateOrUpdateRepoVariable writes an ordinary repository variable. On
	// GitLab it creates or updates only the wildcard-scoped definition, leaving
	// same-named variables in named environments untouched.
	CreateOrUpdateRepoVariable(ctx context.Context, owner, repo, name, value string) error
	// RepoVariableExists checks the wildcard definition on GitLab; a variable
	// present only in a named environment is reported absent.
	RepoVariableExists(ctx context.Context, owner, repo, name string) (bool, error)
	// GetRepoVariable reads the wildcard definition on GitLab; a variable
	// present only in a named environment is reported absent.
	GetRepoVariable(ctx context.Context, owner, repo, name string) (string, bool, error)
	// GetRepoVariableInfo returns stored contents, file-type metadata, and
	// whether the forge masks the value from job logs. On GitLab it uses
	// the same wildcard lookup as GetRepoVariable.
	GetRepoVariableInfo(ctx context.Context, owner, repo, name string) (RepoVariable, bool, error)
	// ListRepoVariables inventories all repository-variable scopes on GitLab.
	// Wildcard values win duplicate names, but a listed name alone does not
	// establish that a wildcard definition exists.
	ListRepoVariables(ctx context.Context, owner, repo string) (map[string]string, error)
	// DeleteRepoVariable removes only the wildcard definition on GitLab,
	// preserving same-named variables in named environments.
	DeleteRepoVariable(ctx context.Context, owner, repo, name string) error

	// InheritedRepoSecretExists reports whether workflows can use a named
	// organization secret shared with this repository. RepoSecretExists
	// and GetRepoSecretProtection only inspect repository-owned secrets.
	InheritedRepoSecretExists(ctx context.Context, owner, repo, name string) (bool, error)

	// Org-level secrets (cleanup of legacy dispatch tokens)
	OrgSecretExists(ctx context.Context, org, name string) (bool, error)
	DeleteOrgSecret(ctx context.Context, org, name string) error

	// Org-level variables (foreign-mint authorization and mint discovery)
	// CreateOrUpdateOrgVariableAll creates or updates an org-wide Actions variable
	// (visibility all). Used for mint FOREIGN policy variables read via the org API.
	CreateOrUpdateOrgVariableAll(ctx context.Context, org, name, value string) error
	GetOrgVariable(ctx context.Context, org, name string) (value string, exists bool, err error)
	ListOrgVariables(ctx context.Context, org string) ([]OrgVariable, error)
	// ListInheritedRepoVariables lists the organization (GitHub) or group
	// (GitLab) variables a repository inherits. GitHub returns only the
	// variables whose visibility includes the repository, with values;
	// GitLab returns group variable names and NonBlank metadata without values.
	// A repository variable takes precedence over an inherited one.
	// When some scopes cannot be inspected, the variables that could be read
	// are returned together with an *UnverifiedScopesError.
	ListInheritedRepoVariables(ctx context.Context, owner, repo string) ([]OrgVariable, error)
	// ListInstanceVariables lists the names of instance-level CI/CD variables
	// (self-managed GitLab). Forges without instance-level variables, or
	// where the caller cannot inspect them, return an error; ErrForbidden
	// means the caller lacks the access to inspect them.
	ListInstanceVariables(ctx context.Context) ([]OrgVariable, error)
	DeleteOrgVariable(ctx context.Context, org, name string) error

	// CI/Workflow operations
	GetWorkflow(ctx context.Context, owner, repo, workflowFile string) (*Workflow, error)
	GetLatestWorkflowRun(ctx context.Context, owner, repo, workflowFile string) (*WorkflowRun, error)
	GetWorkflowRun(ctx context.Context, owner, repo string, runID int) (*WorkflowRun, error)
	DispatchWorkflow(ctx context.Context, owner, repo, workflowFile, ref string, inputs map[string]string) error

	// Issue operations
	CreateIssue(ctx context.Context, owner, repo, title, body string, labels ...string) (*Issue, error)
	AddIssueLabels(ctx context.Context, owner, repo string, number int, labels ...string) error
	// AddMergeRequestLabels appends labels to a change proposal (PR/MR).
	// It exists separately from AddIssueLabels because a forge's issue
	// label endpoint may not address change proposals: on GitLab, MR
	// labels are a different API resource from issue labels.
	AddMergeRequestLabels(ctx context.Context, owner, repo string, number int, labels ...string) error
	// EnsureLabel creates a repository label with the given name. It
	// returns nil when a label with that name already exists. Unlike
	// creating an issue that carries the label, it fires no issue event.
	EnsureLabel(ctx context.Context, owner, repo, name string) error
	// LabelExists reports whether the repository (GitHub) or project
	// (GitLab, including labels inherited from its groups) has a label
	// named name. GitHub matches the name without regard to case; GitLab
	// matches it exactly.
	LabelExists(ctx context.Context, owner, repo, name string) (bool, error)
	// CreateLabel creates a repository (GitHub) or project (GitLab) label
	// with def's name, color, and description. When a label with that
	// name already exists it returns an error wrapping ErrAlreadyExists
	// and leaves the existing label unchanged.
	CreateLabel(ctx context.Context, owner, repo string, def LabelDefinition) error
	GetIssue(ctx context.Context, owner, repo string, number int) (*Issue, error)
	CloseIssue(ctx context.Context, owner, repo string, number int) error
	// UpdateIssueBody replaces the body (description) of an existing issue.
	UpdateIssueBody(ctx context.Context, owner, repo string, number int, body string) error
	ListOpenIssues(ctx context.Context, owner, repo string, labels ...string) ([]Issue, error)
	// SearchIssuesByTitle returns the issues (never pull or merge
	// requests) in owner/repo whose titles contain every word in q.Terms
	// and whose state matches q.State, reading at most q.MaxResults
	// candidates. The forge's search index can lag recent writes, so a
	// just-created issue may be missing. Returns an error wrapping
	// ErrNotSupported when the forge has no issue search.
	SearchIssuesByTitle(ctx context.Context, owner, repo string, q IssueTitleQuery) (*IssueSearchResult, error)
	// ListIssueComments returns all comments, or an error wrapping
	// ErrPaginationLimit if the implementation reaches its pagination safety
	// cap before the listing is complete. Callers that require a complete
	// listing must fail open on that error.
	ListIssueComments(ctx context.Context, owner, repo string, number int) ([]IssueComment, error)
	CreateIssueComment(ctx context.Context, owner, repo string, number int, body string) (*IssueComment, error)
	// GetIssueComment fetches a single comment by ID. Returns ErrNotFound if
	// the comment does not exist (or, on GitLab, if it could not be located
	// by the ID-scan lookup UpdateIssueComment/DeleteIssueComment also use).
	GetIssueComment(ctx context.Context, owner, repo string, commentID int) (*IssueComment, error)
	UpdateIssueComment(ctx context.Context, owner, repo string, commentID int, body string) error
	DeleteIssueComment(ctx context.Context, owner, repo string, commentID int) error
	MinimizeComment(ctx context.Context, nodeID, reason string) error
	// ListCommentMinimizedStates reports, for every conversation comment
	// on an issue or pull request, whether it is minimized (folded),
	// keyed by IssueComment.NodeID. A missing issue or pull request
	// returns an error. Forges that cannot minimize comments return an
	// error wrapping ErrNotSupported.
	ListCommentMinimizedStates(ctx context.Context, owner, repo string, number int) (map[string]bool, error)

	// AddIssueReaction adds an emoji reaction to an issue or pull request.
	// content must be one of the values accepted by the forge: on GitHub,
	// "+1", "-1", "laugh", "confused", "heart", "hooray", "rocket", "eyes".
	// It returns the reaction's ID, used to remove it later via
	// DeleteIssueReaction. Unlike comments, reactions do not generate
	// GitHub notifications, making them useful for low-noise status
	// signaling. Returns forge.ErrNotSupported if the forge has no
	// equivalent concept.
	AddIssueReaction(ctx context.Context, owner, repo string, number int, content string) (id int64, err error)

	// DeleteIssueReaction removes a previously added reaction by ID.
	// Returns forge.ErrNotSupported if the forge has no equivalent concept.
	DeleteIssueReaction(ctx context.Context, owner, repo string, number int, reactionID int64) error

	// AddIssueCommentReaction adds an emoji reaction to a specific comment,
	// rather than the issue/PR itself. Used when a run was triggered by a
	// slash command, so the reaction targets the comment that invoked the
	// agent instead of the issue/PR. See AddIssueReaction for content
	// values. Returns forge.ErrNotSupported if the forge has no equivalent
	// concept.
	AddIssueCommentReaction(ctx context.Context, owner, repo string, commentID int, content string) (id int64, err error)

	// DeleteIssueCommentReaction removes a previously added comment
	// reaction by ID. Returns forge.ErrNotSupported if the forge has no
	// equivalent concept.
	DeleteIssueCommentReaction(ctx context.Context, owner, repo string, commentID int, reactionID int64) error

	// ListIssueReactions returns the emoji reactions on an issue or
	// pull request. Returns forge.ErrNotSupported if the forge has no
	// equivalent concept.
	ListIssueReactions(ctx context.Context, owner, repo string, number int) ([]Reaction, error)
	// ListIssueLabelEvents returns labeled events on an issue or pull request.
	// GitHub does not document event ordering; callers must not rely on slice order.
	ListIssueLabelEvents(ctx context.Context, owner, repo string, number int) ([]IssueLabelEvent, error)
	// RemoveIssueLabel removes a single label from an issue or pull request.
	// Returns forge.ErrNotFound when the label is already absent.
	RemoveIssueLabel(ctx context.Context, owner, repo string, number int, label string) error

	// Pull request operations
	GetPullRequestInfo(ctx context.Context, owner, repo string, number int) (*PullRequestInfo, error)
	// GetPullRequestAuthorizationContext returns author login, updated_at, and
	// label names for a pull request. Used by the e2e CI authorization gate.
	GetPullRequestAuthorizationContext(ctx context.Context, owner, repo string, number int) (*PullRequestAuthorizationContext, error)
	GetPullRequestHeadSHA(ctx context.Context, owner, repo string, number int) (string, error)
	// ListPullRequestFiles returns the relative file paths changed by a pull
	// request. On GitHub, the API caps results at 3000 files total.
	ListPullRequestFiles(ctx context.Context, owner, repo string, number int) ([]string, error)
	// ListPullRequestCommits returns the commit SHAs on a pull request,
	// oldest first. The result is the pull request's current commit list,
	// not a historical record: force-pushing or rebasing the head branch
	// can replace it, and the first entry is the commit the PR was opened
	// with only while the PR has not been rewritten (and, for a
	// multi-commit PR, the PR opens at its last commit). On GitHub the
	// API caps results at 250 commits.
	ListPullRequestCommits(ctx context.Context, owner, repo string, number int) ([]string, error)
	// ListPullRequestFileDiffs returns the files changed by a pull request
	// along with their unified diff patches. Use this when you need to
	// determine which lines are within diff hunks (e.g. for inline comments).
	// When a forge reaches its safety cap, it returns the entries collected so
	// far together with forge.ErrDiffListingTruncated; callers that require a
	// complete listing must fail open, while callers that can use partial hunks
	// may continue with the returned entries.
	ListPullRequestFileDiffs(ctx context.Context, owner, repo string, number int) ([]PullRequestFileDiff, error)

	// Pull request review operations.
	// commitSHA, when non-empty, pins the review to a specific commit.
	// GitHub rejects the request if the commit is not the PR's current HEAD.
	// comments, when non-nil, attaches inline diff comments to the review.
	CreatePullRequestReview(ctx context.Context, owner, repo string, number int, event, body, commitSHA string, comments []ReviewComment) error
	// ListPullRequestReviews returns all reviews, or an error wrapping
	// ErrPaginationLimit if the implementation reaches its pagination safety
	// cap before the listing is complete. Callers that require a complete
	// listing must fail open on that error.
	ListPullRequestReviews(ctx context.Context, owner, repo string, number int) ([]PullRequestReview, error)
	// ListPullRequestReviewThreads returns review threads, including their
	// resolution state and comments. It returns ErrNotSupported when the forge
	// has no equivalent review-thread API.
	ListPullRequestReviewThreads(ctx context.Context, owner, repo string, number int) (ReviewThreadPage, error)
	DismissPullRequestReview(ctx context.Context, owner, repo string, number, reviewID int, message string) error

	// Change proposal merge
	MergeChangeProposal(ctx context.Context, owner, repo string, number int) error

	// UpdatePullRequestBranch updates a pull request's head branch by
	// merging the base branch into it (equivalent to clicking "Update branch"
	// on GitHub). This is needed when the base branch has advanced and the
	// PR branch is out of date, which causes merge 409 errors.
	UpdatePullRequestBranch(ctx context.Context, owner, repo string, number int) error

	// Workflow run listing
	ListWorkflowRuns(ctx context.Context, owner, repo, workflowFile string) ([]WorkflowRun, error)
	// ListWorkflowRunsSince returns workflow runs for workflowFile created at
	// or after since, paginating as needed rather than returning only the
	// newest page. Use this instead of ListWorkflowRuns when the caller must
	// not miss an older-but-still-eligible run that newer runs (including
	// ones for other agents) could otherwise push off the first page (#7996
	// review).
	ListWorkflowRunsSince(ctx context.Context, owner, repo, workflowFile string, since time.Time) ([]WorkflowRun, error)
	// ListRecentWorkflowRuns returns recent workflow runs across all workflows.
	ListRecentWorkflowRuns(ctx context.Context, owner, repo string, perPage int) ([]WorkflowRun, error)

	// ListWorkflowRunJobs returns the jobs within a workflow run.
	ListWorkflowRunJobs(ctx context.Context, owner, repo string, runID int) ([]WorkflowJob, error)

	// ListWorkflowRunArtifacts returns artifacts uploaded by a workflow run.
	ListWorkflowRunArtifacts(ctx context.Context, owner, repo string, runID int) ([]WorkflowArtifact, error)
	// DownloadWorkflowRunArtifact returns the zip archive for a workflow artifact.
	DownloadWorkflowRunArtifact(ctx context.Context, owner, repo string, artifactID int) ([]byte, error)
	// ListRepositoryArtifacts returns recent artifacts stored for a repository.
	ListRepositoryArtifacts(ctx context.Context, owner, repo string, perPage int) ([]RepositoryArtifact, error)

	// GetWorkflowRunLogs downloads the logs for a workflow run as plain text.
	// It fetches the log of each job in the run that was not skipped; a
	// skipped job never ran and has no log to fetch.
	GetWorkflowRunLogs(ctx context.Context, owner, repo string, runID int) (string, error)

	// GetWorkflowRunAnnotations returns annotations (::notice::, ::warning::,
	// etc.) from all jobs in a workflow run.
	GetWorkflowRunAnnotations(ctx context.Context, owner, repo string, runID int) ([]Annotation, error)

	// Branch protection
	// IsProtectedBranch returns true if the given branch has protection
	// rules enabled. Returns ErrNotSupported if the forge does not
	// expose branch-protection queries.
	IsProtectedBranch(ctx context.Context, owner, repo, branch string) (bool, error)

	// ListBranchRulesets returns the rulesets whose rules apply to the
	// given branch, with the pull request rule each one carries. It reads
	// rulesets only, not classic branch protection, so it needs no
	// Administration permission. Returns ErrNotSupported if the forge has
	// no rulesets.
	ListBranchRulesets(ctx context.Context, owner, repo, branch string) ([]BranchRuleset, error)

	// EligibleCodeOwners returns the subset of owners that the forge
	// recognizes as eligible to approve a required code owner review in
	// owner/repo. GitHub counts a user with write, maintain or admin
	// access. This check cannot verify team owners (#10719) or email
	// addresses, so both are omitted from the result. An owner
	// the forge reports as missing is left out of the result; a lookup
	// failure is returned as an error so callers fail closed. Returns
	// ErrNotSupported when the forge cannot verify code owner eligibility.
	EligibleCodeOwners(ctx context.Context, owner, repo string, owners []string) ([]string, error)

	// GetProtectedBranch returns who may push or merge the given branch.
	// A nil rule with a nil error means the branch is not protected.
	// GitLab uses these access levels to decide who may create pipelines
	// for the ref. GitHub returns ErrNotSupported.
	GetProtectedBranch(ctx context.Context, owner, repo, branch string) (*ProtectedBranchRule, error)

	// ListProtectedBranches returns every protected-branch rule on the
	// project, including wildcard patterns (Name is the rule's pattern).
	// GitLab webhook readiness uses it to see which refs a project-wide
	// pipeline trigger token could start pipelines on. GitHub returns
	// ErrNotSupported.
	ListProtectedBranches(ctx context.Context, owner, repo string) ([]ProtectedBranchRule, error)

	// ListProtectedTags returns the name or wildcard pattern of every
	// protected-tag rule on the project. GitLab pipeline trigger tokens can
	// target tag refs as well as branches, so webhook readiness uses it to
	// see which tag refs the token could start pipelines on. GitHub returns
	// ErrNotSupported.
	ListProtectedTags(ctx context.Context, owner, repo string) ([]string, error)

	// GrantProtectedBranchMergeUser grants userID merge access on a
	// protected branch. Idempotent if the user already has merge or push
	// access. Used on GitLab so a Developer-level poller can create
	// pipelines without widening Developer-class merge policy. GitHub
	// returns ErrNotSupported.
	GrantProtectedBranchMergeUser(ctx context.Context, owner, repo, branch string, userID int) error

	// RevokeProtectedBranchMergeUserEntry removes the single user merge-access
	// entry identified by entryID from the exact-name protected-branch rule for
	// branch. It exists so a caller that added a grant (and learned its entry ID
	// from a ProtectedBranchAccess it read back) can undo exactly that grant
	// without touching any other entry for the same user. It refuses an entry
	// that is not a grant for userID, never touches wildcard rules, and is a
	// no-op when the entry or rule is already gone. Used on GitLab; GitHub
	// returns ErrNotSupported.
	RevokeProtectedBranchMergeUserEntry(ctx context.Context, owner, repo, branch string, entryID, userID int) error

	// Pipeline schedules and branch-restricted CI variables live on
	// the base Client because both GitHub Actions and GitLab CI support
	// timed triggers. However, the branch-restricted/protected variable
	// semantics and pipeline schedule APIs have no GitHub Actions
	// analogue, so GitHub stubs return ErrNotSupported.
	// GitHubExtensions is reserved for operations with no cross-forge
	// analogue (App installations, OAuth client IDs).
	// The existing RepoVariable methods model GitHub Actions variables;
	// the CIVariable methods below model GitLab CI protected variables
	// (branch-restricted, unmasked).

	// CreatePipeline creates a new pipeline on the given ref with the
	// given variables. Returns the pipeline metadata (ID, web URL).
	// Used by the cron-poller to dispatch agent stages directly via
	// the API instead of bridge jobs and child pipelines.
	CreatePipeline(ctx context.Context, owner, repo, ref string, variables map[string]string) (*Pipeline, error)

	// CreatePipelineWithInputs creates a new pipeline on the given ref using
	// GitLab CI/CD Inputs (spec:inputs) instead of user-defined pipeline
	// variables. It is additive to CreatePipeline, not a replacement:
	// callers that still need the variables-map path keep using
	// CreatePipeline unchanged. Unlike CreatePipeline, this never sends a
	// "variables" value on the wire, so it remains usable when a project's
	// ci_pipeline_variables_minimum_override_role is
	// PipelineVarOverrideNoOneAllowed — GitLab's variable-override gate does
	// not govern pipeline inputs. See PipelineInputValue for the supported
	// value shapes. Returns ErrNotSupported on forges with no equivalent
	// concept (e.g. GitHub Actions).
	CreatePipelineWithInputs(ctx context.Context, owner, repo, ref string, inputs map[string]PipelineInputValue) (*Pipeline, error)

	CreatePipelineSchedule(ctx context.Context, owner, repo, ref, description, cron string, variables map[string]string) (int64, error)
	// CreatePipelineScheduleWithActive is CreatePipelineSchedule with the
	// schedule's initial active state sent in the create request. With
	// active false the schedule is never active, so it cannot fire between
	// a create and a separate disable. GitHub returns ErrNotSupported.
	CreatePipelineScheduleWithActive(ctx context.Context, owner, repo, ref, description, cron string, variables map[string]string, active bool) (int64, error)
	DeletePipelineSchedule(ctx context.Context, owner, repo string, scheduleID int64) error
	// GetPipelineSchedule includes variables omitted by GitLab's list endpoint.
	GetPipelineSchedule(ctx context.Context, owner, repo string, scheduleID int64) (*PipelineSchedule, error)
	ListPipelineSchedules(ctx context.Context, owner, repo string) ([]PipelineSchedule, error)
	// UpdatePipelineSchedule sets whether an existing pipeline schedule is
	// active. Used to reactivate required GitLab schedules that exist but
	// were disabled. GitHub returns ErrNotSupported.
	UpdatePipelineSchedule(ctx context.Context, owner, repo string, scheduleID int64, active bool) error

	// CI/CD branch-restricted variables (distinct from RepoVariable methods).
	// UpdateCIVariable upserts a CI/CD variable (update if exists, create if not).
	UpdateCIVariable(ctx context.Context, owner, repo, name, value string, protected bool) error
	// CreateProtectedCIVariable creates a branch-restricted, unmasked CI/CD variable.
	// Values are visible in pipeline logs; use CreateRepoSecret for credentials.
	CreateProtectedCIVariable(ctx context.Context, owner, repo, name, value string) error

	// GitLab pipeline trigger tokens and project webhooks power the
	// webhook fast-path dispatcher. GitHub returns ErrNotSupported.

	// CreatePipelineTriggerToken mints a pipeline trigger token on
	// owner/repo. The token value is only returned at creation time.
	CreatePipelineTriggerToken(ctx context.Context, owner, repo, description string) (*PipelineTriggerToken, error)
	// ListPipelineTriggerTokens lists pipeline trigger tokens.
	// Token values are omitted after creation.
	ListPipelineTriggerTokens(ctx context.Context, owner, repo string) ([]PipelineTriggerToken, error)
	// RevokePipelineTriggerToken deletes a trigger token by ID.
	// Returns ErrNotFound if the token does not exist.
	RevokePipelineTriggerToken(ctx context.Context, owner, repo string, tokenID int64) error
	// GetProjectMemberAccessLevel returns userID's effective access level
	// on owner/repo, including membership inherited from groups (GitLab
	// /projects/:id/members/all/:user_id). Returns ErrNotFound when the
	// user has no access. Used to verify a trigger token owner's runtime
	// privilege; see the GitLabAccessLevel constants.
	GetProjectMemberAccessLevel(ctx context.Context, owner, repo string, userID int64) (int, error)

	// CreateProjectHook creates a project webhook with the given URL,
	// secret token, and event filters.
	CreateProjectHook(ctx context.Context, owner, repo string, hook ProjectHook) (*ProjectHook, error)
	// ListProjectHooks lists project webhooks. The secret token is
	// never returned.
	ListProjectHooks(ctx context.Context, owner, repo string) ([]ProjectHook, error)
	// UpdateProjectHook replaces an existing project webhook's full
	// configuration. It is not a partial update: every event-flag field
	// on hook is sent as given, including zero values, so any flag the
	// caller omits is cleared. Returns ErrNotFound if the hook does not
	// exist.
	UpdateProjectHook(ctx context.Context, owner, repo string, hookID int64, hook ProjectHook) (*ProjectHook, error)
	// DeleteProjectHook deletes a project webhook by ID.
	// Returns ErrNotFound if the hook does not exist.
	DeleteProjectHook(ctx context.Context, owner, repo string, hookID int64) error

	// GetPipelineVariablesMinimumOverrideRole returns the GitLab project
	// setting that gates who may pass user-defined variables when creating
	// or triggering a pipeline (ci_pipeline_variables_minimum_override_role).
	// Valid values are no_one_allowed, developer, maintainer, and owner.
	// Returns ("", nil) if the field is absent from GitLab's response
	// (e.g. an older GitLab instance or an edition that doesn't expose the
	// setting) — callers cannot distinguish that case from a project whose
	// role was explicitly read as empty, since GitLab never returns an
	// empty string for a populated field. Returns ErrNotFound if the
	// project does not exist. GitHub returns ErrNotSupported.
	GetPipelineVariablesMinimumOverrideRole(ctx context.Context, owner, repo string) (string, error)
	// SetPipelineVariablesMinimumOverrideRole updates that setting via
	// PUT /projects/:id. role must be one of the documented GitLab values
	// (see ValidatePipelineVarOverrideRole); implementations reject any
	// other value, including empty string, without making a request.
	// Returns ErrNotFound if the project does not exist. GitHub returns
	// ErrNotSupported.
	SetPipelineVariablesMinimumOverrideRole(ctx context.Context, owner, repo, role string) error
	// GetJobTokenRepositoryPushAllowed returns the GitLab project setting
	// ci_push_repository_for_job_token_allowed, which lets a job's
	// CI_JOB_TOKEN push to the project repository. Returns ErrNotSupported
	// if the field is absent from GitLab's response (an instance or edition
	// that does not report the setting), so callers can fail closed rather
	// than treat an unreported setting as disabled. Returns ErrNotFound if
	// the project does not exist. GitHub returns ErrNotSupported.
	GetJobTokenRepositoryPushAllowed(ctx context.Context, owner, repo string) (bool, error)
	// GetPushRuleBranchNameRegex returns the branch_name_regex of the
	// GitLab project's push rule (GET /projects/:id/push_rule), which
	// every pushed or API-created branch name must match. Returns
	// ("", nil) when the project has no push rule or the rule sets no
	// branch name regex. Returns ErrNotFound when the endpoint or project
	// is unavailable (push rules are not offered on every GitLab edition)
	// and ErrForbidden when the caller may not read push rules. GitHub
	// returns ErrNotSupported.
	GetPushRuleBranchNameRegex(ctx context.Context, owner, repo string) (string, error)

	// Commit comparison
	// CompareCommits compares two commits and returns their relationship
	// status: "ahead" (head is ahead of base), "behind" (head is behind
	// base), "identical" (same commit), or "diverged" (no linear
	// relationship). Used for SHA-based downgrade detection in upgrade.
	CompareCommits(ctx context.Context, owner, repo, base, head string) (status string, err error)
}

// Pipeline represents a triggered pipeline.
type Pipeline struct {
	ID     int64
	WebURL string
}

// pipelineInputKind identifies which of PipelineInputValue's typed fields
// is populated.
type pipelineInputKind int

const (
	pipelineInputString pipelineInputKind = iota
	pipelineInputNumber
	pipelineInputBoolean
	pipelineInputArray
)

// PipelineInputValue is a single typed value for a GitLab CI/CD pipeline
// input (spec:inputs in .gitlab-ci.yml). GitLab's pipeline-creation API
// accepts string, number, boolean, and array-of-string values for inputs;
// this type constrains callers to exactly those shapes rather than
// accepting an untyped any that could silently serialize something GitLab
// rejects (e.g. a nested object). Construct one with StringInput,
// NumberInput, BoolInput, or ArrayInput. See
// https://docs.gitlab.com/ee/ci/inputs/.
type PipelineInputValue struct {
	kind pipelineInputKind
	str  string
	num  float64
	bl   bool
	arr  []string
}

// StringInput constructs a string-typed pipeline input value.
func StringInput(v string) PipelineInputValue {
	return PipelineInputValue{kind: pipelineInputString, str: v}
}

// NumberInput constructs a number-typed pipeline input value.
func NumberInput(v float64) PipelineInputValue {
	return PipelineInputValue{kind: pipelineInputNumber, num: v}
}

// BoolInput constructs a boolean-typed pipeline input value.
func BoolInput(v bool) PipelineInputValue {
	return PipelineInputValue{kind: pipelineInputBoolean, bl: v}
}

// ArrayInput constructs an array-typed pipeline input value from a slice
// of strings. The slice is copied so later mutation by the caller does not
// affect the constructed value.
func ArrayInput(v []string) PipelineInputValue {
	cp := make([]string, len(v))
	copy(cp, v)
	return PipelineInputValue{kind: pipelineInputArray, arr: cp}
}

// MarshalJSON renders the value as the bare JSON primitive GitLab expects
// for a pipeline input: a JSON string, number, boolean, or array of
// strings — never an object wrapper.
func (v PipelineInputValue) MarshalJSON() ([]byte, error) {
	switch v.kind {
	case pipelineInputNumber:
		return json.Marshal(v.num)
	case pipelineInputBoolean:
		return json.Marshal(v.bl)
	case pipelineInputArray:
		return json.Marshal(v.arr)
	default:
		return json.Marshal(v.str)
	}
}

// ProtectedBranchAccess is one grant on a protected branch.
// A role-based grant has AccessLevel set and UserID/GroupID/DeployKeyID zero.
// A user, group, or deploy-key grant has the corresponding ID set. GitLab
// reports a deploy-key grant with a Maintainer AccessLevel, but it admits
// only the key, not every Maintainer, so callers must not read it as a role
// grant. ID is the forge's
// identifier of this individual entry (zero when the forge does not report
// one); it lets a caller remove exactly this entry later.
// GitLab access levels: 0 (No one), 30 (Developer), 40 (Maintainer),
// 60 (Admin). A role-based grant of N allows identities at N or above.
//
// UnresolvedPrincipal is set when the forge reported a grant to a principal
// (a group, deploy key, or user) it did not identify by ID, for example
// because it withholds the ID from the caller. Such a grant carries no
// UserID/GroupID/DeployKeyID, and its AccessLevel (often 0) says nothing
// about who it admits, so callers must not read it as a role grant or as
// "No one". GitLab reports a hidden principal with a generic label ("Group"
// or "Deploy key") rather than its own name, so a role grant is told apart by
// its exact role label.
type ProtectedBranchAccess struct {
	ID                  int
	AccessLevel         int
	UserID              int
	GroupID             int
	DeployKeyID         int
	MemberRoleID        int
	UnresolvedPrincipal bool
}

// ProtectedBranchRule is the protection configuration for a branch.
// A nil value from GetProtectedBranch means the branch is not protected.
//
// PushAccessLevelsMissing and MergeAccessLevelsMissing are set when the forge
// response omitted the list (or reported it as null) rather than reporting
// it empty, so the rule was only partly read. An explicitly empty list is
// readable and leaves the flag false.
type ProtectedBranchRule struct {
	Name                     string
	PushAccessLevels         []ProtectedBranchAccess
	MergeAccessLevels        []ProtectedBranchAccess
	UnprotectAccessLevels    []ProtectedBranchAccess
	PushAccessLevelsMissing  bool
	MergeAccessLevelsMissing bool
}

// BranchRuleset is a ruleset whose rules apply to a branch.
type BranchRuleset struct {
	ID   int64
	Name string
	// SourceType is where the ruleset is defined: "Repository",
	// "Organization" or "Enterprise".
	SourceType string
	// Source names the repository, organization or enterprise that
	// defines the ruleset.
	Source string
	// Enforcement is "active", "evaluate" or "disabled".
	Enforcement string
	// CurrentUserCanBypass is the ruleset's current_user_can_bypass value
	// for the identity that read it: "always", "pull_requests_only",
	// "never" or "exempt". Empty means the forge did not report it.
	CurrentUserCanBypass string
	// PullRequest is the ruleset's pull request rule for the branch; nil
	// when the ruleset has none.
	PullRequest *PullRequestRule
}

// PullRequestRule is the pull request rule of a ruleset.
type PullRequestRule struct {
	RequiredApprovingReviewCount int
	RequireCodeOwnerReview       bool
	DismissStaleReviewsOnPush    bool
	RequireLastPushApproval      bool
}

// PipelineSchedule represents a scheduled pipeline trigger.
type PipelineSchedule struct {
	ID           int64
	OwnerID      int64 // zero when GitLab did not report an owner
	Description  string
	Ref          string
	Cron         string
	CronTimezone string
	Active       bool
	Variables    map[string]string // schedule-level pipeline variables
}

// PipelineTriggerToken is a GitLab pipeline trigger token.
// Token is populated only in the CreatePipelineTriggerToken response;
// list responses omit it.
//
// OwnerID is the numeric ID of the user the token acts as (GitLab runs
// trigger pipelines with the owner's permissions); 0 means the owner is
// unknown, which callers must treat as unverifiable.
type PipelineTriggerToken struct {
	ID          int64
	Description string
	Token       string
	OwnerID     int64
}

// GitLab project access levels (members API access_level).
const (
	GitLabAccessLevelDeveloper  = 30
	GitLabAccessLevelMaintainer = 40
	GitLabAccessLevelOwner      = 50
)

// ProjectHook is a GitLab project webhook. Token is write-only:
// GitLab never returns the secret on list or update responses.
// URL is the destination, typically a pipeline-trigger URL of the
// form /api/v4/projects/:id/ref/:ref/trigger/pipeline.
type ProjectHook struct {
	ID                       int64
	URL                      string
	Name                     string
	Description              string
	Token                    string
	PushEvents               bool
	IssuesEvents             bool
	ConfidentialIssuesEvents bool
	MergeRequestsEvents      bool
	TagPushEvents            bool
	NoteEvents               bool
	ConfidentialNoteEvents   bool
	JobEvents                bool
	PipelineEvents           bool
	WikiPageEvents           bool
	DeploymentEvents         bool
	ReleasesEvents           bool
	// EnableSSLVerification reflects GitLab's reported state on read.
	// On write, the GitLab client always enforces true regardless of
	// this field's value: Fullsend never disables TLS verification.
	EnableSSLVerification bool
	// AlertStatus is GitLab's reported delivery state on read ("executable",
	// "temporarily_disabled", or "disabled"); "" when the server does not
	// report it. It is never sent on write.
	AlertStatus string
	// DisabledUntil is the RFC 3339 time a temporarily disabled hook is
	// retried, or "" when the hook is not temporarily disabled. Read only.
	DisabledUntil string
}

// HookDeliveryDisabled reports whether GitLab has permanently disabled
// delivery for the hook after repeated failures. Such a hook stays
// configured but never fires until it is re-enabled or recreated.
func (h ProjectHook) HookDeliveryDisabled() bool {
	return h.AlertStatus == "disabled"
}

// OrgMembership is a user's membership in a GitHub organization.
type OrgMembership struct {
	State string // "active" or "pending"
	Role  string // "admin" or "member"
}

// CommentActor is a comment's current-revision actor and the issue or pull
// request it is on (#9602). ActorType is the actor's type (Bot, User, …)
// and ActorLogin its login as the forge spells it (a GitHub Bot without
// the REST "[bot]" suffix); both are empty for a deleted account.
type CommentActor struct {
	OnPullRequest bool
	EntityNodeID  string
	ActorType     string
	ActorLogin    string
}

// IssueOrPullRequestNode is the GraphQL type ("Issue" or "PullRequest") and
// node ID of an issue or pull request: the value type the fake records for
// GetIssueOrPullRequestNodeID lookups. The interface method itself returns the
// typename and node ID as strings.
type IssueOrPullRequestNode struct {
	Typename string
	NodeID   string
}

// GitHubExtensions provides GitHub-specific operations that are not
// part of the cross-forge Client interface. Callers should type-assert
// to this interface when they need GitHub App installation features.
type GitHubExtensions interface {
	// ListOrgInstallations returns all GitHub App installations for the org.
	ListOrgInstallations(ctx context.Context, org string) ([]Installation, error)
	// GetAppClientID returns the OAuth client ID for the named GitHub App.
	GetAppClientID(ctx context.Context, slug string) (string, error)

	// GetIssueOrPullRequestNodeID returns the GraphQL type ("Issue" or
	// "PullRequest") and node ID of issue or pull request number in
	// owner/repo. The node ID is in GitHub's new global-ID format, which
	// GitHub documents for github.com — on GitHub Enterprise Server the
	// ID format follows the server — so on github.com long-lived issues
	// and pull requests report the same ID from this
	// lookup as newly created ones. REST honours the header too (observed
	// on github.com, not documented), so a REST producer can request the
	// new format by sending it; without the header a REST response on an
	// older object still returns the legacy format, and webhook payloads,
	// which cannot carry a request header, are fixed to whatever format
	// GitHub sends. Which canonical format every producer can emit is not
	// settled (see the normalized-entity spec,
	// docs/normative/normalized-entity/v1/README.md).
	// Returns forge.ErrNotFound when no such issue or pull request exists.
	GetIssueOrPullRequestNodeID(ctx context.Context, owner, repo string, number int) (typename, nodeID string, err error)

	// GetCommentActor reads a comment's current-revision actor and the
	// issue or pull request it is on, failing closed when the actor cannot
	// be attributed. Returns forge.ErrNotFound when no such comment exists.
	GetCommentActor(ctx context.Context, commentID string) (CommentActor, error)

	// GetCollaboratorPermission returns the effective GitHub base role
	// (admin, maintain, write, triage, read or none) for username on
	// owner/repo, resolving custom role names from effective permissions.
	// Returns forge.ErrNotFound when the user has no explicit permission.
	GetCollaboratorPermission(ctx context.Context, owner, repo, username string) (role string, err error)

	// GetCollaboratorPermissionDetail returns role_name and permission from
	// the GitHub collaborator permission API without resolving custom roles.
	// Used by the e2e CI gate, which applies a stricter built-in cross-check
	// than GetCollaboratorPermission. Returns forge.ErrNotFound for HTTP 404.
	GetCollaboratorPermissionDetail(ctx context.Context, owner, repo, username string) (GitHubCollaboratorPermissionDetail, error)

	// AddCollaborator grants username a direct collaborator permission
	// (pull, triage, push, maintain, admin) on owner/repo. It returns an
	// error when GitHub only sends an invitation (the user is not an org
	// member), because access does not start until it is accepted.
	AddCollaborator(ctx context.Context, owner, repo, username, permission string) error

	// GetOrgMembership returns username's membership in org.
	// Returns forge.ErrNotFound when the user is not a member and has
	// no pending invitation.
	GetOrgMembership(ctx context.Context, org, username string) (OrgMembership, error)
}

// GitHub issue close reasons: the REST API's state_reason values accepted by
// IssueCloseReasoner.CloseIssueWithReason.
const (
	IssueCloseReasonCompleted  = "completed"
	IssueCloseReasonNotPlanned = "not_planned"
	IssueCloseReasonDuplicate  = "duplicate"
)

// IssueCloseReasoner closes an issue with a forge-native close reason.
// Callers type-assert to it before any write; only the GitHub client
// implements it, because GitLab and Forgejo have no close reason.
type IssueCloseReasoner interface {
	// CloseIssueWithReason closes issue number in owner/repo and records
	// reason, one of IssueCloseReasonCompleted, IssueCloseReasonNotPlanned
	// or IssueCloseReasonDuplicate. Any other reason is rejected without a
	// request. A duplicate reason does not link the canonical issue.
	CloseIssueWithReason(ctx context.Context, owner, repo string, number int, reason string) error
}

// ValidIssueCloseReason reports whether reason is one of the
// IssueCloseReason values.
func ValidIssueCloseReason(reason string) bool {
	switch reason {
	case IssueCloseReasonCompleted, IssueCloseReasonNotPlanned, IssueCloseReasonDuplicate:
		return true
	}
	return false
}

// GitLabRunnerInspector reports whether a GitLab project has a runner that
// can pick up untagged jobs. Callers type-assert to it; only the GitLab
// client implements it.
type GitLabRunnerInspector interface {
	// ProjectHasUntaggedRunner reports whether an online, unpaused runner
	// that accepts untagged jobs (run_untagged) is available to the
	// project. Instance runners count only while the project has shared
	// runners enabled, and group runners only while it has group runners
	// enabled. It needs only project Maintainer access. Any lookup failure
	// (API error, 403) is returned as an error so the caller can fall back
	// to an advisory, not a verdict.
	ProjectHasUntaggedRunner(ctx context.Context, owner, repo string) (bool, error)
}

// GitLabExtensions provides GitLab-specific operations that are not part
// of the cross-forge Client interface. Callers type-assert to this
// interface when they already know a note's parent noteable (issue or
// merge request) type and IID, and want to address it directly instead
// of through GetIssueComment/UpdateIssueComment's ID-only scan — the
// scan is bounded and, because it is driven by the client's own fixed
// noteTarget, cannot find a note whose actual parent type differs from
// how the client was constructed.
type GitLabExtensions interface {
	// GetNoteOnParent fetches a note by its parent noteable's IID and the
	// note's own ID, addressing the GitLab Notes API path directly.
	// parentType must be "issues" or "merge_requests".
	GetNoteOnParent(ctx context.Context, owner, repo, parentType string, parentIID, noteID int) (*IssueComment, error)

	// UpdateNoteOnParent updates a note's body by its parent noteable's
	// IID and the note's own ID, addressing the GitLab Notes API path
	// directly. parentType must be "issues" or "merge_requests".
	UpdateNoteOnParent(ctx context.Context, owner, repo, parentType string, parentIID, noteID int, body string) error
}

// CommentFolder is an optional capability for forges that cannot minimize
// a comment but render a collapsed section inside one. Callers type-assert
// their Client to it and, when present, fold a comment by rewriting its
// body instead of calling MinimizeComment.
type CommentFolder interface {
	// ReplaceCommentBody replaces the body of comment commentID on the
	// issue or change proposal number, the one ListIssueComments lists it
	// under.
	ReplaceCommentBody(ctx context.Context, owner, repo string, number, commentID int, body string) error
}
