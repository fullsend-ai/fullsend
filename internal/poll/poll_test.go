package poll

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/dispatch"
)

func TestSplitOwnerRepo(t *testing.T) {
	tests := []struct {
		input     string
		wantOwner string
		wantRepo  string
	}{
		{"org/project", "org", "project"},
		{"org/sub/project", "org/sub", "project"},
		{"org/sub1/sub2/project", "org/sub1/sub2", "project"},
		{"project", "", "project"},
	}
	for _, tc := range tests {
		owner, repo := splitOwnerRepo(tc.input)
		if owner != tc.wantOwner || repo != tc.wantRepo {
			t.Errorf("splitOwnerRepo(%q) = (%q, %q), want (%q, %q)",
				tc.input, owner, repo, tc.wantOwner, tc.wantRepo)
		}
	}
}

func TestNew(t *testing.T) {
	mc := newMockClient()
	p := New(mc, nil, "org/sub/project", Options{
		BotUserID: 42,
		GitLabURL: "https://gitlab.example.com",
	})
	if p.owner != "org/sub" {
		t.Errorf("owner = %q, want %q", p.owner, "org/sub")
	}
	if p.repo != "project" {
		t.Errorf("repo = %q, want %q", p.repo, "project")
	}
	if p.botUserID != 42 {
		t.Errorf("botUserID = %d, want 42", p.botUserID)
	}
	if p.gitlabURL != "https://gitlab.example.com" {
		t.Errorf("gitlabURL = %q, want %q", p.gitlabURL, "https://gitlab.example.com")
	}
}

func TestNewDefaultGitLabURL(t *testing.T) {
	p := New(newMockClient(), nil, "org/project", Options{})
	if p.gitlabURL != "https://gitlab.com" {
		t.Errorf("gitlabURL = %q, want default %q", p.gitlabURL, "https://gitlab.com")
	}
}

type stubRouter struct {
	stages []string
	err    error
}

func (r *stubRouter) Route(_ *dispatch.NormalizedEvent) ([]string, error) {
	return r.stages, r.err
}

// labelStubRouter routes to one stage only when the event's state.labels
// carry the trigger label — the shape of a CEL trigger keyed on
// state.labels — and records the events it routed, so a test can assert on
// the bounded fields the poller hands the matcher.
type labelStubRouter struct {
	trigger string
	matched []int
	routed  []*dispatch.NormalizedEvent
}

func (r *labelStubRouter) Route(ev *dispatch.NormalizedEvent) ([]string, error) {
	r.routed = append(r.routed, ev)
	for _, label := range ev.State.Labels {
		if label == r.trigger {
			r.matched = append(r.matched, ev.Entity.ID)
			return []string{"triage"}, nil
		}
	}
	return nil, nil
}

func TestRunEmptyPoll(t *testing.T) {
	mc := newMockClient()

	p := New(mc, nil, "org/project", withTestSecret(Options{Mode: "events"}))

	err := p.Run(context.Background())
	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	// No events discovered, no pipelines should be created.
	if mc.pipelineCounter != 0 {
		t.Errorf("expected 0 pipelines, got %d", mc.pipelineCounter)
	}

	got, ok := mc.getPollState()
	if !ok || got.LastPollAtFull == "" {
		t.Error("watermark not updated")
	}
	if mc.forceCommits != 1 {
		t.Errorf("force commits = %d, want 1 (one persist per poll cycle)", mc.forceCommits)
	}
}

func TestRunSlashMode(t *testing.T) {
	// When mode is "slash", the poller should use the fast watermark.
	now := time.Now()
	seeded := now.Add(-5 * time.Minute).Format(time.RFC3339)
	mc := newMockClient()
	mc.setSlashState(persistedPollState{LastPollAtFast: seeded})

	p := New(mc, nil, "org/project", withTestSecret(Options{Mode: "slash"}))

	err := p.Run(context.Background())
	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	got, ok := mc.getSlashState()
	if !ok || got.LastPollAtFast == "" {
		t.Error("fast watermark not updated in slash mode")
	}
	if got.LastPollAtFast == seeded {
		t.Error("expected fast watermark to advance from the seeded value, but updateWatermark did not run")
	}
	if _, ok := mc.getPollState(); ok {
		t.Error("slash mode must not write the events branch")
	}
	if mc.forceCommits != 1 {
		t.Errorf("force commits = %d, want 1 (one persist per poll cycle)", mc.forceCommits)
	}
}

func TestRunEventsMode(t *testing.T) {
	// When mode is "events", the poller should use the full watermark.
	mc := newMockClient()

	p := New(mc, nil, "org/project", withTestSecret(Options{Mode: "events"}))

	err := p.Run(context.Background())
	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	got, ok := mc.getPollState()
	if !ok || got.LastPollAtFull == "" {
		t.Error("full watermark not updated in events mode")
	}
}

func TestRunDefaultModeIsEvents(t *testing.T) {
	// When mode is empty (default), the poller should behave like events mode.
	mc := newMockClient()

	p := New(mc, nil, "org/project", withTestSecret(Options{}))

	err := p.Run(context.Background())
	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	got, ok := mc.getPollState()
	if !ok || got.LastPollAtFull == "" {
		t.Error("full watermark not updated on default mode")
	}
}

func TestTrackFailure(t *testing.T) {
	var min time.Time
	t1 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC)

	trackFailure(&min, t1)
	if !min.Equal(t1) {
		t.Errorf("first track: got %v, want %v", min, t1)
	}

	trackFailure(&min, t2)
	if !min.Equal(t2) {
		t.Errorf("second track (earlier): got %v, want %v", min, t2)
	}

	t3 := time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC)
	trackFailure(&min, t3)
	if !min.Equal(t2) {
		t.Errorf("third track (later): got %v, want %v", min, t2)
	}
}

