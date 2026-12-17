package poll

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/fullsend-ai/fullsend/internal/dispatch"
	"github.com/fullsend-ai/fullsend/internal/forge"
)

// Agent-run retry (#2711). The poller treats an event as handled once its
// agent pipeline is created. A job that then fails before its script runs
// (for example in a custom executor's prepare step) has nothing in the job
// that could report or recover, so the poller tracks the pipelines it
// creates and, on later cycles:
//
//   - detects a pipeline whose job failed before its script ran
//     (classifyPipelineJobs; a job whose script ran keeps the in-job
//     handling and is never retried here);
//   - re-dispatches the same stage with the same signed dispatch variables,
//     through the same route as the original dispatch, at most
//     maxAgentRunRetries times per stage, target and commit SHA, waiting
//     agentRunRetryBackoff between attempts;
//   - posts a marked note on the merge request or issue each time, saying
//     whether a retry is scheduled or the retries are used up;
//   - stops retrying once the attempt is no longer current (a retry ran, the
//     merge request got a new push, the target was closed or merged, or a
//     newer dispatch of the same stage happened).
//
// The decision helpers below are pure and storage-independent; poll state
// stores the records (see encodeAgentRuns) only as a stopgap until the
// operation journals of ADR 0165 (#9253) cover dispatch recovery.

const (
	// maxAgentRunRetries bounds automatic re-dispatches per stage, target and
	// commit SHA.
	maxAgentRunRetries = 2
	// agentRunRetention is how long a record is kept after its latest
	// dispatch. Resolved records stay as small tombstones (no variables) for
	// the same window, so a stale concurrent writer cannot revive them and a
	// new dispatch at the same SHA still sees the retries already spent.
	agentRunRetention = 24 * time.Hour
	// agentRunCommandGrace is how long after a dispatch a /fs-<stage> note
	// must appear to count as a newer dispatch. It absorbs clock skew
	// between the poller and GitLab, so the note that triggered the
	// dispatch itself is never mistaken for a newer one.
	agentRunCommandGrace = time.Minute
	// agentRunClaimTimeout is how long a retry claim (see claimAgentRunRetry)
	// is honoured. A claim older than this is an interrupted dispatch: the
	// poller that made it died or lost its connection, so whether it created
	// the pipeline is unknown (see recoverAgentRunClaim).
	agentRunClaimTimeout = 5 * time.Minute
	// agentRunKeyPrefix marks failed_keys_{fast,full} entries carrying an
	// agent-run record on the wire, for the same reason as pendingKeyPrefix:
	// an older poller round-trips unknown failed-key entries (count 1, inside
	// the retry-budget range every writer's prune keeps) and re-signs them.
	agentRunKeyPrefix = "fullsend-agent-run:"
	// agentNotStartedMarkerOpener opens the hidden marker of the poller's
	// "agent did not start" note. The full marker names the stage, SHA,
	// pipeline and attempt, so a note is posted once per failed pipeline and
	// the notes on a target show the retry count.
	agentNotStartedMarkerOpener = "<!-- fullsend:agent-not-started:"
	// agentStatusMarkerOpener opens the run-status note marker the job
	// script's fullsend run posts ("<!-- fullsend:agent-status:<run-id> -->",
	// with CI_PIPELINE_ID as the run ID on GitLab). Keep in sync with
	// tracker.StatusMarkerOpener; it is copied rather than imported to keep
	// internal/poll's dependencies small.
	agentStatusMarkerOpener = "<!-- fullsend:agent-status:"
)

// agentRunRetryBackoff is the wait before each automatic retry: index i is
// the wait before retry i+1.
var agentRunRetryBackoff = [maxAgentRunRetries]time.Duration{10 * time.Minute, 30 * time.Minute}

// jobNotStartedFailureReasons are the GitLab job failure reasons that mean
// the job script did not run: the runner or executor failed while preparing
// the job (a failed custom executor prepare step reports
// runner_system_failure), or a prerequisite of the job failed.
var jobNotStartedFailureReasons = map[string]bool{
	"runner_system_failure": true,
	"unmet_prerequisites":   true,
	"scheduler_failure":     true,
}

// agentRunRecord tracks one dispatched agent run: a stage on a merge request
// or issue at a commit SHA, with the pipeline of its latest attempt.
type agentRunRecord struct {
	Stage string `json:"stage"`
	IID   int    `json:"iid"`
	MR    bool   `json:"mr,omitempty"`
	// SHA is the merge request head the run was dispatched for; empty for an
	// issue, or when the head was unknown.
	SHA         string `json:"sha,omitempty"`
	PipelineID  int64  `json:"pipeline_id"`
	PipelineURL string `json:"pipeline_url,omitempty"`
	// Attempt counts the automatic retries spent: 0 for the original
	// dispatch, 1 and 2 for the retries.
	Attempt int `json:"attempt,omitempty"`
	// DispatchedAt is the Unix second of the latest dispatch.
	DispatchedAt int64 `json:"dispatched_at"`
	// RetryAt, when non-zero, is the Unix second from which the next retry
	// is due: the latest pipeline was found not to have started.
	RetryAt int64 `json:"retry_at,omitempty"`
	// ClaimedAt, when non-zero, is the Unix second a poller claimed the due
	// retry in persisted state, before it creates the retry pipeline (see
	// claimAgentRunRetry). Only the claimant dispatches; a claim that is
	// never completed is recovered by recoverAgentRunClaim.
	ClaimedAt int64 `json:"claimed_at,omitempty"`
	// Done marks a resolved record: the run started, retries are used up,
	// or the attempt was superseded. Nothing more is done for it.
	Done bool `json:"done,omitempty"`
	// NotePending marks a record whose "agent did not start" note for the
	// pipeline it names (see agentNotStartedMarker) has not been posted yet:
	// posting it failed. Later cycles try again, also for a Done record, so
	// the final "retries are used up" note is not lost to one failed request.
	NotePending bool `json:"note_pending,omitempty"`
	// Variables are the signed dispatch variables a retry re-sends. They
	// are dropped once the record is done.
	Variables map[string]string `json:"variables,omitempty"`
	// BotTriggered marks a run a bot started (for the fix stage, the review
	// bot's changes-requested marker) rather than a human's /fs-<stage>
	// command. A retry of a bot-triggered fix honours the fix kill switch.
	BotTriggered bool `json:"bot,omitempty"`
	// AutomaticReview distinguishes MR opens and pushes from explicit
	// requests. Older records have no origin, so keep their retry behavior.
	AutomaticReview bool `json:"automatic_review,omitempty"`
}

