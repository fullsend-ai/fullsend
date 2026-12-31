package jirapoll

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strconv"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// The deadlines of a shared step (ADR 0186 items 2 and 3).
const (
	// registrationWindow is how long after a request candidates register
	// before any of them may take the lead.
	registrationWindow = 15 * time.Minute
	// leaseDuration is how long a lead: label holds the lead.
	leaseDuration = 75 * time.Minute
	// maxFailedTurns is how many lead turns may fail before the step
	// stops for a person.
	maxFailedTurns = 5
	// MinSharedBackfillWindow is the shortest backfill window shared_jira
	// works with: a held request expires after one window (ADR 0186).
	MinSharedBackfillWindow = config.MinSharedJiraBackfillWindowHours * time.Hour
)

// stepState is where a step of a shared issue stands for one repository.
type stepState int

const (
	stepRegistering stepState = iota // candidates register; nobody may lead yet
	stepFree                         // no lease is live: an eligible candidate may take the lead
	stepLeading                      // this repository holds the live lease
	stepOtherLeads                   // another repository holds the live lease
	stepDone                         // the lead released its lease: the step is done
	stepStopped                      // fs:<agent>:needs-human was added after the request
	stepExhausted                    // the step must stop now; reason says why
)

// stepView is evalStep's reading of a step.
type stepView struct {
	state  stepState
	leader leadTurn  // the live lease, or the last turn that held the lead
	failed int       // lead turns that ended without a release
	ended  time.Time // when the step was done or stopped
	// overdue reports, in stepFree, that no repository has taken the lead
	// for one lease since registration closed or the last lease ended.
	overdue bool
	reason  string // in stepExhausted
}

// leaseEnd returns when turn t stopped leading: its removal, or the end of
// its lease if that came first or it is still on the issue.
func leaseEnd(t leadTurn) time.Time {
	expiry := t.addedAt.Add(leaseDuration)
	if !t.removedAt.IsZero() && t.removedAt.Before(expiry) {
		return t.removedAt
	}
	return expiry
}

// released reports whether the shared account removed turn t's lead: label
// before its lease ended: the lead finished its step.
func released(t leadTurn) bool {
	return t.removedBySelf && !t.removedAt.IsZero() && t.removedAt.Before(t.addedAt.Add(leaseDuration))
}

// evalStep reads the step of agent that started at request, at now, from
// the issue's coordination state (ADR 0186 items 2 and 3).
// Candidates register for registrationWindow; after that, the earliest
// lead: label the shared account added leads for leaseDuration. A lead:
// added while another lease is live never leads. A lease removed by the
// shared account before it ends is a release, and the step is done; any
// other end is a failed turn. The step stops for a person once
// fs:<agent>:needs-human is first added after the request, and must stop after
// maxFailedTurns failed turns. Lead turns from before registration closed
// belong to earlier requests and count for nothing.
func evalStep(st *coordState, agent string, request, now time.Time, self string) stepView {
	if t, ok := st.stoppedSince(agent, request); ok {
		return stepView{state: stepStopped, ended: t}
	}
	regClose := request.Add(registrationWindow)
	var v stepView
	var leader *leadTurn
	for _, t := range st.leads {
		if t.addedAt.Before(regClose) {
			continue
		}
		if leader != nil && t.addedAt.Before(leaseEnd(*leader)) {
			continue // added while a lease was live: never leads
		}
		if leader != nil {
			if released(*leader) {
				return stepView{state: stepDone, leader: *leader, failed: v.failed, ended: leaseEnd(*leader)}
			}
			v.failed++
		}
		turn := t
		leader = &turn
	}
	if leader != nil {
		v.leader = *leader
		if leaseEnd(*leader).After(now) {
			v.state = stepOtherLeads
			if leader.repo == self {
				v.state = stepLeading
			}
			return v
		}
		if released(*leader) {
			return stepView{state: stepDone, leader: *leader, failed: v.failed, ended: leaseEnd(*leader)}
		}
		v.failed++
	}
	if v.failed >= maxFailedTurns {
		v.state, v.reason = stepExhausted, fmt.Sprintf("%d lead turns failed", v.failed)
		return v
	}
	if now.Before(regClose) {
		v.state = stepRegistering
		return v
	}
	since := regClose
	if leader != nil {
		since = leaseEnd(*leader)
	}
	v.state = stepFree
	v.overdue = !now.Before(since.Add(leaseDuration))
	return v
}

// runSetupMargin is the time a dispatched run may take to start, beyond
// its own budget, that a lead's lease must still cover.
const runSetupMargin = 10 * time.Minute

// stepStart returns when the step of agent started: its request, or, for
// a step that waited for the other step, when that step ended
// (startKey). repo-finder's hold is its start.
func stepStart(h requestHolds, agent string) time.Time {
	start := h[agent]
	if s, ok := h[startKey(agent)]; ok && s.After(start) {
		start = s
	}
	return start
}