func TestTrackLabelFailure(t *testing.T) {
	failed := make(map[int]map[string]bool)

	trackLabelFailure(failed, RoutableEvent{Type: "issue_note", IID: 1})
	if len(failed) != 0 {
		t.Error("non-label event should not be tracked")
	}

	trackLabelFailure(failed, RoutableEvent{
		Type:         "issue_label",
		IID:          5,
		Labels:       []string{"ready-to-code"},
		ChangedLabel: "ready-to-code",
	})
	if !failed[5]["ready-to-code"] {
		t.Error("label failure not tracked")
	}
}

func TestRunFullPollWithRouterAndDispatch(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	mc.setPollState(persistedPollState{LastPollAtFull: since.Format(time.RFC3339)})
	mc.issues = []Issue{
		{IID: 1, Labels: []string{"bug"}, UpdatedAt: now, Author: UserRef{ID: 42}},
	}
	mc.notes[1] = []Note{
		{ID: 10, Body: "/fs-triage handle this", CreatedAt: now, Author: UserRef{ID: 42, Username: "alice"}},
	}
	mc.memberLevel[42] = 30
	mc.issue[1] = &Issue{IID: 1, Author: UserRef{ID: 42}}

	router := &stubRouter{stages: []string{"triage"}}
	p := New(mc, router, "group/project", withTestSecret(Options{}))

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	// Verify pipeline was created via API.
	if mc.pipelineCounter != 1 {
		t.Fatalf("expected 1 pipeline, got %d", mc.pipelineCounter)
	}

	// Verify dispatch was recorded.
	if len(p.dispatches) != 1 {
		t.Fatalf("expected 1 dispatch, got %d", len(p.dispatches))
	}
	if p.dispatches[0].Stage != "triage" {
		t.Errorf("stage = %q, want %q", p.dispatches[0].Stage, "triage")
	}

	if len(mc.emojis) != 1 {
		t.Fatalf("expected 1 emoji reaction, got %d", len(mc.emojis))
	}
	if mc.emojis[0].Emoji != "eyes" {
		t.Errorf("emoji = %q, want %q", mc.emojis[0].Emoji, "eyes")
	}
}

func TestRunMultipleStages(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	mc.setPollState(persistedPollState{LastPollAtFull: since.Format(time.RFC3339)})
	mc.issues = []Issue{
		{IID: 1, Labels: []string{"ready-to-code"}, UpdatedAt: now, Author: UserRef{ID: 5}},
	}
	mc.notes[1] = []Note{}
	mc.issue[1] = &Issue{IID: 1, Labels: []string{"ready-to-code"}, Author: UserRef{ID: 5}}
	mc.labelEvents[1] = []ResourceLabelEvent{
		{
			ID:     100,
			Action: "add",
			Label: struct {
				Name string `json:"name"`
			}{Name: "ready-to-code"},
			User: UserRef{ID: 5, Username: "dev"},
		},
	}
	mc.memberLevel[5] = 30

	router := &stubRouter{stages: []string{"triage", "code"}}
	p := New(mc, router, "group/project", withTestSecret(Options{}))

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	// Verify 2 pipelines created via API.
	if mc.pipelineCounter != 2 {
		t.Fatalf("expected 2 pipelines, got %d", mc.pipelineCounter)
	}

	if len(p.dispatches) != 2 {
		t.Fatalf("expected 2 dispatches, got %d", len(p.dispatches))
	}

	got, ok := mc.getPollState()
	if !ok || got.LabelState == nil {
		t.Error("expected label state to be persisted")
	}
	if mc.forceCommits != 1 {
		t.Errorf("force commits = %d, want 1 (one persist per poll cycle)", mc.forceCommits)
	}
	if got.LastPollAtFull == "" {
		t.Error("expected watermark to be persisted in the same commit")
	}
	if len(got.DispatchedKeysFull) == 0 {
		t.Error("expected dispatched keys to be persisted in the same commit")
	}
}

func TestRunLabelEventThreadsActorID(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	mc.setPollState(persistedPollState{LastPollAtFull: since.Format(time.RFC3339)})
	mc.issues = []Issue{
		{IID: 1, Labels: []string{"ready-to-code"}, UpdatedAt: now, Author: UserRef{ID: 5}},
	}
	mc.notes[1] = []Note{}
	mc.issue[1] = &Issue{IID: 1, Author: UserRef{ID: 5}}
	mc.labelEvents[1] = []ResourceLabelEvent{
		{
			ID:     100,
			Action: "add",
			Label: struct {
				Name string `json:"name"`
			}{Name: "ready-to-code"},
			User: UserRef{ID: 77, Username: "alice-dev"},
		},
	}
	mc.memberLevel[77] = 30

	router := &stubRouter{stages: []string{"triage"}}
	p := New(mc, router, "group/project", withTestSecret(Options{PipelineRef: "main"}))

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	if mc.pipelineCounter != 1 {
		t.Fatalf("expected 1 pipeline, got %d", mc.pipelineCounter)
	}

	vars := mc.pipelineCalls[0].Variables
	if vars["ACTOR_ID"] != "77" {
		t.Errorf("ACTOR_ID: got %q, want 77 (label author threaded through Run)", vars["ACTOR_ID"])
	}
}