// target is the record's resource key, as resourceKey builds it.
func (r agentRunRecord) target() string {
	if r.MR {
		return fmt.Sprintf("mr-%d", r.IID)
	}
	return fmt.Sprintf("issue-%d", r.IID)
}

// key identifies the record: one live record per stage and target, so a
// newer dispatch of the same stage replaces (supersedes) the older one.
func (r agentRunRecord) key() string {
	return r.Stage + ":" + r.target()
}

// ref names the target in logs and notes ("!12" or "#3").
func (r agentRunRecord) ref() string {
	if r.MR {
		return fmt.Sprintf("!%d", r.IID)
	}
	return fmt.Sprintf("#%d", r.IID)
}

// finished returns r resolved: no retry pending, variables dropped, and no
// note owed (a resolved record needs no announcement).
func (r agentRunRecord) finished() agentRunRecord {
	r.Done = true
	r.RetryAt = 0
	r.NotePending = false
	r.Variables = nil
	return r
}

// progress orders the states of one attempt: in flight, retry scheduled,
// retry claimed, done. A state still owing its note ranks just below the same state with
// the note delivered, so a stale copy never revives a delivered note.
func (r agentRunRecord) progress() int {
	n := 0
	switch {
	case r.Done:
		n = 4
	case r.ClaimedAt != 0:
		n = 3
	case r.RetryAt != 0:
		n = 2
	}
	if r.NotePending {
		n--
	}
	return n
}

// newerAgentRun reports whether cand is a later state of the record than
// cur: a later dispatch, a later attempt, or a later state of the same
// attempt. Concurrent writers merge records with it, so a stale copy never
// replaces a resolved or re-dispatched one.
//
// A different pipeline is a different generation, whatever the other fields
// say, and the higher pipeline ID (GitLab assigns them in increasing order,
// retries included) is the later one. The dispatch time is the poller's local
// clock stamped after the API response, with one-second resolution: a delayed
// response or a skewed clock can give an older pipeline the later time, and a
// dispatch for a new SHA starts over at attempt 0. So the pipeline ID is
// compared first. Dispatch time, attempt, and progress only order states of
// the same pipeline.
func newerAgentRun(cur, cand agentRunRecord) bool {
	if cand.PipelineID != cur.PipelineID {
		return cand.PipelineID > cur.PipelineID
	}
	if cand.DispatchedAt != cur.DispatchedAt {
		return cand.DispatchedAt > cur.DispatchedAt
	}
	if cand.Attempt != cur.Attempt {
		return cand.Attempt > cur.Attempt
	}
	return cand.progress() > cur.progress()
}

// carryAgentRunRetries returns cand with its Attempt raised to the retries cur
// already spent at the same commit SHA, counting a retry cur has claimed but
// not yet recorded as spent. A writer that loaded its state before a retry
// ran (a webhook dispatch, for one) holds a stale Attempt; without this its
// newer record would win the merge and hand the stage a fresh retry budget.
func carryAgentRunRetries(cur, cand agentRunRecord) agentRunRecord {
	if cur.SHA != cand.SHA {
		return cand
	}
	spent := cur.Attempt
	if cur.ClaimedAt != 0 && !cur.Done {
		spent++
	}
	if spent > cand.Attempt {
		cand.Attempt = spent
	}
	return cand
}

// mergeAgentRuns applies add onto existing (newer state wins per key; see
// newerAgentRun, and the retries spent in the record it replaces are kept; see
// carryAgentRunRetries) and drops records whose latest dispatch is older than
// agentRunRetention at now. It returns nil when no record remains.
func mergeAgentRuns(existing, add map[string]agentRunRecord, now time.Time) map[string]agentRunRecord {
	merged := make(map[string]agentRunRecord, len(existing)+len(add))
	for k, r := range existing {
		merged[k] = r
	}
	for k, r := range add {
		cur, ok := merged[k]
		switch {
		case !ok:
			merged[k] = r
		case newerAgentRun(cur, r):
			merged[k] = carryAgentRunRetries(cur, r)
		}
	}
	cutoff := now.Add(-agentRunRetention).Unix()
	for k, r := range merged {
		if r.DispatchedAt < cutoff {
			delete(merged, k)
		}
	}
	if len(merged) == 0 {
		return nil
	}
	return merged
}

