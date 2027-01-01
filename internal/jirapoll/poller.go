// Package jirapoll implements a polling-based input driver for Jira,
// converting issue comments, label changes, and status transitions into
// NormalizedEvents per ADR 0063, with one poller per target repository and
// no per-issue lock (ADR 0085).
package jirapoll

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/dispatch"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// EventMatcher evaluates a normalized event against harness CEL triggers
// and returns dispatch records for each matching harness. Implementations
// are provided by the CLI layer (CEL-based harness dispatch) and by tests.
type EventMatcher interface {
	Match(ctx context.Context, event *normevent.Event) ([]DispatchRecord, error)
}

// DispatchRecord is a single dispatch output record produced by CEL trigger
// evaluation. It mirrors harnessdispatch.ExecutionRef but is defined here to
// keep the jirapoll package decoupled from harness internals.
type DispatchRecord struct {
	Agent         string          `json:"agent"`
	Role          string          `json:"role"`
	SourceRepo    string          `json:"source_repo"`
	EventType     string          `json:"event_type"`
	EventPayload  json.RawMessage `json:"event_payload"`
	TriggerSource string          `json:"trigger_source,omitempty"`
	StatusRepo    string          `json:"status_repo"`
	StatusNumber  string          `json:"status_number"`

	// RunMinutes is the longest the matched harness can run: its
	// timeout_minutes for each of its validation iterations; zero when
	// unknown. It stays in the poller: with SharedJira, a lead starts a run
	// only when the rest of its lease covers it (ADR 0186 item 2).
	RunMinutes int `json:"-"`
}

// maxEventsPerIssue bounds how many routable events one issue can dispatch
// in a single cycle (see the cap in processIssue). Set well above any
// normal per-cycle volume so it only trips on a flood.
const maxEventsPerIssue = 100

// Poller discovers Jira events and dispatches agent stages.
type Poller struct {
	client              JiraClient
	matcher             EventMatcher
	opts                Options
	dispatches          []DispatchRecord
	rosters             map[string]*projectRoster       // project key → role roster loaded this cycle
	userGroups          map[string][]jira.UserGroupInfo // accountID → GetUserGroups result, cached per cycle
	statusCategoryCache map[string]string               // status name → statusCategory key, reset each cycle
	selfAccountID       string                          // authenticated Jira account from GetMyself; its events are bot events, and its label additions reach the gate (ADR 0172)
	eventsSeen          int                             // events converted this cycle
	eventsInvalid       int                             // events skipped this cycle because they failed validation
	eventsMatchErrors   int                             // events dropped this cycle because matcher.Match errored
	unmatched           []unmatchedEvent                // validated events this cycle that matched no agent
	selfRepoID          string                          // with SharedJira: this repository's identity in coordination labels (ADR 0186)
	candidateKeys       map[string]bool                 // with SharedJira: issues the cycle found by this repository's candidate: label, read even without new activity
	visibility          map[string]Visibility           // with SharedJira: repository visibilities read this cycle
	selfIsPrivate       bool                            // with SharedJira: this repository is known to be private, so it may name others (ADR 0186 item 7)

	// withTimeout derives the cycle's and each issue's read contexts
	// (context.WithTimeout). Tests override it with a fake clock, so a time
	// limit passes when the test says and not when the runner's clock does.
	withTimeout func(context.Context, time.Duration) (context.Context, context.CancelFunc)
}

// New creates a Jira Poller with the given options.
func New(client JiraClient, matcher EventMatcher, opts Options) *Poller {
	if opts.MaxDispatchesPerCycle <= 0 {
		opts.MaxDispatchesPerCycle = config.DefaultJiraPollMaxDispatchesPerCycle
	}
	if opts.FirstPollBackfillWindow <= 0 {
		opts.FirstPollBackfillWindow = time.Duration(config.DefaultJiraPollBackfillWindowHours) * time.Hour
	}
	if opts.CycleTimeLimit <= 0 {
		opts.CycleTimeLimit = 5 * time.Minute
	}
	if opts.IssueTimeLimit <= 0 {
		opts.IssueTimeLimit = 2 * time.Minute
	}
	if opts.RemoveLabelTimeout <= 0 {
		opts.RemoveLabelTimeout = 15 * time.Second
	}
	if opts.RemoveLabelsTimeout <= 0 {
		opts.RemoveLabelsTimeout = time.Minute
	}
	if opts.TargetForge == TargetForgeGitLab && opts.DispatchTimeLimit <= 0 {
		opts.DispatchTimeLimit = 5 * time.Minute
	}
	return &Poller{
		client:      client,
		matcher:     matcher,
		opts:        opts,
		withTimeout: context.WithTimeout,
	}
}

// Run executes a single poll cycle per ADR 0063. The caller must keep two
// cycles for one target repository from overlapping: with no lock, they
// would dispatch the same requests twice (ADR 0085, Decision item 1).
func (p *Poller) Run(ctx context.Context) error {
	// Reading (the preflight, the search, the activity filter and every
	// issue) must finish within CycleTimeLimit of the cycle's start, and
	// one issue within IssueTimeLimit (ADR 0085, Decision item 3). Handing
	// the records to the GitLab output driver has its own DispatchTimeLimit
	// (see Step 4). Direct GitHub dispatch and the checkpoint commit use ctx.
	readCtx, cancelRead := p.withTimeout(ctx, p.opts.CycleTimeLimit)
	defer cancelRead()
	readEnd, _ := readCtx.Deadline()

	p.dispatches = nil
	p.eventsSeen, p.eventsInvalid, p.eventsMatchErrors = 0, 0, 0
	p.unmatched = nil
	p.statusCategoryCache = make(map[string]string)
	p.rosters = make(map[string]*projectRoster)
	p.userGroups = make(map[string][]jira.UserGroupInfo)

	// Validate the project set and build the scoped search before the
	// first Jira request, so an empty or malformed set (or a predicate that
	// could escape the scope) never reaches Jira.
	scoped, err := p.searchJQL()
	if err != nil {
		return fmt.Errorf("invalid poll scope: %w", err)
	}

	// Auth preflight: verify credentials before any discovery or
	// checkpoint operations. Without this, bad credentials cause Jira to
	// treat the request as unauthenticated and return empty results —
	// indistinguishable from a genuinely quiet project.
	myself, err := p.client.GetMyself(readCtx)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("poll cycle interrupted: %w", ctx.Err())
		}
		return fmt.Errorf("authentication preflight failed: %w", err)
	}
	if !myself.Active {
		return fmt.Errorf("authentication preflight failed: account %q is inactive", myself.AccountID)
	}
	// Remember the authenticated account so self-authored comments and
	// changelog events classify as bot. A regular Atlassian service
	// account (accountType: atlassian, ordinary display name) is not
	// otherwise distinguishable from a human, and treating its mutations
	// as human follow-up re-dispatches the same agent in a loop. Only its
	// label additions go on to the dispatch gate, as one agent's hand-off
	// to another (ADR 0172).
	p.selfAccountID = userID(*myself)

	// With SharedJira, this repository's identity names it in coordination
	// labels; without a valid one it cannot take part, so the cycle stops
	// before reading anything.
	p.candidateKeys = nil
	p.visibility = nil
	if p.opts.SharedJira {
		// A request is held at most one backfill window, which must
		// outlast a step's registration and every lead turn it may take.
		if p.opts.FirstPollBackfillWindow < MinSharedBackfillWindow {
			return fmt.Errorf("shared_jira needs a backfill window of at least %s, got %s (ADR 0186)", MinSharedBackfillWindow, p.opts.FirstPollBackfillWindow)
		}
		id, err := repoIdentity(p.opts)
		if err != nil {
			return fmt.Errorf("shared_jira: %w", err)
		}
		p.selfRepoID = id
		p.selfIsPrivate = p.visibilityOf(readCtx, id) == VisibilityPrivate
	}

	// Step 1: Search for the issues that changed within the backfill
	// window.
	candidates, err := p.searchCandidates(readCtx, scoped)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("poll cycle interrupted: %w", ctx.Err())
		}
		if !errors.Is(readCtx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("search candidates: %w", err)
		}
		// The cycle time limit includes the search. Reaching it stops the
		// reading and the cycle exits normally (ADR 0085, Decision item 3):
		// no issue was read, so nothing is dispatched or committed.
		log.Printf("WARNING: the %s cycle time limit was reached during the search; no issue was read this cycle", p.opts.CycleTimeLimit)
		candidates = nil
	}

	// Step 2: Drop the issues with nothing new since their lastCheck
	// (ADR 0160), so an already-handled issue costs the cycle nothing more
	// than its search row.
	active := p.filterActive(candidates)

	// The project role rosters (GET /project/{key}/role, which Jira Cloud
	// serves only with the Administer Projects permission) are not loaded
	// here. processIssue loads an issue project's roster on first use,
	// only when an event needs project-role resolution (see roleSourceFor),
	// so a setup whose jira authorization entry does not select
	// labels: project_roles never calls it. A load
	// FAILURE for any project fails the whole cycle (see
	// ensureRoleStructure), leaving checkpoints untouched so the next cron
	// run retries.

	// Step 3: Process the active issues in the search's order, oldest
	// change first by default, until the cycle holds MaxDispatchesPerCycle
	// records, the next issue's records do not fit, or a time limit ends
	// the reading (ADR 0085, Decision item 3). Checkpoint advances are not
	// committed to Jira here — detectChanges/routing only compute the
	// candidate checkpoint per issue; processIssue returns it (zero if
	// there's nothing to advance) together with the issue's records, this
	// loop adds the two to the cycle as one unit, and Step 5 below commits
	// the checkpoint only after Step 4's dispatch-file write has durably
	// succeeded. Committing here instead would mean a local write failure
	// permanently loses every event this cycle found: the checkpoint would
	// already be past them in Jira with no record of them ever written
	// anywhere. An issue that times out, that the cycle limit cuts off, or
	// that does not fit contributes neither records nor a checkpoint, so
	// its requests stay eligible next cycle.
	sized := p.matrixSized()
	limits := fmt.Sprintf("%d records", p.opts.MaxDispatchesPerCycle)
	if sized {
		limits += fmt.Sprintf(" and %d KB of GitHub job output", maxMatrixOutputBytes/1024)
	}
	var pending []pendingCheckpoint
	var failed int
	var withCredential []string // held issues, each with the credential its records hold
	var recordErrors []error
	budgetChecker, _ := p.opts.Dispatcher.(RecordBudgetChecker)
	batchSize := matrixEnvelopeSize
