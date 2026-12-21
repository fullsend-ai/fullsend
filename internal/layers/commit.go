package layers

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// CommitScaffoldFiles delivers scaffold files to a repository. When direct is
// false (the default), files are committed to a feature branch and delivered
// via PR. When direct is true, files are pushed directly to the default branch,
// falling back to a PR if branch protection blocks the push.
//
// The meta parameter supplies the commit message, PR title/body, and branch
// name. Pass an empty Branch to use the default ("fullsend/scaffold-install").
//
// The in parameter enables interactive prompts (e.g., fork-vs-upstream choice).
// Pass os.Stdin for interactive CLI callers; pass nil for non-interactive
// callers (sync-scaffold), which default to forking without prompting.
// GitHub App installation tokens never fork: they deliver the PR from a
// branch in the target repository.
//
// The returned bool is true when files were committed directly to the default
// branch (false for PR-based delivery, idempotent no-ops, or unchanged content).
func CommitScaffoldFiles(ctx context.Context, client forge.Client, printer *ui.Printer,
	owner, repo, defaultBranch string, meta repos.ScaffoldPRMetadata,
	files []forge.TreeFile, direct bool, in io.Reader) (bool, error) {

	return commitScaffoldFiles(ctx, client, printer, owner, repo, defaultBranch, meta, files, direct, in, nil)
}

// commitScaffoldFiles implements CommitScaffoldFiles. A non-nil report
// receives the proposal the delivery path created or found.
func commitScaffoldFiles(ctx context.Context, client forge.Client, printer *ui.Printer,
	owner, repo, defaultBranch string, meta repos.ScaffoldPRMetadata,
	files []forge.TreeFile, direct bool, in io.Reader, report func(proposalOutcome)) (bool, error) {

	commitMsg := adaptCommitMsg(ctx, client, printer, owner, repo, meta.CommitMsg)

	scaffoldBranch := meta.Branch
	if scaffoldBranch == "" {
		scaffoldBranch = repos.DefaultScaffoldBranch
	}

	if direct {
		return commitScaffoldDirect(ctx, client, printer,
			owner, repo, defaultBranch, scaffoldBranch, commitMsg, meta.PRTitle, meta.PRBody, files, in, report)
	}
	return commitScaffoldViaPR(ctx, client, printer,
		owner, repo, defaultBranch, scaffoldBranch, commitMsg, meta.PRTitle, meta.PRBody, files, in, report)
}

// CommitResult is the outcome of CommitScaffoldFilesResult.
type CommitResult struct {
	// Direct is true when the files were committed directly to the default
	// branch, as CommitScaffoldFiles reports.
	Direct bool
	// ProposalURL is the web URL of the pull or merge request that carries
	// the files: the one the call opened, or the open one it updated or
	// found up to date. It is empty for a direct commit, when the branch has
	// no changes to propose, and when the open proposal could not be
	// identified.
	ProposalURL string
}

// CommitScaffoldFilesResult is CommitScaffoldFiles that also returns the
// URL of the pull or merge request carrying the files. When a proposal
// already exists, it lists the open proposals of the repository to find
// it, a read CommitScaffoldFiles does not make.
func CommitScaffoldFilesResult(ctx context.Context, client forge.Client, printer *ui.Printer,
	owner, repo, defaultBranch string, meta repos.ScaffoldPRMetadata,
	files []forge.TreeFile, direct bool, in io.Reader) (CommitResult, error) {

	var outcome proposalOutcome
	committed, err := commitScaffoldFiles(ctx, client, printer, owner, repo, defaultBranch, meta, files, direct, in,
		func(o proposalOutcome) { outcome = o })
	res := CommitResult{Direct: committed}
	if err != nil {
		return res, err
	}
	if outcome.existing != nil {
		res.ProposalURL = findExistingProposalURL(ctx, client, printer, *outcome.existing)
	} else {
		res.ProposalURL = outcome.url
	}
	return res, nil
}

// proposalOutcome describes the proposal a delivery path produced. The
// delivery helpers hand it to an optional report callback, which is nil for
// CommitScaffoldFiles so that it makes no extra forge reads.
type proposalOutcome struct {
	// url is the URL of the proposal the call created.
	url string
	// existing identifies an already-open proposal that the call updated or
	// found up to date, whose URL the forge did not return.
	existing *existingProposal
}

// existingProposal identifies an open proposal from headOwner/headRepo's
// headBranch into baseBranch of baseOwner/baseRepo.
type existingProposal struct {
	baseOwner, baseRepo, headOwner, headRepo, headBranch, baseBranch string
}

// findExistingProposalURL looks up the URL of the open proposal that p
// identifies. It returns an empty string when no single proposal matches.
// A failed lookup is a warning: delivery succeeded.
func findExistingProposalURL(ctx context.Context, client forge.Client, printer *ui.Printer,
	p existingProposal) string {

	prs, err := client.ListRepoPullRequests(ctx, p.baseOwner, p.baseRepo)
	if err != nil {
		printer.StepWarn(fmt.Sprintf("Could not look up the existing scaffold PR: %v", err))
		return ""
	}
	headFullName := p.headOwner + "/" + p.headRepo
	found := ""
	for _, pr := range prs {
		// Head is a bare branch name, so the head repository must match
		// too: a same-named branch of an unrelated fork is another PR.
		if pr.Head != p.headBranch || !strings.EqualFold(pr.HeadRepo, headFullName) {
			continue
		}
		if pr.Base != "" && pr.Base != p.baseBranch {
			continue
		}
		if found != "" {
			return ""
		}
		found = pr.URL
	}
	return found
}

// CommitFilesViaPR delivers files via a pull request on the given branch.
// Uses a fixed branch name so re-runs update the same PR.
func CommitFilesViaPR(ctx context.Context, client forge.Client, printer *ui.Printer,
	owner, repo, defaultBranch, branch, commitMsg, prTitle, prBody string,
	files []forge.TreeFile) (bool, error) {

	return commitViaPR(ctx, client, printer,
		owner, repo, defaultBranch, branch, commitMsg, prTitle, prBody, files)
}

