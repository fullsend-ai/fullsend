package steps

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/world"
)

// cleanupMaxAttempts is the maximum number of attempts for a cleanup
// operation before giving up. Overridable in tests to avoid real waits.
var cleanupMaxAttempts = 3

// cleanupBaseDelay is the base delay between cleanup retry attempts.
// Actual delay doubles with each attempt (exponential backoff).
// Overridable in tests to avoid real waits.
var cleanupBaseDelay = 500 * time.Millisecond

// cleanupRetry runs fn up to cleanupMaxAttempts times, retrying only on
// transient errors (as determined by forge.IsTransient). Non-transient
// errors and nil are returned immediately. When all retries are
// exhausted, the last error is returned so the caller can log it.
func cleanupRetry(logf func(string, ...any), desc string, fn func() error) error {
	var lastErr error
	for attempt := range cleanupMaxAttempts {
		lastErr = fn()
		if lastErr == nil {
			return nil
		}
		if !forge.IsTransient(lastErr) {
			return lastErr
		}
		if attempt < cleanupMaxAttempts-1 {
			delay := cleanupBaseDelay * time.Duration(1<<uint(attempt))
			if logf != nil {
				logf("behaviour cleanup: %s: transient error (attempt %d/%d, retrying in %v): %v",
					desc, attempt+1, cleanupMaxAttempts, delay, lastErr)
			}
			time.Sleep(delay)
		}
	}
	return lastErr
}

// ValidateSlotClean reads the leased repo's config and fails if a previous
// scenario left mutable state behind (e.g. kill switch on, OWNERS auth
// enabled). Called when a scenario leases its repo, so stale state is
// caught before it causes a silent false positive.
func ValidateSlotClean(w *world.World) error {
	// Unit tests construct bare worlds with no SCM driver;
	// there is no remote repo to validate in that case.
	if w.SCM == nil || w.Org == "" || w.RepoName == "" {
		return nil
	}
	cfgPath := filepath.Join(".fullsend", "config.yaml")
	cfgData, err := w.SCM.GetFileContent(context.Background(),
		w.Org, w.RepoName, cfgPath)
	if err != nil {
		return nil
	}
	// config.base.yaml is not part of the standard scaffold and is
	// absent on most slots; a missing-file error just means there is
	// no base layer to check, not a validation failure.
	baseData, err := w.SCM.GetFileContent(context.Background(),
		w.Org, w.RepoName, filepath.Join(".fullsend", "config.base.yaml"))
	if err != nil {
		baseData = nil
	}
	cfg, err := config.ParsePerRepoConfigWriterLayered(cfgData, baseData)
	if err != nil {
		// Fall back to an overlay-only parse so the
		// overlay is still checked, and flag the malformed base
		// itself as stale state worth reporting.
		overlayCfg, overlayErr := config.ParsePerRepoConfigWriter(cfgData)
		if overlayErr != nil {
			return nil
		}
		stale := []string{fmt.Sprintf("config.base.yaml is malformed: %v", err)}
		if overlayCfg.IsKillSwitchActive() {
			stale = append(stale, "kill_switch is active")
		}
		if overlayCfg.IsOwnersFileAuthEnabled() {
			stale = append(stale, "owners_file authorization is enabled")
		}
		return fmt.Errorf("repo slot has stale state from a previous scenario (cleanup likely failed): %s", strings.Join(stale, ", "))
	}
	var stale []string
	if cfg.IsKillSwitchActive() {
		stale = append(stale, "kill_switch is active")
	}
	if cfg.IsOwnersFileAuthEnabled() {
		stale = append(stale, "owners_file authorization is enabled")
	}
	if len(stale) > 0 {
		return fmt.Errorf("repo slot has stale state from a previous scenario (cleanup likely failed): %s", strings.Join(stale, ", "))
	}
	return nil
}

