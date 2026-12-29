package steps

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/cucumber/godog"

	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/scm"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/world"
)

func registerForkSteps(sc *godog.ScenarioContext) {
	// The optional actor suffixes default to the e2e identity, so
	// existing fork scenarios keep their behaviour.
	sc.Step(`^a fork "([^"]+)" of the enrolled test repository(?: owned by the (`+actorAlternation+`))?$`, func(ctx context.Context, forkName, actor string) (context.Context, error) {
		w := world.FromContext(ctx)
		if actor == "" {
			return ctx, givenFork(w, forkName)
		}
		return ctx, givenActorFork(w, actor)
	})
	sc.Step(`^a fork pull request is opened(?: by the (`+actorAlternation+`))?$`, func(ctx context.Context, actor string) (context.Context, error) {
		w := world.FromContext(ctx)
		if actor == "" {
			return ctx, whenForkPullRequestOpened(w)
		}
		return ctx, whenForkPullRequestOpenedBy(w, actor)
	})
	sc.Step(`^a commit is pushed to the fork pull request$`, func(ctx context.Context) (context.Context, error) {
		return ctx, whenCommitPushedToForkPR(world.FromContext(ctx))
	})
	sc.Step(`^the fork pull request is labeled "([^"]+)"$`, func(ctx context.Context, label string) (context.Context, error) {
		return ctx, whenForkPullRequestLabeled(world.FromContext(ctx), label)
	})
}

// forkReadyMaxAttempts is how many times awaitForkReady polls
// GetBranchRef before giving up. GitHub's fork API returns
// before Git data is fully replicated; the default-branch git
// ref may not be readable immediately even though GetRepo
// already reports a default_branch name.
const forkReadyMaxAttempts = 30

// forkReadyPoll is the delay between GetBranchRef polls.
const forkReadyPoll = 2 * time.Second

// createBranchMaxAttempts is how many times createForkBranch
// retries CreateBranch when it fails with a replication error
// (409/422). Even after awaitForkReady passes, GitHub's
// eventually-consistent fork replication can cause transient
// failures when creating a branch.
const createBranchMaxAttempts = 5

// createBranchPoll is the delay between CreateBranch retries.
const createBranchPoll = 2 * time.Second

// createForkMaxAttempts is how many times createFork retries
// CreateFork when GitHub rejects the name as still taken after a
// recent delete. GitHub's uniqueness constraint can lag the
// DeleteRepo 404 by tens of seconds: GetRepo already reports the
// fork gone while POST /forks still returns 403 "Name already
// exists on this account".
const createForkMaxAttempts = 15

// createForkPoll is the delay between CreateFork retries on a
// stale name-collision error.
const createForkPoll = 2 * time.Second

// forkInProgressMaxAttempts is how many times awaitForkInProgress
// repeats the fork-creation request while GitHub answers 403
// "Repository is already being forked".
const forkInProgressMaxAttempts = 24

// forkInProgressPoll is the delay between fork-creation retries on
// GitHub's 403 "Repository is already being forked" response.
const forkInProgressPoll = 5 * time.Second

// forkInProgressMessage is the message substring GitHub returns with a
// 403 from POST /repos/{owner}/{repo}/forks when it reports a fork as
// already in progress.
const forkInProgressMessage = "Repository is already being forked"

// forkRateLimitWaits is the pause awaitForkRateLimit takes before each
// repeat of an actor's fork creation while it fails on a GitHub rate
// limit. It grows about exponentially, as GitHub's REST guidance asks of
// retries after a rate limit, and sums to forkRateLimitWaitsEndBy. The fork
// request itself does not wait (forge.WithoutRateLimitWait): the
// client's 5 retries about a minute apart did not outlast a secondary
// limit that was still there about 15 minutes later (#10370), and
// GitHub warns that requests sent while rate limited may get an
// integration banned.
var forkRateLimitWaits = []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 14 * time.Minute}