// signedCommitsRequiredHint explains a required_signatures rejection; only
// the unsigned Git Data path (vendored installs, non-regular modes) or a
// GHES without web commit signing reaches it.
const signedCommitsRequiredHint = "the repository requires signed commits and this commit is not signed " +
	"(vendored installs and files with non-regular modes use the unsigned Git Data API, so install without vendoring; " +
	"GitHub Enterprise Server must have web commit signing enabled)"

// knownScaffoldBranches lists all branch names that have been used to deliver
// scaffold files across different install modes. The removed per-org mode
// used "fullsend/onboard" (via reconcile-repos.sh), kept here so stale
// onboarding PRs are still cleaned up; per-repo mode uses
// "fullsend/scaffold-install" (via the Go CLI) for both install and uninstall
// delivery.
var knownScaffoldBranches = []string{
	repos.DefaultScaffoldBranch,
	"fullsend/onboard",
}

// commitScaffoldViaPR creates a feature branch, commits files, and opens a PR.
// For non-owner users, it defaults to creating a fork and opening a cross-fork
// PR rather than pushing directly to the upstream repository. GitHub App
// installation tokens always deliver from a branch in the upstream repository.
func commitScaffoldViaPR(ctx context.Context, client forge.Client, printer *ui.Printer,
	owner, repo, defaultBranch, scaffoldBranch, commitMsg, prTitle, prBody string,
	files []forge.TreeFile, in io.Reader, report func(proposalOutcome)) (bool, error) {

	user, err := client.GetAuthenticatedUser(ctx)
	if err != nil {
		return false, fmt.Errorf("getting authenticated user: %w", err)
	}

	// Owner pushes directly to the repo — no fork needed.
	if strings.EqualFold(user, owner) {
		return commitBranchAndPR(ctx, client, printer,
			owner, repo, owner, repo, scaffoldBranch, defaultBranch,
			commitMsg, prTitle, prBody, files, report)
	}

	// Non-owner with write access can push directly — avoids fork trust
	// gates (/ok-to-test) that block CI on cross-fork PRs.
	if hasWriteAccess(ctx, client, owner, repo, user) {
		printer.StepInfo(fmt.Sprintf("User %s has write access — pushing directly to %s/%s", user, owner, repo))
		return commitBranchAndPR(ctx, client, printer,
			owner, repo, owner, repo, scaffoldBranch, defaultBranch,
			commitMsg, prTitle, prBody, files, report)
	}

	// GitHub App installation tokens: the collaborator endpoint does not
	// report an installation's repository permissions, and GitHub only lets
	// installation tokens create forks with additional permissions and access
	// to the destination account. Deliver from a branch in the installed
	// repository instead, so the App needs only contents and pull requests
	// write access.
	isInstallation, instErr := client.IsInstallationToken(ctx)
	if instErr != nil {
		printer.StepWarn(fmt.Sprintf("Could not detect installation token: %v", instErr))
	} else if isInstallation {
		printer.StepInfo(fmt.Sprintf("GitHub App installation token detected — pushing to %s/%s", owner, repo))
		return commitInstallationUpstream(ctx, client, printer,
			owner, repo, scaffoldBranch, defaultBranch, commitMsg, prTitle, prBody, files, report)
	}

	// Non-owner: check for existing fork first.
	forkOwner, forkRepo, err := client.FindExistingFork(ctx, owner, repo)
	if err != nil {
		printer.StepWarn(fmt.Sprintf("Could not check for existing fork: %v", err))
	}

	if forkOwner != "" {
		printer.StepDone(fmt.Sprintf("Using existing fork %s/%s", forkOwner, forkRepo))
		return commitViaFork(ctx, client, printer,
			owner, repo, forkOwner, forkRepo, scaffoldBranch, defaultBranch,
			commitMsg, prTitle, prBody, files, report)
	}

	// No existing fork — decide whether to create one.
	// Fine-grained PATs are scoped to a single org and cannot create cross-org
	// forks, so the fork option is unavailable when one is detected.
	isFineGrained, fgErr := isFineGrainedToken(ctx, client)
	if fgErr != nil {
		printer.StepWarn(fmt.Sprintf("Could not detect token type: %v", fgErr))
	}

	useFork := true
	if isFineGrained {
		if in != nil {
			confirmed, promptErr := promptUpstreamOnly(printer, in, owner, repo)
			if promptErr != nil {
				return false, fmt.Errorf("reading delivery choice: %w", promptErr)
			}
			if !confirmed {
				return false, fmt.Errorf("upstream delivery declined by user")
			}
		} else {
			printer.StepInfo("Non-interactive mode: fine-grained token detected, pushing to upstream")
		}
		useFork = false
	} else if in != nil {
		choice, promptErr := promptForkChoice(printer, in)
		if promptErr != nil {
			return false, fmt.Errorf("reading fork choice: %w", promptErr)
		}
		useFork = choice
	} else {
		printer.StepInfo("Non-interactive mode: creating fork by default")
	}

	if useFork {
		return forkAndCommit(ctx, client, printer,
			owner, repo, scaffoldBranch, defaultBranch,
			commitMsg, prTitle, prBody, files, realClock{}, forkWaitTimeout, report)
	}

	// Upstream path: try to push directly, fail clearly on 403.
	return commitBranchAndPR(ctx, client, printer,
		owner, repo, owner, repo, scaffoldBranch, defaultBranch,
		commitMsg, prTitle, prBody, files, report)
}

// commitInstallationUpstream delivers scaffold files from a branch in the
// installed repository for a GitHub App installation token. A 403 most often
// means the installation lacks a required repository permission, but it can
// also be a policy denial, so the error names the permissions to grant as one
// possible cause, mentions policy restrictions, and does not suggest the fork
// option. Scaffold files under .github/workflows/ additionally require the
// Workflows permission.
func commitInstallationUpstream(ctx context.Context, client forge.Client, printer *ui.Printer,
	owner, repo, scaffoldBranch, defaultBranch, commitMsg, prTitle, prBody string,
	files []forge.TreeFile, report func(proposalOutcome)) (bool, error) {

	committed, err := deliverBranchAndPR(ctx, client, printer,
		owner, repo, owner, repo, scaffoldBranch, defaultBranch,
		commitMsg, prTitle, prBody, files, false, report)
	if err != nil && forge.IsForbidden(err) {
		perms := `"Contents: Read and write" and "Pull requests: Read and write"`
		for _, f := range files {
			if strings.HasPrefix(f.Path, ".github/workflows/") {
				perms = `"Contents: Read and write", "Pull requests: Read and write" and "Workflows: Read and write"`
				break
			}
		}
		return false, fmt.Errorf("GitHub App installation cannot deliver the scaffold PR to %s/%s (access denied). "+
			"A missing permission is one possible cause: grant the App %s repository permissions and install it on this repository. "+
			"A policy restriction, such as SAML enforcement or the repository setting that blocks Actions from creating pull requests, "+
			"can also deny access: %w",
			owner, repo, perms, err)
	}
	return committed, err
}

