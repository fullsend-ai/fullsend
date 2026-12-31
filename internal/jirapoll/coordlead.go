package jirapoll

import (
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strconv"
	"time"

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
	MinSharedBackfillWindow = 24 * time.Hour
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

// evalStep reads the step of agent that a request made at request opened,
// at now, from the issue's coordination state (ADR 0186 items 2 and 3).
// Candidates register for registrationWindow; after that, the earliest
// lead: label the shared account added leads for leaseDuration. A lead:
// added while another lease is live never leads. A lease removed by the
// shared account before it ends is a release, and the step is done; any
// other end is a failed turn. The step stops for a person once
// fs:<agent>:needs-human is added after the request, and must stop after
// maxFailedTurns failed turns. Lead turns from before registration closed
// belong to earlier requests and count for nothing.
func evalStep(st *coordState, agent string, request, now time.Time, self string) stepView {
	if t, ok := st.needsHuman[agent]; ok && !t.Before(request) {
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

// gateTriage applies the triage step of a shared issue to the cycle's
// records (ADR 0186 items 2 and 3). Triage runs only in the lead, in two
// cycles: after registration closes, a registered candidate that finds no
// live lease adds its lead: label after the commit; a later cycle that
// finds that label the earliest live lease dispatches triage once for the
// turn, if the rest of the lease covers the run, and records the turn in
// the holds with the commit, so a turn whose dispatch did not happen
// dispatches again and a repository that lost the race never does. The
// triage request stays held while the step is open, so a later lead can run
// it again; it is released when the step is done or stops. A new triage
// request after a finished step opens a new step; requests during an open
// step join it. A step that cannot finish stops with fs:triage:needs-human
// and a comment.
func (p *Poller) gateTriage(pc *pendingCheckpoint, issue jira.Issue, st *coordState, records []issueRecord, expiredHolds requestHolds, now time.Time) []issueRecord {
	kept := withoutAgent(records, agentTriage)
	if t, ok := expiredHolds[agentTriage]; ok {
		// The step's requests, including any of this cycle, end with it;
		// the comment asks for a new request.
		p.stopStep(pc, issue, st, agentTriage, fmt.Sprintf("the step opened at %s was not done within the %s backfill window", t.UTC().Format(time.RFC3339), p.opts.FirstPollBackfillWindow))
		p.endStep(pc, st, now)
		return kept
	}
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
			p.cleanOwnLead(pc, st, nil, now)
			return records
		}
		request = asked[0]
		delete(pc.holds, runKey(agentTriage)) // a new step has had no run
	}

	v := evalStep(st, agentTriage, request, now, p.selfRepoID)
	if v.state == stepDone || v.state == stepStopped {
		// A request after the step ended opens a new step.
		if i := slices.IndexFunc(asked, func(t time.Time) bool { return t.After(v.ended) }); i >= 0 {
			request = asked[i]
			delete(pc.holds, runKey(agentTriage)) // a new step has had no run
			v = evalStep(st, agentTriage, request, now, p.selfRepoID)
		}
	}

	switch v.state {
	case stepDone, stepStopped:
		p.endStep(pc, st, now)
		return kept
	case stepExhausted:
		p.stopStep(pc, issue, st, agentTriage, v.reason)
		p.endStep(pc, st, now)
		return kept
	}
	pc.holds[agentTriage] = request
	run := slices.DeleteFunc(slices.Clone(records), func(r issueRecord) bool { return r.record.Agent != agentTriage || r.at.Before(request) })

	switch v.state {
	case stepRegistering:
		p.cleanOwnLead(pc, st, &leadTurn{}, now)
		return kept
	case stepOtherLeads:
		p.cleanOwnLead(pc, st, &v.leader, now)
		return kept
	case stepLeading:
		if ran, ok := pc.holds[runKey(agentTriage)]; ok && ran.Equal(v.leader.addedAt) {
			return kept // this turn's run was dispatched
		}
		if len(run) == 0 {
			log.Printf("WARNING: %s: this repository leads the triage step, but its request of %s could not be read again; it waits", issue.Key, request.UTC().Format(time.RFC3339))
			return kept
		}
		left := leaseEnd(v.leader).Sub(now)
		for _, r := range run {
			if need := runNeeds(r.record); need > left {
				log.Printf("WARNING: %s: the %s left of this repository's triage lease does not cover a run of up to %s; it waits for the next turn", issue.Key, left.Round(time.Minute), need)
				return kept
			}
		}
		pc.holds[runKey(agentTriage)] = v.leader.addedAt
		log.Printf("%s: this repository leads the triage step (turn %d) and starts triage", issue.Key, v.failed+1)
		return append(kept, run...)
	}

	// No lease is live. Only a registered candidate may take the lead; this
	// repository registers now and may lead later, unless no repository has
	// taken the lead for a whole lease.
	if _, registered := st.candidateAt(p.selfRepoID); !registered {
		if v.overdue {
			p.stopStep(pc, issue, st, agentTriage, "no eligible repository took the lead within one lease")
			p.endStep(pc, st, now)
		}
		return kept
	}
	for _, r := range run {
		if need := runNeeds(r.record); need > leaseDuration {
			p.stopStep(pc, issue, st, agentTriage, fmt.Sprintf("a triage run can take up to %s, longer than the %s lead lease", need, leaseDuration))
			p.endStep(pc, st, now)
			return kept
		}
	}
	p.takeLead(pc, st)
	log.Printf("%s: this repository takes the triage lead (turn %d)", issue.Key, v.failed+1)
	if v.failed > 0 {
		p.markRetry(pc, st, v.failed)
	}
	return kept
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

// endStep releases the triage step's request and run, and cleans up this
// repository's lead: label.
func (p *Poller) endStep(pc *pendingCheckpoint, st *coordState, now time.Time) {
	delete(pc.holds, agentTriage)
	delete(pc.holds, runKey(agentTriage))
	p.cleanOwnLead(pc, st, nil, now)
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
// it no longer holds a lease: a turn that ended, or one added while
// another lease was live. live is the step's live lease; nil means no
// step is open, and then a turn still within its lease stays, so a run in
// progress can finish and release it.
func (p *Poller) cleanOwnLead(pc *pendingCheckpoint, st *coordState, live *leadTurn, now time.Time) {
	own, ok := ownLeadTurn(st, p.selfRepoID)
	switch {
	case !ok:
		return
	case live == nil && leaseEnd(own).After(now):
		return
	case live != nil && live.repo == p.selfRepoID && live.removedAt.IsZero():
		return // this repository's lease is live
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

// stopStep stops the step of agent for a person (ADR 0186 item 3): it adds
// fs:<agent>:needs-human after the commit and, only while the label is not
// on the issue, a comment that says why, and logs a WARNING. Adding the
// label again changes nothing.
func (p *Poller) stopStep(pc *pendingCheckpoint, issue jira.Issue, st *coordState, agent, reason string) {
	label := needsHumanLabel(agent)
	log.Printf("WARNING: %s: the shared %s step stops for a person: %s; adding %s (ADR 0186)", issue.Key, agent, reason, label)
	if slices.ContainsFunc(issue.Fields.Labels, func(l string) bool { a, ok := parseNeedsHumanLabel(l); return ok && a == agent }) {
		return
	}
	pc.coordWrites = append(pc.coordWrites, coordWrite{label: label, add: true})
	value, _ := json.Marshal(map[string]string{"agent": agent, "reason": reason})
	pc.coordComments = append(pc.coordComments, coordComment{
		label:      label,
		body:       fmt.Sprintf("Fullsend stopped the %s step for this issue and needs a person: %s. Ask for %s again to start a new step.", agent, reason, agent),
		properties: []jira.CommentProperty{{Key: "fullsend.coordination.stopped", Value: value}},
	})
}

// coordComment is a comment the poller posts on an issue after the commit.
type coordComment struct {
	label      string // posted only once this label was added in the same pass
	body       string
	properties []jira.CommentProperty
}