// forkRateLimitWaitsEndBy bounds those waits by the time since the test
// binary started: no wait may end later than this. CI refuses the
// infrastructure retry once attempt 1 has run 40 minutes
// (INFRA_RETRY_MAX_ATTEMPT1_SECONDS), counted from before the test
// binary is built, and go test stops the attempt at 45 minutes. After
// the last wait come building the binary (about 1-3 minutes, before
// processStart), up to 2 minutes of awaitForkInProgress, and about 5
// minutes for the rest of the scenario. Scenarios run concurrently, so
// every actor fork in the process shares this one deadline.
const forkRateLimitWaitsEndBy = 28 * time.Minute

// processStart is when the test process started, near enough: package
// variables are set before any test runs.
var processStart = time.Now()

// givenFork creates a fork of the enrolled test repository if absent, or
// reuses it if it already exists. The fork is created within the same
// organization as the source repository.
//
// CreateFork is retried on stale name-collision errors (GitHub 403/422
// "Name already exists on this account"). CleanupScenario deletes the
// previous scenario's fork, but GitHub's uniqueness constraint can lag
// the DeleteRepo 404, so a later scenario reusing the same target name
// would otherwise fail even though GetRepo reports the name free.
// A 403 "Repository is already being forked" is retried for a bounded
// time (see awaitForkInProgress).
//
// After creation, givenFork polls GetBranchRef until the fork's
// default-branch git ref is readable. GitHub's fork API returns before
// the fork's Git data is fully replicated; GetRepo may report a
// default_branch name while the underlying git ref does not yet exist.
// Without this ref-level poll, subsequent steps (e.g. CreateBranch)
// can fail with a 409 "Git Repository is empty" error under parallel
// godog concurrency.
//
// When the world uses a leased repo (w.LeasedRepoName is set), the
// logical fork name from the Gherkin feature file is mapped to
// {RepoName}-suffix so the fork targets the correct parent. For example,
// Gherkin "test-repo-fork" with leased "test-repo-07" resolves to
// "test-repo-07-fork". See resolveForkName.
func givenFork(w *world.World, forkName string) error {
	if w.RepoOwner == "" || w.RepoName == "" {
		return fmt.Errorf("no repo configured; call 'Given the enrolled test repository' before fork operations")
	}

	resolved := resolveForkName(w, forkName)

	ctx := context.Background()
	var forkRepo string
	err := awaitForkInProgress(ctx, func() error {
		var err error
		forkRepo, err = createFork(ctx, w, w.RepoOwner, w.RepoName, resolved, createForkMaxAttempts, createForkPoll)
		return err
	}, forkInProgressMaxAttempts, forkInProgressPoll)
	if err != nil {
		return fmt.Errorf("creating fork %q: %w", resolved, err)
	}
	w.ForkOwner = w.RepoOwner
	w.ForkRepo = forkRepo

	if err := awaitForkReady(ctx, w, w.RepoOwner, forkRepo, forkReadyMaxAttempts, forkReadyPoll); err != nil {
		return fmt.Errorf("waiting for fork %q readiness: %w", forkRepo, err)
	}

	return nil
}