reading:
	for i, issue := range active {
		if readCtx.Err() != nil {
			if ctx.Err() == nil {
				log.Printf("WARNING: the %s cycle time limit was reached with %d active issue(s) not read; they wait for the next cycle", p.opts.CycleTimeLimit, len(active)-i)
			}
			break
		}
		if len(p.dispatches) >= p.opts.MaxDispatchesPerCycle {
			log.Printf("the cycle holds %d dispatch records, at its limit of %d; %d active issue(s) wait for the next cycle", len(p.dispatches), p.opts.MaxDispatchesPerCycle, len(active)-i)
			break
		}
		issueCtx, cancelIssue := p.withTimeout(readCtx, p.opts.IssueTimeLimit)
		pc, err := p.processIssue(issueCtx, issue)
		limitPassed := errors.Is(issueCtx.Err(), context.DeadlineExceeded)
		// The issue's own limit ended the read when its deadline is the
		// earlier of the two, even if the cycle's has also passed by the
		// time processIssue returns.
		issueDeadline, _ := issueCtx.Deadline()
		cycleDeadline, _ := readCtx.Deadline()
		issueTimedOut := limitPassed && issueDeadline.Before(cycleDeadline)
		cancelIssue()
		// A time limit that passed while the issue was read ends it the
		// same way when processIssue reports no error. A matcher that
		// honours its context fails the events it had left; processIssue
		// drops an event whose match failed and advances past it, so
		// taking the result would lose those requests.
		if err == nil && limitPassed {
			err = context.DeadlineExceeded
		}
		if err != nil {
			var rle *roleLoadError
			switch {
			case ctx.Err() != nil:
				// The caller ended the cycle; reported after the loop.
			case issueTimedOut:
				log.Printf("WARNING: reading %s took longer than %s; none of its records were taken and its lastCheck was not advanced", issue.Key, p.opts.IssueTimeLimit)
				failed++
			case errors.Is(readCtx.Err(), context.DeadlineExceeded):
				// Not a failure: the issue is unfinished and waits.
				log.Printf("WARNING: the %s cycle time limit cut off reading %s; it waits for the next cycle", p.opts.CycleTimeLimit, issue.Key)
			case errors.As(err, &rle):
				return fmt.Errorf("load project roles for %s: %w", rle.project, rle.err)
			default:
				log.Printf("WARNING: processing %s: %v", issue.Key, err)
				failed++
			}
			continue
		}

		// An issue whose records hold a Jira credential is held whole: none
		// of its records are sent, it takes no room, and its lastCheck
		// stays, so it is read again next cycle.
		if name := credentialIn(pc.records, p.opts.Credentials); name != "" {
			log.Printf("WARNING: holding %s: one of its dispatch records contains the value of %s; none of its records are sent and its lastCheck was not advanced", issue.Key, name)
			withCredential = append(withCredential, issue.Key+" ("+name+")")
			continue
		}

		// Check the complete issue before admitting any of its records.
		// A corrected label list can make the original request fit next cycle.
		if budgetChecker != nil {
			for _, record := range pc.records {
				if err := budgetChecker.CheckRecordBudget(record); err != nil {
					hold := fmt.Errorf("holding %s: %w (none of its records were sent and its lastCheck was not advanced)", issue.Key, err)
					log.Printf("WARNING: %v", hold)
					recordErrors = append(recordErrors, hold)
					continue reading
				}
			}
		}

		// All of an issue's records go out in the same cycle. An issue
		// that does not fit in the room left waits for the next cycle,
		// and so do the issues behind it: the cycle does not skip ahead
		// to a smaller one. An issue is always taken when the cycle holds
		// no records yet, so a cycle can exceed the record limit by that
		// one issue; capIssueRecords keeps it within GitHub's limits.
		held := len(p.dispatches)
		newSize := batchSize
		if sized {
			newSize = addedOutputSize(batchSize, held, pc.records)
		}
		if held > 0 && (held+len(pc.records) > p.opts.MaxDispatchesPerCycle || newSize > maxMatrixOutputBytes) {
			log.Printf("the cycle holds %d dispatch records and the %d of %s do not fit in the room left (limit: %s); it and the %d active issue(s) behind it wait for the next cycle", held, len(pc.records), issue.Key, limits, len(active)-i-1)
			break
		}
		// This repository's candidate: label goes on before the issue's
		// records are sent or its checkpoint is saved: a cycle that could
		// not add it takes nothing from the issue, so the next cycle reads
		// it again (ADR 0186 item 2).
		if p.opts.SharedJira {
			if err := p.registerCandidate(ctx, &pc); err != nil {
				log.Printf("WARNING: %s: %v; none of its records were sent and its lastCheck was not advanced, so the next cycle reads it again (ADR 0186)", issue.Key, err)
				failed++
				continue reading
			}
		}
		batchSize = newSize
		p.dispatches = append(p.dispatches, pc.records...)
		p.eventsSeen += pc.eventsSeen
		p.eventsInvalid += pc.eventsInvalid
		p.eventsMatchErrors += pc.eventsMatchErrors
		p.unmatched = append(p.unmatched, pc.unmatched...)
		pending = append(pending, pc)
	}
	// The caller's context ended, not a time limit of this cycle: stop
	// before anything is dispatched or committed.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("poll cycle interrupted: %w", err)
	}
	// A cycle in which every issue it read failed or timed out ends in an
	// error, so a poller blocked by failing or slow issues shows as a failed
	// run. Reaching the cycle time limit is not a failure by itself: what
	// was finished is dispatched and committed below, and the rest waits
	// (ADR 0085, Decision item 3). A held issue fails the cycle at the end
	// instead, with an error that names it.
	if failed > 0 && len(pending) == 0 && len(withCredential) == 0 && len(recordErrors) == 0 {
		if failed == len(active) {
			return fmt.Errorf("all %d active issues failed to process", failed)
		}
		return fmt.Errorf("all %d issues read before the %s cycle time limit failed or timed out; the other %d active issues wait for the next cycle", failed, p.opts.CycleTimeLimit, len(active)-failed)
	}

	// Step 4: Write dispatch records.
	if p.opts.OutputPath != "" {
		if err := WriteDispatchFile(p.opts.OutputPath, p.dispatches); err != nil {
			return fmt.Errorf("write dispatches: %w", err)
		}
	}

	// KNOWN LIMITATION: without an output driver (Options.Dispatcher), a
	// later step of the GitHub workflow schedules the records from the
	// dispatch file, after Step 5 below has committed the checkpoints. ADR
	// 0063 advances lastCheck only once the records are scheduled, so a
	// failure in that step loses the cycle's requests.
	//
	// With an output driver (GitLab, or GitHub with a dispatch workflow)
	// the records are scheduled here, and an issue's checkpoint is
	// committed only when all of its records were dispatched. A failed
	// dispatch leaves that issue's checkpoint untouched so the next cycle
	// retries it; records of the same issue that did dispatch may then be
	// dispatched again. A failure that wraps ErrStopDispatch also leaves
	// untouched the checkpoint of every later issue with records, as none
	// of them is sent this cycle.
	//
	// On the GitLab target each record gets a dispatch deadline. The
	// dispatcher bounds preflight reads and retry waits by it, but lets an
	// in-flight pipeline POST finish so a late success can still advance
	// lastCheck (see DeadlineDispatcher). After the first success an issue
	// gets twice the initial budget, measured from the same start. An
	// unfinished issue can replay earlier successes on retry. Pacing for the
	// forge's own limits belongs to the dispatcher: it waits within the
	// deadline or wraps ErrStopDispatch.
	var dispatchErrors, dispatchedIssues, waitingIssues int
	var firstDispatchErr error
	if p.opts.Dispatcher != nil {
		var dispatchEnd, hardEnd time.Time
		if p.opts.TargetForge == TargetForgeGitLab {
			start := time.Now()
			dispatchEnd = start.Add(p.opts.DispatchTimeLimit)
			hardEnd = start.Add(2 * p.opts.DispatchTimeLimit)
		}
		// limitReached reports whether the time limit end, not the
		// caller, ended dispatching.
		limitReached := func(end time.Time) bool {
			return !end.IsZero() && !time.Now().Before(end) && ctx.Err() == nil
		}
		// waitFrom leaves pending[i] and the issues after it with records
		// not fully dispatched; their checkpoints are not committed.
		waitFrom := func(i int) {
			for j := i; j < len(pending); j++ {
				if len(pending[j].records) > 0 {
					pending[j].dispatchFailed = true
					waitingIssues++
				}
			}
		}
	sending:
		for i := range pending {
			if len(pending[i].records) == 0 {
				continue
			}
			sent := false // a record of this issue was dispatched
			for _, record := range pending[i].records {
				// An issue in progress is bound by the hard limit.
				recordEnd := dispatchEnd
				if sent {
					recordEnd = hardEnd
				}
				if limitReached(recordEnd) {
					waitFrom(i)
					break sending
				}
				if err := p.dispatchBy(ctx, recordEnd, record); err != nil {
					if limitReached(recordEnd) && errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrStopDispatch) {
						waitFrom(i)
						break sending
					}
					stop := errors.Is(err, ErrStopDispatch)
					budgetRefused := errors.Is(err, dispatch.ErrTransportBudget)
					if !stop && errors.Is(err, ErrDiscardRecord) {
						log.Printf("WARNING: dispatching %s for %s: %v (record permanently refused; lastCheck advances once the issue's other records dispatch)", record.Agent, pending[i].issueKey, err)
						continue
					}
					pending[i].dispatchFailed = true
					if budgetRefused && !stop {
						hold := fmt.Errorf("dispatching %s for %s: %w (lastCheck not advanced; the rest of the issue's records were not sent)", record.Agent, pending[i].issueKey, err)
						log.Printf("WARNING: %v", hold)
						recordErrors = append(recordErrors, hold)
						break
					}
					log.Printf("WARNING: dispatching %s for %s: %v (lastCheck not advanced; the issue is retried next cycle)", record.Agent, pending[i].issueKey, err)
					dispatchErrors++
					if firstDispatchErr == nil {
						firstDispatchErr = err
					}
					if stop {
						// The issues not reached keep their lastCheck. An
						// issue without records has nothing to send, so its
						// checkpoint still commits.
						for j := i + 1; j < len(pending); j++ {
							if len(pending[j].records) > 0 {
								pending[j].dispatchFailed = true
								dispatchErrors++
							}
						}
						break sending
					}
					break
				}
				sent = true
			}
			if !pending[i].dispatchFailed {
				dispatchedIssues++
			}
		}
		if waitingIssues > 0 {
			log.Printf("WARNING: the %s dispatch time limit was reached with the records of %d issue(s) not dispatched; their lastCheck was not advanced, so they wait for the next cycle", p.opts.DispatchTimeLimit, waitingIssues)
		}
	} else if len(p.dispatches) > 0 {
		log.Printf("WARNING: committing checkpoints for %d dispatch(es) not yet confirmed as scheduled downstream; see KNOWN LIMITATION note in Run", len(p.dispatches))
	}

	// A bad issue can skip several of its events — the guard counts
	// events, not issues, so one bad issue alone in a cycle is "every
	// event" — while a setting that breaks every event skips them all,
	// which these lines show. Logged once here — before the
	// all-invalid guard's early return below — so the guard needs no copy
	// of its own and the two sites cannot drift apart.
	if p.eventsInvalid > 0 {
		log.Printf("WARNING: skipped %d of %d events this cycle because they failed normalized-event validation", p.eventsInvalid, p.eventsSeen)
	}
	if p.eventsMatchErrors > 0 {
		log.Printf("WARNING: dropped %d of %d events this cycle because matching them failed", p.eventsMatchErrors, p.eventsSeen)
	}

	// A cycle in which every event was dropped before dispatch is a
	// systemic problem — a Jira response-shape change, an adapter gap or
	// a trigger matcher that errors on every event, not one bad issue
	// among good ones. Advancing the checkpoints would drop those events
	// for good behind a green run, so the cycle fails and holds every
	// checkpoint, as a dispatch failure does; the next cycle retries them
	// and the operator sees the error. Matcher errors count beside
	// validation failures because an event whose Match call errors is
	// dropped just as silently.
	// A held issue's events are not counted, so the error names it here too.
	if len(withCredential) > 0 {
		recordErrors = append(recordErrors, fmt.Errorf("held %d issue(s) whose dispatch records contain a Jira credential: %s; none of their records were sent and their lastCheck was not advanced", len(withCredential), strings.Join(withCredential, ", ")))
	}
	holdErr := errors.Join(recordErrors...)
	dropped := p.eventsInvalid + p.eventsMatchErrors
	if dropped > 0 && dropped == p.eventsSeen {
		if p.eventsMatchErrors == 0 {
			return errors.Join(fmt.Errorf("all %d events this cycle failed normalized-event validation; no checkpoint was advanced, so they are retried next cycle", p.eventsInvalid), holdErr)
		}
		return errors.Join(fmt.Errorf("all %d events this cycle were dropped before dispatch (%d failed normalized-event validation, %d failed matching); no checkpoint was advanced, so they are retried next cycle", dropped, p.eventsInvalid, p.eventsMatchErrors), holdErr)
	}

	// Step 5: Commit checkpoints now that the dispatch file is durably
	// written (or there was nothing to write). All advances are attempted;
	// any failure then fails the cycle so the operator sees it — the
	// dispatches are already persisted, so an uncommitted checkpoint means
	// the next cycle re-detects the same activity and emits duplicates,
	// which should not masquerade as a clean run.
	var advanceErrors, advanceAttempts int
	var committed []pendingCheckpoint
	uncommitted := map[string]bool{} // issues whose dispatch or commit failed
	for _, pc := range pending {
		if pc.dispatchFailed {
			uncommitted[pc.issueKey] = true
			continue
		}
		if pc.t.IsZero() && equalHolds(pc.holds, pc.holdsWas) {
			continue
		}
		advanceAttempts++
		if err := p.commitIssue(ctx, pc); err != nil {
			log.Printf("WARNING: advancing lastCheck for %s: %v", pc.issueKey, err)
			advanceErrors++
			uncommitted[pc.issueKey] = true
			continue
		}
		// Only an issue whose lastCheck moved counts as committed: a hold
		// write alone leaves its events to be read again.
		if !pc.t.IsZero() {
			committed = append(committed, pc)
		}
	}
	// The removals stop RemoveLabelsTimeout after the reading budget at the
	// latest, so they take at most that much of the time ADR 0085 leaves the
	// poll job after reading, and none of it once sending the records and
	// committing the checkpoints have used it.
	p.removeRefusedLabels(ctx, committed, readEnd.Add(p.opts.RemoveLabelsTimeout))
	// With SharedJira, coordination labels are written after the commit,
	// for every issue the cycle took whose commit did not fail, with time
	// limits of their own.
	if p.opts.SharedJira {
		p.writeCoordLabels(ctx, pending, committed, uncommitted)
	}

	log.Printf("poll complete: %d candidates, %d active, %d served, %d dispatches",
		len(candidates), len(active), len(pending), len(p.dispatches))
	p.warnNoMatch(len(pending))
	var errs []error
	if dispatchErrors > 0 {
		errs = append(errs, fmt.Errorf("failed to dispatch records for %d issue(s); their lastCheck was not advanced, so they are retried next cycle: %w", dispatchErrors, firstDispatchErr))
	}
	if holdErr != nil {
		errs = append(errs, holdErr)
	}
	// Reaching the dispatch time limit is not a failure by itself: what was
	// dispatched is committed and the rest waits. A cycle that finished
	// dispatching no issue's records before the limit made no progress,
	// which shows as a failed run, as when every issue read fails. A create
	// in flight at the limit may still have started a pipeline for a partly
	// dispatched issue, which the next cycle can start again.
	if waitingIssues > 0 && dispatchedIssues == 0 {
		errs = append(errs, fmt.Errorf("the %s dispatch time limit was reached before any issue had all its records dispatched; the %d issue(s) with records wait for the next cycle, which can repeat pipelines already created for them", p.opts.DispatchTimeLimit, waitingIssues))
	}
	if advanceErrors > 0 {
		errs = append(errs, fmt.Errorf("failed to commit lastCheck for %d of %d issues; their activity will be re-detected (and re-dispatched) next cycle", advanceErrors, advanceAttempts))
	}
	return errors.Join(errs...)
}

