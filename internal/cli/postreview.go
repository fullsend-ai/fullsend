package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	gl "github.com/fullsend-ai/fullsend/internal/forge/gitlab"
	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/fullsend-ai/fullsend/internal/security"
	"github.com/fullsend-ai/fullsend/internal/sticky"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

const reviewMarker = "<!-- fullsend:review-agent -->"

// reviewNoticeMarker marks stale-head and failure notices. It is
// deliberately distinct from reviewMarker: the prior-review fetchers
// (pre-fetch-prior-review.sh and the GitLab run-agent-job.sh) select the
// newest comment carrying reviewMarker as the previous review, so a
// notice posted with the review marker would be read as the prior
// review and hide the real review content the next re-review needs.
const reviewNoticeMarker = "<!-- fullsend:review-notice -->"

// StaleHeadExitCode is the process exit code used when a review is
// discarded because the PR HEAD moved after the agent reviewed it.
// post-review.sh uses this to detect stale-head outcomes and
// re-dispatch a fresh review for the current HEAD.
const StaleHeadExitCode = 10

var hexSHARe = regexp.MustCompile(`^[0-9a-fA-F]{40}$|^[0-9a-fA-F]{64}$`)
var reasonRe = regexp.MustCompile(`^[a-zA-Z0-9_-]*$`)
var hunkHeaderRe = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

// findingIDRe matches the opaque id the review agent emits (f_ plus
// alphanumeric). Anything else is left off the comment so a crafted id
// cannot inject markup. The resolved-thread fetch matches this form (#7907).
var findingIDRe = regexp.MustCompile(`^f_[a-zA-Z0-9]+$`)

// findingMarkerRe matches finding ID markers embedded on the first line of an inline review comment.
var findingMarkerRe = regexp.MustCompile(`^<!-- finding:(f_[a-zA-Z0-9]+) -->(\r?\n|$)`)

// findingMarkerOpenerRe matches finding marker openers case-insensitively.
var findingMarkerOpenerRe = regexp.MustCompile(`(?i)<(!--\s*finding\s*:)`)

// neutralizeFindingMarkers escapes the "<" of every finding marker opener in s.
func neutralizeFindingMarkers(s string) string {
	return findingMarkerOpenerRe.ReplaceAllString(s, "&lt;$1")
}

// formatFindingStamp formats a finding ID as the leading HTML comment stamp.
func formatFindingStamp(id string) string {
	if findingIDRe.MatchString(id) {
		return fmt.Sprintf("<!-- finding:%s -->\n", id)
	}
	return ""
}

// parseFindingStamp extracts the finding ID from the first line of a comment body.
func parseFindingStamp(body string) string {
	matches := findingMarkerRe.FindStringSubmatch(body)
	if len(matches) >= 2 {
		return matches[1]
	}
	return ""
}

// reviewProjectionMarkerPattern is the review-findings-v2 projection marker
// pattern, including its base64 payload.
const reviewProjectionMarkerPattern = `<!-- fullsend:review-findings-v2:[A-Za-z0-9+/]+={0,2} -->`

// reviewProjectionMarkerRe matches the review-findings-v2 projection marker
// line that the agent post-review script puts at the start of the review
// body. The script strips agent-written copies before prepending its own, so
// a match on the first line is trusted metadata. It is left unescaped there,
// so it stays hidden and the next review run can read it (#8544).
var reviewProjectionMarkerRe = regexp.MustCompile(`^` + reviewProjectionMarkerPattern + `$`)

// reviewDiffHashMarkerRe is trusted metadata emitted by this CLI, not by the
// review agent. It lets the dispatch workflow avoid re-running a review when
// the effective PR diff is unchanged. Keep this format in sync with the
// routing check in reusable-dispatch.yml.
var reviewDiffHashMarkerRe = regexp.MustCompile(`^<!-- fullsend:review-diff-hash:[0-9a-f]{64} -->$`)
var reviewDiffHeadMarkerRe = regexp.MustCompile(`^<!-- fullsend:review-head:[0-9a-fA-F]{40,64} -->$`)

func reviewTrustedLeadingLineReForHash(diffHash, headSHA string) *regexp.Regexp {
	hashMarker := regexp.QuoteMeta(fmt.Sprintf("<!-- fullsend:review-diff-hash:%s -->", diffHash))
	headMarker := regexp.QuoteMeta(fmt.Sprintf("<!-- fullsend:review-head:%s -->", headSHA))
	return regexp.MustCompile(`^(?:` + reviewProjectionMarkerPattern + `|` + hashMarker + `|` + headMarker + `)$`)
}