// A transient failure of the label-event lookup during discovery must not
// produce a timestamp-keyed dispatch: it could duplicate an ID-keyed
// dispatch of the same addition. The label is held and dispatched, keyed
// by its occurrence ID, once the lookup recovers.
func TestRunLabelEventsLookupFailureHoldsLabelThenDispatches(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	mc.setPollState(persistedPollState{LastPollAtFull: since.Format(time.RFC3339)})
	mc.issues = []Issue{
		{IID: 1, Labels: []string{"ready-to-code"}, UpdatedAt: now, Author: UserRef{ID: 5}},
	}
	mc.notes[1] = []Note{}
	mc.issue[1] = &Issue{IID: 1, Author: UserRef{ID: 5}}
	mc.labelEvents[1] = []ResourceLabelEvent{
		{
			ID:     100,
			Action: "add",
			Label: struct {
				Name string `json:"name"`
			}{Name: "ready-to-code"},
			User: UserRef{ID: 77, Username: "alice-dev"},
		},
	}
	mc.memberLevel[77] = 30
	mc.labelEventsErr[1] = fmt.Errorf("label events unavailable")

	router := &stubRouter{stages: []string{"triage"}}
	p := New(mc, router, "group/project", withTestSecret(Options{PipelineRef: "main"}))

	if err := p.Run(context.Background()); err == nil {
		t.Fatal("Run() = nil while the label-event lookup fails, want the failure reported")
	}
	if mc.pipelineCounter != 0 {
		t.Fatalf("expected no pipeline while the label-event lookup fails, got %d", mc.pipelineCounter)
	}
	if got, ok := mc.getPollState(); ok {
		for _, l := range got.LabelState[1] {
			if l == "ready-to-code" {
				t.Error("label recorded in state although its occurrence was never dispatched")
			}
		}
	}

	delete(mc.labelEventsErr, 1)
	p = New(mc, router, "group/project", withTestSecret(Options{PipelineRef: "main"}))
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() after recovery: %v", err)
	}
	if mc.pipelineCounter != 1 {
		t.Fatalf("expected 1 pipeline after recovery, got %d", mc.pipelineCounter)
	}
}

func TestRunDispatchesBotAppliedLabel(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	mc.setPollState(persistedPollState{LastPollAtFull: since.Format(time.RFC3339)})
	mc.issues = []Issue{
		{IID: 1, Labels: []string{"ready-to-code"}, UpdatedAt: now, Author: UserRef{ID: 5}},
	}
	mc.notes[1] = []Note{}
	mc.issue[1] = &Issue{IID: 1, Author: UserRef{ID: 5}}
	mc.labelEvents[1] = []ResourceLabelEvent{
		{
			ID:     100,
			Action: "add",
			Label: struct {
				Name string `json:"name"`
			}{Name: "ready-to-code"},
			User: UserRef{ID: 200, Username: "project_1_bot_abc", Bot: true},
		},
	}
	mc.memberLevel[200] = 40

	router := &stubRouter{stages: []string{"code"}}
	p := New(mc, router, "group/project", withTestSecret(Options{BotUserID: 200}))

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	if mc.pipelineCounter != 1 {
		t.Fatalf("expected 1 pipeline for bot-applied ready-to-code, got %d", mc.pipelineCounter)
	}
	if len(p.dispatches) != 1 {
		t.Fatalf("expected 1 dispatch, got %d", len(p.dispatches))
	}
	if p.dispatches[0].Stage != "code" {
		t.Errorf("stage = %q, want %q", p.dispatches[0].Stage, "code")
	}
	vars := mc.pipelineCalls[0].Variables
	if vars["ACTOR_ID"] != "200" {
		t.Errorf("ACTOR_ID: got %q, want 200 (bot label author)", vars["ACTOR_ID"])
	}
}

func TestRunNoMatchingStages(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	mc.setPollState(persistedPollState{LastPollAtFull: since.Format(time.RFC3339)})
	mc.issues = []Issue{
		{IID: 1, Labels: []string{"bug"}, UpdatedAt: now, Author: UserRef{ID: 42}},
	}
	mc.notes[1] = []Note{
		{ID: 10, Body: "just a comment", CreatedAt: now, Author: UserRef{ID: 42, Username: "alice"}},
	}
	mc.memberLevel[42] = 30
	mc.issue[1] = &Issue{IID: 1, Author: UserRef{ID: 42}}

	router := &stubRouter{stages: nil}
	p := New(mc, router, "group/project", withTestSecret(Options{}))

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	// No matching stages → no pipelines created.
	if mc.pipelineCounter != 0 {
		t.Errorf("expected 0 pipelines, got %d", mc.pipelineCounter)
	}
}

func TestRunRouterError(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	mc.setPollState(persistedPollState{LastPollAtFull: since.Format(time.RFC3339)})
	mc.issues = []Issue{
		{IID: 1, Labels: []string{"bug"}, UpdatedAt: now, Author: UserRef{ID: 42}},
	}
	mc.notes[1] = []Note{
		{ID: 10, Body: "note", CreatedAt: now, Author: UserRef{ID: 42, Username: "alice"}},
	}
	mc.memberLevel[42] = 30
	mc.issue[1] = &Issue{IID: 1, Author: UserRef{ID: 42}}

	router := &stubRouter{err: fmt.Errorf("routing failed")}
	p := New(mc, router, "group/project", withTestSecret(Options{}))

	err := p.Run(context.Background())
	if err == nil {
		t.Fatal("Run() should return error on router failure")
	}
	if !strings.Contains(err.Error(), "dispatch core error") {
		t.Errorf("error = %q, want dispatch core error", err)
	}
}

