package poll

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/dispatch"
)

// Acceptance tests for #7421: the GitLab fullsend-fix human-opt-in
// parity gate. A bot-authored changes-requested marker on a GitLab MR
// must dispatch the fix stage only when the MR author is the configured
// fullsend coder identity or the MR carries the fullsend-fix opt-in
// label — mirroring GitHub's check-fix-eligibility.sh. Human slash
// commands (/fs-fix) stay ungated, and fullsend-no-fix keeps priority.
//
// The scenarios drive the poller end to end through the same mock
// seams as the #8807 analyst-marker tests: the Analyst identity posts
// the marker note, the MR author varies (human, non-coder bot), and
// the dispatch outcome is read from the recorded pipeline calls.

// humanMRAuthor is a human GitLab user who authors an MR but is not the
// configured fullsend coder identity.
var humanMRAuthor = UserRef{ID: 42, Username: "alice"}

// optInEventsPoller returns an events-mode poller for the fix-opt-in
// scenarios: the Poller credential is distinctPoller, the registered
// Analyst (the marker author) is distinctAnalyst, and the fix agent is
// installed.
func optInEventsPoller(mc *mockClient) *Poller {
	return New(mc, fixRouter(), "group/project", withTestSecret(Options{
		Mode:          "events",
		BotUserID:     distinctPoller.ID,
		AnalystUserID: distinctAnalyst.ID,
	}))
}

// seedOptInMarker queues an events-mode cycle: MR !3 authored by author
// with the given labels, and the Analyst's changes-requested marker note
// on it. The author is seeded as a project Developer (access level 30 →
// role write) so the label-half scenarios below stay about the label;
// TestFixOptIn_LabelRequiresAuthorWriteAccess varies the level.
func seedOptInMarker(mc *mockClient, author UserRef, labels []string, now time.Time) {
	mc.setPollState(persistedPollState{LastPollAtFull: now.Add(-20 * time.Minute).Format(time.RFC3339)})
	mc.projectPaths[7] = "group/project"
	if author.ID != 0 {
		mc.memberLevel[author.ID] = 30
	}
	mc.mrs = []MergeRequest{{
		IID: 3, State: "opened", Labels: labels,
		SourceProjectID: 7, TargetProjectID: 7,
		SourceBranch: "feat", TargetBranch: "main",
		Author:    author,
		CreatedAt: now.Add(-time.Hour),
		UpdatedAt: now,
	}}
	mc.mrNotes[3] = []Note{{ID: 31, Body: markerBody, Author: distinctAnalyst, CreatedAt: now}}
}

// TestFixOptIn_HumanAuthoredMRRequiresLabel: the poller
// carries enough MR-author identity for the router to classify the
// author, and a human author requires the fullsend-fix opt-in label —
// without the label the marker dispatches nothing; with it, it
// dispatches fix. Both spellings the router accepts are pinned here —
// the canonical fs:fix:opt-in and the legacy fullsend-fix — so a label
// rename cannot regress silently at the poll layer while the router
// unit tests still pass.
func TestFixOptIn_HumanAuthoredMRRequiresLabel(t *testing.T) {
	cases := []struct {
		name   string
		labels []string
		want   int
	}{
		{name: "no label suppresses fix", labels: nil, want: 0},
		{name: "fullsend-fix label opts in", labels: []string{"fullsend-fix"}, want: 1},
		{name: "fs:fix:opt-in label opts in", labels: []string{"fs:fix:opt-in"}, want: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			mc := newMockClient()
			seedOptInMarker(mc, humanMRAuthor, tc.labels, now)

			if err := optInEventsPoller(mc).Run(context.Background()); err != nil {
				t.Fatalf("Run: %v", err)
			}
			calls := fixStageCalls(mc)
			if len(calls) != tc.want {
				t.Fatalf("fix dispatches = %d (pipeline calls %+v), want %d", len(calls), mc.pipelineCalls, tc.want)
			}
		})
	}
}

