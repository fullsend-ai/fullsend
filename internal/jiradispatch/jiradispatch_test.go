package jiradispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/dispatch"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/internal/forge/gitlab"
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

// jiraLabelAddedEvent returns the Jira poll adapter's label-added example
// (jira-label-added.json) with label as the added label, both in the
// transition and in the work item's labels, and role as the actor's role.
func jiraLabelAddedEvent(t *testing.T, label string, role normevent.ActorRole) *normevent.Event {
	t.Helper()
	ev := normativeExample(t, "jira-label-added.json")
	i := slices.Index(ev.State.Labels, ev.Transition.Label.Name)
	require.GreaterOrEqual(t, i, 0, "the example's labels include the added label")
	ev.State.Labels[i] = label
	ev.Transition.Label.Name = label
	ev.Actor.Role = role
	return ev
}

func TestJiraLabelAddedEvent_IsValid(t *testing.T) {
	// The poller skips an event that fails validation before the matcher
	// sees it, so the label-added events these tests match must be valid.
	for _, role := range []normevent.ActorRole{normevent.RoleNone, normevent.RoleTriage, normevent.RoleWrite} {
		ev := jiraLabelAddedEvent(t, "ready-to-code", role)
		require.NoError(t, ev.Validate(), role)
		assert.Equal(t, role, ev.Actor.Role)
		assert.Equal(t, "ready-to-code", ev.Transition.Label.Name)
		assert.Contains(t, ev.State.Labels, "ready-to-code")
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
		{Name: "triage", Harness: &harness.Harness{Role: "triage", Trigger: trigger, TimeoutMinutes: 10, ValidationLoop: &harness.ValidationLoop{MaxIterations: 2}}},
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
	assert.Equal(t, 20, r.RunMinutes, "the run budget stays on the record for the lease check")
	out, err := json.Marshal(r)
	require.NoError(t, err)
	assert.NotContains(t, string(out), "imeout", "the timeout is not part of the dispatch output")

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
	records, err := m.Match(context.Background(), jiraLabelAddedEvent(t, "ready-to-code", normevent.RoleNone))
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
	records, err := m.Match(context.Background(), jiraLabelAddedEvent(t, "ready-to-code", normevent.RoleWrite))
	require.NoError(t, err)
	assert.Equal(t, []string{"code"}, agents(records), "a Jira label still starts an agent")
}

type fakeEventPipelineDispatcher struct {
	stage string
	event *normevent.Event
	err   error
}

func (f *fakeEventPipelineDispatcher) DispatchJiraEvent(_ context.Context, _ time.Time, stage string, event *normevent.Event) error {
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
	assert.NotErrorIs(t, err, jirapoll.ErrDiscardRecord)
}

func TestGitLabDispatcher_MarksBudgetRefusalDiscardable(t *testing.T) {
	pipeline := &fakeEventPipelineDispatcher{err: dispatch.ErrTransportBudget}
	var dispatcher jirapoll.RecordDispatcher = GitLabDispatcher{Poller: pipeline}
	_, preflights := dispatcher.(jirapoll.RecordBudgetChecker)
	assert.False(t, preflights, "the GitLab transport checks each record when sending")

	err := dispatcher.Dispatch(context.Background(), dispatchRecord(t, "triage"))
	assert.ErrorIs(t, err, dispatch.ErrTransportBudget)
	assert.ErrorIs(t, err, jirapoll.ErrDiscardRecord)
}

// creationLimitErr is the error the GitLab client returns for GitLab's
// pipeline creation limit.
var creationLimitErr = fmt.Errorf("create pipeline with inputs: %w", &gitlab.APIError{
	StatusCode: http.StatusBadRequest,
	Message:    "base: Too many pipelines created in the last minute. Try again later.",
})

// limitedPipelines is a GitLab that creates at most perWindow pipelines in
// each window and refuses the rest with the pipeline creation limit. A
// window of zero never resets.
type limitedPipelines struct {
	perWindow int
	window    time.Duration

	windowStart time.Time
	inWindow    int
	created     int
	refused     int
	deadlines   []time.Time
}

func (l *limitedPipelines) DispatchJiraEvent(_ context.Context, deadline time.Time, _ string, _ *normevent.Event) error {
	l.deadlines = append(l.deadlines, deadline)
	if l.window > 0 && time.Since(l.windowStart) >= l.window {
		l.windowStart, l.inWindow = time.Now(), 0
	}
	if l.inWindow >= l.perWindow {
		l.refused++
		return creationLimitErr
	}
	l.inWindow++
	l.created++
	return nil
}

// An issue with more records than GitLab's pipeline creation limit allows
// in one window finishes in one cycle: the record refused by the limit is
// tried again after the window resets, and every record's pipeline is
// created exactly once.
func TestGitLabDispatcher_WaitsOutPipelineCreationLimit(t *testing.T) {
	record := dispatchRecord(t, "triage")
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		pipelines := &limitedPipelines{perWindow: 25, window: time.Minute, windowStart: start}
		d := GitLabDispatcher{Poller: pipelines}
		deadline := start.Add(2 * time.Minute)
		for i := range 30 {
			require.NoError(t, d.DispatchBy(t.Context(), deadline, record), "record %d", i+1)
		}
		assert.Equal(t, time.Minute, time.Since(start), "one retry wait")
		assert.Equal(t, 30, pipelines.created, "pipelines created")
		assert.Equal(t, 1, pipelines.refused, "creates refused by the limit: record 26, once")
		for i, got := range pipelines.deadlines {
			assert.True(t, got.Equal(deadline), "create %d had deadline %s, want %s", i+1, got, deadline)
		}
	})
}