// inheritAgentRunRetries returns fresh with each record's Attempt raised to
// the retries a known record for the same stage and target already spent at
// the same commit SHA, so a new dispatch does not reset the per-SHA cap.
func inheritAgentRunRetries(known, fresh map[string]agentRunRecord) map[string]agentRunRecord {
	if len(fresh) == 0 {
		return nil
	}
	out := make(map[string]agentRunRecord, len(fresh))
	for k, r := range fresh {
		if prev, ok := known[k]; ok && prev.SHA == r.SHA && prev.Attempt > r.Attempt {
			r.Attempt = prev.Attempt
		}
		out[k] = r
	}
	return out
}

// agentRunOutcome is what a dispatched agent pipeline's jobs show.
type agentRunOutcome int

const (
	// agentRunInFlight: a job has not finished yet (or none is listed).
	agentRunInFlight agentRunOutcome = iota
	// agentRunNotStarted: a job failed before its script ran, and no job
	// ran its script and failed.
	agentRunNotStarted
	// agentRunCompleted: every job finished, and no job failed before its
	// script ran or a job ran its script and failed (in-job handling).
	agentRunCompleted
)

// jobNeverStarted reports whether a failed job's script did not run: its
// failure reason is a preparation failure, or no runner ever started it.
func jobNeverStarted(j PipelineJob) bool {
	return jobNotStartedFailureReasons[j.FailureReason] || j.StartedAt == nil
}

// classifyPipelineJobs classifies an agent pipeline from its jobs.
func classifyPipelineJobs(jobs []PipelineJob) agentRunOutcome {
	if len(jobs) == 0 {
		return agentRunInFlight
	}
	notStarted := false
	for _, j := range jobs {
		switch j.Status {
		case "success", "canceled", "skipped", "manual":
		case "failed":
			if !jobNeverStarted(j) {
				return agentRunCompleted
			}
			notStarted = true
		default:
			return agentRunInFlight
		}
	}
	if notStarted {
		return agentRunNotStarted
	}
	return agentRunCompleted
}

// agentRunTarget is the merge request or issue state a not-started decision
// reads.
type agentRunTarget struct {
	State string // "opened", "closed", "merged", or "missing" when not found
	SHA   string // merge request head; empty for an issue
	// Labels are the merge request's labels; empty for an issue.
	Labels []string
	Notes  []Note
}

