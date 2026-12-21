package cli

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/appsetup"
	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/mintcore"
	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/fullsend-ai/fullsend/internal/sticky"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

const reviewSkipMarker = "<!-- fullsend:review-skip -->"

// supersededSkipPhrase appears in a skip note a full review already rewrote; a
// later full review leaves such a note alone so it keeps the commit that
// superseded it.
const supersededSkipPhrase = "was superseded by"

// newReviewDedupCmd owns the unchanged-synchronize review decision. It is
// deliberately fail-open: a missing or unverifiable input prints skip=false
// and exits successfully so routing can continue with a full review.
func newReviewDedupCmd() *cobra.Command {
	var (
		repo        string
		pr          int
		token       string
		forgeName   string
		baseURL     string
		appSet      string
		appClientID string
		publish     bool
		supersede   bool
		headSHA     string
	)

	cmd := &cobra.Command{
		Use:   "review-dedup",
		Short: "Skip a review when the effective synchronize diff is unchanged",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			owner, repoName, err := splitReviewRepo(repo)
			if err != nil {
				return err
			}
			if pr <= 0 {
				return fmt.Errorf("--pr must be a positive integer, got %d", pr)
			}
			client, err := resolvePostReviewClient(forgeName, token, baseURL)
			if err != nil {
				return err
			}

			if supersede {
				if err := supersedeReviewSkip(cmd.Context(), client, owner, repoName, pr, headSHA, appSet, appClientID); err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), "superseded=true")
				return nil
			}

			result := decideReviewDedup(cmd.Context(), client, owner, repoName, pr, appSet, appClientID)
			var check *reviewStatus
			if publish && result.Skip && forgeName == repos.ForgeGitHub {
				check, err = dedupReviewStatus(owner, repoName, result)
				if err != nil {
					result = reviewDedupResult{Reason: err.Error(), Warning: true}
				}
			}
			writeReviewDedupOutput(cmd, result)
			if publish && result.Skip {
				// Progress goes to stderr: stdout carries the key=value
				// lines the workflow parses.
				postNote := func(ctx context.Context) error {
					return publishReviewSkip(ctx, client, owner, repoName, pr, result.PriorURL, ui.New(cmd.ErrOrStderr()))
				}
				if check != nil {
					err = check.reuseApproval(cmd.Context(), client, pr, *result.Approval, postNote)
				} else {
					err = postNote(cmd.Context())
				}
				if err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "::warning::Could not publish review skip note or confirm status. Running a full review: %v\n", err)
					fmt.Fprintln(cmd.OutOrStdout(), "skipped=false")
					return nil
				}
				fmt.Fprintln(cmd.OutOrStdout(), "skipped=true")
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&repo, "repo", "", "repository in owner/repo format (required)")
	cmd.Flags().IntVar(&pr, "pr", 0, "pull request number (required)")
	cmd.Flags().StringVar(&token, "token", "", "forge token (default: $GH_TOKEN / $GITHUB_TOKEN)")
	cmd.Flags().StringVar(&forgeName, "forge", repos.ForgeGitHub, "forge backend")
	cmd.Flags().StringVar(&baseURL, "base-url", "", "forge instance URL")
	cmd.Flags().StringVar(&appSet, "app-set", appsetup.DefaultAppSet, "review bot app-set name")
	cmd.Flags().StringVar(&appClientID, "app-client-id", "", "verified review GitHub App client ID")
	cmd.Flags().BoolVar(&publish, "publish", false, "publish a new skip note after a skip decision")
	cmd.Flags().BoolVar(&supersede, "supersede", false, "mark existing app-verified skip notes as superseded")
	cmd.Flags().StringVar(&headSHA, "head-sha", "", "head commit to include in a superseded skip note")
	_ = cmd.MarkFlagRequired("repo")
	_ = cmd.MarkFlagRequired("pr")
	return cmd
}

type reviewDedupResult struct {
	HeadSHA  string
	Approval *forge.PullRequestReview
	Skip     bool
	PriorURL string
	Reason   string
	Warning  bool
}

