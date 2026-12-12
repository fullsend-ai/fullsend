package repos

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/gitlabroles"
)

var gitlabRoleOperationLocks sync.Map // map[string]chan struct{}

// gitlabRoleOperationLock returns the process-local lock for one project: a
// one-slot channel, so acquisition can observe cancellation and a deadline
// where a sync.Mutex could not.
func gitlabRoleOperationLock(owner, repo string) chan struct{} {
	key := owner + "/" + repo
	actual, _ := gitlabRoleOperationLocks.LoadOrStore(key, make(chan struct{}, 1))
	return actual.(chan struct{})
}

// GitLabProjectLeaseVar names the project CI/CD variable that serves as the
// cross-process lease for GitLab role-credential and webhook transactions.
// It exists only while an installer holds it and carries no secret.
const GitLabProjectLeaseVar = "FULLSEND_GITLAB_INSTALL_LEASE"

// gitlabLeaseWait bounds how long an installer waits for another installer's
// lease; gitlabLeasePoll is the interval between attempts.
var (
	gitlabLeaseWait = 2 * time.Minute
	gitlabLeasePoll = 2 * time.Second
)

// gitlabCleanupTimeout bounds compensating requests (such as freeing the
// project lease) that run on a context detached from cancellation.
var gitlabCleanupTimeout = 30 * time.Second

// gitlabCleanupContext returns a bounded context detached from ctx's
// cancellation, so a canceled operation can still undo what it started.
func gitlabCleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), gitlabCleanupTimeout)
}

// LockGitLabProject serializes every GitLab role-credential and webhook
// write transaction on one project: within this process by a mutex, and
// across installer processes (any host) by a lease taken atomically on the
// project itself (see forge.ProjectLeaser). The returned release function
// must be deferred with the caller's error pointer; it frees the lease and
// joins a failed release into *errp so a stuck lease is reported rather than
// silent. A dry run takes only the process-local mutex, since it must not
// write to the project. A nil error pointer still releases both locks but
// discards release errors.
//
// It fails closed: a client that cannot take a lease, or a lease that stays
// held past the wait budget, is an error, and the caller must not proceed
// with credential or webhook changes. The lease is never taken over: a held
// lease is reported, not removed. The lease is not reentrant.
func LockGitLabProject(ctx context.Context, client forge.Client, owner, repo string, dryRun bool) (func(errp *error), error) {
	local := gitlabRoleOperationLock(owner, repo)
	// One deadline-bound context covers the whole acquisition: the
	// process-local lock and every cross-process lease request, including a
	// request the live client is retrying on Retry-After. The release below
	// stays on a detached context.
	acquireCtx, cancelAcquire := context.WithTimeout(ctx, gitlabLeaseWait)
	defer cancelAcquire()
	// budgetErr reports why acquisition stopped when it was the caller's own
	// cancellation; nil means the acquisition budget ran out.
	budgetErr := func(what string) error {
		if ctx.Err() != nil {
			return fmt.Errorf("%s: %w", what, ctx.Err())
		}
		return nil
	}
	select {
	case local <- struct{}{}:
	case <-acquireCtx.Done():
		if err := budgetErr("waiting for another operation in this process to finish"); err != nil {
			return nil, err
		}
		return nil, errors.New("another fullsend operation in this process holds the project lock. Wait for it to finish, then re-run")
	}
	unlockLocal := func() { <-local }
	// A free channel and cancellation can both be ready. Do not let select's
	// random choice admit an already-canceled operation, including dry runs.
	if err := acquireCtx.Err(); err != nil {
		unlockLocal()
		return nil, fmt.Errorf("taking the process-local project lock: %w", err)
	}
	if dryRun {
		return func(*error) { unlockLocal() }, nil
	}
	leaser, ok := client.(forge.ProjectLeaser)
	if !ok {
		unlockLocal()
		return nil, errors.New("this GitLab client cannot take the project lease that serializes installers across processes, so the operation was refused")
	}
	holder, err := newGitLabLeaseHolder()
	if err != nil {
		unlockLocal()
		return nil, err
	}
	// releaseOnFailure frees a lease this acquisition may have created
	// before giving up. The release is holder-checked, so it frees only a
	// lease carrying this acquisition's holder and never another
	// installer's.
	releaseOnFailure := func(why string) error {
		releaseCtx, cancel := gitlabCleanupContext(ctx)
		defer cancel()
		relErr := leaser.ReleaseProjectLease(releaseCtx, owner, repo, GitLabProjectLeaseVar, holder)
		unlockLocal()
		if relErr != nil {
			return safeAPIError(fmt.Sprintf("releasing the project lease %s; delete CI/CD variable %s manually if it remains", why, GitLabProjectLeaseVar), relErr)
		}
		return nil
	}
	heldElsewhere := fmt.Errorf("another fullsend installer holds the project lease (CI/CD variable %s). Wait for it to finish; if no installer is running, delete that variable, then re-run", GitLabProjectLeaseVar)
	for {
		acquired, err := leaser.AcquireProjectLease(acquireCtx, owner, repo, GitLabProjectLeaseVar, holder)
		if acquired && err == nil && acquireCtx.Err() != nil {
			// The lease request outlived the budget: do not proceed on a
			// lease the caller was told it would not wait for.
			cleanupErr := releaseOnFailure("granted after the wait budget expired")
			if cerr := budgetErr("waiting for another installer to finish"); cerr != nil {
				return nil, errors.Join(cerr, cleanupErr)
			}
			return nil, errors.Join(heldElsewhere, cleanupErr)
		}
		if err != nil {
			// A failed request is ambiguous: GitLab may have committed the
			// variable before the response was lost or the budget expired.
			cleanupErr := releaseOnFailure("after a failed acquisition")
			if acquireCtx.Err() != nil {
				if cerr := budgetErr("waiting for another installer to finish"); cerr != nil {
					return nil, errors.Join(cerr, cleanupErr)
				}
				return nil, errors.Join(heldElsewhere, cleanupErr)
			}
			return nil, errors.Join(safeAPIError("taking the project lease that serializes installers", err), cleanupErr)
		}
		if acquired {
			break
		}
		select {
		case <-acquireCtx.Done():
			unlockLocal()
			if cerr := budgetErr("waiting for another installer to finish"); cerr != nil {
				return nil, cerr
			}
			return nil, heldElsewhere
		case <-time.After(gitlabLeasePoll):
		}
	}
	return func(errp *error) {
		defer unlockLocal()
		// The release is independent of the operation context so a canceled
		// operation still frees the lease.
		releaseCtx, cancel := gitlabCleanupContext(ctx)
		defer cancel()
		if relErr := leaser.ReleaseProjectLease(releaseCtx, owner, repo, GitLabProjectLeaseVar, holder); relErr != nil && errp != nil {
			*errp = errors.Join(*errp, safeAPIError(fmt.Sprintf("releasing the project lease; delete CI/CD variable %s manually", GitLabProjectLeaseVar), relErr))
		}
	}, nil
}

