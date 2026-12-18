// Package statuscomment posts agent start/completion status comments
// on issues and pull requests via the tracker abstraction.
//
// statuscomment manages transient lifecycle markers: a start comment
// created when the agent begins, then updated or replaced on
// completion (including cancellation). GitHub and GitLab use invisible HTML
// markers; Jira stores the same bookkeeping in comment entity properties.
//
// The notification destination is dynamically determined by event
// provenance: a Jira-triggered run posts status to Jira, a
// GitHub-triggered run posts to GitHub, independently of the forge
// used for code output (branches, PRs/MRs). This event-source routing
// is implemented via tracker.Client and recorded in ADR 0093.
package statuscomment

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/marker"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// The run-ID charset the status marker validates against is the shared
// marker grammar's (marker.ValidRunID), so the status marker and the
// result markers accept the same IDs the posting doors splice in
// (#9335, #10277).

var startBodyRe = regexp.MustCompile(`🤖 (.+?) · Started (\d{1,2}:\d{2} [AP]M UTC)`)

const terminalTag = "<!-- fullsend:status:terminal -->"

// TerminationReason describes why the agent process was terminated.
type TerminationReason string

const (
	ReasonTerminated TerminationReason = "terminated"
	ReasonCancelled  TerminationReason = "cancelled"

	// ReasonSkipCommentFailed is used when the pre-script decided to skip
	// the run but no completion comment ended up recorded for it, while the
	// job otherwise completed normally (jobStatus is "success" or
	// unknown). The missing comment could mean the notifier failed to set
	// up (no post was ever attempted) or that PostCompletionWithDetail's
	// own skip-reason comment failed to post — this function can't tell
	// those apart, so the label stays outcome-neutral rather than
	// asserting a specific cause. It's semantically distinct from a hard
	// kill or job cancellation — the agent ran to completion — so it gets
	// a dedicated label rather than falling through to ReasonTerminated.
	// See PR #5736.
	ReasonSkipCommentFailed TerminationReason = "skip_comment_failed"
)

// now is overridable in tests to fix the current time for ReconcileOrphaned.
var now = time.Now

// ClientFactory returns a fresh tracker.Client. It is called before each
// API operation so the underlying token is never stale.
type ClientFactory func(ctx context.Context) (tracker.Client, error)

// RunInfo holds optional runtime/model metadata surfaced in the terminal
// status comment footer. All fields are optional — omitted fields are
// excluded from the rendered line.
type RunInfo struct {
	Runtime        string  // e.g. "claude", "pi"
	RequestedModel string  // model the harness/agent asked for
	ReportedModel  string  // model the provider actually used
	Effort         string  // e.g. "medium", "high"
	CostUSD        float64 // total cost; zero means unknown
}

// Notifier manages status comment lifecycle for a single agent run.
// The notification destination is dynamically determined by the event
// source — callers wire in the appropriate tracker.Client adapter based
// on which system originated the triggering event.
type Notifier struct {
	client        tracker.Client
	reactor       tracker.Reactor // optional; nil when the tracker does not implement Reactor
	clientFactory ClientFactory
	cfg           config.StatusNotificationConfig
	project       string
	number        int
	runURL        string
	sha           string
	marker        string

	startCommentID string
	// startReactionID is in-memory only, unlike startCommentID which can be
	// recovered by ReconcileOrphaned via tracker-specific status metadata.
	// If the process is hard-killed between PostStart and
	// PostCompletionWithDetail, this ID is lost and the start reaction is
	// never cleaned up — there is no equivalent out-of-process reconciler
	// for reactions. See ReconcileOrphaned's doc comment.
	startReactionID      int64
	triggerCommentID     string
	startTime            time.Time
	now                  func() time.Time
	warnf                func(string, ...any)
	runInfo              *RunInfo
	cancellationGuidance string
	// runID is the run's own ID, kept beyond building the status marker
	// so the preferred result marker's run-scoped form can be built from
	// it too (#10277).
	runID string
	// preferredResultMarker, when set, names the marker of the comment
	// this run's status merges into. See SetPreferredResultMarker.
	preferredResultMarker string
	// runResultMarker, when set, is the base form of the separate hidden
	// marker that names the CI run a result comment was posted under —
	// every built-in agent's "<!-- fullsend:<agent>-run:<runID> -->"
	// beside the plain marker, the review body's
	// "<!-- fullsend:review-run:<runID> -->" shape. The
	// preferred-marker claim is run-affine through it on the plain form:
	// a comment carrying another run's run marker is never this run's
	// merge target (#9335).
	runResultMarker string
}

// SetCancellationGuidance sets optional caller-provided text appended to a
// cancelled completion comment. Presentation policy belongs to the caller.
func (n *Notifier) SetCancellationGuidance(guidance string) {
	n.cancellationGuidance = guidance
}

// SetPreferredResultMarker names the marker of the comment this run's
// status merges into when the run posts several result comments after the
// start (#9335). The built-in agents whose post step posts a marked
// result set it — review, triage, prioritize — so of the comments the
// run posts, only the one carrying the agent's own result marker is the
// merge target; a run without a preferred marker keeps the first-result
// rule: the bot's first non-status comment after the start is the result.
//
// The claim is run-affine (#10277, #9335): the posting door keeps the
// plain marker byte-for-byte and carries the CI run ID in a separate
// hidden run marker beside it (a stored run-scoped form on Jira) — see
// claimsPreferredResultMarker — and this run claims only its own scoped
// form, plus the plain marker older CLIs and non-CI runs post. When no
// comment after the start carries either, nothing merges and the
// start-comment rules apply, so a run whose preferred result failed to
// post — or another run's result — never becomes this run's merge
// target.
func (n *Notifier) SetPreferredResultMarker(marker string) {
	n.preferredResultMarker = marker
}

// SetRunResultMarker names the base form of the hidden marker the posting
// door writes beside the plain result marker to carry the CI run ID
// ("<!-- fullsend:review-run:<runID> -->" for review,
// "<!-- fullsend:triage-run:<runID> -->" for triage — the base the door
// derives with tracker.RunMarkerBase). It only affects a run with a
// preferred result marker, and only comments that carry the plain form:
// the run marker's scope ties those to the run that posted them, where
// the plain marker alone cannot (#9335). A comment with no run marker —
// an older agents release, a non-CI run — keeps the legacy positional
// rule.
func (n *Notifier) SetRunResultMarker(base string) {
	n.runResultMarker = base
}

// New creates a Notifier. The runID becomes either an invisible HTML marker
// or tracker-native status metadata so concurrent runs don't collide, and
// is kept as the run's own identity for the run-affine preferred result
// claim (#10277). It panics if runID contains characters outside
// [a-zA-Z0-9_-].
//
// project identifies the issue's container: "owner/repo" for
// GitHub/GitLab, a Jira project key for Jira.
func New(client tracker.Client, cfg config.StatusNotificationConfig,
	project string, number int, runURL, sha, runID string) *Notifier {
	n := &Notifier{
		client:  client,
		cfg:     cfg,
		project: project,
		number:  number,
		runURL:  runURL,
		sha:     sha,
		marker:  mustBuildMarker(runID),
		runID:   runID,
		now:     time.Now,
		warnf:   func(string, ...any) {},
	}
	if r, ok := client.(tracker.Reactor); ok {
		n.reactor = r
	}
	return n
}

// SetWarnFunc sets a function called for non-fatal warnings (e.g. API
// errors during fail-open operations). Defaults to a no-op.
func (n *Notifier) SetWarnFunc(f func(string, ...any)) {
	n.warnf = f
}

// SetRunInfo sets optional runtime/model metadata rendered in the
// terminal status comment footer.
func (n *Notifier) SetRunInfo(info RunInfo) {
	n.runInfo = &info
}

// SetClientFactory sets a factory that mints a fresh tracker.Client before
// each API operation. When set, the static client passed to New is only
// used if the factory is nil.
func (n *Notifier) SetClientFactory(f ClientFactory) {
	n.clientFactory = f
}

