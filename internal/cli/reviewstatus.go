package cli

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/mintcore"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

const (
	reviewStatusName = "fullsend/review"
	reviewReceiptEnv = "FULLSEND_REVIEW_RECEIPT"
)

// Only the trusted post-script gets the receipt path. Sandbox files are not
// evidence of a submitted review: the post-script can downgrade the verdict,
// discard a stale review, or post a failure notice and still exit zero.
type reviewReceipt struct {
	Repo   string
	PR     int
	SHA    string
	Action string
}

func recordReviewReceipt(path, repo string, pr int, raw string, result ReviewResult) error {
	if path == "" {
		return nil
	}
	// Plain text and missing actions fall back to comment for display only.
	var explicit ReviewResult
	if json.Unmarshal([]byte(raw), &explicit) != nil || explicit.Action == "" || !strings.EqualFold(explicit.Action, result.Action) {
		return fmt.Errorf("no explicit structured review verdict")
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(file).Encode(reviewReceipt{repo, pr, result.HeadSHA, strings.ToLower(result.Action)})
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return err
}

type reviewStatus struct {
	owner, repo, sha, target, mintURL string
	pr                                int
	mode                              harness.CommitStatusMode
	receipt                           string
	claim                             string
	printer                           *ui.Printer
	// Hand the immutable ID to cleanup before posting pending. Comparing
	// descriptions or URLs alone could erase a newer identical approval.
	priorSuccessID int64
	startFailed    bool
}

func reviewStatusTarget(runURL string) string {
	if attempt := os.Getenv("GITHUB_RUN_ATTEMPT"); attempt != "" && runURL != "" {
		return strings.TrimRight(runURL, "/") + "/attempts/" + attempt
	}
	return runURL
}

func (s *reviewStatus) status(state, description string) forge.CommitStatus {
	target := s.target
	// Multiple jobs can share a run URL, attempt and head. Give each pending
	// write its own fragment. Terminal results link to the plain attempt URL.
	if state == forge.StatusPending && s.claim != "" {
		base, _, _ := strings.Cut(target, "#")
		target = base + "#fullsend-review-" + s.claim
	}
	return forge.CommitStatus{Context: reviewStatusName, State: state, Description: description, TargetURL: target}
}

func (s *reviewStatus) result(cancelled, failed, skipped bool) forge.CommitStatus {
	switch {
	case cancelled:
		return s.status(forge.StatusError, "Review cancelled. Check the latest PR head before retrying.")
	case failed:
		return s.status(forge.StatusError, "Review failed. Check the run and retry with /fs-review.")
	case skipped:
		return s.status(forge.StatusError, "Review skipped without a verdict. Retry with /fs-review.")
	}
	data, err := os.ReadFile(s.receipt)
	var verdict reviewReceipt
	if err != nil || json.Unmarshal(data, &verdict) != nil || !strings.EqualFold(verdict.Repo, s.owner+"/"+s.repo) || verdict.PR != s.pr || !strings.EqualFold(verdict.SHA, s.sha) {
		return s.status(forge.StatusError, "No verified review for this commit. Retry with /fs-review.")
	}
	if _, ok := reviewActionToEvent(verdict.Action); !ok {
		return s.status(forge.StatusError, "Review did not produce a usable verdict. Retry with /fs-review.")
	}
	if s.mode == harness.CommitStatusProgress {
		return s.status(forge.StatusSuccess, "Review completed. See the review for the verdict.")
	}
	switch verdict.Action {
	case "approve":
		return s.status(forge.StatusSuccess, "Review approved.")
	case "comment":
		// A comment can mean a blocking verdict was downgraded to
		// requires-manual-review after filtering. It is not an approval.
		return s.status(forge.StatusFailure, "Human review required. Retry with /fs-review after resolving the findings.")
	case "reject":
		return s.status(forge.StatusFailure, "Review rejected this change.")
	default:
		return s.status(forge.StatusFailure, "Review requested changes.")
	}
}

var errApprovalUnconfirmed = errors.New("could not confirm review approval")

// Recheck ownership after any rate-limit or transport retry wait. Use the
// original context for the read to keep the guard from calling itself.
// GitHub does not support a conditional status POST.
func (s *reviewStatus) setGuarded(ctx context.Context, c forge.Client, expected *forge.CommitStatus, next forge.CommitStatus) error {
	guarded := forge.WithRetryGuard(ctx, func(context.Context) error {
		// A review can be dismissed during a retry delay. Verify before
		// each attempt, then check that we still own the pending status.
		if expected != nil && s.mode == harness.CommitStatusGate && next.State == forge.StatusSuccess {
			if err := s.verifyApproval(ctx, expected.CreatedAt); err != nil {
				return fmt.Errorf("%w: %w", errApprovalUnconfirmed, err)
			}
		}
		return s.checkUnchanged(ctx, c, s.sha, expected)
	})
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.SetCommitStatus(guarded, s.owner, s.repo, s.sha, next)
}

func (s *reviewStatus) checkUnchanged(ctx context.Context, c forge.Client, sha string, expected *forge.CommitStatus) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	now, err := c.GetCommitStatus(ctx, s.owner, s.repo, sha, reviewStatusName)
	if err != nil {
		return err
	}
	if (now == nil) != (expected == nil) || (now != nil && *now != *expected) {
		return fmt.Errorf("review status changed during publication")
	}
	return ctx.Err()
}

