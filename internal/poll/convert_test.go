package poll

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestToNormalizedEvent_IssueNote(t *testing.T) {
	mc := newMockClient()
	mc.memberLevel[42] = 30                               // Developer -> "write"
	mc.issue[1] = &Issue{IID: 1, Author: UserRef{ID: 42}} // actor is the author
	p := newEventsPoller(mc)

	event := RoutableEvent{
		Type:            "issue_note",
		IID:             1,
		NoteBody:        "looks good to me",
		NoteID:          10,
		NoteAuthorID:    42,
		NoteAuthorLogin: "alice",
		IsBot:           false,
		Labels:          []string{"bug"},
	}

	ne, _, err := p.toNormalizedEvent(context.Background(), event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if ne.Repo != "group/project" {
		t.Errorf("Repo = %q, want %q", ne.Repo, "group/project")
	}
	if ne.Source.System != "gitlab" {
		t.Errorf("Source.System = %q, want %q", ne.Source.System, "gitlab")
	}
	if ne.Source.RawType != "issues" {
		t.Errorf("Source.RawType = %q, want %q", ne.Source.RawType, "issues")
	}
	if ne.Entity.Kind != "work_item" {
		t.Errorf("Entity.Kind = %q, want %q", ne.Entity.Kind, "work_item")
	}
	if ne.Entity.ID != 1 {
		t.Errorf("Entity.ID = %d, want 1", ne.Entity.ID)
	}
	if ne.Entity.URL != "https://gitlab.com/group/project/-/issues/1" {
		t.Errorf("Entity.URL = %q, want %q", ne.Entity.URL, "https://gitlab.com/group/project/-/issues/1")
	}
	if ne.Transition.Kind != "comment_added" {
		t.Errorf("Transition.Kind = %q, want %q", ne.Transition.Kind, "comment_added")
	}
	if ne.Transition.Comment == nil {
		t.Fatal("expected Transition.Comment to be set")
	}
	if ne.Transition.Comment.Body != "looks good to me" {
		t.Errorf("Comment.Body = %q, want %q", ne.Transition.Comment.Body, "looks good to me")
	}
	if ne.Actor.ID != "alice" {
		t.Errorf("Actor.ID = %q, want %q", ne.Actor.ID, "alice")
	}
	if ne.Actor.Kind != "human" {
		t.Errorf("Actor.Kind = %q, want %q", ne.Actor.Kind, "human")
	}
	if ne.Actor.Role != "write" {
		t.Errorf("Actor.Role = %q, want %q", ne.Actor.Role, "write")
	}
	if !ne.Actor.IsEntityAuthor {
		t.Error("expected Actor.IsEntityAuthor to be true")
	}
	if len(ne.State.Labels) != 1 || ne.State.Labels[0] != "bug" {
		t.Errorf("State.Labels = %v, want [bug]", ne.State.Labels)
	}
}

func TestToNormalizedEvent_IssueLabel(t *testing.T) {
	mc := newMockClient()
	mc.labelEvents[1] = []ResourceLabelEvent{
		{
			ID:     100,
			Action: "add",
			Label: struct {
				Name string `json:"name"`
			}{Name: "ready-to-code"},
			User: UserRef{ID: 55, Username: "carol", Bot: false},
		},
	}
	mc.memberLevel[55] = 40                               // Maintainer -> "maintain"
	mc.issue[1] = &Issue{IID: 1, Author: UserRef{ID: 99}} // actor 55 is NOT the author
	p := newEventsPoller(mc)

	event := RoutableEvent{
		Type:         "issue_label",
		IID:          1,
		Labels:       []string{"ready-to-code"},
		ChangedLabel: "ready-to-code",
	}

	ne, _, err := p.toNormalizedEvent(context.Background(), event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if ne.Transition.Kind != "label_changed" {
		t.Errorf("Transition.Kind = %q, want %q", ne.Transition.Kind, "label_changed")
	}
	if ne.Transition.Label == nil {
		t.Fatal("expected Transition.Label to be set")
	}
	if ne.Transition.Label.Name != "ready-to-code" {
		t.Errorf("Label.Name = %q, want %q", ne.Transition.Label.Name, "ready-to-code")
	}
	if ne.Transition.Label.Action != "added" {
		t.Errorf("Label.Action = %q, want %q", ne.Transition.Label.Action, "added")
	}
	if ne.Actor.ID != "carol" {
		t.Errorf("Actor.ID = %q, want %q (resolved from label event)", ne.Actor.ID, "carol")
	}
	if ne.Actor.Kind != "human" {
		t.Errorf("Actor.Kind = %q, want %q", ne.Actor.Kind, "human")
	}
	if ne.Actor.Role != "maintain" {
		t.Errorf("Actor.Role = %q, want %q", ne.Actor.Role, "maintain")
	}
	if ne.Actor.IsEntityAuthor {
		t.Error("expected Actor.IsEntityAuthor to be false")
	}
}

func TestToNormalizedEvent_IssueLabel_BotApplied(t *testing.T) {
	mc := newMockClient()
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
	mc.memberLevel[200] = 40 // Maintainer -> "maintain"
	mc.issue[1] = &Issue{IID: 1, Author: UserRef{ID: 99}}
	p := newEventsPoller(mc)

	event := RoutableEvent{
		Type:         "issue_label",
		IID:          1,
		Labels:       []string{"ready-to-code"},
		ChangedLabel: "ready-to-code",
	}

	ne, authorID, err := p.toNormalizedEvent(context.Background(), event)
	if err != nil {
		t.Fatalf("bot-applied label should not be filtered: %v", err)
	}
	if authorID != 200 {
		t.Errorf("authorID = %d, want 200", authorID)
	}
	if ne.Transition.Kind != "label_changed" {
		t.Errorf("Transition.Kind = %q, want %q", ne.Transition.Kind, "label_changed")
	}
	if ne.Transition.Label == nil {
		t.Fatal("expected Transition.Label to be set")
	}
	if ne.Transition.Label.Name != "ready-to-code" {
		t.Errorf("Label.Name = %q, want %q", ne.Transition.Label.Name, "ready-to-code")
	}
	if ne.Actor.ID != "project_1_bot_abc" {
		t.Errorf("Actor.ID = %q, want %q", ne.Actor.ID, "project_1_bot_abc")
	}
	if ne.Actor.Kind != "bot" {
		t.Errorf("Actor.Kind = %q, want %q", ne.Actor.Kind, "bot")
	}
	if ne.Actor.Role != "maintain" {
		t.Errorf("Actor.Role = %q, want %q", ne.Actor.Role, "maintain")
	}
}

func TestToNormalizedEvent_IssueLabel_ProjectAccessTokenBot(t *testing.T) {
	mc := newMockClient()
	mc.labelEvents[1] = []ResourceLabelEvent{
		{
			ID:     100,
			Action: "add",
			Label: struct {
				Name string `json:"name"`
			}{Name: "ready-for-review"},
			User: UserRef{ID: 100, Username: "project_42_bot_xyz", Bot: false},
		},
	}
	mc.memberLevel[100] = 40
	mc.issue[1] = &Issue{IID: 1, Author: UserRef{ID: 99}}
	p := newEventsPoller(mc) // botUserID = 100

	event := RoutableEvent{
		Type:         "issue_label",
		IID:          1,
		Labels:       []string{"ready-for-review"},
		ChangedLabel: "ready-for-review",
	}

	ne, authorID, err := p.toNormalizedEvent(context.Background(), event)
	if err != nil {
		t.Fatalf("project-access-token bot label should not be filtered: %v", err)
	}
	if authorID != 100 {
		t.Errorf("authorID = %d, want 100", authorID)
	}
	if ne.Actor.Kind != "bot" {
		t.Errorf("Actor.Kind = %q, want %q", ne.Actor.Kind, "bot")
	}
	if ne.Actor.ID != "project_42_bot_xyz" {
		t.Errorf("Actor.ID = %q, want %q", ne.Actor.ID, "project_42_bot_xyz")
	}
	if ne.Transition.Label == nil {
		t.Fatal("expected Transition.Label to be set")
	}
	if ne.Transition.Label.Name != "ready-for-review" {
		t.Errorf("Label.Name = %q, want %q", ne.Transition.Label.Name, "ready-for-review")
	}
}

func TestToNormalizedEvent_MRNote(t *testing.T) {
	mc := newMockClient()
	mc.memberLevel[42] = 30
	mc.projectPaths[1] = "group/project"
	mc.projectPaths[2] = "fork-owner/project"
	p := newEventsPoller(mc)

	event := RoutableEvent{
		Type:            "mr_note",
		IID:             5,
		NoteBody:        "/fs-review check this",
		NoteID:          20,
		NoteAuthorID:    42,
		NoteAuthorLogin: "alice",
		IsBot:           false,
		MRSource:        2,
		MRTarget:        1,
		MRAuthorID:      42,
		MRAuthorLogin:   "alice",
		SourceBranch:    "feature",
		TargetBranch:    "main",
	}

	ne, _, err := p.toNormalizedEvent(context.Background(), event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if ne.Entity.Kind != "change_proposal" {
		t.Errorf("Entity.Kind = %q, want %q", ne.Entity.Kind, "change_proposal")
	}
	if ne.Entity.URL != "https://gitlab.com/group/project/-/merge_requests/5" {
		t.Errorf("Entity.URL = %q, want %q", ne.Entity.URL, "https://gitlab.com/group/project/-/merge_requests/5")
	}
	if ne.Source.RawType != "merge_request" {
		t.Errorf("Source.RawType = %q, want %q", ne.Source.RawType, "merge_request")
	}
	if ne.Transition.Kind != "comment_added" {
		t.Errorf("Transition.Kind = %q, want %q", ne.Transition.Kind, "comment_added")
	}
	if ne.Transition.Comment == nil {
		t.Fatal("expected Transition.Comment to be set")
	}
	if ne.Transition.Comment.Command != "/fs-review" {
		t.Errorf("Comment.Command = %q, want %q", ne.Transition.Comment.Command, "/fs-review")
	}
	if ne.Transition.Comment.Instruction != "check this" {
		t.Errorf("Comment.Instruction = %q, want %q", ne.Transition.Comment.Instruction, "check this")
	}

	// MR note should have change proposal state populated.
	if ne.State.ChangeProposal == nil {
		t.Fatal("expected State.ChangeProposal to be set for mr_note")
	}
	if ne.State.ChangeProposal.HeadRepo != "fork-owner/project" {
		t.Errorf("ChangeProposal.HeadRepo = %q, want %q", ne.State.ChangeProposal.HeadRepo, "fork-owner/project")
	}
	if ne.State.ChangeProposal.BaseRepo != "group/project" {
		t.Errorf("ChangeProposal.BaseRepo = %q, want %q", ne.State.ChangeProposal.BaseRepo, "group/project")
	}
	if !ne.State.ChangeProposal.IsFork {
		t.Error("expected ChangeProposal.IsFork to be true")
	}
}

func TestToNormalizedEvent_MREventMerge(t *testing.T) {
	mc := newMockClient()
	mc.memberLevel[10] = 50 // Owner -> "admin"
	mc.projectPaths[1] = "group/project"
	p := newEventsPoller(mc)

	event := RoutableEvent{
		Type:          "mr_event",
		IID:           5,
		NoteAuthorID:  10,
		MergedByLogin: "maintainer-user",
		IsBot:         false,
		MRSource:      1,
		MRTarget:      1,
		MRAuthorID:    10,
		MRAuthorLogin: "maintainer-user",
		SourceBranch:  "feature",
		TargetBranch:  "main",
	}

	ne, _, err := p.toNormalizedEvent(context.Background(), event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if ne.Transition.Kind != "merged" {
		t.Errorf("Transition.Kind = %q, want %q", ne.Transition.Kind, "merged")
	}
	if ne.Actor.ID != "maintainer-user" {
		t.Errorf("Actor.ID = %q, want %q", ne.Actor.ID, "maintainer-user")
	}
	if ne.Actor.Role != "admin" {
		t.Errorf("Actor.Role = %q, want %q", ne.Actor.Role, "admin")
	}
	if ne.State.ChangeProposal == nil {
		t.Fatal("expected State.ChangeProposal to be set for mr_event")
	}
	if ne.State.ChangeProposal.IsFork {
		t.Error("expected ChangeProposal.IsFork to be false for same project")
	}
}

func TestToNormalizedEvent_MREventOpened(t *testing.T) {
	mc := newMockClient()
	mc.memberLevel[42] = 30 // Developer -> "write"
	mc.projectPaths[1] = "group/project"
	p := newEventsPoller(mc)

	event := RoutableEvent{
		Type:            "mr_event",
		Action:          "opened",
		IID:             7,
		NoteAuthorID:    42,
		NoteAuthorLogin: "dev-user",
		IsBot:           false,
		MRSource:        1,
		MRTarget:        1,
		MRAuthorID:      42,
		MRAuthorLogin:   "dev-user",
		SourceBranch:    "feature",
		TargetBranch:    "main",
	}

	ne, authorID, err := p.toNormalizedEvent(context.Background(), event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if authorID != 42 {
		t.Errorf("authorID = %d, want 42", authorID)
	}
	if ne.Transition.Kind != "opened" {
		t.Errorf("Transition.Kind = %q, want %q", ne.Transition.Kind, "opened")
	}
	if ne.Source.RawAction != "opened" {
		t.Errorf("Source.RawAction = %q, want %q", ne.Source.RawAction, "opened")
	}
	if ne.Actor.ID != "dev-user" {
		t.Errorf("Actor.ID = %q, want %q", ne.Actor.ID, "dev-user")
	}
	if ne.Actor.Role != "write" {
		t.Errorf("Actor.Role = %q, want %q", ne.Actor.Role, "write")
	}
	if !ne.Actor.IsEntityAuthor {
		t.Error("expected Actor.IsEntityAuthor to be true for MR author")
	}
	if ne.State.ChangeProposal == nil {
		t.Fatal("expected State.ChangeProposal to be set for opened mr_event")
	}
	if ne.State.ChangeProposal.IsFork {
		t.Error("expected ChangeProposal.IsFork to be false for same project")
	}
}

func TestToNormalizedEvent_MREventOpenedActorFallback(t *testing.T) {
	mc := newMockClient()
	mc.memberLevel[42] = 40 // Maintainer -> "maintain"
	mc.projectPaths[1] = "group/project"
	p := newEventsPoller(mc)

	// NoteAuthor* empty — fall back to MR author fields.
	event := RoutableEvent{
		Type:          "mr_event",
		Action:        "opened",
		IID:           7,
		MRSource:      1,
		MRTarget:      1,
		MRAuthorID:    42,
		MRAuthorLogin: "dev-user",
		SourceBranch:  "feature",
		TargetBranch:  "main",
	}

	ne, authorID, err := p.toNormalizedEvent(context.Background(), event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if authorID != 42 {
		t.Errorf("authorID = %d, want 42", authorID)
	}
	if ne.Actor.ID != "dev-user" {
		t.Errorf("Actor.ID = %q, want %q", ne.Actor.ID, "dev-user")
	}
	if ne.Transition.Kind != "opened" {
		t.Errorf("Transition.Kind = %q, want %q", ne.Transition.Kind, "opened")
	}
}

func TestToNormalizedEvent_MREventClosed(t *testing.T) {
	mc := newMockClient()
	mc.memberLevel[10] = 40 // Maintainer -> "maintain"
	mc.projectPaths[1] = "group/project"
	p := newEventsPoller(mc)

	event := RoutableEvent{
		Type:            "mr_event",
		Action:          "closed",
		IID:             9,
		NoteAuthorID:    10,
		NoteAuthorLogin: "closer-user",
		IsBot:           false,
		MRSource:        1,
		MRTarget:        1,
		MRAuthorID:      42,
		MRAuthorLogin:   "dev-user",
		SourceBranch:    "feature",
		TargetBranch:    "main",
	}

	ne, authorID, err := p.toNormalizedEvent(context.Background(), event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if authorID != 10 {
		t.Errorf("authorID = %d, want 10", authorID)
	}
	if ne.Transition.Kind != "closed" {
		t.Errorf("Transition.Kind = %q, want %q", ne.Transition.Kind, "closed")
	}
	if ne.Source.RawAction != "closed" {
		t.Errorf("Source.RawAction = %q, want %q", ne.Source.RawAction, "closed")
	}
	if ne.Actor.ID != "closer-user" {
		t.Errorf("Actor.ID = %q, want %q", ne.Actor.ID, "closer-user")
	}
	if ne.Actor.Role != "maintain" {
		t.Errorf("Actor.Role = %q, want %q", ne.Actor.Role, "maintain")
	}
	if ne.State.ChangeProposal == nil {
		t.Fatal("expected State.ChangeProposal to be set for closed mr_event")
	}
}

func TestToNormalizedEvent_MREventClosedWithoutCloserFailsClosed(t *testing.T) {
	// A human closes an MR but GitLab omits closed_by. The MR author must
	// not be substituted for the closer, or their Developer membership
	// could authorize a retro they did not trigger.
	mc := newMockClient()
	mc.memberLevel[100] = 40 // Maintainer -> "maintain"
	mc.projectPaths[1] = "group/project"
	p := newEventsPoller(mc) // botUserID = 100

	event := RoutableEvent{
		Type:          "mr_event",
		Action:        "closed",
		IID:           11,
		NoteAuthorID:  0, // closed_by absent
		IsBot:         false,
		MRSource:      1,
		MRTarget:      1,
		MRAuthorID:    100, // bot authored the MR
		MRAuthorLogin: "fullsend-bot",
		SourceBranch:  "feature",
		TargetBranch:  "main",
	}

	if _, _, err := p.toNormalizedEvent(context.Background(), event); !errors.Is(err, errMissingMRCloserIdentity) {
		t.Fatalf("toNormalizedEvent error = %v, want missing closer identity", err)
	}
}

func TestToNormalizedEvent_MREventMergedWithoutMergerFailsClosed(t *testing.T) {
	tests := []struct {
		name          string
		noteAuthorID  int
		mergedByLogin string
	}{
		{name: "missing merger ID", mergedByLogin: "merger-user"},
		{name: "missing merger login", noteAuthorID: 42},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := newEventsPoller(newMockClient())
			event := RoutableEvent{
				Type:          "mr_event",
				NoteAuthorID:  tc.noteAuthorID,
				MergedByLogin: tc.mergedByLogin,
			}

			if _, _, err := p.toNormalizedEvent(context.Background(), event); !errors.Is(err, errMissingMRMergerIdentity) {
				t.Fatalf("toNormalizedEvent error = %v, want missing merger identity", err)
			}
		})
	}
}

func TestToNormalizedEvent_UnresolvableActorError(t *testing.T) {
	mc := newMockClient()
	p := newEventsPoller(mc)

	// issue_note with NoteAuthorID=0 -> authorID stays 0 -> error.
	event := RoutableEvent{
		Type:         "issue_note",
		IID:          1,
		NoteAuthorID: 0,
		NoteBody:     "orphaned",
	}

	_, _, err := p.toNormalizedEvent(context.Background(), event)
	if err == nil {
		t.Fatal("expected error for unresolvable actor")
	}
	if got := err.Error(); got != "unresolvable actor" {
		t.Errorf("error = %q, want %q", got, "unresolvable actor")
	}
}

func TestTranslateEventType(t *testing.T) {
	tests := []struct {
		name  string
		event RoutableEvent
		want  string
	}{
		{name: "issue_label", event: RoutableEvent{Type: "issue_label"}, want: "label_changed"},
		{name: "issue_note", event: RoutableEvent{Type: "issue_note"}, want: "comment_added"},
		{name: "mr_note", event: RoutableEvent{Type: "mr_note"}, want: "comment_added"},
		{name: "mr_event merged", event: RoutableEvent{Type: "mr_event"}, want: "merged"},
		{name: "mr_event opened", event: RoutableEvent{Type: "mr_event", Action: "opened"}, want: "opened"},
		{name: "mr_event closed", event: RoutableEvent{Type: "mr_event", Action: "closed"}, want: "closed"},
		{name: "unknown", event: RoutableEvent{Type: "unknown"}, want: "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := translateEventType(tt.event)
			if got != tt.want {
				t.Errorf("translateEventType(%+v) = %q, want %q", tt.event, got, tt.want)
			}
		})
	}
}

func TestResolveLabelAuthor_FindsMatch(t *testing.T) {
	mc := newMockClient()
	mc.labelEvents[1] = []ResourceLabelEvent{
		{
			ID:     1,
			Action: "add",
			Label: struct {
				Name string `json:"name"`
			}{Name: "bug"},
			User: UserRef{ID: 10, Username: "alice", Bot: false},
		},
		{
			ID:     2,
			Action: "add",
			Label: struct {
				Name string `json:"name"`
			}{Name: "ready-to-code"},
			User: UserRef{ID: 20, Username: "bob", Bot: false},
		},
		{
			ID:     3,
			Action: "add",
			Label: struct {
				Name string `json:"name"`
			}{Name: "ready-to-code"},
			User: UserRef{ID: 30, Username: "carol", Bot: true},
		},
	}
	p := newEventsPoller(mc)

	// Should find the most recent "add" for "ready-to-code" (ID 3, user 30).
	la, err := p.resolveLabelAuthor(context.Background(), 1, "ready-to-code", 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if la.ID != 30 {
		t.Errorf("LabelAuthor.ID = %d, want 30 (most recent add)", la.ID)
	}
	if !la.IsBot {
		t.Error("expected LabelAuthor.IsBot to be true")
	}
}

func TestResolveLabelAuthor_NoMatch(t *testing.T) {
	mc := newMockClient()
	mc.labelEvents[1] = []ResourceLabelEvent{
		{
			ID:     1,
			Action: "remove",
			Label: struct {
				Name string `json:"name"`
			}{Name: "ready-to-code"},
			User: UserRef{ID: 10, Username: "alice"},
		},
	}
	p := newEventsPoller(mc)

	_, err := p.resolveLabelAuthor(context.Background(), 1, "ready-to-code", 0)
	if err == nil {
		t.Fatal("expected error when no matching add event found")
	}
}

func TestResolveActorRole_AllLevels(t *testing.T) {
	tests := []struct {
		level int
		want  string
	}{
		{10, "read"},
		{20, "triage"},
		{30, "write"},
		{40, "maintain"},
		{50, "admin"},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("level_%d", tt.level), func(t *testing.T) {
			mc := newMockClient()
			mc.memberLevel[1] = tt.level
			p := newEventsPoller(mc)

			got, err := p.resolveActorRole(context.Background(), 1)
			if err != nil {
				t.Fatalf("resolveActorRole(level=%d): %v", tt.level, err)
			}
			if got != tt.want {
				t.Errorf("resolveActorRole(level=%d) = %q, want %q", tt.level, got, tt.want)
			}
		})
	}
}

func TestResolveActorRole_UnknownLevel(t *testing.T) {
	mc := newMockClient()
	mc.memberLevel[1] = 99 // unknown level
	p := newEventsPoller(mc)

	got, err := p.resolveActorRole(context.Background(), 1)
	if err != nil {
		t.Fatalf("resolveActorRole(level=99): %v", err)
	}
	if got != "none" {
		t.Errorf("resolveActorRole(level=99) = %q, want %q", got, "none")
	}
}

func TestResolveActorRole_MemberNotFound(t *testing.T) {
	mc := newMockClient()
	// No memberLevel set for userID 1 -> GetMemberAccessLevel returns
	// forge.ErrNotFound, a confirmed non-member.
	p := newEventsPoller(mc)

	got, err := p.resolveActorRole(context.Background(), 1)
	if err != nil {
		t.Fatalf("resolveActorRole(not found): %v", err)
	}
	if got != "none" {
		t.Errorf("resolveActorRole(not found) = %q, want %q", got, "none")
	}
}

func TestResolveActorRole_TransientFailurePropagates(t *testing.T) {
	mc := newMockClient()
	mc.memberErr[1] = fmt.Errorf("gitlab api: 503 unavailable")
	p := newEventsPoller(mc)

	got, err := p.resolveActorRole(context.Background(), 1)
	if err == nil {
		t.Fatalf("expected error for a failed lookup, got role %q", got)
	}
}

func TestExtractCommand_Triage(t *testing.T) {
	cmd, instruction := extractCommand("/fs-triage")
	if cmd != "/fs-triage" {
		t.Errorf("command = %q, want %q", cmd, "/fs-triage")
	}
	if instruction != "" {
		t.Errorf("instruction = %q, want empty", instruction)
	}
}

func TestExtractCommand_WithInstruction(t *testing.T) {
	cmd, instruction := extractCommand("/fs-code please implement the fix\nwith tests")
	if cmd != "/fs-code" {
		t.Errorf("command = %q, want %q", cmd, "/fs-code")
	}
	want := "please implement the fix\nwith tests"
	if instruction != want {
		t.Errorf("instruction = %q, want %q", instruction, want)
	}
}

func TestExtractCommand_TrailingPunctuation(t *testing.T) {
	tests := []struct {
		name            string
		body            string
		wantCommand     string
		wantInstruction string
	}{
		{"single period", "/fs-fix.", "/fs-fix", ""},
		{"ellipsis", "/fs-fix...", "/fs-fix", ""},
		{"question-exclamation", "/fs-fix?!", "/fs-fix", ""},
		{"period with instruction", "/fs-fix. please rebase", "/fs-fix", "please rebase"},
		{"ellipsis with instruction", "/fs-triage... check this", "/fs-triage", "check this"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd, instruction := extractCommand(tt.body)
			if cmd != tt.wantCommand {
				t.Errorf("command = %q, want %q", cmd, tt.wantCommand)
			}
			if instruction != tt.wantInstruction {
				t.Errorf("instruction = %q, want %q", instruction, tt.wantInstruction)
			}
		})
	}
}

func TestExtractCommand_NoCommand(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"regular comment", "just a regular comment"},
		{"non-fs slash", "/label ~bug"},
		{"empty body", ""},
		{"whitespace only", "   \n   "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd, instruction := extractCommand(tt.body)
			if cmd != "" {
				t.Errorf("command = %q, want empty", cmd)
			}
			if instruction != "" {
				t.Errorf("instruction = %q, want empty", instruction)
			}
		})
	}
}

