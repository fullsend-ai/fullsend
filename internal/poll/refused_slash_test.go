package poll

import (
	"context"
	"errors"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/dispatch"
)

// slashPollerWith returns a slash-mode poller routing to agents.
func slashPollerWith(mc *mockClient, agents ...string) *Poller {
	return New(mc, dispatch.NewHarnessRouter(agents), "group/project", withTestSecret(Options{Mode: "slash", BotUserID: 100}))
}

// webhookPollerWith is newWebhookPoller with a router accepting only agents.
func webhookPollerWith(mc *mockClient, agents ...string) *Poller {
	p := newWebhookPoller(mc)
	p.router = dispatch.NewHarnessRouter(agents)
	return p
}

// TestRun_RefusedSlashCommandStaysRefused is the issue #10145 scenario: a
// slash command refused because its agent is not installed is recorded, and
// a later poll that still discovers it does not dispatch it after the
// configuration changes. A new command posted afterwards is dispatched.
func TestRun_RefusedSlashCommandStaysRefused(t *testing.T) {
	mc := newMockClient()
	webhookSlashNoteFixture(mc)
	mc.setSlashState(persistedPollState{LastPollAtFast: beforeRecent})

	// triage is not installed: the command is refused and recorded.
	if err := slashPollerWith(mc, "code").Run(context.Background()); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	if len(mc.pipelineCalls) != 0 {
		t.Fatalf("pipeline calls = %d, want 0 while triage is not installed", len(mc.pipelineCalls))
	}
	state, _ := mc.getSlashState()
	if _, ok := state.DispatchedKeysFast["#refused:note-12"]; !ok {
		t.Fatalf("DispatchedKeysFast = %v, want #refused:note-12", state.DispatchedKeysFast)
	}

	// The configuration now installs triage, and the note is still inside
	// the discovery window: it must stay refused.
	if err := slashPollerWith(mc, "code", "triage").Run(context.Background()); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if len(mc.pipelineCalls) != 0 {
		t.Fatalf("pipeline calls = %d, want 0: a refused command must not run after a config change", len(mc.pipelineCalls))
	}
	if len(mc.emojis) != 0 {
		t.Errorf("emojis = %+v, want none for a refused command", mc.emojis)
	}

	// The user re-issues the command: the new note is dispatched.
	mc.notes[4] = append(mc.notes[4], Note{ID: 13, Body: "/fs-triage", Author: alice, CreatedAt: recent})
	mc.events = append(mc.events, ProjectEvent{
		ID:        2,
		Author:    alice,
		CreatedAt: recent,
		Note:      EventNote{ID: 13, NoteableType: "Issue", NoteableIID: 4, Body: "/fs-triage"},
	})
	if err := slashPollerWith(mc, "code", "triage").Run(context.Background()); err != nil {
		t.Fatalf("third Run: %v", err)
	}
	if len(mc.pipelineCalls) != 1 || mc.pipelineCalls[0].Variables["STAGE"] != "triage" {
		t.Fatalf("pipeline calls = %+v, want one triage dispatch for the new note", mc.pipelineCalls)
	}
	state, _ = mc.getSlashState()
	if _, ok := state.DispatchedKeysFast["triage:note-13"]; !ok {
		t.Errorf("DispatchedKeysFast = %v, want triage:note-13", state.DispatchedKeysFast)
	}
	if _, ok := state.DispatchedKeysFast["triage:note-12"]; ok {
		t.Errorf("DispatchedKeysFast = %v, the refused note must not be dispatched", state.DispatchedKeysFast)
	}
}

// TestRun_RefusedSlashCommandRoleRefusalRecorded checks that a role
// refusal is decided once too: a later grant of access does not run it.
func TestRun_RefusedSlashCommandRoleRefusalRecorded(t *testing.T) {
	mc := newMockClient()
	webhookSlashNoteFixture(mc)
	mc.notes[4][0].Body = "/fs-code"
	mc.events[0].Note.Body = "/fs-code"
	mc.memberLevel[alice.ID] = 20 // reporter: below the write role code needs
	mc.setSlashState(persistedPollState{LastPollAtFast: beforeRecent})

	if err := slashPollerWith(mc, "code").Run(context.Background()); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	mc.memberLevel[alice.ID] = 30
	if err := slashPollerWith(mc, "code").Run(context.Background()); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if len(mc.pipelineCalls) != 0 {
		t.Fatalf("pipeline calls = %d, want 0 after access is granted", len(mc.pipelineCalls))
	}
}

