package jirapoll

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// TestRunGitLabTarget_TransportBudgetRefusalRepliesOnIssue verifies a
// /fs-* command refused by the GitLab transport budget gets a reply on the
// Jira issue saying it was not run, instead of leaving only a WARNING in
// the poll job log (#10345), while an issue whose command dispatched gets
// none.
func TestRunGitLabTarget_TransportBudgetRefusalRepliesOnIssue(t *testing.T) {
	mc := newMockClient()
	seedSlashCommandIssues(mc, "PROJ-1", "PROJ-2")
	d := &recordingDispatcher{refuseFor: map[string]bool{"PROJ-2": true}}
	p := newTestPoller(mc, embeddingMatcher{}, gitlabTargetOptions(d))

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error = %v, want a clean cycle", err)
	}
	if got := mc.createdComments["PROJ-1"]; len(got) != 0 {
		t.Errorf("PROJ-1 comments = %q, want none: its command dispatched", got)
	}
	got := mc.createdComments["PROJ-2"]
	if len(got) != 1 {
		t.Fatalf("PROJ-2 comments = %q, want one command-too-long reply", got)
	}
	if !strings.Contains(got[0], "was not run") || !strings.Contains(got[0], commandTooLongRefPrefix) {
		t.Errorf("PROJ-2 reply = %q, want the command-too-long text and reference", got[0])
	}
	if strings.Contains(got[0], "/fs-triage") {
		t.Errorf("PROJ-2 reply = %q, must not echo the command text", got[0])
	}
}

// twoAgentMatcher matches every event to two agents, or to none when
// matchNone is set.
type twoAgentMatcher struct{ matchNone bool }

func (m twoAgentMatcher) Match(ctx context.Context, event *normevent.Event) ([]DispatchRecord, error) {
	if m.matchNone {
		return nil, nil
	}
	records, err := embeddingMatcher{}.Match(ctx, event)
	if err != nil {
		return nil, err
	}
	second := records[0]
	second.Agent = "code"
	return append(records, second), nil
}

func githubTargetOptions() Options {
	return Options{
		TargetRepo:   "acme/platform",
		TargetForge:  TargetForgeGitHub,
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
	}
}

// TestRunGitHubTarget_OverLongCommandRefusedWithReply verifies a /fs-*
// command one character past the 4096-character limit on a GitHub target
// dispatches none of the agents it matched, gets one reply on the Jira
// issue, and does not hold the issue's checkpoint back (#10345), while a
// short command on another issue is dispatched and gets no reply.
func TestRunGitHubTarget_OverLongCommandRefusedWithReply(t *testing.T) {
	mc := newMockClient()
	seedSlashCommandIssues(mc, "PROJ-1", "PROJ-2")
	long := mc.comments["PROJ-2"][0]
	long.Body = "/fs-triage " + strings.Repeat("a", githubCommandLimit+1-len("/fs-triage "))
	mc.comments["PROJ-2"] = []jira.Comment{long}
	p := newTestPoller(mc, twoAgentMatcher{}, githubTargetOptions())

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error = %v, want a clean cycle", err)
	}
	if len(p.dispatches) != 2 {
		t.Fatalf("dispatches = %+v, want the two agents of the short command only", p.dispatches)
	}
	for _, d := range p.dispatches {
		if d.StatusNumber != "PROJ-1" {
			t.Errorf("dispatched %s for %s, want nothing for the refused command", d.Agent, d.StatusNumber)
		}
	}
	if got := mc.createdComments["PROJ-1"]; len(got) != 0 {
		t.Errorf("PROJ-1 comments = %q, want none: its command dispatched", got)
	}
	got := mc.createdComments["PROJ-2"]
	if len(got) != 1 {
		t.Fatalf("PROJ-2 comments = %q, want one command-too-long reply for both agents", got)
	}
	if !strings.Contains(got[0], "was not run") || !strings.Contains(got[0], "4,096 characters") || !strings.Contains(got[0], commandTooLongRefPrefix) {
		t.Errorf("PROJ-2 reply = %q, want the command-too-long text, the GitHub limit and the reference", got[0])
	}
	if strings.Contains(got[0], "3,000") || strings.Contains(got[0], "/fs-triage") {
		t.Errorf("PROJ-2 reply = %q, must not give the GitLab limit or echo the command", got[0])
	}
	if _, ok := mc.properties["PROJ-2"][p.lastCheckKey()]; !ok {
		t.Error("PROJ-2 lastCheck was not advanced: the refused command must not hold the checkpoint back")
	}
}