func TestEntityURL_Issue(t *testing.T) {
	got := entityURL("https://gitlab.com", "group/project", "issue_note", 42)
	want := "https://gitlab.com/group/project/-/issues/42"
	if got != want {
		t.Errorf("entityURL(issue_note) = %q, want %q", got, want)
	}

	// Also test issue_label.
	got = entityURL("https://gitlab.com", "group/project", "issue_label", 7)
	want = "https://gitlab.com/group/project/-/issues/7"
	if got != want {
		t.Errorf("entityURL(issue_label) = %q, want %q", got, want)
	}
}

func TestEntityURL_MR(t *testing.T) {
	got := entityURL("https://gitlab.com", "group/project", "mr_note", 15)
	want := "https://gitlab.com/group/project/-/merge_requests/15"
	if got != want {
		t.Errorf("entityURL(mr_note) = %q, want %q", got, want)
	}

	// Also test mr_event.
	got = entityURL("https://gitlab.com", "group/project", "mr_event", 3)
	want = "https://gitlab.com/group/project/-/merge_requests/3"
	if got != want {
		t.Errorf("entityURL(mr_event) = %q, want %q", got, want)
	}
}

func TestEntityURL_TrailingSlash(t *testing.T) {
	got := entityURL("https://gitlab.com/", "group/project", "issue_note", 1)
	want := "https://gitlab.com/group/project/-/issues/1"
	if got != want {
		t.Errorf("entityURL with trailing slash = %q, want %q", got, want)
	}
}

