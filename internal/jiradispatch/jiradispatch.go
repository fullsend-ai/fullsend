// Package jiradispatch holds the Jira dispatch core shared by the
// production jira-poll driver (internal/cli) and the behaviour
// scenarios (pkg/behaviourtest): the CEL trigger matcher that turns a
// normalized event into jirapoll dispatch records, and the GitLab record
// dispatcher that recovers the embedded normalized event and starts the
// agent pipeline. Both callers carried their own copy of each before
// this package, so the scenarios exercised a mirror of the production
// path instead of the path itself.
package jiradispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/google/cel-go/common/ast"

	"github.com/fullsend-ai/fullsend/internal/celtrigger"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/harnessdispatch"
	"github.com/fullsend-ai/fullsend/internal/jirapoll"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// eventVar is the CEL root variable a harness trigger reads the event through.
const eventVar = "event"

// Matcher evaluates a normalized event against harness CEL triggers and
// returns one dispatch record per matching harness. Candidates are
// loaded once at construction and reused for every event in the cycle;
// Auth is the dispatch gate policy, derived by the production caller
// from the configured jira authorization provider and left at the zero
// value by the behaviour scenarios.
type Matcher struct {
	Candidates []harnessdispatch.TriggeredHarness
	Auth       harnessdispatch.AuthOptions
}

// Match evaluates the event against all CEL trigger candidates and
// returns dispatch records for each matching harness: events the gate
// policy refuses are dropped silently, and each matching harness is
// projected into a jirapoll.DispatchRecord carrying its execution ref
// and the normalized event as the record's event payload.
func (m *Matcher) Match(_ context.Context, event *normevent.Event) ([]jirapoll.DispatchRecord, error) {
	if !harnessdispatch.IsEventAuthorizedWith(event, m.Auth) {
		return nil, nil
	}
	candidates := harnessdispatch.FilterAuthorizedHarnessesWith(m.Candidates, event, m.Auth)
	matched, err := harnessdispatch.MatchHarnesses(candidates, event)
	if err != nil {
		return nil, err
	}
	var records []jirapoll.DispatchRecord
	for _, h := range matched {
		ref, err := harnessdispatch.ProjectExecutionRef(h.Name, h.Harness.Role, event)
		if err != nil {
			return nil, fmt.Errorf("build execution ref for %s: %w", h.Name, err)
		}
		records = append(records, jirapoll.DispatchRecord{
			Agent:         ref.Agent,
			Role:          ref.Role,
			SourceRepo:    ref.SourceRepo,
			EventType:     ref.EventType,
			EventPayload:  ref.EventPayload,
			TriggerSource: ref.TriggerSource,
			StatusRepo:    ref.StatusRepo,
			StatusNumber:  ref.StatusNumber,
			CollapseKey:   collapseKey(h.Harness, event),
		})
	}
	return records, nil
}

// defaultTriageTrigger is the built-in triage harness trigger
// (fullsend-ai/agents harness/triage.yaml), with whitespace normalized.
// It reads the transition and the actor, so [stateOnlyTrigger] cannot
// vouch for it, yet every record it produces for an "opened" or
// label-change event requests the same operation: it selects a human
// "opened" event and the ready-for-triage label addition, the two events a
// new issue created with that label produces in its first poll (issue
// #9930), and the triage agent starts from the issue's state either way.
// TestMatcher_MatchCollapsesDefaultTriageTrigger keeps this copy in step with the
// repository's default-trigger fixture.
const defaultTriageTrigger = `(event.entity.kind == "work_item" ` +
	`&& event.transition.kind in ["opened", "edited"] ` +
	`&& event.actor.kind == "human") ` +
	`|| (event.entity.kind == "work_item" ` +
	`&& event.transition.kind == "label_changed" ` +
	`&& event.transition.label.name == "ready-for-triage" ` +
	`&& event.transition.label.action == "added") ` +
	`|| (event.entity.kind in ["work_item", "change_proposal"] ` +
	`&& event.transition.kind == "comment_added" ` +
	`&& has(event.transition.comment.command) ` +
	`&& event.transition.comment.command == "/fs-triage" ` +
	`&& event.actor.kind == "human")`