// TestFixOptIn_NonCoderBotAuthoredMRRequiresLabel: an MR
// authored by a bot that is not the configured fullsend coder identity
// also requires the opt-in label, like GitHub's gate for non-coder
// bots.
func TestFixOptIn_NonCoderBotAuthoredMRRequiresLabel(t *testing.T) {
	cases := []struct {
		name   string
		labels []string
		want   int
	}{
		{name: "no label suppresses fix", labels: nil, want: 0},
		{name: "fullsend-fix label opts in", labels: []string{"fullsend-fix"}, want: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			mc := newMockClient()
			seedOptInMarker(mc, unrelatedBot, tc.labels, now)

			if err := optInEventsPoller(mc).Run(context.Background()); err != nil {
				t.Fatalf("Run: %v", err)
			}
			calls := fixStageCalls(mc)
			if len(calls) != tc.want {
				t.Fatalf("fix dispatches = %d (pipeline calls %+v), want %d", len(calls), mc.pipelineCalls, tc.want)
			}
		})
	}
}

// TestFixOptIn_LabelRequiresAuthorWriteAccess: the access half of the
// gate (#7421), mirroring the write-permission check GitHub's
// changes-requested dispatch path adds on top of the label: a labeled
// marker dispatches fix only while the MR author still holds at least
// Developer access. A Reporter (access level 20 → triage) is refused
// with the label present, a Developer (30 → write), Maintainer (40) and
// Owner (50) dispatch, a confirmed non-member resolves to none and is
// refused — an author removed from the project, the case the gate
// exists for — and a failed lookup fails the event (the change-proposal
// state build error holds the note for retry), so the marker never
// dispatches on an unresolved role (fail closed).
func TestFixOptIn_LabelRequiresAuthorWriteAccess(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(mc *mockClient)
		want    int
		wantErr bool
	}{
		{name: "label + Reporter author suppresses fix", setup: func(mc *mockClient) { mc.memberLevel[humanMRAuthor.ID] = 20 }, want: 0},
		{name: "label + Developer author dispatches", setup: func(mc *mockClient) { mc.memberLevel[humanMRAuthor.ID] = 30 }, want: 1},
		{name: "label + Maintainer author dispatches", setup: func(mc *mockClient) { mc.memberLevel[humanMRAuthor.ID] = 40 }, want: 1},
		{name: "label + Owner author dispatches", setup: func(mc *mockClient) { mc.memberLevel[humanMRAuthor.ID] = 50 }, want: 1},
		{name: "label + removed author suppresses fix", setup: func(mc *mockClient) { delete(mc.memberLevel, humanMRAuthor.ID) }, want: 0},
		{name: "label + failed lookup fails closed", setup: func(mc *mockClient) {
			mc.memberErr[humanMRAuthor.ID] = errors.New("gitlab 5xx")
		}, want: 0, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			mc := newMockClient()
			seedOptInMarker(mc, humanMRAuthor, []string{"fullsend-fix"}, now)
			tc.setup(mc)

			err := optInEventsPoller(mc).Run(context.Background())
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "build change proposal state") {
					t.Fatalf("Run error = %v, want a change-proposal state failure that fails the event", err)
				}
			} else if err != nil {
				t.Fatalf("Run: %v", err)
			}
			calls := fixStageCalls(mc)
			if len(calls) != tc.want {
				t.Fatalf("fix dispatches = %d (pipeline calls %+v), want %d", len(calls), mc.pipelineCalls, tc.want)
			}
		})
	}
}