func newPostReviewCmd() *cobra.Command {
	var (
		repo                string
		pr                  int
		result              string
		token               string
		headSHA             string
		dryRun              bool
		resolveFixedThreads bool
		forgeName           string
		baseURL             string
	)

	cmd := &cobra.Command{
		Use:   "post-review",
		Short: "Post a review comment on a PR/MR",
		Long: `Posts review findings as an issue comment on a pull request
or merge request, then submits a formal review with the disposition.

The review comment is the success criterion. If it is posted, the
command exits 0 even when the subsequent formal review submission
fails; that failure is logged as a warning so a posted verdict is
not reported as a workflow Failure.

Every run adds a new comment with a hidden HTML marker at the end of
the thread: nothing is edited in place and there are no collapsed
"Previous run" sections — the thread itself is the history. Once the
new review comment is posted, the same user's earlier review comments
are minimized as outdated, and stale formal reviews by the same user
are minimized before submitting a new one. Stale-head and failure
notices never minimize a review. Forges without comment minimization
(GitLab) leave earlier comments visible.

The --result flag accepts a file path containing a JSON review result
(with action, body, and optionally head_sha fields), or reads from
stdin if set to "-". Plain text input is treated as a comment-only
review.

When --head-sha is provided (or head_sha is in the JSON), the CLI
verifies that the PR HEAD still matches before posting. If the HEAD
has moved, a stale-head failure is posted instead.

Use --forge to select the forge backend (default: github). For GitLab,
pass --forge gitlab (defaults to gitlab.com). For self-hosted instances,
add --base-url https://gitlab.example.com. Token resolution uses
GITLAB_TOKEN for GitLab and GH_TOKEN / GITHUB_TOKEN for GitHub.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			printer := ui.New(os.Stdout)

			if pr <= 0 {
				return fmt.Errorf("--pr must be a positive integer, got %d", pr)
			}
			parts := strings.SplitN(repo, "/", 2)
			if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
				return fmt.Errorf("--repo must be in owner/repo format, got %q", repo)
			}
			owner, repoName := parts[0], parts[1]

			raw, err := readBody(result)
			if err != nil {
				return fmt.Errorf("reading review body: %w", err)
			}

			parsed, err := parseReviewResult(raw)
			if err != nil {
				return fmt.Errorf("parsing review result: %w", err)
			}

			// Sanitize review content through the output security
			// pipeline before posting to the forge. This redacts
			// leaked secrets and normalizes zero-width unicode
			// obfuscation that could bypass pattern-based redaction.
			parsed = sanitizeReviewResult(parsed, printer)

			// CLI flag takes precedence over JSON field.
			if headSHA != "" {
				parsed.HeadSHA = headSHA
			}
			if parsed.HeadSHA != "" && !hexSHARe.MatchString(parsed.HeadSHA) {
				return fmt.Errorf("head SHA must be a 40 or 64 character hex string, got %q", parsed.HeadSHA)
			}

			printer.Header("Post Review")

			if err := checkGitLabApprovalCapability(forgeName, parsed.Action, token, os.Getenv); err != nil {
				return err
			}

			client, err := resolvePostReviewClient(forgeName, token, baseURL)
			if err != nil {
				return err
			}

			cfg := sticky.Config{
				Marker: reviewMarker,
				DryRun: dryRun,
			}

			// Resolve resolve_fixed_threads: explicit --resolve-fixed-threads flag
			// takes precedence, otherwise fall back to config.yaml via --fullsend-dir.
			fullsendDir, _ := cmd.Flags().GetString("fullsend-dir")
			resolvedResolveFixed := resolveFixedThreads
			if !cmd.Flags().Changed("resolve-fixed-threads") {
				var rfFlag *bool // nil = not explicitly set
				resolved, resolveErr := resolveFixedThreadsConfig(rfFlag, fullsendDir, nil)
				if resolveErr != nil {
					printer.StepWarn(fmt.Sprintf("Warning: %v; defaulting to resolve_fixed_threads=false", resolveErr))
				}
				resolvedResolveFixed = resolved
			}

			// Stale-head check: refuse to post a review against code
			// that has changed since the agent reviewed it.
			if parsed.HeadSHA != "" {
				stale, currentSHA, err := checkStaleHead(cmd.Context(), client, owner, repoName, pr, parsed.HeadSHA, dryRun, printer)
				if err != nil {
					return err
				}
				if stale {
					return postStaleHeadNotice(cmd.Context(), client, owner, repoName, pr, parsed.HeadSHA, currentSHA, cfg, printer)
				}
			}

			// Failure action: post a failure notice comment,
			// skip formal review.
			if strings.ToLower(parsed.Action) == "failure" {
				return postFailureNotice(cmd.Context(), client, owner, repoName, pr, parsed, cfg, printer)
			}

			return postReviewContent(cmd.Context(), client, owner, repoName, pr, parsed, cfg, resolvedResolveFixed, dryRun, printer)
		},
	}

	cmd.Flags().StringVar(&repo, "repo", "", "repository in owner/repo format (required)")
	cmd.Flags().IntVar(&pr, "pr", 0, "pull request number (required)")
	cmd.Flags().StringVar(&result, "result", "-", "path to review result file, or '-' for stdin")
	cmd.Flags().StringVar(&token, "token", "", "forge token (default: $GH_TOKEN / $GITHUB_TOKEN for GitHub, $GITLAB_TOKEN for GitLab)")
	cmd.Flags().StringVar(&headSHA, "head-sha", "", "expected PR HEAD SHA (skips review if HEAD has moved)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print what would be posted without making API calls")
	addLegacyHistoryFlag(cmd)
	addLegacyFullsendDirFlag(cmd)
	cmd.Flags().BoolVar(&resolveFixedThreads, "resolve-fixed-threads", false, "resolve review threads when findings are fixed (default: false; sources from config.yaml when flag is omitted)")
	cmd.Flags().StringVar(&forgeName, "forge", "", "forge backend: github (default) or gitlab")
	cmd.Flags().StringVar(&baseURL, "base-url", "", "forge instance URL (e.g. https://gitlab.example.com)")
	_ = cmd.MarkFlagRequired("repo")
	_ = cmd.MarkFlagRequired("pr")

	return cmd
}

// ReviewResult represents a parsed review result file.
type ReviewResult struct {
	Body         string              `json:"body"`
	Action       string              `json:"action"`   // "approve", "request-changes", "comment", "reject", "failure"
	HeadSHA      string              `json:"head_sha"` // commit SHA the agent reviewed
	Reason       string              `json:"reason"`   // failure reason (when action is "failure")
	Findings     []ReviewFinding     `json:"findings"`
	Dispositions []ReviewDisposition `json:"dispositions,omitempty"`
}

// ReviewDisposition represents a finding disposition emitted by the review agent.
type ReviewDisposition struct {
	ID        string `json:"id"`
	Status    string `json:"status"` // "open", "resolved_by_change", "reclassified", "dismissed_by_human"
	Rationale string `json:"rationale,omitempty"`
	Evidence  string `json:"evidence,omitempty"`
}

// ReviewFinding is the structured form emitted by the review agent.
type ReviewFinding struct {
	Severity    string `json:"severity"`
	Category    string `json:"category"`
	File        string `json:"file"`
	Line        int    `json:"line,omitempty"`
	Description string `json:"description"`
	Remediation string `json:"remediation,omitempty"`
	Actionable  bool   `json:"actionable,omitempty"`
	// ID is an opaque stable identifier (f_ plus alphanumeric) assigned
	// upstream. This command copies it onto the inline comment; it does
	// not mint ids. Empty until the agents repo starts emitting it.
	ID findingID `json:"id,omitempty"`
}

// findingID is an optional review finding id. Non-string JSON values are
// ignored so a bad id does not fail the whole review parse.
type findingID string

func (id *findingID) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return nil
	}
	*id = findingID(s)
	return nil
}

// reviewActionToEvent maps a ReviewResult action to a GitHub PR review event.
func reviewActionToEvent(action string) (string, bool) {
	switch strings.ToLower(action) {
	case "approve":
		return "APPROVE", true
	case "request-changes":
		return "REQUEST_CHANGES", true
	case "comment":
		return "COMMENT", true
	case "reject":
		return "REQUEST_CHANGES", true
	default:
		return "", false
	}
}

// checkStaleHead compares the reviewed SHA against the current PR HEAD.
// Returns (stale, currentSHA, error). When stale is true, currentSHA
// contains the actual PR HEAD so callers can include it in notices
// without a redundant API call.
func checkStaleHead(ctx context.Context, client forge.Client, owner, repo string, pr int, reviewedSHA string, dryRun bool, printer *ui.Printer) (bool, string, error) {
	printer.StepStart("Checking PR HEAD against reviewed SHA")

	if dryRun {
		printer.StepInfo("Dry run — would check HEAD SHA")
		return false, "", nil
	}

	currentSHA, err := client.GetPullRequestHeadSHA(ctx, owner, repo, pr)
	if err != nil {
		return false, "", fmt.Errorf("fetching PR HEAD: %w", err)
	}

	if !strings.EqualFold(currentSHA, reviewedSHA) {
		printer.StepInfo(fmt.Sprintf("Stale: reviewed %s but HEAD is now %s", reviewedSHA[:min(len(reviewedSHA), 12)], currentSHA[:min(len(currentSHA), 12)]))
		return true, currentSHA, nil
	}

	printer.StepDone("HEAD matches reviewed SHA")
	return false, currentSHA, nil
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// staleHeadError is returned when a review is discarded because the PR
// HEAD moved after the agent reviewed it. It carries StaleHeadExitCode
// so the CLI can exit with a distinct code that post-review.sh detects.
type staleHeadError struct {
	reviewedSHA string
	currentSHA  string
}

func (e *staleHeadError) Error() string {
	return fmt.Sprintf("review stale: reviewed %s but HEAD is now %s", e.reviewedSHA, e.currentSHA)
}

// ExitCode returns StaleHeadExitCode.
func (e *staleHeadError) ExitCode() int { return StaleHeadExitCode }

// postStaleHeadNotice posts a failure comment when the PR HEAD has moved
// since the review was generated. Returns a *staleHeadError so the CLI
// exits with StaleHeadExitCode, enabling post-review.sh to re-dispatch.
func postStaleHeadNotice(ctx context.Context, client forge.Client, owner, repo string, pr int, reviewedSHA, currentSHA string, cfg sticky.Config, printer *ui.Printer) error {
	// The notice carries its own marker, not the review marker, so the
	// prior-review fetchers keep selecting the last real review instead
	// of this notice (see reviewNoticeMarker). A notice replaces no
	// review, so it folds nothing (#9957).
	cfg.Marker = reviewNoticeMarker
	cfg.MinimizeSuperseded = false

	body := fmt.Sprintf(`## Review

**Reason:** stale-head

The review agent reviewed commit `+"`%s`"+` but the PR HEAD is now `+"`%s`"+`. This review was discarded to avoid approving unreviewed code.`, reviewedSHA, currentSHA)

	if _, err := sticky.Post(ctx, client, owner, repo, pr, body, cfg, printer); err != nil {
		return fmt.Errorf("posting stale-head notice: %w", err)
	}
	return &staleHeadError{reviewedSHA: reviewedSHA, currentSHA: currentSHA}
}

// postFailureNotice posts a failure comment.
func postFailureNotice(ctx context.Context, client forge.Client, owner, repo string, pr int, parsed ReviewResult, cfg sticky.Config, printer *ui.Printer) error {
	printer.StepStart("Review agent reported failure, posting notice")

	// The notice carries its own marker, not the review marker, so the
	// prior-review fetchers keep selecting the last real review instead
	// of this notice (see reviewNoticeMarker). A notice replaces no
	// review, so it folds nothing: a blocking review stays visible until
	// a later review replaces it (#9957).
	cfg.Marker = reviewNoticeMarker
	cfg.MinimizeSuperseded = false

	reason := parsed.Reason
	if reason == "" {
		reason = "unknown"
	} else if !reasonRe.MatchString(reason) {
		reason = "invalid-reason"
	}

	var body string
	if parsed.Body != "" {
		body = parsed.Body
	} else {
		body = fmt.Sprintf(`## Review

**Reason:** %s

This PR was NOT reviewed. Do not count this as an approval.`, reason)
	}

	if _, err := sticky.Post(ctx, client, owner, repo, pr, body, cfg, printer); err != nil {
		return fmt.Errorf("posting failure notice: %w", err)
	}
	printer.StepDone("Failure notice posted")
	return nil
}

// postReviewContent posts the review comment, then attempts a
// formal PR/MR review. Once the review comment is on the PR, formal
// review submission is best-effort: a forge API failure must not turn
// a posted verdict into a workflow Failure (#3548).
func postReviewContent(ctx context.Context, client forge.Client, owner, repo string, pr int, parsed ReviewResult, cfg sticky.Config, resolveFixed bool, dryRun bool, printer *ui.Printer) error {
	cfg.TrustedLeadingLine = reviewProjectionMarkerRe
	cfg.MaxTrustedLeadingLines = 1
	// A new review replaces the earlier ones, request-changes included, so
	// fold the bot's earlier review comments as outdated (#9957). Only
	// this path sets it: the stale-head and failure notices carry their
	// own marker and never fold a review, so a blocking review stays
	// visible until a later review replaces it.
	cfg.MinimizeSuperseded = true
	var diffHash string
	var diffListing *pullRequestFileDiffListing
	if !dryRun && parsed.HeadSHA != "" && strings.EqualFold(parsed.Action, "approve") {
		diffs, diffErr := client.ListPullRequestFileDiffs(ctx, owner, repo, pr)
		diffListing = &pullRequestFileDiffListing{diffs: diffs, err: diffErr}
		if computedHash, hashErr := pullRequestDiffHashFromDiffs(diffs, diffErr); hashErr != nil {
			printer.StepWarn(fmt.Sprintf("Could not compute review diff hash; re-review deduplication will be unavailable: %v", hashErr))
		} else if computedHash != "" {
			currentSHA, headErr := client.GetPullRequestHeadSHA(ctx, owner, repo, pr)
			if headErr != nil {
				printer.StepWarn(fmt.Sprintf("Could not verify PR HEAD after diff fetch; re-review deduplication will be unavailable: %v", headErr))
			} else if !strings.EqualFold(currentSHA, parsed.HeadSHA) {
				printer.StepWarn(fmt.Sprintf("PR HEAD changed while computing the diff (reviewed %s, current %s); re-review deduplication will be unavailable", shortSHA(parsed.HeadSHA), shortSHA(currentSHA)))
			} else {
				diffHash = computedHash
			}
		}
	} else if !dryRun && strings.EqualFold(parsed.Action, "approve") {
		printer.StepWarn("Reviewed PR HEAD is unavailable; re-review deduplication will be unavailable")
	}
	commentURL, commentID, err := sticky.PostComment(ctx, client, owner, repo, pr, parsed.Body, cfg, printer)
	if err != nil {
		return err
	}

	formalReviewErr := submitFormalReviewWithDiffs(ctx, client, owner, repo, pr, parsed.Action, parsed.HeadSHA, commentURL, parsed.Findings, dryRun, printer, diffListing)
	if formalReviewErr != nil {
		printer.StepWarn(fmt.Sprintf("Formal review submission failed (%v); review comment was posted", formalReviewErr))
	} else if !dryRun && diffHash != "" && strings.EqualFold(parsed.Action, "approve") {
		// Publish the deduplication marker only after the matching formal
		// approval succeeds. A request-changes/comment result or a failed
		// formal submission must never leave an approved-looking hash behind.
		// The hash and head markers are added to the comment this run
		// created (its ID from PostComment), so an approve run leaves
		// exactly one review-agent comment: editing an earlier run's
		// comment is the stickiness #9334 removed, and UpdateComment
		// refuses a missing ID rather than guess one.
		hashBody := fmt.Sprintf("<!-- fullsend:review-diff-hash:%s -->\n<!-- fullsend:review-head:%s -->\n%s", diffHash, parsed.HeadSHA, parsed.Body)
		hashCfg := cfg
		hashCfg.TrustedLeadingLine = reviewTrustedLeadingLineReForHash(diffHash, parsed.HeadSHA)
		hashCfg.MaxTrustedLeadingLines = 3
		if hashErr := sticky.UpdateComment(ctx, client, owner, repo, commentID, hashBody, hashCfg, printer); hashErr != nil {
			printer.StepWarn(fmt.Sprintf("Could not publish review diff hash after approval; re-review deduplication will be unavailable: %v", hashErr))
		}
	}

	if resolveFixed {
		resolveFixedReviewThreads(ctx, client, owner, repo, pr, parsed, dryRun, printer)
	}

	return postApprovedFollowUpIssues(ctx, owner, repo, pr, parsed, printer)
}

// pullRequestDiffHash returns a stable identity for the current effective PR
// diff. A missing patch means the forge truncated or cannot represent part of
// the diff, so return an empty hash and fail open rather than risk suppressing
// a needed review.
func pullRequestDiffHash(ctx context.Context, client forge.Client, owner, repo string, pr int) (string, error) {
	diffs, err := client.ListPullRequestFileDiffs(ctx, owner, repo, pr)
	return pullRequestDiffHashFromDiffs(diffs, err)
}

type pullRequestFileDiffListing struct {
	diffs []forge.PullRequestFileDiff
	err   error
}

func pullRequestDiffHashFromDiffs(diffs []forge.PullRequestFileDiff, err error) (string, error) {
	if err != nil {
		if errors.Is(err, forge.ErrDiffListingTruncated) {
			return "", nil
		}
		return "", err
	}
	if len(diffs) == 0 {
		return "", nil
	}
	diffs = append([]forge.PullRequestFileDiff(nil), diffs...)

	for _, diff := range diffs {
		if diff.Patch == "" || !diff.ModesVerified {
			return "", nil
		}
	}

	sort.Slice(diffs, func(i, j int) bool {
		if diffs[i].Path != diffs[j].Path {
			return diffs[i].Path < diffs[j].Path
		}
		if diffs[i].PreviousPath != diffs[j].PreviousPath {
			return diffs[i].PreviousPath < diffs[j].PreviousPath
		}
		return diffs[i].Status < diffs[j].Status
	})
	type canonicalDiff struct {
		Filename         string `json:"filename"`
		PreviousFilename string `json:"previous_filename"`
		Status           string `json:"status"`
		OldMode          string `json:"old_mode"`
		NewMode          string `json:"new_mode"`
		Patch            string `json:"patch"`
	}
	canonical := make([]canonicalDiff, 0, len(diffs))
	for _, diff := range diffs {
		canonical = append(canonical, canonicalDiff{Filename: diff.Path, PreviousFilename: diff.PreviousPath, Status: diff.Status, OldMode: diff.OldMode, NewMode: diff.NewMode, Patch: diff.Patch})
	}
	var canonicalJSON bytes.Buffer
	encoder := json.NewEncoder(&canonicalJSON)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(canonical); err != nil {
		return "", err
	}
	sum := sha256.Sum256(bytes.TrimSuffix(canonicalJSON.Bytes(), []byte("\n")))
	return hex.EncodeToString(sum[:]), nil
}

// resolveFixedThreadsConfig returns the explicit flag value if non-nil,
// otherwise falls back to config.yaml in fullsendDir or testConfigReader.
// Defaults to false (opt-in).
func resolveFixedThreadsConfig(flag *bool, fullsendDir string, testConfigReader config.PerRepoConfigReader) (bool, error) {
	if flag != nil {
		return *flag, nil
	}
	prc := testConfigReader
	if prc == nil && fullsendDir != "" {
		reader, err := config.LoadConfig(fullsendDir, config.LoadOpts{MissingOK: true})
		if err != nil {
			return false, fmt.Errorf("loading config for resolve_fixed_threads: %w", err)
		}
		prc, _ = reader.(config.PerRepoConfigReader)
	}
	if prc != nil {
		return prc.ConfigResolveFixedThreads(), nil
	}
	return false, nil
}

// resolveFixedReviewThreads fetches unresolved review threads and resolves
// those corresponding to findings explicitly reported as resolved by change
// with non-empty rationale and evidence in the review result dispositions.
//
// Fail-closed safeguards:
//   - Skips thread listing entirely on dry-run or when no resolved findings are supplied.
//   - Requires a non-empty reviewed HeadSHA.
//   - Excludes any finding IDs currently reported in parsed.Findings.
//   - Only threads whose comments were all authored by a bot and whose root
//     comment is stamped on line 1 with a valid finding marker are eligible.
//   - Threads containing any human comments or truncated comments remain open.
//   - Only findings explicitly confirmed resolved by change with non-empty
//     rationale and evidence are eligible.
func resolveFixedReviewThreads(ctx context.Context, client forge.Client, owner, repo string, pr int, parsed ReviewResult, dryRun bool, printer *ui.Printer) {
	if dryRun || parsed.HeadSHA == "" {
		return
	}

	resolvedIDs := make(map[string]struct{})
	for _, d := range parsed.Dispositions {
		if d.Status == "resolved_by_change" && findingIDRe.MatchString(d.ID) {
			if strings.TrimSpace(d.Rationale) != "" && strings.TrimSpace(d.Evidence) != "" {
				resolvedIDs[d.ID] = struct{}{}
			}
		}
	}
	// Fail closed: exclude any finding IDs currently reported in parsed.Findings.
	// Even if dispositions claims an ID was resolved by change, if it is still reported
	// in the current review's findings, it is not resolved.
	for _, f := range parsed.Findings {
		if id := strings.TrimSpace(string(f.ID)); id != "" {
			delete(resolvedIDs, id)
		}
	}
	if len(resolvedIDs) == 0 {
		return
	}

	page, err := client.ListPullRequestReviewThreads(ctx, owner, repo, pr)
	if err != nil {
		if errors.Is(err, forge.ErrNotSupported) {
			return
		}
		printer.StepWarn(fmt.Sprintf("Failed to list review threads for resolution check: %v", err))
		return
	}

	resolvedCount := 0
	for _, thread := range page.Threads {
		if thread.IsResolved || thread.CommentsTruncated || len(thread.Comments) == 0 {
			continue
		}
		// Fail closed: only threads with exclusively bot-authored comments are resolvable.
		hasNonBot := false
		for _, c := range thread.Comments {
			if c.AuthorType != "Bot" {
				hasNonBot = true
				break
			}
		}
		if hasNonBot {
			continue
		}

		root := thread.Comments[0]
		findingID := parseFindingStamp(root.Body)
		if findingID == "" {
			continue
		}
		if _, isResolved := resolvedIDs[findingID]; !isResolved {
			continue
		}

		if err := client.ResolvePullRequestReviewThread(ctx, owner, repo, pr, thread.ID); err != nil {
			printer.StepWarn(fmt.Sprintf("Failed to resolve review thread %s (%s): %v", thread.ID, findingID, err))
			continue
		}
		resolvedCount++
	}

	if resolvedCount > 0 {
		printer.StepDone(fmt.Sprintf("Resolved %d fixed review thread(s)", resolvedCount))
	}
}

// submitFormalReview minimizes stale reviews by the same user, then
// submits a new GitHub PR review. When commitSHA is non-empty, the
// review is pinned to that commit via the commit_id field, closing
// the TOCTOU gap between the stale-head check and review submission.
//
// When findings are present and have file/line locations, they are
// posted as inline diff comments on the review. This places feedback
// directly on the relevant code lines instead of aggregating
// everything in a single top-level comment.
//
// The review body varies by event type to balance notification noise
// against GitHub API requirements:
//   - APPROVE: empty body (avoids duplicate notification)
//   - REQUEST_CHANGES: includes a link to the review comment (API
//     requires a non-empty body for this event); when inline comments
//     are attached, the body references them instead
//   - COMMENT: skipped when no inline-eligible findings exist (the
//     review comment already covers it); when inline comments are present, a
//     COMMENT review is submitted with a body linking to the review
//     comment so findings appear on the relevant code lines
func submitFormalReview(ctx context.Context, client forge.Client, owner, repo string, pr int, action, commitSHA, commentURL string, findings []ReviewFinding, dryRun bool, printer *ui.Printer) error {
	return submitFormalReviewWithDiffs(ctx, client, owner, repo, pr, action, commitSHA, commentURL, findings, dryRun, printer, nil)
}

func submitFormalReviewWithDiffs(ctx context.Context, client forge.Client, owner, repo string, pr int, action, commitSHA, commentURL string, findings []ReviewFinding, dryRun bool, printer *ui.Printer, preloadedDiffs *pullRequestFileDiffListing) error {
	event, ok := reviewActionToEvent(action)
	if !ok {
		printer.StepInfo(fmt.Sprintf("Unknown review action %q, skipping formal review", action))
		return nil
	}

	if dryRun {
		printer.StepInfo(fmt.Sprintf("Dry run — would submit %s review", event))
		return nil
	}

	var priorReviews []forge.PullRequestReview
	user, err := client.GetAuthenticatedUser(ctx)
	if err != nil {
		printer.StepInfo("Could not determine authenticated user, skipping stale review cleanup")
	} else if reviews, err := client.ListPullRequestReviews(ctx, owner, repo, pr); err != nil {
		printer.StepInfo("Could not list reviews, skipping stale review cleanup")
	} else {
		priorReviews = reviews
		dismissStaleRequestChanges(ctx, client, owner, repo, pr, event, user, reviews, printer)
		minimizeStaleReviews(ctx, client, user, reviews, printer)
	}

	var diffHunks map[string][][2]int
	var fileDiffs []forge.PullRequestFileDiff
	var diffErr error
	if preloadedDiffs != nil {
		fileDiffs, diffErr = preloadedDiffs.diffs, preloadedDiffs.err
	} else {
		fileDiffs, diffErr = client.ListPullRequestFileDiffs(ctx, owner, repo, pr)
	}
	if diffErr != nil && !errors.Is(diffErr, forge.ErrDiffListingTruncated) {
		printer.StepInfo(fmt.Sprintf("Could not list PR files (%v), inline comments may be rejected", diffErr))
		fileDiffs = nil
	} else if len(fileDiffs) == 0 {
		printer.StepInfo("PR file list is empty, inline comments disabled")
	} else {
		if diffErr != nil {
			printer.StepInfo(fmt.Sprintf("PR file list is truncated (%v); validating inline comments against available hunks", diffErr))
		}
		diffHunks = make(map[string][][2]int, len(fileDiffs))
		for _, f := range fileDiffs {
			diffHunks[f.Path] = parseDiffLineRanges(f.Patch)
		}
	}

	// We filter inline comments here because the GitHub API cannot
	// accept review comments on lines outside the PR diff. The
	// findings themselves remain in the review comment body and
	// continue to influence the review verdict.
	//
	// Findings whose file is in the PR diff but whose line falls
	// outside any diff hunk are posted as file-level comments so
	// they remain visible on the PR code.
	inlineComments, fileLevelComments, fileFiltered := findingsToReviewComments(findings, diffHunks)

	if fileFiltered > 0 {
		printer.StepWarn(fmt.Sprintf("%d inline comment(s) omitted (file not in PR diff) — findings still count toward verdict", fileFiltered))
	}
	if len(fileLevelComments) > 0 {
		printer.StepInfo(fmt.Sprintf("%d finding(s) posted as file-level comment(s) (line outside diff hunk)", len(fileLevelComments)))
	}

	// Post file-level comments in a separate COMMENT review so a rejected
	// file-level comment cannot take the main review's inline comments
	// down with it. GitHub validates every comment in a review batch
	// together, so one invalid entry fails the whole submission — the
	// linked issues show that happening for out-of-hunk inline comments.
	// Isolating file-level comments is defense in depth against the same
	// class of failure, not a fix for an observed file-level rejection.
	if len(fileLevelComments) > 0 {
		postFileLevelComments(ctx, client, owner, repo, pr, commitSHA, fileLevelComments, printer)
	}

	// COMMENT verdicts skip the formal review unless there are inline-
	// eligible findings worth attaching. When inline comments exist,
	// a COMMENT review is submitted so the findings appear on the
	// relevant code lines.
	if event == "COMMENT" && len(inlineComments) == 0 {
		// There is no replacement formal review to succeed, so remove stale
		// approvals after the review comment has been prepared.
		dismissStaleApprovals(ctx, client, owner, repo, pr, user, priorReviews, printer)
		printer.StepInfo("Skipping formal COMMENT review (review comment already posted)")
		return nil
	}

	var reviewBody string
	if event == "REQUEST_CHANGES" || (event == "COMMENT" && len(inlineComments) > 0) {
		reviewBody = "See the review comment above for full details."
		if commentURL != "" {
			reviewBody = fmt.Sprintf("See the [review comment](%s) for full details.", commentURL)
		}
	}

	printer.StepStart(fmt.Sprintf("Submitting %s review", event))
	if len(inlineComments) > 0 {
		printer.StepInfo(fmt.Sprintf("Attaching %d inline comment(s)", len(inlineComments)))
	}
	if err := client.CreatePullRequestReview(ctx, owner, repo, pr, event, reviewBody, commitSHA, inlineComments); err != nil {
		// 422 fallback: when inline comments cause validation failures
		// (e.g. lines outside the diff that passed our hunk filter),
		// retry without them by embedding the findings in the body.
		if len(inlineComments) > 0 && is422Error(err) {
			printer.StepWarn(fmt.Sprintf("Review submission failed with 422 (%d inline comment(s)), retrying without inline comments", len(inlineComments)))
			logRejectedComments(inlineComments, err, printer)

			fallbackBody := buildFallbackReviewBody(reviewBody, inlineComments)
			if retryErr := client.CreatePullRequestReview(ctx, owner, repo, pr, event, fallbackBody, commitSHA, nil); retryErr != nil {
				logAPIErrorDetails(retryErr, printer)
				return fmt.Errorf("submitting review (fallback without inline comments also failed): %w", retryErr)
			}
			dismissStaleApprovals(ctx, client, owner, repo, pr, user, priorReviews, printer)
			printer.StepDone("Review submitted (inline comments omitted due to 422)")
			return nil
		}
		logAPIErrorDetails(err, printer)
		return fmt.Errorf("submitting review: %w", err)
	}
	dismissStaleApprovals(ctx, client, owner, repo, pr, user, priorReviews, printer)
	printer.StepDone("Review submitted")
	return nil
}

// postFileLevelComments submits file-level review comments in their own
// COMMENT review, isolated from the main review batch. It is best-effort:
// every failure path logs and returns so the caller's main review still
// proceeds. On a 422 the comment bodies are retried inside a plain review
// body — mirroring the main review's fallback — so the findings stay
// visible on the review itself rather than only in the review comment.
func postFileLevelComments(ctx context.Context, client forge.Client, owner, repo string, pr int, commitSHA string, comments []forge.ReviewComment, printer *ui.Printer) {
	err := client.CreatePullRequestReview(ctx, owner, repo, pr, "COMMENT", "", commitSHA, comments)
	if err == nil {
		printer.StepDone(fmt.Sprintf("Posted %d file-level comment(s)", len(comments)))
		return
	}

	if is422Error(err) {
		printer.StepWarn(fmt.Sprintf("File-level comments failed with 422 (%d comment(s)), retrying without comments", len(comments)))
		logRejectedComments(comments, err, printer)

		fallbackBody := buildFallbackReviewBody("", comments)
		if retryErr := client.CreatePullRequestReview(ctx, owner, repo, pr, "COMMENT", fallbackBody, commitSHA, nil); retryErr != nil {
			logAPIErrorDetails(retryErr, printer)
			printer.StepWarn(fmt.Sprintf("File-level comments failed (%v), findings remain in review comment", retryErr))
			return
		}
		printer.StepDone("File-level comments posted in review body (comments omitted due to 422)")
		return
	}

	logAPIErrorDetails(err, printer)
	printer.StepWarn(fmt.Sprintf("File-level comments failed (%v), findings remain in review comment", err))
}

// findingsToReviewComments converts review findings with file and line
// locations into inline review comments. Findings without a file path
// or line number are omitted — they remain in the review comment body.
//
// When diffHunks is non-nil, findings referencing files outside the PR
// diff are omitted to avoid GitHub 422 errors. Findings whose file is
// in the diff but whose line falls outside any diff hunk are posted as
// file-level comments (Line=0) so they remain visible on the PR code;
// the original line number is included in the comment body since file-
// level comments have no line annotation in the UI. Files with empty hunk lists (binary files, truncated
// patches) skip line-level filtering — the file is known to be in the
// diff but hunk coverage is unavailable.
//
// Returns inline comments (with line numbers), file-level comments
// (Line=0, posted separately to avoid poisoning the review batch),
// and the count of findings dropped because their file was not in
// the diff.
func findingsToReviewComments(findings []ReviewFinding, diffHunks map[string][][2]int) (inline []forge.ReviewComment, fileLevel []forge.ReviewComment, fileFiltered int) {
	for _, f := range findings {
		if f.File == "" || f.Line <= 0 {
			continue
		}
		if diffHunks != nil {
			hunks, fileInDiff := diffHunks[f.File]
			if !fileInDiff {
				fileFiltered++
				continue
			}
			if len(hunks) > 0 && !lineInHunks(f.Line, hunks) {
				body := fmt.Sprintf("_Line %d_ · %s", f.Line, formatFindingComment(f))
				fileLevel = append(fileLevel, forge.ReviewComment{
					Path: f.File,
					Body: body,
				})
				continue
			}
		}
		inline = append(inline, forge.ReviewComment{
			Path: f.File,
			Line: f.Line,
			Body: formatFindingComment(f),
		})
	}
	return inline, fileLevel, fileFiltered
}

// formatFindingComment renders a single review finding as a Markdown
// inline comment body. A valid id is stamped first so a later fetch of
// resolved review threads can match the comment without parsing prose.
// File-level comments use this same helper, so they carry the stamp too.
func formatFindingComment(f ReviewFinding) string {
	var b strings.Builder
	if stamp := formatFindingStamp(string(f.ID)); stamp != "" {
		b.WriteString(stamp)
	}
	fmt.Fprintf(&b, "**[%s]** %s", f.Severity, f.Category)
	b.WriteString("\n\n")
	b.WriteString(strings.TrimSpace(neutralizeFindingMarkers(f.Description)))
	if f.Remediation != "" {
		b.WriteString("\n\n**Suggested fix:** ")
		b.WriteString(strings.TrimSpace(neutralizeFindingMarkers(f.Remediation)))
	}
	return b.String()
}

// is422Error reports whether err wraps a GitHub 422 Unprocessable Entity
// API error. Used to detect inline comment validation failures.
// NOTE: only matches *gh.APIError — GitLab errors won't trigger the
// 422 fallback. The GitLab client handles unpositionable findings
// internally (positioned discussion, then note fallback).
func is422Error(err error) bool {
	var apiErr *gh.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusUnprocessableEntity
	}
	return false
}

// logAPIErrorDetails logs GitHub API error details when a non-inline-comment
// 422 (or other error) occurs. This surfaces the validation error fields that
// would otherwise be lost in the wrapped error message.
func logAPIErrorDetails(err error, printer *ui.Printer) {
	var apiErr *gh.APIError
	if errors.As(err, &apiErr) {
		for _, d := range apiErr.Errors {
			printer.StepInfo(fmt.Sprintf("  API error detail: resource=%s field=%s code=%s message=%s", d.Resource, d.Field, d.Code, d.Message))
		}
	}
}

// logRejectedComments logs structured details about inline comments that
// triggered a 422 response, including GitHub's error details when available.
// This captures which specific comment caused the failure to aid debugging.
func logRejectedComments(comments []forge.ReviewComment, err error, printer *ui.Printer) {
	var apiErr *gh.APIError
	if errors.As(err, &apiErr) {
		for _, d := range apiErr.Errors {
			printer.StepInfo(fmt.Sprintf("  API error detail: resource=%s field=%s code=%s message=%s", d.Resource, d.Field, d.Code, d.Message))
		}
	}
	for _, c := range comments {
		if c.Line > 0 {
			printer.StepInfo(fmt.Sprintf("  Rejected comment: %s:%d", c.Path, c.Line))
		} else {
			printer.StepInfo(fmt.Sprintf("  Rejected comment: %s (file-level)", c.Path))
		}
	}
}

// buildFallbackReviewBody constructs a review body that embeds review
// comment content as markdown, used when GitHub rejects the comments of
// a review with a 422 error. It serves both the main review's inline
// comments and the isolated file-level review. The original review body
// (if any) is preserved as a prefix.
func buildFallbackReviewBody(originalBody string, comments []forge.ReviewComment) string {
	var b strings.Builder
	if originalBody != "" {
		b.WriteString(originalBody)
	}
	if len(comments) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n\n---\n\n")
		}
		b.WriteString("**Note:** The following review comments could not be posted on the diff (GitHub returned 422) and are included here instead:\n\n")
		for _, c := range comments {
			if c.Line > 0 {
				fmt.Fprintf(&b, "- **`%s:%d`**: %s\n", c.Path, c.Line, c.Body)
			} else {
				fmt.Fprintf(&b, "- **`%s`** (file-level): %s\n", c.Path, c.Body)
			}
		}
	}
	return b.String()
}

// parseDiffLineRanges extracts new-file line ranges from unified diff
// hunk headers. Each returned [2]int is an inclusive [start, end] range
// of lines on the right (new) side of the diff that can receive inline
// comments.
func parseDiffLineRanges(patch string) [][2]int {
	var ranges [][2]int
	for _, line := range strings.Split(patch, "\n") {
		if !strings.HasPrefix(line, "@@") {
			continue
		}
		m := hunkHeaderRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		start, _ := strconv.Atoi(m[1])
		size := 1
		if m[2] != "" {
			size, _ = strconv.Atoi(m[2])
		}
		if size == 0 {
			continue
		}
		ranges = append(ranges, [2]int{start, start + size - 1})
	}
	return ranges
}

// lineInHunks returns true if line falls within any of the given ranges.
func lineInHunks(line int, hunks [][2]int) bool {
	for _, h := range hunks {
		if line >= h[0] && line <= h[1] {
			return true
		}
	}
	return false
}

// resolvePostReviewClient creates a forge.Client for the post-review
// command. GitHub goes through newAuthenticatedGitHubClient so --token
// overrides the standard GH_TOKEN / GITHUB_TOKEN / gh auth token chain.
// GitLab delegates to newForgeClient (GITLAB_TOKEN or --token).
func resolvePostReviewClient(forgeName, token, baseURL string) (forge.Client, error) {
	if baseURL != "" {
		u, err := url.Parse(baseURL)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("invalid --base-url %q: must be a valid https URL", baseURL)
		}
		if u.Scheme != "https" {
			return nil, fmt.Errorf("--base-url must use https, got %q", baseURL)
		}
	}
	switch forgeName {
	case repos.ForgeGitLab:
		client, err := newForgeClient(repos.ForgeGitLab, token, baseURL, gl.WithNoteTarget("merge_requests"))
		if err != nil {
			if errors.Is(err, errGitLabTokenMissing) {
				return nil, fmt.Errorf("no GitLab token found: set GITLAB_TOKEN or pass --token")
			}
			return nil, err
		}
		return client, nil
	case repos.ForgeGitHub, "":
		client, err := newAuthenticatedGitHubClient(token, baseURL)
		if err != nil {
			if errors.Is(err, errGitHubTokenMissing) {
				return nil, githubTokenFlagError("--token")
			}
			return nil, err
		}
		return client, nil
	default:
		return nil, fmt.Errorf("unsupported forge %q: use %q or %q", forgeName, "github", "gitlab")
	}
}

// postApprovedFollowUpIssues is disabled pending #1137. Follow-up issues
// should only be created after the PR merges, not while it is still open.
func postApprovedFollowUpIssues(_ context.Context, _, _ string, _ int, parsed ReviewResult, printer *ui.Printer) error {
	if strings.ToLower(parsed.Action) != "approve" {
		return nil
	}
	printer.StepInfo("Review follow-up issue creation is temporarily disabled (#1137)")
	return nil
}

// dismissStaleRequestChanges dismisses all CHANGES_REQUESTED reviews
// by the authenticated user when the new verdict is softer (comment or
// approve). This ensures that stale blocking reviews do not persist
// after the bot has cleared its objections.
func dismissStaleRequestChanges(ctx context.Context, client forge.Client, owner, repo string, pr int, newEvent, user string, reviews []forge.PullRequestReview, printer *ui.Printer) {
	if newEvent == "REQUEST_CHANGES" {
		return
	}

	for _, r := range reviews {
		if r.User != user || r.State != "CHANGES_REQUESTED" {
			continue
		}
		printer.StepStart(fmt.Sprintf("Dismissing stale CHANGES_REQUESTED review %d", r.ID))
		if err := client.DismissPullRequestReview(ctx, owner, repo, pr, r.ID, "Superseded by updated review"); err != nil {
			printer.StepInfo(fmt.Sprintf("Warning: could not dismiss review %d: %v", r.ID, err))
		} else {
			printer.StepDone("Stale review dismissed")
		}
	}
}

// dismissStaleApprovals dismisses all APPROVED reviews by the authenticated
// user before a new verdict is posted. This prevents an approval for an older
// commit from remaining active when the latest verdict is comment-only or
// requests changes.
func dismissStaleApprovals(ctx context.Context, client forge.Client, owner, repo string, pr int, user string, reviews []forge.PullRequestReview, printer *ui.Printer) {
	for _, r := range reviews {
		if r.User != user || r.State != "APPROVED" {
			continue
		}
		printer.StepStart(fmt.Sprintf("Dismissing stale APPROVED review %d", r.ID))
		if err := client.DismissPullRequestReview(ctx, owner, repo, pr, r.ID, "Superseded by updated review"); err != nil {
			printer.StepInfo(fmt.Sprintf("Warning: could not dismiss review %d: %v", r.ID, err))
		} else {
			printer.StepDone("Stale approval dismissed")
		}
	}
}

// minimizeStaleReviews finds previous reviews by the given user and
// minimizes them. Called before creating a new review, so all existing
// reviews by this user are stale.
func minimizeStaleReviews(ctx context.Context, client forge.Client, user string, reviews []forge.PullRequestReview, printer *ui.Printer) {
	var stale []forge.PullRequestReview
	for _, r := range reviews {
		if r.User == user {
			stale = append(stale, r)
		}
	}

	if len(stale) == 0 {
		return
	}

	printer.StepStart(fmt.Sprintf("Minimizing %d stale review(s)", len(stale)))
	for _, r := range stale {
		if err := client.MinimizeComment(ctx, r.NodeID, "OUTDATED"); err != nil {
			if forge.IsNotSupported(err) {
				printer.StepInfo("Minimize not supported on this forge, skipping")
				return
			}
			printer.StepInfo(fmt.Sprintf("Warning: could not minimize review %s: %v", r.NodeID, err))
		}
	}
	printer.StepDone("Stale reviews minimized")
}

// sanitizeReviewResult runs the security output pipeline over all
// user-visible text fields in a ReviewResult. This catches leaked
// secrets and zero-width–obfuscated tokens before they reach the
// forge API.
func sanitizeReviewResult(r ReviewResult, printer *ui.Printer) ReviewResult {
	pipeline := security.OutputPipeline()

	// Sanitize the main body.
	if r.Body != "" {
		result := pipeline.Scan(r.Body)
		if result.Sanitized != "" {
			r.Body = result.Sanitized
			printer.StepWarn(fmt.Sprintf("Sanitized review body (%d finding(s))", len(result.Findings)))
			for _, f := range result.Findings {
				printer.StepWarn(fmt.Sprintf("  %s: %s", f.Name, f.Detail))
			}
		}
	}

	// Sanitize finding fields — severity, category, file, description, and
	// remediation are all interpolated into Markdown posted to the
	// forge (and, for File, into a structured GitLab Discussions API
	// position field via forge.ReviewComment.Path) and could carry
	// secrets from agent output.
	for i := range r.Findings {
		if r.Findings[i].Severity != "" {
			result := pipeline.Scan(r.Findings[i].Severity)
			if result.Sanitized != "" {
				r.Findings[i].Severity = result.Sanitized
			}
		}
		if r.Findings[i].Category != "" {
			result := pipeline.Scan(r.Findings[i].Category)
			if result.Sanitized != "" {
				r.Findings[i].Category = result.Sanitized
			}
		}
		if r.Findings[i].File != "" {
			result := pipeline.Scan(r.Findings[i].File)
			if result.Sanitized != "" {
				r.Findings[i].File = result.Sanitized
			}
		}
		if r.Findings[i].Description != "" {
			result := pipeline.Scan(r.Findings[i].Description)
			if result.Sanitized != "" {
				r.Findings[i].Description = result.Sanitized
			}
		}
		if r.Findings[i].Remediation != "" {
			result := pipeline.Scan(r.Findings[i].Remediation)
			if result.Sanitized != "" {
				r.Findings[i].Remediation = result.Sanitized
			}
		}
		if r.Findings[i].ID != "" {
			result := pipeline.Scan(string(r.Findings[i].ID))
			if len(result.Findings) > 0 || result.Sanitized != "" {
				r.Findings[i].ID = ""
			}
		}
	}

	return r
}

// parseReviewResult attempts to parse the body as a JSON ReviewResult.
// If parsing fails, treats the entire input as a plain-text body.
// Returns an error if the JSON is valid but the body field is empty
// (unless the action is "failure", which may omit the body).
func parseReviewResult(input string) (ReviewResult, error) {
	var result ReviewResult
	if err := json.Unmarshal([]byte(input), &result); err != nil {
		return ReviewResult{Body: input, Action: "comment"}, nil
	}
	if result.Body == "" && strings.ToLower(result.Action) != "failure" {
		return ReviewResult{}, fmt.Errorf("review result JSON has empty body field")
	}
	if result.Action == "" {
		result.Action = "comment"
	}
	return result, nil
}