// credentialIn returns the name of a credential whose value is in one of
// the records' strings, decoded and object keys included, or numbers, as
// written; "" when none is. Records are checked in order, each against the
// credentials in name order, and the first match wins. Values are trimmed
// as the Jira client trims them, and an empty value is skipped: every
// string contains it.
func credentialIn(records []DispatchRecord, credentials map[string]string) string {
	var names, values []string
	for _, name := range slices.Sorted(maps.Keys(credentials)) {
		if value := strings.TrimSpace(credentials[name]); value != "" {
			names, values = append(names, name), append(values, value)
		}
	}
	if len(names) == 0 {
		return "" // nothing to screen for, so no record is encoded
	}
	for _, record := range records {
		raw, err := json.Marshal(record)
		if err != nil {
			continue // not sendable either: the dispatcher fails to encode it
		}
		// Walk the bytes the dispatcher sends: unlike a decoded copy, the
		// walk sees every repeated key and has no nesting limit. A number
		// is screened as written, so a value made of digits is found in it.
		var strs []string
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber() // a number beyond float64 would end the walk early
		for {
			tok, err := dec.Token()
			if err != nil {
				if err != io.EOF {
					strs = append(strs, string(raw)) // Marshal's output always reads to the end; if not, screen it as sent
				}
				break
			}
			switch tok := tok.(type) {
			case string:
				strs = append(strs, tok)
			case json.Number:
				strs = append(strs, tok.String())
			}
		}
		for i, value := range values {
			if slices.ContainsFunc(strs, func(s string) bool { return strings.Contains(s, value) }) {
				return names[i]
			}
		}
	}
	return ""
}