// SetTriggerCommentID records the ID of the comment that triggered this
// run via a slash command. When set, start/completion reactions target
// that comment instead of the issue/PR itself — matching the behavior a
// human collaborator would expect from a reply, not a reaction to the
// whole thread. Has no effect on comments, which always post to the
// issue/PR regardless of what triggered the run.
func (n *Notifier) SetTriggerCommentID(id string) {
	n.triggerCommentID = id
}

// HasClientFactory reports whether a client factory has been configured.
func (n *Notifier) HasClientFactory() bool {
	return n.clientFactory != nil
}

// InvokeClientFactory calls the configured factory and returns the result.
// Useful for verifying factory wiring in tests without triggering API calls.
func (n *Notifier) InvokeClientFactory(ctx context.Context) (tracker.Client, error) {
	if n.clientFactory == nil {
		return nil, fmt.Errorf("no client factory configured")
	}
	return n.clientFactory(ctx)
}

// refreshClient replaces n.client with a freshly minted client when a
// factory is configured. Returns an error only if the factory itself fails.
func (n *Notifier) refreshClient(ctx context.Context) error {
	if n.clientFactory == nil {
		return nil
	}
	c, err := n.clientFactory(ctx)
	if err != nil {
		return fmt.Errorf("minting fresh client: %w", err)
	}
	n.client = c
	if r, ok := c.(tracker.Reactor); ok {
		n.reactor = r
	} else {
		n.reactor = nil
	}
	return nil
}

func commentEnabled(val string) bool {
	return val == "" || val == "enabled"
}

// reactionEnabled reports whether a reaction setting is turned on. Unlike
// commentEnabled, the empty value means disabled: reactions are an opt-in
// addition rather than a default-on behavior.
func reactionEnabled(val string) bool {
	return val == "enabled"
}

// isFailureStatus reports whether status represents a non-success outcome,
// used by the "on_failure" completion mode shared by comments and reactions.
func isFailureStatus(status string) bool {
	return status == "failure" || status == "cancelled" || status == "skipped"
}

// shouldPostCompletion reports whether a completion comment should be
// posted given the configured value and the agent outcome status.
func shouldPostCompletion(val, status string) bool {
	if val == "on_failure" {
		return isFailureStatus(status)
	}
	return commentEnabled(val)
}

// shouldPostReactionCompletion reports whether a completion reaction
// should be posted given the configured value and the agent outcome
// status. Mirrors shouldPostCompletion, but defaults to disabled.
func shouldPostReactionCompletion(val, status string) bool {
	if val == "on_failure" {
		return isFailureStatus(status)
	}
	return reactionEnabled(val)
}

// reactionForStatus maps an agent outcome status to a GitHub reaction
// content value. success gets a thumbs-up; anything else (failure,
// cancelled, skipped, or unrecognized) gets a "confused" face. Thumbs-down
// is deliberately avoided: it overloads GitHub's native up/down-vote
// convention, so a routine failure could be misread as the bot disliking
// the issue. Rocket is reserved for future use.
func reactionForStatus(status string) string {
	if status == "success" {
		return "+1"
	}
	return "confused"
}

// PostStart posts a start comment on the issue/PR.
//
// When completion is set to "on_failure", the start comment is automatically
// suppressed regardless of the start setting. Posting a start comment that
// gets deleted on success would still trigger a GitHub notification pointing
// to a deleted comment — defeating the purpose of reducing noise.
func (n *Notifier) PostStart(ctx context.Context, description string) error {
	n.startTime = n.now().UTC()

	postComment := commentEnabled(n.cfg.Comment.Start) && n.cfg.Comment.Completion != "on_failure"
	postReaction := reactionEnabled(n.cfg.Reaction.Start)

	if postComment || postReaction {
		if err := n.refreshClient(ctx); err != nil {
			if postComment {
				return err
			}
			// Only the reaction was requested; fail open — a reaction is a
			// nice-to-have signal, not something that should abort the run.
			n.warnf("failed to mint token for start reaction: %v", err)
			return nil
		}
	}

	if postComment {
		body := n.buildStartBody(description)
		comment, err := createStatusComment(ctx, n.client, n.project, n.number, tracker.Body(body), n.marker, false)
		if err != nil {
			return fmt.Errorf("posting start comment: %w", err)
		}
		n.startCommentID = comment.ID
	}

	if postReaction {
		id, err := n.addReaction(ctx, "eyes")
		if err != nil {
			// Fail open: a reaction is a nice-to-have signal, not something
			// that should abort the agent run.
			n.warnf("failed to add start reaction: %v", err)
		} else {
			n.startReactionID = id
		}
	}

	return nil
}

// addReaction adds an emoji reaction, targeting the triggering comment
// instead of the issue/PR when this run was invoked by a slash command.
// See SetTriggerCommentID.
//
// Returns (0, nil) when the tracker does not implement Reactor.
func (n *Notifier) addReaction(ctx context.Context, content string) (int64, error) {
	if n.reactor == nil {
		return 0, nil
	}
	if n.triggerCommentID != "" {
		return n.reactor.AddCommentReaction(ctx, n.project, n.number, n.triggerCommentID, content)
	}
	return n.reactor.AddIssueReaction(ctx, n.project, n.number, content)
}

// deleteReaction removes a previously added reaction, mirroring the
// comment-vs-issue targeting addReaction uses to add it.
//
// No-ops when the tracker does not implement Reactor.
func (n *Notifier) deleteReaction(ctx context.Context, reactionID int64) error {
	if n.reactor == nil {
		return nil
	}
	if n.triggerCommentID != "" {
		return n.reactor.DeleteCommentReaction(ctx, n.project, n.number, n.triggerCommentID, reactionID)
	}
	return n.reactor.DeleteIssueReaction(ctx, n.project, n.number, reactionID)
}

// PostCompletion posts or edits a completion comment with no extra
// detail. See PostCompletionWithDetail.
func (n *Notifier) PostCompletion(ctx context.Context, description, status string) error {
	return n.PostCompletionWithDetail(ctx, description, status, "")
}