// GitLabProjectLease is an opaque capability proving that its holder took the
// cross-process project lease for one project. It is issued only by
// LockGitLabProjectLease after a successful non-dry-run remote acquisition and
// stops being valid when the lease is released.
type GitLabProjectLease struct {
	owner, repo string
	held        atomic.Bool
}

// holds reports whether the lease is still held for owner/repo.
func (l *GitLabProjectLease) holds(owner, repo string) bool {
	return l != nil && l.owner == owner && l.repo == repo && l.held.Load()
}

// LockGitLabProjectLease is LockGitLabProject for a non-dry-run transaction
// that must prove it holds the project lease: it also returns the lease
// capability, which is invalidated before the lease is released.
func LockGitLabProjectLease(ctx context.Context, client forge.Client, owner, repo string) (*GitLabProjectLease, func(errp *error), error) {
	release, err := LockGitLabProject(ctx, client, owner, repo, false)
	if err != nil {
		return nil, nil, err
	}
	lease := &GitLabProjectLease{owner: owner, repo: repo}
	lease.held.Store(true)
	return lease, func(errp *error) {
		lease.held.Store(false)
		release(errp)
	}, nil
}

// newGitLabLeaseHolder returns a value unique to this lock acquisition. It
// contains only an opaque nonce, without local machine identifiers.
func newGitLabLeaseHolder() (string, error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generating the project lease holder: %w", err)
	}
	return hex.EncodeToString(nonce), nil
}

// gitlabMaskablePattern matches GitLab's allowed charset for a maskable
// CI/CD variable value. A value outside this charset, shorter than 8
// characters, or spanning multiple lines cannot be masked; GitLab would
// otherwise silently fall back to storing it unmasked.
var gitlabMaskablePattern = regexp.MustCompile(`^[a-zA-Z0-9@:.+/=_~-]+$`)

// canMaskGitLabValue reports whether value meets GitLab's masking
// constraints for a CI/CD variable (protected + masked secret).
func canMaskGitLabValue(value string) bool {
	return len(value) >= 8 && gitlabMaskablePattern.MatchString(value)
}

// ProjectAccessToken is the subset of a GitLab project access token
// needed to store a role credential. Token is the secret value and is
// present only at creation time; it must never appear in logs, status,
// or Error strings.
type ProjectAccessToken struct {
	ID        int
	Name      string
	Token     string
	Active    bool
	ExpiresAt string
	Revoked   bool
	UserID    int
}

// ProjectAccessTokenClient creates, lists, and revokes GitLab project
// access tokens. Implementations must not log token values. List results
// typically omit Token (GitLab returns the secret only at creation).
type ProjectAccessTokenClient interface {
	CreateProjectAccessToken(ctx context.Context, owner, repo, name string, scopes []string, accessLevel int, expiresAt string) (*ProjectAccessToken, error)
	ListProjectAccessTokens(ctx context.Context, owner, repo string) ([]ProjectAccessToken, error)
	RevokeProjectAccessToken(ctx context.Context, owner, repo string, tokenID int) error
}