// dispatchBy hands record to Options.Dispatcher with deadline, the time
// limit of this record (zero for none): explicitly to a DeadlineDispatcher,
// and as ctx's deadline to any other dispatcher.
func (p *Poller) dispatchBy(ctx context.Context, deadline time.Time, record DispatchRecord) error {
	if d, ok := p.opts.Dispatcher.(DeadlineDispatcher); ok {
		return d.DispatchBy(ctx, deadline, record)
	}
	if !deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	return p.opts.Dispatcher.Dispatch(ctx, record)
}

// pendingCheckpoint is what one look at an issue produced: its dispatch
// records and the lastCheck value to commit once the dispatch file write
// succeeds (see Run). Run takes or leaves it whole, so an issue's records
// never enter the cycle without its checkpoint or in part. A zero t means there is
// no checkpoint to advance.
type pendingCheckpoint struct {
	issueKey       string
	t              time.Time
	records        []DispatchRecord
	dispatchFailed bool // set when Options.Dispatcher failed one of records, or the dispatch time limit left them undispatched

	// Event counts of this look. Run adds them to the cycle's counts only
	// when it takes the issue, so an issue left for the next cycle does not
	// count toward this cycle's all-dropped guard. The unmatched events
	// reach the no-match warning the same way.
	eventsSeen        int              // events converted
	eventsInvalid     int              // events skipped because they failed validation
	eventsMatchErrors int              // events dropped because matcher.Match errored
	unmatched         []unmatchedEvent // request-like events that matched no agent

	// Label requests the matcher refused. Run removes their labels after
	// it commits t, and not at all when it does not commit t.
	refusedLabels []refusedLabel

	// With SharedJira: coordination labels to add to or remove from the
	// issue after the commit (ADR 0186), whether or not t is committed.
	coordWrites []coordWrite

	// With SharedJira: the request holds stored for the issue and those to
	// store (see readHolds). Run writes holds with the commit when they
	// differ from holdsWas.
	holdsWas, holds requestHolds

	// With SharedJira: comments to post on the issue after the commit, such
	// as why a step stopped for a person.
	coordComments []coordComment

	// With SharedJira: the steps that ended this cycle, by agent, at the
	// changelog time every candidate reads alike; a step of the other kind
	// that waited starts then.
	stepEnded map[string]time.Time

	// With SharedJira: the steps that stop for a person this cycle. Their
	// holds stay until the stop is in the changelog, but they no longer
	// need this repository registered.
	stopping map[string]bool
}

// maxRolePriority is the highest value jira.RolePriority can return
// (Administrators). An actor already at this priority cannot be
// upgraded further, so resolveActorRoles's caller skips the group lookup
// for them.
const maxRolePriority = 2

// projectRoster is one Jira project's role roster for the current cycle.
// Each project in Options.JiraProjects has its own, so a role granted in
// one project never applies to an issue in another.
type projectRoster struct {
	membership    map[string]string   // accountID → Jira project role name
	groups        map[string][]string // Jira role name → group IDs for per-actor resolution
	groupsChecked map[string]bool     // accountID → group-based roles already resolved this cycle
}

// loadRoleStructure loads the role structure of projectKey (direct users
// and group assignments) without enumerating group members. Direct user
// actors go into the roster's membership immediately; group IDs are stored
// in its groups for lazy per-actor resolution in resolveActorRoles.
func (p *Poller) loadRoleStructure(ctx context.Context, projectKey string) (*projectRoster, error) {
	actors, err := p.client.GetProjectRoleActors(ctx, projectKey)
	if err != nil {
		return nil, err
	}
	roster := &projectRoster{
		membership:    make(map[string]string),
		groups:        make(map[string][]string),
		groupsChecked: make(map[string]bool),
	}
	for roleName, ra := range actors {
		for aid := range ra.DirectUsers {
			existing, ok := roster.membership[aid]
			if !ok || jira.RolePriority(roleName) > jira.RolePriority(existing) {
				roster.membership[aid] = roleName
			}
		}
		if len(ra.GroupIDs) > 0 {
			roster.groups[roleName] = ra.GroupIDs
		}
	}
	return roster, nil
}