// PostCompletionWithDetail posts or edits a completion comment.
// status should be "success", "failure", "cancelled", or "skipped".
//
// detail is an optional short explanation rendered after the status label
// (e.g. the pre-script's skip reason). It may come from script output, so
// it is sanitized before rendering — see sanitizeDetail.
//
// Placement follows three rules:
//  1. If the agent posted a result after the start comment (a bot-authored
//     comment that is not a status marker), that comment is rewritten to
//     carry the terminal status and the folded run details, and the start
//     comment is deleted — one comment per run (#9335). Another status
//     comment of the same bot after the start bounds the scan: the run
//     then falls to rule 2, leaving the other run's comments alone.
//     Which comment counts as the result depends on the run: a run with a
//     preferred result marker (see SetPreferredResultMarker — the review,
//     triage and prioritize runs) merges into the comment whose body claims this run's form of
//     that marker — another run's interleaved result is never chosen
//     (#10277) — and leaves its other result comments as posted; every
//     other run merges into its first non-status comment.
//  2. If no agent result was posted and the start comment is still the
//     last entry on the timeline, the start comment is updated in place.
//  3. Otherwise (other activity pushed past the start, but no agent
//     result), a new completion comment is posted so the user sees the
//     result while reading forward; the start comment is removed with it
//     (finalized in place when it cannot be removed), so no
//     non-terminal marker of the run survives for reconcile-status.
//
// The merge in rule 1 requires a start comment: a run whose start comment
// is suppressed (comment.completion: on_failure, or comment.start:
// disabled) posts its completion as a separate comment even when the
// agent posted a result.
func (n *Notifier) PostCompletionWithDetail(ctx context.Context, description, status, detail string) error {
	completionTime := n.now().UTC()

	postComment := shouldPostCompletion(n.cfg.Comment.Completion, status)
	cleanupComment := !postComment && n.startCommentID != ""
	cleanupReaction := n.startReactionID != 0
	postReaction := shouldPostReactionCompletion(n.cfg.Reaction.Completion, status)

	if postComment || cleanupComment || cleanupReaction || postReaction {
		if err := n.refreshClient(ctx); err != nil {
			if postComment {
				return err
			}
			n.warnf("failed to mint token for completion: %v", err)
			return nil
		}
	}

	if !postComment {
		// Completion comment suppressed (disabled or on_failure with success) —
		// clean up the start comment so it doesn't remain orphaned in its
		// "Started" state. Reactions have no equivalent "orphaned" risk, so
		// the swap can happen unconditionally here.
		n.postCompletionReaction(ctx, status, cleanupReaction, postReaction)
		if cleanupComment {
			if err := n.client.DeleteComment(ctx, n.project, n.number, n.startCommentID); err != nil {
				n.warnf("failed to delete start comment when completion suppressed: %v", err)
			}
		}
		return nil
	}

	body := n.buildCompletionBody(description, status, detail, completionTime)

	if n.startCommentID != "" {
		result, finalizeInPlace, startMissing, err := n.analyzeTimeline(ctx)
		if err != nil {
			n.warnf("failed to analyze timeline, updating start comment in place: %v", err)
			if err := updateStatusComment(ctx, n.client, n.project, n.number, n.startCommentID, tracker.Body(body), n.marker, true); err != nil {
				return fmt.Errorf("updating start comment with completion: %w", err)
			}
		} else if result != nil {
			// The result absorbs the status (#9335): the agent's result
			// comment becomes the run's one comment, rewritten to carry the
			// terminal status and the folded run details, and the start
			// comment is removed so the thread keeps one comment per run.
			merged := n.buildMergedResultBody(string(result.Body), description, status, detail, completionTime)
			mergeErr := updateStatusComment(ctx, n.client, n.project, n.number, result.ID, tracker.Body(merged), n.marker, true)
			if mergeErr != nil {
				n.warnf("failed to rewrite the result comment, updating start comment in place: %v", mergeErr)
			} else if err := n.client.DeleteComment(ctx, n.project, n.number, n.startCommentID); err != nil {
				// The merge succeeded, but the start comment could not be
				// removed. A start comment that is already gone is nothing
				// to clean up (#9335): the merged result stands, so failing
				// the run's status would log a failed completion for a run
				// that completed and skip the reaction swap.
				if tracker.IsNotFound(err) {
					n.warnf("start comment %s already gone after the merge: %v", n.startCommentID, err)
				} else {
					n.warnf("failed to delete start comment after merging the result into it: %v", err)
					mergeErr = err
				}
			}
			if mergeErr != nil {
				// The run did not end as one merged comment. Finalize the
				// start comment so no non-terminal marker of this run
				// remains for reconcile-status to report as interrupted.
				if err := updateStatusComment(ctx, n.client, n.project, n.number, n.startCommentID, tracker.Body(body), n.marker, true); err != nil {
					if tracker.IsNotFound(err) {
						n.warnf("start comment %s gone before its in-place finalization: %v", n.startCommentID, err)
					} else {
						return fmt.Errorf("updating start comment with completion: %w", err)
					}
				}
			}
		} else if finalizeInPlace {
			if err := updateStatusComment(ctx, n.client, n.project, n.number, n.startCommentID, tracker.Body(body), n.marker, true); err != nil {
				return fmt.Errorf("updating start comment with completion: %w", err)
			}
		} else {
			if _, err := createStatusComment(ctx, n.client, n.project, n.number, tracker.Body(body), n.marker, true); err != nil {
				return fmt.Errorf("posting completion comment: %w", err)
			}
			// Remove the start comment so no non-terminal marker of this
			// run survives for reconcile-status to report as interrupted
			// (#9335) — for every agent, not only review runs:
			// ReconcileOrphaned takes the first comment carrying the run
			// marker, which is the start comment, and would rewrite the
			// thread of a successfully completed run as interrupted. A
			// start comment that is already gone — reported missing by the
			// timeline, or answered not-found here — is nothing to clean
			// up: the completion has been posted, so failing the run's
			// status would log a failed completion for a run that
			// completed and skip the reaction swap. Otherwise, when the
			// start comment cannot be removed, finalize it in place for
			// the same no-non-terminal-marker reason.
			if !startMissing {
				if err := n.client.DeleteComment(ctx, n.project, n.number, n.startCommentID); err != nil {
					if tracker.IsNotFound(err) {
						n.warnf("start comment %s already gone before its cleanup: %v", n.startCommentID, err)
					} else {
						n.warnf("failed to delete start comment after posting a separate completion: %v", err)
						if err := updateStatusComment(ctx, n.client, n.project, n.number, n.startCommentID, tracker.Body(body), n.marker, true); err != nil {
							if tracker.IsNotFound(err) {
								n.warnf("start comment %s gone before its in-place finalization: %v", n.startCommentID, err)
							} else {
								return fmt.Errorf("updating start comment with completion: %w", err)
							}
						}
					}
				}
			}
		}
	} else {
		if _, err := createStatusComment(ctx, n.client, n.project, n.number, tracker.Body(body), n.marker, true); err != nil {
			return fmt.Errorf("posting completion comment: %w", err)
		}
	}

	// Only swap the reaction once the completion comment has been
	// successfully recorded — otherwise a transient comment API failure
	// could leave a completion reaction pointing at a run the comment
	// still shows as "Started".
	n.postCompletionReaction(ctx, status, cleanupReaction, postReaction)

	return nil
}

func visibleStatusBody(body tracker.Body, marker string) tracker.Body {
	text := strings.TrimPrefix(string(body), marker+"\n")
	text = strings.TrimPrefix(text, terminalTag+"\n")
	return tracker.Body(text)
}

func createStatusComment(ctx context.Context, client tracker.Client, project string, number int, body tracker.Body, marker string, terminal bool) (*tracker.Comment, error) {
	if statusClient, ok := client.(tracker.StatusCommentClient); ok {
		return statusClient.CreateStatusComment(ctx, project, number, visibleStatusBody(body, marker), marker, terminal)
	}
	return client.CreateComment(ctx, project, number, body)
}

func updateStatusComment(ctx context.Context, client tracker.Client, project string, number int, commentID string, body tracker.Body, marker string, terminal bool) error {
	if statusClient, ok := client.(tracker.StatusCommentClient); ok {
		return statusClient.UpdateStatusComment(ctx, project, number, commentID, visibleStatusBody(body, marker), marker, terminal)
	}
	return client.UpdateComment(ctx, project, number, commentID, body)
}

// postCompletionReaction manages the reaction lifecycle at run completion:
// the start reaction (if any) is removed — it no longer reflects the
// run's state — and, if post is true, a new reaction reflecting the
// outcome is added. Unlike comments, reactions generate no GitHub
// notification, so there's no notification-noise reason to keep the start
// reaction around across this swap. Errors are logged, not returned: a
// reaction is a nice-to-have signal, not something that should fail the
// run. Assumes the caller has already refreshed n.client if needed.
func (n *Notifier) postCompletionReaction(ctx context.Context, status string, cleanup, post bool) {
	if cleanup {
		if err := n.deleteReaction(ctx, n.startReactionID); err != nil {
			n.warnf("failed to remove start reaction: %v", err)
		}
		n.startReactionID = 0
	}
	if post {
		if _, err := n.addReaction(ctx, reactionForStatus(status)); err != nil {
			n.warnf("failed to add completion reaction: %v", err)
		}
	}
}