// gateTriage applies the triage step of a shared issue to the cycle's
// records (ADR 0186 items 2 and 3). Triage runs only in the lead (see
// driveStep). The triage request stays held while the step is open, so a
// later lead can run it again; it is released when the step is done or
// stops. A new triage request after a finished step opens a new step;
// requests during an open step join it. One step is open per issue,
// because a lead: label names no step: a triage request that comes while
// the repo-finder step is open waits, and its step starts when that step
// ends.
func (p *Poller) gateTriage(ctx context.Context, pc *pendingCheckpoint, issue jira.Issue, st *coordState, records []issueRecord, now time.Time) []issueRecord {
	kept := withoutAgent(records, agentTriage)
	_, finderOpen := pc.holds[agentRepoFinder]
	request, held := pc.holds[agentTriage]
	var asked []time.Time // the times of this cycle's triage records
	for _, r := range records {
		if r.record.Agent == agentTriage {
			asked = append(asked, r.at)
		}
	}
	slices.SortFunc(asked, time.Time.Compare)
	if !held {
		if len(asked) == 0 {
			if !finderOpen { // an open repo-finder step cleans up its own lead
				p.cleanOwnLead(pc, st, false, now)
			}
			return records
		}
		request = asked[0]
		delete(pc.holds, runKey(agentTriage)) // a new step has had no run
		delete(pc.holds, startKey(agentTriage))
	}
	if finderOpen {
		pc.holds[agentTriage] = request
		log.Printf("%s: a triage request waits for the open repo-finder step; one step runs at a time (ADR 0186)", issue.Key)
		return kept
	}

	start := stepStart(pc.holds, agentTriage)
	if start.Before(request) {
		start = request
	}
	v := evalStep(st, agentTriage, start, now, p.selfRepoID)
	if v.state == stepDone || v.state == stepStopped {
		// A request after the step ended opens a new step.
		if i := slices.IndexFunc(asked, func(t time.Time) bool { return t.After(v.ended) }); i >= 0 {
			request, start = asked[i], asked[i]
			delete(pc.holds, runKey(agentTriage)) // a new step has had no run
			delete(pc.holds, startKey(agentTriage))
			v = evalStep(st, agentTriage, start, now, p.selfRepoID)
		}
	}
	if v.state != stepDone && v.state != stepStopped {
		pc.holds[agentTriage] = request
	}
	run := slices.DeleteFunc(slices.Clone(records), func(r issueRecord) bool { return r.record.Agent != agentTriage || r.at.Before(request) })
	return append(kept, p.driveStep(ctx, pc, issue, st, agentTriage, start, v, run, now)...)
}

// driveStep applies the open step of agent that started at start, read as
// v, to the cycle, and returns the records its lead dispatches (ADR 0186
// items 2, 3 and 7). The lead runs in two cycles: after registration
// closes, a registered candidate that may lead and finds no live lease
// adds its lead: label after the commit; a later cycle that finds that
// label the earliest live lease dispatches run once for the turn, if the
// rest of the lease covers it, and records the turn in the holds with the
// commit, so a turn whose dispatch did not happen dispatches again and a
// repository that lost the race never does. A step that cannot finish
// stops with fs:<agent>:needs-human and a comment; it stays open until the
// label's addition is in the changelog, so every candidate reads the same
// end.
func (p *Poller) driveStep(ctx context.Context, pc *pendingCheckpoint, issue jira.Issue, st *coordState, agent string, start time.Time, v stepView, run []issueRecord, now time.Time) []issueRecord {
	switch v.state {
	case stepDone, stepStopped:
		p.closeStep(pc, st, agent, v.ended, now)
		return nil
	case stepExhausted:
		p.stopStep(pc, issue, st, agent, start, v.reason)
		return nil
	case stepRegistering:
		p.cleanOwnLead(pc, st, true, now)
		return nil
	case stepOtherLeads:
		p.cleanOwnLead(pc, st, true, now)
		return nil
	case stepLeading:
		key := runKey(agent)
		if ran, ok := pc.holds[key]; ok && ran.Equal(v.leader.addedAt) {
			return nil // this turn's run was dispatched
		}
		if len(run) == 0 {
			log.Printf("WARNING: %s: this repository leads the %s step, but its request of %s could not be read again; it waits", issue.Key, agent, start.UTC().Format(time.RFC3339))
			return nil
		}
		left := leaseEnd(v.leader).Sub(now)
		for _, r := range run {
			if need := runNeeds(r.record); need > left {
				log.Printf("WARNING: %s: the %s left of this repository's %s lease does not cover a run of up to %s; it waits for the next turn", issue.Key, left.Round(time.Minute), agent, need)
				return nil
			}
		}
		// Each run carries its turn, which it confirms before it writes
		// (CheckLease), so a run that starts late never writes for a
		// newer turn.
		for i := range run {
			payload, err := withRunTurn(run[i].record.EventPayload, agent, start, v.leader.addedAt)
			if err != nil {
				log.Printf("WARNING: %s: the %s run cannot name its lead turn: %v; it waits", issue.Key, agent, err)
				return nil
			}
			run[i].record.EventPayload = payload
		}
		pc.holds[key] = v.leader.addedAt
		log.Printf("%s: this repository leads the %s step (turn %d) and starts %s", issue.Key, agent, v.failed+1, agent)
		return run
	}

	// No lease is live. Only a registered candidate that may lead takes
	// the lead; this repository registers now and may lead later, unless
	// no repository has taken the lead for a whole lease.
	_, registered := st.candidateAt(p.selfRepoID)
	if !registered || !p.mayLead(ctx, agent, st, start.Add(registrationWindow)) {
		if v.overdue {
			p.stopStep(pc, issue, st, agent, start, "no eligible repository took the lead within one lease")
		}
		return nil
	}
	for _, r := range run {
		if need := runNeeds(r.record); need > leaseDuration {
			p.stopStep(pc, issue, st, agent, start, fmt.Sprintf("a %s run can take up to %s, longer than the %s lead lease", agent, need, leaseDuration))
			return nil
		}
	}
	p.takeLead(pc, st)
	log.Printf("%s: this repository takes the %s lead (turn %d)", issue.Key, agent, v.failed+1)
	if v.failed > 0 {
		p.markRetry(pc, st, v.failed)
	}
	return nil
}