func TestRunConversionErrorSkipsEvent(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	mc.setPollState(persistedPollState{LastPollAtFull: since.Format(time.RFC3339)})
	mc.issues = []Issue{
		{IID: 1, Labels: []string{"bug"}, UpdatedAt: now},
	}
	mc.notes[1] = []Note{
		{ID: 10, Body: "note", CreatedAt: now, Author: UserRef{ID: 0}},
	}

	router := &stubRouter{stages: []string{"triage"}}
	p := New(mc, router, "group/project", withTestSecret(Options{}))

	err := p.Run(context.Background())
	if err == nil {
		t.Fatal("Run() should return error when conversion fails")
	}

	// Conversion error → no pipelines created.
	if mc.pipelineCounter != 0 {
		t.Errorf("expected 0 pipelines for unresolvable actor, got %d", mc.pipelineCounter)
	}
	got, ok := mc.getPollState()
	if !ok || got.FailedKeysFull["note-10"] != 1 {
		t.Errorf("failed keys = %v, want note-10:1", got.FailedKeysFull)
	}
}

func TestRunMissingMRCloserIsObservedWithoutFailure(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	mc.setPollState(persistedPollState{LastPollAtFull: since.Format(time.RFC3339)})
	mc.mrs = []MergeRequest{{
		IID:             11,
		State:           "closed",
		ClosedAt:        now,
		UpdatedAt:       now,
		Author:          UserRef{ID: 42, Username: "alice"},
		SourceProjectID: 1,
		TargetProjectID: 1,
	}}
	mc.mrNotes[11] = []Note{}

	router := &stubRouter{stages: []string{"retro"}}
	p := New(mc, router, "group/project", withTestSecret(Options{Mode: "events"}))
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v, want missing-closer event to be observed without failure", err)
	}
	if mc.pipelineCounter != 0 {
		t.Fatalf("pipeline count = %d, want 0", mc.pipelineCounter)
	}
	got, ok := mc.getPollState()
	if !ok {
		t.Fatal("poll state was not persisted")
	}
	eventKey := (RoutableEvent{Type: "mr_event", Action: "closed", IID: 11, UpdatedAt: now}).Key()
	if got.FailedKeysFull[eventKey] != 0 {
		t.Errorf("failed-key count for %s = %d, want 0", eventKey, got.FailedKeysFull[eventKey])
	}
	if got.LastPollAtFull == since.Format(time.RFC3339) {
		t.Errorf("watermark remained at %s; unrouteable close should be observed", got.LastPollAtFull)
	}
}

func TestRunMissingMRMergerIsObservedWithoutFailure(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	mc.setPollState(persistedPollState{LastPollAtFull: since.Format(time.RFC3339)})
	mc.mrs = []MergeRequest{{
		IID:             11,
		State:           "merged",
		MergedAt:        now,
		UpdatedAt:       now,
		Author:          UserRef{ID: 42, Username: "alice"},
		SourceProjectID: 1,
		TargetProjectID: 1,
	}}
	mc.mrNotes[11] = []Note{}

	router := &stubRouter{stages: []string{"retro"}}
	p := New(mc, router, "group/project", withTestSecret(Options{Mode: "events"}))
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v, want missing-merger event to be observed without failure", err)
	}
	if mc.pipelineCounter != 0 {
		t.Fatalf("pipeline count = %d, want 0", mc.pipelineCounter)
	}
	got, ok := mc.getPollState()
	if !ok {
		t.Fatal("poll state was not persisted")
	}
	eventKey := (RoutableEvent{Type: "mr_event", IID: 11, UpdatedAt: now}).Key()
	if got.FailedKeysFull[eventKey] != 0 {
		t.Errorf("failed-key count for %s = %d, want 0", eventKey, got.FailedKeysFull[eventKey])
	}
	if got.LastPollAtFull == since.Format(time.RFC3339) {
		t.Errorf("watermark remained at %s; unrouteable merge should be observed", got.LastPollAtFull)
	}
}

func TestRunAllEventsFailWatermarkNotAdvanced(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	mc.setPollState(persistedPollState{
		LastPollAtFull:     since.Format(time.RFC3339),
		DispatchedKeysFull: map[string]int64{"prior-dispatch": now.Unix()},
		LabelState:         LabelState{99: {"ready-to-code"}},
	})
	mc.issues = []Issue{
		{IID: 1, Labels: []string{"bug"}, UpdatedAt: now},
		{IID: 2, Labels: []string{"bug"}, UpdatedAt: now},
	}
	mc.notes[1] = []Note{
		{ID: 10, Body: "note", CreatedAt: now, Author: UserRef{ID: 0}},
	}
	mc.notes[2] = []Note{
		{ID: 11, Body: "note", CreatedAt: now, Author: UserRef{ID: 0}},
	}

	router := &stubRouter{stages: []string{"triage"}}
	p := New(mc, router, "group/project", withTestSecret(Options{}))

	if err := p.Run(context.Background()); err == nil {
		t.Fatal("Run() should return error when all events fail")
	}

	got, ok := mc.getPollState()
	if ok && got.LastPollAtFull != "" && got.LastPollAtFull != since.Format(time.RFC3339) {
		t.Error("watermark should not be advanced when all events fail")
	}
	if mc.forceCommits != 1 {
		t.Errorf("force commits = %d, want 1 (failed keys only)", mc.forceCommits)
	}
	if !ok || got.DispatchedKeysFull["prior-dispatch"] != now.Unix() {
		t.Errorf("dispatched keys from a prior cycle should survive an all-failed persist: %v", got.DispatchedKeysFull)
	}
	if got := got.LabelState[99]; len(got) != 1 || got[0] != "ready-to-code" {
		t.Errorf("label state from a prior cycle should survive an all-failed persist: %v", got)
	}
}