// resolveActorRoles resolves group-based role membership in roster for
// the given actors, each of whom is below maxRolePriority (the caller
// filters). A direct role assignment doesn't rule out also belonging to a
// higher-priority group, so this always fetches and checks group
// membership rather than skipping actors who already have some role.
// For each actor, it calls GetUserGroups (cached per cycle across
// projects) to retrieve the actor's group memberships and cross-references
// them with the groups assigned to each of the project's roles (stored in
// roster.groups), upgrading roster.membership only if a higher-priority
// match is found.
//
// Any lookup failure — partial or total — propagates an error so the
// issue is retried next cycle, rather than silently leaving the failed
// actor's role unresolved (defaulting to "external" in resolveRole) and
// dispatching their event anyway with a possibly-wrong, unrecoverable
// privilege downgrade for this cycle.
func (p *Poller) resolveActorRoles(ctx context.Context, roster *projectRoster, actorIDs []string) error {
	if len(roster.groups) == 0 || len(actorIDs) == 0 {
		return nil
	}
	var lastErr error
	var errorCount int
	for _, aid := range actorIDs {
		groups, err := p.userGroupsFor(ctx, aid)
		if err != nil {
			log.Printf("WARNING: getting groups for actor %s: %v", aid, err)
			lastErr = err
			errorCount++
			continue
		}
		roster.groupsChecked[aid] = true
		userGroupIDs := make(map[string]bool, len(groups))
		for _, g := range groups {
			userGroupIDs[g.GroupID] = true
		}
		for roleName, groupIDs := range roster.groups {
			for _, gid := range groupIDs {
				if userGroupIDs[gid] {
					if existing := roster.membership[aid]; jira.RolePriority(roleName) > jira.RolePriority(existing) {
						roster.membership[aid] = roleName
					}
					break
				}
			}
		}
	}
	if errorCount > 0 {
		return fmt.Errorf("%d of %d actor group lookups failed: %w", errorCount, len(actorIDs), lastErr)
	}
	return nil
}

// newestChangeFirstRe matches an ORDER BY clause whose first key is the
// updated time, quoted or not, newest first: DESC, or no direction, which
// Jira sorts newest first. A quoted name needs no space around it.
var newestChangeFirstRe = regexp.MustCompile(`(?i)^order\s+by(\s+updated(date)?(\s+desc)?|\s*("updated(date)?"|'updated(date)?')(\s*desc)?)\s*(,|$)`)

// validateProjectSet checks that projects is a non-empty set of distinct
// Jira project keys, each in the form tracker.jira.project accepts. Keys
// are validated before they are interpolated into JQL.
func validateProjectSet(projects []string) error {
	if len(projects) == 0 {
		return errors.New("no Jira project keys: the poller needs at least one project to scope its search to")
	}
	for i, key := range projects {
		if !config.ValidJiraProjectKey(key) {
			return fmt.Errorf("invalid Jira project key %q: must be an uppercase letter followed by uppercase letters, digits, or underscores", key)
		}
		if slices.Contains(projects[:i], key) {
			return fmt.Errorf("duplicate Jira project key %q", key)
		}
	}
	return nil
}

// searchJQL returns the JQL every search runs: the configured predicate
// (or config.DefaultJiraPollQuery) scoped to exactly Options.JiraProjects,
// with a trailing ORDER BY kept last (see config.ScopeJQLToProjects). The
// scoping clause is applied outside the predicate's parentheses, and a
// predicate whose parentheses do not balance is rejected, so no predicate
// (an OR, or its own project clause) can widen the search beyond the set.
// It makes no Jira request.
func (p *Poller) searchJQL() (string, error) {
	if err := validateProjectSet(p.opts.JiraProjects); err != nil {
		return "", err
	}
	query := p.opts.JQL
	if strings.TrimSpace(query) == "" {
		query = config.DefaultJiraPollQuery
	}
	if !config.JQLParensBalanced(query) {
		return "", errors.New("the JQL predicate has unbalanced parentheses: it is wrapped in parentheses to scope it to the project set")
	}
	return config.ScopeJQLToProjects(p.opts.JiraProjects, query), nil
}

// searchCandidates runs the scoped search once and returns every issue that
// changed within the backfill window, with no row limit, in the query's sort
// order, or oldest change first when the query has none (ADR 0085, Decision
// item 2). With SharedJira, the issues that carry this repository's
// candidate: label come first, in their own search's order. The client's
// pagination budget applies across the whole project set, and repeated rows
// of the same canonical issue are dropped (see uniqueIssues).
func (p *Poller) searchCandidates(ctx context.Context, scoped string) ([]jira.Issue, error) {
	// The search returns each candidate's lastCheck, so the activity
	// filter reads no property per candidate (ADR 0085, Decision item 2).
	// It also returns the request holds, with SharedJira off too, so a
	// cycle with the setting off finds and clears holds left from when it
	// was on (ADR 0186, Migration).
	properties := []string{p.lastCheckKey(), p.holdsKey()}
	issues, err := p.client.SearchIssues(ctx, p.windowJQL(scoped), 0, properties...)
	if errors.Is(err, jira.ErrSearchTruncated) {
		log.Printf("WARNING: the search stopped after %d issues with more remaining; the issues beyond them were not examined this cycle. Narrow the poll query so that fewer issues match", len(issues))
		err = nil
	}
	if err != nil {
		return nil, err
	}
	if p.opts.SharedJira {
		// Every open step of a shared issue carries this repository's
		// candidate: label, so a second search finds them all with no
		// updated restriction, even after an outage longer than the
		// backfill window (ADR 0186 item 2). They come first: their open
		// steps have deadlines, so a cycle that runs out of time reaches
		// them before the issues found only by the window search.
		own, err := p.searchOwnCandidates(ctx)
		if err != nil {
			return nil, err
		}
		issues = append(own, issues...)
	}
	return uniqueIssues(issues), nil
}

// uniqueIssues keeps the first row of each canonical issue: its numeric
// ID, which stays the same when an issue moves between projects of the
// set, or its key when Jira serves no ID. Jira can return the same issue
// twice when results shift between the pages of one search; processing it
// once per cycle keeps its checkpoint and dispatches single.
func uniqueIssues(issues []jira.Issue) []jira.Issue {
	seen := make(map[string]bool, len(issues))
	unique := issues[:0:0]
	for _, issue := range issues {
		id := "id:" + issue.ID
		if issue.ID == "" {
			id = "key:" + issue.Key
		}
		if seen[id] {
			log.Printf("WARNING: search returned %s more than once; processing it once this cycle", issue.Key)
			continue
		}
		seen[id] = true
		unique = append(unique, issue)
	}
	return unique
}

// windowJQL limits query to the issues whose updated value falls within the
// backfill window, the window that already bounds a first poll and clamps an
// old lastCheck. It keeps the query's ORDER BY and adds oldest change first
// when the query has none. A query that sorts newest change first draws a
// WARNING, once per cycle: under a backlog that order can leave older
// requests waiting until they leave the window.
func (p *Poller) windowJQL(query string) string {
	predicate, orderBy := config.SplitJQLOrderBy(query)
	windowed := fmt.Sprintf(`updated >= "-%dh"`, int(math.Ceil(p.opts.FirstPollBackfillWindow.Hours())))
	if predicate = strings.TrimSpace(predicate); predicate != "" {
		windowed = "(" + predicate + ") AND " + windowed
	}
	switch {
	case orderBy == "":
		orderBy = "ORDER BY updated ASC"
	case newestChangeFirstRe.MatchString(orderBy):
		log.Print("WARNING: the poll query sorts newest change first (ORDER BY updated DESC); oldest change first is recommended, because under a backlog older requests can wait until they leave the backfill window. Remove the ORDER BY clause or use ORDER BY updated ASC")
	}
	return windowed + " " + orderBy
}

