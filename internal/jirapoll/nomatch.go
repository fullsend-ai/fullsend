package jirapoll

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/normevent"
	"github.com/fullsend-ai/fullsend/internal/workflowcmd"
)

// annotationWriter is where the poller writes GitHub Actions workflow
// command annotations (::warning::). It defaults to os.Stderr; tests
// replace it to capture output. An annotation must start a line, so it is
// written directly rather than through the log package's prefixed output.
var annotationWriter io.Writer = os.Stderr

// maxNoMatchEvents bounds how many unmatched events the no-match warning
// lists, keeping the single-line annotation readable on a busy cycle.
const maxNoMatchEvents = 10

// CandidateReporter is optionally implemented by an EventMatcher so the
// poller can name the agents it considered in its no-match warning.
type CandidateReporter interface {
	// DispatchCandidates returns the names of the agents the matcher
	// evaluates events against, and whether it drops every event on
	// purpose (an active kill switch), in which case no warning is due.
	DispatchCandidates() (agents []string, suppressed bool)
}

// unmatchedEvent is a validated event of the cycle for which the matcher
// returned no dispatch record.
type unmatchedEvent struct {
	issueKey string
	event    string
}

// describeEvent summarizes a normalized event for the no-match warning: its
// transition kind and, for a label change, the label and its action.
func describeEvent(ne *normevent.Event) string {
	desc := string(ne.Transition.Kind)
	if ne.Transition.Label != nil {
		desc += " " + ne.Transition.Label.Name + " " + ne.Transition.Label.Action
	}
	return desc
}

// looksLikeRequest reports whether an event reads as a person's request for
// an agent: a label add (a trigger label) by a human. On Jira only adding a
// label asks for an agent (ADR 0096), so other events, such as a label
// removal or a comment, typed command or not, are expected to match no agent
// and are not counted toward the no-match warning. Nor is a label a bot adds
// (ADR 0172): most, such as triage's status labels and the run label, match
// no agent on purpose.
func looksLikeRequest(ne *normevent.Event) bool {
	return ne.Actor.Kind == normevent.ActorHuman &&
		ne.Transition.Label != nil && ne.Transition.Label.Action == "added"
}

// warnNoMatch writes a ::warning:: annotation when the cycle served
// issues and evaluated events on them, but no agent matched any event, so
// nothing was dispatched (#9503). It names each unmatched event (bounded by
// maxNoMatchEvents), the agents the matcher considered, and what to check.
// It writes nothing when the cycle dispatched work, when no event was
// evaluated (the served issues changed, but by nothing the poller reads
// as an event), or when the matcher drops every event on purpose.
func (p *Poller) warnNoMatch(served int) {
	if served == 0 || len(p.dispatches) > 0 || len(p.unmatched) == 0 {
		return
	}
	agentsClause := ""
	if r, ok := p.matcher.(CandidateReporter); ok {
		agents, suppressed := r.DispatchCandidates()
		if suppressed {
			return
		}
		considered := "none"
		if len(agents) > 0 {
			considered = workflowcmd.SanitizeAnnotation(strings.Join(agents, ", "))
		}
		agentsClause = " Agents considered: " + considered + "."
	}
	events := make([]string, 0, min(len(p.unmatched), maxNoMatchEvents))
	for i, u := range p.unmatched {
		if i == maxNoMatchEvents {
			events = append(events, fmt.Sprintf("and %d more", len(p.unmatched)-maxNoMatchEvents))
			break
		}
		events = append(events, workflowcmd.SanitizeAnnotation(u.issueKey+" ("+u.event+")"))
	}
	fmt.Fprintf(annotationWriter, "::warning::jira-poll: served %d issue(s) but no agent matched any of their events, so nothing was dispatched: %s.%s "+
		"Check that the agent is not disabled under agents: in .fullsend/config.yaml, that its harness trigger matches the event, "+
		"and that the actor has the role the agent requires (see Actor role resolution in the Jira integration guide).\n",
		served, strings.Join(events, ", "), agentsClause)
}