func splitReviewRepo(repo string) (string, string, error) {
	parts := strings.SplitN(repo, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("--repo must be in owner/repo format, got %q", repo)
	}
	return parts[0], parts[1], nil
}

func writeReviewDedupOutput(cmd *cobra.Command, result reviewDedupResult) {
	if result.PriorURL != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "prior_url=%s\n", result.PriorURL)
	}
	if result.Skip {
		fmt.Fprintln(cmd.OutOrStdout(), "skip=true")
	} else {
		fmt.Fprintln(cmd.OutOrStdout(), "skip=false")
		if result.Reason != "" {
			level := "::notice::"
			if result.Warning {
				level = "::warning::"
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "%sReview dedup: %s; running review\n", level, result.Reason)
		}
	}
}

func decideReviewDedup(ctx context.Context, client forge.Client, owner, repo string, pr int, appSet, appClientID string) reviewDedupResult {
	var result reviewDedupResult
	before, err := client.GetPullRequestInfo(ctx, owner, repo, pr)
	if err != nil {
		result.Reason, result.Warning = "pull request metadata unavailable", true
		return result // fail open
	}
	if before.BaseSHA == "" || before.HeadSHA == "" || before.ChangedFiles <= 0 {
		result.Reason = "pull request metadata is incomplete"
		return result
	}
	if appClientID == "" {
		result.Reason = "review app client ID is unavailable"
		return result
	}

	diffs, diffErr := client.ListPullRequestFileDiffs(ctx, owner, repo, pr)
	if diffErr != nil {
		result.Reason, result.Warning = "pull request diff is unavailable", true
		return result
	}
	if len(diffs) != before.ChangedFiles {
		result.Reason = "pull request diff is incomplete"
		return result
	}
	currentHash, err := pullRequestDiffHashFromDiffs(diffs, diffErr)
	if err != nil || currentHash == "" {
		result.Reason = "pull request diff hash is unavailable"
		return result
	}

	after, err := client.GetPullRequestInfo(ctx, owner, repo, pr)
	if err != nil {
		result.Reason, result.Warning = "pull request changed while reading the diff", true
		return result
	}
	if after.BaseSHA != before.BaseSHA || after.HeadSHA != before.HeadSHA {
		result.Reason = "pull request changed while reading the diff"
		return result
	}

	comments, err := client.ListIssueComments(ctx, owner, repo, pr)
	if err != nil {
		result.Reason, result.Warning = "review skip comments are unavailable", true
		return result
	}
	prior := latestVerifiedReviewComment(comments, owner, appSet, appClientID)
	if prior == nil {
		result.Reason = "no app-verified previous review found"
		return result
	}
	priorHash, priorHead := reviewHashAndHead(prior.Body)
	if priorHash == "" || priorHead == "" {
		result.Reason = "previous review has no complete diff hash"
		return result
	}

	reviews, err := client.ListPullRequestReviews(ctx, owner, repo, pr)
	if err != nil {
		result.Reason, result.Warning = "formal reviews are unavailable", true
		return result
	}
	approval := approvedReview(reviews, owner, appSet, priorHead, after.HeadSHA)
	if approval == nil {
		result.Reason = "no approved bot review for the reviewed head"
		return result
	}
	if priorHash != currentHash {
		result.Reason = "effective diff changed since the previous review"
		return result
	}
	// The review can be updated while comments and formal reviews are being
	// read. Re-read both refs immediately before skipping so a concurrent push
	// cannot turn a matching intermediate snapshot into a false skip.
	final, err := client.GetPullRequestInfo(ctx, owner, repo, pr)
	if err != nil {
		result.Reason, result.Warning = "pull request changed before deduplication could be confirmed", true
		return result
	}
	if final.BaseSHA != after.BaseSHA || final.HeadSHA != after.HeadSHA {
		result.Reason = "pull request changed before deduplication could be confirmed"
		return result
	}
	result.HeadSHA = final.HeadSHA
	// Legacy skips tolerate a dismissal on push. Publishing a new success
	// requires an active approval by the App whose comment carries the hash.
	if approval.ID > 0 && approval.State == "APPROVED" && approval.User == prior.Author {
		result.Approval = approval
	}
	result.Skip = true
	result.PriorURL = prior.HTMLURL
	return result
}