// RoleProvisionConfig is the input to ProvisionGitLabRoleCredentials.
type RoleProvisionConfig struct {
	Owner    string
	Repo     string
	Client   forge.Client
	Tokens   ProjectAccessTokenClient
	Registry gitlabroles.Registry
	// RegistryProvided is true when the operator explicitly supplied
	// --gitlab-role-registry this run, as opposed to Registry being
	// populated from a previously stored registry variable. Used only
	// to decide whether to surface a diagnostic when the supplied
	// registry is not persisted.
	RegistryProvided bool
	// ProvidedTokens maps a role name to an administrator-supplied
	// PAT (free-tier enrollment or a custom own credential). Values
	// must never be logged.
	ProvidedTokens map[gitlabroles.Role]string
	// ForceRotation and ForceRoles mirror the operator's --rotate-gitlab-roles
	// request for this run (empty ForceRoles means every role). Install
	// convergence uses them only to leave a held ambiguous supplied publication
	// to that explicitly requested rotation instead of failing the install
	// before rotation can run.
	ForceRotation bool
	ForceRoles    []gitlabroles.Role
	Now           time.Time
	DryRun        bool

	// requestedSuppliedTokenIDs and deferOutgoingCleanup carry the install's
	// supplied-credential preflight into convergence's rotation calls, so grace
	// cleanup for one role cannot revoke a credential supplied for another.
	requestedSuppliedTokenIDs []int
	deferOutgoingCleanup      bool
}

// RoleProvisionFailure is a per-role error. Reason and Secret are
// names and messages only — never token values.
type RoleProvisionFailure struct {
	Role   gitlabroles.Role
	Secret string
	Reason string
}

// RoleProvisionResult is the observable outcome of a provision run.
// Token values are not included.
type RoleProvisionResult struct {
	Report          gitlabroles.Report
	Created         []gitlabroles.Role
	Enrolled        []gitlabroles.Role
	Skipped         []gitlabroles.Role
	Reused          []gitlabroles.Role
	Failed          []RoleProvisionFailure
	RegistryWritten bool
	DryRun          bool
	Diagnostics     []string
}

// GitLabPATExpiresAt returns the YYYY-MM-DD expiry GitLab expects for a
// project access token. GitLab evaluates expires_at in UTC.
func GitLabPATExpiresAt(now time.Time) string {
	return now.UTC().AddDate(1, 0, 0).Format("2006-01-02")
}

// IsGitLabRoleManagedVar reports whether a FULLSEND_* CI/CD variable is
// a GitLab role-credential artifact (registry, built-in or custom role
// secret), or the legacy shared token. This is an orphan-detection
// classification only: it tells drift/orphan scans that the name is
// recognized role-identity state, not an unmanaged leftover. It does not
// mean the variable is removed on uninstall — the legacy FULLSEND_FORGE_TOKEN
// shared token is deliberately excluded from automatic uninstall cleanup
// (see gitLabRoleUninstallVars and extraGitLabRoleUninstallVars) and
// requires manual cleanup.
func IsGitLabRoleManagedVar(name string) bool {
	switch name {
	case forge.SecretForgeToken, forge.VarGitLabRoleRegistry,
		forge.VarGitLabRoleRotation, forge.VarGitLabPollerGenerations,
		forge.VarGitLabTriggerAccount, forge.SecretGitLabTriggerAccountToken,
		forge.VarGitLabDispatchActivation, forge.VarGitLabBotUserIDs,
		forge.SecretGitLabPollerToken, forge.SecretGitLabAnalystToken,
		forge.SecretGitLabCoderToken:
		return true
	}
	return strings.HasPrefix(name, "FULLSEND_GITLAB_ROLE_") && strings.HasSuffix(name, "_TOKEN")
}

// appendBuiltinRoleReadiness adds Poller/Analyst/Coder verification
// lines from CheckBuiltinReadiness. Names only; never token values.
func appendBuiltinRoleReadiness(status *RepoStatus, present map[string]bool, reg gitlabroles.Registry, lifecycle map[gitlabroles.Role]gitlabroles.LifecycleState) gitlabroles.BuiltinReadiness {
	if status == nil {
		return gitlabroles.BuiltinReadiness{}
	}
	check := gitlabroles.CheckBuiltinReadiness(present, reg).WithLifecycle(lifecycle)
	status.GitLabRoleDiagnostics = append(status.GitLabRoleDiagnostics, check.Diagnostics...)
	return check
}

