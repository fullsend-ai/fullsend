package jirapoll

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// RefusalReporter is optionally implemented by an EventMatcher so the
// poller can answer a refused label request. On Jira, fullsend removes the
// label once it has answered the request, by starting the run or by
// refusing it (ADR 0096).
type RefusalReporter interface {
	// RefusedAgents returns the agents whose trigger matches a person's
	// Jira label add but whose role threshold the person does not meet.
	// The poller calls it right after Match, only for an event Match
	// returned no record for.
	RefusedAgents(event *normevent.Event) ([]string, error)
}

// removeLabelTimeout bounds each removal of a refused label, as fullsend
// run bounds the removal of the label that started it.
var removeLabelTimeout = 15 * time.Second

// removeLabelsTimeout bounds all of a cycle's removals together. On a
// GitHub target the poll workflow saves the cycle's dispatch records only
// after the poll step ends, which is after the checkpoints are committed,
// so a Jira that hangs must not run the job out of time first.
var removeLabelsTimeout = time.Minute

// refusedLabel is a label request of one issue that the matcher refused:
// the label to remove, who added it and the agents they may not start.
type refusedLabel struct {
	label  string
	actor  string
	agents []string
}

// labelsLastChanged maps each label to the time of its latest change in
// events. processIssue builds it before it deduplicates events or drops
// bots' events, so every later change counts, a bot's or fullsend's own
// included.
func labelsLastChanged(events []JiraEvent) map[string]time.Time {
	last := make(map[string]time.Time)
	for _, e := range events {
		if e.ChangedLabel != "" && e.UpdatedAt.After(last[e.ChangedLabel]) {
			last[e.ChangedLabel] = e.UpdatedAt
		}
	}
	return last
}

// noteRefusal records ne in pc when the matcher refuses it as a label
// request, so that Run removes the label once it commits pc.
func (p *Poller) noteRefusal(pc *pendingCheckpoint, ne *normevent.Event) {
	r, ok := p.matcher.(RefusalReporter)
	if !ok {
		return
	}
	agents, err := r.RefusedAgents(ne)
	if err != nil {
		log.Printf("WARNING: checking %q on %s for a refused request: %v (the label stays on)", describeEvent(ne), ne.Entity.Key, err)
		return
	}
	if len(agents) == 0 {
		return
	}
	pc.refusedLabels = append(pc.refusedLabels, refusedLabel{label: ne.Transition.Label.Name, actor: ne.Actor.ID, agents: agents})
}

// removeRefusedLabels removes the labels of the refused requests of
// committed, the issues whose checkpoints Run has committed. Run calls it
// after its last commit, so a slow removal holds back no commit, and all
// of its removals together stop at removeLabelsTimeout. A label that
// cannot be removed, or that no time is left for, stays on with a
// WARNING, and the cycle carries on.
func (p *Poller) removeRefusedLabels(ctx context.Context, committed []pendingCheckpoint) {
	ctx, cancelAll := context.WithTimeout(ctx, removeLabelsTimeout)
	defer cancelAll()
	for _, pc := range committed {
		for _, rl := range pc.refusedLabels {
			agents := strings.Join(rl.agents, ", ")
			if err := ctx.Err(); err != nil {
				log.Printf("WARNING: %s may not start %s, and label %q stays on %s: no time was left to remove it (%v)", rl.actor, agents, rl.label, pc.issueKey, err)
				continue
			}
			rctx, cancel := context.WithTimeout(ctx, removeLabelTimeout)
			err := p.client.RemoveIssueLabel(rctx, pc.issueKey, rl.label)
			cancel()
			if err != nil {
				log.Printf("WARNING: %s may not start %s, and removing label %q from %s failed: %v", rl.actor, agents, rl.label, pc.issueKey, err)
				continue
			}
			// RemoveIssueLabel also succeeds when the label is already off, so
			// the line states the outcome, as fullsend issues remove-label does.
			log.Printf("WARNING: %s may not start %s, so label %q is not on %s", rl.actor, agents, rl.label, pc.issueKey)
		}
	}
}
