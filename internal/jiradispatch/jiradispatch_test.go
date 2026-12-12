package jiradispatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/dispatch"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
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
	require.NoError(t, githubDispatcher(fake).Dispatch(context.Background(), record))

	assert.Equal(t, []string{"acme", "widgets", "fullsend-jira-poll.yml", "main"}, []string{fake.owner, fake.repo, fake.file, fake.ref})
	assert.Len(t, fake.inputs, 2)
	got, err := VerifyRecord("s3cret", "acme/widgets", fake.inputs[RecordInput], fake.inputs[SignatureInput])
	require.NoError(t, err)
	assert.Equal(t, record.Agent, got.Agent)
	assert.Equal(t, record.TriggerSource, got.TriggerSource)
	assert.JSONEq(t, string(record.EventPayload), string(got.EventPayload))
}

// TestGitHubDispatcher_InputBudgetBoundary is the card's T2 on this path:
// a record whose inputs take exactly GitHub's limit is sent, and one byte
// more is refused with dispatch.ErrTransportBudget before any call.
func TestGitHubDispatcher_InputBudgetBoundary(t *testing.T) {
	padded := func(n int) jirapoll.DispatchRecord {
		return jirapoll.DispatchRecord{Agent: "triage", StatusNumber: strings.Repeat("x", n), EventPayload: json.RawMessage(`{}`)}
	}
	size := func(r jirapoll.DispatchRecord) int {
		raw, err := json.Marshal(r)
		require.NoError(t, err)
		encoded, err := json.Marshal(map[string]string{RecordInput: string(raw), SignatureInput: SignRecord("s3cret", "acme/widgets", raw)})
		require.NoError(t, err)
		return len(encoded)
	}
	n := maxDispatchInputs - size(padded(0))
	require.Equal(t, maxDispatchInputs, size(padded(n)))

	fake := &fakeWorkflowDispatcher{}
	require.NoError(t, githubDispatcher(fake).Dispatch(context.Background(), padded(n)))
	assert.Equal(t, 1, fake.calls)

	err := githubDispatcher(fake).Dispatch(context.Background(), padded(n+1))
	assert.ErrorIs(t, err, dispatch.ErrTransportBudget)
	assert.Equal(t, 1, fake.calls, "a refused record makes no call")
}

func TestGitHubDispatcher_StopsOnRateLimitAndDeadline(t *testing.T) {
	record := dispatchRecord(t, "triage")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, tc := range map[string]struct {
		ctx      context.Context
		deadline time.Time
		err      error
		stop     bool
	}{
		"rate limit":       {ctx: context.Background(), err: &gh.APIError{StatusCode: http.StatusTooManyRequests, Message: "slow down"}, stop: true},
		"deadline passed":  {ctx: context.Background(), deadline: time.Now().Add(-time.Second), stop: true},
		"cycle cancelled":  {ctx: cancelled, stop: true},
		"workflow missing": {ctx: context.Background(), err: &gh.APIError{StatusCode: http.StatusNotFound, Message: "Not Found"}},
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeWorkflowDispatcher{err: tc.err}
			d := githubDispatcher(fake)
			d.Deadline = tc.deadline
			err := d.Dispatch(tc.ctx, record)
			require.Error(t, err)
			assert.Equal(t, tc.stop, errors.Is(err, jirapoll.ErrStopDispatch), "stop: %v", err)
			if tc.err != nil {
				assert.ErrorIs(t, err, tc.err)
			}
		})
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
	sig := SignRecord("s3cret", "Acme/Widgets", []byte(raw))
	// Pins the message, HMAC-SHA256 over "fullsend-jira-record-v1\n" +
	// "acme/widgets\n" + record: a poll and a record run on different
	// CLI versions must agree on it.
	require.Equal(t, "ddcdd86a20f35fc04a0e58a5de79d69cf14f79b2722d0c728dd65143839be1c6", sig)

	got, err := VerifyRecord("s3cret", "acme/widgets", raw, sig)
	require.NoError(t, err)
	assert.Equal(t, "triage", got.Agent)
	_, err = VerifyRecord("s3cret", "Acme/WIDGETS", raw, SignRecord("s3cret", "acme/widgets", []byte(raw)))
	require.NoError(t, err, "the repository's case does not matter on either side")

	for name, tc := range map[string]struct{ secret, repo, record, sig string }{
		"other secret":      {"other", "acme/widgets", raw, sig},
		"other repository":  {"s3cret", "acme/other", raw, sig},
		"changed record":    {"s3cret", "acme/widgets", strings.Replace(raw, "triage", "code", 1), sig},
		"no signature":      {"s3cret", "acme/widgets", raw, ""},
		"upper-case digest": {"s3cret", "acme/widgets", raw, strings.ToUpper(sig)},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := VerifyRecord(tc.secret, tc.repo, tc.record, tc.sig)
			assert.ErrorIs(t, err, ErrBadRecordSignature)
		})
	}

	// An empty secret or repository is refused outright: an empty key
	// would verify a signature anyone can make.
	emptySig := SignRecord("", "", []byte(raw))
	for _, args := range [][2]string{{"", "acme/widgets"}, {"s3cret", ""}, {"", ""}} {
		_, err := VerifyRecord(args[0], args[1], raw, emptySig)
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrBadRecordSignature)
	}

	notJSON := "{"
	_, err = VerifyRecord("s3cret", "acme/widgets", notJSON, SignRecord("s3cret", "acme/widgets", []byte(notJSON)))
	assert.ErrorContains(t, err, "parse signed record")
}
