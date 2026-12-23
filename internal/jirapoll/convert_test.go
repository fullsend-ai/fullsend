package jirapoll

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

func TestToNormalizedEvent_MatchesFixture(t *testing.T) {
	data, err := os.ReadFile("../../docs/normative/normalized-event/v1/examples/jira-fs-triage-comment.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var want normevent.Event
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}

	// The commenter is a project Developer, but a comment starts no agent on
	// Jira (ADR 0096), so it needs no role and the fixture's actor.role is
	// none.
	p := &Poller{
		opts: Options{
			TargetRepo:  "acme/platform",
			JiraBaseURL: "https://acme.atlassian.net",
		},
		rosters: testRosters("PROJ", map[string]string{
			"557058:abc123def456": "Developers",
		}),
	}

	event := JiraEvent{
		Type:        "comment_added",
		IssueID:     "10042",
		IssueKey:    "PROJ-123",
		IssueURL:    "https://acme.atlassian.net/browse/PROJ-123",
		UpdatedAt:   time.Now(),
		Labels:      []string{"needs-info", "bug"},
		CommentID:   "50001",
		CommentBody: "/fs-triage check acceptance criteria",
		CommentAuthor: jira.User{
			AccountID:   "557058:abc123def456",
			AccountType: "atlassian",
		},
		Reporter: jira.User{
			AccountID:   "other-user-id",
			AccountType: "atlassian",
		},
	}

	got := p.toNormalizedEvent(event)

	if got.Repo != want.Repo {
		t.Errorf("repo = %q, want %q", got.Repo, want.Repo)
	}
	if got.Source.System != want.Source.System {
		t.Errorf("source.system = %q, want %q", got.Source.System, want.Source.System)
	}
	if got.Source.RawType != want.Source.RawType {
		t.Errorf("source.raw_type = %q, want %q", got.Source.RawType, want.Source.RawType)
	}
	if got.Source.RawAction != want.Source.RawAction {
		t.Errorf("source.raw_action = %q, want %q", got.Source.RawAction, want.Source.RawAction)
	}
	if got.Entity.Kind != want.Entity.Kind {
		t.Errorf("entity.kind = %q, want %q", got.Entity.Kind, want.Entity.Kind)
	}
	if got.Entity.ID != want.Entity.ID {
		t.Errorf("entity.id = %d, want %d", got.Entity.ID, want.Entity.ID)
	}
	if got.Entity.Key != want.Entity.Key {
		t.Errorf("entity.key = %q, want %q", got.Entity.Key, want.Entity.Key)
	}
	if got.Entity.URL != want.Entity.URL {
		t.Errorf("entity.url = %q, want %q", got.Entity.URL, want.Entity.URL)
	}
	if got.Transition.Kind != want.Transition.Kind {
		t.Errorf("transition.kind = %q, want %q", got.Transition.Kind, want.Transition.Kind)
	}
	if got.Transition.Comment == nil {
		t.Fatal("transition.comment is nil")
	}
	if got.Transition.Comment.Command != want.Transition.Comment.Command {
		t.Errorf("transition.comment.command = %q, want %q", got.Transition.Comment.Command, want.Transition.Comment.Command)
	}
	if got.Transition.Comment.Body != want.Transition.Comment.Body {
		t.Errorf("transition.comment.body = %q, want %q", got.Transition.Comment.Body, want.Transition.Comment.Body)
	}
	if got.Transition.Comment.Instruction != want.Transition.Comment.Instruction {
		t.Errorf("transition.comment.instruction = %q, want %q", got.Transition.Comment.Instruction, want.Transition.Comment.Instruction)
	}
	if got.Actor.ID != want.Actor.ID {
		t.Errorf("actor.id = %q, want %q", got.Actor.ID, want.Actor.ID)
	}
	if got.Actor.Kind != want.Actor.Kind {
		t.Errorf("actor.kind = %q, want %q", got.Actor.Kind, want.Actor.Kind)
	}
	if got.Actor.Role != want.Actor.Role {
		t.Errorf("actor.role = %q, want %q", got.Actor.Role, want.Actor.Role)
	}
	if got.Actor.IsEntityAuthor != want.Actor.IsEntityAuthor {
		t.Errorf("actor.is_entity_author = %v, want %v", got.Actor.IsEntityAuthor, want.Actor.IsEntityAuthor)
	}
	if len(got.State.Labels) != len(want.State.Labels) {
		t.Errorf("state.labels len = %d, want %d", len(got.State.Labels), len(want.State.Labels))
	}
}

func TestToNormalizedEvent_CommentWithSlashCommand(t *testing.T) {
	p := &Poller{
		opts: Options{
			TargetRepo:  "acme/platform",
			JiraBaseURL: "https://acme.atlassian.net",
		},
		rosters: testRosters("PROJ", map[string]string{
			"user1": "Developers",
		}),
	}

	event := JiraEvent{
		Type:        "comment_added",
		IssueID:     "10042",
		IssueKey:    "PROJ-123",
		IssueURL:    "https://acme.atlassian.net/browse/PROJ-123",
		CommentBody: "/fs-triage check acceptance criteria",
		CommentAuthor: jira.User{
			AccountID:   "user1",
			AccountType: "atlassian",
		},
	}

	ne := p.toNormalizedEvent(event)

	if ne.Transition.Comment == nil {
		t.Fatal("expected comment in transition")
	}
	if ne.Transition.Comment.Command != "/fs-triage" {
		t.Errorf("command = %q, want %q", ne.Transition.Comment.Command, "/fs-triage")
	}
	if ne.Transition.Comment.Instruction != "check acceptance criteria" {
		t.Errorf("instruction = %q, want %q", ne.Transition.Comment.Instruction, "check acceptance criteria")
	}
}