// analyzeTimeline lists comments and determines three things:
//   - result: the comment the run's status merges into — the bot's first
//     non-status comment after the start comment, or, for a run with a
//     preferred result marker (see SetPreferredResultMarker), the comment
//     whose body claims this run's form of that marker — or nil when
//     there is none
//   - finalizeInPlace: whether the run should finalize its start comment
//     in place — true when the start comment is the last on the timeline,
//     and also when the status-comment bound below stops the scan of a
//     positional run, since finalizing in place is the safe answer there
//     as well (no non-terminal marker of the run survives for
//     reconcile-status)
//   - startMissing: the start comment is not on the timeline at all
//     (deleted externally before this run completed), so the separate-
//     completion path has nothing to clean up (#9335)
//
// Another status comment of the same bot after the start bounds the scan
// of a positional run: the comments beyond it belong to that run, not
// this one, so result is nil and finalizeInPlace is reported true,
// routing the caller to finalize the start comment in place (no
// non-terminal marker of this run survives for reconcile-status, and
// the other run's comments are left alone). A run with a preferred
// result marker is not bounded: its result is picked by the run-affine
// claim wherever it sits on the timeline, so another same-bot status
// comment — an interleaved run's start, or a merged result finalized
// before this run completed — is skipped and the scan continues
// (#9335); the claim check is the whole authorization there, and a
// comment of another run never claims this run's scoped form. Past
// such a status comment only a result explicitly scoped to this run
// claims: a plain legacy result posted under that run's window keeps
// the positional meaning it always had (see claimsRunScopedResult).
//
// Which comments count as the bot's own is an authorization decision:
// when the client exposes a stable account ID (tracker.
// CommentAuthorIdentity, Jira), only comments authored — and, when
// edited, last edited — by that account count, and a comment with no
// account ID never does; otherwise the start comment's Author (a stable
// login on GitHub/GitLab) is compared as before.
func (n *Notifier) analyzeTimeline(ctx context.Context) (result *tracker.Comment, finalizeInPlace, startMissing bool, err error) {
	comments, err := n.client.ListComments(ctx, n.project, n.number)
	if err != nil {
		return nil, false, false, err
	}

	startIdx := -1
	for i, c := range comments {
		if c.ID == n.startCommentID {
			startIdx = i
			break
		}
	}
	if startIdx < 0 {
		n.warnf("start comment %s not found on timeline; it may have been deleted externally", n.startCommentID)
		return nil, false, true, nil
	}

	finalizeInPlace = startIdx == len(comments)-1

	botUser := comments[startIdx].Author
	// Trackers whose Comment.Author is a display name (Jira) authorize
	// the rewrite target by stable account ID instead: two accounts can
	// share a display name, and with Edit-All-Comments a foreign
	// same-display-name comment must never be selected as this run's
	// result (#9335). A comment whose account ID is missing is not the
	// bot's — there is no display-name fallback on this path.
	var selfID string
	if idc, ok := n.client.(tracker.CommentAuthorIdentity); ok {
		var err error
		selfID, err = idc.AuthenticatedAccountID(ctx)
		if err != nil {
			return nil, false, false, fmt.Errorf("resolving the authenticated account for timeline analysis: %w", err)
		}
		if selfID == "" {
			// The tracker authenticates by stable account ID but
			// resolved none without error. Falling back to
			// display-name comparison here would reopen exactly the
			// weakness this gate exists to close (two accounts
			// sharing a display name), so fail closed: the caller
			// finalizes the start comment — the bot's own — in
			// place (#9335).
			return nil, false, false, fmt.Errorf("the authenticated account resolved to an empty account ID for timeline analysis")
		}
	}
	if selfID == "" && botUser == "" {
		return nil, finalizeInPlace, false, nil
	}

	_, hasStatusProps := n.client.(tracker.StatusCommentClient)
	// Whether the scan has passed another same-bot status comment — an
	// interleaved run's start, or a merged result that run finalized
	// before this one completed. Beyond that boundary a plain legacy
	// result was posted under that run's window, so only a result
	// explicitly scoped to this run claims there (#9335).
	crossedStatus := false
	for i, c := range comments[startIdx+1:] {
		if selfID != "" {
			if c.AuthorID != selfID || (c.EditorID != "" && c.EditorID != selfID) {
				continue
			}
		} else if c.Author != botUser {
			continue
		}
		// A body-based status comment carries its run marker as the
		// body's complete first line (see bodyIsStatusComment): a live
		// marker quoted in agent text below a raw-posted result's
		// opening does not read as another run's status comment, so it
		// cannot bound this scan (#9335) — the same anchoring
		// nextwork's first-line parser applies.
		isStatus := bodyIsStatusComment(string(c.Body))
		if hasStatusProps {
			// The status identity lives in the tracker's own bookkeeping,
			// not in a live marker the body scan could find: read what the
			// listing already carried (Comment.StatusProp) instead of
			// re-listing the comments once per candidate (#9335).
			isStatus = c.StatusProp
		}
		if !isStatus {
			// The claim is the body plus the sticky marker a posting door
			// stored out of body (Comment.StoredMarker, a Jira comment
			// entity property), read from the listing already made so the
			// scan costs no per-comment call; the body half still serves
			// the legacy body-embedded markers pre-property comments carry
			// (#9335).
			claim := c.StoredMarker + "\n" + string(c.Body)
			if !n.claimsPreferredResultMarker(claim) {
				// A run with a preferred result marker posts several
				// comments (the review run: risk assessment, review,
				// open threads); only the comment claiming this run's
				// form of the marker is its result, so the others are
				// skipped and left as posted (#9335). The claim is
				// run-affine (#10277): a comment carrying another run's
				// scoped form of the marker is never this run's target,
				// however the two runs' comments interleave.
				continue
			}
			if crossedStatus && !n.claimsRunScopedResult(claim) {
				// The comment claims only through the plain form, and the
				// scan has already passed another same-bot status comment:
				// it was posted under that run's window — the way older
				// posting CLIs and non-CI runs still write results — so it
				// is not this run's. Skip it and keep scanning for a
				// result explicitly scoped to this run; with none, the
				// caller falls back to this run's own completion comment
				// and leaves the other run's comments alone (#9335).
				continue
			}
			result = &comments[startIdx+1+i]
			break
		}
		// A run with a preferred result marker picks its result by the
		// run-affine claim, not by position: another same-bot status
		// comment — an interleaved run's start, or a merged result that
		// run finalized before this one completed — does not bound the
		// scan, or a second-completing run would finalize its own start
		// in place while its own claimable result sits further down the
		// timeline (#9335). The claim check is the whole authorization
		// there: another run's comments never claim this run's scoped
		// form of the marker, so they are skipped and left alone, and
		// past the boundary only a run-scoped claim counts at all (see
		// claimsRunScopedResult).
		if n.preferredResultMarker != "" {
			crossedStatus = true
			continue
		}
		// Another status comment of the same bot bounds this run's result:
		// anything after it was posted under that run — or under a run that
		// terminated inside this window — so it is not this run's result.
		// Stop scanning and report the start comment as the placement
		// anchor: the caller finalizes the start comment in place, so no
		// non-terminal marker of this run survives for reconcile-status to
		// resurrect as a false interrupted status, and the other run's
		// comments are left alone (#9335).
		return nil, true, false, nil
	}

	return result, finalizeInPlace, false, nil
}