// unknownRunMinutes is the budget runNeeds assumes for a record that does
// not state one: the default harness timeout_minutes
// (jiradispatch.DefaultTimeoutMinutes).
const unknownRunMinutes = 30

// runNeeds is how much of a lease a run of record needs: its budget and
// the time it may take to start.
func runNeeds(r DispatchRecord) time.Duration {
	minutes := r.RunMinutes
	if minutes <= 0 {
		minutes = unknownRunMinutes
	}
	return time.Duration(minutes)*time.Minute + runSetupMargin
}

// endStep releases the holds of agent's step, and cleans up this
// repository's lead: label.
func (p *Poller) endStep(pc *pendingCheckpoint, st *coordState, agent string, now time.Time) {
	delete(pc.holds, agent)
	delete(pc.holds, runKey(agent))
	delete(pc.holds, startKey(agent))
	p.cleanOwnLead(pc, st, false, now)
}

// closeStep ends agent's step, which ended at ended: a time in the issue's
// changelog that every candidate reads alike. A step of the other kind
// that waits for it starts then, no earlier than its own request.
func (p *Poller) closeStep(pc *pendingCheckpoint, st *coordState, agent string, ended, now time.Time) {
	p.endStep(pc, st, agent, now)
	if pc.stepEnded == nil {
		pc.stepEnded = map[string]time.Time{}
	}
	pc.stepEnded[agent] = ended
	if agent == agentRepoFinder {
		if _, waiting := pc.holds[agentTriage]; waiting && ended.After(stepStart(pc.holds, agentTriage)) {
			pc.holds[startKey(agentTriage)] = ended
		}
	}
}

// expireSteps stops the steps whose holds expired this cycle before either
// step is gated, so a triage step that waited for repo-finder is gated from
// when that step ended.
func (p *Poller) expireSteps(pc *pendingCheckpoint, issue jira.Issue, st *coordState, expiredHolds requestHolds, now time.Time) {
	for _, agent := range []string{agentRepoFinder, agentTriage} {
		if t, ok := expiredHolds[agent]; ok {
			p.expireStep(pc, issue, st, agent, t, now)
		}
	}
}

// expireStep stops agent's step, held since held and not done within the
// backfill window, and ends it: its hold has expired. The comment asks for
// a new request. The step ends when its hold expired, a time every
// candidate reads alike, so a waiting step of the other kind starts then.
func (p *Poller) expireStep(pc *pendingCheckpoint, issue jira.Issue, st *coordState, agent string, held, now time.Time) {
	p.stopStep(pc, issue, st, agent, held, fmt.Sprintf("the step held since %s was not done within the %s backfill window", held.UTC().Format(time.RFC3339), p.opts.FirstPollBackfillWindow))
	p.closeStep(pc, st, agent, held.Add(p.opts.FirstPollBackfillWindow), now)
}

