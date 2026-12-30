package input_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/harnessdispatch/input"
	"github.com/fullsend-ai/fullsend/internal/normevent"
	"github.com/fullsend-ai/fullsend/internal/triggermode"
)

func TestLoadGHAEvent_IssuesLabeled(t *testing.T) {
	raw := map[string]any{
		"action": "labeled",
		"issue": map[string]any{
			"number":   float64(42),
			"html_url": "https://github.com/o/r/issues/42",
			"user":     map[string]any{"login": "alice"},
			"labels":   []any{map[string]any{"name": "ready-for-ping"}},
		},
		"label":  map[string]any{"name": "ready-for-ping"},
		"sender": map[string]any{"login": "alice", "type": "User"},
	}
	path := writeEventFile(t, raw)

	client := forge.NewFakeClient()
	client.CollaboratorPermissions = map[string]string{"o/r/alice": "write"}

	ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  path,
		EventName:  "issues",
		Repository: "o/r",
		Forge:      client,
	})
	require.NoError(t, err)
	assert.Equal(t, normevent.EntityWorkItem, ev.Entity.Kind)
	assert.Equal(t, normevent.TransitionLabelChanged, ev.Transition.Kind)
	assert.Equal(t, normevent.RoleWrite, ev.Actor.Role)
}

func TestLoadGHAEvent_PROpened(t *testing.T) {
	raw := map[string]any{
		"action": "opened",
		"pull_request": map[string]any{
			"number":   float64(100),
			"html_url": "https://github.com/o/r/pull/100",
			"user":     map[string]any{"login": "alice"},
			"labels":   []any{},
			"head": map[string]any{
				"ref":  "feature",
				"sha":  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				"repo": map[string]any{"full_name": "o/r"},
			},
			"base": map[string]any{
				"ref":  "main",
				"repo": map[string]any{"full_name": "o/r"},
			},
		},
		"sender": map[string]any{"login": "alice", "type": "User"},
	}
	path := writeEventFile(t, raw)

	client := forge.NewFakeClient()
	client.CollaboratorPermissions = map[string]string{"o/r/alice": "write"}

	ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  path,
		EventName:  "pull_request_target",
		Repository: "o/r",
		Forge:      client,
	})
	require.NoError(t, err)
	assert.Equal(t, normevent.EntityChangeProposal, ev.Entity.Kind)
	assert.NotNil(t, ev.State.ChangeProposal)
}

func TestLoadGHAEvent_PROpenedByBot(t *testing.T) {
	raw := map[string]any{
		"action": "opened",
		"pull_request": map[string]any{
			"number":   float64(101),
			"html_url": "https://github.com/o/r/pull/101",
			"user":     map[string]any{"login": "myapp-coder[bot]"},
			"labels":   []any{},
			"head": map[string]any{
				"ref":  "agent/fix-thing",
				"sha":  "cccccccccccccccccccccccccccccccccccccccc",
				"repo": map[string]any{"full_name": "o/r"},
			},
			"base": map[string]any{
				"ref":  "main",
				"repo": map[string]any{"full_name": "o/r"},
			},
		},
		"sender": map[string]any{"login": "myapp-coder[bot]", "type": "Bot"},
	}
	path := writeEventFile(t, raw)

	client := forge.NewFakeClient()

	ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  path,
		EventName:  "pull_request_target",
		Repository: "o/r",
		Forge:      client,
	})
	require.NoError(t, err)
	assert.Equal(t, normevent.ActorBot, ev.Actor.Kind)
	assert.Equal(t, normevent.RoleNone, ev.Actor.Role)
}

func TestLoadGHAEvent_PRLabeled(t *testing.T) {
	raw := map[string]any{
		"action": "labeled",
		"pull_request": map[string]any{
			"number":   float64(100),
			"html_url": "https://github.com/o/r/pull/100",
			"user":     map[string]any{"login": "alice"},
			"labels":   []any{map[string]any{"name": "ready-for-pr-ping"}},
			"head": map[string]any{
				"ref":  "feature",
				"sha":  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				"repo": map[string]any{"full_name": "o/r"},
			},
			"base": map[string]any{
				"ref":  "main",
				"repo": map[string]any{"full_name": "o/r"},
			},
		},
		"label":  map[string]any{"name": "ready-for-pr-ping"},
		"sender": map[string]any{"login": "alice", "type": "User"},
	}
	path := writeEventFile(t, raw)

	client := forge.NewFakeClient()
	client.CollaboratorPermissions = map[string]string{"o/r/alice": "write"}

	ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  path,
		EventName:  "pull_request_target",
		Repository: "o/r",
		Forge:      client,
	})
	require.NoError(t, err)
	assert.Equal(t, normevent.TransitionLabelChanged, ev.Transition.Kind)
	assert.Equal(t, "ready-for-pr-ping", ev.Transition.Label.Name)
}