func latestVerifiedReviewComment(comments []forge.IssueComment, owner, appSet, appClientID string) *forge.IssueComment {
	logins := reviewBotLogins(owner, appSet)
	var matches []forge.IssueComment
	for _, comment := range comments {
		if logins[comment.Author] && comment.AppClientID == appClientID && strings.Contains(comment.Body, reviewMarker) {
			matches = append(matches, comment)
		}
	}
	if len(matches) == 0 {
		return nil
	}
	sort.SliceStable(matches, func(i, j int) bool { return matches[i].CreatedAt < matches[j].CreatedAt })
	return &matches[len(matches)-1]
}

func reviewHashAndHead(body string) (string, string) {
	section := body
	// Read-side shim: reviews posted by pre-#9334 CLIs folded prior
	// results below a sticky:history-start sentinel; the diff-hash and
	// head markers to compare live in the current section above it. The
	// machinery that wrote the sentinel is gone (#9517) — keep reading
	// it until those review comments have aged out of open PRs.
	if idx := strings.Index(section, "<!-- sticky:history-start -->"); idx >= 0 {
		section = section[:idx]
	}
	var hash, head string
	for _, line := range strings.Split(section, "\n") {
		line = strings.TrimSpace(line)
		if reviewDiffHashMarkerRe.MatchString(line) {
			hash = line[len("<!-- fullsend:review-diff-hash:") : len(line)-len(" -->")]
		}
		if reviewDiffHeadMarkerRe.MatchString(line) {
			head = line[len("<!-- fullsend:review-head:") : len(line)-len(" -->")]
		}
	}
	return hash, head
}

// approvedReview returns the bot's latest formal review if it is the
// approval of head. Besides a live APPROVED review it accepts one that GitHub
// later marked DISMISSED, because repositories that dismiss stale approvals on
// push do so before the synchronize dispatch runs. GitHub overwrites the
// dismissed review's state, so the original verdict comes from the caller:
// post-review publishes the diff-hash and head markers only after a formal
// approval of that head succeeds, and every later bot verdict posts a newer
// review comment, so a matching marker on the latest review comment is the
// approval of head. A dismissal while head is still the PR head cannot come
// from a push, so it fails open.
//
// Known limitation: a DISMISSED review carries no dismissal metadata here
// (forge.Client does not expose the review_dismissed timeline event), so an
// automatic stale dismissal cannot be told apart from a manual one made after
// a push. A manual dismissal followed by an unchanged-diff push is therefore
// also treated as approved and its synchronize review is skipped; a manual
// review trigger still forces a review.
func approvedReview(reviews []forge.PullRequestReview, owner, appSet, head, currentHead string) *forge.PullRequestReview {
	latest := latestBotReview(reviews, reviewBotLogins(owner, appSet))
	if latest == nil || latest.CommitID == "" || !strings.EqualFold(latest.CommitID, head) {
		return nil
	}
	if latest.State == "APPROVED" || (latest.State == "DISMISSED" && currentHead != "" && !strings.EqualFold(currentHead, head)) {
		return latest
	}
	return nil
}

func latestBotReview(reviews []forge.PullRequestReview, logins map[string]bool) *forge.PullRequestReview {
	var latest *forge.PullRequestReview
	for i := range reviews {
		review := &reviews[i]
		// GitHub's pull-request review REST response does not identify the
		// authoring App reliably. The bot login and commit pin are the
		// provenance checks available here; comment provenance remains
		// app-verified separately.
		if !logins[review.User] || review.SubmittedAt == "" {
			continue
		}
		// GitHub can return adjacent reviews with the same timestamp. Preserve
		// the API order as the tie-breaker so a later COMMENT/APPROVED entry is
		// not hidden by the first entry with that timestamp.
		if latest == nil || review.SubmittedAt >= latest.SubmittedAt {
			latest = review
		}
	}
	return latest
}

