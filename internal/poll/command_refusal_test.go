package poll

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestCommandTooLongNote(t *testing.T) {
	body := commandTooLongNote(21)
	if !strings.HasPrefix(body, "<!-- fullsend:command-too-long:21 -->\n") {
		t.Errorf("note = %q, want it to start with the note-21 marker", body)
	}
	for _, want := range []string{"was not run", "about 3,000 characters", "shorter command"} {
		if !strings.Contains(body, want) {
			t.Errorf("note = %q, want it to contain %q", body, want)
		}
	}
}

func TestNoteCommandRefused(t *testing.T) {
	const botID = 99
	command := "/fs-fix " + strings.Repeat("x", 10)
	tests := []struct {
		name      string
		event     RoutableEvent
		setup     func(mc *mockClient)
		wantIssue int
		wantMR    int
	}{
		{
			name:      "issue command gets a reply",
			event:     RoutableEvent{Type: "issue_note", IID: 1, NoteID: 10, NoteBody: command},
			wantIssue: 1,
		},
		{
			name:   "merge request command gets a reply",
			event:  RoutableEvent{Type: "mr_note", IID: 3, NoteID: 21, NoteBody: command},
			wantMR: 1,
		},
		{
			name:  "non-command note gets no reply",
			event: RoutableEvent{Type: "issue_note", IID: 1, NoteID: 10, NoteBody: "a long review note"},
		},
		{
			name:  "label event gets no reply",
			event: RoutableEvent{Type: "issue_label", IID: 1, ChangedLabel: "ready-to-code"},
		},
		{
			name:  "existing reply is not duplicated",
			event: RoutableEvent{Type: "issue_note", IID: 1, NoteID: 10, NoteBody: command},
			setup: func(mc *mockClient) {
				mc.notes[1] = []Note{{ID: 11, Body: commandTooLongNote(10), Author: UserRef{ID: botID}}}
			},
		},
		{
			name:  "reply for another note does not count",
			event: RoutableEvent{Type: "issue_note", IID: 1, NoteID: 12, NoteBody: command},
			setup: func(mc *mockClient) {
				mc.notes[1] = []Note{{ID: 11, Body: commandTooLongNote(10), Author: UserRef{ID: botID}}}
			},
			wantIssue: 1,
		},
		{
			name:  "marker from another author does not count",
			event: RoutableEvent{Type: "mr_note", IID: 3, NoteID: 21, NoteBody: command},
			setup: func(mc *mockClient) {
				mc.mrNotes[3] = []Note{{ID: 22, Body: commandTooLongNote(21), Author: UserRef{ID: 5}}}
			},
			wantMR: 1,
		},
		{
			name:  "failed notes lookup skips the reply",
			event: RoutableEvent{Type: "mr_note", IID: 3, NoteID: 21, NoteBody: command},
			setup: func(mc *mockClient) {
				mc.mrNoteErr[3] = errors.New("boom")
			},
		},
		{
			name:  "failed post is tolerated",
			event: RoutableEvent{Type: "issue_note", IID: 1, NoteID: 10, NoteBody: command},
			setup: func(mc *mockClient) {
				mc.postedIssueNoteErr = errors.New("boom")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mc := newMockClient()
			if tt.setup != nil {
				tt.setup(mc)
			}
			p := New(mc, &stubRouter{}, "group/project", Options{BotUserID: botID})
			p.noteCommandRefused(context.Background(), p.owner, p.repo, tt.event)
			if got := len(mc.postedIssueNotes[tt.event.IID]); got != tt.wantIssue {
				t.Errorf("issue notes = %d, want %d", got, tt.wantIssue)
			}
			if got := len(mc.postedMRNotes[tt.event.IID]); got != tt.wantMR {
				t.Errorf("merge request notes = %d, want %d", got, tt.wantMR)
			}
			for _, n := range append(mc.postedIssueNotes[tt.event.IID], mc.postedMRNotes[tt.event.IID]...) {
				if !strings.Contains(n, commandTooLongMarker(tt.event.NoteID)) {
					t.Errorf("note = %q, want the marker for note %d", n, tt.event.NoteID)
				}
			}
		})
	}
}