// forkAndCommit creates a fork, waits for it to be ready, then commits.
// The clk and timeout parameters are threaded through to waitForFork so
// callers (and tests) above this level can inject a fake clock and shorter
// deadline without wall-clock delays.
func forkAndCommit(ctx context.Context, client forge.Client, printer *ui.Printer,
	owner, repo, scaffoldBranch, defaultBranch, commitMsg, prTitle, prBody string,
	files []forge.TreeFile, clk clock, timeout time.Duration, report func(proposalOutcome)) (bool, error) {

	printer.StepStart("Creating fork")
	forkOwner, forkRepo, err := client.CreateFork(ctx, owner, repo)
	if err != nil {
		printer.StepFail("Failed to create fork")
		return false, fmt.Errorf("creating fork of %s/%s: %w", owner, repo, err)
	}
	printer.StepDone(fmt.Sprintf("Fork created: %s/%s", forkOwner, forkRepo))

	if err := waitForFork(ctx, client, printer, forkOwner, forkRepo, clk, timeout); err != nil {
		return false, err
	}

	return commitViaFork(ctx, client, printer,
		owner, repo, forkOwner, forkRepo, scaffoldBranch, defaultBranch,
		commitMsg, prTitle, prBody, files, report)
}

// commitViaFork pushes to a fork and opens a cross-fork PR.
func commitViaFork(ctx context.Context, client forge.Client, printer *ui.Printer,
	upstreamOwner, upstreamRepo, forkOwner, forkRepo, scaffoldBranch, defaultBranch,
	commitMsg, prTitle, prBody string, files []forge.TreeFile, report func(proposalOutcome)) (bool, error) {

	return commitBranchAndPR(ctx, client, printer,
		upstreamOwner, upstreamRepo, forkOwner, forkRepo,
		scaffoldBranch, defaultBranch, commitMsg, prTitle, prBody, files, report)
}

// closeStaleScaffoldPRs finds and closes open scaffold PRs delivered on a
// branch other than the current one. A repository previously onboarded by
// the removed per-org mode may still have that mode's scaffold PR open with
// stale content (e.g., referencing a deleted .fullsend repo). This function
// closes those PRs and deletes their head branches so they cannot be
// accidentally merged.
//
// Only PRs authored by authenticatedUser are closed (fail-closed: PRs with an
// empty author field are skipped), preventing accidental closure of PRs opened
// by external contributors on predictable branch names.
func closeStaleScaffoldPRs(ctx context.Context, client forge.Client, printer *ui.Printer,
	upstreamOwner, upstreamRepo, currentBranch, authenticatedUser string) {

	prs, err := client.ListRepoPullRequests(ctx, upstreamOwner, upstreamRepo)
	if err != nil {
		printer.StepWarn(fmt.Sprintf("Could not check for stale scaffold PRs: %v", err))
		return
	}

	for _, pr := range prs {
		if pr.Head == currentBranch || !isKnownScaffoldBranch(pr.Head) {
			continue
		}

		// Only close PRs authored by the authenticated user to avoid
		// silently closing PRs opened by external contributors on
		// predictable scaffold branch names. Fail-closed: if the author
		// field is empty (unexpected API response), skip rather than
		// risk closing someone else's PR.
		if pr.Author == "" || !strings.EqualFold(pr.Author, authenticatedUser) {
			continue
		}

		printer.StepStart(fmt.Sprintf("Closing stale scaffold PR #%d (%s)", pr.Number, pr.Head))
		if closeErr := client.CloseChangeProposal(ctx, upstreamOwner, upstreamRepo, pr.Number); closeErr != nil {
			printer.StepWarn(fmt.Sprintf("Could not close stale PR #%d: %v", pr.Number, closeErr))
			continue
		}

		// Best-effort branch cleanup — the PR is already closed, so a
		// failure here just leaves a dangling ref.
		refPath := "heads/" + pr.Head
		if delErr := client.DeleteRef(ctx, upstreamOwner, upstreamRepo, refPath); delErr != nil {
			printer.StepWarn(fmt.Sprintf("Could not delete stale branch %s: %v", pr.Head, delErr))
		}

		printer.StepDone(fmt.Sprintf("Closed stale scaffold PR #%d from previous install mode", pr.Number))
	}
}

// isKnownScaffoldBranch reports whether branch is one of the well-known branch
// names used by scaffold installs (including the removed per-org mode's
// onboarding branch), including
// version-specific upgrade branches like "fullsend/bump-v0.28.0".
func isKnownScaffoldBranch(branch string) bool {
	for _, b := range knownScaffoldBranches {
		if b == branch {
			return true
		}
	}
	// Match version-upgrade branches: fullsend/bump-v*
	if strings.HasPrefix(branch, repos.ScaffoldBumpBranchPrefix) {
		return true
	}
	return false
}

// commitBranchAndPR creates a branch on targetOwner/targetRepo, commits files,
// and opens a PR against upstreamOwner/upstreamRepo. When target == upstream
// (same-repo PR), it uses CreateChangeProposal. When target != upstream
// (cross-fork PR), it uses CreateCrossRepoChangeProposal with the fork's
// owner and repo name.
func commitBranchAndPR(ctx context.Context, client forge.Client, printer *ui.Printer,
	upstreamOwner, upstreamRepo, targetOwner, targetRepo,
	scaffoldBranch, defaultBranch, commitMsg, prTitle, prBody string,
	files []forge.TreeFile, report func(proposalOutcome)) (bool, error) {

	return deliverBranchAndPR(ctx, client, printer,
		upstreamOwner, upstreamRepo, targetOwner, targetRepo,
		scaffoldBranch, defaultBranch, commitMsg, prTitle, prBody, files, true, report)
}