// publishReviewSkip posts a new skip note at the end of the thread for every
// skipped review, like every other posting door; it never updates an earlier
// note in place. Once the note is posted, the poster's earlier skip notes are
// minimized as outdated (#9957), best effort: a failure there is logged to
// printer and the skip still counts as published.
func publishReviewSkip(ctx context.Context, client forge.Client, owner, repo string, pr int, priorURL string, printer *ui.Printer) error {
	body := reviewSkipMarker + "\nFullsend skipped this synchronize review because the effective diff is unchanged from the previous approved review"
	if priorURL != "" {
		body += " (" + priorURL + ")"
	}
	body += ". No new review findings were generated."
	created, err := client.CreateIssueComment(ctx, owner, repo, pr, body)
	if err != nil {
		return err
	}
	sticky.MinimizeSuperseded(ctx, client, owner, repo, pr, reviewSkipMarker, created, printer)
	return nil
}

// supersedeReviewSkip edits the bot's earlier skip notes in place — unlike
// the append-only publishReviewSkip — because superseding marks history
// rather than reporting a new event: the thread keeps one skip note per app
// (each saying which commit it was superseded by) instead of a chain of
// them.
func supersedeReviewSkip(ctx context.Context, client forge.Client, owner, repo string, pr int, headSHA, appSet, appClientID string) error {
	if !hexSHARe.MatchString(headSHA) {
		headSHA = "unknown head"
	}
	body := reviewSkipMarker + "\nFullsend's earlier unchanged-diff skip note " + supersededSkipPhrase + " a full review for commit " + headSHA + "."
	if appClientID == "" {
		return nil
	}
	comments, err := client.ListIssueComments(ctx, owner, repo, pr)
	if err != nil {
		return err
	}
	logins := reviewBotLogins(owner, appSet)
	for _, comment := range comments {
		if logins[comment.Author] && comment.AppClientID == appClientID && strings.HasPrefix(comment.Body, reviewSkipMarker) && !strings.Contains(comment.Body, supersededSkipPhrase) {
			if err := client.UpdateIssueComment(ctx, owner, repo, comment.ID, body); err != nil {
				return err
			}
		}
	}
	return nil
}

func reviewBotLogins(owner, appSet string) map[string]bool {
	logins := map[string]bool{
		owner + "-review[bot]":    true,
		"fullsend-ai-review[bot]": true,
	}
	if appSet != "" {
		logins[appSet+"-review[bot]"] = true
	}
	return logins
}