// When GitLab's pipeline creation limit would not reset before the
// deadline, or there is no deadline, the dispatcher stops the cycle's
// dispatching at once instead of waiting.
func TestGitLabDispatcher_CreationLimitStopsWithoutTimeToWait(t *testing.T) {
	record := dispatchRecord(t, "triage")
	for name, call := range map[string]func(GitLabDispatcher) error{
		"deadline before the wait ends": func(d GitLabDispatcher) error {
			return d.DispatchBy(context.Background(), time.Now().Add(time.Second), record)
		},
		"no deadline": func(d GitLabDispatcher) error {
			return d.Dispatch(context.Background(), record)
		},
	} {
		t.Run(name, func(t *testing.T) {
			pipelines := &limitedPipelines{perWindow: 0}
			start := time.Now()
			err := call(GitLabDispatcher{Poller: pipelines})
			assert.ErrorIs(t, err, jirapoll.ErrStopDispatch)
			assert.True(t, gitlab.IsPipelineCreationLimit(err), "the GitLab error stays in the chain: %v", err)
			assert.Contains(t, err.Error(), "would not reset before the dispatch deadline")
			assert.Equal(t, 1, pipelines.refused, "creates sent")
			assert.Less(t, time.Since(start), 5*time.Second, "the dispatcher waited")
		})
	}
}

// A caller that cancels while the dispatcher waits out the creation limit
// ends the wait, and dispatching stops.
func TestGitLabDispatcher_CreationLimitWaitEndsWithTheCaller(t *testing.T) {
	pipelines := &limitedPipelines{perWindow: 0}
	d := GitLabDispatcher{Poller: pipelines, CreationLimitWait: time.Minute}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := d.DispatchBy(ctx, time.Now().Add(time.Hour), dispatchRecord(t, "triage"))
	assert.ErrorIs(t, err, jirapoll.ErrStopDispatch)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, 1, pipelines.refused, "creates sent")
}