func TestLoadGHAEvent_IssueComment(t *testing.T) {
	raw := map[string]any{
		"action": "created",
		"issue": map[string]any{
			"number":       float64(42),
			"html_url":     "https://github.com/o/r/issues/42",
			"user":         map[string]any{"login": "alice"},
			"labels":       []any{},
			"pull_request": map[string]any{},
		},
		"comment": map[string]any{
			"body": "/fs-fix please repair",
		},
		"sender": map[string]any{"login": "alice", "type": "User"},
	}
	path := writeEventFile(t, raw)

	client := forge.NewFakeClient()
	client.CollaboratorPermissions = map[string]string{"o/r/alice": "write"}
	client.PullRequestInfos = map[string]forge.PullRequestInfo{
		"o/r/42": {
			Number:   42,
			HTMLURL:  "https://github.com/o/r/pull/42",
			HeadRepo: "o/r",
			BaseRepo: "o/r",
			HeadRef:  "feature",
			BaseRef:  "main",
			HeadSHA:  "abc",
			AuthorID: "bot",
		},
	}

	ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  path,
		EventName:  "issue_comment",
		Repository: "o/r",
		Forge:      client,
	})
	require.NoError(t, err)
	assert.Equal(t, normevent.TransitionCommentAdded, ev.Transition.Kind)
	assert.Equal(t, "/fs-fix", ev.Transition.Comment.Command)
	assert.NotNil(t, ev.Entity.LinkedChangeProposal)
	assert.Equal(t, 42, ev.Entity.LinkedChangeProposal.ID)
	assert.Equal(t, "https://github.com/o/r/pull/42", ev.Entity.LinkedChangeProposal.URL)
	assert.NotNil(t, ev.State.ChangeProposal)
}

func TestLoadGHAEvent_IssueCommentEditedAndDeleted(t *testing.T) {
	client := forge.NewFakeClient()
	client.CollaboratorPermissions = map[string]string{"o/r/alice": "write"}
	issue := map[string]any{
		"number":   float64(42),
		"html_url": "https://github.com/o/r/issues/42",
		"user":     map[string]any{"login": "alice"},
		"labels":   []any{},
	}

	for action, want := range map[string]normevent.TransitionKind{
		"edited":  normevent.TransitionCommentEdited,
		"deleted": normevent.TransitionCommentDeleted,
	} {
		raw := map[string]any{
			"action":  action,
			"issue":   issue,
			"comment": map[string]any{"body": "updated text"},
			"sender":  map[string]any{"login": "alice", "type": "User"},
		}
		ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
			EventPath:  writeEventFile(t, raw),
			EventName:  "issue_comment",
			Repository: "o/r",
			Forge:      client,
		})
		require.NoError(t, err, action)
		assert.Equal(t, want, ev.Transition.Kind, action)
	}
}

func TestLoadGHAEvent_GhostForkFailsClosed(t *testing.T) {
	raw := map[string]any{
		"action": "opened",
		"pull_request": map[string]any{
			"number":   float64(100),
			"html_url": "https://github.com/o/r/pull/100",
			"user":     map[string]any{"login": "alice"},
			"labels":   []any{},
			"head": map[string]any{
				"ref": "feature",
				"sha": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			},
			"base": map[string]any{
				"ref":  "main",
				"repo": map[string]any{"full_name": "o/r"},
			},
		},
		"sender": map[string]any{"login": "alice", "type": "User"},
	}
	path := writeEventFile(t, raw)

	client := forge.NewFakeClient()
	client.CollaboratorPermissions = map[string]string{"o/r/alice": "write"}

	ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  path,
		EventName:  "pull_request_target",
		Repository: "o/r",
		Forge:      client,
	})
	require.NoError(t, err)
	require.NotNil(t, ev.State.ChangeProposal)
	assert.True(t, ev.State.ChangeProposal.IsFork)
}

