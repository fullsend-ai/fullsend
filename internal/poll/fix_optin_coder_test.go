package poll

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"
)

// TestFixOptIn_CoderAuthoredMRDispatchesLabelFree is the #7421 coder half
// of the fullsend-fix opt-in gate: a changes-requested marker on an MR
// authored by the configured fullsend coder identity dispatches fix with
// no fullsend-fix label — GitHub's out-of-the-box behaviour, so the
// review→fix loop on the coder's own MRs keeps working. The poller must
// classify the author as the coder from the registered Coder ID; without
// it the gate fails closed for every author (see the locked
// non-coder-bot test).
func TestFixOptIn_CoderAuthoredMRDispatchesLabelFree(t *testing.T) {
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

// TestFixOptIn_ClassifiesAuthorKindOnTheWire pins the classification the
// poller writes into state.change_proposal.author_kind (#7421): the
// bot/human values the gate treats alike plus the coder value exempt
// from the label gate, asserted on the dispatched pipeline payload's
// _normalized_event — the complete form fullsend run parses with the
// same validation — so the wire enum the normative spec documents
// cannot regress silently (the frozen gate tests read only dispatch
// counts, which are identical for bot, human and unknown authors). The
// fourth class — unknown, carried by the omitempty wire form as an
// absent key — is pinned by the unknown-author test below.
func TestFixOptIn_ClassifiesAuthorKindOnTheWire(t *testing.T) {
	for _, tc := range []struct {
		name   string
		author UserRef
		want   string
	}{
		{name: "non-coder bot author", author: unrelatedBot, want: "bot"},
		// GitLab's nested MR author object can omit the bot flag on any
		// bot, per instance (the gap GetUserBot and enrichIssueOpenBot
		// document), so mrAuthorKind must classify through the poller's
		// other bot signals, not the flag alone: a project access token
		// author, the registered Poller identity on a username that
		// defeats the access-token pattern, and the Analyst provisioned
		// as a service account, all unflagged.
		{name: "unflagged project access token author", author: UserRef{ID: 51, Username: "project_7_bot_deploy"}, want: "bot"},
		{name: "unflagged registered Poller identity", author: UserRef{ID: distinctPoller.ID, Username: "fullsend-poller"}, want: "bot"},
		{name: "unflagged Analyst service account", author: analystServiceAccount, want: "bot"},
		{name: "human author", author: humanMRAuthor, want: "human"},
		{name: "coder author", author: distinctCoder, want: "coder"},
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

// TestFixOptIn_ResolvesAuthorRoleOnTheWire pins the membership role the
// poller writes into state.change_proposal.author_role (#7421): GitLab
// access levels map through actor roles' vocabulary (Developer → write),
// asserted on the dispatched pipeline payload's _normalized_event — the
// complete form fullsend run parses with the same validation — so the
// wire form the normative spec documents cannot regress silently. The
// none value (a confirmed non-member) never reaches the wire through a
// dispatch: the gate refuses the labeled marker, so it is pinned by the
// dispatch-count table in fix_optin_gate_test.go instead.
func TestFixOptIn_ResolvesAuthorRoleOnTheWire(t *testing.T) {
	for _, tc := range []struct {
		name  string
		level int
		want  string
	}{
		{name: "Developer author", level: 30, want: "write"},
		{name: "Maintainer author", level: 40, want: "maintain"},
		{name: "Owner author", level: 50, want: "admin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			mc := newMockClient()
			seedOptInMarker(mc, humanMRAuthor, []string{"fullsend-fix"}, now)
			mc.memberLevel[humanMRAuthor.ID] = tc.level

			if err := optInEventsPoller(mc).Run(context.Background()); err != nil {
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
			if got := ev.State.ChangeProposal.AuthorRole; got != tc.want {
				t.Fatalf("payload state.change_proposal.author_role = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestFixOptIn_CoderAuthorRoleOmittedOnTheWire: the configured coder
// identity skips the membership lookup (the gate exempts it, matching
// GitHub's bot path), so its label-free dispatch carries no author_role
// key at all — the omitempty wire form the normative schema documents,
// asserted on the raw payload because the decoded string is
// indistinguishable from a validation that zeroed it.
func TestFixOptIn_CoderAuthorRoleOmittedOnTheWire(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	// The label is irrelevant to the coder (exempt from both gates) and
	// only seeds a complete normalized event on the wire, the way the
	// author_kind wire test's coder case does.
	seedOptInMarker(mc, distinctCoder, []string{"fullsend-fix"}, now)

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
		t.Fatalf("fix dispatches = %d (pipeline calls %+v), want 1 with no fullsend-fix label", len(calls), mc.pipelineCalls)
	}
	raw, err := base64.StdEncoding.DecodeString(calls[0].Variables["EVENT_PAYLOAD_B64"])
	if err != nil {
		t.Fatalf("decode EVENT_PAYLOAD_B64: %v", err)
	}
	var payload struct {
		Norm map[string]any `json:"_normalized_event"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	state, ok := payload.Norm["state"].(map[string]any)
	if !ok {
		t.Fatalf("payload _normalized_event carries no state object: %s", raw)
	}
	cp, ok := state["change_proposal"].(map[string]any)
	if !ok {
		t.Fatalf("payload _normalized_event carries no state.change_proposal: %s", raw)
	}
	if _, ok := cp["author_role"]; ok {
		t.Fatalf("payload state.change_proposal carries author_role = %v, want the key absent (the coder skips the lookup): %s", cp["author_role"], raw)
	}
}

// TestFixOptIn_UnknownCoderConfigFailsClosed pins the fail-closed default
// for the unconfigured edge: with no registered Coder identity configured, an
// MR authored by a bot IS the coder as far as any installation can tell —
// yet the gate still requires the opt-in label, because an unconfigured
// coder identity must fail closed for the coder rather than fail open for
// everyone. This is the older-job-script behaviour until the poll job
// exports FULLSEND_GITLAB_CODER_USER_ID.
func TestFixOptIn_UnknownCoderConfigFailsClosed(t *testing.T) {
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

// TestFixOptIn_UnknownAuthorFailsClosedAndOmitsAuthorKindOnTheWire drives the
// producer side of mrAuthorKind's unknown branch end to end: every other
// fixture seeds a nonzero author ID, so nothing exercises the poller through
// the mrAuthorID == 0 return the router fails closed on. An MR whose author
// identity is omitted dispatches nothing without the fullsend-fix label and
// opts in with it, and the dispatched payload's state.change_proposal
// carries no author_kind key at all — the omitempty wire form the normative
// schema documents for unknown, asserted on the raw payload because the
// decoded string is indistinguishable from a validation that zeroed it.
// Count-based coverage could not see a poller drift here: dispatch counts
// match for bot, human and unknown authors alike, so the absent key is what
// pins the producer.
func TestFixOptIn_UnknownAuthorFailsClosedAndOmitsAuthorKindOnTheWire(t *testing.T) {
	for _, tc := range []struct {
		name   string
		labels []string
		want   int
	}{
		{name: "no label fails closed", labels: nil, want: 0},
		{name: "fullsend-fix label opts in", labels: []string{"fullsend-fix"}, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			mc := newMockClient()
			seedOptInMarker(mc, UserRef{}, tc.labels, now)

			if err := optInEventsPoller(mc).Run(context.Background()); err != nil {
				t.Fatalf("Run: %v", err)
			}
			calls := fixStageCalls(mc)
			if len(calls) != tc.want {
				t.Fatalf("fix dispatches = %d (pipeline calls %+v), want %d for an MR with no resolvable author", len(calls), mc.pipelineCalls, tc.want)
			}
			if tc.want == 0 {
				return
			}
			raw, err := base64.StdEncoding.DecodeString(calls[0].Variables["EVENT_PAYLOAD_B64"])
			if err != nil {
				t.Fatalf("decode EVENT_PAYLOAD_B64: %v", err)
			}
			var payload struct {
				Norm map[string]any `json:"_normalized_event"`
			}
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatalf("unmarshal payload: %v", err)
			}
			state, ok := payload.Norm["state"].(map[string]any)
			if !ok {
				t.Fatalf("payload _normalized_event carries no state object: %s", raw)
			}
			cp, ok := state["change_proposal"].(map[string]any)
			if !ok {
				t.Fatalf("payload _normalized_event carries no state.change_proposal: %s", raw)
			}
			if _, ok := cp["author_kind"]; ok {
				t.Fatalf("payload state.change_proposal carries author_kind = %v, want the key absent (omitempty unknown wire form): %s", cp["author_kind"], raw)
			}
			if _, ok := cp["author_role"]; ok {
				t.Fatalf("payload state.change_proposal carries author_role = %v, want the key absent (no author identity to resolve a role for): %s", cp["author_role"], raw)
			}
			// The validated parse fullsend run applies must see the same
			// thing: a change_proposal with no classification, not an
			// empty-string one a validator could have zeroed.
			ev := payloadEvent(t, raw)
			if ev.State.ChangeProposal == nil {
				t.Fatalf("payload _normalized_event carries no state.change_proposal: %s", raw)
			}
			if ev.State.ChangeProposal.AuthorKind != "" {
				t.Fatalf("payload state.change_proposal.author_kind = %q, want empty (unknown, omitted on the wire)", ev.State.ChangeProposal.AuthorKind)
			}
			if ev.State.ChangeProposal.AuthorRole != "" {
				t.Fatalf("payload state.change_proposal.author_role = %q, want empty (unknown, omitted on the wire)", ev.State.ChangeProposal.AuthorRole)
			}
		})
	}
}