// givenActorFork creates a fork of the enrolled test repository in the
// named test actor's own account, the way an outside contributor forks
// a repository they cannot write to. The forge names the fork (by
// default after the base repo), so the step's logical fork name is not
// used. The actor's driver is recorded in World.ForkSCM so branch,
// commit, and cleanup operations on the fork act as that actor: the e2e
// installation token has no access to a personal account's
// repositories. A 403 "Repository is already being forked" is retried
// for a bounded time (see awaitForkInProgress), and so is a rate limit
// that outlasts the client's own retries (see awaitForkRateLimit).
func givenActorFork(w *world.World, actor string) error {
	if w.RepoOwner == "" || w.RepoName == "" {
		return fmt.Errorf("no repo configured; call 'Given the enrolled test repository' before fork operations")
	}
	actorSCM, _, err := actorIdentity(w, actor)
	if err != nil {
		return err
	}

	ctx := context.Background()
	var forkOwner, forkRepo string
	// The fork request reports a rate limit at once instead of retrying
	// it; awaitForkRateLimit paces the repeats.
	forkCtx := forge.WithoutRateLimitWait(ctx)
	err = awaitForkRateLimit(ctx, func() error {
		err := awaitForkInProgress(ctx, func() error {
			var err error
			forkOwner, forkRepo, err = actorSCM.CreateUserFork(forkCtx, w.RepoOwner, w.RepoName)
			return err
		}, forkInProgressMaxAttempts, forkInProgressPoll)
		if gh.IsRateLimitError(err) {
			// A scenario that passes after waiting would otherwise hide this.
			worldLogf(w, "[fork] the %s's fork request was rate limited %s after the test binary started", actor, time.Since(processStart).Round(time.Second))
		}
		return err
	}, forkRateLimitWaits, processStart.Add(forkRateLimitWaitsEndBy))
	if err != nil {
		return fmt.Errorf("creating fork of %s/%s as the %s: %w", w.RepoOwner, w.RepoName, actor, err)
	}
	w.ForkOwner = forkOwner
	w.ForkRepo = forkRepo
	w.ForkSCM = actorSCM

	if err := awaitForkReady(ctx, w, forkOwner, forkRepo, forkReadyMaxAttempts, forkReadyPoll); err != nil {
		return fmt.Errorf("waiting for fork %s/%s readiness: %w", forkOwner, forkRepo, err)
	}
	return nil
}

// forkSCM returns the driver that owns the scenario's fork: the test
// actor's driver for a fork created by givenActorFork, otherwise the
// e2e identity's World.SCM.
func forkSCM(w *world.World) scm.Driver {
	if w.ForkSCM != nil {
		return w.ForkSCM
	}
	return w.SCM
}

// awaitForkReady waits until the fork's default-branch git ref is
// readable — the same signal CreateBranch needs to resolve the
// default-branch SHA. Polling GetDefaultBranch (repo metadata) is
// insufficient because GetRepo can report a default_branch name before
// the underlying git ref has been replicated.
//
// The function first resolves the default branch name, then polls
// GetBranchRef until it returns a SHA. 409 / "empty" errors and any
// other GetBranchRef failures are treated as retryable.
//
// maxAttempts and poll are explicit parameters so that unit tests can
// pass small values to avoid real sleeps.
func awaitForkReady(ctx context.Context, w *world.World, owner, repo string, maxAttempts int, poll time.Duration) error {
	// Resolve the default branch name first. This may itself require
	// retries immediately after fork creation.
	var defaultBranch string
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		branch, err := forkSCM(w).GetDefaultBranch(ctx, owner, repo)
		if err == nil {
			defaultBranch = branch
			break
		}
		if attempt == maxAttempts {
			return fmt.Errorf(
				"fork %s/%s default branch name not available after %d attempts",
				owner, repo, maxAttempts,
			)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf(
				"context cancelled waiting for default branch name on %s/%s: %w",
				owner, repo, ctx.Err(),
			)
		case <-time.After(poll):
		}
	}

	// Poll the git ref until it is readable. This is the actual
	// readiness signal — CreateBranch needs the ref to exist.
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		_, err := forkSCM(w).GetBranchRef(ctx, owner, repo, defaultBranch)
		if err == nil {
			return nil
		}

		if attempt < maxAttempts {
			select {
			case <-ctx.Done():
				return fmt.Errorf(
					"context cancelled waiting for branch ref %s on %s/%s: %w",
					defaultBranch, owner, repo, ctx.Err(),
				)
			case <-time.After(poll):
			}
		}
	}

	return fmt.Errorf(
		"fork %s/%s default branch ref %q not readable after %d attempts",
		owner, repo, defaultBranch, maxAttempts,
	)
}

// resolveForkName maps a logical fork name from a Gherkin feature file to
// the actual GitHub repository name. When a leased repo is in use
// (w.LeasedRepoName is set), the logical name's suffix (relative to the
// default "test-repo" base) is appended to the leased repo name.
//
// Examples:
//
//	"test-repo-fork" + leased "test-repo-07" → "test-repo-07-fork"
//	"test-repo-fork" + no lease             → "test-repo-fork" (unchanged)
//	"custom-fork"    + leased "test-repo-07" → "custom-fork"   (no match)
func resolveForkName(w *world.World, logicalName string) string {
	if w.LeasedRepoName == "" {
		return logicalName
	}
	const defaultTestRepo = "test-repo"
	suffix := strings.TrimPrefix(logicalName, defaultTestRepo)
	if suffix == logicalName {
		// Logical name doesn't start with the default base — use as-is.
		return logicalName
	}
	return w.RepoName + suffix
}

