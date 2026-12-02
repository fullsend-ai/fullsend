package jiradispatch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/harnessdispatch"
	"github.com/fullsend-ai/fullsend/internal/jirapoll"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// Both halves of this package moved out of internal/cli and
// pkg/behaviourtest, whose cross-package tests still pin them from outside.
// Per-package Go coverage does not attribute cross-package test runs to
// this package's lines, so these in-package tests mirror the callers'
// tests here: the CEL match core (role thresholds, the silent
// unauthorized drop, the record projection) and the GitLab record
// dispatcher's payload recovery and error shapes.

// normativeExample loads a normalized-event example from the normative
// spec, the way the production and behaviour callers do.
func normativeExample(t *testing.T, name string) *normevent.Event {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "normative", "normalized-event", "v1", "examples", name))
	require.NoError(t, err)
	ev, err := normevent.ParseJSON(raw)
	require.NoError(t, err)
	return ev
}

func jiraLabelAddedEvent(role normevent.ActorRole) *normevent.Event {
	return &normevent.Event{
		Repo:   "acme/platform",
		Source: normevent.Source{System: normevent.SystemJira, RawType: "changelog", RawAction: "updated"},
		Entity: normevent.Entity{Kind: normevent.EntityWorkItem, ID: 10042, Key: "PROJ-123"},
		Transition: normevent.Transition{
			Kind:  normevent.TransitionLabelChanged,
			Label: &normevent.LabelChange{Name: "ready-to-code", Action: "added"},
		},
		Actor: normevent.Actor{ID: "557058:abc", Kind: normevent.ActorHuman, Role: role},
	}
}

func agents(records []jirapoll.DispatchRecord) []string {
	var got []string
	for _, r := range records {
		got = append(got, r.Agent)
	}
	return got
}

func TestMatcher_MatchProjectsExecutionRef(t *testing.T) {
	trigger := `event.entity.kind == "work_item" && event.transition.kind == "opened"`
	m := &Matcher{Candidates: []harnessdispatch.TriggeredHarness{
		{Name: "triage", Harness: &harness.Harness{Role: "triage", Trigger: trigger}},
	}}

	ev := normativeExample(t, "issue-opened.json")
	ev.Actor.Role = normevent.RoleWrite

	records, err := m.Match(context.Background(), ev)
	require.NoError(t, err)
	require.Len(t, records, 1)

	ref, err := harnessdispatch.ProjectExecutionRef("triage", "triage", ev)
	require.NoError(t, err)
	r := records[0]
	assert.Equal(t, ref.Agent, r.Agent)
	assert.Equal(t, ref.Role, r.Role)
	assert.Equal(t, ref.SourceRepo, r.SourceRepo)
	assert.Equal(t, ref.EventType, r.EventType)
	assert.Equal(t, ref.EventPayload, r.EventPayload)
	assert.Equal(t, ref.TriggerSource, r.TriggerSource)
	assert.Equal(t, ref.StatusRepo, r.StatusRepo)
	assert.Equal(t, ref.StatusNumber, r.StatusNumber)

	// The record's payload carries the embedded normalized event the
	// GitLab dispatcher recovers.
	var payload struct {
		NormalizedEvent json.RawMessage `json:"_normalized_event"`
	}
	require.NoError(t, json.Unmarshal([]byte(r.EventPayload), &payload))
	assert.NotEmpty(t, payload.NormalizedEvent, "record payload embeds _normalized_event")
}

func TestMatcher_MatchPerHarnessRoleThreshold(t *testing.T) {
	trigger := `event.entity.kind == "work_item" && event.transition.kind == "opened"`
	candidates := []harnessdispatch.TriggeredHarness{
		{Name: "triage", Harness: &harness.Harness{Role: "triage", Trigger: trigger}},
		{Name: "code", Harness: &harness.Harness{Role: "coder", Trigger: trigger}},
	}
	m := &Matcher{Candidates: candidates}

	tests := []struct {
		name      string
		actorRole normevent.ActorRole
		want      []string
	}{
		{name: "triage actor gets observation only", actorRole: normevent.RoleTriage, want: []string{"triage"}},
		{name: "write actor gets both", actorRole: normevent.RoleWrite, want: []string{"triage", "code"}},
		{name: "read actor gets neither", actorRole: normevent.RoleRead},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ev := normativeExample(t, "issue-opened.json")
			ev.Actor.Role = tc.actorRole
			records, err := m.Match(context.Background(), ev)
			require.NoError(t, err)
			assert.Equal(t, tc.want, agents(records))
		})
	}
}