func TestRunNilRouter(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	mc.setPollState(persistedPollState{LastPollAtFull: since.Format(time.RFC3339)})
	mc.issues = []Issue{
		{IID: 1, Labels: []string{"bug"}, UpdatedAt: now, Author: UserRef{ID: 42}},
	}
	mc.notes[1] = []Note{
		{ID: 10, Body: "just a comment", CreatedAt: now, Author: UserRef{ID: 42, Username: "alice"}},
	}
	mc.memberLevel[42] = 30
	mc.issue[1] = &Issue{IID: 1, Author: UserRef{ID: 42}}

	p := New(mc, nil, "group/project", withTestSecret(Options{}))

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
}

func TestRunIdempotentSecondPoll(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	mc.setPollState(persistedPollState{LastPollAtFull: since.Format(time.RFC3339)})
	mc.issues = []Issue{
		{IID: 1, Labels: []string{"bug"}, UpdatedAt: now, Author: UserRef{ID: 42}},
	}
	mc.notes[1] = []Note{
		{ID: 10, Body: "/fs-triage handle this", CreatedAt: now, Author: UserRef{ID: 42, Username: "alice"}},
	}
	mc.memberLevel[42] = 30
	mc.issue[1] = &Issue{IID: 1, Author: UserRef{ID: 42}}

	router := &stubRouter{stages: []string{"triage"}}
	p := New(mc, router, "group/project", withTestSecret(Options{}))

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("first Run() error: %v", err)
	}

	if mc.pipelineCounter != 1 {
		t.Fatalf("first run: expected 1 pipeline, got %d", mc.pipelineCounter)
	}
	if mc.forceCommits != 1 {
		t.Fatalf("first run: force commits = %d, want 1", mc.forceCommits)
	}

	// Branch-backed mock writes through, so the next cycle reads
	// the state persisted by the first run.

	p2 := New(mc, router, "group/project", withTestSecret(Options{}))
	if err := p2.Run(context.Background()); err != nil {
		t.Fatalf("second Run() error: %v", err)
	}

	// Second run should not create new pipelines (idempotent).
	if mc.pipelineCounter != 1 {
		t.Errorf("second run: expected no new pipelines (total 1), got %d", mc.pipelineCounter)
	}
	if mc.forceCommits != 2 {
		t.Errorf("second run: force commits = %d, want 2 (one persist per cycle)", mc.forceCommits)
	}
}

func TestRunEntityDedup_MultipleNotesOnSameIssue(t *testing.T) {
	// Two /fs-triage notes on the same issue within a single poll cycle
	// should dispatch only one pipeline. The second note is skipped by
	// entity-level deduplication (stage:issue-3).
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	mc.setPollState(persistedPollState{LastPollAtFull: since.Format(time.RFC3339)})
	mc.issues = []Issue{
		{IID: 3, Labels: []string{"bug"}, UpdatedAt: now, Author: UserRef{ID: 42}},
	}
	mc.notes[3] = []Note{
		{ID: 100, Body: "/fs-triage first request", CreatedAt: now.Add(-2 * time.Minute), Author: UserRef{ID: 42, Username: "alice"}},
		{ID: 101, Body: "/fs-triage second request", CreatedAt: now.Add(-1 * time.Minute), Author: UserRef{ID: 42, Username: "alice"}},
	}
	mc.memberLevel[42] = 30
	mc.issue[3] = &Issue{IID: 3, Author: UserRef{ID: 42}}

	router := &stubRouter{stages: []string{"triage"}}
	p := New(mc, router, "group/project", withTestSecret(Options{}))

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	// Only 1 pipeline should be created despite 2 matching events.
	if mc.pipelineCounter != 1 {
		t.Errorf("expected 1 pipeline (entity dedup), got %d", mc.pipelineCounter)
	}
	if len(p.dispatches) != 1 {
		t.Errorf("expected 1 dispatch record, got %d", len(p.dispatches))
	}
}

func TestRunEntityDedup_ReviewControls(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.setSlashState(persistedPollState{LastPollAtFast: now.Add(-time.Hour).Format(time.RFC3339)})
	alice := UserRef{ID: 42, Username: "alice"}
	mc.projectPaths[7] = "group/project"
	mc.memberLevel[42] = 30
	mc.mr[3] = &MergeRequest{
		IID: 3, State: "opened", Author: alice, SourceProjectID: 7, TargetProjectID: 7,
		SourceBranch: "feat", TargetBranch: "main", UpdatedAt: now, CreatedAt: now.Add(-time.Hour),
	}
	for i, body := range []string{"/fs-review-stop", "/fs-review-resume", "/fs-review-stop"} {
		mc.events = append(mc.events, ProjectEvent{
			ID: i + 1, Author: alice, CreatedAt: now.Add(time.Duration(i-3) * time.Minute),
			Note: EventNote{ID: i + 31, NoteableType: "MergeRequest", NoteableIID: 3, Body: body},
		})
	}
	p := New(mc, dispatch.NewHarnessRouter([]string{"review"}), "group/project", withTestSecret(Options{
		Mode: "slash", PipelineRef: "main", GitLabURL: "https://gitlab.example.com",
	}))
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(mc.mrLabels[3]) != 1 || mc.mrLabels[3][0] != dispatch.ReviewPauseLabel ||
		len(mc.pipelineCalls) != 1 || len(mc.postedMRNotes[3]) != 2 {
		t.Fatalf("want two stops around one review, got labels %v, %d pipelines, notes %v",
			mc.mrLabels[3], len(mc.pipelineCalls), mc.postedMRNotes[3])
	}
}