func TestMapRawType(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"issue_label", "issues"},
		{"issue_note", "issues"},
		{"mr_note", "merge_request"},
		{"mr_event", "merge_request"},
		{"unknown", "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := mapRawType(tt.input)
			if got != tt.want {
				t.Errorf("mapRawType(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestMapRawAction(t *testing.T) {
	tests := []struct {
		name  string
		event RoutableEvent
		want  string
	}{
		{name: "issue_label", event: RoutableEvent{Type: "issue_label"}, want: "labeled"},
		{name: "issue_note", event: RoutableEvent{Type: "issue_note"}, want: "commented"},
		{name: "mr_note", event: RoutableEvent{Type: "mr_note"}, want: "commented"},
		{name: "mr_event merged", event: RoutableEvent{Type: "mr_event"}, want: "merged"},
		{name: "mr_event opened", event: RoutableEvent{Type: "mr_event", Action: "opened"}, want: "opened"},
		{name: "mr_event closed", event: RoutableEvent{Type: "mr_event", Action: "closed"}, want: "closed"},
		{name: "unknown", event: RoutableEvent{Type: "unknown"}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mapRawAction(tt.event)
			if got != tt.want {
				t.Errorf("mapRawAction(%+v) = %q, want %q", tt.event, got, tt.want)
			}
		})
	}
}

func TestEntityKind(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"issue_label", "work_item"},
		{"issue_note", "work_item"},
		{"mr_note", "change_proposal"},
		{"mr_event", "change_proposal"},
		{"unknown", "work_item"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := entityKind(tt.input)
			if got != tt.want {
				t.Errorf("entityKind(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestBuildChangeProposalState(t *testing.T) {
	mc := newMockClient()
	mc.projectPaths[10] = "fork/repo"
	mc.projectPaths[20] = "upstream/repo"
	p := newEventsPoller(mc)

	event := RoutableEvent{
		Type:          "mr_note",
		IID:           5,
		MRSource:      10,
		MRTarget:      20,
		SourceBranch:  "feature-branch",
		TargetBranch:  "main",
		MRAuthorID:    77,
		MRAuthorLogin: "dev-user",
		HeadSHA:       "0123456789abcdef0123456789abcdef01234567",
	}

	cps, err := p.buildChangeProposalState(context.Background(), event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cps.ID != 5 {
		t.Errorf("ID = %d, want 5", cps.ID)
	}
	if cps.HeadSHA != event.HeadSHA {
		t.Errorf("HeadSHA = %q, want the discovered head %q", cps.HeadSHA, event.HeadSHA)
	}
	if cps.HeadRepo != "fork/repo" {
		t.Errorf("HeadRepo = %q, want %q", cps.HeadRepo, "fork/repo")
	}
	if cps.BaseRepo != "upstream/repo" {
		t.Errorf("BaseRepo = %q, want %q", cps.BaseRepo, "upstream/repo")
	}
	if cps.HeadRef != "feature-branch" {
		t.Errorf("HeadRef = %q, want %q", cps.HeadRef, "feature-branch")
	}
	if cps.BaseRef != "main" {
		t.Errorf("BaseRef = %q, want %q", cps.BaseRef, "main")
	}
	if cps.AuthorID != "dev-user" {
		t.Errorf("AuthorID = %q, want %q", cps.AuthorID, "dev-user")
	}
	if !cps.IsFork {
		t.Error("expected IsFork to be true for different source/target projects")
	}
}

func TestBuildChangeProposalState_SameProject(t *testing.T) {
	mc := newMockClient()
	mc.projectPaths[1] = "group/project"
	p := newEventsPoller(mc)

	event := RoutableEvent{
		Type:     "mr_event",
		IID:      3,
		MRSource: 1,
		MRTarget: 1,
	}

	cps, err := p.buildChangeProposalState(context.Background(), event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cps.IsFork {
		t.Error("expected IsFork to be false for same source/target project")
	}
}

func TestBuildChangeProposalState_ZeroProjectIDs(t *testing.T) {
	mc := newMockClient()
	p := newEventsPoller(mc)

	event := RoutableEvent{
		Type:     "mr_note",
		IID:      5,
		MRSource: 0,
		MRTarget: 0,
	}

	_, err := p.buildChangeProposalState(context.Background(), event)
	if err == nil {
		t.Fatal("expected error for zero MRSource project ID")
	}
}

// TestBuildChangeProposalState_UnreadableForkSource: a fork source project
// the poller cannot read (404 or 403) still yields a fork state with an
// empty head repo, while any other failure, a same-project MR, or a zero
// project ID fails closed (#10539).
func TestBuildChangeProposalState_UnreadableForkSource(t *testing.T) {
	tests := []struct {
		name      string
		source    int
		target    int
		sourceErr error
		wantFork  bool
		wantErr   bool
	}{
		{name: "not found", source: 10, target: 20, sourceErr: fmt.Errorf("get project path for ID 10: %w", forge.ErrNotFound), wantFork: true},
		{name: "forbidden", source: 10, target: 20, sourceErr: fmt.Errorf("get project path for ID 10: %w", forge.ErrForbidden), wantFork: true},
		{name: "server error", source: 10, target: 20, sourceErr: errors.New("gitlab api: 502 Bad Gateway"), wantErr: true},
		{name: "same project not found", source: 20, target: 20, sourceErr: forge.ErrNotFound, wantErr: true},
		{name: "zero source", source: 0, target: 20, sourceErr: forge.ErrNotFound, wantErr: true},
		{name: "zero target", source: 10, target: 0, sourceErr: forge.ErrNotFound, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mc := newMockClient()
			mc.projectPaths[20] = "upstream/repo"
			mc.projectPathErr[tt.source] = tt.sourceErr
			p := newEventsPoller(mc)

			cps, err := p.buildChangeProposalState(context.Background(), RoutableEvent{
				Type:          "mr_note",
				IID:           5,
				MRSource:      tt.source,
				MRTarget:      tt.target,
				SourceBranch:  "feature-branch",
				TargetBranch:  "main",
				MRAuthorLogin: "dev-user",
				HeadSHA:       "0123456789abcdef0123456789abcdef01234567",
			})
			if tt.wantErr {
				if err == nil {
					t.Fatalf("buildChangeProposalState = %+v, want error", cps)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cps.IsFork != tt.wantFork {
				t.Errorf("IsFork = %v, want %v", cps.IsFork, tt.wantFork)
			}
			if cps.HeadRepo != "" {
				t.Errorf("HeadRepo = %q, want empty for an unreadable source", cps.HeadRepo)
			}
			if cps.BaseRepo != "upstream/repo" || cps.HeadRef != "feature-branch" || cps.BaseRef != "main" || cps.AuthorID != "dev-user" {
				t.Errorf("state = %+v, want the MR's base repo, refs and author", cps)
			}
		})
	}
}

func TestEntityRelation_IssueNoteAuthor(t *testing.T) {
	mc := newMockClient()
	mc.issue[1] = &Issue{IID: 1, Author: UserRef{ID: 42}}
	p := newEventsPoller(mc)

	event := RoutableEvent{Type: "issue_note", IID: 1}

	if isAuthor, _ := p.entityRelation(context.Background(), event, 42); !isAuthor {
		t.Error("expected entityRelation to report author when actor is issue author")
	}
	if isAuthor, _ := p.entityRelation(context.Background(), event, 99); isAuthor {
		t.Error("expected entityRelation not to report author when actor is not issue author")
	}
}

func TestEntityRelation_MREventAuthor(t *testing.T) {
	mc := newMockClient()
	p := newEventsPoller(mc)

	event := RoutableEvent{Type: "mr_event", IID: 5, MRAuthorID: 42}
	if isAuthor, _ := p.entityRelation(context.Background(), event, 42); !isAuthor {
		t.Error("expected entityRelation to report author when actor is MR author")
	}
	if isAuthor, _ := p.entityRelation(context.Background(), event, 99); isAuthor {
		t.Error("expected entityRelation not to report author when actor is not MR author")
	}

	noAuthor := RoutableEvent{Type: "mr_event", IID: 5, MRAuthorID: 0}
	if isAuthor, _ := p.entityRelation(context.Background(), noAuthor, 42); isAuthor {
		t.Error("expected entityRelation not to report author when MRAuthorID is 0")
	}
}

// TestEntityRelation_Assignee covers actor.is_entity_assignee on GitLab:
// an assignee yields true, another user yields false, an unassigned entity
// yields false, and a failed issue lookup yields false.
func TestEntityRelation_Assignee(t *testing.T) {
	mc := newMockClient()
	mc.issue[1] = &Issue{IID: 1, Author: UserRef{ID: 10}, Assignees: []UserRef{{ID: 7}, {ID: 42}}}
	mc.issue[2] = &Issue{IID: 2, Author: UserRef{ID: 10}}
	mc.issueErr[3] = errors.New("boom")
	p := newEventsPoller(mc)
	ctx := context.Background()

	tests := []struct {
		name  string
		event RoutableEvent
		actor int
		want  bool
	}{
		{"issue assignee", RoutableEvent{Type: "issue_note", IID: 1}, 42, true},
		{"issue other user", RoutableEvent{Type: "issue_note", IID: 1}, 99, false},
		{"issue author is not assignee", RoutableEvent{Type: "issue_note", IID: 1}, 10, false},
		{"issue unassigned", RoutableEvent{Type: "issue_note", IID: 2}, 42, false},
		{"issue lookup fails", RoutableEvent{Type: "issue_note", IID: 3}, 42, false},
		{"issue label by assignee", RoutableEvent{Type: "issue_label", IID: 1}, 7, true},
		{"mr assignee", RoutableEvent{Type: "mr_note", IID: 5, MRAuthorID: 10, MRAssigneeIDs: []int{42}}, 42, true},
		{"mr other user", RoutableEvent{Type: "mr_note", IID: 5, MRAuthorID: 10, MRAssigneeIDs: []int{42}}, 99, false},
		{"mr unassigned", RoutableEvent{Type: "mr_event", IID: 5, MRAuthorID: 10}, 42, false},
		{"zero actor", RoutableEvent{Type: "mr_note", IID: 5, MRAssigneeIDs: []int{42}}, 0, false},
		{"unknown type", RoutableEvent{Type: "other", IID: 1}, 42, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, got := p.entityRelation(ctx, tc.event, tc.actor); got != tc.want {
				t.Errorf("isAssignee = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestToNormalizedEvent_IssueNoteAssignee(t *testing.T) {
	mc := newMockClient()
	mc.memberLevel[42] = 30 // Developer -> "write"
	mc.memberLevel[43] = 30
	mc.issue[1] = &Issue{IID: 1, Author: UserRef{ID: 10}, Assignees: []UserRef{{ID: 42, Username: "dev"}}}
	p := newEventsPoller(mc)

	for _, tc := range []struct {
		id    int
		login string
		want  bool
	}{
		{42, "dev", true},
		{43, "carol", false},
	} {
		ne, _, err := p.toNormalizedEvent(context.Background(), RoutableEvent{
			Type:            "issue_note",
			IID:             1,
			NoteBody:        "/fs-code",
			NoteID:          10 + tc.id,
			NoteAuthorID:    tc.id,
			NoteAuthorLogin: tc.login,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ne.Actor.Role != "write" {
			t.Errorf("%s: Actor.Role = %q, want write", tc.login, ne.Actor.Role)
		}
		if ne.Actor.IsEntityAuthor {
			t.Errorf("%s: expected Actor.IsEntityAuthor to be false", tc.login)
		}
		if ne.Actor.IsEntityAssignee != tc.want {
			t.Errorf("%s: Actor.IsEntityAssignee = %v, want %v", tc.login, ne.Actor.IsEntityAssignee, tc.want)
		}
	}
}

func TestUserIDs(t *testing.T) {
	if got := userIDs(nil); got != nil {
		t.Errorf("userIDs(nil) = %v, want nil", got)
	}
	got := userIDs([]UserRef{{ID: 3}, {ID: 0}, {ID: 5}})
	if len(got) != 2 || got[0] != 3 || got[1] != 5 {
		t.Errorf("userIDs = %v, want [3 5]", got)
	}
}

func TestToNormalizedEvent_BotActor(t *testing.T) {
	mc := newMockClient()
	mc.memberLevel[200] = 30
	p := newEventsPoller(mc)

	event := RoutableEvent{
		Type:            "issue_note",
		IID:             1,
		NoteBody:        "automated comment",
		NoteID:          10,
		NoteAuthorID:    200,
		NoteAuthorLogin: "project_1_bot_abc",
		IsBot:           true,
		Labels:          []string{},
	}

	ne, _, err := p.toNormalizedEvent(context.Background(), event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ne.Actor.Kind != "bot" {
		t.Errorf("Actor.Kind = %q, want %q for bot actor", ne.Actor.Kind, "bot")
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("hello", 10); got != "hello" {
		t.Errorf("short string: got %q, want %q", got, "hello")
	}
	if got := truncate("hello", 3); got != "hel" {
		t.Errorf("ASCII truncate: got %q, want %q", got, "hel")
	}
	multi := strings.Repeat("\U0001F600", 5)
	got := truncate(multi, 3)
	if []rune(got)[0] != '\U0001F600' || len([]rune(got)) != 3 {
		t.Errorf("multi-byte truncate: got %q (len %d runes), want 3 runes", got, len([]rune(got)))
	}
}