// appendRegisteredRoleReadiness adds readiness diagnostics for every role in
// the trusted registry, including custom roles. This keeps repos status honest
// about the same mapping checks job routing enforces.
func appendRegisteredRoleReadiness(status *RepoStatus, present map[string]bool, reg gitlabroles.Registry, lifecycle map[gitlabroles.Role]gitlabroles.LifecycleState) gitlabroles.RegisteredReadiness {
	if status == nil {
		return gitlabroles.RegisteredReadiness{}
	}
	check := gitlabroles.CheckRegisteredReadiness(present, reg).WithLifecycle(lifecycle)
	status.GitLabRoleDiagnostics = append(status.GitLabRoleDiagnostics, check.Diagnostics...)
	return check
}

// gitLabRoleUninstallVars is the static role-credential variable set
// deleted on uninstall. Custom FULLSEND_GITLAB_ROLE_*_TOKEN names are
// discovered at uninstall time from ListRepoVariables. This does not
// include the legacy FULLSEND_FORGE_TOKEN shared secret: uninstall no
// longer removes it automatically, so a repository installed before
// the role-only rollout may require manual cleanup of that secret and
// its matching fullsend-bot project access token.
var gitLabRoleUninstallVars = []string{
	forge.VarGitLabRoleRegistry,
	forge.VarGitLabRoleRotation,
	forge.VarGitLabBotUserIDs,
	forge.SecretGitLabPollerToken,
	forge.SecretGitLabAnalystToken,
	forge.SecretGitLabCoderToken,
}

// ProvisionGitLabRoleCredentials creates or enrolls credentials for
// every registered role (built-in and custom), stores them as
// protected masked CI/CD variables, writes the registry, and reports
// which roles are ready.
//
// It never revokes or overwrites FULLSEND_FORGE_TOKEN. Existing role
// secrets are left in place (reinstall / retry). A failed role does
// not roll back roles that already succeeded. A repository installed
// before the role-only rollout may still carry FULLSEND_FORGE_TOKEN;
// provisioning does not retire it, and no automated path does — that
// leftover secret and its matching fullsend-bot project access token
// require manual cleanup.
func ProvisionGitLabRoleCredentials(ctx context.Context, cfg RoleProvisionConfig) (_ RoleProvisionResult, err error) {
	result := RoleProvisionResult{DryRun: cfg.DryRun}
	// Registered before the lease release so it runs after it: a failure at any
	// later point, including a failed release, still carries the operator
	// warnings gathered so far (such as a retained protected-branch grant) in
	// the returned error, because callers discard the result on error.
	defer func() { err = attachDiagnosticsToError(err, result.Diagnostics) }()
	if cfg.Client == nil {
		return result, fmt.Errorf("GitLab role provisioning requires a forge client")
	}
	// A typed-nil service-account client counts as no token client.
	cfg.Tokens = normalizeServiceAccountClient(cfg.Tokens)
	release, lockErr := LockGitLabProject(ctx, cfg.Client, cfg.Owner, cfg.Repo, cfg.DryRun)
	if lockErr != nil {
		return result, lockErr
	}
	defer release(&err)
	reg := cfg.Registry
	if len(reg.Registrations()) == 0 {
		reg = gitlabroles.BuiltinRegistry()
	}

	present, presErr := gitLabRolePresence(ctx, cfg.Client, cfg.Owner, cfg.Repo, reg)
	if presErr != nil {
		return result, fmt.Errorf("reading GitLab role credential presence: %w", presErr)
	}
	if err := writeGitLabRoleRegistry(ctx, cfg, &result); err != nil {
		return result, err
	}

	provisionOwnRoles(ctx, cfg, reg, present, &result)

	present, presErr = gitLabRolePresence(ctx, cfg.Client, cfg.Owner, cfg.Repo, reg)
	if presErr != nil {
		return result, fmt.Errorf("reading GitLab role credential presence: %w", presErr)
	}
	result.Report = gitlabroles.Diagnose(present, reg)
	result.Diagnostics = append(result.Diagnostics, result.Report.Diagnostics...)
	if secretLeak(result) != "" {
		return RoleProvisionResult{}, fmt.Errorf("internal error: provision result leaked a secret value")
	}
	return result, nil
}

// validateProvidedTokenRoles records a failure for every
// --gitlab-role-token key that does not match a registered role name, so
// a misspelled or unregistered role name is never silently ignored.
func validateProvidedTokenRoles(cfg RoleProvisionConfig, reg gitlabroles.Registry, result *RoleProvisionResult) {
	if len(cfg.ProvidedTokens) == 0 {
		return
	}
	roles := make([]gitlabroles.Role, 0, len(cfg.ProvidedTokens))
	for role := range cfg.ProvidedTokens {
		roles = append(roles, role)
	}
	sort.Slice(roles, func(i, j int) bool { return roles[i] < roles[j] })
	for _, role := range roles {
		if _, ok := reg.Lookup(role); !ok {
			result.Failed = append(result.Failed, RoleProvisionFailure{
				Role:   role,
				Reason: "administrator-provided token does not match a registered role",
			})
		}
	}
}