// claimsPreferredResultMarker reports whether claim names this run's
// preferred result marker — the comment the completion rewrites as the
// run's merged result (#9335). claim is the candidate comment's body on
// GitHub/GitLab, or the sticky marker a posting door stored on it as a
// comment entity property on Jira (see stickyMarkerOf), so the same
// rules read both. The claim is run-affine (#10277, #9335):
//
//   - A run-scoped form of the marker ("<!-- fullsend:review-agent:<id> -->",
//     "<!-- fullsend:triage-agent:<id> -->") is decided by its scope: only
//     this run's ID claims, so another run's interleaved result is never
//     chosen as this run's target, however the two runs' comments
//     interleave.
//   - The plain marker keeps the legacy positional rule for comments older
//     CLIs and non-CI runs posted — unless the separate run marker
//     (SetRunResultMarker, the "<!-- fullsend:<agent>-run:<id> -->" beside
//     the plain marker that every posting door writes — the review body's
//     "<!-- fullsend:review-run:<id> -->" shape)
//     ties the comment to another run, in which case it is not this run's
//     either. Once the scan has passed another same-bot status comment
//     the plain form no longer claims at all: see claimsRunScopedResult.
//   - A comment carrying neither form of the marker does not claim at all,
//     so another agent's result sharing the bot identity is left as posted.
//
// A run with no preferred marker claims every non-status comment as
// before, except one a run-scoped form of a built-in agent's result
// marker ties to another run (#9335): without that refusal an agent whose
// marker the runner cannot name (a custom agent) would rewrite a built-in
// agent's interleaved result.
func (n *Notifier) claimsPreferredResultMarker(claim string) bool {
	if n.preferredResultMarker == "" {
		return !tracker.ForeignRunScope(claim, n.runID)
	}
	if scope, scoped := tracker.RunScopeIn(claim, n.preferredResultMarker); scoped {
		return scope == n.runID
	}
	if !strings.Contains(claim, n.preferredResultMarker) {
		return false
	}
	if n.runResultMarker != "" {
		if scope, scoped := tracker.RunScopeIn(claim, n.runResultMarker); scoped {
			return scope == n.runID
		}
	}
	return true
}

// claimsRunScopedResult reports whether claim names a result explicitly
// scoped to this run: a run-scoped form of the preferred result marker,
// or a run-scoped form of the separate run marker (SetRunResultMarker)
// beside a plain one. Past another same-bot status comment this is the
// only claim that counts (#9335): a plain legacy result posted under
// that run's window keeps the positional meaning it always had, so the
// scan skips it and the completing run falls back to its own completion
// comment instead of rewriting another run's result.
func (n *Notifier) claimsRunScopedResult(claim string) bool {
	if n.preferredResultMarker == "" {
		return false
	}
	if scope, scoped := tracker.RunScopeIn(claim, n.preferredResultMarker); scoped {
		return scope == n.runID
	}
	if n.runResultMarker != "" {
		if scope, scoped := tracker.RunScopeIn(claim, n.runResultMarker); scoped {
			return scope == n.runID
		}
	}
	return false
}

func (n *Notifier) buildStartBody(description string) string {
	var b strings.Builder
	b.WriteString(n.marker)
	b.WriteString("\n")
	fmt.Fprintf(&b, "🤖 %s · Started %s", description, formatTime(n.startTime))

	line2 := n.buildSecondLine()
	if line2 != "" {
		b.WriteString("\n\n")
		b.WriteString(line2)
	}
	return b.String()
}

func (n *Notifier) buildCompletionBody(description, status, detail string, completionTime time.Time) string {
	var b strings.Builder
	b.WriteString(n.marker)
	b.WriteString("\n")
	b.WriteString(terminalTag)
	b.WriteString("\n")
	b.WriteString(n.buildStatusHeader(description, status, detail, completionTime))

	line2 := n.buildSecondLine()
	if line2 != "" {
		b.WriteString("\n\n")
		b.WriteString(line2)
	}

	if footer := BuildRunInfoFooter(n.runInfo); footer != "" {
		b.WriteString("\n\n")
		b.WriteString(footer)
	}
	if status == "cancelled" && n.cancellationGuidance != "" {
		b.WriteString("\n\n")
		b.WriteString(n.cancellationGuidance)
	}
	return b.String()
}

// buildStatusHeader renders the one-line terminal status header shared by
// the completion comment and the merged result comment.
func (n *Notifier) buildStatusHeader(description, status, detail string, completionTime time.Time) string {
	statusLabel := statusEmoji(status) + " " + capitalize(status)
	if d := sanitizeDetail(detail); d != "" {
		statusLabel += " (" + d + ")"
	}
	return fmt.Sprintf("🤖 Finished %s · %s · Started %s · Completed %s",
		description, statusLabel, formatTime(n.startTime), formatTime(completionTime))
}

// buildMergedResultBody renders the run's one comment when the agent's
// result absorbs the status (#9335): the terminal status header, the
// agent's result body as posted, and the run details folded into a
// <details> section so the outcome and the result stay visible. The result
// body is kept verbatim — including its own hidden markers, which other
// agents and later runs look for.
func (n *Notifier) buildMergedResultBody(resultBody, description, status, detail string, completionTime time.Time) string {
	var b strings.Builder
	b.WriteString(n.marker)
	b.WriteString("\n")
	b.WriteString(terminalTag)
	b.WriteString("\n")
	b.WriteString(n.buildStatusHeader(description, status, detail, completionTime))

	if resultBody = strings.TrimSpace(resultBody); resultBody != "" {
		b.WriteString("\n\n")
		b.WriteString(resultBody)
		if fence, open := openCodeFence(resultBody); open {
			// The result ends inside an unclosed code fence (e.g. the
			// posting command truncated a fenced block on a byte
			// boundary): close it here so the runner-owned sections
			// below render outside the fence instead of being swallowed
			// into it (#9335). The closer carries the opening fence's
			// indentation: a column-0 closer cannot close a fence
			// inside a list item — it would end the list and open a
			// new top-level fence that swallows these sections anyway.
			b.WriteString("\n")
			b.WriteString(strings.Repeat(" ", fence.indent))
			b.WriteString(strings.Repeat(string(fence.char), fence.length))
		}
	}

	if section := n.buildRunDetailsSection(); section != "" {
		b.WriteString("\n\n")
		b.WriteString(section)
	}
	if status == "cancelled" && n.cancellationGuidance != "" {
		b.WriteString("\n\n")
		b.WriteString(n.cancellationGuidance)
	}
	return b.String()
}

// codeFence describes the code fence a Markdown body ends inside of.
type codeFence struct {
	char   byte // '`' or '~'
	length int  // delimiter length of the opening fence
	indent int  // leading spaces of the opening fence's line
}

// openCodeFence reports whether body ends inside an unclosed fenced code
// block, returning the opening fence so the caller can close it with a
// delimiter of the same character, at least the same length and the same
// indentation (CommonMark's closing-fence rules; an indent-matched closer
// is what closes a fence inside a list item). Fences follow CommonMark:
// up to three spaces of indentation beyond the container they sit in,
// three or more backticks or tildes; a backtick fence's info string
// cannot contain a backtick; a closing fence uses the same character, at
// least the opening length, and nothing after it.
//
// The scan is container-aware for list items, the only containers these
// result bodies use: a fence opened inside a list item ends when a later
// non-blank line dedents below the item's content column (CommonMark has
// no lazy continuation inside fenced code, so the line ends the item and
// its fence), and the scan then continues with that line, so a delimiter
// further down that opens a new top-level fence is still found and
// closed. Known shortcuts: blockquotes (a line beginning with '>') are
// not tracked, a list marker followed by a tab is not recognized, and a
// dedented plain-text line is taken to end its list item unless it can
// be a lazy paragraph continuation — these result bodies use none of
// them.
func openCodeFence(body string) (f codeFence, open bool) {
	// Content columns of the open list items, outermost first; the
	// innermost is the container a fence opened on this line sits in.
	var containers []int
	fenceCol := 0 // content column of the container the open fence sits in
	inFence := false
	afterBlank := false
	canLazy := false // a dedented plain line may continue the item's paragraph
	for _, line := range strings.Split(body, "\n") {
		indent := 0
		for indent < len(line) && line[indent] == ' ' {
			indent++
		}
		if strings.TrimSpace(line) == "" {
			// A blank line leaves containers and fences open; the next
			// non-blank line decides whether they ended.
			afterBlank = true
			continue
		}
		content := line[indent:]
		char, n := fenceDelimiter(content)
		opener := n >= 3 && !(char == '`' && strings.Contains(content[n:], "`"))
		marker := listMarkerLen(content)
		if inFence {
			if indent < fenceCol {
				// The line dedents below the list item the fence sits
				// in: the item — and with it the fence — has ended, and
				// fenced code has no lazy continuation to keep it
				// alive. Continue the scan with this line so a fence
				// it opens is still found.
				inFence = false
				canLazy = false
			} else {
				// A closing fence: the same delimiter character, at
				// least the opening length, nothing after it, and at
				// most three spaces of indentation beyond the
				// container.
				if indent-fenceCol <= 3 && char == f.char && n >= f.length &&
					strings.TrimSpace(content[n:]) == "" {
					inFence = false
					canLazy = false
				}
				afterBlank = false
				continue
			}
		}
		// A list marker or a fence opener ends every item it dedents
		// below, and so does any non-blank line after a blank one;
		// plain text only ends them when it cannot be a lazy
		// continuation of the item's paragraph.
		if marker > 0 || opener || afterBlank || !canLazy {
			for len(containers) > 0 && indent < containers[len(containers)-1] {
				containers = containers[:len(containers)-1]
			}
		}
		col := 0
		if len(containers) > 0 {
			col = containers[len(containers)-1]
		}
		if marker > 0 {
			spaces := spacesAfterMarker(content[marker:])
			contentCol := indent + marker + spaces
			containers = append(containers, contentCol)
			canLazy = true
			afterBlank = false
			// The item's own content can open a fence ("- ```go"):
			// test it as a standalone line at the content column, so
			// the fence it opens is tracked and closed by the item's
			// closing delimiter instead of being read as one.
			item := content[marker+spaces:]
			c, n := fenceDelimiter(item)
			if n >= 3 && !(c == '`' && strings.Contains(item[n:], "`")) {
				inFence = true
				fenceCol = contentCol
				f = codeFence{char: c, length: n, indent: contentCol}
				canLazy = false
			}
			continue
		}
		if opener && indent-col <= 3 {
			inFence = true
			fenceCol = col
			f = codeFence{char: char, length: n, indent: indent}
			canLazy = false
			afterBlank = false
			continue
		}
		canLazy = true
		afterBlank = false
	}
	return f, inFence
}