// isNameCollisionError reports whether err looks like GitHub still
// holding a recently deleted repository name. The observed live
// failure is 403 "Name already exists on this account"; the Contents
// / repos API also emits 422 Validation Failed with the same detail.
// GetRepo 404 is not a sufficient uniqueness signal, so CreateFork
// itself must retry this class of error.
//
// ErrNotFork ("already exists and is not a fork") is a real collision
// with a different repo and is not retried, even if forkName itself
// ends in "name" (e.g. "foo-name"), which would otherwise make the
// wrapped ErrNotFork message ("repo org/foo-name already exists and
// is not a fork") match the substring check below. forge.IsNotFork is
// checked first, before the substring heuristic, to avoid that false
// positive.
func isNameCollisionError(err error) bool {
	if err == nil {
		return false
	}
	if forge.IsNotFork(err) {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "name already exists")
}

// createFork wraps CreateFork with retry logic for stale name-collision
// errors. After CleanupScenario deletes a per-scenario fork, GitHub can
// still reject a recreate of the same name even though GetRepo 404s.
// Retrying CreateFork is the only reliable probe: uniqueness lag is not
// observable via GetRepo.
//
// Non-collision errors (permissions, ErrNotFork, network) fail
// immediately. maxAttempts and poll are explicit parameters so that
// unit tests can pass small values to avoid real sleeps.
func createFork(ctx context.Context, w *world.World, owner, repo, forkName string, maxAttempts int, poll time.Duration) (string, error) {
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		forkRepo, err := w.SCM.CreateFork(ctx, owner, repo, forkName)
		if err == nil {
			return forkRepo, nil
		}
		lastErr = err
		if !isNameCollisionError(lastErr) {
			return "", lastErr
		}
		if attempt < maxAttempts {
			select {
			case <-ctx.Done():
				return "", fmt.Errorf(
					"context cancelled retrying CreateFork %q: %w",
					forkName, ctx.Err(),
				)
			case <-time.After(poll):
			}
		}
	}
	return "", fmt.Errorf(
		"fork %q creation failed after %d attempts: %w",
		forkName, maxAttempts, lastErr,
	)
}

// isForkInProgressError reports whether err is GitHub's 403
// "Repository is already being forked" from the forks endpoint. Only
// that message matches; a 403 with any other message (permissions, or
// the rate limits failclass already recognises) does not.
func isForkInProgressError(err error) bool {
	var apiErr *gh.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.StatusCode == http.StatusForbidden &&
		strings.Contains(apiErr.Message, forkInProgressMessage)
}

// awaitForkInProgress calls create, the fork-creation request, and
// while it fails with isForkInProgressError waits poll and calls it
// again, up to maxAttempts calls. It also starts no new call once
// another wait would end past maxAttempts*poll from the start, since
// one call can itself spend time in the client's rate-limit backoff; a
// call already in flight may still finish later. Any other error, or
// success, returns at once.
//
// Exhaustion returns an unmarked error, so it stays classified
// scenario rather than infrastructure: the cause of this 403 is not
// established, and a persistent account-level fork problem must stay
// visible instead of being masked behind the suite's retry (#10346).
// maxAttempts and poll are explicit parameters so that unit tests can
// pass small values to avoid real sleeps.
func awaitForkInProgress(ctx context.Context, create func() error, maxAttempts int, poll time.Duration) error {
	var lastErr error
	deadline := time.Now().Add(time.Duration(maxAttempts) * poll)
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		lastErr = create()
		if !isForkInProgressError(lastErr) {
			return lastErr
		}
		if poll > 0 && !time.Now().Add(poll).Before(deadline) {
			return fmt.Errorf("fork still reported in progress after %s: %w", time.Duration(maxAttempts)*poll, lastErr)
		}
		if attempt < maxAttempts {
			select {
			case <-ctx.Done():
				return fmt.Errorf("context cancelled waiting for in-progress fork: %w", ctx.Err())
			case <-time.After(poll):
			}
		}
	}
	return fmt.Errorf("fork still reported in progress after %d attempts: %w", maxAttempts, lastErr)
}