func TestRunEntityDedup_TwoFixStopNotesKeepLabelApplied(t *testing.T) {
	// Two /fs-fix-stop notes on one MR in a single cycle: the second note
	// is skipped by entity dedup and recorded as handled, but the first
	// dispatch already applied fs:fix:no-fix, so the kill switch is
	// engaged at the end of the cycle. This locks the ordering invariant
	// that makes the dedup safe for the control stage.
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	mc.setSlashState(persistedPollState{LastPollAtFast: since.Format(time.RFC3339)})
	mc.projectPaths[7] = "group/project"
	mc.mr[3] = &MergeRequest{
		IID: 3, State: "opened",
		SourceProjectID: 7, TargetProjectID: 7,
		SourceBranch: "feat", TargetBranch: "main",
		Author:    UserRef{ID: 42, Username: "alice"},
		CreatedAt: now.Add(-time.Hour),
		UpdatedAt: now,
	}
	mc.memberLevel[42] = 30
	mc.events = []ProjectEvent{
		{
			ID:        1,
			Author:    UserRef{ID: 42, Username: "alice"},
			CreatedAt: now.Add(-time.Minute),
			Note:      EventNote{ID: 31, NoteableType: "MergeRequest", NoteableIID: 3, Body: "/fs-fix-stop"},
		},
		{
			ID:        2,
			Author:    UserRef{ID: 42, Username: "alice"},
			CreatedAt: now,
			Note:      EventNote{ID: 32, NoteableType: "MergeRequest", NoteableIID: 3, Body: "/fs-fix-stop"},
		},
	}

	router := dispatch.NewHarnessRouter([]string{"triage", "code", "review", "fix", "retro"})
	p := New(mc, router, "group/project", withTestSecret(Options{
		Mode:        "slash",
		PipelineRef: "main",
		GitLabURL:   "https://gitlab.example.com",
	}))
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	if len(mc.pipelineCalls) != 0 {
		t.Errorf("pipeline calls = %d, want 0 (control stage launches no agent)", len(mc.pipelineCalls))
	}
	if len(mc.mrLabels[3]) != 1 || mc.mrLabels[3][0] != dispatch.NoFixLabel {
		t.Errorf("MR !3 labels = %v, want [%s]", mc.mrLabels[3], dispatch.NoFixLabel)
	}
	if len(mc.postedMRNotes[3]) != 1 {
		t.Errorf("MR !3 notes = %v, want exactly one confirmation (second note deduped)", mc.postedMRNotes[3])
	}

	// Both occurrences are recorded as handled while the label stays set.
	got, ok := mc.getSlashState()
	if !ok {
		t.Fatal("slash state was not persisted")
	}
	for _, key := range []string{"fix-stop:note-31", "fix-stop:note-32"} {
		if _, ok := got.DispatchedKeysFast[key]; !ok {
			t.Errorf("dispatched keys = %v, want %s recorded", got.DispatchedKeysFast, key)
		}
	}
}

func TestRunEntityDedup_DifferentIssues(t *testing.T) {
	// Notes on different issues should each dispatch their own pipeline.
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	mc.setPollState(persistedPollState{LastPollAtFull: since.Format(time.RFC3339)})
	mc.issues = []Issue{
		{IID: 3, Labels: []string{"bug"}, UpdatedAt: now, Author: UserRef{ID: 42}},
		{IID: 4, Labels: []string{"bug"}, UpdatedAt: now, Author: UserRef{ID: 43}},
	}
	mc.notes[3] = []Note{
		{ID: 100, Body: "/fs-triage", CreatedAt: now, Author: UserRef{ID: 42, Username: "alice"}},
	}
	mc.notes[4] = []Note{
		{ID: 101, Body: "/fs-triage", CreatedAt: now, Author: UserRef{ID: 43, Username: "bob"}},
	}
	mc.memberLevel[42] = 30
	mc.memberLevel[43] = 30
	mc.issue[3] = &Issue{IID: 3, Author: UserRef{ID: 42}}
	mc.issue[4] = &Issue{IID: 4, Author: UserRef{ID: 43}}

	router := &stubRouter{stages: []string{"triage"}}
	p := New(mc, router, "group/project", withTestSecret(Options{}))

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	// Different issues → 2 separate pipelines.
	if mc.pipelineCounter != 2 {
		t.Errorf("expected 2 pipelines (different entities), got %d", mc.pipelineCounter)
	}
}

func TestRunEntityDedup_DifferentStagesSameIssue(t *testing.T) {
	// Two notes on the same issue routed to different stages should
	// each dispatch (entity key includes the stage).
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	mc.setPollState(persistedPollState{LastPollAtFull: since.Format(time.RFC3339)})
	mc.issues = []Issue{
		{IID: 5, Labels: []string{"bug"}, UpdatedAt: now, Author: UserRef{ID: 42}},
	}
	mc.notes[5] = []Note{
		{ID: 200, Body: "/fs-triage", CreatedAt: now, Author: UserRef{ID: 42, Username: "alice"}},
	}
	mc.memberLevel[42] = 30
	mc.issue[5] = &Issue{IID: 5, Author: UserRef{ID: 42}}

	// Router returns two stages for the single event.
	router := &stubRouter{stages: []string{"triage", "review"}}
	p := New(mc, router, "group/project", withTestSecret(Options{}))

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}

	// Same entity, different stages → 2 pipelines.
	if mc.pipelineCounter != 2 {
		t.Errorf("expected 2 pipelines (different stages), got %d", mc.pipelineCounter)
	}
}