func provisionOwnRoles(ctx context.Context, cfg RoleProvisionConfig, reg gitlabroles.Registry, present map[string]bool, result *RoleProvisionResult) {
	validateProvidedTokenRoles(cfg, reg, result)

	now := cfg.Now
	if now.IsZero() {
		now = time.Now()
	}
	expiresAt := GitLabPATExpiresAt(now)

	// Resolve every supplied credential before any role is converged, so
	// convergence's grace cleanup for an earlier-ordered role cannot revoke a
	// credential the administrator supplied for another role.
	if cfg.Tokens != nil && !cfg.DryRun {
		ids, unresolved := resolveRequestedSuppliedTokenIDs(ctx, cfg.Tokens, cfg.ProvidedTokens, nil)
		cfg.requestedSuppliedTokenIDs = ids
		cfg.deferOutgoingCleanup = unresolved
	}

	for _, rec := range reg.Registrations() {
		if rec.Credential.Kind == gitlabroles.CredentialReuse {
			result.Reused = append(result.Reused, rec.Name)
			continue
		}
		secret := rec.Credential.SecretName
		if present[secret] {
			result.Skipped = append(result.Skipped, rec.Name)
			if !cfg.DryRun {
				backfillInitialDistributionProof(ctx, cfg, rec, now, result)
			}
			convergeInstalledServiceAccount(ctx, cfg, rec, now, true, result)
			continue
		}
		failedBefore := len(result.Failed)
		convergeInstalledServiceAccount(ctx, cfg, rec, now, false, result)
		if len(result.Failed) > failedBefore {
			continue
		}
		if provided := strings.TrimSpace(cfg.ProvidedTokens[rec.Name]); provided != "" {
			if !canMaskGitLabValue(provided) {
				result.Failed = append(result.Failed, RoleProvisionFailure{
					Role:   rec.Name,
					Secret: secret,
					Reason: "administrator-provided credential cannot be masked (must be a single line of at least 8 characters using GitLab's allowed charset)",
				})
				continue
			}
			if cfg.DryRun {
				result.Enrolled = append(result.Enrolled, rec.Name)
				continue
			}
			// Persist the supplied transition and the credential's owner
			// exclusion before publishing it, and refuse to publish when that
			// write fails: a published supplied credential whose state still
			// describes the role as managed could let later cleanup treat it
			// as fullsend-minted. The enrollment replaces any stale entry
			// left for the role (the secret was removed but its rotation-state
			// entry remained), moving a previous supplied owner into the
			// permanent exclusions. The owner and token ID are recorded while
			// the credential still authenticates. If publication then fails,
			// the role secret stays absent. An entry with a recorded owner
			// stays attributable, so the next run enrolls again; an ownerless
			// entry could not be attributed without the installed secret and
			// would make that retry fail closed, so it is rolled back.
			// A credential that cannot be authenticated, or that does not
			// satisfy the role's credential policy and access requirements,
			// is rejected before any state is recorded or the secret is
			// written.
			identity, verifyErr := verifiedSuppliedIdentity(ctx, cfg.Tokens, cfg.Owner, cfg.Repo, provided, roleTokenName(rec), now)
			if verifyErr != nil {
				result.Failed = append(result.Failed, RoleProvisionFailure{
					Role:   rec.Name,
					Secret: secret,
					Reason: "administrator-provided credential rejected: " + verifyErr.Error() + "; credential not stored",
				})
				continue
			}
			rollbackEnrollment, retainedManaged, err := recordSuppliedEnrollment(ctx, cfg.Client, cfg.Owner, cfg.Repo, rec.Name, identity, now)
			if err != nil {
				result.Failed = append(result.Failed, RoleProvisionFailure{
					Role:   rec.Name,
					Secret: secret,
					Reason: "recording administrator-provided credential enrollment state failed; credential not stored",
				})
				continue
			}
			// A supplied Poller's owner is granted protected-branch pipeline
			// access only now that enrollment is recorded, and the access is
			// reread before the secret is published. The recorded owner keeps
			// the entry attributable, so the next run enrolls again.
			// A grant added here is rolled back, by the exact entry this
			// enrollment added, when access cannot be confirmed or the
			// credential is proven unpublished; a grant that cannot be safely
			// removed is reported instead.
			grantProbe := probeSuppliedPollerGrant(ctx, cfg.Client, cfg.Owner, cfg.Repo, roleTokenName(rec), identity)
			if accessErr := establishSuppliedPollerAccess(ctx, cfg.Tokens, cfg.Owner, cfg.Repo, roleTokenName(rec), identity); accessErr != nil {
				if note := grantProbe.rollback(ctx, cfg.Client, cfg.Owner, cfg.Repo, string(rec.Name), identity); note != "" {
					result.Diagnostics = append(result.Diagnostics, note)
				}
				result.Failed = append(result.Failed, RoleProvisionFailure{
					Role:   rec.Name,
					Secret: secret,
					Reason: "administrator-provided credential rejected: " + accessErr.Error() + "; credential not stored",
				})
				continue
			}
			if err := cfg.Client.CreateRepoSecret(ctx, cfg.Owner, cfg.Repo, secret, provided); err != nil {
				// A write error does not prove the variable was not committed.
				// The secret was absent before this write, so a read-back that
				// positively shows it still absent proves the credential was not
				// published: the merge grant is then rolled back, and so is an
				// ownerless enrollment. If it is present or the read-back fails,
				// the credential may be installed and still needs the access, so
				// the grant is reported as retained and an ownerless supplied
				// intent is kept: the next run attributes the installed
				// credential or fails closed instead of treating it as managed.
				absent := suppliedRoleSecretAbsent(ctx, cfg.Client, cfg.Owner, cfg.Repo, secret)
				if note := grantProbe.settleSuppliedPollerGrant(ctx, cfg.Client, cfg.Owner, cfg.Repo, string(rec.Name), identity, absent); note != "" {
					result.Diagnostics = append(result.Diagnostics, note)
				}
				if identity.UserID <= 0 {
					if !absent {
						result.Diagnostics = append(result.Diagnostics, fmt.Sprintf(
							"%s: publication of the administrator-provided credential may have been committed; the supplied enrollment state is retained and the next install attributes the installed credential or fails closed", rec.Name))
					} else if rbErr := rollbackEnrollment(ctx); rbErr != nil {
						result.Diagnostics = append(result.Diagnostics, fmt.Sprintf(
							"%s: rolling back the unpublished enrollment state failed; the next install may fail closed until the role's rotation state is repaired", rec.Name))
					}
				}
				result.Failed = append(result.Failed, RoleProvisionFailure{
					Role:   rec.Name,
					Secret: secret,
					Reason: failureReason("storing administrator-provided credential failed", err, provided),
				})
				continue
			}
			present[secret] = true
			result.Enrolled = append(result.Enrolled, rec.Name)
			if retainedManaged > 0 {
				result.Diagnostics = append(result.Diagnostics, fmt.Sprintf(
					"%s: %d previously distributed managed credential(s) remain recorded but are not retired automatically by this enrollment; they stay usable until they expire or are revoked manually", rec.Name, retainedManaged))
			}
			continue
		}
		if cfg.DryRun {
			result.Created = append(result.Created, rec.Name)
			continue
		}
		if cfg.Tokens == nil {
			result.Failed = append(result.Failed, RoleProvisionFailure{
				Role:   rec.Name,
				Secret: secret,
				Reason: "no GitLab token client and no administrator-provided credential",
			})
			continue
		}
		tokenName := rec.Credential.TokenName
		if tokenName == "" {
			tokenName = gitlabroles.CustomTokenName(rec.Name)
		}
		// Missing-secret provisioning honors the same project-wide exclusions
		// as convergence: an account recorded as supplied or excluded under any
		// role is never selected, re-membered, or given a credential here.
		tokens := normalizeServiceAccountClient(cfg.Tokens)
		if sa, ok := tokens.(ServiceAccountTokenClient); ok {
			state, _, stateErr := loadRotationState(ctx, cfg.Client, cfg.Owner, cfg.Repo)
			if stateErr == nil {
				sa, _, stateErr = sa.withProjectExclusions(ctx, cfg.Owner, cfg.Repo, state)
			}
			if stateErr != nil {
				result.Failed = append(result.Failed, RoleProvisionFailure{
					Role:   rec.Name,
					Secret: secret,
					Reason: "project-wide account exclusions could not be resolved; no credential created",
				})
				continue
			}
			tokens = sa
		}
		tok, err := tokens.CreateProjectAccessToken(ctx, cfg.Owner, cfg.Repo, tokenName,
			gitlabroles.TokenScopes(), gitlabroles.DeveloperAccessLevel, expiresAt)
		if err != nil {
			result.Failed = append(result.Failed, RoleProvisionFailure{
				Role:   rec.Name,
				Secret: secret,
				Reason: failureReason(roleTokenCreationFailureReason(err), err),
			})
			continue
		}
		if tok == nil || strings.TrimSpace(tok.Token) == "" {
			if tok != nil && tok.ID != 0 {
				_ = cfg.Tokens.RevokeProjectAccessToken(ctx, cfg.Owner, cfg.Repo, tok.ID)
			}
			result.Failed = append(result.Failed, RoleProvisionFailure{
				Role:   rec.Name,
				Secret: secret,
				Reason: "project access token creation returned no value",
			})
			continue
		}
		// A role entry that still describes a removed supplied credential gets a
		// recoverable intent before the managed replacement is published, so a
		// failed completion write below is resolved by recovery on a later run
		// instead of being retained as the supplied credential.
		rollbackIntent, intentErr := recordProvisioningIntent(ctx, cfg.Client, cfg.Owner, cfg.Repo, rec.Name, tok.ID)
		if intentErr != nil {
			if tok.ID != 0 {
				_ = cfg.Tokens.RevokeProjectAccessToken(ctx, cfg.Owner, cfg.Repo, tok.ID)
			}
			result.Failed = append(result.Failed, RoleProvisionFailure{
				Role:   rec.Name,
				Secret: secret,
				Reason: "recording the provisioning intent failed; credential not published",
			})
			continue
		}
		if err := cfg.Client.CreateRepoSecret(ctx, cfg.Owner, cfg.Repo, secret, tok.Token); err != nil {
			// A write error does not prove the variable was not committed.
			// The secret was absent before this write, so revoke the
			// replacement and roll back the provisioning intent only when a
			// read-back positively shows it is still absent. If it is present
			// or the read-back fails, keep the incoming-token intent and the
			// replacement token: ordinary recovery then replaces the possibly
			// installed credential instead of leaving it as unknown
			// provenance or as the old supplied credential.
			if exists, existsErr := cfg.Client.RepoSecretExists(ctx, cfg.Owner, cfg.Repo, secret); existsErr != nil || exists {
				result.Diagnostics = append(result.Diagnostics, fmt.Sprintf(
					"%s: publication of the role credential may have been committed; the provisioning intent is retained and a later install or rotation run replaces the possibly installed credential", rec.Name))
				result.Failed = append(result.Failed, RoleProvisionFailure{
					Role:   rec.Name,
					Secret: secret,
					Reason: failureReason("storing role credential failed", err, tok.Token),
				})
				continue
			}
			if tok.ID != 0 {
				_ = cfg.Tokens.RevokeProjectAccessToken(ctx, cfg.Owner, cfg.Repo, tok.ID)
			}
			if rollbackIntent != nil {
				if rbErr := rollbackIntent(ctx); rbErr != nil {
					result.Diagnostics = append(result.Diagnostics, fmt.Sprintf(
						"%s: restoring the rotation-state entry after a failed publication failed; a later rotation run recovers it", rec.Name))
				}
			}
			result.Failed = append(result.Failed, RoleProvisionFailure{
				Role:   rec.Name,
				Secret: secret,
				Reason: failureReason("storing role credential failed", err, tok.Token),
			})
			continue
		}
		present[secret] = true
		result.Created = append(result.Created, rec.Name)
		// Record rotation-state proof of this initial distribution so a
		// later RotateGitLabRoleCredentials run does not treat this
		// healthy, just-provisioned PAT as an unproven orphan and
		// immediately mint a replacement for it.
		if err := recordProvisionedDistribution(ctx, cfg.Client, cfg.Owner, cfg.Repo, rec.Name, tok.ID, expiresAt, now); err != nil {
			result.Diagnostics = append(result.Diagnostics, fmt.Sprintf(
				"%s: recording rotation-state distribution proof failed; a future rotation run will treat this credential as unproven and replace it", rec.Name))
		}
	}
}

