package dispatch

import (
	"encoding/json"
	"errors"
	"log"
	"strings"
)

// ErrTransportBudget marks a dispatch refused because its payload cannot
// fit the transport budget (the poller's maxEventPayloadChunks *
// dispatchPayloadChunkSize base64 characters). The refusal is
// deterministic — the same event re-marshals to the same oversized
// payload — so it is permanent for that event: the GitLab poller
// (internal/poll's dispatch loop) drops the event without spending its
// retry budget, and the Jira poller (internal/jirapoll's checkpoint
// commit) advances the issue's checkpoint past the refused record,
// instead of either wedging the entity behind an endless retry of a
// refusal that cannot succeed. The webhook dispatcher (internal/poll's
// webhook dispatch step) is the third consumer: it fails its job with
// the error — a re-run or payload replay re-refuses the event — instead
// of dropping or advancing. The refusal sites in internal/poll
// (dispatch()'s outer budget check, buildEventPayload's command-note
// fail-closed and encodeJiraEventPayload's budget error) wrap it, so
// pollers match it with errors.Is.
var ErrTransportBudget = errors.New("dispatch transport budget exceeded")

// TransportLabelsLimit is the byte bound the GitLab transport
// (internal/poll) applies to the JSON serialization of state.labels
// before marshaling the complete normalized event. Labels are the only
// unbounded list a normalized event carries, and anyone who can label
// the work item controls their count, so without such a bound an author
// could push the complete event past the transport budget and force
// buildEventPayload's comment-only fallback — the same attacker-chosen
// "no event" channel TransportStringRefLimit's rationale closes. The
// bound is unconditional (an event whose labels exceed it arrives
// truncated even when the complete payload would have fit without it —
// a documented behavior change), and together with the body and
// single-string bounds it keeps the worst attacker-shaped payload
// inside the transport budget, which
// TestBuildEventPayload_WorstCaseFitsTransportBudget pins.
const TransportLabelsLimit = 1024

// BoundTransportLabels returns labels unchanged when their JSON
// serialization fits TransportLabelsLimit. On overflow it first reserves
// one copy of each exact control label (IsControlLabel) and the smallest
// valid fix budget across both spellings. These finite controls together
// use at most 129 JSON bytes (derived from ControlLabels and the longest
// valid budget spelling, and pinned by
// TestControlReservationFitsTransportLimit so a longer control label
// cannot silently push the reservation past the cap), so padding can never
// displace a stop label or increase the effective bot budget. Other valid
// budgets fill remaining
// space before the longest fitting prefix of ordinary labels. Retained
// labels stay in input order. Labels are neither
// renamed nor case-folded, and the result stays within the same byte cap.
func BoundTransportLabels(labels []string) []string {
	if labels == nil {
		return nil
	}
	size := 1 // brackets minus the last comma; an empty array also fits
	costs := make([]int, len(labels))
	minBudget := 0
	minBudgetLabel := ""
	for i, label := range labels {
		// json.Marshal of a string cannot fail; it quotes and escapes.
		enc, _ := json.Marshal(label)
		costs[i] = len(enc) + 1 // quoted string and comma
		size += costs[i]
		if budget := fixBudgetLabelValue(label); budget > 0 && (minBudget == 0 || budget < minBudget) {
			minBudget, minBudgetLabel = budget, label
		}
	}
	if size <= TransportLabelsLimit {
		return labels
	}

	selected := make([]bool, len(labels))
	reserved := make(map[string]bool)
	size = 1
	for i, label := range labels {
		if (IsControlLabel(label) || (minBudget > 0 && label == minBudgetLabel)) && !reserved[label] {
			selected[i], reserved[label] = true, true
			size += costs[i]
		}
	}
	for i, label := range labels {
		if !reserved[label] && fixBudgetLabelValue(label) > 0 && size+costs[i] <= TransportLabelsLimit {
			selected[i] = true
			size += costs[i]
		}
	}
	for i, label := range labels {
		if reserved[label] || fixBudgetLabelValue(label) > 0 {
			continue
		}
		if size+costs[i] > TransportLabelsLimit {
			break
		}
		selected[i] = true
		size += costs[i]
	}
	bounded := make([]string, 0)
	for i, label := range labels {
		if selected[i] {
			bounded = append(bounded, label)
		}
	}
	return bounded
}

// fixBudgetLabelValue accepts only positive one-to-nine-digit ASCII
// values without leading zeroes, matching the fix harness's parser.
// Zero means the label is not a valid budget, so it gets no reservation.
func fixBudgetLabelValue(label string) int {
	value, ok := strings.CutPrefix(label, "fullsend-fix-budget/")
	if !ok {
		value, ok = strings.CutPrefix(label, "fs:fix:budget/")
	}
	if !ok || len(value) == 0 || len(value) > 9 || value[0] == '0' {
		return 0
	}
	budget := 0
	for i := range value {
		if value[i] < '0' || value[i] > '9' {
			return 0
		}
		budget = budget*10 + int(value[i]-'0')
	}
	return budget
}

// LogBoundTransportLabels bounds labels like BoundTransportLabels and
// logs a one-line WARNING when entries were dropped past the bound.
// Exported for the GitLab dispatch door (internal/poll, which applies it
// to the transported payload's state.labels) and for the Jira poller's
// GitLab-target door (internal/jirapoll), which applies the same bound
// before CEL trigger matching so the matcher and the transported payload
// agree on state.labels: a trigger keyed on a label past the bound does
// not match there, exactly as the transported event lacks it.
func LogBoundTransportLabels(where string, labels []string) []string {
	bounded := BoundTransportLabels(labels)
	if len(bounded) != len(labels) {
		log.Printf("WARNING: %s: labels cut to the transport bound (%d of %d entries)", where, len(bounded), len(labels))
	}
	return bounded
}