func TestToNormalizedEvent_EditedCommentRawAction(t *testing.T) {
	p := &Poller{
		opts: Options{
			TargetRepo:  "acme/platform",
			JiraBaseURL: "https://acme.atlassian.net",
		},
	}

	event := JiraEvent{
		Type:          "comment_added",
		IssueID:       "10042",
		IssueKey:      "PROJ-123",
		IssueURL:      "https://acme.atlassian.net/browse/PROJ-123",
		CommentBody:   "/fs-triage now with a command",
		CommentEdited: true,
		CommentAuthor: jira.User{
			AccountID:   "user1",
			AccountType: "atlassian",
		},
	}

	ne := p.toNormalizedEvent(event)
	if ne.Source.RawAction != "updated" {
		t.Errorf("source.raw_action = %q, want %q for an edit-detected comment", ne.Source.RawAction, "updated")
	}

	event.CommentEdited = false
	ne = p.toNormalizedEvent(event)
	if ne.Source.RawAction != "created" {
		t.Errorf("source.raw_action = %q, want %q for a new comment", ne.Source.RawAction, "created")
	}
}

func TestToNormalizedEvent_CommentWithoutSlashCommand(t *testing.T) {
	p := &Poller{
		opts: Options{
			TargetRepo:  "acme/platform",
			JiraBaseURL: "https://acme.atlassian.net",
		},
		rosters: testRosters("PROJ", map[string]string{
			"user1": "Developers",
		}),
	}

	event := JiraEvent{
		Type:        "comment_added",
		IssueID:     "10042",
		IssueKey:    "PROJ-123",
		IssueURL:    "https://acme.atlassian.net/browse/PROJ-123",
		CommentBody: "This is a regular comment",
		CommentAuthor: jira.User{
			AccountID:   "user1",
			AccountType: "atlassian",
		},
	}

	ne := p.toNormalizedEvent(event)

	if ne.Transition.Comment == nil {
		t.Fatal("expected comment in transition")
	}
	if ne.Transition.Comment.Command != "" {
		t.Errorf("command = %q, want empty", ne.Transition.Comment.Command)
	}
	if ne.Transition.Comment.Instruction != "" {
		t.Errorf("instruction = %q, want empty", ne.Transition.Comment.Instruction)
	}
	if ne.Transition.Comment.Body != "This is a regular comment" {
		t.Errorf("body = %q, want %q", ne.Transition.Comment.Body, "This is a regular comment")
	}
}

func TestToNormalizedEvent_LabelAdded(t *testing.T) {
	p := &Poller{
		opts: Options{
			TargetRepo:  "acme/platform",
			JiraBaseURL: "https://acme.atlassian.net",
		},
		rosters: testRosters("PROJ", map[string]string{
			"user1": "Developers",
		}),
	}

	event := JiraEvent{
		Type:         "label_changed",
		IssueID:      "10042",
		IssueKey:     "PROJ-123",
		IssueURL:     "https://acme.atlassian.net/browse/PROJ-123",
		Labels:       []string{"ready-to-code", "bug"},
		ChangedLabel: "ready-to-code",
		LabelAction:  "added",
		ChangeAuthor: jira.User{
			AccountID:   "user1",
			AccountType: "atlassian",
		},
	}

	ne := p.toNormalizedEvent(event)

	if ne.Transition.Kind != "label_changed" {
		t.Errorf("transition.kind = %q, want %q", ne.Transition.Kind, "label_changed")
	}
	if ne.Transition.Label == nil {
		t.Fatal("expected label in transition")
	}
	if ne.Transition.Label.Name != "ready-to-code" {
		t.Errorf("label.name = %q, want %q", ne.Transition.Label.Name, "ready-to-code")
	}
	if ne.Transition.Label.Action != "added" {
		t.Errorf("label.action = %q, want %q", ne.Transition.Label.Action, "added")
	}
	if ne.Source.RawType != "changelog" {
		t.Errorf("source.raw_type = %q, want %q", ne.Source.RawType, "changelog")
	}
	if ne.Source.RawAction != "updated" {
		t.Errorf("source.raw_action = %q, want %q", ne.Source.RawAction, "updated")
	}
}

func TestToNormalizedEvent_BotActor(t *testing.T) {
	p := &Poller{
		opts: Options{
			TargetRepo:  "acme/platform",
			JiraBaseURL: "https://acme.atlassian.net",
		},
		rosters: testRosters("PROJ", map[string]string{}),
	}

	event := JiraEvent{
		Type:     "comment_added",
		IssueID:  "10042",
		IssueKey: "PROJ-123",
		IssueURL: "https://acme.atlassian.net/browse/PROJ-123",
		CommentAuthor: jira.User{
			AccountID:   "bot-id",
			AccountType: "app",
		},
	}

	ne := p.toNormalizedEvent(event)

	if ne.Actor.Kind != "bot" {
		t.Errorf("actor.kind = %q, want %q", ne.Actor.Kind, "bot")
	}
}