// filterActive keeps the candidates with new activity (see hasNewActivity)
// and logs the cycle's clamped lastCheck values once. It neither reads nor
// writes lock properties, including those left by earlier versions
// (ADR 0085, Decision item 1).
func (p *Poller) filterActive(issues []jira.Issue) []jira.Issue {
	var active []jira.Issue
	var clamped clampReport
	for _, issue := range issues {
		// With SharedJira, an issue that carries this repository's
		// candidate: label is read every cycle: its open step can need a
		// lease or deadline check with no change on the issue (ADR 0186
		// item 2). So is one with a code hold, even when its candidate:
		// label could not be written. With SharedJira off, an issue with
		// holds is read so that processIssue clears them. hasNewActivity
		// still runs for its clamp report.
		newActivity := p.hasNewActivity(issue, &clamped)
		holds, expired := p.parseHolds(issue.Properties[p.holdsKey()])
		held := len(holds)+len(expired) > 0
		if newActivity || p.candidateKeys[issue.Key] || held {
			active = append(active, issue)
		}
	}
	clamped.log()
	return active
}

// hasNewActivity reports whether issue has activity after its lastCheck:
// its updated value from the search row is after the lastCheck the search
// returned with it (ADR 0085, Decision item 2), clamped exactly as
// processIssue's read clamps it (ADR 0160, Decision item 1).
// So a lastCheck older than the backfill window, clamped to the window's
// start, leaves the issue idle unless updated is inside the window. ADR
// 0160's Option B and Consequences say a floored lastCheck makes the issue
// active; Decision item 1 governs here, and #9956 tracks the correction.
// The search's value only decides whether to skip the issue; processing
// reads lastCheck from the issue again. It fails open: an issue whose
// lastCheck the search did not return or that is not a timestamp, or that
// has no usable updated value, is active, so neither a search that drops
// the property nor an editor writing garbage can hide an issue. A clamped
// lastCheck is added to clamped instead of logged, so a quiet project logs
// one line per cycle rather than one per idle issue.
func (p *Poller) hasNewActivity(issue jira.Issue, clamped *clampReport) bool {
	lc := p.parseLastCheck(issue.Properties[p.lastCheckKey()])
	updated, updatedErr := parseJiraTimestamp(issue.Fields.Updated)
	active := lc.value.IsZero() || updatedErr != nil || updated.After(lc.value)
	switch lc.clamp {
	case clampFuture:
		clamped.future = append(clamped.future, issue.Key)
	case clampInvalid:
		clamped.invalid = append(clamped.invalid, issue.Key)
	case clampFloor:
		// Idle with activity after the stored value: that activity is
		// itself older than the backfill window, so it is not replayed.
		// Jira stamps updated a little after the newest entry, and a
		// lastCheck saved before ADR 0160 sits at that entry, so a gap
		// within gapTolerance is not reported.
		if !active && updated.Sub(lc.stored) > gapTolerance {
			clamped.gap = append(clamped.gap, issue.Key)
		} else {
			clamped.old = append(clamped.old, issue.Key)
		}
	}
	return active
}

// gapTolerance is how far updated may be after a lastCheck older than
// the backfill window before the activity filter reports that activity
// may have been missed. It covers the offset between the newest entry and
// the updated value Jira stamps for it.
const gapTolerance = time.Second

// clampReport collects the candidates whose lastCheck the activity filter
// clamped in one cycle.
type clampReport struct {
	gap     []string // stored before the window, activity after it (beyond gapTolerance) but also before the window
	old     []string // stored before the window, nothing lost
	future  []string // stored more than two minutes ahead of now, treated as unset
	invalid []string // stored value not a timestamp, treated as unset
}

// log writes one line for the cycle when any lastCheck was clamped. The
// line is a WARNING, and carries the phrase the guide tells operators to
// grep for after an outage, only when activity may have been missed in
// the gap: a lastCheck older than the window is the normal state of an
// issue last handled more than a window ago. Issue keys come from the
// search; stored values are attacker-writable and are not printed.
func (r clampReport) log() {
	var parts []string
	if len(r.gap) > 0 {
		parts = append(parts, "lastCheck predates the backfill window and activity after it may have been missed, because that activity is older than the window too: "+strings.Join(r.gap, ", "))
	}
	if len(r.old) > 0 {
		parts = append(parts, "lastCheck older than the backfill window, clamped to its start: "+strings.Join(r.old, ", "))
	}
	if len(r.future) > 0 {
		parts = append(parts, "lastCheck in the future, treated as unset: "+strings.Join(r.future, ", "))
	}
	if len(r.invalid) > 0 {
		parts = append(parts, "lastCheck not a timestamp, treated as unset: "+strings.Join(r.invalid, ", "))
	}
	if len(parts) == 0 {
		return
	}
	prefix := "activity filter: "
	if len(r.gap) > 0 {
		prefix = "WARNING: " + prefix
	}
	log.Print(prefix + strings.Join(parts, "; "))
}

