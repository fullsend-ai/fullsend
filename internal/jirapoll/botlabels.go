package jirapoll

import (
	"log"
	"slices"
	"sort"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// The per-issue limit on the label additions admitted from bots (ADR 0172,
// Decision 5): when more than maxBotLabelAdds of them fall within
// botLabelAddWindow on one issue, the additions past the limit start no
// agent.
const (
	maxBotLabelAdds   = 10
	botLabelAddWindow = 24 * time.Hour
)

// admitsBotEvent reports whether an event the poller classifies as a bot's
// still goes on to the dispatch gate (ADR 0172, Decisions 1 and 3). Only a
// label addition does, and only when its author is the poller's own account
// or an account that the jira entry's write or triage list names directly,
// not through a group. A bot's other events stay dropped, so the agents' own
// comments, edits and label removals start nothing (#6835).
func (p *Poller) admitsBotEvent(event JiraEvent) bool {
	if event.Type != "label_changed" || event.LabelAction != "added" {
		return false
	}
	aid := actorID(event)
	if aid == "" {
		return false
	}
	auth := p.opts.Authorization
	return aid == p.selfAccountID ||
		slices.Contains(auth.Write.Accounts, aid) ||
		slices.Contains(auth.Triage.Accounts, aid)
}

// admittedBotAdds returns the time at once for each label that entry adds
// from a bot, when admitsBotEvent admits the addition.
func (p *Poller) admittedBotAdds(entry jira.ChangelogEntry, at time.Time) []time.Time {
	var adds []time.Time
	for _, item := range entry.Items {
		if item.Field != "labels" {
			continue
		}
		for _, event := range diffLabels(item.FromString, item.ToString, JiraEvent{ChangeAuthor: entry.Author}) {
			// With SharedJira, coordination labels cannot start an agent
			// (ADR 0186 item 8), so they do not count toward the limit.
			if p.opts.SharedJira && isReservedLabel(event.ChangedLabel) {
				continue
			}
			if p.actorKind(event) == "bot" && p.admitsBotEvent(event) {
				adds = append(adds, at)
			}
		}
	}
	return adds
}

// limitBotLabelAdds drops each bot label addition in events that comes past
// the per-issue limit: more than maxBotLabelAdds of botAdds, the times of the
// issue's admitted bot label additions, fall within the botLabelAddWindow
// that ends at its own time. botAdds covers the whole changelog, not only the
// entries after lastCheck, an issue property that anyone with Edit Issues can
// rewrite. A dropped addition's label stays on the issue. Additions made at
// the same moment, such as labels added in one change, count together, so a
// change that crosses the limit is dropped whole. It sorts botAdds in place
// first: countBotAdds needs the times oldest first, whatever order the
// changelog came in.
func (p *Poller) limitBotLabelAdds(events []JiraEvent, botAdds []time.Time) []JiraEvent {
	slices.SortFunc(botAdds, time.Time.Compare)
	var kept []JiraEvent
	for _, event := range events {
		if p.actorKind(event) == "bot" {
			if n := countBotAdds(botAdds, event.UpdatedAt); n > maxBotLabelAdds {
				// The warning names no account: a listed account's ID can
				// come from accounts_from, which the poller never prints.
				log.Printf("WARNING: %s: label %q that a bot added starts no agent: %d bot label additions on the issue in the %d hours up to it, over the limit of %d; the label stays on the issue",
					event.IssueKey, event.ChangedLabel, n, int(botLabelAddWindow/time.Hour), maxBotLabelAdds)
				continue
			}
		}
		kept = append(kept, event)
	}
	return kept
}

// countBotAdds returns how many of times, sorted oldest first, fall within
// the botLabelAddWindow that ends at t: after t less the window, and not
// after t.
func countBotAdds(times []time.Time, t time.Time) int {
	start := t.Add(-botLabelAddWindow)
	from := sort.Search(len(times), func(i int) bool { return times[i].After(start) })
	to := sort.Search(len(times), func(i int) bool { return times[i].After(t) })
	return to - from
}
