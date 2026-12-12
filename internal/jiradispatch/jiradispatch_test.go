package jiradispatch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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

	// The gate refuses a nil event too, before any check reads it.
	records, err = m.Match(context.Background(), nil)
	require.NoError(t, err)
	assert.Empty(t, records)
}

func TestMatcher_MatchJiraCommentStartsNothing(t *testing.T) {
	// ADR 0096: on Jira a person asks for an agent by adding a label. A
	// comment starts nothing there, neither the typed command the
	// built-in triage trigger reads nor text a custom rule reads, and an
	// edited comment (raw_action "updated") is a comment too. The same
	// comment from GitHub or GitLab still starts both, and a Jira label
	// still starts its agent.
	m := &Matcher{Candidates: []harnessdispatch.TriggeredHarness{
		{Name: "triage", Harness: &harness.Harness{Role: "triage", Trigger: `event.transition.kind == "comment_added" && has(event.transition.comment.command) && event.transition.comment.command == "/fs-triage"`}},
		{Name: "custom", Harness: &harness.Harness{Role: "triage", Trigger: `event.transition.kind == "comment_added" && event.transition.comment.body.contains("acceptance")`}},
		{Name: "code", Harness: &harness.Harness{Role: "coder", Trigger: `event.transition.kind == "label_changed" && event.transition.label.name == "ready-to-code"`}},
	}}
	comment := func(system normevent.SourceSystem, rawAction string) *normevent.Event {
		ev := normativeExample(t, "jira-fs-triage-comment.json")
		ev.Source.System = system
		ev.Source.RawAction = rawAction
		ev.Actor.Role = normevent.RoleWrite
		return ev
	}

	for _, rawAction := range []string{"created", "updated"} {
		records, err := m.Match(context.Background(), comment(normevent.SystemJira, rawAction))
		require.NoError(t, err)
		assert.Empty(t, records, "a Jira comment (%s) starts no agent", rawAction)
	}
	for _, system := range []normevent.SourceSystem{normevent.SystemGitHub, normevent.SystemGitLab} {
		records, err := m.Match(context.Background(), comment(system, "created"))
		require.NoError(t, err)
		assert.Equal(t, []string{"triage", "custom"}, agents(records), "a %s comment still starts an agent", system)
	}
	records, err := m.Match(context.Background(), jiraLabelAddedEvent(normevent.RoleWrite))
	require.NoError(t, err)
	assert.Equal(t, []string{"code"}, agents(records), "a Jira label still starts an agent")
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

// TestMatcher_RefusedAgents pins which label adds are refused requests
// (ADR 0096): a person's Jira label add that matches an agent the person
// may not start. A label no trigger matches, a removed label, a bot's
// label, a failed role lookup, the labels-by-edit-permission policy, an
// empty candidate list (the kill switch) and other forges refuse nothing.
// Match skips an agent whose trigger fails to evaluate, so a failed trigger
// of an agent the person may start leaves the refusal unproven, while one
// of an agent they may not start changes nothing.
func TestMatcher_RefusedAgents(t *testing.T) {
	// The trigger does not check the label's action, so the removed-label
	// row shows that RefusedAgents does.
	codeTrigger := `event.transition.kind == "label_changed" && event.transition.label.name == "ready-to-code"`
	candidates := []harnessdispatch.TriggeredHarness{
		{Name: "triage", Harness: &harness.Harness{Role: "triage", Trigger: `event.transition.kind == "opened"`}},
		{Name: "code", Harness: &harness.Harness{Role: "coder", Trigger: codeTrigger}},
	}
	// state.issue_type is optional, and the event has none, so this
	// trigger fails to evaluate.
	failing := `event.transition.label.name == "ready-to-code" && event.state.issue_type.name == "Story"`
	withFailing := func(role string) []harnessdispatch.TriggeredHarness {
		return append([]harnessdispatch.TriggeredHarness{{Name: "custom", Harness: &harness.Harness{Role: role, Trigger: failing}}}, candidates...)
	}
	notVerified := false
	tests := []struct {
		name    string
		role    normevent.ActorRole
		edit    func(*normevent.Event)
		auth    harnessdispatch.AuthOptions
		noCand  bool
		cands   []harnessdispatch.TriggeredHarness
		want    []string
		wantErr string
	}{
		{name: "below the matching agent's threshold", role: normevent.RoleTriage, want: []string{"code"}},
		{name: "below every threshold", role: normevent.RoleRead, want: []string{"code"}},
		{name: "may start the matching agent", role: normevent.RoleWrite},
		{name: "label no trigger matches", role: normevent.RoleRead, edit: func(e *normevent.Event) { e.Transition.Label.Name = "bug" }},
		{name: "label removed", role: normevent.RoleRead, edit: func(e *normevent.Event) { e.Transition.Label.Action = "removed" }},
		{name: "not a label change", role: normevent.RoleRead, edit: func(e *normevent.Event) { e.Transition = normevent.Transition{Kind: normevent.TransitionOpened} }},
		{name: "bot", role: normevent.RoleRead, edit: func(e *normevent.Event) { e.Actor.Kind = normevent.ActorBot }},
		{name: "role lookup failed", role: normevent.RoleRead, edit: func(e *normevent.Event) { e.Actor.RoleVerified = &notVerified }},
		{name: "labels by edit permission", role: normevent.RoleNone, auth: harnessdispatch.AuthOptions{JiraLabelsByEditPermission: true}},
		{name: "kill switch", role: normevent.RoleRead, noCand: true},
		{name: "GitLab", role: normevent.RoleRead, edit: func(e *normevent.Event) { e.Source.System = normevent.SystemGitLab }},
		{name: "trigger fails for an agent the actor may start", role: normevent.RoleTriage, cands: withFailing("triage"), wantErr: "agent custom, which the actor may start, failed to evaluate"},
		{name: "trigger fails for an agent the actor may not start", role: normevent.RoleTriage, cands: withFailing("coder"), want: []string{"code"}},
		{name: "trigger fails and nothing else matches", role: normevent.RoleTriage, cands: withFailing("triage")[:1]},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ev := jiraLabelAddedEvent(tt.role)
			if tt.edit != nil {
				tt.edit(ev)
			}
			m := &Matcher{Candidates: candidates, Auth: tt.auth}
			if tt.noCand {
				m.Candidates = nil
			}
			if tt.cands != nil {
				m.Candidates = tt.cands
			}
			got, err := m.RefusedAgents(ev)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