// cleanupContextTimeout bounds the whole cleanup: the guarded cleanup
// mutations, each ownership check at entry (a check is refused before
// it starts once the cleanup context is done; a check already in
// flight is the one exception — once started it runs detached on
// leaseVerifyTimeout, which replaces the caller's deadline, so a
// check begun just under this ceiling can finish past it, see
// verifyLeaseCtx), and the cleanup-time
// preparatory forge reads the mutations prepare — the reaction
// notifications probe, the owners-auth, dispatch (kill-switch) and
// runtime / allowed-resources / agents config reads — which run on
// the cleanup context, so a hanging forge read is cut at the same
// ceiling instead of holding the After hook past its bound (a read
// cut there fails its guarded step, logged, fail-closed; the reaction
// probe, cut there, reads as no reactions and skips the disable with
// the cut logged).
// Cleanup detaches from the scenario's context (see CleanupScenario),
// so it needs its own ceiling: a normal scenario's cleanup finishes in
// seconds, and the bound — well under the behaviour suite's per-attempt
// go test timeout — is a hang ceiling that exists so detached cleanup
// cannot run forever when a forge hangs, not an above-worst-case
// budget: the forge client honours Retry-After waits across its own
// retries, so a pathologically rate-limited sweep can exceed this bound
// and is then truncated mid-mutation, fail-closed; what it leaves behind
// in the leased repo goes with that repo, which the next lease recreates
// (a sibling repo the sweep did not reach — the harness-hosting repo —
// stays; the next scenario adopts it as-is).
// A value, not a const, so the truncation test can shrink the bound and
// observe the cut (cleanup_truncation_test.go). Tests that shrink this
// value or cleanupBaseDelay mutate those globals without
// synchronization and restore them through t.Cleanup, so a test
// holding a shrunk value must not use t.Parallel: the shrinking tests
// stay sequential, and a parallel test in this package could read
// either global mid-shrink.
var cleanupContextTimeout = 10 * time.Minute