// processIssue confirms write access, detects changes, converts and
// matches. It returns the issue's dispatch records with the checkpoint value
// the caller should advance lastCheck to once the dispatch file has been
// durably written (zero if there is nothing to advance). It neither adds the
// records to the cycle nor commits the checkpoint: the caller takes the
// result whole or not at all.
func (p *Poller) processIssue(ctx context.Context, issue jira.Issue) (pendingCheckpoint, error) {
	pc := pendingCheckpoint{issueKey: issue.Key}
	// Confirm write access before reading the issue's comments and history
	// (ADR 0085, Decision item 1). A failure yields no records: Run warns
	// and goes on, and a cycle in which every issue fails ends in an error.
	if err := p.checkWriteAccess(ctx, issue.Key); err != nil {
		return pendingCheckpoint{}, fmt.Errorf("check write access to %s: %w", issue.Key, err)
	}

	// Read lastCheck.
	lastCheck, err := p.readLastCheck(ctx, issue.Key)
	if err != nil {
		return pendingCheckpoint{}, fmt.Errorf("read lastCheck for %s: %w", issue.Key, err)
	}
	// With SharedJira, the requests held for open steps are read again:
	// the changelog is read from just before the earliest, and of the
	// entries up to lastCheck only the held requests are replayed (ADR 0186
	// items 2 and 5; see readHolds). A hold stays until its step decides.
	readFrom := lastCheck
	var expiredHolds requestHolds
	if p.opts.SharedJira {
		var held requestHolds
		held, expiredHolds, err = p.readHolds(ctx, issue.Key)
		if err != nil {
			return pendingCheckpoint{}, fmt.Errorf("read holds for %s: %w", issue.Key, err)
		}
		pc.holdsWas = maps.Clone(held)
		maps.Copy(pc.holdsWas, expiredHolds)
		pc.holds = held
		if first := held.earliest(); !first.IsZero() && !lastCheck.IsZero() && first.Add(-time.Millisecond).Before(lastCheck) {
			readFrom = first.Add(-time.Millisecond)
		}
	} else {
		// With SharedJira off, holds left from when it was on are
		// cleared with this issue's commit, so turning it on again later
		// replays no request they held (ADR 0186, Migration). The search
		// returned them, so this reads no property.
		held, expired := p.parseHolds(issue.Properties[p.holdsKey()])
		if len(held)+len(expired) > 0 {
			pc.holdsWas = maps.Clone(held)
			maps.Copy(pc.holdsWas, expired)
			pc.holds = requestHolds{}
		}
	}
	replayed := func(e JiraEvent) bool { return readFrom.Before(lastCheck) && !e.UpdatedAt.After(lastCheck) }

	// Detect changes.
	result, err := p.detectChanges(ctx, issue, readFrom)
	if err != nil {
		return pendingCheckpoint{}, fmt.Errorf("detect changes for %s: %w", issue.Key, err)
	}

	// The checkpoint is result.maxSeen and nothing else. maxSeen already
	// covers every inspected entry's timestamp (events are derived from
	// the same filtered entries), and detectChanges clamps it to
	// fetch-start minus a safety margin to close the cross-fetch race —
	// lifting it back up per dispatched event here would exclusively
	// un-clamp it (the pre-clamp value is >= every event timestamp),
	// re-opening permanent loss of an entry created between the two
	// fetches. When the clamp pushes maxSeen at or below the stored
	// lastCheck, skip the advance entirely (return zero) rather than
	// regressing the checkpoint; the next cycle re-detects the same
	// in-margin activity — a harmless, self-correcting duplicate.
	pc.t = result.maxSeen
	if !pc.t.After(lastCheck) {
		pc.t = time.Time{}
	}

	// With SharedJira, the coordination state comes from the whole
	// changelog. One that Jira did not serve to its newest entry could
	// hide a label change, so the issue starts nothing and keeps its
	// lastCheck until it can be read whole (fail closed).
	var coord *coordState
	if p.opts.SharedJira {
		if !result.changelogComplete {
			return pendingCheckpoint{}, fmt.Errorf("its changelog could not be read to the newest entry, so with shared_jira nothing is dispatched for it and its lastCheck is not advanced")
		}
		st := p.coordStateOf(issue, result.changelog, lastCheck)
		coord = &st
		// An issue created at a held request's time was requested by its
		// opened event, which only a first poll produces: produce it again
		// for the replay.
		if readFrom.Before(lastCheck) {
			if created, err := parseJiraTimestamp(issue.Fields.Created); err == nil && pc.holds.heldAt(created) && created.After(readFrom) {
				result.events = append([]JiraEvent{p.openedEvent(issue, created)}, result.events...)
			}
		}
	}

	if len(result.events) == 0 {
		// No routable events, but there may have been changelog entries
		// with unsupported fields; the checkpoint (zero if nothing was
		// seen at all) still needs to advance past them so the poller
		// does not re-scan the same updates every cycle.
		return p.coordinate(ctx, pc, issue, coord, nil, expiredHolds)
	}

	// With SharedJira, coordination labels never start an agent and are
	// never refused (ADR 0186 item 8): drop their events before refusal
	// tracking, the bot filters and matching. The checkpoint already covers
	// them through maxSeen, and admittedBotAdds leaves them out of the ADR
	// 0172 count on its own.
	if p.opts.SharedJira {
		// Of the events replayed for held requests, only those of the held
		// requests' own changes stay; the rest were handled when they were
		// new.
		result.events = slices.DeleteFunc(result.events, func(e JiraEvent) bool {
			return replayed(e) && (e.Type == "comment_added" || !pc.holds.heldAt(e.UpdatedAt))
		})
		result.events = p.dropReservedLabelEvents(result.events)
		names := p.privateNames(ctx, append(slices.Clone(issue.Fields.Labels), changelogLabels(result.changelog)...))
		result.events = withoutPrivateNames(issue.Key, result.events, names)
	} else {
		p.warnMixedMode(result.events)
	}

	// A later change by a bot or by fullsend itself supersedes a refused
	// request, so record each label's last change before filtering events.
	lastChange := lastLabelChangeIDs(result.events)
	events := deduplicate(result.events)

	// Filter bot events (app accounts, automation display names, and
	// the authenticated poller account), except the label additions that
	// ADR 0172 admits, and hold those to the per-issue limit before the
	// event cap and the role lookups below.
	events = p.filterBotEvents(events)
	events = p.limitBotLabelAdds(events, result.botAdds)

	// Drop comments. On Jira a person asks for an agent by adding a label
	// (ADR 0096), so a comment starts nothing; dropping it here keeps it
	// out of the per-issue cap below, where 100 comments could crowd out
	// a label add of the same cycle, and out of the role lookups, where a
	// failed lookup for a comment's actor would hold back the checkpoint.
	// The checkpoint is result.maxSeen, which already covers the dropped
	// comments' timestamps. They can be read again if the checkpoint is
	// held, including when every remaining event fails validation or matching.
	events = dropCommentEvents(events)
	if len(events) == 0 {
		return p.coordinate(ctx, pc, issue, coord, nil, expiredHolds)
	}

	// Cap events dispatched per issue per cycle. A single issue should
	// never legitimately produce this many routable events in one 5-minute
	// cycle; a flood means either a rewound lastCheck replaying history
	// (bounded to one backfill window by readLastCheck, but a busy issue
	// can still hold many changes in that window) or a genuine bulk
	// import. Truncating with a loud WARNING bounds the blast radius —
	// number of agent workflow runs, and thus Actions minutes / model
	// spend / actions:write rate-limit pressure — an attacker or accident
	// can trigger from one issue. The checkpoint still advances past all
	// inspected entries, so overflow is not re-processed next cycle. The
	// cap applies before event validation, so an issue whose capped prefix
	// is all invalid while events beyond the cap would have validated
	// fires Run's all-invalid guard and holds the checkpoint; that failure
	// is loud (this WARNING names the truncation) and bounded —
	// readLastCheck clamps a lastCheck older than the backfill window
	// forward, so the cycle retires within a day rather than looping
	// forever.
	if len(events) > maxEventsPerIssue {
		log.Printf("WARNING: %s produced %d routable events this cycle; capping dispatch at %d (possible lastCheck rewind or bulk change)", issue.Key, len(events), maxEventsPerIssue)
		events = events[:maxEventsPerIssue]
	}

	// Resolve what each event's actor.role needs: the jira lists' group
	// memberships and, only when an event uses it, the project role
	// roster plus per-actor group checks against its role-assigned
	// groups (avoiding the 100-page group/member pagination cap that
	// truncated large groups). Any group lookup failure fails this
	// issue's processing so it's retried next cycle rather than silently
	// dispatching a downgraded role for the failed actor. A roster load
	// failure is a *roleLoadError, which fails the whole cycle in Run.
	if err := p.resolveEventRoles(ctx, events); err != nil {
		var rle *roleLoadError
		if errors.As(err, &rle) {
			return pendingCheckpoint{}, err
		}
		return pendingCheckpoint{}, fmt.Errorf("resolve actor roles for %s: %w", issue.Key, err)
	}

	// Convert, match harness triggers, dispatch. An event that fails
	// validation is skipped rather than retried, so one issue's bad event
	// cannot stall the other issues: the checkpoint advances past all
	// inspected entries once at least one event of the cycle validated.
	// A cycle in which every event fails validation fails the whole
	// cycle in Run instead, holding the checkpoints so those events
	// are retried.
	var records []issueRecord
	for _, event := range events {
		ne := p.toNormalizedEvent(event)
		pc.eventsSeen++
		// fullsend run cannot use an invalid embedded event, so an event
		// that fails validation is skipped here rather than dispatched.
		// An issue served without a labels array never reaches this skip:
		// toNormalizedEvent maps nil labels to an empty list.
		if err := ne.Validate(); err != nil {
			log.Printf("WARNING: skipping event %s for issue %s: %v (Jira issue id %q)", event.Key(), event.IssueKey, err, event.IssueID)
			pc.eventsInvalid++
			continue
		}

		// On the GitLab target, bound state.labels before trigger
		// matching with the same bound the dispatch door applies when
		// encoding (dispatch.LogBoundTransportLabels): a trigger keyed on a
		// label past the bound must not launch an agent whose
		// transported event lacks that label — the silent
		// trigger/payload mismatch the transport bounds exist to
		// prevent. The GitHub target is unchanged: each of its
		// transports carries a record's event whole or not at all (a
		// record over its limit is dropped or refused), so matching on
		// the full label set stays correct there.
		if p.opts.TargetForge == TargetForgeGitLab {
			where := fmt.Sprintf("%s event on %s", event.Type, event.IssueKey)
			ne.State.Labels = dispatch.LogBoundTransportLabels(where, ne.State.Labels)
		}

		if p.matcher != nil {
			matched, matchErr := p.matcher.Match(ctx, &ne)
			if matchErr != nil {
				// Counted beside validation failures so an
				// all-matcher-error cycle fails the run at the
				// guard above instead of advancing behind a
				// green Run.
				log.Printf("WARNING: matching event %s: %v", event.Key(), matchErr)
				pc.eventsMatchErrors++
				continue
			}
			// A replayed event was handled when it was new: only the
			// requests held at its time are taken again, and nothing else
			// is noted.
			if replayed(event) {
				matched = slices.DeleteFunc(matched, func(r DispatchRecord) bool {
					at, held := pc.holds[r.Agent]
					return !held || !at.Equal(event.UpdatedAt)
				})
			} else if len(matched) == 0 && looksLikeRequest(&ne) {
				// Only an event that looks like a request (a person's
				// label add) feeds the no-match warning.
				pc.unmatched = append(pc.unmatched, unmatchedEvent{issueKey: event.IssueKey, event: describeEvent(&ne)})
				if lastChange[event.ChangedLabel] == event.ChangelogID {
					p.noteRefusal(&pc, &ne, event.ChangelogID)
				}
			}
			for _, record := range matched {
				records = append(records, issueRecord{record: record, at: event.UpdatedAt, eventType: event.Type, labelAction: event.LabelAction})
			}
		}
	}

	return p.coordinate(ctx, pc, issue, coord, records, expiredHolds)
}