// TestFixOptIn_NoFixLabelTakesPriority: fullsend-no-fix keeps
// priority over the new gate — the stop valve suppresses fix even with
// the fullsend-fix label present, whichever kind authored the MR.
func TestFixOptIn_NoFixLabelTakesPriority(t *testing.T) {
	cases := []struct {
		name   string
		author UserRef
	}{
		{name: "human author", author: humanMRAuthor},
		{name: "non-coder bot author", author: unrelatedBot},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			mc := newMockClient()
			seedOptInMarker(mc, tc.author, []string{"fullsend-fix", "fullsend-no-fix"}, now)

			if err := optInEventsPoller(mc).Run(context.Background()); err != nil {
				t.Fatalf("Run: %v", err)
			}
			calls := fixStageCalls(mc)
			if len(calls) != 0 {
				t.Fatalf("fix dispatches = %d (pipeline calls %+v), want none: %s must keep priority", len(calls), mc.pipelineCalls, dispatch.NoFixLabel)
			}
		})
	}
}

// TestFixOptIn_WebhookHumanAuthoredMRRequiresLabel (webhook entry
// point): the webhook dispatcher applies the same gate — a marker
// delivered by webhook on a human-authored MR with no fullsend-fix
// label dispatches nothing.
func TestFixOptIn_WebhookHumanAuthoredMRRequiresLabel(t *testing.T) {
	mc := newMockClient()
	mc.mr[3] = sameProjectMR(3, "opened") // author: alice (human)
	mc.projectPaths[7] = "group/project"
	mc.mrNotes[3] = []Note{{ID: 21, Body: markerBody, Author: distinctAnalyst, CreatedAt: recent}}

	p := New(mc, fixRouter(), "group/project", Options{
		BotUserID:      distinctPoller.ID,
		AnalystUserID:  distinctAnalyst.ID,
		GitLabURL:      "https://gitlab.example.com",
		PipelineRef:    "main",
		DispatchSecret: testDispatchSecret,
	})
	p.now = func() time.Time { return webhookTestNow }
	if err := p.RunWebhook(context.Background(), notePayload(t, "MergeRequest", distinctAnalyst.ID, 21, 3)); err != nil {
		t.Fatalf("RunWebhook: %v", err)
	}
	if calls := fixStageCalls(mc); len(calls) != 0 {
		t.Fatalf("fix dispatches = %d (pipeline calls %+v), want none without the fullsend-fix opt-in label", len(calls), mc.pipelineCalls)
	}
}

// TestFixOptIn_WebhookLabelNeedsAuthorWriteAccess (webhook entry
// point): the webhook dispatcher resolves the MR author's membership
// role too — the same labeled marker dispatches fix for a Developer
// author and nothing for a Reporter, matching the cron-poll access
// table above.
func TestFixOptIn_WebhookLabelNeedsAuthorWriteAccess(t *testing.T) {
	cases := []struct {
		name  string
		level int
		want  int
	}{
		{name: "Developer author dispatches", level: 30, want: 1},
		{name: "Reporter author suppresses fix", level: 20, want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mc := newMockClient()
			mc.memberLevel[alice.ID] = tc.level
			mr := sameProjectMR(3, "opened") // author: alice (human)
			mr.Labels = append(mr.Labels, "fullsend-fix")
			mc.mr[3] = mr
			mc.projectPaths[7] = "group/project"
			mc.mrNotes[3] = []Note{{ID: 21, Body: markerBody, Author: distinctAnalyst, CreatedAt: recent}}

			p := New(mc, fixRouter(), "group/project", Options{
				BotUserID:      distinctPoller.ID,
				AnalystUserID:  distinctAnalyst.ID,
				GitLabURL:      "https://gitlab.example.com",
				PipelineRef:    "main",
				DispatchSecret: testDispatchSecret,
			})
			p.now = func() time.Time { return webhookTestNow }
			if err := p.RunWebhook(context.Background(), notePayload(t, "MergeRequest", distinctAnalyst.ID, 21, 3)); err != nil {
				t.Fatalf("RunWebhook: %v", err)
			}
			if calls := fixStageCalls(mc); len(calls) != tc.want {
				t.Fatalf("fix dispatches = %d (pipeline calls %+v), want %d", len(calls), mc.pipelineCalls, tc.want)
			}
		})
	}
}