// TestRun_TransientSlashFailuresNotRecordedAsRefused checks that a routing
// error, and an MR note refused only because its origin lookup failed, stay
// retryable.
func TestRun_TransientSlashFailuresNotRecordedAsRefused(t *testing.T) {
	t.Run("router error", func(t *testing.T) {
		mc := newMockClient()
		webhookSlashNoteFixture(mc)
		mc.setSlashState(persistedPollState{LastPollAtFast: beforeRecent})

		p := New(mc, &stubRouter{err: errors.New("transient")}, "group/project", withTestSecret(Options{Mode: "slash", BotUserID: 100}))
		if err := p.Run(context.Background()); err == nil {
			t.Fatal("Run: want the routing error reported")
		}
		state, _ := mc.getSlashState()
		if _, ok := state.DispatchedKeysFast["#refused:note-12"]; ok {
			t.Fatalf("DispatchedKeysFast = %v, a routing error must not be recorded as a refusal", state.DispatchedKeysFast)
		}
		if err := slashPollerWith(mc, "triage").Run(context.Background()); err != nil {
			t.Fatalf("retry Run: %v", err)
		}
		if len(mc.pipelineCalls) != 1 {
			t.Fatalf("pipeline calls = %d, want the command retried and dispatched", len(mc.pipelineCalls))
		}
	})

	t.Run("issue author lookup failure", func(t *testing.T) {
		mc := newMockClient()
		webhookSlashNoteFixture(mc)
		mc.setSlashState(persistedPollState{LastPollAtFast: beforeRecent})
		mc.issueErr[4] = errors.New("gitlab api: 503 unavailable")

		if err := slashPollerWith(mc, "triage").Run(context.Background()); err == nil {
			t.Fatal("first Run: want the issue lookup failure reported")
		}
		state, _ := mc.getSlashState()
		if _, ok := state.DispatchedKeysFast["#refused:note-12"]; ok {
			t.Fatalf("DispatchedKeysFast = %v, an unresolved issue author must not be recorded as a refusal", state.DispatchedKeysFast)
		}
		if len(mc.pipelineCalls) != 0 {
			t.Fatalf("pipeline calls = %d, want 0 while the lookup fails", len(mc.pipelineCalls))
		}

		delete(mc.issueErr, 4)
		if err := slashPollerWith(mc, "triage").Run(context.Background()); err != nil {
			t.Fatalf("retry Run: %v", err)
		}
		if len(mc.pipelineCalls) != 1 || mc.pipelineCalls[0].Variables["STAGE"] != "triage" {
			t.Fatalf("pipeline calls = %+v, want the command retried and dispatched", mc.pipelineCalls)
		}
	})

	t.Run("unknown MR origin", func(t *testing.T) {
		mc := newMockClient()
		mc.memberLevel[alice.ID] = 30
		mc.mr[3] = sameProjectMR(3, "opened")
		// No project path: the origin lookup fails and the router denies
		// the command as of unknown origin.
		mc.mrNotes[3] = []Note{{ID: 21, Body: "/fs-review", Author: alice, CreatedAt: recent}}
		mc.events = []ProjectEvent{{
			ID:        1,
			Author:    alice,
			CreatedAt: recent,
			Note:      EventNote{ID: 21, NoteableType: "MergeRequest", NoteableIID: 3, Body: "/fs-review"},
		}}
		mc.setSlashState(persistedPollState{LastPollAtFast: beforeRecent})

		if err := slashPollerWith(mc, "review").Run(context.Background()); err != nil {
			t.Fatalf("first Run: %v", err)
		}
		state, _ := mc.getSlashState()
		if _, ok := state.DispatchedKeysFast["#refused:note-21"]; ok {
			t.Fatalf("DispatchedKeysFast = %v, an unknown-origin refusal must stay retryable", state.DispatchedKeysFast)
		}
		mc.projectPaths[7] = "group/project"
		if err := slashPollerWith(mc, "review").Run(context.Background()); err != nil {
			t.Fatalf("retry Run: %v", err)
		}
		if len(mc.pipelineCalls) != 1 || mc.pipelineCalls[0].Variables["STAGE"] != "review" {
			t.Fatalf("pipeline calls = %+v, want the review retried and dispatched", mc.pipelineCalls)
		}
	})
}