// takeLead queues this repository's lead: label for after the commit,
// removing first a stale one still on the issue: adding a label the issue
// has records nothing in the changelog.
func (p *Poller) takeLead(pc *pendingCheckpoint, st *coordState) {
	if ownLeadOn(st, p.selfRepoID) {
		pc.coordWrites = append(pc.coordWrites, coordWrite{kind: coordLead})
	}
	pc.coordWrites = append(pc.coordWrites, coordWrite{kind: coordLead, add: true})
}

// ownLeadOn reports whether repo's lead: label is on the issue.
func ownLeadOn(st *coordState, repo string) bool {
	_, ok := ownLeadTurn(st, repo)
	return ok
}

// ownLeadTurn returns the turn of repo's lead: label on the issue.
func ownLeadTurn(st *coordState, repo string) (leadTurn, bool) {
	for _, t := range st.leads {
		if t.repo == repo && t.removedAt.IsZero() {
			return t, true
		}
	}
	return leadTurn{}, false
}

// cleanOwnLead removes this repository's lead: label after the commit when
// it no longer holds a lease. Within an open step that this repository
// does not lead (open), any lead: label of its own is a turn that ended or
// one added while another lease was live. With no step open, a turn still
// within its lease stays, so a run in progress can finish and release it.
func (p *Poller) cleanOwnLead(pc *pendingCheckpoint, st *coordState, open bool, now time.Time) {
	own, ok := ownLeadTurn(st, p.selfRepoID)
	if !ok || (!open && leaseEnd(own).After(now)) {
		return
	}
	pc.coordWrites = append(pc.coordWrites, coordWrite{kind: coordLead})
}

// markRetry shows on the issue how many lead turns failed with
// retry:<failed>, replacing an older retry: label (ADR 0186: display only).
func (p *Poller) markRetry(pc *pendingCheckpoint, st *coordState, failed int) {
	want := strconv.Itoa(failed)
	for value := range st.retries {
		if value != want {
			pc.coordWrites = append(pc.coordWrites, coordWrite{label: coordRetry + ":" + value})
		}
	}
	if _, ok := st.retries[want]; !ok {
		pc.coordWrites = append(pc.coordWrites, coordWrite{label: coordRetry + ":" + want, add: true})
	}
}

// stopProperty is the comment property that marks the comment explaining
// a stop, with the step it stopped (ADR 0186 item 3).
const stopProperty = "fullsend.coordination.stopped"

// stopStep stops the step of agent that started at start for a person (ADR
// 0186 item 3): it posts a comment that says why and then adds
// fs:<agent>:needs-human, after the commit, and logs a WARNING. The comment
// carries the step in stopProperty and goes first, so a failed label write
// never leaves a stop unexplained, and a step that was explained already is
// not explained again (see postStopComments). A label still on the issue
// from an earlier step is removed and added again, so the changelog records
// when this step stopped. The step stays open until that addition is in the
// changelog, so a stop whose writes failed is made again.
func (p *Poller) stopStep(pc *pendingCheckpoint, issue jira.Issue, st *coordState, agent string, start time.Time, reason string) {
	label := needsHumanLabel(agent)
	if pc.stopping == nil {
		pc.stopping = map[string]bool{}
	}
	pc.stopping[agent] = true
	log.Printf("WARNING: %s: the shared %s step stops for a person: %s; adding %s (ADR 0186)", issue.Key, agent, reason, label)
	value, _ := json.Marshal(stopMark{Agent: agent, Step: start.UTC().Format(time.RFC3339Nano), Reason: reason})
	pc.coordComments = append(pc.coordComments, coordComment{
		stopLabel:  label,
		body:       stopCommentBody(agent, reason),
		properties: []jira.CommentProperty{{Key: stopProperty, Value: value}},
	})
	if i := slices.IndexFunc(issue.Fields.Labels, func(l string) bool { a, ok := parseNeedsHumanLabel(l); return ok && a == agent }); i >= 0 {
		pc.coordWrites = append(pc.coordWrites, coordWrite{label: issue.Fields.Labels[i]}, coordWrite{label: label, add: true})
		return
	}
	pc.coordWrites = append(pc.coordWrites, coordWrite{label: label, add: true})
}

// stopCommentBody is the comment that explains the stop of agent's step.
func stopCommentBody(agent, reason string) string {
	return fmt.Sprintf("Fullsend stopped the %s step for this issue and needs a person: %s. Ask for %s again to start a new step.", agent, reason, agent)
}

// stopMark is the value of stopProperty.
type stopMark struct {
	Agent  string `json:"agent"`
	Step   string `json:"step"`
	Reason string `json:"reason,omitempty"`
}

// coordComment is a comment the poller posts on an issue after the commit.
type coordComment struct {
	label string // posted only once this label was added in the same pass
	// stopLabel marks a stop comment (stopStep): it is posted before its
	// label, unless the shared account already explained the step, and
	// the label is not written when the comment could not be posted.
	stopLabel  string
	body       string
	properties []jira.CommentProperty
}