func TestRunLabelFailureRollback(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	mc.setPollState(persistedPollState{LastPollAtFull: since.Format(time.RFC3339)})
	mc.issues = []Issue{
		{IID: 1, Labels: []string{"ready-to-code"}, UpdatedAt: now, Author: UserRef{ID: 5}},
		{IID: 2, Labels: []string{"bug"}, UpdatedAt: now, Author: UserRef{ID: 42}},
	}
	mc.notes[1] = []Note{}
	mc.notes[2] = []Note{
		{ID: 20, Body: "hello", CreatedAt: now, Author: UserRef{ID: 42, Username: "alice"}},
	}
	mc.labelEvents[1] = []ResourceLabelEvent{
		{
			ID:     100,
			Action: "add",
			Label: struct {
				Name string `json:"name"`
			}{Name: "ready-to-code"},
			User: UserRef{ID: 0}, // zero ID -> conversion will fail
		},
	}
	mc.memberLevel[42] = 30
	mc.issue[2] = &Issue{IID: 2, Author: UserRef{ID: 42}}

	router := &stubRouter{stages: []string{"triage"}}
	p := New(mc, router, "group/project", withTestSecret(Options{}))

	if err := p.Run(context.Background()); err == nil {
		t.Fatal("Run() should return error when a label event fails conversion")
	}

	got, ok := mc.getPollState()
	if !ok {
		t.Fatal("expected label state to be persisted")
	}
	ls := got.LabelState
	if labels, ok := ls[1]; ok && len(labels) > 0 {
		for _, l := range labels {
			if l == "ready-to-code" {
				t.Error("expected ready-to-code to be rolled back from label state after dispatch failure")
			}
		}
	}
}

func slashNoteFixture(t *testing.T, failedCount int, pipelineErr error) (*mockClient, *Poller, time.Time) {
	t.Helper()
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	mc.pipelineErr = pipelineErr
	mc.setPollState(persistedPollState{
		LastPollAtFull: since.Format(time.RFC3339),
		FailedKeysFull: map[string]int{"note-10": failedCount},
	})
	mc.issues = []Issue{
		{IID: 1, Labels: []string{"bug"}, UpdatedAt: now, Author: UserRef{ID: 42}},
	}
	mc.notes[1] = []Note{
		{ID: 10, Body: "/fs-triage handle this", CreatedAt: now, Author: UserRef{ID: 42, Username: "alice"}},
	}
	mc.memberLevel[42] = 30
	mc.issue[1] = &Issue{IID: 1, Author: UserRef{ID: 42}}

	router := &stubRouter{stages: []string{"triage"}}
	p := New(mc, router, "group/project", withTestSecret(Options{PipelineRef: "main"}))
	return mc, p, since
}

func TestRunLastRetrySurfacesDrop(t *testing.T) {
	mc, p, _ := slashNoteFixture(t, maxEventRetries-1, fmt.Errorf("API error: 403 forbidden"))

	err := p.Run(context.Background())
	if err == nil {
		t.Fatal("Run() should return error on the last retry")
	}
	if !strings.Contains(err.Error(), "dispatch") {
		t.Errorf("error = %q, want dispatch failure", err)
	}
	if !strings.Contains(err.Error(), "exhausted retry budget") {
		t.Errorf("error = %q, want exhausted retry budget drop", err)
	}
	if mc.pipelineCounter != 0 {
		t.Errorf("expected 0 pipelines, got %d", mc.pipelineCounter)
	}

	got, ok := mc.getPollState()
	if !ok || got.FailedKeysFull["note-10"] != maxEventRetries {
		t.Errorf("failed keys = %v, want note-10:%d", got.FailedKeysFull, maxEventRetries)
	}
}

// TestRunTransportBudgetRefusalDropsEventWithoutRetry verifies a dispatch
// refused by the transport budget — deterministic, so a retry can never
// succeed — is dropped without spending its retry budget: no failure count
// is recorded and the watermark advances past the event, instead of three
// retries (plus a webhook handoff) of a permanent refusal.
func TestRunTransportBudgetRefusalDropsEventWithoutRetry(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	mc.setPollState(persistedPollState{LastPollAtFull: since.Format(time.RFC3339)})
	mc.issues = []Issue{
		{IID: 1, Labels: []string{"bug"}, UpdatedAt: now, Author: UserRef{ID: 42}},
	}
	// A /fs-* command body past the transport budget: buildEventPayload
	// fails closed (a command note is never dispatched without its
	// complete event) and dispatch() wraps ErrTransportBudget.
	mc.notes[1] = []Note{
		{ID: 10, Body: "/fs-triage " + strings.Repeat("<", 6000), CreatedAt: now, Author: UserRef{ID: 42, Username: "alice"}},
	}
	mc.memberLevel[42] = 30
	mc.issue[1] = &Issue{IID: 1, Author: UserRef{ID: 42}}

	router := &stubRouter{stages: []string{"triage", "code"}}
	p := New(mc, router, "group/project", withTestSecret(Options{PipelineRef: "main"}))

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error = %v, want a clean cycle: the refusal is permanent, not a retryable failure", err)
	}
	if mc.pipelineCounter != 0 {
		t.Errorf("expected 0 pipelines, got %d", mc.pipelineCounter)
	}
	got, ok := mc.getPollState()
	if !ok {
		t.Fatal("expected poll state to be persisted")
	}
	if n := got.FailedKeysFull["note-10"]; n != 0 {
		t.Errorf("failed keys = %v, want no retry count recorded for note-10", got.FailedKeysFull)
	}
	if got.LastPollAtFull == "" || got.LastPollAtFull == since.Format(time.RFC3339) {
		t.Error("watermark should advance past the refused event so the poller does not retry it forever")
	}
}

