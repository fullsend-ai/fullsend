package poll

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"
)

// payloadIsBot decodes the EVENT_PAYLOAD_B64 of a dispatched pipeline call
// and returns its is_bot value and whether the key is present at all.
func payloadIsBot(t *testing.T, call pipelineCall) (value, present bool) {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(call.Variables["EVENT_PAYLOAD_B64"])
	if err != nil {
		t.Fatalf("decode EVENT_PAYLOAD_B64: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	raw, present := payload["is_bot"]
	if !present {
		return false, false
	}
	value, _ = raw.(bool)
	return value, true
}

// TestDispatch_FixPayloadIsBotMatchesCapGate covers the dispatch path: the
// payload's is_bot (which the fix job uses to pick bot vs human) comes from
// the same resolved classification as the cap gate, so a poller- or
// Analyst-authored changes-requested note whose raw Author.Bot flag is
// unset is both gated at the cap and labelled is_bot when dispatched.
func TestDispatch_FixPayloadIsBotMatchesCapGate(t *testing.T) {
	tests := []struct {
		name       string
		authorID   int
		login      string
		wantIsBot  bool
		gatedAtCap bool
	}{
		{name: "poller without bot flag", authorID: distinctPoller.ID, login: distinctPoller.Username, wantIsBot: true, gatedAtCap: true},
		{name: "analyst without bot flag", authorID: distinctAnalyst.ID, login: distinctAnalyst.Username, wantIsBot: true, gatedAtCap: true},
		{name: "human", authorID: alice.ID, login: alice.Username},
	}
	for _, tt := range tests {
		event := RoutableEvent{
			Type: "mr_note", IID: 7, UpdatedAt: time.Now(), NoteBody: markerBody, NoteID: 70,
			NoteAuthorID: tt.authorID, NoteAuthorLogin: tt.login,
		}
		newPoller := func(commits int) (*Poller, *mockClient) {
			mc := newMockClient()
			mc.mrCommits = map[int][]Commit{7: fixCommits(commits)}
			p := newTestPoller(mc, Options{})
			p.botUserID = distinctPoller.ID
			p.analystUserID = distinctAnalyst.ID
			return p, mc
		}

		t.Run(tt.name+" below cap dispatches with resolved is_bot", func(t *testing.T) {
			p, mc := newPoller(0)
			if err := p.dispatch(context.Background(), "owner", "repo", fixStage, event, nil); err != nil {
				t.Fatalf("dispatch: %v", err)
			}
			if len(mc.pipelineCalls) != 1 {
				t.Fatalf("pipelines = %d, want 1", len(mc.pipelineCalls))
			}
			got, present := payloadIsBot(t, mc.pipelineCalls[0])
			if got != tt.wantIsBot || present != tt.wantIsBot {
				t.Errorf("is_bot = %v (present %v), want %v", got, present, tt.wantIsBot)
			}
		})

		t.Run(tt.name+" at cap", func(t *testing.T) {
			p, mc := newPoller(DefaultFixBotIterationCap)
			if err := p.dispatch(context.Background(), "owner", "repo", fixStage, event, nil); err != nil {
				t.Fatalf("dispatch: %v", err)
			}
			if gated := mc.pipelineCounter == 0; gated != tt.gatedAtCap {
				t.Errorf("gated = %v, want %v", gated, tt.gatedAtCap)
			}
		})
	}
}

// TestRun_FixPayloadIsBot is the cron-poll path: an Analyst changes-requested
// marker without author.bot dispatches fix with is_bot true when below the
// cap, and a human /fs-fix at the bot cap dispatches with no is_bot.
// (The poller's own markers are dropped by filterBotEvents before dispatch,
// so they are covered at the dispatch level above.)
func TestRun_FixPayloadIsBot(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	// fullsend-fix opts the MR in to bot-triggered fix (the #7421 gate);
	// the human subtest shares the MR but human runs are never gated.
	mrs := []MergeRequest{{
		IID: 3, State: "opened", Labels: []string{"bug", "fullsend-fix"},
		SourceProjectID: 7, TargetProjectID: 7,
		SourceBranch: "feat", TargetBranch: "main",
		Author:    alice,
		CreatedAt: now.Add(-time.Hour),
		UpdatedAt: now,
	}}

	t.Run("analyst without bot flag", func(t *testing.T) {
		unflagged := distinctAnalyst
		unflagged.Bot = false
		mc := newMockClient()
		mc.setPollState(persistedPollState{LastPollAtFull: now.Add(-20 * time.Minute).Format(time.RFC3339)})
		mc.projectPaths[7] = "group/project"
		// Developer → write: the MR author (alice) passes the #7421
		// access half so the is_bot payload path is reached.
		mc.memberLevel[alice.ID] = 30
		mc.mrs = mrs
		mc.mrNotes[3] = []Note{{ID: 31, Body: markerBody, Author: unflagged, CreatedAt: now}}
		mc.mrCommits = map[int][]Commit{3: fixCommits(DefaultFixBotIterationCap - 1)}

		opts := withTestSecret(Options{Mode: "events", BotUserID: distinctPoller.ID, AnalystUserID: distinctAnalyst.ID})
		if err := New(mc, fixRouter(), "group/project", opts).Run(context.Background()); err != nil {
			t.Fatalf("Run: %v", err)
		}
		calls := fixStageCalls(mc)
		if len(calls) != 1 {
			t.Fatalf("fix dispatches = %d, want 1", len(calls))
		}
		if got, present := payloadIsBot(t, calls[0]); !got || !present {
			t.Errorf("is_bot = %v (present %v), want true", got, present)
		}
	})

	t.Run("human is never gated and has no is_bot", func(t *testing.T) {
		mc := newMockClient()
		mc.memberLevel[alice.ID] = 40
		mc.setSlashState(persistedPollState{LastPollAtFast: now.Add(-5 * time.Minute).Format(time.RFC3339)})
		mc.projectPaths[7] = "group/project"
		mc.mr[3] = &mrs[0]
		mc.mrCommits = map[int][]Commit{3: fixCommits(DefaultFixBotIterationCap)}
		mc.events = []ProjectEvent{{
			ID:        1,
			Author:    alice,
			Note:      EventNote{ID: 31, NoteableType: "MergeRequest", NoteableIID: 3, Body: "/fs-fix"},
			CreatedAt: now,
		}}
		opts := withTestSecret(Options{Mode: "slash", BotUserID: distinctPoller.ID, AnalystUserID: distinctAnalyst.ID, PipelineRef: "main"})
		if err := New(mc, fixRouter(), "group/project", opts).Run(context.Background()); err != nil {
			t.Fatalf("Run: %v", err)
		}
		calls := fixStageCalls(mc)
		if len(calls) != 1 {
			t.Fatalf("fix dispatches = %d, want 1", len(calls))
		}
		if _, present := payloadIsBot(t, calls[0]); present {
			t.Error("is_bot present for a human-authored note, want absent")
		}
		if len(mc.postedMRNotes[3]) != 0 {
			t.Errorf("posted cap notes = %v, want none", mc.postedMRNotes[3])
		}
	})
}

// TestRunWebhook_FixPayloadIsBot is the webhook dispatcher path for the same
// two cases.
func TestRunWebhook_FixPayloadIsBot(t *testing.T) {
	newWebhookPoller := func(mc *mockClient) *Poller {
		p := New(mc, fixRouter(), "group/project", Options{
			BotUserID:      distinctPoller.ID,
			AnalystUserID:  distinctAnalyst.ID,
			GitLabURL:      "https://gitlab.example.com",
			PipelineRef:    "main",
			DispatchSecret: testDispatchSecret,
		})
		p.now = func() time.Time { return webhookTestNow }
		return p
	}

	t.Run("analyst without bot flag", func(t *testing.T) {
		unflagged := distinctAnalyst
		unflagged.Bot = false
		mc := newMockClient()
		// The fullsend-fix opt-in label lets the marker through the #7421
		// gate so the is_bot payload path is reached, and the MR author
		// (alice) is a Developer so the access half passes too.
		mr := sameProjectMR(3, "opened")
		mr.Labels = append(mr.Labels, "fullsend-fix")
		mc.mr[3] = mr
		mc.projectPaths[7] = "group/project"
		mc.memberLevel[alice.ID] = 30
		mc.mrNotes[3] = []Note{{ID: 21, Body: markerBody, Author: unflagged, CreatedAt: recent}}
		mc.mrCommits = map[int][]Commit{3: fixCommits(DefaultFixBotIterationCap - 1)}

		if err := newWebhookPoller(mc).RunWebhook(context.Background(), notePayload(t, "MergeRequest", distinctAnalyst.ID, 21, 3)); err != nil {
			t.Fatalf("RunWebhook: %v", err)
		}
		calls := fixStageCalls(mc)
		if len(calls) != 1 {
			t.Fatalf("fix dispatches = %d, want 1", len(calls))
		}
		if got, present := payloadIsBot(t, calls[0]); !got || !present {
			t.Errorf("is_bot = %v (present %v), want true", got, present)
		}
	})

	t.Run("human is never gated and has no is_bot", func(t *testing.T) {
		mc := newMockClient()
		mc.memberLevel[alice.ID] = 40
		mc.mr[3] = sameProjectMR(3, "opened")
		mc.projectPaths[7] = "group/project"
		mc.mrNotes[3] = []Note{{ID: 21, Body: "/fs-fix", Author: alice, CreatedAt: recent}}
		mc.mrCommits = map[int][]Commit{3: fixCommits(DefaultFixBotIterationCap)}

		if err := newWebhookPoller(mc).RunWebhook(context.Background(), notePayload(t, "MergeRequest", alice.ID, 21, 3)); err != nil {
			t.Fatalf("RunWebhook: %v", err)
		}
		calls := fixStageCalls(mc)
		if len(calls) != 1 {
			t.Fatalf("fix dispatches = %d, want 1", len(calls))
		}
		if _, present := payloadIsBot(t, calls[0]); present {
			t.Error("is_bot present for a human-authored note, want absent")
		}
		if len(mc.postedMRNotes[3]) != 0 {
			t.Errorf("posted cap notes = %v, want none", mc.postedMRNotes[3])
		}
	})
}