func TestLoadGHAEvent_UnsupportedEvent(t *testing.T) {
	path := writeEventFile(t, map[string]any{"action": "published"})
	_, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  path,
		EventName:  "release",
		Repository: "o/r",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported github event")
}

func TestLoadGHAEvent_MissingEventPath(t *testing.T) {
	t.Setenv("GITHUB_EVENT_PATH", "")
	_, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  "",
		Repository: "o/r",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "GITHUB_EVENT_PATH")
}

func TestLoadGHAEvent_LabeledMissingLabel(t *testing.T) {
	raw := map[string]any{
		"action": "labeled",
		"issue": map[string]any{
			"number":   float64(1),
			"html_url": "https://github.com/o/r/issues/1",
			"user":     map[string]any{"login": "alice"},
			"labels":   []any{},
		},
		"sender": map[string]any{"login": "alice", "type": "User"},
	}
	path := writeEventFile(t, raw)
	_, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  path,
		EventName:  "issues",
		Repository: "o/r",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing label")
}

func TestLoadGHAEvent_PRSynchronizeAndClose(t *testing.T) {
	client := forge.NewFakeClient()
	client.CollaboratorPermissions = map[string]string{"o/r/alice": "write"}
	prBase := map[string]any{
		"number":   float64(100),
		"html_url": "https://github.com/o/r/pull/100",
		"user":     map[string]any{"login": "alice"},
		"labels":   []any{},
		"head": map[string]any{
			"ref":  "feature",
			"sha":  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			"repo": map[string]any{"full_name": "o/r"},
		},
		"base": map[string]any{
			"ref":  "main",
			"repo": map[string]any{"full_name": "o/r"},
		},
	}

	syncRaw := map[string]any{
		"action":       "synchronize",
		"pull_request": prBase,
		"sender":       map[string]any{"login": "alice", "type": "User"},
	}
	ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  writeEventFile(t, syncRaw),
		EventName:  "pull_request_target",
		Repository: "o/r",
		Forge:      client,
	})
	require.NoError(t, err)
	assert.Equal(t, normevent.TransitionSynchronized, ev.Transition.Kind)

	merged := copyMap(prBase)
	merged["merged"] = true
	mergedRaw := map[string]any{
		"action":       "closed",
		"pull_request": merged,
		"sender":       map[string]any{"login": "alice", "type": "User"},
	}
	ev, err = input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  writeEventFile(t, mergedRaw),
		EventName:  "pull_request_target",
		Repository: "o/r",
		Forge:      client,
	})
	require.NoError(t, err)
	assert.Equal(t, normevent.TransitionMerged, ev.Transition.Kind)

	unmerged := copyMap(prBase)
	unmerged["merged"] = false
	unmergedRaw := map[string]any{
		"action":       "closed",
		"pull_request": unmerged,
		"sender":       map[string]any{"login": "alice", "type": "User"},
	}
	ev, err = input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  writeEventFile(t, unmergedRaw),
		EventName:  "pull_request_target",
		Repository: "o/r",
		Forge:      client,
	})
	require.NoError(t, err)
	assert.Equal(t, normevent.TransitionClosed, ev.Transition.Kind)

	editedRaw := map[string]any{
		"action":       "edited",
		"pull_request": prBase,
		"sender":       map[string]any{"login": "alice", "type": "User"},
	}
	ev, err = input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  writeEventFile(t, editedRaw),
		EventName:  "pull_request_target",
		Repository: "o/r",
		Forge:      client,
	})
	require.NoError(t, err)
	assert.Equal(t, normevent.TransitionEdited, ev.Transition.Kind)
}