// TestRunLabelsBoundBeforeTriggerMatch verifies the GitLab poller bounds
// state.labels and the attacker-shaped single strings before trigger
// matching, with the same bounds the dispatch door applies when encoding
// the payload: a trigger keyed on a label past the 1024-byte JSON bound
// does not route, and a trigger keyed on the tail of a single string past
// the 258-byte JSON bound sees the bounded prefix, so the matcher never
// runs on a field the transported event drops — the poller twin of the
// jirapoll GitLab-target test, and exactly what the cel-triggers-reference
// bound caveat documents.
func TestRunLabelsBoundBeforeTriggerMatch(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	since := now.Add(-20 * time.Minute)
	mc := newMockClient()
	// Twenty-four forty-character pad labels overflow the 1024-byte JSON
	// bound (2 + 24*42 + 23 = 1033 bytes with quotes and commas), so the
	// trigger label after them is past the bound and dropped; the
	// in-bound issue carries it alone.
	pad := strings.Repeat("p", 40)
	overLabels := make([]string, 0, 25)
	for i := 0; i < 24; i++ {
		overLabels = append(overLabels, pad)
	}
	overLabels = append(overLabels, "ready-to-code")
	// A 300-character actor login overflows the 258-byte JSON single-string
	// bound, so the routed event must carry only its 256-character prefix.
	longLogin := strings.Repeat("u", 300)
	// The labels are already known state, so discovery emits no label
	// events and the cycle routes the two notes only.
	mc.setPollState(persistedPollState{
		LastPollAtFull: since.Format(time.RFC3339),
		LabelState:     LabelState{1: overLabels, 2: {"ready-to-code"}},
	})
	mc.issues = []Issue{
		{IID: 1, Labels: overLabels, UpdatedAt: now, Author: UserRef{ID: 42}},
		{IID: 2, Labels: []string{"ready-to-code"}, UpdatedAt: now, Author: UserRef{ID: 42}},
	}
	mc.notes[1] = []Note{
		{ID: 10, Body: "/fs-triage handle this", CreatedAt: now, Author: UserRef{ID: 42, Username: longLogin}},
	}
	mc.notes[2] = []Note{
		{ID: 11, Body: "/fs-triage handle this", CreatedAt: now, Author: UserRef{ID: 42, Username: longLogin}},
	}
	mc.memberLevel[42] = 30
	mc.issue[1] = &Issue{IID: 1, Author: UserRef{ID: 42}}
	mc.issue[2] = &Issue{IID: 2, Author: UserRef{ID: 42}}

	router := &labelStubRouter{trigger: "ready-to-code"}
	p := New(mc, router, "group/project", withTestSecret(Options{PipelineRef: "main"}))

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if len(router.matched) != 1 || router.matched[0] != 2 {
		t.Fatalf("routed %v, want exactly IID 2: a trigger keyed on a label past the labels bound must not match", router.matched)
	}
	if mc.pipelineCounter != 1 {
		t.Errorf("expected 1 pipeline (the in-bound issue only), got %d", mc.pipelineCounter)
	}
	// Both notes reach the router; only the in-bound issue's event matches
	// the trigger (asserted above through matched).
	var routedInBound *dispatch.NormalizedEvent
	for _, ev := range router.routed {
		if ev.Entity.ID == 2 {
			routedInBound = ev
		}
	}
	if routedInBound == nil {
		t.Fatal("the in-bound issue's event never reached the router")
	}
	if got, want := routedInBound.Actor.ID, longLogin[:transportStringRefLimit-2]; got != want {
		t.Errorf("routed actor.id = %d characters, want the %d-character bounded prefix: the single-string bound must be applied before the matcher runs",
			len(got), len(want))
	}
}

func TestRunAlreadyDroppedEventDoesNotFailCycle(t *testing.T) {
	mc, p, since := slashNoteFixture(t, maxEventRetries, nil)

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() should succeed when skipping an already-dropped event, got: %v", err)
	}
	if mc.pipelineCounter != 0 {
		t.Errorf("expected 0 pipelines for dropped event, got %d", mc.pipelineCounter)
	}

	got, ok := mc.getPollState()
	if !ok {
		t.Fatal("expected poll state to be persisted")
	}
	if got.LastPollAtFull == "" || got.LastPollAtFull == since.Format(time.RFC3339) {
		t.Error("watermark should advance past a dropped event so the poller does not stall")
	}
}

func TestRecordEventFailure(t *testing.T) {
	failedKeys := map[string]int{"note-1": maxEventRetries - 1}
	var cycleErrs []error
	var minFailedAt time.Time
	failedLabels := make(map[int]map[string]bool)
	event := RoutableEvent{
		Type:         "issue_label",
		IID:          7,
		NoteID:       1,
		ChangedLabel: "ready-to-code",
		UpdatedAt:    time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC),
	}

	recordEventFailure(&cycleErrs, failedKeys, nil, event, &minFailedAt, failedLabels, fmt.Errorf("dispatch boom"))

	if failedKeys["note-1"] != maxEventRetries {
		t.Errorf("count = %d, want %d", failedKeys["note-1"], maxEventRetries)
	}
	if len(cycleErrs) != 2 {
		t.Fatalf("cycleErrs = %v, want cause + drop", cycleErrs)
	}
	if !strings.Contains(cycleErrs[1].Error(), "exhausted retry budget") {
		t.Errorf("second error = %q, want drop", cycleErrs[1])
	}
	if !minFailedAt.Equal(event.UpdatedAt) {
		t.Errorf("minFailedAt = %v, want %v", minFailedAt, event.UpdatedAt)
	}
	if !failedLabels[7]["ready-to-code"] {
		t.Error("label failure not tracked")
	}
}