// listMarkerLen reports the length of the list marker opening content —
// '-', '+' or '*' followed by a space, or one to nine digits followed by
// '.' or ')' and a space (CommonMark) — 0 when content does not open
// with one.
func listMarkerLen(content string) int {
	if content == "" {
		return 0
	}
	switch content[0] {
	case '-', '+', '*':
		if len(content) > 1 && content[1] == ' ' {
			return 1
		}
		return 0
	}
	digits := 0
	for digits < len(content) && digits < 9 && content[digits] >= '0' && content[digits] <= '9' {
		digits++
	}
	if digits > 0 && digits+1 < len(content) &&
		(content[digits] == '.' || content[digits] == ')') && content[digits+1] == ' ' {
		return digits + 1
	}
	return 0
}

// spacesAfterMarker counts the spaces following a list marker, at least
// one and at most four: the content column of the list item the marker
// opens, where the item's content (and any fence inside it) begins.
func spacesAfterMarker(rest string) int {
	n := 0
	for n < len(rest) && rest[n] == ' ' {
		n++
	}
	if n < 1 {
		return 1
	}
	if n > 4 {
		return 4
	}
	return n
}

// fenceDelimiter reports the fenced-code delimiter opening content: the
// character ('`' or '~') and its run length, 0 when content does not
// open with one.
func fenceDelimiter(content string) (byte, int) {
	if content == "" {
		return 0, 0
	}
	char := content[0]
	if char != '`' && char != '~' {
		return 0, 0
	}
	n := 0
	for n < len(content) && content[n] == char {
		n++
	}
	return char, n
}

// buildRunDetailsSection folds the run details the status comment reported
// — commit, workflow run link, runtime, model, effort, cost — into a
// collapsed <details> section. Returns an empty string when there is
// nothing to report, so no empty section is left behind.
func (n *Notifier) buildRunDetailsSection() string {
	var lines []string
	if line2 := n.buildSecondLine(); line2 != "" {
		lines = append(lines, line2)
	}
	if footer := BuildRunInfoFooter(n.runInfo); footer != "" {
		lines = append(lines, footer)
	}
	if len(lines) == 0 {
		return ""
	}
	return "<details>\n<summary>Run details</summary>\n\n" + strings.Join(lines, "\n") + "\n\n</details>"
}

// BuildRunInfoFooter renders the optional runtime/model/effort/cost line
// for the terminal status comment. Unknown fields are omitted.
func BuildRunInfoFooter(info *RunInfo) string {
	if info == nil {
		return ""
	}
	var parts []string
	if info.Runtime != "" {
		parts = append(parts, "Runtime: "+info.Runtime)
	}
	if info.RequestedModel != "" {
		if info.ReportedModel != "" && info.ReportedModel != info.RequestedModel {
			parts = append(parts, fmt.Sprintf("Model: %s → %s", info.RequestedModel, info.ReportedModel))
		} else {
			parts = append(parts, "Model: "+info.RequestedModel)
		}
	} else if info.ReportedModel != "" {
		parts = append(parts, "Model: "+info.ReportedModel)
	}
	if info.Effort != "" {
		parts = append(parts, "Effort: "+info.Effort)
	}
	if info.CostUSD > 0 {
		parts = append(parts, fmt.Sprintf("Cost: $%.2f", info.CostUSD))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " · ")
}

func (n *Notifier) buildSecondLine() string {
	var parts []string
	if short := shortSHA(n.sha); short != "" {
		parts = append(parts, fmt.Sprintf("Commit: `%s`", short))
	}
	if n.runURL != "" && isSafeURL(n.runURL) {
		parts = append(parts, fmt.Sprintf("[View workflow run →](%s)", n.runURL))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " · ")
}

func isSafeURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.Scheme != "https" {
		return false
	}
	if strings.ContainsAny(raw, ")]\n\r") {
		return false
	}
	return true
}

func isHexOnly(s string) bool {
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return len(s) > 0
}