// deliverBranchAndPR implements commitBranchAndPR. When forkHint is false, a
// 403 on branch creation is wrapped without suggesting the fork option, for
// callers (GitHub App installation tokens) that can never fork.
func deliverBranchAndPR(ctx context.Context, client forge.Client, printer *ui.Printer,
	upstreamOwner, upstreamRepo, targetOwner, targetRepo,
	scaffoldBranch, defaultBranch, commitMsg, prTitle, prBody string,
	files []forge.TreeFile, forkHint bool, report func(proposalOutcome)) (bool, error) {

	isCrossRepo := !strings.EqualFold(targetOwner, upstreamOwner) || !strings.EqualFold(targetRepo, upstreamRepo)

	// Identify the authenticated user once: used both for stale-PR
	// cleanup and for ownership checks before deleting a leftover
	// scaffold branch.
	authenticatedUser, userErr := client.GetAuthenticatedUser(ctx)
	if userErr != nil {
		printer.StepWarn(fmt.Sprintf("Could not identify authenticated user: %v", userErr))
	} else if !isCrossRepo {
		// Close stale scaffold PRs from a different install mode before
		// creating or updating our own. This prevents merging a PR that
		// references infrastructure from a mode that has been torn down.
		//
		// Only run in same-repo mode (target == upstream). In the fork path
		// the caller's token likely lacks permission to close upstream PRs,
		// which would produce unnecessary 403 warnings.
		closeStaleScaffoldPRs(ctx, client, printer, upstreamOwner, upstreamRepo, scaffoldBranch, authenticatedUser)
	}

	var createBranch func() error
	if isCrossRepo {
		// Cross-fork: create the scaffold branch from the upstream's HEAD so
		// the PR diff only contains scaffold changes, even if the fork's
		// default branch is behind upstream.
		upstreamSHA, shaErr := client.GetBranchRef(ctx, upstreamOwner, upstreamRepo, defaultBranch)
		if shaErr != nil {
			printer.StepFail("Failed to resolve upstream branch")
			return false, fmt.Errorf("getting upstream branch ref for %s/%s@%s: %w",
				upstreamOwner, upstreamRepo, defaultBranch, shaErr)
		}
		createBranch = func() error {
			err := client.CreateBranchFromSHA(ctx, targetOwner, targetRepo, scaffoldBranch, upstreamSHA)
			if !forge.IsNotFound(err) {
				return err
			}
			// The fork does not contain the upstream commit (a GitLab
			// fork that has not been synced does not share upstream's
			// later objects). Falling back to the fork's own default
			// branch is only safe when it is a plain, older ancestor of
			// upstream and the delivery has no deletions; otherwise
			// refuse and ask the user to sync the fork.
			forkSHA, execFiles, fbErr := checkUnsyncedForkFallback(ctx, client,
				upstreamOwner, upstreamRepo, targetOwner, targetRepo,
				upstreamSHA, files)
			if fbErr != nil {
				return fbErr
			}
			if len(execFiles) > 0 {
				printer.StepWarn(fmt.Sprintf(
					"File modes cannot be compared against the stale fork; if upstream changed only the executable bit of %s, that change will not be delivered",
					strings.Join(execFiles, ", ")))
			}
			printer.StepWarn(fmt.Sprintf(
				"Upstream commit %s is not in fork %s/%s; creating scaffold branch from the fork's default branch (sync the fork to avoid merge conflicts)",
				upstreamSHA, targetOwner, targetRepo))
			// Branch from the exact fork commit that was validated, not
			// from whatever the fork's default branch resolves to later.
			return client.CreateBranchFromSHA(ctx, targetOwner, targetRepo, scaffoldBranch, forkSHA)
		}
	} else {
		createBranch = func() error {
			return client.CreateBranch(ctx, targetOwner, targetRepo, scaffoldBranch)
		}
	}

	if branchErr := createBranch(); branchErr != nil {
		if forge.IsForbidden(branchErr) {
			printer.StepFail("Insufficient permissions to push to repository")
			if !forkHint {
				return false, fmt.Errorf("creating scaffold branch on %s/%s (403 forbidden): %w",
					targetOwner, targetRepo, branchErr)
			}
			return false, fmt.Errorf("cannot push to %s/%s (403 forbidden); re-run with the fork option or check your token scopes: %w",
				targetOwner, targetRepo, branchErr)
		}
		if !forge.IsAlreadyExists(branchErr) {
			printer.StepFail("Failed to create scaffold branch")
			return false, fmt.Errorf("creating scaffold branch: %w", branchErr)
		}
		proceed, recErr := recreateStaleScaffoldBranch(ctx, client, printer,
			upstreamOwner, upstreamRepo, targetOwner, targetRepo,
			scaffoldBranch, authenticatedUser, createBranch)
		if recErr != nil {
			return false, recErr
		}
		if !proceed {
			// Either a foreign/empty-author open PR already uses this
			// predictable branch, or ownership could not be verified at
			// all (no authenticated user, or listing PRs failed). Either
			// way the fail-closed ownership check left the branch in
			// place — do not commit onto infrastructure we don't own.
			//
			// Report this to the caller as a failure rather than a silent
			// no-op: every caller of the CommitScaffoldFiles chain treats a
			// nil error as successful delivery, so returning nil here would
			// let install/upgrade exit 0 while the scaffold files were
			// never actually delivered.
			printer.StepFail("Scaffold branch ownership could not be verified; scaffold delivery aborted")
			return false, fmt.Errorf("scaffold branch %q already exists and its ownership could not be verified; leaving it in place instead of committing", scaffoldBranch)
		}
	}

	branchCommitted, commitErr := client.CommitFilesToBranch(ctx, targetOwner, targetRepo, scaffoldBranch, commitMsg, files)
	if commitErr != nil {
		if forge.IsSignedCommitsRequired(commitErr) {
			printer.StepFail("Repository rules require signed commits — scaffold commit rejected")
			return false, fmt.Errorf("scaffold branch %q: %s: %w", scaffoldBranch, signedCommitsRequiredHint, commitErr)
		}
		if forge.IsBranchProtected(commitErr) {
			printer.StepFail("Scaffold branch is also protected — cannot commit")
			return false, fmt.Errorf("scaffold branch %q is protected; configure branch protection to allow pushes to scaffold branches: %w", scaffoldBranch, commitErr)
		}
		printer.StepFail("Failed to commit scaffold files to branch")
		return false, fmt.Errorf("committing scaffold files to branch: %w", commitErr)
	}

	// Cross-fork PRs identify the head repository explicitly instead of
	// relying on GitHub's "owner:branch" head syntax, which GitLab rejects
	// and which is ambiguous for same-owner forks.
	var proposal *forge.ChangeProposal
	var prErr error
	if isCrossRepo {
		proposal, prErr = client.CreateCrossRepoChangeProposal(ctx, upstreamOwner, upstreamRepo,
			targetOwner, targetRepo, prTitle, prBody, scaffoldBranch, defaultBranch)
	} else {
		proposal, prErr = client.CreateChangeProposal(ctx, upstreamOwner, upstreamRepo,
			prTitle, prBody, scaffoldBranch, defaultBranch)
	}
	if prErr != nil {
		if forge.IsNoChanges(prErr) {
			printer.StepDone("Scaffold branch and PR up to date")
			return false, nil
		}
		if !forge.IsAlreadyExists(prErr) {
			printer.StepFail("Failed to create scaffold PR")
			return false, fmt.Errorf("creating scaffold PR: %w", prErr)
		}
		if branchCommitted {
			printer.StepDone("Scaffold PR already exists — updated with new files")
			printer.StepInfo("Merge the PR to apply these changes")
		} else {
			printer.StepDone("Scaffold branch and PR up to date")
		}
		if report != nil {
			report(proposalOutcome{existing: &existingProposal{
				baseOwner: upstreamOwner, baseRepo: upstreamRepo,
				headOwner: targetOwner, headRepo: targetRepo,
				headBranch: scaffoldBranch, baseBranch: defaultBranch,
			}})
		}
	} else {
		printer.StepDone(fmt.Sprintf("Created PR #%d: %s", proposal.Number, proposal.URL))
		printer.StepInfo("Merge the PR to apply these changes")
		if report != nil {
			report(proposalOutcome{url: proposal.URL})
		}
	}
	return false, nil
}