func TestLoadGHAEvent_IssuesReopenedAndEdited(t *testing.T) {
	client := forge.NewFakeClient()
	client.CollaboratorPermissions = map[string]string{"o/r/alice": "write"}
	issue := map[string]any{
		"number":   float64(7),
		"html_url": "https://github.com/o/r/issues/7",
		"user":     map[string]any{"login": "alice"},
		"labels":   []any{},
	}

	reopened := map[string]any{
		"action": "reopened",
		"issue":  issue,
		"sender": map[string]any{"login": "alice", "type": "User"},
	}
	ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  writeEventFile(t, reopened),
		EventName:  "issues",
		Repository: "o/r",
		Forge:      client,
	})
	require.NoError(t, err)
	assert.Equal(t, normevent.TransitionReopened, ev.Transition.Kind)

	edited := map[string]any{
		"action": "edited",
		"issue":  issue,
		"sender": map[string]any{"login": "alice", "type": "User"},
	}
	ev, err = input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  writeEventFile(t, edited),
		EventName:  "issues",
		Repository: "o/r",
		Forge:      client,
	})
	require.NoError(t, err)
	assert.Equal(t, normevent.TransitionEdited, ev.Transition.Kind)

	unlabeled := map[string]any{
		"action": "unlabeled",
		"issue":  issue,
		"label":  map[string]any{"name": "ready-for-ping"},
		"sender": map[string]any{"login": "alice", "type": "User"},
	}
	ev, err = input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  writeEventFile(t, unlabeled),
		EventName:  "issues",
		Repository: "o/r",
		Forge:      client,
	})
	require.NoError(t, err)
	assert.Equal(t, normevent.TransitionLabelChanged, ev.Transition.Kind)
	assert.Equal(t, "removed", ev.Transition.Label.Action)
}

func TestLoadGHAEvent_IssueCommentFallbackURLAndLongBody(t *testing.T) {
	longBody := "note\n" + strings.Repeat("y", 5000)
	raw := map[string]any{
		"action": "created",
		"issue": map[string]any{
			"number":       float64(42),
			"html_url":     "https://github.com/o/r/pull/42",
			"user":         map[string]any{"login": "alice"},
			"labels":       []any{},
			"pull_request": map[string]any{},
		},
		"comment": map[string]any{
			"body": longBody,
		},
		"sender": map[string]any{"login": "alice", "type": "User"},
	}
	path := writeEventFile(t, raw)

	client := forge.NewFakeClient()
	client.CollaboratorPermissions = map[string]string{"o/r/alice": "write"}

	ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  path,
		EventName:  "issue_comment",
		Repository: "o/r",
		Forge:      client,
	})
	require.NoError(t, err)
	assert.Equal(t, "https://github.com/o/r/pull/42", ev.Entity.LinkedChangeProposal.URL)
	assert.Equal(t, "note", ev.Transition.Comment.Command)
	assert.Len(t, []rune(ev.Transition.Comment.Body), 4096)
}

func TestLoadGHAEvent_IssueCommentGHESPullURL(t *testing.T) {
	raw := map[string]any{
		"action": "created",
		"issue": map[string]any{
			"number":       float64(42),
			"html_url":     "https://ghe.example.com/o/r/issues/42",
			"user":         map[string]any{"login": "alice"},
			"labels":       []any{},
			"pull_request": map[string]any{},
		},
		"comment": map[string]any{"body": "note"},
		"sender":  map[string]any{"login": "alice", "type": "User"},
	}
	path := writeEventFile(t, raw)

	ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  path,
		EventName:  "issue_comment",
		Repository: "o/r",
	})
	require.NoError(t, err)
	assert.Equal(t, "https://ghe.example.com/o/r/pull/42", ev.Entity.LinkedChangeProposal.URL)
}

func TestLoadGHAEvent_MissingNestedFields(t *testing.T) {
	path := writeEventFile(t, map[string]any{"action": "opened", "sender": map[string]any{"login": "a", "type": "User"}})
	_, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  path,
		EventName:  "issues",
		Repository: "o/r",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing issue")

	prPath := writeEventFile(t, map[string]any{"action": "opened", "sender": map[string]any{"login": "a", "type": "User"}})
	_, err = input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  prPath,
		EventName:  "pull_request_target",
		Repository: "o/r",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing pull_request")
}