// collapseKey is the opt-in identity the poller uses to collapse the
// "opened" and label-change dispatches of one issue and agent in a cycle.
// It returns a key only for a harness whose "opened" and label-change
// records are known to request the same operation: a trigger that reads the
// event solely through static event.state.* selections (see
// [stateOnlyTrigger]) selects the harness from the issue's state alone, and
// the built-in triage trigger (see [defaultTriageTrigger]) is recognized
// explicitly because it reads the transition and actor yet selects one
// operation. Any other trigger that reads the transition (which label was
// added, or the transition kind), the actor, or another per-event field can
// select the harness for different reasons on different events, so its
// records never collapse. The key also embeds the issue's labels, so events
// seen with different state stay separate.
//
// A matching trigger only shows that two events select the same harness. The
// harness's overlays (ResolveOverlays) are resolved per event and can change
// what it does depending on the transition or the actor, so a harness
// opts in only when it also has no event-dependent overlay (see
// [overlaysEventIndependent]).
func collapseKey(h *harness.Harness, event *normevent.Event) string {
	if !stateOnlyTrigger(h.Trigger) && !isDefaultTriageTrigger(h.Trigger) {
		return ""
	}
	if !overlaysEventIndependent(h) {
		return ""
	}
	labels := slices.Clone(event.State.Labels)
	slices.Sort(labels)
	data, err := json.Marshal(labels)
	if err != nil {
		return ""
	}
	return "state:" + string(data)
}

// overlaysEventIndependent reports whether every overlay condition of h reads
// the event, if at all, only through static event.state.* selections (see
// [stateOnlyTrigger]). Such an overlay resolves the same way for the
// "opened" and label-change events of one issue state, so it cannot make
// their records request different operations. A harness with an overlay that
// reads the transition, the actor or any other per-event field reports false.
func overlaysEventIndependent(h *harness.Harness) bool {
	for _, o := range h.Overlays {
		if !stateOnlyTrigger(o.When) {
			return false
		}
	}
	return true
}

// isDefaultTriageTrigger reports whether trigger is the built-in triage
// trigger, ignoring whitespace. A customized trigger does not match.
func isDefaultTriageTrigger(trigger string) bool {
	return strings.Join(strings.Fields(trigger), " ") == defaultTriageTrigger
}

// stateOnlyTrigger reports whether every reference to the event root
// variable in the CEL trigger is a static event.state.* selection. It
// inspects the parsed AST, not the source text, so string literals that
// mention "transition" or "source" do not matter, while computed access
// (event["trans"+"ition"]), any other event.* field (event.actor), a bare
// event reference, and a comprehension variable that shadows event all
// make it report false. A trigger that does not parse also reports false.
func stateOnlyTrigger(trigger string) bool {
	env, err := celtrigger.NewEnv()
	if err != nil {
		return false
	}
	parsed, issues := env.Parse(trigger)
	if issues != nil && issues.Err() != nil {
		return false
	}
	root := ast.NavigateAST(parsed.NativeRep())
	for _, c := range ast.MatchDescendants(root, ast.KindMatcher(ast.ComprehensionKind)) {
		comp := c.AsComprehension()
		if comp.IterVar() == eventVar || comp.IterVar2() == eventVar || comp.AccuVar() == eventVar {
			return false
		}
	}
	for _, id := range ast.MatchDescendants(root, ast.KindMatcher(ast.IdentKind)) {
		// CEL's absolute root spelling (.event) parses to the identifier
		// ".event"; it names the same root variable as event.
		if strings.TrimPrefix(id.AsIdent(), ".") != eventVar {
			continue
		}
		parent, ok := id.Parent()
		if !ok || parent.Kind() != ast.SelectKind {
			return false
		}
		sel := parent.AsSelect()
		if sel.Operand().ID() != id.ID() || sel.FieldName() != "state" {
			return false
		}
	}
	return true
}

// EventPipelineDispatcher is the GitLab dispatch surface the record
// dispatcher needs; poll.Poller implements it.
type EventPipelineDispatcher interface {
	DispatchJiraEvent(ctx context.Context, stage string, event *normevent.Event) error
}

// GitLabDispatcher is the jirapoll output driver for GitLab targets. It
// recovers the normalized event the CEL matcher embedded in the record's
// event_payload, validates it, and starts the agent pipeline for the
// record's agent.
type GitLabDispatcher struct {
	Poller EventPipelineDispatcher
}

// Dispatch implements jirapoll.RecordDispatcher.
func (d GitLabDispatcher) Dispatch(ctx context.Context, record jirapoll.DispatchRecord) error {
	var payload struct {
		NormalizedEvent json.RawMessage `json:"_normalized_event"`
	}
	if err := json.Unmarshal([]byte(record.EventPayload), &payload); err != nil {
		return fmt.Errorf("parse event payload for %s: %w", record.Agent, err)
	}
	if len(payload.NormalizedEvent) == 0 {
		return fmt.Errorf("event payload for %s has no _normalized_event", record.Agent)
	}
	event, err := normevent.ParseJSON(payload.NormalizedEvent)
	if err != nil {
		return fmt.Errorf("event payload for %s: %w", record.Agent, err)
	}
	return d.Poller.DispatchJiraEvent(ctx, record.Agent, event)
}