// The current App identity and review come from a different credential
// than the one used to publish statuses.
func (s *reviewStatus) latestReview(ctx context.Context) (*forge.PullRequestReview, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	reader, err := newGitHubRoleClient(ctx, s.mintURL, "review", s.repo, mintcore.LevelRead)
	if err != nil {
		return nil, err
	}
	login, err := reader.GetAuthenticatedUser(ctx)
	if err != nil {
		return nil, err
	}
	reviews, err := reader.ListPullRequestReviews(ctx, s.owner, s.repo, s.pr)
	if err != nil {
		return nil, err
	}
	latest := latestBotReview(reviews, map[string]bool{login: true})
	if login == "" || latest == nil || !strings.EqualFold(latest.CommitID, s.sha) {
		return nil, fmt.Errorf("no review App verdict for this head")
	}
	return latest, nil
}

// A receipt is necessary but is written by a configurable post-script.
// Confirm the same App actually approved this head during this attempt.
// Both timestamps come from GitHub, so runner clock skew cannot admit an old
// approval. The status credential itself cannot read reviews.
func (s *reviewStatus) verifyApproval(ctx context.Context, pendingAt string) error {
	start, err := time.Parse(time.RFC3339, pendingAt)
	if err != nil {
		return fmt.Errorf("missing pending timestamp: %w", err)
	}
	latest, err := s.latestReview(ctx)
	if err != nil {
		return err
	}
	if latest.State != "APPROVED" {
		return fmt.Errorf("no active review App approval for this head")
	}
	when, err := time.Parse(time.RFC3339, latest.SubmittedAt)
	if err != nil || !when.After(start) {
		return fmt.Errorf("approval not verifiably newer than the pending status")
	}
	return nil
}

// If even the initial read failed, the run URL can still prove that a
// success belongs to an earlier attempt of this same workflow run.
func (s *reviewStatus) previousSuccess(current *forge.CommitStatus) bool {
	if current.State != forge.StatusSuccess {
		return false
	}
	if s.priorSuccessID > 0 {
		return current.ID == s.priorSuccessID
	}
	run, attempt, ok := strings.Cut(s.target, "/attempts/")
	if !ok || run == "" {
		return false
	}
	old, ok := strings.CutPrefix(current.TargetURL, run+"/attempts/")
	n, err := strconv.Atoi(attempt)
	prev, oldErr := strconv.Atoi(old)
	return ok && err == nil && oldErr == nil && prev > 0 && prev < n
}

// A failed start has no reliable local timestamp. Compare GitHub's
// timestamps for the latest App review and the existing green result.
func (s *reviewStatus) newerChangeRequest(ctx context.Context, successAt string) bool {
	green, err := time.Parse(time.RFC3339, successAt)
	if err != nil {
		return false
	}
	latest, err := s.latestReview(ctx)
	if err != nil || latest.State != "CHANGES_REQUESTED" {
		return false
	}
	when, err := time.Parse(time.RFC3339, latest.SubmittedAt)
	return err == nil && when.After(green)
}

// A replacement run, including a rerun of the same workflow, owns its
// own pending state. Neither cleanup nor a late verdict may close that run.
func (s *reviewStatus) finish(ctx context.Context, c forge.Client, result forge.CommitStatus) error {
	current, err := c.GetCommitStatus(ctx, s.owner, s.repo, s.sha, reviewStatusName)
	if err != nil {
		return err
	}
	if s.startFailed && (current == nil || s.previousSuccess(current)) {
		// A lost pending write must not leave a previous success in place.
		// Force a retry even if this run otherwise produced an approval.
		return s.setGuarded(ctx, c, current, s.status(forge.StatusError, "Review status could not start. Retry with /fs-review."))
	}
	if current == nil {
		return fmt.Errorf("no pending fullsend/review was visible for this attempt")
	}
	// If the original lookup never succeeded, a different run's success
	// could be newer. Only invalidate it with independent evidence from
	// GitHub. Never report an ambiguous result as finalized.
	if s.startFailed && current.State == forge.StatusSuccess && s.priorSuccessID == 0 {
		if s.mode == harness.CommitStatusGate && s.newerChangeRequest(ctx, current.CreatedAt) {
			return s.setGuarded(ctx, c, current, s.status(forge.StatusFailure, "Review requested changes."))
		}
		return errors.New("could not establish which review owns the existing success")
	}
	if current.State != forge.StatusPending || current.TargetURL != s.status(forge.StatusPending, "").TargetURL {
		return nil
	}
	err = s.setGuarded(ctx, c, current, result)
	if !errors.Is(err, errApprovalUnconfirmed) {
		return err
	}
	if s.printer != nil {
		s.printer.StepWarn(err.Error())
	}
	return s.setGuarded(ctx, c, current, s.status(forge.StatusError, "No confirmed approval for this review attempt. Retry with /fs-review."))
}