func TestLoadGHAEvent_PRReviewSubmitted(t *testing.T) {
	raw := map[string]any{
		"action": "submitted",
		"review": map[string]any{
			"user":  map[string]any{"login": "alice", "type": "User"},
			"state": "APPROVED",
			"body":  "looks good",
		},
		"pull_request": map[string]any{
			"number":   float64(99),
			"html_url": "https://github.com/o/r/pull/99",
			"user":     map[string]any{"login": "bob"},
			"labels":   []any{},
			"head": map[string]any{
				"ref":  "feature",
				"sha":  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				"repo": map[string]any{"full_name": "o/r"},
			},
			"base": map[string]any{
				"ref":  "main",
				"repo": map[string]any{"full_name": "o/r"},
			},
		},
		"sender": map[string]any{"login": "alice", "type": "User"},
	}
	path := writeEventFile(t, raw)

	client := forge.NewFakeClient()
	client.CollaboratorPermissions = map[string]string{"o/r/alice": "write"}

	ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  path,
		EventName:  "pull_request_review",
		Repository: "o/r",
		Forge:      client,
	})
	require.NoError(t, err)
	assert.Equal(t, normevent.EntityChangeProposal, ev.Entity.Kind)
	assert.Equal(t, normevent.TransitionReviewSubmitted, ev.Transition.Kind)
	require.NotNil(t, ev.Transition.Review)
	assert.Equal(t, "approved", ev.Transition.Review.State)
	assert.Equal(t, "alice", ev.Transition.Review.ReviewerID)
	assert.Equal(t, normevent.RoleWrite, ev.Actor.Role)
}

func TestLoadGHAEvent_IssuesClosed(t *testing.T) {
	raw := map[string]any{
		"action": "closed",
		"issue": map[string]any{
			"number":   float64(42),
			"html_url": "https://github.com/o/r/issues/42",
			"user":     map[string]any{"login": "alice"},
			"labels":   []any{},
		},
		"sender": map[string]any{"login": "alice", "type": "User"},
	}
	path := writeEventFile(t, raw)

	client := forge.NewFakeClient()
	client.CollaboratorPermissions = map[string]string{"o/r/alice": "write"}

	ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  path,
		EventName:  "issues",
		Repository: "o/r",
		Forge:      client,
	})
	require.NoError(t, err)
	assert.Equal(t, normevent.TransitionClosed, ev.Transition.Kind)
}

// TestLoadGHAEvent_IssueCommentAssignee covers actor.is_entity_assignee on
// an issue comment: the assignee (matched case-insensitively) yields true,
// another write-role user yields false, and an unassigned issue yields false.
func TestLoadGHAEvent_IssueCommentAssignee(t *testing.T) {
	issueComment := func(assignees []any, sender string) map[string]any {
		return map[string]any{
			"action": "created",
			"issue": map[string]any{
				"number":    float64(42),
				"html_url":  "https://github.com/o/r/issues/42",
				"user":      map[string]any{"login": "pm"},
				"labels":    []any{},
				"assignees": assignees,
			},
			"comment": map[string]any{"body": "/fs-code"},
			"sender":  map[string]any{"login": sender, "type": "User"},
		}
	}
	assigned := []any{
		map[string]any{"login": "someone-else"},
		map[string]any{"login": "Dev"},
	}

	tests := []struct {
		name         string
		raw          map[string]any
		wantAuthor   bool
		wantAssignee bool
	}{
		{"assignee comments", issueComment(assigned, "dev"), false, true},
		{"other write user comments", issueComment(assigned, "carol"), false, false},
		{"unassigned issue", issueComment([]any{}, "dev"), false, false},
		{"null assignees field", issueComment(nil, "dev"), false, false},
		{"author is not assignee", issueComment(assigned, "pm"), true, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := forge.NewFakeClient()
			client.CollaboratorPermissions = map[string]string{
				"o/r/dev":   "write",
				"o/r/carol": "write",
				"o/r/pm":    "write",
			}
			ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
				EventPath:  writeEventFile(t, tc.raw),
				EventName:  "issue_comment",
				Repository: "o/r",
				Forge:      client,
			})
			require.NoError(t, err)
			assert.Equal(t, normevent.RoleWrite, ev.Actor.Role)
			assert.Equal(t, tc.wantAuthor, ev.Actor.IsEntityAuthor)
			assert.Equal(t, tc.wantAssignee, ev.Actor.IsEntityAssignee)
		})
	}
}

// TestLoadGHAEvent_IssuesLegacySingleAssignee covers the legacy single
// assignee field when the payload carries no assignees array.
func TestLoadGHAEvent_IssuesLegacySingleAssignee(t *testing.T) {
	raw := map[string]any{
		"action": "labeled",
		"issue": map[string]any{
			"number":   float64(42),
			"html_url": "https://github.com/o/r/issues/42",
			"user":     map[string]any{"login": "pm"},
			"labels":   []any{map[string]any{"name": "ready-to-code"}},
			"assignee": map[string]any{"login": "dev"},
		},
		"label":  map[string]any{"name": "ready-to-code"},
		"sender": map[string]any{"login": "dev", "type": "User"},
	}
	ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  writeEventFile(t, raw),
		EventName:  "issues",
		Repository: "o/r",
		Forge:      forge.NewFakeClient(),
	})
	require.NoError(t, err)
	assert.True(t, ev.Actor.IsEntityAssignee)
	assert.False(t, ev.Actor.IsEntityAuthor)
}