// A 400 that is not the pipeline creation limit fails only its record:
// the dispatcher neither waits nor stops the cycle.
func TestGitLabDispatcher_OtherValidationErrorFailsTheRecord(t *testing.T) {
	rejected := &gitlab.APIError{StatusCode: http.StatusBadRequest, Message: "Reference not found"}
	pipelines := &fakeEventPipelineDispatcher{err: rejected}
	err := GitLabDispatcher{Poller: pipelines}.DispatchBy(context.Background(), time.Now().Add(time.Hour), dispatchRecord(t, "triage"))
	assert.ErrorIs(t, err, rejected)
	assert.NotErrorIs(t, err, jirapoll.ErrStopDispatch)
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
	verified, notVerified := true, false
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
		{name: "verified role below threshold", role: normevent.RoleRead, edit: func(e *normevent.Event) { e.Actor.RoleVerified = &verified }, want: []string{"code"}},
		{name: "role lookup failed", role: normevent.RoleRead, edit: func(e *normevent.Event) { e.Actor.RoleVerified = &notVerified }},
		{name: "labels by edit permission", role: normevent.RoleNone, auth: harnessdispatch.AuthOptions{JiraLabelsByEditPermission: true}},
		{name: "kill switch", role: normevent.RoleRead, noCand: true},
		{name: "GitLab", role: normevent.RoleRead, edit: func(e *normevent.Event) { e.Source.System = normevent.SystemGitLab }},
		{name: "trigger fails for an agent the actor may start", role: normevent.RoleTriage, cands: withFailing("triage"), wantErr: `agent "custom", which the actor may start, failed to evaluate`},
		{name: "trigger fails for an agent the actor may not start", role: normevent.RoleTriage, cands: withFailing("coder"), want: []string{"code"}},
		{name: "trigger fails and nothing else matches", role: normevent.RoleTriage, cands: withFailing("triage")[:1]},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ev := jiraLabelAddedEvent(t, "ready-to-code", tt.role)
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

// fakeWorkflowDispatcher records each workflow_dispatch call. It answers
// with err, or with the context's error when the context has ended, as
// the live client does.
type fakeWorkflowDispatcher struct {
	calls  int
	owner  string
	repo   string
	file   string
	ref    string
	inputs map[string]string
	err    error
}

func (f *fakeWorkflowDispatcher) DispatchWorkflow(ctx context.Context, owner, repo, workflowFile, ref string, inputs map[string]string) error {
	f.calls++
	f.owner, f.repo, f.file, f.ref, f.inputs = owner, repo, workflowFile, ref, inputs
	if err := ctx.Err(); err != nil {
		return err
	}
	return f.err
}

func githubDispatcher(fake *fakeWorkflowDispatcher) GitHubDispatcher {
	return GitHubDispatcher{Client: fake, Owner: "acme", Repo: "widgets", Workflow: "fullsend-jira-poll.yml", Ref: "main", Secret: "s3cret"}
}

func TestGitHubDispatcher_SendsSignedRecord(t *testing.T) {
	fake := &fakeWorkflowDispatcher{}
	record := dispatchRecord(t, "triage")
	record.TriggerSource = "jira"
	before := time.Now()
	require.NoError(t, githubDispatcher(fake).Dispatch(context.Background(), record))
	after := time.Now()

	assert.Equal(t, []string{"acme", "widgets", "fullsend-jira-poll.yml", "main"}, []string{fake.owner, fake.repo, fake.file, fake.ref})
	assert.Len(t, fake.inputs, 2)
	got, err := VerifyRecord("s3cret", "acme/widgets", fake.inputs[RecordInput], fake.inputs[SignatureInput], time.Now())
	require.NoError(t, err)
	assert.Equal(t, record.Agent, got.Agent)
	assert.Equal(t, record.TriggerSource, got.TriggerSource)
	assert.JSONEq(t, string(record.EventPayload), string(got.EventPayload))

	// The signature verifies until RecordValidity after the send, to the
	// second, and no longer.
	assert.Equal(t, 25*time.Hour, RecordValidity, "docs/cli/poll.md states this window")
	_, err = VerifyRecord("s3cret", "acme/widgets", fake.inputs[RecordInput], fake.inputs[SignatureInput], before.Add(RecordValidity-time.Second))
	assert.NoError(t, err, "the signature verifies until RecordValidity after the send")
	_, err = VerifyRecord("s3cret", "acme/widgets", fake.inputs[RecordInput], fake.inputs[SignatureInput], after.Add(RecordValidity+time.Second))
	assert.ErrorIs(t, err, ErrRecordExpired, "the signature expires RecordValidity after the send")
}

// TestGitHubDispatcher_InputBudgetBoundary is the card's T2 on this path:
// a record whose inputs take exactly GitHub's limit is sent, and one byte
// more is refused with dispatch.ErrTransportBudget before any call.
func TestGitHubDispatcher_InputBudgetBoundary(t *testing.T) {
	padded := func(padding string) jirapoll.DispatchRecord {
		return jirapoll.DispatchRecord{Agent: "triage", StatusNumber: padding, EventPayload: json.RawMessage(`{}`)}
	}
	encode := func(r jirapoll.DispatchRecord) []byte {
		raw, err := json.Marshal(r)
		require.NoError(t, err)
		encoded, err := json.Marshal(map[string]string{RecordInput: string(raw), SignatureInput: SignRecord("s3cret", "acme/widgets", time.Now().Add(RecordValidity), raw)})
		require.NoError(t, err)
		return encoded
	}
	n := maxDispatchInputs - len(encode(padded("")))
	for name, char := range map[string]string{"ASCII": "x", "multibyte": "é"} {
		t.Run(name, func(t *testing.T) {
			padding := strings.Repeat(char, n/len(char)) + strings.Repeat("x", n%len(char))
			fits, over := padded(padding), padded(padding+"x")
			require.Len(t, encode(fits), maxDispatchInputs)
			encoded := encode(over)
			require.Len(t, encoded, maxDispatchInputs+1)
			if len(char) > 1 {
				assert.Less(t, utf8.RuneCount(encoded), maxDispatchInputs)
			}

			fake := &fakeWorkflowDispatcher{}
			d := githubDispatcher(fake)
			require.NoError(t, d.CheckRecordBudget(fits))
			err := d.CheckRecordBudget(over)
			require.ErrorIs(t, err, dispatch.ErrTransportBudget)
			assert.ErrorContains(t, err, "65536 bytes")
			assert.Zero(t, fake.calls, "checking the budget makes no calls")

			require.NoError(t, d.Dispatch(context.Background(), fits))
			assert.Equal(t, 1, fake.calls)
			assert.ErrorIs(t, d.Dispatch(context.Background(), over), dispatch.ErrTransportBudget)
			assert.Equal(t, 1, fake.calls, "a refused record makes no call")
		})
	}
}

func TestGitHubDispatcher_StopsOnRateLimitAndDeadline(t *testing.T) {
	record := dispatchRecord(t, "triage")
	oversized := jirapoll.DispatchRecord{Agent: "triage", StatusNumber: strings.Repeat("x", maxDispatchInputs), EventPayload: json.RawMessage(`{}`)}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, tc := range map[string]struct {
		ctx      context.Context
		deadline time.Time
		record   *jirapoll.DispatchRecord
		err      error
		stop     bool
		calls    int
	}{
		"rate limit":      {ctx: context.Background(), err: &gh.APIError{StatusCode: http.StatusTooManyRequests, Message: "slow down"}, stop: true, calls: 1},
		"deadline passed": {ctx: context.Background(), deadline: time.Now().Add(-time.Second), stop: true},
		"cycle cancelled": {ctx: cancelled, stop: true},
		// The deadline comes first: past it, even an oversized record
		// stops sending for the cycle.
		"deadline passed, oversized": {ctx: context.Background(), deadline: time.Now().Add(-time.Second), record: &oversized, stop: true},
		"workflow missing":           {ctx: context.Background(), err: &gh.APIError{StatusCode: http.StatusNotFound, Message: "Not Found"}, calls: 1},
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeWorkflowDispatcher{err: tc.err}
			d := githubDispatcher(fake)
			d.Deadline = tc.deadline
			r := record
			if tc.record != nil {
				r = *tc.record
			}
			err := d.Dispatch(tc.ctx, r)
			require.Error(t, err)
			assert.Equal(t, tc.stop, errors.Is(err, jirapoll.ErrStopDispatch), "stop: %v", err)
			assert.NotErrorIs(t, err, dispatch.ErrTransportBudget)
			assert.Equal(t, tc.calls, fake.calls)
			if tc.err != nil {
				assert.ErrorIs(t, err, tc.err)
			}
		})
	}
}