// checkUnsyncedForkFallback decides whether a scaffold branch may be created
// from the fork's own default branch because the fork lacks upstreamSHA. On
// success it returns the fork's default-branch tip SHA, which the caller must
// create the scaffold branch from, so that the commit validated here is exactly
// the commit the scaffold is based on, plus the paths of existing requested
// files that are requested as executable (100755), for which the caller should
// warn because their modes are not verified. It returns an actionable error
// when the fallback is unsafe.
//
// The fallback is refused when:
//   - files contains a deletion: a file added upstream after the fork point
//     is absent from the fork's tree, so the deletion would be silently
//     dropped and the resulting change request would be incomplete.
//   - the fork's default branch (resolved from the fork itself, since it may
//     be named differently from upstream's) cannot be shown to be an ancestor
//     of the upstream commit: fork-only commits would otherwise become part of
//     the scaffold change request.
//   - a requested file that exists at the fork tip differs between the fork
//     and upstream: the merge-base diff cannot express the requested result
//     for the parts upstream changed (or for a file whose requested content
//     already matches the fork), so a clean merge would silently keep
//     upstream's version. File modes are not compared: the forge client
//     exposes content only, so an upstream change to only the executable bit
//     of an identical file would be silently lost. Existing requested files
//     with mode 100755 are returned so the caller can warn about this.
//
// When the fallback is allowed, the fork tip is an ancestor of upstream and
// every existing requested file is identical on both sides, so the change
// request diff (computed from the merge base) contains only the scaffold
// changes; the fork being behind can at worst cause merge conflicts.
func checkUnsyncedForkFallback(ctx context.Context, client forge.Client,
	upstreamOwner, upstreamRepo, targetOwner, targetRepo, upstreamSHA string,
	files []forge.TreeFile) (string, []string, error) {

	const syncHint = "sync the fork with upstream and re-run"

	for _, f := range files {
		if f.Delete {
			return "", nil, fmt.Errorf("fork %s/%s does not contain upstream commit %s and the change deletes files, which cannot be applied to a stale fork; %s",
				targetOwner, targetRepo, upstreamSHA, syncHint)
		}
	}

	forkRepo, err := client.GetRepo(ctx, targetOwner, targetRepo)
	if err != nil {
		return "", nil, fmt.Errorf("fork %s/%s does not contain upstream commit %s and its default branch could not be resolved (%w); %s",
			targetOwner, targetRepo, upstreamSHA, err, syncHint)
	}
	if forkRepo.DefaultBranch == "" {
		return "", nil, fmt.Errorf("fork %s/%s does not contain upstream commit %s and its default branch could not be resolved (empty default branch); %s",
			targetOwner, targetRepo, upstreamSHA, syncHint)
	}
	forkBranch := forkRepo.DefaultBranch
	forkSHA, err := client.GetBranchRef(ctx, targetOwner, targetRepo, forkBranch)
	if err != nil {
		return "", nil, fmt.Errorf("fork %s/%s does not contain upstream commit %s and its %q branch could not be resolved (%w); %s",
			targetOwner, targetRepo, upstreamSHA, forkBranch, err, syncHint)
	}
	// The fork tip must be an ancestor of (or identical to) the upstream
	// commit. A fork-only commit is unknown to upstream, so the comparison
	// fails or reports a non-linear history — both refuse the fallback.
	status, err := client.CompareCommits(ctx, upstreamOwner, upstreamRepo, forkSHA, upstreamSHA)
	if err != nil {
		return "", nil, fmt.Errorf("fork %s/%s does not contain upstream commit %s and its %q branch (%s) is not an ancestor of upstream: comparison failed (%w); %s",
			targetOwner, targetRepo, upstreamSHA, forkBranch, forkSHA, err, syncHint)
	}
	if status != "ahead" && status != "identical" {
		return "", nil, fmt.Errorf("fork %s/%s does not contain upstream commit %s and its %q branch (%s) is not an ancestor of upstream (comparison status %q); %s",
			targetOwner, targetRepo, upstreamSHA, forkBranch, forkSHA, status, syncHint)
	}

	// The change request diff is computed from the merge base (the fork
	// tip), so any part of an existing file that upstream changed after the
	// fork point is invisible to it: a clean merge keeps upstream's version of
	// that part even when the delivery meant to restore the fork's. Whole-file
	// no-ops are skipped by the commit for the same reason. Delivery cannot
	// guarantee the requested result unless every existing requested file is
	// identical in the fork and upstream, so refuse otherwise. Files absent at
	// the fork tip are added by the commit and surface as a merge conflict
	// rather than being silently dropped, so they are not checked.
	var execFiles []string
	for _, f := range files {
		forkContent, err := client.GetFileContentAtRef(ctx, targetOwner, targetRepo, f.Path, forkSHA)
		if forge.IsNotFound(err) {
			continue // absent at the fork tip: the commit will add it
		}
		if err != nil {
			return "", nil, fmt.Errorf("fork %s/%s does not contain upstream commit %s and %s could not be read at the fork tip (%w); %s",
				targetOwner, targetRepo, upstreamSHA, f.Path, err, syncHint)
		}
		upstreamContent, err := client.GetFileContentAtRef(ctx, upstreamOwner, upstreamRepo, f.Path, upstreamSHA)
		if err != nil && !forge.IsNotFound(err) {
			return "", nil, fmt.Errorf("fork %s/%s does not contain upstream commit %s and %s could not be read upstream (%w); %s",
				targetOwner, targetRepo, upstreamSHA, f.Path, err, syncHint)
		}
		if err == nil && bytes.Equal(upstreamContent, forkContent) {
			if f.Mode == "100755" {
				execFiles = append(execFiles, f.Path)
			}
			continue
		}
		return "", nil, fmt.Errorf("fork %s/%s does not contain upstream commit %s and %s differs between the fork and upstream, so the change could not be applied faithfully to the stale fork; %s",
			targetOwner, targetRepo, upstreamSHA, f.Path, syncHint)
	}
	return forkSHA, execFiles, nil
}