// awaitForkRateLimit calls create, the fork-creation request, and
// while it fails with a GitHub rate limit (gh.IsRateLimitError) waits
// and calls it again. Before repeat i it waits waits[i], or the error's
// Retry-After when that is longer. Every outsider fork scenario forks
// as the same personal account, and the fullsend-ai/agents behaviour
// suite acts as that account too (#10370). Few, widely spaced requests
// give a limit on that account time to clear instead of adding to it.
//
// No wait starts that would end after deadline. When the schedule is
// used up, or the next wait would end after deadline, the error
// returned wraps the last rate-limit error unchanged, so failclass
// still classifies it infrastructure. Any other error, or success,
// returns at once. waits and deadline are explicit parameters so that
// unit tests can pass small values to avoid real sleeps.
func awaitForkRateLimit(ctx context.Context, create func() error, waits []time.Duration, deadline time.Time) error {
	start := time.Now()
	for attempt := 0; ; attempt++ {
		err := create()
		if !gh.IsRateLimitError(err) || ctx.Err() != nil {
			return err
		}
		if attempt == len(waits) {
			return fmt.Errorf("fork creation still rate limited after %s over %s: %w", attemptCount(attempt+1), time.Since(start).Round(time.Second), err)
		}
		wait := waits[attempt]
		if retryAfter, ok := gh.RetryAfterFromError(err); ok && retryAfter > wait {
			wait = retryAfter
		}
		if time.Now().Add(wait).After(deadline) {
			return fmt.Errorf("fork creation still rate limited after %s over %s; another %s wait would end after the rate-limit deadline: %w", attemptCount(attempt+1), time.Since(start).Round(time.Second), wait, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("context cancelled waiting out a rate limit on fork creation (%v): %w", ctx.Err(), err)
		case <-time.After(wait):
		}
	}
}

// isReplicationError reports whether err looks like a GitHub fork
// replication race — a 409 "Git Repository is empty" or a 422
// "Object does not exist" / "Tree SHA does not exist". These are
// transient: the underlying Git objects have not been replicated
// to the fork yet, but they will be shortly.
func isReplicationError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "409") ||
		(strings.Contains(msg, "422") &&
			(strings.Contains(msg, "does not exist") ||
				strings.Contains(msg, "empty")))
}

// createForkBranch wraps CreateBranch with retry logic for transient
// replication errors (409/422). Even after awaitForkReady confirms the
// default-branch ref is readable, GitHub's eventually-consistent fork
// replication can cause the ref to become temporarily unavailable again
// when CreateBranch re-fetches it. This retry closes that gap.
//
// maxAttempts and poll are explicit parameters so that unit tests can
// pass small values to avoid real sleeps.
func createForkBranch(ctx context.Context, w *world.World, owner, repo, branch string, maxAttempts int, poll time.Duration) error {
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		lastErr = forkSCM(w).CreateBranch(ctx, owner, repo, branch)
		if lastErr == nil {
			return nil
		}
		if !isReplicationError(lastErr) {
			return lastErr
		}
		if attempt < maxAttempts {
			select {
			case <-ctx.Done():
				return fmt.Errorf(
					"context cancelled retrying CreateBranch on %s/%s: %w",
					owner, repo, ctx.Err(),
				)
			case <-time.After(poll):
			}
		}
	}
	return fmt.Errorf(
		"fork %s/%s branch creation failed after %d attempts: %w",
		owner, repo, maxAttempts, lastErr,
	)
}

// whenForkPullRequestOpened commits a file to a new branch on the fork
// and opens a cross-fork pull request against the base repository as
// the e2e identity.
func whenForkPullRequestOpened(w *world.World) error {
	return openForkPullRequest(w, w.SCM)
}

