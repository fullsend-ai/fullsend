package jirapoll

import (
	"context"
	"log"
	"slices"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// repoFinderRunMinutes is the longest a repo-finder run takes: the shipped
// harness's timeout_minutes (20) for each of its two validation
// iterations. The poller never loads that harness, since repo-finder has
// no trigger, so the budget is fixed here.
const repoFinderRunMinutes = 40

// repoFinderRole is the role repo-finder runs with: the triage app's.
const repoFinderRole = "triage"

// gateRepoFinder applies the repo-finder step of a shared issue to the
// cycle (ADR 0186 items 2, 5, 6 and 7). A code request with no target
// opens the step, and its lead runs repo-finder, dispatched from the code
// request it serves, under the rules of driveStep; only a repository that
// mayLead allows takes that lead. One step is open per issue: while the
// triage step is open, the code request waits, and the repo-finder step
// starts when triage's ends. The step's hold is its start. It ends when its
// lead releases the lease or it stops, and also once nothing is left for it
// to do (see finishRepoFinder); a code request after it ended opens a new
// step. code is what the cycle's code requests mean
// here; asked are those requests, oldest first.
func (p *Poller) gateRepoFinder(ctx context.Context, pc *pendingCheckpoint, issue jira.Issue, st *coordState, records []issueRecord, code codeOutcome, asked []issueRecord, now time.Time) []issueRecord {
	untargeted := code == codeUntargeted && len(asked) > 0
	start, held := pc.holds[agentRepoFinder]
	switch {
	case held && code != codeUntargeted:
		p.finishRepoFinder(pc, st, start, now)
		return records
	case !held && !untargeted:
		return records
	case !held:
		if _, open := pc.holds[agentTriage]; open {
			log.Printf("%s: a code request with no target waits for the open triage step before repo-finder runs; one step runs at a time (ADR 0186)", issue.Key)
			return records
		}
		start = asked[0].at
		if e, ok := pc.stepEnded[agentTriage]; ok && e.After(start) {
			start = e
		}
		delete(pc.holds, runKey(agentRepoFinder)) // a new step has had no run
	}

	v := evalStep(st, agentRepoFinder, start, now, p.selfRepoID)
	if (v.state == stepDone || v.state == stepStopped) && untargeted {
		// A code request after the step ended opens a new step.
		if i := slices.IndexFunc(asked, func(r issueRecord) bool { return r.at.After(v.ended) }); i >= 0 {
			start = asked[i].at
			delete(pc.holds, runKey(agentRepoFinder))
			v = evalStep(st, agentRepoFinder, start, now, p.selfRepoID)
		}
	}
	if v.state != stepDone && v.state != stepStopped {
		pc.holds[agentRepoFinder] = start
	}
	var run []issueRecord
	if r, ok := servedRequest(asked, start); ok {
		run = []issueRecord{repoFinderRecord(r)}
	}
	return append(records, p.driveStep(ctx, pc, issue, st, agentRepoFinder, start, v, run, now)...)
}

// repoFinderFirst reports whether the repo-finder step opens before the
// triage step this cycle: with no step open, a code request with no target
// that was made before the cycle's first triage request comes first, as it
// would for a repository that polled between the two (ADR 0186 item 2).
// Steps are served in the order of their requests in the changelog, so
// every candidate opens the same step whatever its poll phase; a tie goes
// to triage. code is what the cycle's code requests mean here; asked are
// those requests, oldest first.
func repoFinderFirst(holds requestHolds, code codeOutcome, asked, records []issueRecord) bool {
	if code != codeUntargeted || len(asked) == 0 {
		return false
	}
	for _, agent := range []string{agentTriage, agentRepoFinder} {
		if _, open := holds[agent]; open {
			return false
		}
	}
	return !slices.ContainsFunc(records, func(r issueRecord) bool {
		return r.record.Agent == agentTriage && !asked[0].at.Before(r.at)
	})
}

// finishRepoFinder ends the open repo-finder step that started at start
// once nothing is left for it to do: targets are set, the repository field
// is invalid, or the code request is no longer held. It ends at a time in
// the changelog that every candidate reads alike, so a triage step that
// waited for it starts at the same moment everywhere: when its lead
// released the lease or the step stopped, else when its last lead turn
// ended, else at its start. While a lease is live the step stays open,
// since a run under it may still be writing; a lease of this repository
// whose run was not dispatched is released.
func (p *Poller) finishRepoFinder(pc *pendingCheckpoint, st *coordState, start, now time.Time) {
	v := evalStep(st, agentRepoFinder, start, now, p.selfRepoID)
	switch v.state {
	case stepLeading:
		if ran, ok := pc.holds[runKey(agentRepoFinder)]; !ok || !ran.Equal(v.leader.addedAt) {
			pc.coordWrites = append(pc.coordWrites, coordWrite{kind: coordLead})
		}
		return
	case stepOtherLeads:
		p.cleanOwnLead(pc, st, true, now)
		return
	case stepDone, stepStopped:
		p.closeStep(pc, st, agentRepoFinder, v.ended, now)
		return
	}
	ended := start
	if !v.leader.addedAt.IsZero() && leaseEnd(v.leader).After(ended) {
		ended = leaseEnd(v.leader)
	}
	p.closeStep(pc, st, agentRepoFinder, ended, now)
}

// servedRequest returns the code request a repo-finder step that started
// at start serves: the last one made by then, else the first.
func servedRequest(asked []issueRecord, start time.Time) (issueRecord, bool) {
	if len(asked) == 0 {
		return issueRecord{}, false
	}
	served := asked[0]
	for _, r := range asked[1:] {
		if r.at.After(start) {
			break
		}
		served = r
	}
	return served, true
}

// repoFinderRecord is the repo-finder run that the code request code
// starts: the same event, for repo-finder.
func repoFinderRecord(code issueRecord) issueRecord {
	r := code
	r.record.Agent = agentRepoFinder
	r.record.Role = repoFinderRole
	r.record.RunMinutes = repoFinderRunMinutes
	return r
}