// coordinate finishes processIssue. With SharedJira (coord set), the
// issue's open steps decide what its records may start (ADR 0186): code
// runs only in target repositories and waits for a target (items 4 and 5),
// triage runs only in the lead repository (items 2 and 3), and this
// repository's candidate: label follows what it has left to do. It runs on
// every look at the issue, with or without new records, so deadlines are
// checked with no change on the issue. Then the records are collapsed and
// capped.
func (p *Poller) coordinate(ctx context.Context, pc pendingCheckpoint, issue jira.Issue, coord *coordState, records []issueRecord, expiredHolds requestHolds) (pendingCheckpoint, error) {
	var code codeOutcome
	if coord != nil {
		now := time.Now()
		// The code requests a repo-finder step serves, read before code
		// gating removes them.
		asked := labelAddedCode(records)
		if t, ok := expiredHolds[agentCode]; ok {
			log.Printf("WARNING: %s: a code request held since %s waited for a target longer than the %s backfill window, so it is dropped; add the request label again once a target is set (ADR 0186)", issue.Key, t.UTC().Format(time.RFC3339), p.opts.FirstPollBackfillWindow)
		}
		var requestAt time.Time
		var err error
		records, code, requestAt, err = p.gateCodeRecords(ctx, issue.Key, coord, records)
		if err != nil {
			return pendingCheckpoint{}, fmt.Errorf("reading its code targets: %w", err)
		}
		switch {
		case (code == codeWaiting || code == codeUntargeted) && !requestAt.IsZero() && (pc.holds[agentCode].IsZero() || requestAt.Before(pc.holds[agentCode])):
			pc.holds[agentCode] = requestAt
		case code == codeHere, code == codeElsewhere:
			delete(pc.holds, agentCode)
		}
		// A step whose hold expired stops this cycle, and this cycle's
		// requests of its kind belong to it: they open no new step.
		p.expireSteps(&pc, issue, coord, expiredHolds, now)
		triage := func() {
			if _, expired := expiredHolds[agentTriage]; expired {
				records = withoutAgent(records, agentTriage)
			} else {
				records = p.gateTriage(ctx, &pc, issue, coord, records, now)
			}
		}
		finder := func() {
			if _, expired := expiredHolds[agentRepoFinder]; !expired {
				records = p.gateRepoFinder(ctx, &pc, issue, coord, records, code, asked, now)
			}
		}
		if repoFinderFirst(pc.holds, code, asked, records) {
			finder()
			triage()
		} else {
			triage()
			finder()
		}
	}

	// One poll cycle starts at most one run per agent for an issue: a new
	// issue's synthetic opened event and its request label otherwise
	// start the same agent twice. Collapsing comes before the cap below,
	// so a collapsed record takes none of the issue's room.
	records = collapseIssueRecords(issue.Key, records)

	// One issue contributes at most 250 records and, in the dispatch file,
	// 768 KB (ADR 0085, Decision item 3). The checkpoint advances past
	// whatever is dropped, as with the event cap above.
	pc.records = p.capIssueRecords(issue.Key, records)
	if coord != nil {
		// A code request the cap dropped has not been acted on: it stays
		// held, and this repository stays a candidate.
		if heldCodeDropped(records, pc.records) {
			if r := firstLabelAddedCode(records); r != nil && (pc.holds[agentCode].IsZero() || r.at.Before(pc.holds[agentCode])) {
				pc.holds[agentCode] = r.at
			}
			code = codeWaiting
		}
		// A lead turn whose run the cap dropped was not dispatched: its run
		// is not recorded, so the next cycle dispatches it.
		for _, agent := range []string{agentTriage, agentRepoFinder} {
			key := runKey(agent)
			if ran, ok := pc.holds[key]; ok && !ran.Equal(pc.holdsWas[key]) &&
				!slices.ContainsFunc(pc.records, func(r DispatchRecord) bool { return r.Agent == agent }) {
				delete(pc.holds, key) // an older run is of an earlier turn and counts for nothing
			}
		}
		p.planCandidate(&pc, coord, code)
	}
	return pc, nil
}

// deduplicate removes duplicate events based on their Key().
func deduplicate(events []JiraEvent) []JiraEvent {
	seen := make(map[string]bool)
	var unique []JiraEvent
	for _, event := range events {
		key := event.Key()
		if seen[key] {
			continue
		}
		seen[key] = true
		unique = append(unique, event)
	}
	return unique
}

// dispatchTarget identifies the run a dispatch record starts.
type dispatchTarget struct {
	agent, role, sourceRepo string
}

// collapseIssueRecords keeps one of an issue's records per agent, role and
// source repository. It prefers a record whose event added a label, because
// only that event makes the run remove the Jira request label
// (removeJiraRequestLabel in internal/cli), then the latest event. Comment
// records are never collapsed, and the kept records stay in order. It logs
// one line per issue naming each agent and how many records it collapsed.
func collapseIssueRecords(issueKey string, records []issueRecord) []issueRecord {
	survivor := make(map[dispatchTarget]int)
	collapsed := make(map[string]int) // agent → records collapsed
	for i, r := range records {
		if r.eventType == "comment_added" {
			continue
		}
		target := dispatchTarget{r.record.Agent, r.record.Role, r.record.SourceRepo}
		j, ok := survivor[target]
		if !ok {
			survivor[target] = i
			continue
		}
		collapsed[r.record.Agent]++
		if preferRecord(r, records[j]) {
			survivor[target] = i
		}
	}
	if len(collapsed) == 0 {
		return records
	}

	kept := make([]issueRecord, 0, len(records))
	for i, r := range records {
		target := dispatchTarget{r.record.Agent, r.record.Role, r.record.SourceRepo}
		if r.eventType == "comment_added" || survivor[target] == i {
			kept = append(kept, r)
		}
	}
	var counts []string
	for _, agent := range slices.Sorted(maps.Keys(collapsed)) {
		counts = append(counts, fmt.Sprintf("%s (%d)", agent, collapsed[agent]))
	}
	log.Printf("%s: collapsed duplicate dispatch records this cycle, one run per agent for an issue: %s", issueKey, strings.Join(counts, ", "))
	return kept
}

// preferRecord reports whether collapseIssueRecords keeps a, which comes
// later in the issue's records, over b: a's event added a label and b's did
// not, or both or neither did and a's event is not older than b's.
func preferRecord(a, b issueRecord) bool {
	aAdded := a.eventType == "label_changed" && a.labelAction == "added"
	bAdded := b.eventType == "label_changed" && b.labelAction == "added"
	if aAdded != bAdded {
		return aAdded
	}
	return !a.at.Before(b.at)
}

// filterBotEvents removes events from bot accounts, including the
// authenticated poller account, so that fullsend's own comments, edits and
// label removals cannot start an agent again (#6835). It keeps the label
// additions that admitsBotEvent admits (ADR 0172).
func (p *Poller) filterBotEvents(events []JiraEvent) []JiraEvent {
	var filtered []JiraEvent
	for _, event := range events {
		if p.actorKind(event) == "bot" && !p.admitsBotEvent(event) {
			continue
		}
		filtered = append(filtered, event)
	}
	return filtered
}

// dropCommentEvents removes comment events, which start no agent on Jira
// (ADR 0096). jiradispatch.Matcher keeps its own guard for direct callers.
func dropCommentEvents(events []JiraEvent) []JiraEvent {
	var kept []JiraEvent
	for _, event := range events {
		if event.Type == "comment_added" {
			continue
		}
		kept = append(kept, event)
	}
	return kept
}

// WriteDispatchFile writes records to path as a dispatch file: a JSON array
// of execution refs, "[]" when there are none, in the format the
// workflow_call shim (reusable-dispatch.yml) reads. The poll and the CLI's
// other writers of the file all use it, so the format has one home.
func WriteDispatchFile(path string, records []DispatchRecord) error {
	if records == nil {
		records = []DispatchRecord{}
	}
	data, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal dispatches: %w", err)
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}