func shortSHA(sha string) string {
	if !isHexOnly(sha) {
		return ""
	}
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func formatTime(t time.Time) string {
	return t.Format("3:04 PM UTC")
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// maxDetailLen caps the rendered status detail so a verbose script cannot
// turn the one-line status comment into a wall of text.
const maxDetailLen = 200

// sanitizeDetail makes a status detail safe to embed in the completion
// comment. The detail can originate in script output (the pre-script skip
// reason), which may in turn carry forge-sourced text, so it must not be
// able to break out of the single status line, forge an HTML comment
// marker (the `fullsend:agent-status` / `fullsend:status:terminal` tags
// that ReconcileOrphaned depends on), or inject raw HTML.
func sanitizeDetail(detail string) string {
	if detail == "" {
		return ""
	}

	var b strings.Builder
	lastSpace := false
	for _, r := range detail {
		switch {
		case r < 0x20 || r == 0x7f:
			// Control characters — including the newlines that would let a
			// reason escape the status line — collapse to a single space.
			if !lastSpace {
				b.WriteRune(' ')
				lastSpace = true
			}
		case r == ' ':
			if !lastSpace {
				b.WriteRune(' ')
				lastSpace = true
			}
		case r == '<':
			// Blocks `<!--`, so a reason cannot forge a status marker, and
			// blocks raw HTML generally. GitHub renders the entity as `<`.
			b.WriteString("&lt;")
			lastSpace = false
		case r == '[':
			// Blocks `[text](url)`, so a reason cannot render a link whose
			// visible text lies about its destination — the same concern
			// isSafeURL guards for the run URL on the line below. Bare
			// URLs still autolink under GFM, but those display their real
			// target.
			b.WriteString("&#91;")
			lastSpace = false
		default:
			b.WriteRune(r)
			lastSpace = false
		}
	}

	out := strings.TrimSpace(b.String())
	if runes := []rune(out); len(runes) > maxDetailLen {
		out = strings.TrimSpace(string(runes[:maxDetailLen])) + "…"
	}
	return out
}

func buildMarker(runID string) (string, error) {
	if !marker.ValidRunID(runID) {
		return "", fmt.Errorf("invalid run ID %q: must match [a-zA-Z0-9_-]+", runID)
	}
	return statusMarkerOpener + runID + marker.Closer, nil
}

func mustBuildMarker(runID string) string {
	m, err := buildMarker(runID)
	if err != nil {
		panic(err)
	}
	return m
}

func statusEmoji(status string) string {
	switch status {
	case "success":
		return "✅"
	case "failure":
		return "❌"
	case "skipped":
		return "⏭️"
	default:
		return "⚠️"
	}
}

// ReconcileOptions controls optional reconciliation behavior.
type ReconcileOptions struct {
	// CancellationGuidance is appended to a cancelled status comment.
	CancellationGuidance string
}

// ReconcileOrphaned finds and finalizes a status comment that was left in
// "Started" state because the process was hard-killed (SIGKILL, OOM, etc.)
// before the deferred PostCompletion call could run.
//
// It searches for the comments matching the run's status metadata and
// resolves the run's state within that group (#9335): the marker can sit
// on more than one comment of the run — a merged result made terminal
// beside a start comment a hard kill interrupted before its cleanup.
// Jira uses comment properties; GitHub and GitLab use the
// fullsend:agent-status and fullsend:status:terminal HTML markers,
// anchored the way nextwork's parser reads them: a body-based match
// requires the exact run marker as the body's complete first line, and
// the terminal tag is read only inside the runner-owned opening before
// the first blank line, so agent text quoting live markers below a
// result's opening can supply neither a terminal record nor a deletion
// target. When
// any matching comment is terminal the run reached its end: a
// non-terminal match older than the newest terminal record is a stale
// start — the cleanup the killed completion was about to do — and is
// deleted, while a non-terminal match newer than it (a workflow re-run
// keeps its run ID, so a start posted after the earlier attempt's
// terminal record belongs to the killed re-run) is finalized as
// "Interrupted" in place so that attempt keeps its record. When no
// match is terminal, the first match is a start
// still waiting for its completion: it is updated to "Interrupted" and
// recorded as terminal.
//
// completionMode is the configured comment.completion value ("enabled",
// "on_failure", or "disabled"). It changes what an absent marker means:
//
//   - "on_failure": no start comment marker is ever created, so an absent
//     marker doesn't by itself indicate a problem. It may mean the process
//     was hard-killed before PostCompletion could run. See PR #5736.
//   - "" or "enabled" (the default): a status comment should exist for
//     every run that reached the harness, win or lose. An absent marker
//     here means the process crashed before it could post anything at
//     all (e.g. during environment validation) — a blind spot where
//     maintainers can't tell "no review was triggered" from "review was
//     attempted and failed silently." See #3635.
//   - "disabled": an explicit opt-out of all status comments. An absent
//     marker is never synthesized in this mode, regardless of outcome.
//
// jobStatus is the GitHub Actions job status (e.g., "success", "failure",
// "cancelled"). Synthesis is skipped when jobStatus is "success" or
// empty — "success" means the run completed normally, and empty means the
// job outcome is unknown (e.g., --job-status was omitted). wasSkipped
// overrides this for "on_failure" mode only: it's true when the pre-script
// itself decided to skip the run, which means jobStatus can be "success"
// even though no completion comment ended up recorded for it (its error is
// only logged, not propagated to the job's exit code). See PR #5736.
//
// agentDescription is used as the heading for a synthesized "Interrupted"
// comment (e.g. "Code" for the code agent), so operators can tell which
// agent failed when multiple agents run against the same issue/PR.
// options.CancellationGuidance is appended to cancelled comments when set;
// it has no effect on other outcomes.
//
// This function is designed to be called from an out-of-process cleanup
// mechanism (e.g., a GitHub Actions post-job step) that runs even when the
// fullsend process is killed. It does not require a Notifier instance since
// the process that created it is gone.
//
// Known limitation: this does not reconcile an orphaned start reaction
// (see Notifier.startReactionID). Comments carry recoverable status metadata;
// reactions have no equivalent identity that survives the process, so a
// hard-killed run can leave a stray 👀 reaction behind indefinitely.
//
// Returns an error if runID contains characters outside [a-zA-Z0-9_-],
// or if the authenticated account the client posts as cannot be
// resolved or resolves to an empty identity: reconciliation fails
// closed before any comment is trusted, rewritten or deleted (see
// authenticatedMatches).
func ReconcileOrphaned(ctx context.Context, client tracker.Client, project string, number int, runID, runURL, sha string, reason TerminationReason, completionMode, jobStatus string, wasSkipped bool, agentDescription string, options ReconcileOptions) error {
	marker, err := buildMarker(runID)
	if err != nil {
		return fmt.Errorf("building marker: %w", err)
	}

	var matches []tracker.StatusCommentMatch
	if statusClient, ok := client.(tracker.StatusCommentClient); ok {
		matches, err = statusClient.FindStatusComments(ctx, project, number, marker)
		if err != nil {
			return fmt.Errorf("finding status comments: %w", err)
		}
	} else {
		comments, listErr := client.ListComments(ctx, project, number)
		if listErr != nil {
			return fmt.Errorf("listing comments: %w", listErr)
		}
		for i := range comments {
			body := string(comments[i].Body)
			// A body-based status comment carries the run's exact
			// marker as its complete first line, and its terminal tag
			// is read only inside the runner-owned opening before the
			// first blank line (see bodyCarriesRunMarker and
			// terminalInRunnerOpening): agent text quoting both below a
			// raw-posted result's opening is not the run's
			// bookkeeping, so an injected quote can supply neither a
			// terminal record nor a deletion target (#9335) — the same
			// anchoring nextwork's first-line parser and the Jira
			// property leg apply.
			if !bodyCarriesRunMarker(body, marker) {
				continue
			}
			matches = append(matches, tracker.StatusCommentMatch{
				Comment:  comments[i],
				Terminal: terminalInRunnerOpening(body),
			})
		}
	}

	if len(matches) > 0 {
		// Authenticate every match before acting on it (#9335): the run
		// marker is public text anyone can quote or forge, so only
		// comments authored — and, when edited, last edited — by the
		// account this client posts as can supply a terminal record or
		// be deleted as a stale start. A human comment quoting the
		// marker beside the terminal tag is not the run's bookkeeping:
		// it is ignored, so a crashed run is still reported as
		// interrupted and no one else's comment is deleted.
		authed, err := authenticatedMatches(ctx, client, matches)
		if err != nil {
			return err
		}
		matches = authed
	}
	if len(matches) > 0 {
		// Resolve the run's state within its own comments (#9335),
		// never on the first match alone: whichever of the run's
		// comments appears first, a terminal match means the run reached
		// its end and no match is an interruption to report. The
		// non-terminal matches are stale starts from a kill between the
		// terminal write and its cleanup; delete them — the cleanup the
		// killed completion was about to do — where one already gone is
		// nothing to clean up. A start newer than every terminal record
		// is not stale: a workflow re-run keeps its run ID, so both
		// attempts share one marker, and a start posted after the
		// earlier attempt's terminal record belongs to the killed re-run
		// — finalize it as interrupted in place so the attempt keeps its
		// record.
		terminal := false
		var terminalAt time.Time
		for _, m := range matches {
			if m.Terminal {
				terminal = true
				if t := parseCommentTime(m.Comment.CreatedAt); t.After(terminalAt) {
					terminalAt = t
				}
			}
		}
		if terminal {
			for _, m := range matches {
				if m.Terminal {
					continue
				}
				if startAt := parseCommentTime(m.Comment.CreatedAt); !startAt.IsZero() && startAt.After(terminalAt) {
					desc, startTimeStr := parseStartBody(string(m.Comment.Body))
					body := buildInterruptedBody(marker, runURL, sha, desc, startTimeStr, now().UTC(), reason, options.CancellationGuidance)
					if err := updateStatusComment(ctx, client, project, number, m.Comment.ID, tracker.Body(body), marker, true); err != nil {
						return fmt.Errorf("finalizing the re-run attempt's start comment %s: %w", m.Comment.ID, err)
					}
					continue
				}
				if err := client.DeleteComment(ctx, project, number, m.Comment.ID); err != nil && !tracker.IsNotFound(err) {
					return fmt.Errorf("deleting stale start comment %s: %w", m.Comment.ID, err)
				}
			}
			return nil
		}
		// Still in "Started" state — finalize the first match.
		matched := matches[0].Comment
		desc, startTimeStr := parseStartBody(string(matched.Body))
		endTime := now().UTC()
		body := buildInterruptedBody(marker, runURL, sha, desc, startTimeStr, endTime, reason, options.CancellationGuidance)
		if err := updateStatusComment(ctx, client, project, number, matched.ID, tracker.Body(body), marker, true); err != nil {
			return fmt.Errorf("updating orphaned comment: %w", err)
		}
		return nil
	}

	// No matching comment found. Whether that's cause for synthesizing an
	// "Interrupted" comment depends on completionMode — see the doc
	// comment above for the three cases. "disabled" is excluded from both
	// branches below: the user opted out of all status comments, so an
	// absent marker is never treated as a problem there.
	jobFailed := jobStatus != "" && jobStatus != "success"
	shouldSynthesize := false
	synthReason := reason
	switch {
	case completionMode == "on_failure" && (wasSkipped || jobFailed):
		shouldSynthesize = true
		// wasSkipped with no other failure/cancellation signal means the
		// agent ran fine — no completion comment ended up recorded for
		// it. That's not a hard kill or cancellation, so label it
		// distinctly rather than defaulting to ReasonTerminated. If
		// jobStatus does show failure/cancellation, the passed-in reason
		// already reflects that real outcome, so leave it alone.
		if wasSkipped && !jobFailed {
			synthReason = ReasonSkipCommentFailed
		}
	case commentEnabled(completionMode) && jobFailed:
		// Default/"enabled" completion mode: a marker should always exist
		// for a run that reached the harness. Its absence alongside a
		// failed or cancelled job means the process crashed before it
		// could post anything at all. See #3635.
		shouldSynthesize = true
	}

	if shouldSynthesize {
		endTime := now().UTC()
		body := buildInterruptedBody(marker, runURL, sha, agentDescription, "", endTime, synthReason, options.CancellationGuidance)
		if _, err := createStatusComment(ctx, client, project, number, tracker.Body(body), marker, true); err != nil {
			return fmt.Errorf("creating synthesized interrupted comment: %w", err)
		}
	}

	return nil
}

// authenticatedLoginResolver is the optional capability of a tracker
// whose Comment.Author is a stable login (GitHub, GitLab): the login
// this client posts as. It is the login counterpart of
// tracker.CommentAuthorIdentity; reconciliation checks the account-ID
// capability first, so a tracker exposing both is read by account ID.
type authenticatedLoginResolver interface {
	AuthenticatedUser(ctx context.Context) (string, error)
}

// authenticatedMatches filters matches down to the comments authored by
// the account this client posts as (#9335): the run marker is public
// text anyone can quote or forge, so a comment anyone wrote can carry
// it, and reconciliation must never let a human comment supply a
// terminal record or become a deletion target. The identity is resolved
// the way timeline analysis resolves it: the stable account ID where
// the tracker exposes one (Jira — a missing account ID is not the
// account's, and a foreign last editor disqualifies the comment the
// same way), else the authenticated login. A tracker that cannot name
// the authenticated account, or one that resolves none, fails closed:
// the error stops reconciliation before anything is trusted, rewritten
// or deleted.
func authenticatedMatches(ctx context.Context, client tracker.Client, matches []tracker.StatusCommentMatch) ([]tracker.StatusCommentMatch, error) {
	var selfID, selfLogin string
	if idc, ok := client.(tracker.CommentAuthorIdentity); ok {
		id, err := idc.AuthenticatedAccountID(ctx)
		if err != nil {
			return nil, fmt.Errorf("resolving the authenticated account for reconciliation: %w", err)
		}
		if id == "" {
			return nil, fmt.Errorf("the authenticated account resolved to an empty account ID for reconciliation")
		}
		selfID = id
	} else if uc, ok := client.(authenticatedLoginResolver); ok {
		login, err := uc.AuthenticatedUser(ctx)
		if err != nil {
			return nil, fmt.Errorf("resolving the authenticated user for reconciliation: %w", err)
		}
		if login == "" {
			return nil, fmt.Errorf("the authenticated user resolved to an empty login for reconciliation")
		}
		selfLogin = login
	} else {
		return nil, fmt.Errorf("the tracker cannot name the authenticated account for reconciliation")
	}
	authed := make([]tracker.StatusCommentMatch, 0, len(matches))
	for _, m := range matches {
		if selfID != "" {
			if m.Comment.AuthorID != selfID || (m.Comment.EditorID != "" && m.Comment.EditorID != selfID) {
				continue
			}
		} else if m.Comment.Author != selfLogin {
			continue
		}
		authed = append(authed, m)
	}
	return authed, nil
}

// parseCommentTime parses a comment's CreatedAt, returning the zero
// time when it is empty or unparseable: an unreadable time never counts
// as newer than anything, so a comparison against it keeps the behavior
// a comment with no time always had. The layouts are the shared
// parser's (tracker.ParseForgeTimestamp) — the one copy of the
// two-layout parser for GitHub/GitLab RFC 3339 and Jira's
// millisecond-offset form this package used to carry beside tracker and
// jirapoll (#9335).
func parseCommentTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := tracker.ParseForgeTimestamp(s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// parseStartBody extracts the description and start time from an existing
// start comment body. Returns empty strings if the pattern is not found.
func parseStartBody(body string) (description, startTime string) {
	m := startBodyRe.FindStringSubmatch(body)
	if len(m) < 3 {
		return "", ""
	}
	return m[1], m[2]
}

// buildInterruptedBody constructs the comment body for an orphaned status
// comment that was interrupted by a hard process kill or job cancellation.
func buildInterruptedBody(marker, runURL, sha, description, startTimeStr string, endTime time.Time, reason TerminationReason, cancellationGuidance string) string {
	statusLabel, heading := reasonLabel(reason, description)

	var b strings.Builder
	b.WriteString(marker)
	b.WriteString("\n")
	b.WriteString(terminalTag)
	b.WriteString("\n")
	fmt.Fprintf(&b, "🤖 %s · %s", heading, statusLabel)
	if startTimeStr != "" {
		fmt.Fprintf(&b, " · Started %s", startTimeStr)
	}
	fmt.Fprintf(&b, " · Ended %s", formatTime(endTime))

	var parts []string
	if short := shortSHA(sha); short != "" {
		parts = append(parts, fmt.Sprintf("Commit: `%s`", short))
	}
	if runURL != "" && isSafeURL(runURL) {
		parts = append(parts, fmt.Sprintf("[View workflow run →](%s)", runURL))
	}
	if len(parts) > 0 {
		b.WriteString("\n\n")
		b.WriteString(strings.Join(parts, " · "))
	}
	if reason == ReasonCancelled && cancellationGuidance != "" {
		b.WriteString("\n\n")
		b.WriteString(cancellationGuidance)
	}
	return b.String()
}

func reasonLabel(reason TerminationReason, description string) (statusLabel, heading string) {
	switch reason {
	case ReasonCancelled:
		statusLabel = "⚠️ Cancelled"
		if description != "" {
			heading = description
		} else {
			heading = "Agent run cancelled"
		}
	case ReasonSkipCommentFailed:
		statusLabel = "⏭️ Skipped (no completion comment)"
		if description != "" {
			heading = description
		} else {
			heading = "Agent run skipped"
		}
	default:
		statusLabel = "❌ Terminated"
		if description != "" {
			heading = description
		} else {
			heading = "Agent run interrupted"
		}
	}
	return statusLabel, heading
}