// TestFixOptIn_WebhookHumanFixCommandNotGated: human commands are
// unaffected — a human /fs-fix comment (actor with write access per ADR
// 0054) on a human-authored MR dispatches fix with no fullsend-fix
// label, exactly as before. The opt-in gates only bot-triggered runs.
func TestFixOptIn_WebhookHumanFixCommandNotGated(t *testing.T) {
	mc := newMockClient()
	mc.memberLevel[alice.ID] = 30         // Developer → write
	mc.mr[3] = sameProjectMR(3, "opened") // author: alice (human)
	mc.projectPaths[7] = "group/project"
	mc.mrNotes[3] = []Note{{ID: 21, Body: "/fs-fix", Author: alice, CreatedAt: recent}}
	mc.setSlashState(persistedPollState{LastPollAtFast: beforeRecent})

	if err := newWebhookPoller(mc).RunWebhook(context.Background(), notePayload(t, "MergeRequest", alice.ID, 21, 3)); err != nil {
		t.Fatalf("RunWebhook: %v", err)
	}
	if calls := fixStageCalls(mc); len(calls) != 1 {
		t.Fatalf("fix dispatches = %d (pipeline calls %+v), want 1: human /fs-fix must not be gated", len(calls), mc.pipelineCalls)
	}
}

// TestFixOptIn_LabelAddedAfterFirstSightingOptsIn pins the evaluation-time
// label reading the GitLab scope note promises (docs/agents/fix.md): a
// `fullsend-fix` label present on the MR when the marker is evaluated
// counts, even when it was added after the note arrived. Cycle 1 collects
// the Analyst's marker on an unlabelled human-authored MR and dispatches
// nothing; the label then lands; cycle 2, with the discovery watermark
// still trailing the note, collects the same note again and dispatches fix
// against the MR's current labels. The timestamps are staggered (the note,
// then the label at a later MR updated_at) and the same note is re-collected
// by both cycles, so evaluation-time reading stays distinguishable from a
// snapshot at first sighting — the recovery guidance the router's opt-in
// skip reason gives operators is covered here rather than resting untested.
func TestFixOptIn_LabelAddedAfterFirstSightingOptsIn(t *testing.T) {
	noteAt := time.Now().Truncate(time.Second)
	labelAt := noteAt.Add(5 * time.Minute)
	mc := newMockClient()
	seedOptInMarker(mc, humanMRAuthor, nil, noteAt)

	if err := optInEventsPoller(mc).Run(context.Background()); err != nil {
		t.Fatalf("cycle 1 Run: %v", err)
	}
	if calls := fixStageCalls(mc); len(calls) != 0 {
		t.Fatalf("cycle 1 fix dispatches = %d (pipeline calls %+v), want none without the label", len(calls), mc.pipelineCalls)
	}

	// Cycle 1 must have advanced the watermark only past the note minus the
	// 30s discovery overlap, so the next poll still collects the note.
	state, ok := mc.getPollState()
	if !ok || state.LastPollAtFull == "" {
		t.Fatalf("poll state after cycle 1 = %+v (ok=%v), want a persisted watermark", state, ok)
	}
	watermark, err := time.Parse(time.RFC3339, state.LastPollAtFull)
	if err != nil {
		t.Fatalf("parse cycle-1 watermark %q: %v", state.LastPollAtFull, err)
	}
	if !watermark.Before(noteAt) {
		t.Fatalf("cycle-1 watermark = %s, want it still trailing the note at %s so a later poll re-collects it", watermark, noteAt)
	}

	// The label lands after the note was first sighted; the MR's updated_at
	// moves with it, but the note does not — cycle 2 re-collects the very
	// same note and reads the MR's current labels at evaluation time.
	mc.mrs[0].Labels = []string{"fullsend-fix"}
	mc.mrs[0].UpdatedAt = labelAt

	if err := optInEventsPoller(mc).Run(context.Background()); err != nil {
		t.Fatalf("cycle 2 Run: %v", err)
	}
	if calls := fixStageCalls(mc); len(calls) != 1 {
		t.Fatalf("cycle 2 fix dispatches = %d (pipeline calls %+v), want 1: the fullsend-fix label added after the first sighting must count when the marker is evaluated", len(calls), mc.pipelineCalls)
	}
}