// TestRunWebhook_RefusedSlashCommandRecorded checks the webhook driver: it
// records a refusal, and neither a webhook replay nor the slash poll runs the
// command after the configuration changes.
func TestRunWebhook_RefusedSlashCommandRecorded(t *testing.T) {
	mc := newMockClient()
	webhookSlashNoteFixture(mc)
	mc.setSlashState(persistedPollState{LastPollAtFast: beforeRecent})
	payload := notePayload(t, "Issue", alice.ID, 12, 4)

	if err := webhookPollerWith(mc, "code").RunWebhook(context.Background(), payload); err != nil {
		t.Fatalf("RunWebhook: %v", err)
	}
	if len(mc.pipelineCalls) != 0 {
		t.Fatalf("pipeline calls = %d, want 0 while triage is not installed", len(mc.pipelineCalls))
	}
	state, _ := mc.getSlashState()
	if _, ok := state.DispatchedKeysFast["#refused:note-12"]; !ok {
		t.Fatalf("DispatchedKeysFast = %v, want #refused:note-12", state.DispatchedKeysFast)
	}
	if state.LastPollAtFast != beforeRecent {
		t.Errorf("webhook must not move the slash watermark, got %q", state.LastPollAtFast)
	}
	if _, ok := mc.getPollState(); ok {
		t.Error("slash-command webhook must not write the events branch")
	}

	// Configuration now installs triage.
	if err := webhookPollerWith(mc, "code", "triage").RunWebhook(context.Background(), payload); err != nil {
		t.Fatalf("replayed RunWebhook: %v", err)
	}
	if err := slashPollerWith(mc, "code", "triage").Run(context.Background()); err != nil {
		t.Fatalf("slash poll Run: %v", err)
	}
	if len(mc.pipelineCalls) != 0 {
		t.Fatalf("pipeline calls = %d, want 0: a refused command must not run after a config change", len(mc.pipelineCalls))
	}
	if len(mc.emojis) != 0 {
		t.Errorf("emojis = %+v, want none for a refused command", mc.emojis)
	}
}

// TestRunWebhook_SkipsSlashCommandPollerRefused covers the reverse order:
// the slash poll refused the command first.
func TestRunWebhook_SkipsSlashCommandPollerRefused(t *testing.T) {
	mc := newMockClient()
	webhookSlashNoteFixture(mc)
	mc.setSlashState(persistedPollState{
		LastPollAtFast:     beforeRecent,
		DispatchedKeysFast: map[string]int64{"#refused:note-12": recent.Unix()},
	})

	if err := newWebhookPoller(mc).RunWebhook(context.Background(), notePayload(t, "Issue", alice.ID, 12, 4)); err != nil {
		t.Fatalf("RunWebhook: %v", err)
	}
	if len(mc.pipelineCalls) != 0 {
		t.Errorf("pipeline calls = %d, want 0", len(mc.pipelineCalls))
	}
	if mc.forceCommits != 0 {
		t.Errorf("state commits = %d, want 0 when nothing changed", mc.forceCommits)
	}
}

func TestSlashRefusalHelpers(t *testing.T) {
	slash := RoutableEvent{Type: "issue_note", IID: 4, NoteID: 12, NoteBody: "/fs-fix"}
	plain := RoutableEvent{Type: "issue_note", IID: 4, NoteID: 13, NoteBody: "thanks"}
	dispatched := map[string]int64{"#refused:note-12": 1, "#refused:note-13": 1}

	if !slashRefused(dispatched, slash) {
		t.Error("slashRefused(slash) = false, want true")
	}
	if slashRefused(dispatched, plain) {
		t.Error("slashRefused(non-slash note) = true, want false")
	}
	if slashRefused(map[string]int64{"fix:note-12": 1}, slash) {
		t.Error("slashRefused with only a dispatch key = true, want false")
	}

	workItem := &dispatch.NormalizedEvent{Entity: dispatch.Entity{Kind: "work_item"}}
	unknownMR := &dispatch.NormalizedEvent{Entity: dispatch.Entity{Kind: "change_proposal"}}
	knownMR := &dispatch.NormalizedEvent{
		Entity: dispatch.Entity{Kind: "change_proposal"},
		State:  dispatch.State{ChangeProposal: &dispatch.ChangeProposalState{}},
	}
	if !isPermanentSlashRefusal(slash, workItem) {
		t.Error("work item slash refusal: want permanent")
	}
	if !isPermanentSlashRefusal(slash, knownMR) {
		t.Error("known-origin MR slash refusal: want permanent")
	}
	if isPermanentSlashRefusal(slash, unknownMR) {
		t.Error("unknown-origin MR slash refusal: want retryable")
	}
	if isPermanentSlashRefusal(plain, workItem) {
		t.Error("non-slash note: want not recorded")
	}
}