// recreateStaleScaffoldBranch deletes and recreates scaffoldBranch when
// CreateBranch reported that it already exists. A leftover branch from a
// previously merged scaffold PR would otherwise stay based on an old tip
// and produce a confusing PR diff.
//
// Fail-closed ownership check: if an open PR on this (predictable) branch
// has an empty author or an author other than authenticatedUser, the
// branch is left in place and proceedToCommit is false — the caller must
// not commit onto a branch it doesn't own. Our own open PR is also left
// in place (proceedToCommit true) so a re-run updates that PR instead of
// replacing it. The branch is only deleted when no open PR uses it.
//
// When ownership cannot be determined at all (authenticatedUser is empty,
// or listing PRs fails), this fails closed too: proceedToCommit is false
// and the branch is left in place, since there is no way to distinguish
// "no competing PR" from "a competing PR exists but we can't see it."
func recreateStaleScaffoldBranch(ctx context.Context, client forge.Client, printer *ui.Printer,
	upstreamOwner, upstreamRepo, targetOwner, targetRepo, scaffoldBranch, authenticatedUser string,
	createBranch func() error) (proceedToCommit bool, err error) {

	if authenticatedUser == "" {
		printer.StepWarn("Could not verify scaffold branch ownership; leaving existing branch in place")
		return false, nil
	}

	prs, err := client.ListRepoPullRequests(ctx, upstreamOwner, upstreamRepo)
	if err != nil {
		printer.StepWarn(fmt.Sprintf("Could not check open PRs before replacing scaffold branch: %v", err))
		return false, nil
	}

	targetRepoFullName := targetOwner + "/" + targetRepo
	for _, pr := range prs {
		if pr.Head != scaffoldBranch {
			continue
		}
		if !strings.EqualFold(pr.HeadRepo, targetRepoFullName) {
			// Same branch name, different (e.g. unrelated fork) repo — it
			// isn't occupying the branch we're about to delete/recreate.
			continue
		}
		if pr.Author == "" || !strings.EqualFold(pr.Author, authenticatedUser) {
			printer.StepWarn(fmt.Sprintf(
				"Scaffold branch %q already exists with open PR #%d not authored by %s; leaving it in place",
				scaffoldBranch, pr.Number, authenticatedUser))
			return false, nil
		}
		// Our own open PR: update in place rather than replacing the branch.
		return true, nil
	}

	printer.StepStart(fmt.Sprintf("Deleting stale scaffold branch %s", scaffoldBranch))
	if delErr := client.DeleteBranch(ctx, targetOwner, targetRepo, scaffoldBranch); delErr != nil && !forge.IsNotFound(delErr) {
		printer.StepWarn(fmt.Sprintf("Could not delete stale scaffold branch %s: %v", scaffoldBranch, delErr))
		return true, nil
	}

	if createErr := createBranch(); createErr != nil {
		printer.StepFail("Failed to recreate scaffold branch")
		return false, fmt.Errorf("recreating scaffold branch: %w", createErr)
	}
	printer.StepDone(fmt.Sprintf("Recreated scaffold branch %s from current default branch", scaffoldBranch))
	return true, nil
}