func writeGitLabRoleRegistry(ctx context.Context, cfg RoleProvisionConfig, result *RoleProvisionResult) error {
	if cfg.DryRun {
		result.RegistryWritten = true
		return nil
	}
	raw, err := gitlabroles.MarshalCustomRoles(cfg.Registry)
	if err != nil {
		return fmt.Errorf("encoding GitLab role registry: %w", err)
	}
	if err := cfg.Client.UpdateCIVariable(ctx, cfg.Owner, cfg.Repo, forge.VarGitLabRoleRegistry, raw, true); err != nil {
		return fmt.Errorf("writing %s: %w", forge.VarGitLabRoleRegistry, err)
	}
	result.RegistryWritten = true
	return nil
}

// LoadGitLabRoleState reads the registered role policy and per-secret
// presence from a repository. Migration state is deliberately not read.
func LoadGitLabRoleState(ctx context.Context, client forge.Client, owner, repo string) (gitlabroles.Registry, map[string]bool, error) {
	regRaw, _, err := client.GetRepoVariable(ctx, owner, repo, forge.VarGitLabRoleRegistry)
	if err != nil {
		return gitlabroles.Registry{}, nil, fmt.Errorf("reading %s: %w", forge.VarGitLabRoleRegistry, err)
	}
	reg, err := gitlabroles.ParseRegistry(regRaw)
	if err != nil {
		return gitlabroles.Registry{}, nil, err
	}
	present, err := gitLabRolePresence(ctx, client, owner, repo, reg)
	if err != nil {
		return gitlabroles.Registry{}, nil, err
	}
	return reg, present, nil
}