// TestLoadGHAEvent_EmptyAssigneesIgnoresLegacyField checks that an explicit
// empty assignees array wins over a stale legacy assignee field.
func TestLoadGHAEvent_EmptyAssigneesIgnoresLegacyField(t *testing.T) {
	raw := map[string]any{
		"action": "labeled",
		"issue": map[string]any{
			"number":    float64(42),
			"html_url":  "https://github.com/o/r/issues/42",
			"user":      map[string]any{"login": "pm"},
			"labels":    []any{map[string]any{"name": "ready-to-code"}},
			"assignees": []any{},
			"assignee":  map[string]any{"login": "dev"},
		},
		"label":  map[string]any{"name": "ready-to-code"},
		"sender": map[string]any{"login": "dev", "type": "User"},
	}
	ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath:  writeEventFile(t, raw),
		EventName:  "issues",
		Repository: "o/r",
		Forge:      forge.NewFakeClient(),
	})
	require.NoError(t, err)
	assert.False(t, ev.Actor.IsEntityAssignee)
}

// TestLoadGHAEvent_PRAssignee covers pull request events: an assignee who
// acts on the PR yields true, while a requested reviewer who submits a
// review yields false because reviewers are not assignees.
func TestLoadGHAEvent_PRAssignee(t *testing.T) {
	pr := func() map[string]any {
		return map[string]any{
			"number":              float64(99),
			"html_url":            "https://github.com/o/r/pull/99",
			"user":                map[string]any{"login": "bob"},
			"labels":              []any{},
			"assignees":           []any{map[string]any{"login": "dev"}},
			"requested_reviewers": []any{map[string]any{"login": "rev"}},
			"head": map[string]any{
				"ref":  "feature",
				"sha":  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				"repo": map[string]any{"full_name": "o/r"},
			},
			"base": map[string]any{
				"ref":  "main",
				"repo": map[string]any{"full_name": "o/r"},
			},
		}
	}
	review := func(login string) map[string]any {
		return map[string]any{
			"action":       "submitted",
			"review":       map[string]any{"user": map[string]any{"login": login, "type": "User"}, "state": "COMMENTED"},
			"pull_request": pr(),
			"sender":       map[string]any{"login": login, "type": "User"},
		}
	}
	load := func(t *testing.T, raw map[string]any, eventName string) *normevent.Event {
		t.Helper()
		ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
			EventPath:  writeEventFile(t, raw),
			EventName:  eventName,
			Repository: "o/r",
			Forge:      forge.NewFakeClient(),
		})
		require.NoError(t, err)
		return ev
	}

	t.Run("reviewer comments", func(t *testing.T) {
		ev := load(t, review("rev"), "pull_request_review")
		assert.False(t, ev.Actor.IsEntityAssignee)
	})
	t.Run("assignee reviews", func(t *testing.T) {
		ev := load(t, review("dev"), "pull_request_review")
		assert.True(t, ev.Actor.IsEntityAssignee)
	})
	t.Run("assignee labels PR", func(t *testing.T) {
		raw := map[string]any{
			"action":       "labeled",
			"pull_request": pr(),
			"label":        map[string]any{"name": "x"},
			"sender":       map[string]any{"login": "DEV", "type": "User"},
		}
		ev := load(t, raw, "pull_request_target")
		assert.True(t, ev.Actor.IsEntityAssignee)
	})
}

