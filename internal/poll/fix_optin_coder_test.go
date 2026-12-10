package poll

import (
	"context"
	"encoding/base64"
	"testing"
	"time"
)

// TestFixOptInCoderAuthoredMRDispatchesLabelFree is the #7421 coder half
// of the fullsend-fix opt-in gate: a changes-requested marker on an MR
// authored by the configured fullsend coder identity dispatches fix with
// no fullsend-fix label — GitHub's out-of-the-box behaviour, so the
// review→fix loop on the coder's own MRs keeps working. The poller must
// classify the author as the coder from the registered Coder ID; without
// it the gate fails closed for every author (see the locked
// non-coder-bot test).
func TestFixOptInCoderAuthoredMRDispatchesLabelFree(t *testing.T) {
	for _, mode := range []struct {
		name string
		f    func(t *testing.T)
	}{
		{"cron poll", func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			mc := newMockClient()
			seedOptInMarker(mc, distinctCoder, nil, now)

			p := New(mc, fixRouter(), "group/project", withTestSecret(Options{
				Mode:          "events",
				BotUserID:     distinctPoller.ID,
				AnalystUserID: distinctAnalyst.ID,
				CoderUserID:   distinctCoder.ID,
			}))
			if err := p.Run(context.Background()); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if calls := fixStageCalls(mc); len(calls) != 1 {
				t.Fatalf("fix dispatches = %d (pipeline calls %+v), want 1 with no fullsend-fix label", len(calls), mc.pipelineCalls)
			}
		}},
		{"webhook", func(t *testing.T) {
			mc := newMockClient()
			mc.mr[3] = sameProjectMR(3, "opened")
			mc.mr[3].Author = distinctCoder
			mc.projectPaths[7] = "group/project"
			mc.mrNotes[3] = []Note{{ID: 21, Body: markerBody, Author: distinctAnalyst, CreatedAt: recent}}

			p := New(mc, fixRouter(), "group/project", Options{
				BotUserID:      distinctPoller.ID,
				AnalystUserID:  distinctAnalyst.ID,
				CoderUserID:    distinctCoder.ID,
				GitLabURL:      "https://gitlab.example.com",
				PipelineRef:    "main",
				DispatchSecret: testDispatchSecret,
			})
			p.now = func() time.Time { return webhookTestNow }
			if err := p.RunWebhook(context.Background(), notePayload(t, "MergeRequest", distinctAnalyst.ID, 21, 3)); err != nil {
				t.Fatalf("RunWebhook: %v", err)
			}
			if calls := fixStageCalls(mc); len(calls) != 1 {
				t.Fatalf("fix dispatches = %d (pipeline calls %+v), want 1 with no fullsend-fix label", len(calls), mc.pipelineCalls)
			}
		}},
	} {
		t.Run(mode.name, mode.f)
	}
}

// TestFixOptInClassifiesAuthorKindOnTheWire pins the classification the
// poller writes into state.change_proposal.author_kind (#7421): the
// bot/human values the gate itself treats alike, asserted on the
// dispatched pipeline payload's _normalized_event — the complete form
// fullsend run parses with the same validation — so the wire enum the
// normative spec documents cannot regress silently (the frozen gate
// tests read only dispatch counts, which are identical for bot and
// human authors).
func TestFixOptInClassifiesAuthorKindOnTheWire(t *testing.T) {
	for _, tc := range []struct {
		name   string
		author UserRef
		want   string
	}{
		{name: "non-coder bot author", author: unrelatedBot, want: "bot"},
		{name: "human author", author: humanMRAuthor, want: "human"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			mc := newMockClient()
			// The fullsend-fix label opts the MR in, so fix dispatches
			// and the payload carries the classification to assert on.
			seedOptInMarker(mc, tc.author, []string{"fullsend-fix"}, now)

			p := New(mc, fixRouter(), "group/project", withTestSecret(Options{
				Mode:          "events",
				BotUserID:     distinctPoller.ID,
				AnalystUserID: distinctAnalyst.ID,
				CoderUserID:   distinctCoder.ID,
			}))
			if err := p.Run(context.Background()); err != nil {
				t.Fatalf("Run: %v", err)
			}
			calls := fixStageCalls(mc)
			if len(calls) != 1 {
				t.Fatalf("fix dispatches = %d (pipeline calls %+v), want 1 with the fullsend-fix opt-in label", len(calls), mc.pipelineCalls)
			}
			raw, err := base64.StdEncoding.DecodeString(calls[0].Variables["EVENT_PAYLOAD_B64"])
			if err != nil {
				t.Fatalf("decode EVENT_PAYLOAD_B64: %v", err)
			}
			ev := payloadEvent(t, raw)
			if ev.State.ChangeProposal == nil {
				t.Fatalf("payload _normalized_event carries no state.change_proposal: %s", raw)
			}
			if got := ev.State.ChangeProposal.AuthorKind; got != tc.want {
				t.Fatalf("payload state.change_proposal.author_kind = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestFixOptInUnknownCoderConfigFailsClosed pins the fail-closed default
// for the unconfigured edge: with no registered Coder identity configured, an
// MR authored by a bot IS the coder as far as any installation can tell —
// yet the gate still requires the opt-in label, because an unconfigured
// coder identity must fail closed for the coder rather than fail open for
// everyone. This is the older-job-script behaviour until the poll job
// exports FULLSEND_GITLAB_CODER_USER_ID.
func TestFixOptInUnknownCoderConfigFailsClosed(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	seedOptInMarker(mc, distinctCoder, nil, now)

	// CoderUserID unset: the author classifies as a plain bot.
	p := New(mc, fixRouter(), "group/project", withTestSecret(Options{
		Mode:          "events",
		BotUserID:     distinctPoller.ID,
		AnalystUserID: distinctAnalyst.ID,
	}))
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if calls := fixStageCalls(mc); len(calls) != 0 {
		t.Fatalf("fix dispatches = %d (pipeline calls %+v), want 0: an unconfigured Coder ID must fail closed", len(calls), mc.pipelineCalls)
	}
}