func gitLabRolePresence(ctx context.Context, client forge.Client, owner, repo string, reg gitlabroles.Registry) (map[string]bool, error) {
	names := make(map[string]struct{})
	for _, rec := range reg.Registrations() {
		if rec.Credential.SecretName != "" {
			names[rec.Credential.SecretName] = struct{}{}
		}
	}
	present := make(map[string]bool, len(names))
	for name := range names {
		exists, err := client.RepoSecretExists(ctx, owner, repo, name)
		if err != nil {
			return nil, fmt.Errorf("checking secret %s: %w", name, err)
		}
		present[name] = exists
	}
	return present, nil
}

func extraGitLabRoleUninstallVars(ctx context.Context, client forge.Client, owner, repo string, already []string) []string {
	seen := make(map[string]struct{}, len(already)+8)
	for _, n := range already {
		seen[n] = struct{}{}
	}
	var extra []string
	add := func(name string) {
		if name == "" {
			return
		}
		// FULLSEND_FORGE_TOKEN is the legacy shared credential, not
		// role-identity state: uninstall no longer retires it
		// automatically, so it must not be auto-discovered here even
		// though IsGitLabRoleManagedVar still recognizes the name for
		// orphan-detection purposes elsewhere.
		if name == forge.SecretForgeToken {
			return
		}
		// The Poller generation document records quarantine and retirement
		// obligations for replacement Poller accounts and triggers.
		// Deleting it here would forget them, so it is not in the generic
		// variable list. CleanupGitLabRoleIdentityLocked retires it only after
		// every account it records was cleaned up, and keeps it otherwise.
		if name == forge.VarGitLabPollerGenerations {
			return
		}
		// The trigger-account ledger records the account, grant, trigger
		// token and any interrupted bootstrap, and its token sink holds a
		// live credential. Only the dedicated trigger-account removal, which
		// proves ownership of each resource first, deletes them.
		if name == forge.VarGitLabTriggerAccount || name == forge.SecretGitLabTriggerAccountToken {
			return
		}
		if !IsGitLabRoleManagedVar(name) {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		extra = append(extra, name)
	}
	// ListRepoVariables is best-effort: a list error must not hide names we
	// can still recover from the stored registry. Built-in secrets stay on
	// the static uninstall list either way.
	if vars, err := client.ListRepoVariables(ctx, owner, repo); err == nil {
		for name := range vars {
			add(name)
		}
	}
	if raw, exists, err := client.GetRepoVariable(ctx, owner, repo, forge.VarGitLabRoleRegistry); err == nil && exists {
		if reg, perr := gitlabroles.ParseRegistry(raw); perr == nil {
			for _, rec := range reg.Registrations() {
				add(rec.Credential.SecretName)
			}
		}
	}
	sort.Strings(extra)
	return extra
}

// gitlabRoleIdentityVarNames returns the GitLab role-identity variables
// and secrets that uninstall removes: the registry, rotation document,
// and every built-in or custom role secret. It deliberately excludes
// the legacy FULLSEND_FORGE_TOKEN shared credential — a repository
// installed before the role-only rollout may require manual cleanup of
// that secret and its matching fullsend-bot project access token.
func gitlabRoleIdentityVarNames(ctx context.Context, client forge.Client, owner, repo string) []string {
	already := make([]string, 0, len(gitLabRoleUninstallVars))
	already = append(already, gitLabRoleUninstallVars...)
	return append(already, extraGitLabRoleUninstallVars(ctx, client, owner, repo, already)...)
}

func isGitLabIdentityUninstallVar(name string) bool {
	return IsGitLabRoleManagedVar(name)
}

func isGitLabRoleSecretName(name string) bool {
	switch name {
	case forge.SecretGitLabPollerToken, forge.SecretGitLabAnalystToken, forge.SecretGitLabCoderToken:
		return true
	}
	return strings.HasPrefix(name, "FULLSEND_GITLAB_ROLE_") && strings.HasSuffix(name, "_TOKEN")
}

// attachDiagnosticsToError appends operator diagnostics gathered before a
// failure to err, so a warning such as a retained protected-branch merge grant
// reaches the operator even though callers discard the partial result when an
// error is returned. It leaves err unchanged when there is nothing to report,
// and drops diagnostics that look like they carry token material.
func attachDiagnosticsToError(err error, diagnostics []string) error {
	if err == nil || len(diagnostics) == 0 {
		return err
	}
	if secretLeak(RoleProvisionResult{Diagnostics: diagnostics}) != "" {
		return err
	}
	return fmt.Errorf("%w; diagnostics gathered before the failure: %s", err, strings.Join(diagnostics, "; "))
}

func secretLeak(result RoleProvisionResult) string {
	needles := []string{"glpat-", "glptt-", "gldt-"}
	check := func(s string) string {
		lower := strings.ToLower(s)
		for _, n := range needles {
			if strings.Contains(lower, n) {
				return n
			}
		}
		return ""
	}
	for _, d := range result.Diagnostics {
		if n := check(d); n != "" {
			return n
		}
	}
	for _, f := range result.Failed {
		if n := check(f.Reason); n != "" {
			return n
		}
		if n := check(string(f.Role)); n != "" {
			return n
		}
		if n := check(f.Secret); n != "" {
			return n
		}
	}
	for _, d := range result.Report.Diagnostics {
		if n := check(d); n != "" {
			return n
		}
	}
	return ""
}
