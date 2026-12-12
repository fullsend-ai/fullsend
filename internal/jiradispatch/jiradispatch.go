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

	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/harnessdispatch"
	"github.com/fullsend-ai/fullsend/internal/jirapoll"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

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
// policy refuses, a nil event included, are dropped silently, a Jira
// comment starts nothing, and each matching harness is projected into a
// jirapoll.DispatchRecord carrying its execution ref and the normalized
// event as the record's event payload.
func (m *Matcher) Match(_ context.Context, event *normevent.Event) ([]jirapoll.DispatchRecord, error) {
	// The gate refuses a nil event, so the checks below can read it.
	if !harnessdispatch.IsEventAuthorizedWith(event, m.Auth) {
		return nil, nil
	}
	// On Jira a person asks for an agent by adding a label (ADR 0096), so
	// no trigger is evaluated for a comment there: not a typed command
	// such as /fs-code, and not a custom rule that reads comment text.
	if event.Source.System == normevent.SystemJira && event.Transition.Kind == normevent.TransitionCommentAdded {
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
		})
	}
	return records, nil
}

var _ jirapoll.RefusalReporter = (*Matcher)(nil)

// RefusedAgents names the agents whose trigger matches a person's Jira
// label add but whose role threshold the person does not meet, so the
// poller can remove the label as its answer to the refused request (ADR
// 0096). A label that no trigger matches is not a request and stays on, as
// does a label added by a bot or by an actor whose role lookup failed. It
// is for an event Match returned no record for: when the actor may start
// an agent the label matches, the run removes the label instead. Match
// skips an agent whose trigger fails to evaluate, so when the actor may
// start such an agent, the refusal is not proven: RefusedAgents returns an
// error, and the label stays on.
func (m *Matcher) RefusedAgents(event *normevent.Event) ([]string, error) {
	if event.Source.System != normevent.SystemJira ||
		event.Transition.Label == nil || event.Transition.Label.Action != "added" ||
		event.Actor.Kind != normevent.ActorHuman ||
		(event.Actor.RoleVerified != nil && !*event.Actor.RoleVerified) {
		return nil, nil
	}
	eventMap, err := event.ToMap()
	if err != nil {
		return nil, err
	}
	var names []string
	var unproven error
	for _, h := range m.Candidates {
		if h.Harness == nil {
			continue
		}
		matched, err := harness.EvaluateTrigger(h.Harness.Trigger, eventMap)
		authorized := harnessdispatch.IsHarnessAuthorizedWith(event, h.Harness.Role, m.Auth)
		switch {
		case err != nil && authorized:
			unproven = fmt.Errorf("the trigger of agent %s, which the actor may start, failed to evaluate: %w", h.Name, err)
		case matched && !authorized:
			names = append(names, h.Name)
		}
	}
	if unproven != nil && len(names) > 0 {
		return nil, unproven
	}
	return names, nil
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