// commitViaPR creates a feature branch, commits files, and opens a PR.
// Unlike commitBranchAndPR, this is a simpler pathway for same-owner PRs
// (e.g., enrollment config updates) that don't need fork support.
func commitViaPR(ctx context.Context, client forge.Client, printer *ui.Printer,
	owner, repo, defaultBranch, branch, commitMsg, prTitle, prBody string,
	files []forge.TreeFile) (bool, error) {

	if branchErr := client.CreateBranch(ctx, owner, repo, branch); branchErr != nil {
		if forge.IsForbidden(branchErr) {
			printer.StepFail("Insufficient permissions to create branch")
			return false, fmt.Errorf("cannot push to %s/%s (403 forbidden); check your token scopes: %w",
				owner, repo, branchErr)
		}
		if !forge.IsAlreadyExists(branchErr) {
			printer.StepFail("Failed to create feature branch")
			return false, fmt.Errorf("creating feature branch: %w", branchErr)
		}
	}

	branchCommitted, commitErr := client.CommitFilesToBranch(ctx, owner, repo, branch, commitMsg, files)
	if commitErr != nil {
		if forge.IsSignedCommitsRequired(commitErr) {
			printer.StepFail("Repository rules require signed commits — commit rejected")
			return false, fmt.Errorf("branch %q: %s: %w", branch, signedCommitsRequiredHint, commitErr)
		}
		if forge.IsBranchProtected(commitErr) {
			printer.StepFail("Feature branch is protected — cannot commit")
			return false, fmt.Errorf("branch %q is protected; configure branch protection to allow pushes: %w", branch, commitErr)
		}
		printer.StepFail("Failed to commit files to branch")
		return false, fmt.Errorf("committing files to branch: %w", commitErr)
	}

	proposal, prErr := client.CreateChangeProposal(ctx, owner, repo,
		prTitle, prBody, branch, defaultBranch)
	if prErr != nil {
		if forge.IsNoChanges(prErr) {
			printer.StepDone("Branch and PR up to date")
			return false, nil
		}
		if !forge.IsAlreadyExists(prErr) {
			printer.StepFail("Failed to create PR")
			return false, fmt.Errorf("creating PR: %w", prErr)
		}
		if branchCommitted {
			printer.StepDone("PR already exists — updated with new files")
			printer.StepInfo("Merge the PR to apply changes")
		} else {
			printer.StepDone("Branch and PR up to date")
		}
	} else {
		printer.StepDone(fmt.Sprintf("Created PR #%d: %s", proposal.Number, proposal.URL))
		printer.StepInfo("Merge the PR to apply changes")
	}
	return false, nil
}

// Fork wait timing constants.
const (
	forkWaitInitialInterval = 3 * time.Second  // first poll delay
	forkWaitMaxInterval     = 30 * time.Second // backoff cap
	forkWaitTimeout         = 5 * time.Minute  // overall deadline
)