// CleanupScenario undoes the scenario's changes to the leased repository
// and the repositories named after it. It runs on ctx, the scenario's
// context, detached: the After hook still has to return the slot usable
// when the scenario itself was cancelled or timed out, so cleanup
// verifies and mutates under a context WithoutCancel(ctx) that carries
// its own timeout (cleanupContextTimeout) instead of inheriting the
// scenario's cancellation or deadline. Every mutation is made by name,
// and the slot may have been taken over by another holder since the
// scenario began (a lessee that outlives the pool's GC deadline, for
// example). When World.LeaseOwned is set, each mutation, each retry of
// one, and each request resend inside the forge client first verifies
// the scenario still owns its lease; a lost or unverifiable lease skips
// the mutation (logged) rather than touching the new holder's
// resources. Local cleanup (mock servers, artifact directories) is
// unaffected.
func CleanupScenario(ctx context.Context, w *world.World) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupContextTimeout)
	defer cancel()

	mctx := mutationCtx(ctx, w)

	// --- Inference gateway config cleanup ---
	// Restore the pre-scenario config.yaml first, while the leased repo
	// still exists (suite.afterScenario deallocates it after this returns).
	if err := guardedCleanupRetry(ctx, w, "restore config after inference gateway scenario", func() error {
		return restoreGatewayConfig(ctx, w)
	}); err != nil {
		worldLogf(w, "behaviour cleanup: restore config after inference gateway scenario: %v", err)
	}
	if err := guardedCleanupRetry(ctx, w, "delete inference gateway api-key secret", func() error {
		return deleteGatewayAPIKeySecret(ctx, w)
	}); err != nil {
		worldLogf(w, "behaviour cleanup: delete inference gateway api-key secret: %v", err)
	}
	// --- Runner secrets cleanup ---
	if err := guardedCleanupRetry(ctx, w, "delete runner secrets secret", func() error {
		return deleteRunnerSecretsSecret(ctx, w)
	}); err != nil {
		worldLogf(w, "behaviour cleanup: delete runner secrets secret: %v", err)
	}

	// --- Issue / PR cleanup ---
	if w.IssueNumber > 0 {
		desc := fmt.Sprintf("close issue #%d", w.IssueNumber)
		if err := guardedCleanupRetry(ctx, w, desc, func() error {
			return w.SCM.CloseIssue(mctx, w.RepoOwner, w.RepoName, w.IssueNumber)
		}); err != nil {
			worldLogf(w, "behaviour cleanup: %s: %v", desc, err)
		}
	}
	for _, number := range w.CreatedIssueNumbers {
		desc := fmt.Sprintf("close agent-filed issue #%d", number)
		if err := guardedCleanupRetry(ctx, w, desc, func() error {
			return w.SCM.CloseIssue(mctx, w.RepoOwner, w.RepoName, number)
		}); err != nil {
			worldLogf(w, "behaviour cleanup: %s: %v", desc, err)
		}
	}
	if w.ForkPRNumber > 0 {
		// Fork PRs are opened against the base repo, so close on base repo.
		desc := fmt.Sprintf("close fork PR #%d", w.ForkPRNumber)
		if err := guardedCleanupRetry(ctx, w, desc, func() error {
			return w.SCM.CloseIssue(mctx, w.RepoOwner, w.RepoName, w.ForkPRNumber)
		}); err != nil {
			worldLogf(w, "behaviour cleanup: %s: %v", desc, err)
		}
	}

	// --- Branch-scenario cleanup ---
	// Sweep applier-created PRs by namespace: a code run for this
	// scenario's issue pushes to agent/<issue>-*, but the PR is only
	// registered in CreatedPRNumbers when the head-match assertion ran
	// and succeeded. Issue numbers are unique, so anything left open in
	// the namespace would otherwise be permanent pool-repo debris. Gated
	// on IssueNumber alone (not on CreatedBranches) so it still runs for
	// a code-stage scenario that never seeded a decoy/seed branch.
	if w.IssueNumber > 0 {
		namespacePrefix := fmt.Sprintf("agent/%d-", w.IssueNumber)
		seenPR := make(map[int]bool, len(w.CreatedPRNumbers))
		for _, n := range w.CreatedPRNumbers {
			seenPR[n] = true
		}
		var prs []forge.ChangeProposal
		desc := "list open PRs for namespace sweep"
		if err := guardedCleanupRetry(ctx, w, desc, func() error {
			var listErr error
			prs, listErr = w.SCM.ListOpenChangeProposals(mctx, w.RepoOwner, w.RepoName)
			return listErr
		}); err != nil {
			worldLogf(w, "behaviour cleanup: %s: %v", desc, err)
		} else {
			for _, pr := range prs {
				if !strings.HasPrefix(pr.Head, namespacePrefix) || seenPR[pr.Number] {
					continue
				}
				seenPR[pr.Number] = true
				w.CreatedPRNumbers = append(w.CreatedPRNumbers, pr.Number)
				w.CreatedBranches = append(w.CreatedBranches, pr.Head)
			}
		}
	}

	// Close PRs before deleting their head branches so GitHub does not
	// auto-close them with a confusing "branch deleted" event first.
	closedPR := make(map[int]bool, len(w.CreatedPRNumbers))
	for _, number := range w.CreatedPRNumbers {
		if closedPR[number] {
			continue
		}
		closedPR[number] = true
		desc := fmt.Sprintf("close PR #%d", number)
		if err := guardedCleanupRetry(ctx, w, desc, func() error {
			return w.SCM.CloseIssue(mctx, w.RepoOwner, w.RepoName, number)
		}); err != nil {
			worldLogf(w, "behaviour cleanup: %s: %v", desc, err)
		}
	}
	deletedBranch := make(map[string]bool, len(w.CreatedBranches))
	for _, branch := range w.CreatedBranches {
		if deletedBranch[branch] {
			continue
		}
		deletedBranch[branch] = true
		desc := fmt.Sprintf("delete branch %s", branch)
		if err := guardedCleanupRetry(ctx, w, desc, func() error {
			return w.SCM.DeleteBranch(mctx, w.RepoOwner, w.RepoName, branch)
		}); err != nil {
			if !forge.IsNotFound(err) {
				worldLogf(w, "behaviour cleanup: %s: %v", desc, err)
			}
		}
	}

	// --- Fork repo cleanup ---
	// Fork repos are ephemeral: created per-scenario and deleted here.
	// Branch and PR cleanup above already ran against the base repo;
	// deleting the fork repo removes the branch implicitly, but we
	// still attempt branch deletion first so partial failures leave
	// less debris.
	//
	// DeleteRepo success (and a subsequent GetRepo 404) does not mean
	// GitHub has released the name. Uniqueness can lag; givenFork
	// retries CreateFork on 403 "Name already exists on this account"
	// rather than polling here, because 404 is not a sufficient signal.
	//
	// A fork owned by a test actor (givenActorFork) lives in that
	// actor's account, so fork-side deletes go through forkSCM, and it
	// usually shares the base repo's name — the guard compares owner
	// and name together so it still protects only the base repo.
	if w.ForkPRBranch != "" && w.ForkOwner != "" && w.ForkRepo != "" {
		desc := fmt.Sprintf("delete fork branch %s", w.ForkPRBranch)
		if err := guardedCleanupRetry(ctx, w, desc, func() error {
			return forkSCM(w).DeleteBranch(mctx, w.ForkOwner, w.ForkRepo, w.ForkPRBranch)
		}); err != nil {
			if !forge.IsNotFound(err) {
				worldLogf(w, "behaviour cleanup: %s: %v", desc, err)
			}
		}
	}
	if w.ForkOwner != "" && w.ForkRepo != "" && (w.ForkOwner != w.RepoOwner || w.ForkRepo != w.RepoName) {
		desc := fmt.Sprintf("delete fork repo %s/%s", w.ForkOwner, w.ForkRepo)
		if err := guardedCleanupRetry(ctx, w, desc, func() error {
			return forkSCM(w).DeleteRepo(mctx, w.ForkOwner, w.ForkRepo)
		}); err != nil {
			if !forge.IsNotFound(err) {
				worldLogf(w, "behaviour cleanup: %s: %v", desc, err)
			}
		}
	}

	// --- URL harness hosting repo cleanup ---
	// Hosting repos are ephemeral: created per-scenario and deleted here
	// (same lifecycle as fork repos). Guard against deleting the enrolled
	// test repo itself.
	if w.URLHarnessRepoOwner != "" && w.URLHarnessRepoName != "" && w.URLHarnessRepoName != w.RepoName {
		desc := fmt.Sprintf("delete harness-hosting repo %s/%s", w.URLHarnessRepoOwner, w.URLHarnessRepoName)
		if err := guardedCleanupRetry(ctx, w, desc, func() error {
			return w.SCM.DeleteRepo(mctx, w.URLHarnessRepoOwner, w.URLHarnessRepoName)
		}); err != nil {
			if !forge.IsNotFound(err) {
				worldLogf(w, "behaviour cleanup: %s: %v", desc, err)
			}
		}
	}

	// --- Mint probe host repo cleanup ---
	// Probe host repos are ephemeral, like the hosting repos above. The
	// probe's shim branch on the leased repo is in CreatedBranches and
	// was deleted with the other branches. The bot-role probe uses the
	// same host lifecycle.
	deleteProbeHosts := func(label string, repos []string) {
		for _, repo := range repos {
			if repo == "" || repo == w.RepoName {
				continue
			}
			desc := fmt.Sprintf("delete %s host repo %s/%s", label, w.Org, repo)
			if err := guardedCleanupRetry(ctx, w, desc, func() error {
				return w.SCM.DeleteRepo(mctx, w.Org, repo)
			}); err != nil {
				if !forge.IsNotFound(err) {
					worldLogf(w, "behaviour cleanup: %s: %v", desc, err)
				}
			}
		}
	}
	if w.MintProbe != nil {
		deleteProbeHosts("mint probe", w.MintProbe.CreatedRepos)
	}
	if w.BotRoleProbe != nil {
		deleteProbeHosts("bot-role probe", w.BotRoleProbe.CreatedRepos)
	}

	// --- Jira mock cleanup ---
	if w.JiraMockServer != nil {
		w.JiraMockServer.Close()
	}
	if w.JiraConfigDir != "" {
		if err := os.RemoveAll(w.JiraConfigDir); err != nil {
			worldLogf(w, "behaviour cleanup: remove jira config dir: %v", err)
		}
	}

	// --- Artifact cleanup ---
	if w.ArtifactDir != "" && shouldRemoveArtifactDir(w.ArtifactDir, os.Getenv("BEHAVIOUR_ARTIFACT_DIR")) {
		if err := os.RemoveAll(w.ArtifactDir); err != nil {
			worldLogf(w, "behaviour cleanup: remove artifact dir: %v", err)
		}
	}
	// A playback scenario's per-round artifact directories
	// (HarnessRunArtifactDirs, playback.go) are cached separately from
	// ArtifactDir above and include it, so clean up any not already
	// removed. os.RemoveAll is idempotent on an already-removed path.
	for _, dir := range w.HarnessRunArtifactDirs {
		if dir == "" || !shouldRemoveArtifactDir(dir, os.Getenv("BEHAVIOUR_ARTIFACT_DIR")) {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			worldLogf(w, "behaviour cleanup: remove round artifact dir: %v", err)
		}
	}

	// --- Kill switch cleanup ---
	// Deactivate the kill switch so the next scenario on this slot is
	// not blocked by sticky state. Runs before dummy-script cleanup
	// because the kill switch is a repo-level config that affects all
	// harnesses.
	if w.KillSwitchActivated {
		if err := guardedCleanupRetry(ctx, w, "deactivate kill switch", func() error {
			return DeactivateKillSwitch(ctx, w)
		}); err != nil {
			worldLogf(w, "behaviour cleanup: deactivate kill switch: %v", err)
		}
	}
	if w.KillSwitchBaseActivated {
		if err := guardedCleanupRetry(ctx, w, "deactivate kill switch in config.base.yaml", func() error {
			return DeactivateKillSwitchBase(ctx, w)
		}); err != nil {
			worldLogf(w, "behaviour cleanup: deactivate kill switch in config.base.yaml: %v", err)
		}
	}

	// --- Runtime override cleanup ---
	// Restore the install-time runtime so a later scenario on this slot
	// does not silently run under pi (or whatever this one selected).
	if w.RuntimeOverridden {
		if err := guardedCleanupRetry(ctx, w, "restore runtime", func() error {
			return RestoreRuntime(ctx, w)
		}); err != nil {
			worldLogf(w, "behaviour cleanup: restore runtime: %v", err)
		}
	}

	// --- Allowed remote resources cleanup ---
	// Restore the pre-scenario allowed_remote_resources so a later
	// scenario on this slot does not inherit a leftover URL prefix.
	// Without this, an allowlist-negative scenario that reuses a slot
	// after a positive URL scenario sees the stale prefix and the
	// config validates when it should fail.
	if w.AllowedResourcesOverridden {
		if err := guardedCleanupRetry(ctx, w, "restore allowed_remote_resources", func() error {
			return RestoreAllowedResources(ctx, w)
		}); err != nil {
			worldLogf(w, "behaviour cleanup: restore allowed_remote_resources: %v", err)
		}
	}

	// --- Agents cleanup ---
	// Restore the pre-scenario agents list so a later scenario on this
	// slot does not inherit custom agent entries (local or URL-sourced)
	// from the previous lessee. Without this, harness registrations
	// accumulate on the config overlay for the rest of the run.
	if w.AgentsOverridden {
		if err := guardedCleanupRetry(ctx, w, "restore agents", func() error {
			return RestoreAgents(ctx, w)
		}); err != nil {
			worldLogf(w, "behaviour cleanup: restore agents: %v", err)
		}
	}

	// --- OWNERS auth cleanup ---
	if w.OwnersAuthActivated {
		cleanupOwnersAuth(ctx, w)
	}

	// --- Reaction notification cleanup ---
	// Disable reaction notifications so the next scenario on this slot
	// is not affected by sticky config state. The probe is a read, so
	// it takes no lease check of its own and runs through cleanupRetry;
	// the disable runs through guardedCleanupRetry like the other
	// config restores, verifying the lease on every attempt. One
	// transient forge error on the probe's read or the disable's
	// read-modify-commit is retried instead of skipping the reset, and
	// the skip stays fail-closed and is logged once, after the retries
	// run out (a read cut at the cleanup ceiling is not transient, so
	// the bound still fails fast).
	var reactionsEnabled bool
	probeErr := cleanupRetry(w.Logf, "probe reaction notifications", func() error {
		var err error
		reactionsEnabled, err = reactionsEnabledInConfig(ctx, w)
		return err
	})
	if probeErr != nil {
		worldLogf(w, "behaviour cleanup: probe reaction notifications: %v", probeErr)
	}
	if reactionsEnabled {
		if err := guardedCleanupRetry(ctx, w, "disable reaction notifications", func() error {
			return DisableReactionNotifications(ctx, w)
		}); err != nil {
			worldLogf(w, "behaviour cleanup: disable reaction notifications: %v", err)
		}
	}

	// --- Dummy script cleanup ---
	if len(w.DummyOps) > 0 {
		if w.Org == "" || w.RepoName == "" {
			worldLogf(w, "behaviour cleanup: clear dummy script: no repo configured; call 'Given the enrolled test repository' first")
		} else {
			if err := guardedCleanupRetry(ctx, w, "clear dummy script", func() error {
				empty := []byte("ops: []\n")
				return w.SCM.CommitFile(mctx, w.Org, w.RepoName, w.BehaviourScriptPath(), "behaviour: clear dummy agent script", empty)
			}); err != nil {
				worldLogf(w, "behaviour cleanup: clear dummy script: %v", err)
			}
		}
	}
}

// shouldRemoveArtifactDir reports whether cleanup may delete artifactDir.
// Dirs under BEHAVIOUR_ARTIFACT_DIR are preserved for CI upload-artifact.
func shouldRemoveArtifactDir(artifactDir, ciArtifactDir string) bool {
	ciArtifactDir = strings.TrimSpace(ciArtifactDir)
	if ciArtifactDir == "" {
		return true
	}
	return !artifactDirUnderCIRoot(artifactDir, ciArtifactDir)
}

func artifactDirUnderCIRoot(dir, ciRoot string) bool {
	cleanDir := filepath.Clean(dir)
	cleanRoot := filepath.Clean(ciRoot)
	if cleanDir == cleanRoot {
		return true
	}
	return strings.HasPrefix(cleanDir, cleanRoot+string(os.PathSeparator))
}

func worldLogf(w *world.World, format string, args ...any) {
	if w.Logf != nil {
		w.Logf(format, args...)
	}
}