// TestRunGitHubTarget_UnmatchedOverLongCommandGetsNoReply verifies an
// over-long command that matched no agent is not answered: only a command
// that would have started an agent is refused with a reply.
func TestRunGitHubTarget_UnmatchedOverLongCommandGetsNoReply(t *testing.T) {
	mc := newMockClient()
	seedSlashCommandIssues(mc, "PROJ-1")
	long := mc.comments["PROJ-1"][0]
	long.Body = "/fs-triage " + strings.Repeat("a", githubCommandLimit)
	mc.comments["PROJ-1"] = []jira.Comment{long}
	p := newTestPoller(mc, twoAgentMatcher{matchNone: true}, githubTargetOptions())

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error = %v, want a clean cycle", err)
	}
	if len(p.dispatches) != 0 {
		t.Errorf("dispatches = %+v, want none", p.dispatches)
	}
	if got := mc.createdComments["PROJ-1"]; len(got) != 0 {
		t.Errorf("PROJ-1 comments = %q, want none: no agent matched", got)
	}
}

func commandPayload(t *testing.T, command, body string) json.RawMessage {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"_normalized_event": map[string]any{
			"transition": map[string]any{
				"kind":    "comment_added",
				"comment": map[string]any{"command": command, "body": body},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestReplyCommandRefused(t *testing.T) {
	const self = "poller-service-account"
	cmd := commandPayload(t, "/fs-fix", "/fs-fix do the thing")
	rec := DispatchRecord{Agent: "fix", EventPayload: cmd, SourceCommentID: "100"}
	ref := commandTooLongRef("PROJ-1", rec)
	tests := []struct {
		name    string
		payload json.RawMessage
		replied map[string]bool
		setup   func(mc *mockClient)
		want    int
	}{
		{name: "command gets a reply", payload: cmd, want: 1},
		{name: "non-command comment gets no reply", payload: commandPayload(t, "", "hello")},
		{name: "unparseable payload gets no reply", payload: json.RawMessage(`not json`)},
		{name: "already replied this cycle", payload: cmd, replied: map[string]bool{ref: true}},
		{
			name:    "existing reply from the poller is not duplicated",
			payload: cmd,
			setup: func(mc *mockClient) {
				mc.comments["PROJ-1"] = []jira.Comment{{ID: "1", Body: (&Poller{opts: Options{TargetForge: TargetForgeGitLab}}).commandTooLongComment(ref), Author: jira.User{AccountID: self}}}
			},
		},
		{
			name:    "reference from another account does not count",
			payload: cmd,
			setup: func(mc *mockClient) {
				mc.comments["PROJ-1"] = []jira.Comment{{ID: "1", Body: (&Poller{opts: Options{TargetForge: TargetForgeGitLab}}).commandTooLongComment(ref), Author: jira.User{AccountID: "someone"}}}
			},
			want: 1,
		},
		{
			name:    "reply for another command does not count",
			payload: cmd,
			setup: func(mc *mockClient) {
				other := commandTooLongRef("PROJ-1", DispatchRecord{EventPayload: cmd, SourceCommentID: "101"})
				mc.comments["PROJ-1"] = []jira.Comment{{ID: "1", Body: (&Poller{opts: Options{TargetForge: TargetForgeGitLab}}).commandTooLongComment(other), Author: jira.User{AccountID: self}}}
			},
			want: 1,
		},
		{
			name:    "failed comments lookup skips the reply",
			payload: cmd,
			setup:   func(mc *mockClient) { mc.commentErr["PROJ-1"] = errors.New("boom") },
		},
		{
			name:    "failed post is tolerated",
			payload: cmd,
			setup:   func(mc *mockClient) { mc.createCommentErr = errors.New("boom") },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mc := newMockClient()
			if tt.setup != nil {
				tt.setup(mc)
			}
			p := newTestPoller(mc, nil, Options{})
			p.selfAccountID = self
			replied := tt.replied
			if replied == nil {
				replied = make(map[string]bool)
			}
			p.replyCommandRefused(context.Background(), "PROJ-1", DispatchRecord{Agent: "fix", EventPayload: tt.payload, SourceCommentID: "100"}, replied)
			got := mc.createdComments["PROJ-1"]
			if len(got) != tt.want {
				t.Fatalf("comments = %q, want %d", got, tt.want)
			}
			for _, c := range got {
				if !strings.HasSuffix(c, ref) {
					t.Errorf("comment = %q, want it to end with reference %q", c, ref)
				}
			}
		})
	}
}

func TestCommandTooLongRef(t *testing.T) {
	payload := json.RawMessage(`{"a":1}`)
	a := commandTooLongRef("PROJ-1", DispatchRecord{EventPayload: payload, SourceCommentID: "100"})
	if !strings.HasPrefix(a, commandTooLongRefPrefix) || len(a) != len(commandTooLongRefPrefix)+12 {
		t.Errorf("reference = %q, want the prefix and 12 hex digits", a)
	}
	tests := []struct {
		name  string
		issue string
		rec   DispatchRecord
		same  bool
	}{
		{"same comment, changed payload", "PROJ-1", DispatchRecord{EventPayload: json.RawMessage(`{"a":2}`), SourceCommentID: "100"}, true},
		{"distinct comment, identical payload", "PROJ-1", DispatchRecord{EventPayload: payload, SourceCommentID: "101"}, false},
		{"same comment ID on another issue", "PROJ-2", DispatchRecord{EventPayload: payload, SourceCommentID: "100"}, false},
		{"no comment ID", "PROJ-1", DispatchRecord{EventPayload: payload}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := commandTooLongRef(tt.issue, tt.rec) == a; got != tt.same {
				t.Errorf("same reference = %v, want %v", got, tt.same)
			}
		})
	}
	noID := DispatchRecord{EventPayload: payload}
	if commandTooLongRef("PROJ-1", noID) != commandTooLongRef("PROJ-1", noID) {
		t.Error("payload fallback reference is not stable")
	}
}

// TestReplyCommandRefused_RediscoveryAfterPayloadChange verifies the same
// refused comment, rediscovered with a changed payload (a label change),
// gets no second reply, while a distinct comment with an identical payload
// does get its own.
func TestReplyCommandRefused_RediscoveryAfterPayloadChange(t *testing.T) {
	const self = "poller-service-account"
	mc := newMockClient()
	p := newTestPoller(mc, nil, Options{})
	p.selfAccountID = self
	// The mock does not store created comments for later listing, so feed
	// the poller's reply back the way Jira would on the next cycle.
	reply := func(rec DispatchRecord) {
		p.replyCommandRefused(context.Background(), "PROJ-1", rec, make(map[string]bool))
	}
	first := DispatchRecord{Agent: "fix", EventPayload: commandPayload(t, "/fs-fix", "/fs-fix x"), SourceCommentID: "100"}
	reply(first)
	if got := mc.createdComments["PROJ-1"]; len(got) != 1 {
		t.Fatalf("comments = %q, want one reply", got)
	}
	mc.comments["PROJ-1"] = []jira.Comment{{ID: "9", Body: mc.createdComments["PROJ-1"][0], Author: jira.User{AccountID: self}}}

	changed := first
	changed.EventPayload = commandPayload(t, "/fs-fix", "/fs-fix x with a new label")
	reply(changed)
	if got := mc.createdComments["PROJ-1"]; len(got) != 1 {
		t.Errorf("comments after rediscovery = %q, want still one reply", got)
	}

	second := first
	second.SourceCommentID = "101"
	reply(second)
	if got := mc.createdComments["PROJ-1"]; len(got) != 2 {
		t.Errorf("comments after a distinct identical command = %q, want two replies", got)
	}
}