// agentRunScriptRan reports whether a run-status note for pipelineID exists:
// the job script posted it, so the agent started whatever the job's failure
// reason says. The marker is plain note text any commenter can write, so a
// note counts only when fromAgent confirms its author is an agent identity.
func agentRunScriptRan(notes []Note, pipelineID int64, fromAgent func(Note) (bool, error)) (bool, error) {
	marker := fmt.Sprintf("%s%d -->", agentStatusMarkerOpener, pipelineID)
	for _, n := range notes {
		if !strings.Contains(n.Body, marker) {
			continue
		}
		ok, err := fromAgent(n)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

// isStageCommand reports whether body is the slash command cmd (for example
// "/fs-fix"), alone or followed by whitespace and an instruction. A longer
// command sharing the prefix ("/fs-fix-stop") does not match.
func isStageCommand(body, cmd string) bool {
	rest, ok := strings.CutPrefix(strings.TrimSpace(body), cmd)
	if !ok {
		return false
	}
	if rest == "" {
		return true
	}
	r, _ := utf8.DecodeRuneInString(rest)
	return unicode.IsSpace(r)
}

// agentRunSuperseded returns why r's attempt is no longer current, or "" if
// it still is: the target is no longer open, the merge request has a new
// head, a stop label suppresses this automatic run, or someone other
// than the poller posted a newer /fs-<stage> command
// (dispatched by the other poll mode or the webhook driver, which keep
// their own records). A command counts only when authorized confirms its
// author may run the stage, as routing would, so a commenter whose command
// routing rejects cannot cancel a retry. A lookup error is returned.
func agentRunSuperseded(r agentRunRecord, t agentRunTarget, botUserID int, authorized func(Note) (bool, error)) (string, error) {
	kind := "issue"
	if r.MR {
		kind = "merge request"
	}
	if t.State != "opened" {
		return fmt.Sprintf("the %s is %s", kind, t.State), nil
	}
	if r.MR && r.SHA != "" && t.SHA != "" && t.SHA != r.SHA {
		return "the merge request has a new head commit", nil
	}
	// Retry dispatch bypasses the router. An MR can be paused while
	// the original pipeline is waiting for a runner or during backoff.
	if r.AutomaticReview && slices.Contains(t.Labels, dispatch.ReviewPauseLabel) {
		return "the " + dispatch.ReviewPauseLabel + " label is set", nil
	}
	// The router checks both stop spellings before a bot-triggered fix
	// dispatch. Retries skip the router, so check both spellings here.
	// Human /fs-fix commands remain exempt.
	if r.Stage == fixStage && r.BotTriggered {
		for _, stop := range []string{dispatch.NoFixLabel, dispatch.LegacyNoFixLabel} {
			if slices.Contains(t.Labels, stop) {
				return "the " + stop + " label is set", nil
			}
		}
	}
	cmd := "/fs-" + r.Stage
	after := time.Unix(r.DispatchedAt, 0).Add(agentRunCommandGrace)
	for _, n := range t.Notes {
		if botUserID != 0 && n.Author.ID == botUserID {
			continue
		}
		if !n.CreatedAt.After(after) || !isStageCommand(n.Body, cmd) {
			continue
		}
		ok, err := authorized(n)
		if err != nil {
			return "", err
		}
		if ok {
			return fmt.Sprintf("a newer %s command was posted", cmd), nil
		}
	}
	return "", nil
}

// scheduleAgentRunRetry returns r after its latest pipeline was found not to
// have started: a retry scheduled after the next backoff, or, with the
// retries used up, the record resolved.
func scheduleAgentRunRetry(r agentRunRecord, now time.Time) agentRunRecord {
	if r.Attempt >= maxAgentRunRetries {
		return r.finished()
	}
	r.RetryAt = now.Add(agentRunRetryBackoff[r.Attempt]).Unix()
	return r
}

// agentNotStartedMarker is the hidden marker of the note for r's latest
// pipeline.
func agentNotStartedMarker(r agentRunRecord) string {
	return fmt.Sprintf("%sstage=%s;sha=%s;pipeline=%d;attempt=%d -->", agentNotStartedMarkerOpener, r.Stage, r.SHA, r.PipelineID, r.Attempt)
}

// agentNotStartedNote is the note posted when r's latest pipeline did not
// start; next is the record after scheduleAgentRunRetry (Done when the
// retries are used up).
func agentNotStartedNote(r, next agentRunRecord, pipelineURL string) string {
	var b strings.Builder
	b.WriteString(agentNotStartedMarker(r))
	fmt.Fprintf(&b, "\nThe **%s** agent did not start: its [pipeline](%s) failed before the job script ran "+
		"(for example, while the runner prepared the job), so no agent ran and no run status was posted.", r.Stage, pipelineURL)
	if next.Done {
		fmt.Fprintf(&b, " The automatic retries are used up (%d of %d), so no more are scheduled. "+
			"To run the agent again, comment `/fs-%s`.", r.Attempt, maxAgentRunRetries, r.Stage)
	} else {
		fmt.Fprintf(&b, " Automatic retry %d of %d is scheduled in about %d minutes.", r.Attempt+1, maxAgentRunRetries, int(agentRunRetryBackoff[r.Attempt].Minutes()))
	}
	return b.String()
}

// clock returns the poller's current time (p.now in tests).
func (p *Poller) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// recordAgentRun records an agent pipeline dispatch() just created, for the
// retry check of later cycles. Callers persist p.newAgentRuns with the
// cycle's state (see agentRunDeltas).
func (p *Poller) recordAgentRun(stage string, event RoutableEvent, ne *dispatch.NormalizedEvent, pipelineID int64, webURL string, variables map[string]string) {
	if pipelineID == 0 || event.IID == 0 {
		return
	}
	r := agentRunRecord{
		Stage:        stage,
		IID:          event.IID,
		MR:           strings.HasPrefix(event.Type, "mr_"),
		PipelineID:   pipelineID,
		PipelineURL:  webURL,
		DispatchedAt: p.clock().Unix(),
		Variables:    maps.Clone(variables),
		BotTriggered: p.isBotEvent(event),
		AutomaticReview: stage == "review" && event.Type == "mr_event" &&
			(event.Action == "opened" || event.Action == "synchronized"),
	}
	if r.MR {
		r.SHA = event.HeadSHA
		if ne != nil && ne.State.ChangeProposal != nil && ne.State.ChangeProposal.HeadSHA != "" {
			r.SHA = ne.State.ChangeProposal.HeadSHA
		}
	}
	if p.newAgentRuns == nil {
		p.newAgentRuns = make(map[string]agentRunRecord)
	}
	p.newAgentRuns[r.key()] = r
}

// agentRunDeltas returns the agent-run records to persist this cycle: the
// pipelines dispatched since the last call (inheriting retries already spent
// at the same SHA) and, when reconcile is set, the records of earlier
// dispatches that reconcileAgentRuns changed. known is the mode's records
// as loaded. The errors are re-dispatches that failed.
func (p *Poller) agentRunDeltas(ctx context.Context, known map[string]agentRunRecord, reconcile bool) (map[string]agentRunRecord, []error) {
	fresh := inheritAgentRunRetries(known, p.newAgentRuns)
	p.newAgentRuns = nil
	if !reconcile {
		return fresh, nil
	}
	runs := make(map[string]agentRunRecord, len(known)+len(fresh))
	maps.Copy(runs, known)
	maps.Copy(runs, fresh)
	changed, errs := p.reconcileAgentRuns(ctx, runs, fresh)
	if len(changed) > 0 && fresh == nil {
		fresh = make(map[string]agentRunRecord, len(changed))
	}
	maps.Copy(fresh, changed)
	return fresh, errs
}

// reconcileAgentRuns acts on every live record not dispatched this cycle
// (skip): a due retry is re-dispatched unless superseded, and a finished
// pipeline is classified. It returns the records it changed. Lookup
// failures are logged and retried next cycle; the returned errors are
// re-dispatches that failed.
func (p *Poller) reconcileAgentRuns(ctx context.Context, runs, skip map[string]agentRunRecord) (map[string]agentRunRecord, []error) {
	keys := make([]string, 0, len(runs))
	for k := range runs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	now := p.clock()
	changed := make(map[string]agentRunRecord)
	var errs []error
	for _, k := range keys {
		r := runs[k]
		if _, fresh := skip[k]; fresh {
			continue
		}
		// Post a note an earlier cycle failed to post, even for a resolved
		// record, before anything else changes the pipeline the note names.
		if r.NotePending {
			if upd, ok := p.deliverAgentRunNote(ctx, r); ok {
				r = upd
				changed[k] = r
			}
		}
		if r.Done {
			continue
		}
		if r.ClaimedAt != 0 {
			// Another poller holds the claim, or it was interrupted.
			if upd, ok := recoverAgentRunClaim(r, now); ok {
				changed[k] = upd
			}
			continue
		}
		var next agentRunRecord
		var ok bool
		if r.RetryAt != 0 {
			if now.Unix() < r.RetryAt {
				continue
			}
			var err error
			next, ok, err = p.retryAgentRun(ctx, r, now)
			if err != nil {
				errs = append(errs, err)
			}
		} else {
			next, ok = p.checkAgentRun(ctx, r, now)
		}
		if ok {
			changed[k] = next
		}
	}
	return changed, errs
}

// retryAgentRun re-dispatches r's stage with its signed variables, unless
// the attempt was superseded. It reports whether r changed.
func (p *Poller) retryAgentRun(ctx context.Context, r agentRunRecord, now time.Time) (agentRunRecord, bool, error) {
	// The retry replaces the pipeline the record names, and the note owed for
	// that pipeline is keyed to it, so a redispatch would drop the note for good
	// (if the replacement then succeeds, nothing else reports the failure).
	// Hold the retry until the note is delivered; reconcileAgentRuns tries
	// again each cycle.
	if r.NotePending {
		log.Printf("  → holding the retry of %s on %s: the agent-not-started note for pipeline %d is not posted yet", r.Stage, r.ref(), r.PipelineID)
		return r, false, nil
	}
	t, err := p.loadAgentRunTarget(ctx, r)
	if err != nil {
		log.Printf("  ⚠ could not check %s on %s before its retry, trying again next cycle: %v", r.Stage, r.ref(), err)
		return r, false, nil
	}
	reason, err := agentRunSuperseded(r, t, p.botUserID, p.commandAuthorizer(ctx, r.Stage))
	if err != nil {
		log.Printf("  ⚠ could not check %s commands on %s before its retry, trying again next cycle: %v", r.Stage, r.ref(), err)
		return r, false, nil
	}
	if reason != "" {
		log.Printf("  → not retrying %s on %s: %s", r.Stage, r.ref(), reason)
		return r.finished(), true, nil
	}
	if len(r.Variables) == 0 {
		return r.finished(), true, nil
	}
	// The pipeline may have recovered during the backoff (for example, the
	// failed job was retried by hand): look again before starting another.
	ran, err := agentRunScriptRan(t.Notes, r.PipelineID, p.agentNoteChecker(ctx))
	if err != nil {
		log.Printf("  ⚠ could not check the run status of pipeline %d (%s on %s) before its retry, trying again next cycle: %v", r.PipelineID, r.Stage, r.ref(), err)
		return r, false, nil
	}
	if ran {
		log.Printf("  → not retrying %s on %s: the job script ran", r.Stage, r.ref())
		return r.finished(), true, nil
	}
	jobs, err := p.client.ListPipelineJobs(ctx, p.owner, p.repo, r.PipelineID)
	if err != nil {
		log.Printf("  ⚠ could not list jobs of pipeline %d (%s on %s) before its retry, trying again next cycle: %v", r.PipelineID, r.Stage, r.ref(), err)
		return r, false, nil
	}
	switch classifyPipelineJobs(jobs) {
	case agentRunInFlight:
		log.Printf("  → holding the retry of %s on %s: pipeline %d has a job running again", r.Stage, r.ref(), r.PipelineID)
		return r, false, nil
	case agentRunCompleted:
		log.Printf("  → not retrying %s on %s: pipeline %d recovered", r.Stage, r.ref(), r.PipelineID)
		return r.finished(), true, nil
	}
	// Claim the retry in persisted state before creating the pipeline, so of
	// several pollers that reach this due retry only one dispatches, and none
	// does once a newer record (a webhook dispatch, another poller's retry)
	// replaced the one this cycle loaded.
	claimed, err := p.claimAgentRunRetry(ctx, r, now)
	if err != nil {
		log.Printf("  ⚠ could not claim the retry of %s on %s, trying again next cycle: %v", r.Stage, r.ref(), err)
		return r, false, nil
	}
	if !claimed {
		log.Printf("  → not retrying %s on %s: the retry was claimed or the record changed since this cycle loaded it", r.Stage, r.ref())
		return r, false, nil
	}
	id, webURL, err := p.createAgentPipeline(ctx, p.owner, p.repo, r.Stage, r.target(), r.Variables)
	if err != nil {
		retryErr := fmt.Errorf("retry %d of %d for %s on %s: %w", r.Attempt+1, maxAgentRunRetries, r.Stage, r.ref(), err)
		if !forge.IsDefinitiveRejection(err) {
			// An ambiguous failure (a timeout, a dropped connection, a 5xx or
			// an undecodable response) does not show that GitLab created
			// nothing: the pipeline may exist and be untracked. Keep the claim
			// so it expires as a spent retry, which keeps the cap a hard bound
			// instead of retrying the same attempt again next cycle.
			log.Printf("  ⚠ the outcome of the retry of %s on %s is unknown; keeping the claim, which expires in %s and then counts as a spent retry", r.Stage, r.ref(), agentRunClaimTimeout)
			return r, false, retryErr
		}
		// GitLab refused the request, so nothing was dispatched: hand the
		// retry back so it stays due.
		if relErr := p.releaseAgentRunClaim(ctx, r, now); relErr != nil {
			log.Printf("  ⚠ could not release the retry claim of %s on %s; it expires in %s: %v", r.Stage, r.ref(), agentRunClaimTimeout, relErr)
		}
		return r, false, retryErr
	}
	log.Printf("  → %s (%s, %s retry %d of %d)", webURL, r.ref(), r.Stage, r.Attempt+1, maxAgentRunRetries)
	r.Attempt++
	r.PipelineID = id
	r.PipelineURL = webURL
	r.RetryAt = 0
	r.ClaimedAt = 0
	// No note is owed here: retryAgentRun holds the retry while one is.
	r.DispatchedAt = now.Unix()
	return r, true, nil
}

// claimAgentRunRetry marks r's due retry as claimed in persisted state, with a
// compare-and-swap against the record as persisted right now. It reports
// whether this poller holds the claim: false when the persisted record is no
// longer r (another poller claimed or ran the retry, a newer dispatch replaced
// it, or it was resolved). Only the claimant may create the retry pipeline.
func (p *Poller) claimAgentRunRetry(ctx context.Context, r agentRunRecord, now time.Time) (bool, error) {
	claimed := r
	claimed.ClaimedAt = now.Unix()
	return p.swapAgentRun(ctx, r.key(), func(cur agentRunRecord) bool {
		return !cur.Done && cur.ClaimedAt == 0 && cur.RetryAt != 0 &&
			cur.PipelineID == r.PipelineID && cur.Attempt == r.Attempt && cur.DispatchedAt == r.DispatchedAt
	}, claimed)
}

// releaseAgentRunClaim returns the claim made by claimAgentRunRetry to the
// retry-due record r, after the retry pipeline could not be created. A claim
// since replaced or recovered is left alone.
func (p *Poller) releaseAgentRunClaim(ctx context.Context, r agentRunRecord, now time.Time) error {
	_, err := p.swapAgentRun(ctx, r.key(), func(cur agentRunRecord) bool {
		return !cur.Done && cur.ClaimedAt == now.Unix() &&
			cur.PipelineID == r.PipelineID && cur.Attempt == r.Attempt && cur.DispatchedAt == r.DispatchedAt
	}, r)
	return err
}

// recoverAgentRunClaim resolves a retry claim whose claimant did not finish.
// Until agentRunClaimTimeout passes the claim stands (r is unchanged, ok is
// false). After that it is unknown whether the claimant created the pipeline,
// so the retry counts as spent, which keeps the per-stage cap a hard bound: a
// record with retries left is due again at once, and one without is resolved
// and owes its "retries are used up" note.
func recoverAgentRunClaim(r agentRunRecord, now time.Time) (agentRunRecord, bool) {
	if now.Unix()-r.ClaimedAt < int64(agentRunClaimTimeout.Seconds()) {
		return r, false
	}
	log.Printf("  ⚠ the retry claim on %s for %s expired without a pipeline being recorded; counting the retry as spent", r.ref(), r.Stage)
	r.ClaimedAt = 0
	r.Attempt++
	if r.Attempt >= maxAgentRunRetries {
		r = r.finished()
		r.NotePending = true
		return r, true
	}
	r.RetryAt = now.Unix()
	return r, true
}

// swapAgentRun replaces the persisted record for key with repl when matches
// accepts the record as persisted now, committing with the poll-state CAS
// (retried on a concurrent write, which re-evaluates matches against the
// newer document). It reports whether the swap was committed.
func (p *Poller) swapAgentRun(ctx context.Context, key string, matches func(agentRunRecord) bool, repl agentRunRecord) (bool, error) {
	if p.opts.DispatchSecret == "" {
		return false, errDispatchSecretUnset
	}
	branch := p.stateBranch()
	var lastErr error
	for attempt := 1; attempt <= maxPollStateCASAttempts; attempt++ {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		default:
		}
		expectedSHA, err := p.client.GetBranchRef(ctx, p.owner, p.repo, branch)
		if err != nil {
			if !forge.IsNotFound(err) {
				return false, err
			}
			expectedSHA = ""
		}
		ref := branch
		if expectedSHA != "" {
			ref = expectedSHA
		}
		state, err := p.loadPollStateAtRef(ctx, p.owner, p.repo, ref)
		if err != nil {
			return false, err
		}
		cur, ok := p.modeAgentRuns(state)[key]
		if !ok || !matches(cur) {
			return false, nil
		}
		runs := maps.Clone(p.modeAgentRuns(state))
		runs[key] = repl
		p.setModeAgentRuns(&state, runs)
		err = p.commitPollState(ctx, p.owner, p.repo, state, expectedSHA)
		if err == nil {
			return true, nil
		}
		if !forge.IsNonFastForward(err) {
			return false, err
		}
		lastErr = err
	}
	return false, fmt.Errorf("%w after %d attempts: %w", errPollStateCASExhausted, maxPollStateCASAttempts, lastErr)
}

// checkAgentRun classifies r's latest pipeline. A pipeline whose job did not
// start schedules a retry (or exhausts the retries) and posts a note, unless
// the job script did run or the attempt was superseded. It reports whether r
// changed.
func (p *Poller) checkAgentRun(ctx context.Context, r agentRunRecord, now time.Time) (agentRunRecord, bool) {
	jobs, err := p.client.ListPipelineJobs(ctx, p.owner, p.repo, r.PipelineID)
	if err != nil {
		log.Printf("  ⚠ could not list jobs of pipeline %d (%s on %s), checking again next cycle: %v", r.PipelineID, r.Stage, r.ref(), err)
		return r, false
	}
	switch classifyPipelineJobs(jobs) {
	case agentRunInFlight:
		return r, false
	case agentRunCompleted:
		return r.finished(), true
	}
	t, err := p.loadAgentRunTarget(ctx, r)
	if err != nil {
		log.Printf("  ⚠ pipeline %d (%s on %s) failed before its job script ran, but the %s could not be read; checking again next cycle: %v", r.PipelineID, r.Stage, r.ref(), r.target(), err)
		return r, false
	}
	ran, err := agentRunScriptRan(t.Notes, r.PipelineID, p.agentNoteChecker(ctx))
	if err != nil {
		log.Printf("  ⚠ pipeline %d (%s on %s) failed before its job script ran, but its run status could not be verified; checking again next cycle: %v", r.PipelineID, r.Stage, r.ref(), err)
		return r, false
	}
	if ran {
		return r.finished(), true
	}
	reason, err := agentRunSuperseded(r, t, p.botUserID, p.commandAuthorizer(ctx, r.Stage))
	if err != nil {
		log.Printf("  ⚠ pipeline %d (%s on %s) failed before its job script ran, but its %s commands could not be checked; checking again next cycle: %v", r.PipelineID, r.Stage, r.ref(), r.Stage, err)
		return r, false
	}
	if reason != "" {
		log.Printf("  → pipeline %d (%s on %s) failed before its job script ran; not retrying: %s", r.PipelineID, r.Stage, r.ref(), reason)
		return r.finished(), true
	}
	next := scheduleAgentRunRetry(r, now)
	if next.Done {
		log.Printf("  ⚠ pipeline %d (%s on %s) failed before its job script ran; automatic retries are used up", r.PipelineID, r.Stage, r.ref())
	} else {
		log.Printf("  ⚠ pipeline %d (%s on %s) failed before its job script ran; retry %d of %d scheduled", r.PipelineID, r.Stage, r.ref(), next.Attempt+1, maxAgentRunRetries)
	}
	// A note that could not be posted stays owed on the record, so a later
	// cycle posts it (the marker keeps that idempotent).
	next.NotePending = !p.noteAgentNotStarted(ctx, r, next, t.Notes)
	return next, true
}

// deliverAgentRunNote posts the note r still owes for its latest failed
// pipeline. It reports whether r changed: the note was posted (or already
// there), or the target is no longer open and needs none.
func (p *Poller) deliverAgentRunNote(ctx context.Context, r agentRunRecord) (agentRunRecord, bool) {
	t, err := p.loadAgentRunTarget(ctx, r)
	if err != nil {
		log.Printf("  ⚠ could not read %s to post the agent-not-started note, trying again next cycle: %v", r.ref(), err)
		return r, false
	}
	if t.State == "opened" {
		next := r
		next.Done = r.Attempt >= maxAgentRunRetries
		if !p.noteAgentNotStarted(ctx, r, next, t.Notes) {
			return r, false
		}
	}
	r.NotePending = false
	return r, true
}

// agentNoteChecker returns the check agentRunScriptRan applies to a note
// carrying a run-status marker: the author must be an agent identity (the
// poller's own or the Analyst, or any user GitLab flags as a bot), not an
// ordinary user who typed the marker. A username pattern such as the project
// access token bot's is not authentication: anyone can register a matching
// username, so such an author goes through the authoritative bot lookup.
func (p *Poller) agentNoteChecker(ctx context.Context) func(Note) (bool, error) {
	return func(n Note) (bool, error) {
		a := n.Author
		if a.Bot || (p.botUserID != 0 && a.ID == p.botUserID) || p.isAnalystAuthor(a.ID) {
			return true, nil
		}
		if a.ID == 0 {
			return false, nil
		}
		return p.client.GetUserBot(ctx, a.ID)
	}
}

// commandAuthorizer returns the check agentRunSuperseded applies to a
// newer /fs-<stage> note: its author must hold the role routing requires
// for the stage (triage for the observation stages triage and review, write
// for the others), so a command routing would reject never counts as a
// newer dispatch. The issue-author exception routing grants for observation
// stages is not mirrored; at worst a retry then runs next to that dispatch.
func (p *Poller) commandAuthorizer(ctx context.Context, stage string) func(Note) (bool, error) {
	minRole := "write"
	if stage == "triage" || stage == "review" {
		minRole = "triage"
	}
	return func(n Note) (bool, error) {
		role, err := p.resolveActorRole(ctx, n.Author.ID)
		if err != nil {
			return false, err
		}
		return dispatch.HasRole(role, minRole), nil
	}
}

// loadAgentRunTarget reads r's merge request or issue and its notes. A
// target that no longer exists reads as State "missing", not an error.
func (p *Poller) loadAgentRunTarget(ctx context.Context, r agentRunRecord) (agentRunTarget, error) {
	var t agentRunTarget
	var err error
	if r.MR {
		var mr *MergeRequest
		mr, err = p.client.GetMergeRequest(ctx, p.owner, p.repo, r.IID)
		if err == nil {
			t.State, t.SHA, t.Labels = mr.State, mr.SHA, mr.Labels
		}
	} else {
		var issue *Issue
		issue, err = p.client.GetIssue(ctx, p.owner, p.repo, r.IID)
		if err == nil {
			t.State = issue.State
		}
	}
	if forge.IsNotFound(err) {
		return agentRunTarget{State: "missing"}, nil
	}
	if err != nil {
		return t, err
	}
	if t.State != "opened" {
		return t, nil
	}
	if r.MR {
		t.Notes, err = p.client.ListMergeRequestNotes(ctx, p.owner, p.repo, r.IID)
	} else {
		t.Notes, err = p.client.ListIssueNotes(ctx, p.owner, p.repo, r.IID)
	}
	return t, err
}

// noteAgentNotStarted posts agentNotStartedNote on r's target unless a note
// with the same marker is already there. It reports whether the note is on
// the target. The retry decision stands whether or not the note lands; a
// failure is logged and the caller keeps the note owed (NotePending).
func (p *Poller) noteAgentNotStarted(ctx context.Context, r, next agentRunRecord, notes []Note) bool {
	marker := agentNotStartedMarker(r)
	for _, n := range notes {
		// The marker is plain note text any commenter can copy, so only the
		// poller's own note counts as delivered.
		if p.botUserID != 0 && n.Author.ID == p.botUserID && strings.Contains(n.Body, marker) {
			return true
		}
	}
	pipelineURL := r.PipelineURL
	if pipelineURL == "" {
		pipelineURL = fmt.Sprintf("%s/%s/-/pipelines/%d", p.gitlabURL, p.projectPath, r.PipelineID)
	}
	body := agentNotStartedNote(r, next, pipelineURL)
	var err error
	if r.MR {
		err = p.client.CreateMergeRequestNote(ctx, p.owner, p.repo, r.IID, body)
	} else {
		err = p.client.CreateIssueNote(ctx, p.owner, p.repo, r.IID, body)
	}
	if err != nil {
		log.Printf("  ⚠ could not post the agent-not-started note on %s, trying again next cycle: %v", r.ref(), err)
		return false
	}
	return true
}

// modeAgentRuns returns the current poll mode's records in state. Each poll
// mode keeps its records on its own state branch, signed for that branch, so
// retry accounting and the newer-dispatch check of a mode see only its own
// dispatches (plus, for the check, newer /fs-<stage> commands from
// authorized users). An events dispatch and a slash dispatch of the same
// stage, target and SHA can therefore each spend the retry cap. That is
// intended: sharing it would mean reading the other mode's signed document.
func (p *Poller) modeAgentRuns(state persistedPollState) map[string]agentRunRecord {
	if p.slashCommandsOnly {
		return state.AgentRunsFast
	}
	return state.AgentRunsFull
}

// setModeAgentRuns replaces the current poll mode's records in state.
func (p *Poller) setModeAgentRuns(state *persistedPollState, runs map[string]agentRunRecord) {
	if p.slashCommandsOnly {
		state.AgentRunsFast = runs
	} else {
		state.AgentRunsFull = runs
	}
}

type agentRunWire struct {
	Key string         `json:"k"`
	Run agentRunRecord `json:"r"`
}

// encodeAgentRuns returns state with each mode's records written into its
// failed-keys map as agentRunKeyPrefix entries (replacing any already
// there). The input maps are not modified.
func encodeAgentRuns(state persistedPollState) persistedPollState {
	state.FailedKeysFast = encodeAgentRunKeys(state.FailedKeysFast, state.AgentRunsFast)
	state.FailedKeysFull = encodeAgentRunKeys(state.FailedKeysFull, state.AgentRunsFull)
	return state
}

func encodeAgentRunKeys(failed map[string]int, runs map[string]agentRunRecord) map[string]int {
	if len(runs) == 0 && !hasKeyPrefix(failed, agentRunKeyPrefix) {
		return failed
	}
	out := make(map[string]int, len(failed)+len(runs))
	for k, c := range failed {
		if !strings.HasPrefix(k, agentRunKeyPrefix) {
			out[k] = c
		}
	}
	for k, r := range runs {
		// Marshalling strings, numbers and a string map cannot fail.
		data, _ := json.Marshal(agentRunWire{Key: k, Run: r})
		out[agentRunKeyPrefix+base64.RawURLEncoding.EncodeToString(data)] = 1
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// decodeAgentRuns is the inverse of encodeAgentRuns. Several entries for one
// record (an older writer can union a stale copy back in) resolve to the
// newest; a malformed entry is dropped with a warning.
func decodeAgentRuns(state persistedPollState) persistedPollState {
	state.FailedKeysFast, state.AgentRunsFast = decodeAgentRunKeys(state.FailedKeysFast)
	state.FailedKeysFull, state.AgentRunsFull = decodeAgentRunKeys(state.FailedKeysFull)
	return state
}

func decodeAgentRunKeys(failed map[string]int) (map[string]int, map[string]agentRunRecord) {
	if !hasKeyPrefix(failed, agentRunKeyPrefix) {
		return failed, nil
	}
	outFailed := make(map[string]int, len(failed))
	runs := make(map[string]agentRunRecord)
	for k, c := range failed {
		if !strings.HasPrefix(k, agentRunKeyPrefix) {
			outFailed[k] = c
			continue
		}
		raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(k, agentRunKeyPrefix))
		var w agentRunWire
		if err == nil {
			err = json.Unmarshal(raw, &w)
		}
		if err != nil || w.Key == "" {
			log.Printf("WARNING: dropping malformed agent-run entry in poll state")
			continue
		}
		if cur, ok := runs[w.Key]; !ok || newerAgentRun(cur, w.Run) {
			runs[w.Key] = w.Run
		}
	}
	if len(outFailed) == 0 {
		outFailed = nil
	}
	if len(runs) == 0 {
		runs = nil
	}
	return outFailed, runs
}