func (s *reviewStatus) publish(ctx context.Context, result forge.CommitStatus) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c, err := newGitHubRoleClient(ctx, s.mintURL, "review", s.repo, mintcore.LevelStatus)
	if err != nil {
		return err
	}
	if result.State == forge.StatusPending {
		prior, err := c.GetCommitStatus(ctx, s.owner, s.repo, s.sha, reviewStatusName)
		// Retry only a failed initial read. After observing a value, never
		// rebase the write on another run's replacement.
		if err != nil && ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
			prior, err = c.GetCommitStatus(ctx, s.owner, s.repo, s.sha, reviewStatusName)
		}
		if err != nil {
			return err
		}
		if prior != nil && prior.State == forge.StatusSuccess && prior.ID > 0 {
			s.priorSuccessID = prior.ID
			reviewStatusOutput("review_status_prior_success", strconv.FormatInt(prior.ID, 10), s.printer)
		}
		return s.setGuarded(ctx, c, prior, result)
	}
	return s.finish(ctx, c, result)
}

func reviewStatusOutput(key, value string, printer *ui.Printer) {
	if path := os.Getenv("GITHUB_OUTPUT"); path != "" {
		if err := writeGitHubOutput(path, key, value); err != nil {
			printer.StepWarn("Could not record review status for reconciliation: " + err.Error())
		}
	}
}

func startReviewStatus(ctx context.Context, agent, platform, mintURL string, h *harness.Harness, opts statusOpts, printer *ui.Printer) *reviewStatus {
	if !h.CommitStatus.Enabled() || !builtInGitHubReview(agent, platform, opts.trackerSource) || h.Role != "review" || opts.statusNum <= 0 {
		return nil
	}
	owner, repo, err := splitReviewRepo(opts.statusRepo)
	sha := reviewedPRHeadSHA()
	if err != nil || !githubOwnerPattern.MatchString(owner) || !githubRepoPattern.MatchString(repo) || !hexSHARe.MatchString(sha) || opts.runURL == "" || mintURL == "" {
		printer.StepWarn("Skipping fullsend/review without a trusted PR head, repository, run URL and mint URL")
		return nil
	}
	s := &reviewStatus{
		owner: owner, repo: repo, pr: opts.statusNum, sha: sha,
		target: reviewStatusTarget(opts.runURL), mode: h.CommitStatus,
		mintURL: mintURL, printer: printer, claim: rand.Text(),
	}
	// Even a failed receipt setup must replace an earlier green status.
	// Without a receipt the final result can only be an error.
	if dir, err := os.MkdirTemp("", "fullsend-review-"); err != nil {
		printer.StepWarn("Cannot create review receipt directory: " + err.Error())
	} else {
		s.receipt = filepath.Join(dir, "verdict")
	}
	// Record the exact head before posting, even if the process dies during the POST.
	reviewStatusOutput("review_status_claim", s.claim, printer)
	reviewStatusOutput("review_status_sha", sha, printer)
	if err := s.publish(ctx, s.status(forge.StatusPending, "Review in progress.")); err != nil {
		s.startFailed = true
		printer.StepWarn("Could not start fullsend/review. Check the review App's commit status permission and mint version: " + err.Error())
	}
	return s
}

func (s *reviewStatus) complete(ctx context.Context, failed, skipped bool, printer *ui.Printer) error {
	if s.receipt != "" {
		defer os.RemoveAll(filepath.Dir(s.receipt))
	}
	// A cancellation during verification must stop the success write.
	// Only the cleanup write may outlive the run.
	var err error
	if ctx.Err() == nil {
		err = s.publish(ctx, s.result(false, failed, skipped))
	}
	if ctx.Err() != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
		defer cancel()
		err = s.publish(cleanup, s.result(true, failed, skipped))
	}
	if err != nil {
		printer.StepWarn("Could not finish fullsend/review: " + err.Error())
		return err
	}
	reviewStatusOutput("review_status_finalized", "true", printer)
	return nil
}