// waitForFork polls GetRepo until the fork is ready or the timeout expires.
// GitHub fork creation is async (202 Accepted) and can take up to several
// minutes for large repos. Polling uses exponential backoff starting at
// forkWaitInitialInterval and doubling up to forkWaitMaxInterval.
//
// The clk and timeout parameters allow tests to inject a fake clock and
// shorter deadline without wall-clock delays.
func waitForFork(ctx context.Context, client forge.Client, printer *ui.Printer,
	forkOwner, forkRepo string, clk clock, timeout time.Duration) error {

	deadline := time.Now().Add(timeout)
	interval := forkWaitInitialInterval
	printer.StepStart(fmt.Sprintf("Waiting for fork %s/%s to be ready", forkOwner, forkRepo))

	for {
		if _, err := client.GetRepo(ctx, forkOwner, forkRepo); err == nil {
			printer.StepDone("Fork is ready")
			return nil
		} else if !forge.IsNotFound(err) {
			printer.StepFail("Error checking fork status")
			return fmt.Errorf("checking fork %s/%s: %w", forkOwner, forkRepo, err)
		}
		if time.Now().After(deadline) {
			printer.StepFail("Timed out waiting for fork")
			return fmt.Errorf("fork %s/%s not ready after %s; try again in a few minutes", forkOwner, forkRepo, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-clk.After(interval):
		}
		// Exponential backoff: double the interval up to the cap.
		if interval < forkWaitMaxInterval {
			interval *= 2
			if interval > forkWaitMaxInterval {
				interval = forkWaitMaxInterval
			}
		}
	}
}

// promptForkChoice asks the user whether to create a fork or push upstream.
// Returns true for fork, false for upstream.
func promptForkChoice(printer *ui.Printer, in io.Reader) (bool, error) {
	printer.Blank()
	printer.StepInfo("You don't have a fork of this repository.")
	printer.StepInfo("Choose how to deliver scaffold files:")
	printer.StepInfo("  [f] Create a fork (recommended)")
	printer.StepInfo("  [u] Push directly to upstream repository")
	printer.Blank()

	const maxAttempts = 5
	reader := bufio.NewReader(in)
	for i := 0; i < maxAttempts; i++ {
		printer.StepInfo("Enter choice [f]: ")
		line, err := reader.ReadString('\n')
		if err != nil && line == "" {
			return true, err
		}
		choice := strings.TrimSpace(strings.ToLower(line))
		switch choice {
		case "", "f":
			return true, nil
		case "u":
			return false, nil
		default:
			printer.StepWarn("Invalid choice. Please enter 'f' or 'u'.")
		}
	}
	return true, fmt.Errorf("too many invalid attempts")
}

// isFineGrainedToken reports whether the current token is a fine-grained PAT.
// Fine-grained PATs return nil from GetTokenScopes because GitHub doesn't
// populate the X-OAuth-Scopes header for them.
func isFineGrainedToken(ctx context.Context, client forge.Client) (bool, error) {
	isInstall, err := client.IsInstallationToken(ctx)
	if err != nil {
		return false, err
	}
	if isInstall {
		return false, nil
	}

	scopes, err := client.GetTokenScopes(ctx)
	if err != nil {
		return false, err
	}
	return scopes == nil, nil
}

// promptUpstreamOnly explains that the fork option is unavailable with a
// fine-grained PAT and asks the user to confirm pushing to upstream. The
// upstream path creates a PR with the fullsend scaffolding files — it does
// not push directly to the default branch.
func promptUpstreamOnly(printer *ui.Printer, in io.Reader, owner, repo string) (bool, error) {
	printer.Blank()
	printer.StepWarn("Fine-grained token detected — fork option is not available.")
	printer.StepInfo("Fine-grained PATs are scoped to a single organization and cannot")
	printer.StepInfo("create forks in other accounts. This is a GitHub platform limitation.")
	printer.Blank()
	printer.StepInfo(fmt.Sprintf("Option [u] will push a branch to %s/%s and create a PR", owner, repo))
	printer.StepInfo("containing the fullsend scaffolding files (config, workflows, secrets).")
	printer.StepInfo("No changes are made to the default branch until the PR is merged.")
	printer.Blank()

	const maxAttempts = 5
	reader := bufio.NewReader(in)
	for i := 0; i < maxAttempts; i++ {
		printer.StepInfo("Proceed with upstream PR? [y/n]: ")
		line, err := reader.ReadString('\n')
		if err != nil && line == "" {
			return false, err
		}
		choice := strings.TrimSpace(strings.ToLower(line))
		switch choice {
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		default:
			printer.StepWarn("Invalid choice. Please enter 'y' or 'n'.")
		}
	}
	return false, fmt.Errorf("too many invalid attempts")
}

// commitScaffoldDirect pushes files directly to the default branch, falling
// back to a PR when branch protection blocks the push.
func commitScaffoldDirect(ctx context.Context, client forge.Client, printer *ui.Printer,
	owner, repo, defaultBranch, scaffoldBranch, commitMsg, prTitle, prBody string,
	files []forge.TreeFile, in io.Reader, report func(proposalOutcome)) (bool, error) {

	committed, err := client.CommitFiles(ctx, owner, repo, commitMsg, files)
	if err != nil && forge.IsNonFastForward(err) {
		printer.StepWarn("Concurrent modification race — retrying")
		committed, err = client.CommitFiles(ctx, owner, repo, commitMsg, files)
	}
	if err != nil && forge.IsSignedCommitsRequired(err) {
		// No PR fallback: its head would be unsigned too, which blocks the merge.
		printer.StepFail("Repository rules require signed commits — commit rejected")
		return false, fmt.Errorf("branch %q: %s: %w", defaultBranch, signedCommitsRequiredHint, err)
	}
	if err != nil && forge.IsBranchProtected(err) {
		printer.StepWarn("Default branch is protected — creating scaffold PR instead")
		fallbackBody := fmt.Sprintf("The default branch (%s) has branch protection rules that prevent direct pushes.\n\n%s",
			defaultBranch, prBody)
		return commitScaffoldViaPR(ctx, client, printer,
			owner, repo, defaultBranch, scaffoldBranch, commitMsg, prTitle, fallbackBody, files, in, report)
	} else if err != nil {
		printer.StepFail("Failed to commit scaffold files")
		return false, fmt.Errorf("committing scaffold files: %w", err)
	} else if committed {
		noun := "files"
		if len(files) == 1 {
			noun = "file"
		}
		printer.StepDone(fmt.Sprintf("Pushed %d %s to %s", len(files), noun, defaultBranch))
	} else {
		printer.StepDone("Scaffold up to date")
	}

	return committed, nil
}

// adaptCommitMsg checks the target repo for a .gitlint title-match-regex. If
// the current commit message doesn't match, it tries common conventional-commit
// alternatives (chore:, ci:, build:, bare description). Falls back to warning when no
// alternative matches — we can't fabricate a valid message for an arbitrary regex.
func adaptCommitMsg(ctx context.Context, client forge.Client, printer *ui.Printer, owner, repo, commitMsg string) string {
	re := gitlintTitleRegex(ctx, client, owner, repo)
	if re == nil {
		return commitMsg
	}
	title := strings.SplitN(commitMsg, "\n", 2)[0]
	if re.MatchString(title) {
		return commitMsg
	}

	desc := title
	if idx := strings.Index(title, ": "); idx >= 0 {
		desc = title[idx+2:]
	}
	alternatives := []string{
		"chore: " + desc,
		"ci: " + desc,
		"build: " + desc,
		desc,
	}
	var body string
	if parts := strings.SplitN(commitMsg, "\n", 2); len(parts) == 2 {
		body = parts[1]
	}
	for _, alt := range alternatives {
		if alt == title {
			continue
		}
		if re.MatchString(alt) {
			adapted := alt
			if body != "" {
				adapted += "\n" + body
			}
			printer.StepInfo(fmt.Sprintf("Adapted scaffold commit message to match .gitlint: %q", alt))
			return adapted
		}
	}

	printer.StepWarn(fmt.Sprintf("Scaffold commit message %q does not match this repo's .gitlint title-match-regex (%s) — commit-lint CI may fail",
		title, re.String()))
	return commitMsg
}

// gitlintTitleRegex reads .gitlint from the target repo and extracts the
// title-match-regex value. Returns nil if the file doesn't exist or has no
// title-match-regex rule.
func gitlintTitleRegex(ctx context.Context, client forge.Client, owner, repo string) *regexp.Regexp {
	content, err := client.GetFileContent(ctx, owner, repo, ".gitlint")
	if err != nil {
		return nil
	}
	inSection := false
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			inSection = strings.EqualFold(line, "[title-match-regex]")
			continue
		}
		if !inSection {
			continue
		}
		if parts := strings.SplitN(line, "=", 2); len(parts) == 2 && strings.TrimSpace(parts[0]) == "regex" {
			val := strings.TrimSpace(parts[1])
			re, err := regexp.Compile(val)
			if err != nil {
				return nil
			}
			return re
		}
	}
	return nil
}

// authenticatedUserIDer is implemented by forge clients that identify the
// authenticated user by a numeric ID (the GitLab client).
type authenticatedUserIDer interface {
	GetAuthenticatedUserID(ctx context.Context) (int, error)
}

// hasWriteAccess checks whether the user can push a branch to the repo and
// open a change proposal from it. On GitHub it requires the write, maintain or
// admin role. On GitLab it requires at least Developer access, including
// access inherited from group membership. Returns false on any error (or on
// forges with neither check) so the caller falls through to the fork path.
func hasWriteAccess(ctx context.Context, client forge.Client, owner, repo, user string) bool {
	if ghExt, ok := client.(forge.GitHubExtensions); ok {
		role, err := ghExt.GetCollaboratorPermission(ctx, owner, repo, user)
		if err != nil {
			return false
		}
		return role == "write" || role == "maintain" || role == "admin"
	}
	idClient, ok := client.(authenticatedUserIDer)
	if !ok {
		return false
	}
	userID, err := idClient.GetAuthenticatedUserID(ctx)
	if err != nil || userID <= 0 {
		return false
	}
	level, err := client.GetProjectMemberAccessLevel(ctx, owner, repo, int64(userID))
	if err != nil {
		return false
	}
	return level >= forge.GitLabAccessLevelDeveloper
}