// The matcher opts a record in to the poller's collapsing only for a
// harness whose trigger selects it from the issue's state alone. A trigger
// that reads the transition (which label was added, the transition kind)
// can select the harness for different reasons on different events, so its
// records never opt in: two distinct label transitions for one agent keep
// both dispatches.
func TestMatcher_MatchCollapseKey(t *testing.T) {
	stateTrigger := `"ready-to-code" in event.state.labels`
	transitionTrigger := `event.transition.kind == "label_changed" && event.transition.label.name in ["ready-to-code", "ready-for-review"]`
	absoluteTrigger := `.event.transition.kind == "label_changed" && .event.transition.label.name in ["ready-to-code", "ready-for-review"]`
	m := &Matcher{Candidates: []harnessdispatch.TriggeredHarness{
		{Name: "code", Harness: &harness.Harness{Role: "coder", Trigger: stateTrigger}},
		{Name: "review", Harness: &harness.Harness{Role: "review", Trigger: transitionTrigger}},
		{Name: "absolute", Harness: &harness.Harness{Role: "triage", Trigger: absoluteTrigger}},
	}}

	labelEvent := func(name string, labels ...string) *normevent.Event {
		ev := jiraLabelAddedEvent(normevent.RoleWrite)
		ev.Transition.Label.Name = name
		ev.State.Labels = labels
		return ev
	}
	byAgent := func(ev *normevent.Event) map[string]string {
		t.Helper()
		records, err := m.Match(context.Background(), ev)
		require.NoError(t, err)
		got := map[string]string{}
		for _, r := range records {
			got[r.Agent] = r.CollapseKey
		}
		return got
	}

	opened := jiraLabelAddedEvent(normevent.RoleWrite)
	opened.Transition = normevent.Transition{Kind: normevent.TransitionOpened}
	opened.State.Labels = []string{"ready-to-code"}

	first := byAgent(opened)
	second := byAgent(labelEvent("ready-to-code", "ready-to-code"))
	require.NotEmpty(t, first["code"], "a state-driven trigger opts in")
	assert.Equal(t, first["code"], second["code"], "opened and label-change events over the same state share a key")
	assert.NotEqual(t, first["code"], byAgent(labelEvent("ready-to-code", "ready-to-code", "bug"))["code"], "a different label state gets its own key")

	a := byAgent(labelEvent("ready-to-code", "ready-to-code", "ready-for-review"))
	b := byAgent(labelEvent("ready-for-review", "ready-to-code", "ready-for-review"))
	require.Contains(t, a, "review")
	require.Contains(t, b, "review")
	assert.Empty(t, a["review"], "a transition-reading trigger never opts in")
	assert.Empty(t, b["review"], "a transition-reading trigger never opts in")

	require.Contains(t, a, "absolute")
	require.Contains(t, b, "absolute")
	assert.Empty(t, a["absolute"], "a transition-reading trigger spelled with the absolute .event root never opts in")
	assert.Empty(t, b["absolute"], "a transition-reading trigger spelled with the absolute .event root never opts in")
}

// A matching trigger only shows two events select the same harness. A
// harness whose overlays branch on the transition or the actor can request
// different operations for them, so it never opts in, whether its trigger is
// state-only or the built-in triage trigger. Overlays that ignore the event,
// or read only its state, leave the opt-in alone.
func TestMatcher_MatchCollapseKeyWithOverlays(t *testing.T) {
	stateTrigger := `"ready-to-code" in event.state.labels`
	triageTrigger := readTriageFixture(t)
	transitionOverlay := []harness.OverlayEntry{{When: `event.transition.kind == "opened"`}}
	actorOverlay := []harness.OverlayEntry{{When: `event.actor.role == "write"`}}
	forgeOverlay := []harness.OverlayEntry{{When: `runtime.forge == "gitlab"`}}
	stateOverlay := []harness.OverlayEntry{{When: `"bug" in event.state.labels`}}

	tests := []struct {
		name     string
		trigger  string
		overlays []harness.OverlayEntry
		collapse bool
	}{
		{name: "state trigger without overlays", trigger: stateTrigger, collapse: true},
		{name: "state trigger with transition overlay", trigger: stateTrigger, overlays: transitionOverlay},
		{name: "state trigger with actor overlay", trigger: stateTrigger, overlays: actorOverlay},
		{name: "state trigger with event-independent overlay", trigger: stateTrigger, overlays: forgeOverlay, collapse: true},
		{name: "state trigger with state-only overlay", trigger: stateTrigger, overlays: stateOverlay, collapse: true},
		{name: "state trigger with mixed overlays", trigger: stateTrigger, overlays: append(slices.Clone(forgeOverlay), transitionOverlay...)},
		{name: "triage trigger without overlays", trigger: triageTrigger, collapse: true},
		{name: "triage trigger with transition overlay", trigger: triageTrigger, overlays: transitionOverlay},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := &Matcher{Candidates: []harnessdispatch.TriggeredHarness{
				{Name: "agent", Harness: &harness.Harness{Role: "triage", Trigger: tc.trigger, Overlays: tc.overlays}},
			}}
			ev := jiraLabelAddedEvent(normevent.RoleWrite)
			ev.Transition.Label.Name = "ready-for-triage"
			ev.State.Labels = []string{"ready-to-code", "ready-for-triage"}
			records, err := m.Match(context.Background(), ev)
			require.NoError(t, err)
			require.Len(t, records, 1)
			if tc.collapse {
				assert.NotEmpty(t, records[0].CollapseKey)
			} else {
				assert.Empty(t, records[0].CollapseKey)
			}
		})
	}
}