// TestLoadGHAEvent_PullRequestMatchesPullRequestTarget pins that the same
// payload delivered as pull_request (the per-repo shim's same-repo trigger)
// or pull_request_target (older shims) normalizes identically, except that
// source.raw_type keeps the exact GitHub Actions event name.
func TestLoadGHAEvent_PullRequestMatchesPullRequestTarget(t *testing.T) {
	pr := func(author string, merged bool, labels ...string) map[string]any {
		labelList := []any{}
		for _, l := range labels {
			labelList = append(labelList, map[string]any{"name": l})
		}
		return map[string]any{
			"number":    float64(100),
			"html_url":  "https://github.com/o/r/pull/100",
			"user":      map[string]any{"login": author},
			"labels":    labelList,
			"merged":    merged,
			"assignees": []any{map[string]any{"login": "alice"}},
			"head": map[string]any{
				"ref":  "feature",
				"sha":  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				"repo": map[string]any{"full_name": "o/r"},
			},
			"base": map[string]any{
				"ref":  "main",
				"repo": map[string]any{"full_name": "o/r"},
			},
		}
	}
	human := map[string]any{"login": "alice", "type": "User"}
	bot := map[string]any{"login": "myapp-coder[bot]", "type": "Bot"}

	payloads := map[string]map[string]any{
		"opened":            {"action": "opened", "pull_request": pr("alice", false), "sender": human},
		"opened by bot":     {"action": "opened", "pull_request": pr("myapp-coder[bot]", false), "sender": bot},
		"synchronize":       {"action": "synchronize", "pull_request": pr("alice", false), "sender": human},
		"edited":            {"action": "edited", "pull_request": pr("alice", false), "sender": human},
		"closed (merged)":   {"action": "closed", "pull_request": pr("alice", true), "sender": human},
		"closed (unmerged)": {"action": "closed", "pull_request": pr("alice", false), "sender": human},
		"labeled": {
			"action": "labeled", "pull_request": pr("alice", false, "ready-for-review"),
			"label": map[string]any{"name": "ready-for-review"}, "sender": human,
		},
	}

	load := func(t *testing.T, raw map[string]any, eventName string) *normevent.Event {
		t.Helper()
		client := forge.NewFakeClient()
		client.CollaboratorPermissions = map[string]string{"o/r/alice": "write"}
		ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
			EventPath:  writeEventFile(t, raw),
			EventName:  eventName,
			Repository: "o/r",
			Forge:      client,
		})
		require.NoError(t, err)
		return ev
	}

	for name, raw := range payloads {
		t.Run(name, func(t *testing.T) {
			target := load(t, raw, "pull_request_target")
			plain := load(t, raw, "pull_request")

			assert.Equal(t, "pull_request_target", target.Source.RawType)
			assert.Equal(t, "pull_request", plain.Source.RawType, "raw_type is the exact event name, never normalized")

			plain.Source.RawType = target.Source.RawType
			assert.Equal(t, target, plain)
		})
	}
}

func copyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func writeEventFile(t *testing.T, raw map[string]any) string {
	t.Helper()
	data, err := json.Marshal(raw)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "event.json")
	require.NoError(t, os.WriteFile(path, data, 0o644))
	return path
}

// Preserve the v1 human default for CEL, but never use it as evidence
// that an automatic event satisfies a human-only mode.
func TestLoadGHAEvent_UnclassifiedActorKind(t *testing.T) {
	for name, sender := range map[string]map[string]any{
		"missing type": {"login": "alice"},
		"unknown type": {"login": "alice", "type": "Mannequin"},
	} {
		t.Run(name, func(t *testing.T) {
			raw := map[string]any{
				"action": "opened",
				"pull_request": map[string]any{
					"number":   float64(102),
					"html_url": "https://github.com/o/r/pull/102",
					"user":     map[string]any{"login": "alice"},
					"labels":   []any{},
					"head": map[string]any{
						"ref":  "feature",
						"sha":  "dddddddddddddddddddddddddddddddddddddddd",
						"repo": map[string]any{"full_name": "fork/r"},
					},
					"base": map[string]any{
						"ref":  "main",
						"repo": map[string]any{"full_name": "o/r"},
					},
				},
				"sender": sender,
			}
			ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
				EventPath:  writeEventFile(t, raw),
				EventName:  "pull_request_target",
				Repository: "o/r",
				Forge:      forge.NewFakeClient(),
			})
			require.NoError(t, err)
			assert.Equal(t, normevent.ActorHuman, ev.Actor.Kind)
			eventMap, err := ev.ToMap()
			require.NoError(t, err)
			assert.Equal(t, "human", eventMap["actor"].(map[string]any)["kind"])
			assert.NotContains(t, eventMap, "TriggerActor")

			humanOnly := triggermode.Modes{Manual: true, Human: true, Bot: false}
			botOnly := triggermode.Modes{Manual: true, Human: false, Bot: true}
			both := triggermode.Modes{Manual: true, Human: true, Bot: true}
			assert.False(t, triggermode.Decide("review", humanOnly, ev).Allow)
			assert.False(t, triggermode.Decide("review", botOnly, ev).Allow)
			assert.True(t, triggermode.Decide("review", both, ev).Allow)
		})
	}
}