func TestActorID_DataCenterNameFallback(t *testing.T) {
	cases := []struct {
		name string
		user jira.User
		want string
	}{
		{"cloud accountId preferred", jira.User{AccountID: "acc-1", Name: "jdoe"}, "acc-1"},
		{"data center name fallback", jira.User{Name: "jdoe"}, "jdoe"},
		{"neither set", jira.User{}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			event := JiraEvent{Type: "comment_added", CommentAuthor: tc.user}
			if got := actorID(event); got != tc.want {
				t.Errorf("actorID() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIsEntityAuthor_DataCenterNameFallback(t *testing.T) {
	event := JiraEvent{
		Type:          "comment_added",
		CommentAuthor: jira.User{Name: "jdoe"},
		Reporter:      jira.User{Name: "jdoe"},
	}
	if !isEntityAuthor(event) {
		t.Error("isEntityAuthor() = false, want true when accountId is unavailable but names match")
	}
}

func TestActorKind_DisplayNameAutomationSuffix(t *testing.T) {
	cases := []struct {
		name        string
		displayName string
		want        string
	}{
		{"bot suffix with hyphen", "Jira-bot", "bot"},
		{"bot suffix bracketed", "renovate[bot]", "bot"},
		{"automation suffix with space", "ACME Automation", "bot"},
		{"automation suffix with hyphen", "release-automation", "bot"},
		{"Atlassian's built-in automation actor", "Automation for Jira", "bot"},
		{"bot substring mid-name, no delimiter", "Marbot Jenkins", "human"},
		{"bot as literal suffix, no delimiter", "Dependabot", "human"},
		{"plain human name", "Wayne Sun", "human"},
	}
	p := &Poller{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			event := JiraEvent{
				Type: "comment_added",
				CommentAuthor: jira.User{
					AccountID:   "some-id",
					DisplayName: tc.displayName,
				},
			}
			if got := p.actorKind(event); got != tc.want {
				t.Errorf("actorKind(%q) = %q, want %q", tc.displayName, got, tc.want)
			}
		})
	}
}

func TestActorKind_SelfAccount(t *testing.T) {
	const selfID = "poller-service-account"
	p := &Poller{selfAccountID: selfID}

	cases := []struct {
		name  string
		p     *Poller
		event JiraEvent
		want  string
	}{
		{
			name: "self comment with atlassian accountType",
			p:    p,
			event: JiraEvent{
				Type: "comment_added",
				CommentAuthor: jira.User{
					AccountID:   selfID,
					AccountType: "atlassian",
					DisplayName: "Fullsend Test Account",
				},
			},
			want: "bot",
		},
		{
			name: "human comment with atlassian accountType",
			p:    p,
			event: JiraEvent{
				Type: "comment_added",
				CommentAuthor: jira.User{
					AccountID:   "someone-else",
					AccountType: "atlassian",
					DisplayName: "Jane Doe",
				},
			},
			want: "human",
		},
		{
			name: "self changelog label change",
			p:    p,
			event: JiraEvent{
				Type: "label_changed",
				ChangeAuthor: jira.User{
					AccountID:   selfID,
					AccountType: "atlassian",
				},
			},
			want: "bot",
		},
		{
			name: "self opened event uses reporter",
			p:    p,
			event: JiraEvent{
				Type: "opened",
				Reporter: jira.User{
					AccountID:   selfID,
					AccountType: "atlassian",
				},
			},
			want: "bot",
		},
		{
			name: "empty selfAccountID does not match empty actor",
			p:    &Poller{},
			event: JiraEvent{
				Type:          "comment_added",
				CommentAuthor: jira.User{AccountType: "atlassian"},
			},
			want: "human",
		},
		{
			name: "self-account match via Data Center name fallback",
			p:    &Poller{selfAccountID: "fs-bot"},
			event: JiraEvent{
				Type: "comment_added",
				CommentAuthor: jira.User{
					Name:        "fs-bot",
					AccountType: "atlassian",
				},
			},
			want: "bot",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.p.actorKind(tc.event); got != tc.want {
				t.Errorf("actorKind() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestToNormalizedEvent_SelfAccountBot(t *testing.T) {
	p := &Poller{
		opts: Options{
			TargetRepo:  "acme/platform",
			JiraBaseURL: "https://acme.atlassian.net",
		},
		selfAccountID: "poller-service-account",
	}

	event := JiraEvent{
		Type:     "comment_added",
		IssueID:  "10042",
		IssueKey: "PROJ-123",
		IssueURL: "https://acme.atlassian.net/browse/PROJ-123",
		CommentAuthor: jira.User{
			AccountID:   "poller-service-account",
			AccountType: "atlassian",
			DisplayName: "Fullsend Test Account",
		},
	}

	ne := p.toNormalizedEvent(event)

	if ne.Actor.Kind != "bot" {
		t.Errorf("actor.kind = %q, want %q", ne.Actor.Kind, "bot")
	}
	if ne.Actor.ID != "poller-service-account" {
		t.Errorf("actor.id = %q, want poller-service-account", ne.Actor.ID)
	}
}

func TestToNormalizedEvent_IsEntityAuthor(t *testing.T) {
	p := &Poller{
		opts: Options{
			TargetRepo:  "acme/platform",
			JiraBaseURL: "https://acme.atlassian.net",
		},
		rosters: testRosters("PROJ", map[string]string{
			"user1": "Developers",
		}),
	}

	event := JiraEvent{
		Type:     "comment_added",
		IssueID:  "10042",
		IssueKey: "PROJ-123",
		IssueURL: "https://acme.atlassian.net/browse/PROJ-123",
		CommentAuthor: jira.User{
			AccountID:   "user1",
			AccountType: "atlassian",
		},
		Reporter: jira.User{
			AccountID: "user1",
		},
	}

	ne := p.toNormalizedEvent(event)

	if !ne.Actor.IsEntityAuthor {
		t.Error("expected actor.is_entity_author = true when comment author == reporter")
	}
}

// TestToNormalizedEvent_IsEntityAssignee covers actor.is_entity_assignee on
// Jira: given reporter R and assignee A, a /fs-code comment by A yields true,
// a comment by another write-role user B yields false, and a comment on an
// unassigned issue yields false.
func TestToNormalizedEvent_IsEntityAssignee(t *testing.T) {
	p := &Poller{
		opts: Options{
			TargetRepo:  "acme/platform",
			JiraBaseURL: "https://acme.atlassian.net",
		},
		rosters: testRosters("PROJ", map[string]string{
			"reporter-r": "Developers",
			"assignee-a": "Developers",
			"other-b":    "Developers",
		}),
	}
	comment := func(author string, assignee jira.User) JiraEvent {
		return JiraEvent{
			Type:          "comment_added",
			IssueID:       "10042",
			IssueKey:      "PROJ-123",
			IssueURL:      "https://acme.atlassian.net/browse/PROJ-123",
			CommentBody:   "/fs-code",
			CommentAuthor: jira.User{AccountID: author, AccountType: "atlassian"},
			Reporter:      jira.User{AccountID: "reporter-r"},
			Assignee:      assignee,
		}
	}
	assigneeA := jira.User{AccountID: "assignee-a"}

	tests := []struct {
		name         string
		event        JiraEvent
		wantAuthor   bool
		wantAssignee bool
	}{
		{"assignee comments", comment("assignee-a", assigneeA), false, true},
		{"other write user comments", comment("other-b", assigneeA), false, false},
		{"reporter comments", comment("reporter-r", assigneeA), true, false},
		{"unassigned issue", comment("assignee-a", jira.User{}), false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ne := p.toNormalizedEvent(tc.event)
			if ne.Actor.Role != normevent.RoleNone {
				t.Errorf("actor.role = %q, want none (a comment needs no role)", ne.Actor.Role)
			}
			if ne.Actor.IsEntityAuthor != tc.wantAuthor {
				t.Errorf("actor.is_entity_author = %v, want %v", ne.Actor.IsEntityAuthor, tc.wantAuthor)
			}
			if ne.Actor.IsEntityAssignee != tc.wantAssignee {
				t.Errorf("actor.is_entity_assignee = %v, want %v", ne.Actor.IsEntityAssignee, tc.wantAssignee)
			}
		})
	}
}

func TestIsEntityAssignee_DataCenterNameFallback(t *testing.T) {
	event := JiraEvent{
		Type:          "label_changed",
		ChangeAuthor:  jira.User{Name: "jdoe"},
		Assignee:      jira.User{Name: "jdoe"},
		ChangedLabel:  "ready-to-code",
		LabelAction:   "added",
		CommentAuthor: jira.User{Name: "someone-else"},
	}
	if !isEntityAssignee(event) {
		t.Error("isEntityAssignee() = false, want true when accountId is unavailable but names match")
	}
	event.ChangeAuthor = jira.User{}
	if isEntityAssignee(event) {
		t.Error("isEntityAssignee() = true, want false when the actor has no identifier")
	}
}

func TestExtractPlainText_ADF(t *testing.T) {
	adf := map[string]any{
		"type":    "doc",
		"version": 1,
		"content": []any{
			map[string]any{
				"type": "paragraph",
				"content": []any{
					map[string]any{
						"type": "text",
						"text": "/fs-triage check acceptance criteria",
					},
				},
			},
		},
	}

	got := extractPlainText(adf)
	want := "/fs-triage check acceptance criteria"
	if got != want {
		t.Errorf("extractPlainText(ADF) = %q, want %q", got, want)
	}
}

func TestExtractPlainText_HardBreak(t *testing.T) {
	// Shift+Enter in the Jira editor produces a hardBreak node inside a
	// paragraph; without emitting a newline for it, words the author
	// placed on separate visual lines fuse together — and text visually
	// on line 2 would be parsed as part of the slash command's first line.
	adf := map[string]any{
		"type":    "doc",
		"version": 1,
		"content": []any{
			map[string]any{
				"type": "paragraph",
				"content": []any{
					map[string]any{"type": "text", "text": "/fs-code fix"},
					map[string]any{"type": "hardBreak"},
					map[string]any{"type": "text", "text": "this too"},
				},
			},
		},
	}

	got := extractPlainText(adf)
	want := "/fs-code fix\nthis too"
	if got != want {
		t.Errorf("extractPlainText(hardBreak ADF) = %q, want %q", got, want)
	}

	cmd, instruction := extractCommand(got)
	if cmd != "/fs-code" || instruction != "fix" {
		t.Errorf("extractCommand = (%q, %q), want (%q, %q) — soft-broken second line must not join the instruction", cmd, instruction, "/fs-code", "fix")
	}
}

func TestExtractPlainText_DeepNestingIsBounded(t *testing.T) {
	// Build an ADF document nested far deeper than any real Jira-UI-authored
	// comment would be, with a text node at every level. A malicious actor
	// with comment access could send something like this to try to exhaust
	// the poller's goroutine stack (see PR #5778 review).
	const depth = 10000
	root := map[string]any{
		"type": "paragraph",
		"text": "level-0",
	}
	leaf := root
	for i := 1; i < depth; i++ {
		child := map[string]any{
			"type": "paragraph",
			"text": fmt.Sprintf("level-%d", i),
		}
		leaf["content"] = []any{child}
		leaf = child
	}

	// This must return promptly instead of recursing 10000 levels deep.
	got := extractPlainText(root)
	if !strings.HasPrefix(got, "level-0") {
		t.Errorf("extractPlainText(deeply nested ADF) = %q, want it to start with %q", got, "level-0")
	}
	if strings.Contains(got, fmt.Sprintf("level-%d", depth-1)) {
		t.Errorf("extractPlainText(deeply nested ADF) walked all %d levels; want it capped well below that", depth)
	}
}

func TestExtractPlainText_Table(t *testing.T) {
	// A GFM pipe table posted through jira.MarkdownToADF now round-trips as
	// a native ADF "table" node (table/tableRow/tableHeader/tableCell)
	// instead of the old pipe-paragraph fallback. isBlockType must treat
	// those types as blocks too, or cell text mashes together with no
	// separator when a comment_added event polls it back (see PR #7369
	// review).
	adf := map[string]any{
		"type":    "doc",
		"version": 1,
		"content": []any{
			map[string]any{
				"type": "table",
				"content": []any{
					map[string]any{"type": "tableRow", "content": []any{
						map[string]any{"type": "tableHeader", "content": []any{
							map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": "col1"}}},
						}},
						map[string]any{"type": "tableHeader", "content": []any{
							map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": "col2"}}},
						}},
					}},
					map[string]any{"type": "tableRow", "content": []any{
						map[string]any{"type": "tableCell", "content": []any{
							map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": "a"}}},
						}},
						map[string]any{"type": "tableCell", "content": []any{
							map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": "b"}}},
						}},
					}},
				},
			},
		},
	}

	got := extractPlainText(adf)
	if strings.Contains(got, "col1col2") || strings.Contains(got, "ab") {
		t.Errorf("extractPlainText(table ADF) = %q, cells were concatenated without separators", got)
	}
	want := "col1\ncol2\na\nb"
	if got != want {
		t.Errorf("extractPlainText(table ADF) = %q, want %q", got, want)
	}
}

func TestExtractPlainText_String(t *testing.T) {
	got := extractPlainText("plain text body")
	if got != "plain text body" {
		t.Errorf("extractPlainText(string) = %q, want %q", got, "plain text body")
	}
}

func TestExtractPlainText_MultiParagraphADF(t *testing.T) {
	adf := map[string]any{
		"type":    "doc",
		"version": 1,
		"content": []any{
			map[string]any{
				"type": "paragraph",
				"content": []any{
					map[string]any{
						"type": "text",
						"text": "First paragraph",
					},
				},
			},
			map[string]any{
				"type": "paragraph",
				"content": []any{
					map[string]any{
						"type": "text",
						"text": "Second paragraph",
					},
				},
			},
		},
	}

	got := extractPlainText(adf)
	want := "First paragraph\nSecond paragraph"
	if got != want {
		t.Errorf("extractPlainText(multi-paragraph ADF) = %q, want %q", got, want)
	}
}

func TestExtractCommand_CommandAndInstruction(t *testing.T) {
	tests := []struct {
		name            string
		body            string
		wantCommand     string
		wantInstruction string
	}{
		{
			name:            "slash command with instruction",
			body:            "/fs-triage check acceptance criteria",
			wantCommand:     "/fs-triage",
			wantInstruction: "check acceptance criteria",
		},
		{
			name:            "slash command alone",
			body:            "/fs-triage",
			wantCommand:     "/fs-triage",
			wantInstruction: "",
		},
		{
			name:            "no slash command",
			body:            "this is a regular comment",
			wantCommand:     "",
			wantInstruction: "",
		},
		{
			name:            "empty body",
			body:            "",
			wantCommand:     "",
			wantInstruction: "",
		},
		{
			name:            "slash command with leading whitespace",
			body:            "  /fs-code fix the bug",
			wantCommand:     "/fs-code",
			wantInstruction: "fix the bug",
		},
		{
			// Per the adapter spec, the instruction is the remainder of the
			// first line only (same rules as the gha-event adapter).
			name:            "slash command with multi-line body",
			body:            "/fs-triage fix the bug\nMore context on the next line",
			wantCommand:     "/fs-triage",
			wantInstruction: "fix the bug",
		},
		{
			name:            "non-fullsend slash command",
			body:            "/other-tool do something",
			wantCommand:     "",
			wantInstruction: "",
		},
		{
			name:            "trailing period",
			body:            "/fs-fix.",
			wantCommand:     "/fs-fix",
			wantInstruction: "",
		},
		{
			name:            "trailing ellipsis",
			body:            "/fs-triage...",
			wantCommand:     "/fs-triage",
			wantInstruction: "",
		},
		{
			name:            "trailing punctuation with instruction",
			body:            "/fs-fix. please rebase",
			wantCommand:     "/fs-fix",
			wantInstruction: "please rebase",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cmd, inst := extractCommand(tc.body)
			if cmd != tc.wantCommand {
				t.Errorf("command = %q, want %q", cmd, tc.wantCommand)
			}
			if inst != tc.wantInstruction {
				t.Errorf("instruction = %q, want %q", inst, tc.wantInstruction)
			}
		})
	}
}

func TestToNormalizedEvent_JSONRoundTrip(t *testing.T) {
	fixtureData, err := os.ReadFile("../../docs/normative/normalized-event/v1/examples/jira-fs-triage-comment.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	p := &Poller{
		opts: Options{
			TargetRepo:  "acme/platform",
			JiraBaseURL: "https://acme.atlassian.net",
		},
		rosters: testRosters("PROJ", map[string]string{
			"557058:abc123def456": "Developers",
		}),
	}

	event := JiraEvent{
		Type:        "comment_added",
		IssueID:     "10042",
		IssueKey:    "PROJ-123",
		IssueURL:    "https://acme.atlassian.net/browse/PROJ-123",
		UpdatedAt:   time.Now(),
		Labels:      []string{"needs-info", "bug"},
		CommentID:   "50001",
		CommentBody: "/fs-triage check acceptance criteria",
		CommentAuthor: jira.User{
			AccountID:   "557058:abc123def456",
			AccountType: "atlassian",
		},
		Reporter: jira.User{
			AccountID:   "other-user-id",
			AccountType: "atlassian",
		},
	}

	got := p.toNormalizedEvent(event)

	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal NormalizedEvent: %v", err)
	}

	var gotMap map[string]any
	if err := json.Unmarshal(gotJSON, &gotMap); err != nil {
		t.Fatalf("unmarshal got JSON into map: %v", err)
	}

	var wantMap map[string]any
	if err := json.Unmarshal(fixtureData, &wantMap); err != nil {
		t.Fatalf("unmarshal fixture JSON into map: %v", err)
	}

	if !reflect.DeepEqual(gotMap, wantMap) {
		gotPretty, _ := json.MarshalIndent(gotMap, "", "  ")
		wantPretty, _ := json.MarshalIndent(wantMap, "", "  ")
		t.Errorf("JSON round-trip mismatch.\ngot:\n%s\nwant:\n%s", gotPretty, wantPretty)
	}
}

func TestMapJiraRole_ByName(t *testing.T) {
	tests := []struct {
		roleName string
		want     string
	}{
		{"Administrators", "admin"},
		{"administrators", "admin"},
		{"Developers", "write"},
		{"developers", "write"},
		{"Reporters", "read"},
		{"Viewers", "read"},
		{"Custom Role", "read"},
		{"", "read"},
	}
	for _, tc := range tests {
		t.Run(tc.roleName, func(t *testing.T) {
			got := mapJiraRole(tc.roleName)
			if got != tc.want {
				t.Errorf("mapJiraRole(%q) = %q, want %q", tc.roleName, got, tc.want)
			}
		})
	}
}

func TestResolveRole_ExternalActor(t *testing.T) {
	p := &Poller{
		opts: Options{
			TargetRepo:  "acme/platform",
			JiraBaseURL: "https://acme.atlassian.net",
		},
		rosters: testRosters("PROJ", map[string]string{
			"known-user": "Developers",
		}),
	}

	// Actor not in membership map should resolve to "external".
	event := JiraEvent{
		Type:     "opened",
		IssueID:  "10042",
		IssueKey: "PROJ-123",
		Reporter: jira.User{
			AccountID:   "unknown-user",
			AccountType: "atlassian",
		},
	}

	ne := p.toNormalizedEvent(event)
	if ne.Actor.Role != "external" {
		t.Errorf("actor.role = %q, want %q", ne.Actor.Role, "external")
	}
}

func TestResolveRole_EmptyActorID(t *testing.T) {
	p := &Poller{
		opts: Options{
			TargetRepo:  "acme/platform",
			JiraBaseURL: "https://acme.atlassian.net",
		},
		rosters: testRosters("PROJ", map[string]string{}),
	}

	// Event with no actor ID should resolve to "external".
	event := JiraEvent{
		Type:     "comment_added",
		IssueID:  "10042",
		IssueKey: "PROJ-123",
		CommentAuthor: jira.User{
			AccountID:   "",
			AccountType: "atlassian",
		},
	}

	ne := p.toNormalizedEvent(event)
	if ne.Actor.Role != "external" {
		t.Errorf("actor.role = %q, want %q", ne.Actor.Role, "external")
	}
}

func TestResolveRole_CrossProjectFailsClosed(t *testing.T) {
	// The roster was loaded for PROJ1 only. An actor who is a Developer
	// there must not inherit that role on an issue from a different project
	// (see PR #5778 review).
	p := &Poller{
		opts: Options{
			TargetRepo:   "acme/platform",
			JiraBaseURL:  "https://acme.atlassian.net",
			JiraProjects: []string{"PROJ1"},
		},
		rosters: testRosters("PROJ1", map[string]string{
			"dev-user": "Developers",
		}),
	}

	event := JiraEvent{
		Type:     "opened",
		IssueID:  "10042",
		IssueKey: "PROJ2-7",
		Reporter: jira.User{
			AccountID:   "dev-user",
			AccountType: "atlassian",
		},
	}

	ne := p.toNormalizedEvent(event)
	if ne.Actor.Role != "external" {
		t.Errorf("actor.role = %q, want %q for an issue outside the configured Jira project", ne.Actor.Role, "external")
	}
}

func TestResolveRole_SameProjectSucceeds(t *testing.T) {
	p := &Poller{
		opts: Options{
			TargetRepo:   "acme/platform",
			JiraBaseURL:  "https://acme.atlassian.net",
			JiraProjects: []string{"PROJ1"},
		},
		rosters: testRosters("PROJ1", map[string]string{
			"dev-user": "Developers",
		}),
	}

	event := JiraEvent{
		Type:     "opened",
		IssueID:  "10042",
		IssueKey: "PROJ1-7",
		Reporter: jira.User{
			AccountID:   "dev-user",
			AccountType: "atlassian",
		},
	}

	ne := p.toNormalizedEvent(event)
	if ne.Actor.Role != "write" {
		t.Errorf("actor.role = %q, want %q for an issue in the configured Jira project", ne.Actor.Role, "write")
	}
}

func TestResolveRole_AdminActor(t *testing.T) {
	p := &Poller{
		opts: Options{
			TargetRepo:  "acme/platform",
			JiraBaseURL: "https://acme.atlassian.net",
		},
		rosters: testRosters("PROJ", map[string]string{
			"admin-user": "Administrators",
		}),
	}

	event := JiraEvent{
		Type:     "opened",
		IssueID:  "10042",
		IssueKey: "PROJ-123",
		Reporter: jira.User{
			AccountID:   "admin-user",
			AccountType: "atlassian",
		},
	}

	ne := p.toNormalizedEvent(event)
	if ne.Actor.Role != "admin" {
		t.Errorf("actor.role = %q, want %q", ne.Actor.Role, "admin")
	}
}

// TestToNormalizedEvent_CommandBodyCarriedWhole pins the adapter half of the
// Jira door's command fail-closed on the GitLab target (the dispatch door's
// half is TestEncodeJiraEventPayload_OversizedCommandBodyFailsClosed in
// internal/poll): a /fs-* command body past the schema's 4096-code-point
// adapter cap is carried untruncated, so the GitLab-target dispatch door
// measures the complete body and refuses it with ErrTransportBudget instead
// of running an agent on a silently shortened instruction; every other body
// keeps the cap. The GitHub target has no fail-closed budget door, so it
// keeps the cap for command bodies too
// (TestToNormalizedEvent_GitHubTargetCommandBodyCapped).
func TestToNormalizedEvent_CommandBodyCarriedWhole(t *testing.T) {
	p := &Poller{
		opts: Options{
			TargetRepo:  "acme/platform",
			TargetForge: TargetForgeGitLab,
			JiraBaseURL: "https://acme.atlassian.net",
		},
		rosters: testRosters("PROJ", map[string]string{
			"dev-user": "Developers",
		}),
	}

	commandBody := "/fs-triage review the acceptance criteria\n" +
		strings.Repeat("plain ascii review notes, one line at a time\n", 300)
	if got := len([]rune(commandBody)); got <= 4096 {
		t.Fatalf("command body is %d runes, want more than the 4096-rune adapter cap", got)
	}
	ne := p.toNormalizedEvent(JiraEvent{
		Type:        "comment_added",
		IssueID:     "10042",
		IssueKey:    "PROJ-123",
		CommentBody: commandBody,
		CommentAuthor: jira.User{
			AccountID:   "dev-user",
			AccountType: "atlassian",
		},
	})
	if ne.Transition.Comment == nil {
		t.Fatal("transition.comment is nil")
	}
	if ne.Transition.Comment.Command != "/fs-triage" {
		t.Errorf("command = %q, want %q", ne.Transition.Comment.Command, "/fs-triage")
	}
	if ne.Transition.Comment.Body != commandBody {
		t.Errorf("command body carried as %d runes, want the whole %d-rune body so the dispatch door can refuse it",
			len([]rune(ne.Transition.Comment.Body)), len([]rune(commandBody)))
	}

	// Every other body keeps the schema's 4096-code-point adapter cap.
	plainBody := strings.Repeat("x", 5000)
	ne = p.toNormalizedEvent(JiraEvent{
		Type:        "comment_added",
		IssueID:     "10042",
		IssueKey:    "PROJ-123",
		CommentBody: plainBody,
		CommentAuthor: jira.User{
			AccountID:   "dev-user",
			AccountType: "atlassian",
		},
	})
	if ne.Transition.Comment == nil {
		t.Fatal("transition.comment is nil for the non-command body")
	}
	if got, want := ne.Transition.Comment.Body, truncate(plainBody, 4096); got != want {
		t.Errorf("non-command body carried as %d runes, want the %d-rune adapter cap", len([]rune(got)), len([]rune(want)))
	}
}

// TestToNormalizedEvent_GitHubTargetCommandBodyCapped pins the GitHub
// target's half of the command-body rule: the GitHub target has no
// fail-closed chunk-budget door (its records travel whole through
// dispatches.json into the reusable-poll-jira matrix output, and the
// checkpoints advance before the shell dispatch step runs), so a /fs-*
// command body past the schema's 4096-code-point adapter cap stays capped
// there — the transported event remains inside the schema's machine-readable
// comment.body maxLength and the matrix output stays bounded as before the
// carried-whole rule existed.
func TestToNormalizedEvent_GitHubTargetCommandBodyCapped(t *testing.T) {
	p := &Poller{
		opts: Options{
			TargetRepo:  "acme/platform",
			TargetForge: TargetForgeGitHub,
			JiraBaseURL: "https://acme.atlassian.net",
		},
		rosters: testRosters("PROJ", map[string]string{
			"dev-user": "Developers",
		}),
	}

	commandBody := "/fs-triage review the acceptance criteria\n" +
		strings.Repeat("plain ascii review notes, one line at a time\n", 300)
	if got := len([]rune(commandBody)); got <= 4096 {
		t.Fatalf("command body is %d runes, want more than the 4096-rune adapter cap", got)
	}
	ne := p.toNormalizedEvent(JiraEvent{
		Type:        "comment_added",
		IssueID:     "10042",
		IssueKey:    "PROJ-123",
		CommentBody: commandBody,
		CommentAuthor: jira.User{
			AccountID:   "dev-user",
			AccountType: "atlassian",
		},
	})
	if ne.Transition.Comment == nil {
		t.Fatal("transition.comment is nil")
	}
	if ne.Transition.Comment.Command != "/fs-triage" {
		t.Errorf("command = %q, want %q", ne.Transition.Comment.Command, "/fs-triage")
	}
	if got, want := ne.Transition.Comment.Body, truncate(commandBody, 4096); got != want {
		t.Errorf("GitHub-target command body carried as %d runes, want the %d-rune adapter cap",
			len([]rune(got)), len([]rune(want)))
	}
}

func TestLabelNormalizedEventPreservesNativeProvenance(t *testing.T) {
	p := &Poller{opts: Options{TargetRepo: "acme/platform"}}
	occurred := time.Date(2026, 12, 21, 12, 30, 1, 123456789, time.FixedZone("offset", 7200))
	for _, action := range []string{"added", "removed"} {
		event := JiraEvent{Type: "label_changed", ChangelogID: "10999", UpdatedAt: occurred, IssueID: "10042", IssueKey: "PROJ-123", IssueURL: "https://example.com/PROJ-123", ChangedLabel: "ready", LabelAction: action, Labels: []string{"ready"}}
		got := p.toNormalizedEvent(event)
		data, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		var fields struct {
			Source map[string]any `json:"source"`
		}
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		if fields.Source["event_id"] != "10999" {
			t.Errorf("event_id = %v", fields.Source["event_id"])
		}
		if fields.Source["occurred_at"] != occurred.UTC().Format(time.RFC3339Nano) {
			t.Errorf("occurred_at = %v", fields.Source["occurred_at"])
		}
	}
	// Legacy input carries no invented identity or timestamp.
	got := p.toNormalizedEvent(JiraEvent{Type: "label_changed", IssueID: "10042", IssueKey: "PROJ-123", ChangedLabel: "ready", LabelAction: "added"})
	data, _ := json.Marshal(got)
	if strings.Contains(string(data), `"event_id"`) || strings.Contains(string(data), `"occurred_at"`) {
		t.Fatalf("invented provenance: %s", data)
	}
}

func TestLabelNormalizedEventProvenanceBounds(t *testing.T) {
	p := &Poller{opts: Options{TargetRepo: "acme/platform"}}
	occurred := time.Date(2026, 12, 21, 12, 30, 1, 123000000, time.UTC)
	for _, tc := range []struct {
		name, changelogID, wantID string
		updatedAt                 time.Time
		wantAt                    string
	}{
		{"255 runes kept", strings.Repeat("界", 255), strings.Repeat("界", 255), occurred, "2026-12-21T12:30:01.123Z"},
		{"256 runes dropped", strings.Repeat("界", 256), "", occurred, "2026-12-21T12:30:01.123Z"},
		{"zero time omitted", "10999", "10999", time.Time{}, ""},
		{"both absent", "", "", time.Time{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := p.toNormalizedEvent(JiraEvent{Type: "label_changed", ChangelogID: tc.changelogID, UpdatedAt: tc.updatedAt, ChangeAuthor: jira.User{AccountID: "acct-1", DisplayName: "Dev"}, IssueID: "10042", IssueKey: "PROJ-123", IssueURL: "https://example.com/PROJ-123", ChangedLabel: "ready", LabelAction: "added", Labels: []string{"ready"}})
			if got.Source.EventID != tc.wantID {
				t.Errorf("event_id = %q, want %q", got.Source.EventID, tc.wantID)
			}
			if got.Source.OccurredAt != tc.wantAt {
				t.Errorf("occurred_at = %q, want %q", got.Source.OccurredAt, tc.wantAt)
			}
			if err := got.Validate(); err != nil {
				t.Errorf("Validate: %v", err)
			}
		})
	}
}