// TestGitHubDispatcher_RateLimit runs the live client against GitHub's
// rate-limit answers. A limit the client can wait out inside the deadline
// is waited out and the record sent, so an issue with more records than one
// burst still goes out whole in one cycle. One that outlasts the deadline,
// or that the client gives up on after its retries, stops the cycle.
func TestGitHubDispatcher_RateLimit(t *testing.T) {
	limits := map[string]func(w http.ResponseWriter, retryAfter string){
		"429": func(w http.ResponseWriter, retryAfter string) {
			w.Header().Set("Retry-After", retryAfter)
			w.WriteHeader(http.StatusTooManyRequests)
		},
		"secondary limit": func(w http.ResponseWriter, retryAfter string) {
			w.Header().Set("Retry-After", retryAfter)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`))
		},
	}
	cases := map[string]struct {
		limited    int32 // answers that are rate limits before GitHub accepts
		retryAfter string
		window     time.Duration // from the send to the deadline
		stop       bool
		requests   int32
	}{
		"waited out":          {limited: 1, retryAfter: "1", window: time.Minute, requests: 2},
		"outlasts the window": {limited: 100, retryAfter: "30", window: time.Second, stop: true, requests: 1},
		"client gives up":     {limited: 100, retryAfter: "1", window: time.Minute, stop: true, requests: 5},
	}
	for limit, respond := range limits {
		for name, tc := range cases {
			t.Run(limit+"/"+name, func(t *testing.T) {
				t.Parallel()
				var requests atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if requests.Add(1) <= tc.limited {
						respond(w, tc.retryAfter)
						return
					}
					w.WriteHeader(http.StatusNoContent)
				}))
				defer srv.Close()
				d := githubDispatcher(nil)
				d.Client = gh.New("test-token").WithBaseURL(srv.URL)
				d.Deadline = time.Now().Add(tc.window)

				err := d.Dispatch(context.Background(), dispatchRecord(t, "triage"))
				if tc.stop {
					assert.ErrorIs(t, err, jirapoll.ErrStopDispatch)
					assert.True(t, gh.IsRateLimitError(err), "err: %v", err)
				} else {
					assert.NoError(t, err)
				}
				assert.Equal(t, tc.requests, requests.Load())
			})
		}
	}
}

func TestGitHubDispatcher_RefusesBeforeSending(t *testing.T) {
	fake := &fakeWorkflowDispatcher{}
	d := githubDispatcher(fake)
	d.Secret = ""
	require.Error(t, d.Dispatch(context.Background(), dispatchRecord(t, "triage")))
	assert.Zero(t, fake.calls, "an unsigned record is never sent")

	err := githubDispatcher(fake).Dispatch(context.Background(), jirapoll.DispatchRecord{Agent: "triage", EventPayload: json.RawMessage(`{`)})
	require.Error(t, err)
	assert.NotErrorIs(t, err, jirapoll.ErrStopDispatch, "one bad record does not stop the cycle")
	assert.Zero(t, fake.calls, "an unencodable record is never sent")
}

func TestVerifyRecord(t *testing.T) {
	raw := `{"agent":"triage","event_type":"comment","event_payload":{}}`
	expires := time.Unix(1765600000, 0)
	sig := SignRecord("s3cret", "Acme/Widgets", expires, []byte(raw))
	// Pins the signature: the expiry, a dot, and HMAC-SHA256 over
	// "fullsend-jira-record-v1\n" + "acme/widgets\n" + "1765600000\n" +
	// record. A poll and a record run on different CLI versions must agree
	// on it.
	require.Equal(t, "1765600000.835a5b2f2eee3b127096b3b050352852570d2a2607f79fcb5ea7f1347f3256e5", sig)

	before := expires.Add(-time.Hour)
	got, err := VerifyRecord("s3cret", "acme/widgets", raw, sig, before)
	require.NoError(t, err)
	assert.Equal(t, "triage", got.Agent)
	_, err = VerifyRecord("s3cret", "Acme/WIDGETS", raw, SignRecord("s3cret", "acme/widgets", expires, []byte(raw)), before)
	require.NoError(t, err, "the repository's case does not matter on either side")

	_, err = VerifyRecord("s3cret", "acme/widgets", raw, sig, expires)
	require.NoError(t, err, "a signature verifies up to its expiry")
	_, err = VerifyRecord("s3cret", "acme/widgets", raw, sig, expires.Add(time.Second))
	assert.ErrorIs(t, err, ErrRecordExpired)

	_, mac, _ := strings.Cut(sig, ".")
	for name, tc := range map[string]struct{ secret, repo, record, sig string }{
		"other secret":      {"other", "acme/widgets", raw, sig},
		"other repository":  {"s3cret", "acme/other", raw, sig},
		"changed record":    {"s3cret", "acme/widgets", strings.Replace(raw, "triage", "code", 1), sig},
		"later expiry":      {"s3cret", "acme/widgets", raw, "1765700000." + mac},
		"expiry rewritten":  {"s3cret", "acme/widgets", raw, "+1765600000." + mac},
		"no expiry":         {"s3cret", "acme/widgets", raw, mac},
		"no signature":      {"s3cret", "acme/widgets", raw, ""},
		"upper-case digest": {"s3cret", "acme/widgets", raw, strings.ToUpper(sig)},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := VerifyRecord(tc.secret, tc.repo, tc.record, tc.sig, before)
			assert.ErrorIs(t, err, ErrBadRecordSignature)
		})
	}

	// An empty secret or repository is refused outright: an empty key
	// would verify a signature anyone can make.
	emptySig := SignRecord("", "", expires, []byte(raw))
	for _, args := range [][2]string{{"", "acme/widgets"}, {"s3cret", ""}, {"", ""}} {
		_, err := VerifyRecord(args[0], args[1], raw, emptySig, before)
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrBadRecordSignature)
	}

	notJSON := "{"
	_, err = VerifyRecord("s3cret", "acme/widgets", notJSON, SignRecord("s3cret", "acme/widgets", expires, []byte(notJSON)), before)
	assert.ErrorContains(t, err, "parse signed record")
}

// TestDocsStateTheLimits checks that the relevant sections state the
// implementation's limits without imposing a particular sentence.
func TestDocsStateTheLimits(t *testing.T) {
	require.Zero(t, RecordValidity%time.Hour, "the documents state RecordValidity in whole hours")
	bytes := fmt.Sprintf("%d,%03d", maxDispatchInputs/1000, maxDispatchInputs%1000)
	hours := fmt.Sprint(int(RecordValidity / time.Hour))
	byteLimit := regexp.MustCompile(`\b` + regexp.QuoteMeta(bytes) + `\s+bytes\b`)
	validity := regexp.MustCompile(`\b` + regexp.QuoteMeta(hours) + `\s+hours\b`)
	nextSection := regexp.MustCompile(`(?m)^#{1,2} `)
	cli := filepath.Join("..", "..", "docs", "cli", "poll.md")
	guide := filepath.Join("..", "..", "docs", "guides", "user", "jira-integration.md")
	for _, tc := range []struct {
		doc, heading string
		limit        *regexp.Regexp
		count        int
	}{
		{cli, "### Direct Jira polling", byteLimit, 1},
		{cli, "### Direct Jira polling", validity, 1},
		{guide, "## Poll coordination", byteLimit, 1},
		{guide, "## Scheduled workflow", validity, 2},
		{guide, "## Upgrading the Jira poller", validity, 1},
	} {
		raw, err := os.ReadFile(tc.doc)
		require.NoError(t, err)
		_, section, found := strings.Cut(string(raw), "\n"+tc.heading+"\n")
		require.True(t, found, "%s has no section %q", tc.doc, tc.heading)
		if end := nextSection.FindStringIndex(section); end != nil {
			section = section[:end[0]]
		}
		assert.Len(t, tc.limit.FindAllString(section, -1), tc.count, "%s %q should state %s", tc.doc, tc.heading, tc.limit)
	}
}

func TestRunMinutes(t *testing.T) {
	for _, tt := range []struct {
		h    harness.Harness
		want int
	}{
		{harness.Harness{}, DefaultTimeoutMinutes},
		{harness.Harness{TimeoutMinutes: 10}, 10},
		{harness.Harness{TimeoutMinutes: 10, ValidationLoop: &harness.ValidationLoop{MaxIterations: 1}}, 10},
		{harness.Harness{TimeoutMinutes: 10, ValidationLoop: &harness.ValidationLoop{MaxIterations: 3}}, 30},
		{harness.Harness{ValidationLoop: &harness.ValidationLoop{MaxIterations: 2}}, 2 * DefaultTimeoutMinutes},
	} {
		assert.Equal(t, tt.want, RunMinutes(&tt.h))
	}
}