// readTriageFixture loads the repository's default triage trigger fixture,
// the copy of the built-in triage harness trigger.
func readTriageFixture(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "cli", "testdata", "triage-route", "triage-trigger.cel"))
	require.NoError(t, err)
	var lines []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "//") {
			continue
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// The built-in triage trigger reads the transition and the actor, yet its
// "opened" and ready-for-triage label-addition records request one
// operation. Through the production Matcher and the default trigger
// fixture, a new issue's synthetic "opened" event and the label change that
// made it match share a collapse key (issue #9930), while a customized
// trigger, and different issue state, do not.
func TestMatcher_MatchCollapsesDefaultTriageTrigger(t *testing.T) {
	trigger := readTriageFixture(t)
	require.True(t, isDefaultTriageTrigger(trigger), "the in-code copy matches the default trigger fixture")

	m := &Matcher{Candidates: []harnessdispatch.TriggeredHarness{
		{Name: "triage", Harness: &harness.Harness{Role: "triage", Trigger: trigger}},
	}}

	opened := jiraLabelAddedEvent(normevent.RoleWrite)
	opened.Transition = normevent.Transition{Kind: normevent.TransitionOpened}
	opened.State.Labels = []string{"ready-for-triage"}
	labeled := jiraLabelAddedEvent(normevent.RoleWrite)
	labeled.Transition.Label.Name = "ready-for-triage"
	labeled.State.Labels = []string{"ready-for-triage"}
	other := jiraLabelAddedEvent(normevent.RoleWrite)
	other.Transition.Label.Name = "ready-for-triage"
	other.State.Labels = []string{"ready-for-triage", "bug"}

	key := func(ev *normevent.Event) string {
		t.Helper()
		records, err := m.Match(context.Background(), ev)
		require.NoError(t, err)
		require.Len(t, records, 1, "the default trigger selects the %s event", ev.Transition.Kind)
		return records[0].CollapseKey
	}
	openedKey := key(opened)
	require.NotEmpty(t, openedKey)
	assert.Equal(t, openedKey, key(labeled), "opened and ready-for-triage events share a key")
	assert.NotEqual(t, openedKey, key(other), "different issue state gets its own key")

	custom := &Matcher{Candidates: []harnessdispatch.TriggeredHarness{
		{Name: "triage", Harness: &harness.Harness{Role: "triage", Trigger: strings.Replace(trigger, `"ready-for-triage"`, `"needs-triage"`, 1)}},
	}}
	labeled.Transition.Label.Name = "needs-triage"
	records, err := custom.Match(context.Background(), labeled)
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.Empty(t, records[0].CollapseKey, "a customized triage trigger never opts in")
}

// The opt-in decision reads the parsed CEL AST: only static event.state.*
// selections are state-only. Computed access, other event.* fields, and a
// shadowed event variable decline; label literals that merely contain the
// words "source" or "transition" do not.
func TestStateOnlyTrigger(t *testing.T) {
	tests := []struct {
		name    string
		trigger string
		want    bool
	}{
		{name: "static state labels", trigger: `"ready-to-code" in event.state.labels`, want: true},
		{name: "has on state field", trigger: `has(event.state.labels) && event.state.labels.exists(l, l == "x")`, want: true},
		{name: "label literal containing source", trigger: `"resource-review" in event.state.labels`, want: true},
		{name: "label literal containing transition", trigger: `"transition-ready" in event.state.labels`, want: true},
		{name: "transition kind", trigger: `event.transition.kind == "label_changed"`},
		{name: "computed transition access", trigger: `event["trans" + "ition"].label.name in ["ready-to-code"]`},
		{name: "computed state access", trigger: `event["state"].labels.size() > 0`},
		{name: "actor access", trigger: `event.actor.role == "write" && "x" in event.state.labels`},
		{name: "source access", trigger: `event.source.kind == "jira"`},
		{name: "absolute root transition access", trigger: `.event.transition.kind == "label_changed" && .event.transition.label.name in ["label-a", "label-b"]`},
		{name: "absolute root actor access", trigger: `.event.actor.role == "write" && "x" in .event.state.labels`},
		{name: "absolute root state labels", trigger: `"ready-to-code" in .event.state.labels`, want: true},
		{name: "bare event reference", trigger: `has(event.state) && event != null`},
		{name: "shadowed event variable", trigger: `["a"].exists(event, event == "a")`},
		{name: "does not parse", trigger: `event.state.labels in [`},
		{name: "empty trigger", trigger: ``},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, stateOnlyTrigger(tc.trigger))
		})
	}
}