// Route runs before the agent harness is fetched. Read only the trusted
// repository layers. Do not fetch or execute a PR's harness to decide a skip.
func dedupReviewStatus(owner, repo string, result reviewDedupResult) (*reviewStatus, error) {
	dir := os.Getenv("FULLSEND_REVIEW_STATUS_DIR")
	if dir == "" {
		return nil, nil
	}
	cfg, err := config.LoadConfigWriter(dir, config.LoadOpts{MissingOK: true})
	if err != nil {
		return nil, fmt.Errorf("cannot resolve review status setting: %w", err)
	}
	var mode harness.CommitStatusMode
	var role string
	for _, block := range config.HarnessBlocksFor(cfg.AgentEntries(), "review") {
		var h harness.Harness
		if err := block.DecodeStrict(&h); err != nil {
			return nil, err
		}
		if h.Role != "" {
			role = h.Role
		}
		if h.CommitStatus != "" {
			mode = h.CommitStatus
		}
	}
	// A custom source can inherit an opt-in from its base. Route cannot
	// inspect that remote harness safely. Run it unless the entry explicitly
	// declares how to handle the status.
	if entry, ok := config.AgentSettingsFor(cfg.AgentEntries(), "review"); ok && entry.Source != "" {
		if mode == "" {
			return nil, fmt.Errorf("review source may define its own commit status")
		}
		if mode.Enabled() && role == "" {
			return nil, fmt.Errorf("cannot verify the custom review source's role")
		}
	}
	if mode == "" || mode == harness.CommitStatusOff {
		return nil, nil
	}
	if role != "" && role != "review" {
		return nil, fmt.Errorf("only the review role can reuse a review status")
	}
	if !mode.Enabled() || result.Approval == nil || !hexSHARe.MatchString(result.Approval.CommitID) ||
		!hexSHARe.MatchString(result.HeadSHA) || !strings.EqualFold(result.HeadSHA, os.Getenv("FULLSEND_REVIEW_HEAD_SHA")) {
		return nil, fmt.Errorf("cannot reuse an approval on this PR head")
	}
	endpoint, _ := resolveMintURL(os.Getenv("FULLSEND_REVIEW_MINT_URL"), cfg, os.Getenv)
	if endpoint == "" {
		return nil, fmt.Errorf("no review status mint configured")
	}
	return &reviewStatus{owner: owner, repo: repo, sha: result.HeadSHA, mintURL: endpoint, target: result.PriorURL}, nil
}

func (s *reviewStatus) reuseApproval(ctx context.Context, reader forge.Client, pr int, approval forge.PullRequestReview, postNote func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c, err := newGitHubRoleClient(ctx, s.mintURL, "review", s.repo, mintcore.LevelStatus)
	if err != nil {
		return err
	}
	// The installation may have changed since the original approval.
	login, err := c.GetAuthenticatedUser(ctx)
	if err != nil {
		return err
	}
	if login == "" || login != approval.User {
		return fmt.Errorf("the review App did not author the approval")
	}
	approvedHead := approval.CommitID
	var prior *forge.CommitStatus
	// A failed or interrupted rerun supersedes the older approval even
	// when its sticky comment is still present on the previous head.
	if !strings.EqualFold(approvedHead, s.sha) {
		prior, err = c.GetCommitStatus(ctx, s.owner, s.repo, approvedHead, reviewStatusName)
		if err != nil {
			return err
		}
		if prior != nil && (prior.State != forge.StatusSuccess || prior.Creator != login) {
			return fmt.Errorf("the reviewed commit has no passing status")
		}
	}
	current, err := c.GetCommitStatus(ctx, s.owner, s.repo, s.sha, reviewStatusName)
	if err != nil {
		return err
	}
	if current != nil && (current.State != forge.StatusSuccess || current.Creator != login) {
		return fmt.Errorf("an earlier review on this commit did not pass")
	}
	// Do not advertise a skip before checking both heads, or publish
	// success if the note fails and dispatch must run the review.
	if err := postNote(ctx); err != nil {
		return err
	}
	// A skip note and minimization can take several API calls. A new
	// verdict on either head, or a dismissal, invalidates the original
	// decision. Re-read the same review and statuses on every write retry.
	verify := func(context.Context) error {
		reviews, err := reader.ListPullRequestReviews(ctx, s.owner, s.repo, pr)
		if err != nil {
			return err
		}
		latest := latestBotReview(reviews, map[string]bool{login: true})
		if latest == nil || latest.ID != approval.ID || latest.State != "APPROVED" || !strings.EqualFold(latest.CommitID, approvedHead) {
			return fmt.Errorf("the original review is no longer approved")
		}
		if !strings.EqualFold(approvedHead, s.sha) {
			if err := s.checkUnchanged(ctx, c, approvedHead, prior); err != nil {
				return err
			}
		}
		return s.checkUnchanged(ctx, c, s.sha, current)
	}
	if current != nil {
		return verify(ctx)
	}
	guarded := forge.WithRetryGuard(ctx, verify)
	return c.SetCommitStatus(guarded, s.owner, s.repo, s.sha, s.status(forge.StatusSuccess, "Unchanged diff. Reused the verified approval."))
}
