package jirapoll

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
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
	ref := commandTooLongRef(cmd)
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
				mc.comments["PROJ-1"] = []jira.Comment{{ID: "1", Body: commandTooLongComment(ref), Author: jira.User{AccountID: self}}}
			},
		},
		{
			name:    "reference from another account does not count",
			payload: cmd,
			setup: func(mc *mockClient) {
				mc.comments["PROJ-1"] = []jira.Comment{{ID: "1", Body: commandTooLongComment(ref), Author: jira.User{AccountID: "someone"}}}
			},
			want: 1,
		},
		{
			name:    "reply for another command does not count",
			payload: cmd,
			setup: func(mc *mockClient) {
				other := commandTooLongRef(commandPayload(t, "/fs-fix", "/fs-fix other"))
				mc.comments["PROJ-1"] = []jira.Comment{{ID: "1", Body: commandTooLongComment(other), Author: jira.User{AccountID: self}}}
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
			p.replyCommandRefused(context.Background(), "PROJ-1", DispatchRecord{Agent: "fix", EventPayload: tt.payload}, replied)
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
	a := commandTooLongRef(json.RawMessage(`{"a":1}`))
	if a != commandTooLongRef(json.RawMessage(`{"a":1}`)) {
		t.Error("reference is not stable for the same payload")
	}
	if a == commandTooLongRef(json.RawMessage(`{"a":2}`)) {
		t.Error("reference does not distinguish different payloads")
	}
	if !strings.HasPrefix(a, commandTooLongRefPrefix) || len(a) != len(commandTooLongRefPrefix)+12 {
		t.Errorf("reference = %q, want the prefix and 12 hex digits", a)
	}
}