func TestMatcher_MatchDropsUnauthorizedEventSilently(t *testing.T) {
	// A Jira label-added event from an actor below the triage threshold,
	// with no authorization policy that lifts it: the event-level gate
	// refuses the event for every harness and Match returns no records
	// and no error — the poller advances past it.
	m := &Matcher{Candidates: []harnessdispatch.TriggeredHarness{
		{Name: "triage", Harness: &harness.Harness{Role: "triage", Trigger: `event.transition.kind == "label_changed"`}},
	}}
	records, err := m.Match(context.Background(), jiraLabelAddedEvent(normevent.RoleNone))
	require.NoError(t, err)
	assert.Empty(t, records)
}

type fakeEventPipelineDispatcher struct {
	stage string
	event *normevent.Event
	err   error
}

func (f *fakeEventPipelineDispatcher) DispatchJiraEvent(_ context.Context, stage string, event *normevent.Event) error {
	f.stage = stage
	f.event = event
	return f.err
}

func dispatchRecord(t *testing.T, agent string) jirapoll.DispatchRecord {
	t.Helper()
	ev := normativeExample(t, "jira-fs-triage-comment.json")
	ref, err := harnessdispatch.ProjectExecutionRef(agent, "triage", ev)
	require.NoError(t, err)
	return jirapoll.DispatchRecord{Agent: ref.Agent, Role: ref.Role, EventType: ref.EventType, EventPayload: ref.EventPayload}
}

func TestGitLabDispatcher_ForwardsNormalizedEvent(t *testing.T) {
	fake := &fakeEventPipelineDispatcher{}
	d := GitLabDispatcher{Poller: fake}
	record := dispatchRecord(t, "triage")
	require.NoError(t, d.Dispatch(context.Background(), record))
	assert.Equal(t, "triage", fake.stage)
	require.NotNil(t, fake.event)
	assert.Equal(t, record.Agent, "triage")
	assert.Equal(t, "PROJ-123", fake.event.Entity.Key)

	fake.err = errors.New("pipeline rejected")
	err := d.Dispatch(context.Background(), record)
	assert.ErrorIs(t, err, fake.err)
}

func TestGitLabDispatcher_RejectsBadPayloads(t *testing.T) {
	valid := dispatchRecord(t, "triage")
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(valid.EventPayload), &payload))
	norm := payload["_normalized_event"].(map[string]any)
	delete(norm, "repo")
	invalid, err := json.Marshal(payload)
	require.NoError(t, err)

	for name, tc := range map[string]struct{ payload, wantErr string }{
		"not JSON":                 {"{", "parse event payload"},
		"no normalized event":      {`{"issue":{"number":1}}`, "no _normalized_event"},
		"invalid normalized event": {string(invalid), "event payload"},
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeEventPipelineDispatcher{}
			err := GitLabDispatcher{Poller: fake}.Dispatch(context.Background(), jirapoll.DispatchRecord{Agent: "triage", EventPayload: json.RawMessage(tc.payload)})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Nil(t, fake.event, "no pipeline dispatch for an invalid payload")
		})
	}
}