func TestLoadGHAEvent_ForkRunActor(t *testing.T) {
	for _, tc := range []struct {
		name, head, action, readyBy string
		human, bot                  bool
	}{
		{"inferred sync does not prove who pushed", "fork/r", "synchronize", "", false, false},
		{"run does not confirm the opener", "fork/r", "opened", "", false, false},
		{"missing ready event actor", "fork/r", "ready_for_review", "", false, false},
		{"ready event confirms the bot", "fork/r", "ready_for_review", "Robot", false, true},
		{"run does not confirm the closer", "fork/r", "closed", "", false, false},
		{"same-repo PR uses its sender", "o/r", "synchronize", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := map[string]any{
				"action":              tc.action,
				"ready_for_review_by": tc.readyBy,
				"sender":              map[string]any{"login": "alice", "type": "User"},
				"workflow_run": map[string]any{
					"actor":            map[string]any{"login": "robot", "type": "Bot"},
					"triggering_actor": map[string]any{"login": "maintainer", "type": "User"},
				},
				"pull_request": map[string]any{
					"number": 7, "html_url": "https://github.com/o/r/pull/7",
					"user": map[string]any{"login": "alice"},
					"base": map[string]any{"repo": map[string]any{"full_name": "o/r"}},
					"head": map[string]any{"repo": map[string]any{"full_name": tc.head}},
				},
			}
			ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
				EventPath: writeEventFile(t, raw), EventName: "pull_request", Repository: "o/r",
			})
			require.NoError(t, err)
			assert.Equal(t, "alice", ev.Actor.ID)
			assert.Equal(t, tc.human, triggermode.Decide("review", triggermode.Modes{Human: true}, ev).Allow)
			assert.Equal(t, tc.bot, triggermode.Decide("review", triggermode.Modes{Bot: true}, ev).Allow)
			assert.True(t, triggermode.Decide("review", triggermode.Modes{Human: true, Bot: true}, ev).Allow)
		})
	}
}

func TestLoadGHAEvent_CommentTriggerActor(t *testing.T) {
	for _, tc := range []struct {
		name, login, accountType string
		human, bot               bool
	}{
		{"missing type", "alice", "", false, false},
		{"unknown type", "alice", "Mannequin", false, false},
		{"missing login", "", "User", false, false},
		{"human", "alice", "User", true, false},
		{"bot", "robot", "Bot", false, true},
		{"bot login", "robot[bot]", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := map[string]any{
				"action":  "created",
				"issue":   map[string]any{"number": 1, "html_url": "https://github.com/o/r/issues/1"},
				"comment": map[string]any{"body": "please check the logs"},
				"sender":  map[string]any{"login": tc.login, "type": tc.accountType},
			}
			ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
				EventPath: writeEventFile(t, raw), EventName: "issue_comment", Repository: "o/r", GitHubActor: "fallback",
			})
			require.NoError(t, err)
			assert.Equal(t, tc.human, triggermode.Decide("lint", triggermode.Modes{Human: true}, ev).Allow)
			assert.Equal(t, tc.bot, triggermode.Decide("lint", triggermode.Modes{Bot: true}, ev).Allow)
			assert.True(t, triggermode.Decide("lint", triggermode.Modes{Human: true, Bot: true}, ev).Allow)
		})
	}
}

func TestLoadGHAEvent_UserSenderIsHuman(t *testing.T) {
	raw := map[string]any{
		"action":     "opened",
		"issue":      map[string]any{"number": float64(5), "html_url": "https://github.com/o/r/issues/5", "user": map[string]any{"login": "alice"}, "labels": []any{}},
		"sender":     map[string]any{"login": "alice", "type": "User"},
		"repository": map[string]any{"full_name": "o/r"},
	}
	ev, err := input.LoadGHAEvent(context.Background(), input.GHAEventOptions{
		EventPath: writeEventFile(t, raw), EventName: "issues", Repository: "o/r", Forge: forge.NewFakeClient(),
	})
	require.NoError(t, err)
	assert.Equal(t, normevent.ActorHuman, ev.Actor.Kind)
}