// TestFixOptIn_FixStopSurvivesFailedChangeProposalLookup: the kill
// switch must not depend on the change-proposal lookups the marker
// gate needs. A failed change-proposal build fails every mr_note
// except one whose command is /fs-fix-stop, which the router applies
// before the fork/origin gate, authorized by the commenting actor's
// own role: with the MR author's membership lookup failing, a
// maintainer's exact /fs-fix-stop still applies the fullsend-no-fix
// label, while the changes-requested marker under the same failure
// still fails the event (fail closed, held for retry).
func TestFixOptIn_FixStopSurvivesFailedChangeProposalLookup(t *testing.T) {
	stopMaintainer := UserRef{ID: 77, Username: "maintainer"}

	seedFailingAuthorLookup := func(mc *mockClient) {
		mc.memberLevel[stopMaintainer.ID] = 40
		mc.memberErr[alice.ID] = errors.New("gitlab 5xx")
		mr := sameProjectMR(3, "opened") // author: alice (human)
		mr.Labels = append(mr.Labels, "fullsend-fix")
		mc.mr[3] = mr
		mc.projectPaths[7] = "group/project"
	}

	t.Run("exact /fs-fix-stop applies the label", func(t *testing.T) {
		mc := newMockClient()
		seedFailingAuthorLookup(mc)
		mc.mrNotes[3] = []Note{{ID: 21, Body: "/fs-fix-stop", Author: stopMaintainer, CreatedAt: recent}}
		mc.setSlashState(persistedPollState{LastPollAtFast: beforeRecent})

		if err := newWebhookPoller(mc).RunWebhook(context.Background(), notePayload(t, "MergeRequest", stopMaintainer.ID, 21, 3)); err != nil {
			t.Fatalf("RunWebhook: %v", err)
		}
		labels := mc.mrLabels[3]
		if len(labels) != 1 || labels[0] != dispatch.NoFixLabel {
			t.Fatalf("labels applied to !3 = %v, want [%s]", labels, dispatch.NoFixLabel)
		}
		if calls := fixStageCalls(mc); len(calls) != 0 {
			t.Fatalf("fix dispatches = %d (pipeline calls %+v), want none: fix-stop applies the label, not a pipeline", len(calls), mc.pipelineCalls)
		}
	})

	t.Run("changes-requested marker still fails the event", func(t *testing.T) {
		mc := newMockClient()
		seedFailingAuthorLookup(mc)
		mc.mrNotes[3] = []Note{{ID: 21, Body: markerBody, Author: distinctAnalyst, CreatedAt: recent}}

		p := New(mc, fixRouter(), "group/project", Options{
			BotUserID:      distinctPoller.ID,
			AnalystUserID:  distinctAnalyst.ID,
			GitLabURL:      "https://gitlab.example.com",
			PipelineRef:    "main",
			DispatchSecret: testDispatchSecret,
		})
		p.now = func() time.Time { return webhookTestNow }
		err := p.RunWebhook(context.Background(), notePayload(t, "MergeRequest", distinctAnalyst.ID, 21, 3))
		if err == nil || !strings.Contains(err.Error(), "build change proposal state") {
			t.Fatalf("RunWebhook error = %v, want the change-proposal state failure that fails the marker event", err)
		}
		if calls := fixStageCalls(mc); len(calls) != 0 {
			t.Fatalf("fix dispatches = %d (pipeline calls %+v), want none on a failed lookup", len(calls), mc.pipelineCalls)
		}
	})
}
