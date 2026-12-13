package jirapoll

import (
	"context"
	"errors"
	"log"
	"slices"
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

// refusedLabel is a label request of one issue that the matcher refused:
// the label to remove, the ID of the changelog entry that added it, who
// added it and the agents they may not start.
type refusedLabel struct {
	label  string
	entry  string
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

// noteRefusal records ne, read from the changelog entry with ID entryID,
// in pc when the matcher refuses it as a label request, so that Run removes
// the label once it commits pc.
func (p *Poller) noteRefusal(pc *pendingCheckpoint, ne *normevent.Event, entryID string) {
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
	pc.refusedLabels = append(pc.refusedLabels, refusedLabel{label: ne.Transition.Label.Name, entry: entryID, actor: ne.Actor.ID, agents: agents})
}

// errLabelOff reports that the label's last change took it off the issue,
// for example another repository's poller answering the same request, so
// there is nothing left to remove.
var errLabelOff = errors.New("the label is off")

// checkRefusalStands reads the issue and its changelog again just before
// rl's label is removed. It returns nil only when the issue is still in a
// project the poll reads, and the whole changelog shows rl's entry as the
// label's last change, and errLabelOff when that last change took the label
// off. Jira lists the changelog oldest first, so the order of the entries
// decides, also between changes in the same second.
func (p *Poller) checkRefusalStands(ctx context.Context, issueKey string, rl refusedLabel) error {
	// Jira keeps an issue's old key after it moves to another project, so
	// the key reaches the issue in a project this poll does not read.
	issue, err := p.client.GetIssue(ctx, issueKey)
	if err != nil {
		return err
	}
	if issue == nil || issue.Fields.Project == nil || !slices.Contains(p.opts.JiraProjects, issue.Fields.Project.Key) {
		return errors.New("the issue is not in a project this poll reads")
	}
	changelog, complete, err := p.client.ListChangelogWithCompleteness(ctx, issueKey)
	if err != nil {
		return err
	}
	if !complete {
		return errors.New("the issue's history is too long to read in full")
	}
	last, on := "", false
	for _, e := range changelog {
		for _, item := range e.Items {
			if item.Field != "labels" {
				continue
			}
			if before, after := parseLabels(item.FromString)[rl.label], parseLabels(item.ToString)[rl.label]; before != after {
				last, on = e.ID, after
			}
		}
	}
	switch {
	case last != "" && last == rl.entry:
		return nil
	case last != "" && !on:
		return errLabelOff
	}
	return errors.New("the request is not the label's last change")
}

// removeRefusedLabels removes the labels of the refused requests of
// committed, the issues whose checkpoints Run has committed. Run calls it
// after its last commit, so a slow removal holds back no commit. On a
// GitHub target without a Dispatcher the poll workflow saves the cycle's
// dispatch records only after the poll step ends, so a Jira that hangs must
// not run the job out of time first: each removal, with the reads that
// check it, stops after RemoveLabelTimeout, all of them together after
// RemoveLabelsTimeout, and none runs past stop. A label whose request no
// longer stands, that cannot be removed, or that no time is left for, is
// left as it is with a WARNING, and the cycle carries on.
func (p *Poller) removeRefusedLabels(ctx context.Context, committed []pendingCheckpoint, stop time.Time) {
	ctx, cancelAll := context.WithTimeout(ctx, p.opts.RemoveLabelsTimeout)
	defer cancelAll()
	ctx, cancelStop := context.WithDeadline(ctx, stop)
	defer cancelStop()
	for _, pc := range committed {
		for _, rl := range pc.refusedLabels {
			agents := strings.Join(rl.agents, ", ")
			if err := ctx.Err(); err != nil {
				log.Printf("WARNING: %s may not start %s, and label %q stays on %s: no time was left to remove it (%v)", rl.actor, agents, rl.label, pc.issueKey, err)
				continue
			}
			rctx, cancel := context.WithTimeout(ctx, p.opts.RemoveLabelTimeout)
			stands := p.checkRefusalStands(rctx, pc.issueKey, rl)
			var err error
			if stands == nil {
				err = p.client.RemoveIssueLabel(rctx, pc.issueKey, rl.label)
			}
			cancel()
			switch {
			case stands != nil && !errors.Is(stands, errLabelOff):
				log.Printf("WARNING: %s may not start %s, and label %q stays on %s: %v", rl.actor, agents, rl.label, pc.issueKey, stands)
			case err != nil:
				log.Printf("WARNING: %s may not start %s, and removing label %q from %s failed: %v", rl.actor, agents, rl.label, pc.issueKey, err)
			default:
				// The label is off, taken off now or after the request, and
				// RemoveIssueLabel also succeeds when it is already off, so the
				// line states the outcome, as fullsend issues remove-label does.
				log.Printf("WARNING: %s may not start %s, so label %q is not on %s", rl.actor, agents, rl.label, pc.issueKey)
			}
		}
	}
}