// whenForkPullRequestOpenedBy is whenForkPullRequestOpened with the
// pull request opened by the named test actor, so the actor is both
// the pull request's author and the sender of its opened event.
func whenForkPullRequestOpenedBy(w *world.World, actor string) error {
	actorSCM, _, err := actorIdentity(w, actor)
	if err != nil {
		return err
	}
	return openForkPullRequest(w, actorSCM)
}

// openForkPullRequest prepares the head branch on the fork through the
// fork owner's driver (forkSCM) and opens the pull request through
// opener.
func openForkPullRequest(w *world.World, opener scm.Driver) error {
	if w.ForkOwner == "" || w.ForkRepo == "" {
		return fmt.Errorf("no fork created: use 'Given a fork' first")
	}

	// Run created_at has second precision (#7957).
	w.ScenarioStart = time.Now().Truncate(time.Second)
	branch := fmt.Sprintf("behaviour-fork-pr-%d", time.Now().UnixNano())

	ctx := context.Background()

	// Create the branch on the fork with retry for replication
	// errors. awaitForkReady confirmed the default-branch ref was
	// readable, but GitHub's eventually-consistent replication can
	// cause transient 409/422 failures when CreateBranch re-fetches
	// the ref moments later.
	if err := createForkBranch(ctx, w, w.ForkOwner, w.ForkRepo, branch, createBranchMaxAttempts, createBranchPoll); err != nil {
		return fmt.Errorf("creating fork branch: %w", err)
	}
	// Record the branch immediately so CleanupScenario can delete it
	// even if CommitFileToFork or CreateForkChangeProposal fails below.
	w.ForkPRBranch = branch

	msg := fmt.Sprintf("behaviour fork pr %s", branch)
	if err := forkSCM(w).CommitFileToFork(ctx, w.ForkOwner, w.ForkRepo, branch, "behaviour/fork-pr.txt", msg, []byte("behaviour fork test\n")); err != nil {
		return fmt.Errorf("committing to fork branch: %w", err)
	}

	pr, err := opener.CreateForkChangeProposal(ctx, w.RepoOwner, w.RepoName, "Behaviour fork test PR", "behaviour fork", w.ForkOwner, w.ForkRepo, branch, "main")
	if err != nil {
		return fmt.Errorf("creating fork pull request: %w", err)
	}
	w.ForkPRNumber = pr.Number
	return nil
}

// whenForkPullRequestLabeled adds a label to a fork pull request. Fork PRs
// are opened against the base repo, so the label is applied there.
func whenForkPullRequestLabeled(w *world.World, label string) error {
	if w.ForkPRNumber == 0 {
		return fmt.Errorf("no fork pull request opened")
	}
	// Run created_at has second precision (#7957).
	w.ScenarioStart = time.Now().Truncate(time.Second)
	// Fork PRs are opened against the base repo, so label on the base repo.
	return w.SCM.AddIssueLabels(context.Background(), w.RepoOwner, w.RepoName, w.ForkPRNumber, label)
}

// whenCommitPushedToForkPR pushes an additional commit to the head branch
// of an existing fork pull request.
func whenCommitPushedToForkPR(w *world.World) error {
	if w.ForkPRNumber == 0 {
		return fmt.Errorf("no fork pull request opened")
	}

	// Run created_at has second precision (#7957).
	w.ScenarioStart = time.Now().Truncate(time.Second)
	ctx := context.Background()

	msg := fmt.Sprintf("behaviour: push to fork PR #%d", w.ForkPRNumber)
	content := []byte(fmt.Sprintf("pushed at %d\n", time.Now().UnixNano()))
	if err := forkSCM(w).CommitFileToFork(ctx, w.ForkOwner, w.ForkRepo, w.ForkPRBranch, "behaviour/fork-push.txt", msg, content); err != nil {
		return fmt.Errorf("pushing commit to fork PR: %w", err)
	}
	return nil
}

// attemptCount renders n as "1 attempt" or "n attempts".
func attemptCount(n int) string {
	if n == 1 {
		return "1 attempt"
	}
	return fmt.Sprintf("%d attempts", n)
}
