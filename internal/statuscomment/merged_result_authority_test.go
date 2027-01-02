package statuscomment

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// The Jira merge branch rewrites a comment the notifier did not create
// (#9335), so which comment it may select is an authorization decision:
// tracker.Comment.Author is a display name on Jira, and any account can
// pick the same display name as the bot. The rewrite target must be
// authorized by stable account ID — original author and, when edited,
// last editor both the authenticated account — and a comment with no
// account ID must never be selected on the strength of a display name.
func TestPostCompletion_JiraDoesNotRewriteSameDisplayNameForeignComment(t *testing.T) {
	tc, fake, err := tracker.NewFakeJiraClientWithFake("https://jira.example.com")
	require.NoError(t, err)

	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n := New(tc, cfg, "PROJ", 42, "https://ci/run/42", "a1b2c3d4e5f6789", "run-42")
	n.now = fixedTime

	ctx := context.Background()
	require.NoError(t, n.PostStart(ctx, "Triaging issue"))
	require.NotEmpty(t, n.startCommentID, "start comment should have been posted")

	const foreignBody = "**Triage complete**\n\n- P1: parser drops unknown flags"
	plant := func(id string, author, editor jira.User, created, updated string) {
		adf, adfErr := jira.MarkdownToADF(foreignBody)
		require.NoError(t, adfErr)
		comment := jira.Comment{ID: id, Body: adf, Author: author, Created: created}
		if editor.AccountID != "" {
			comment.UpdateAuthor = editor
			comment.Updated = updated
		}
		fake.Comments["PROJ-42"] = append(fake.Comments["PROJ-42"], comment)
	}
	// plantEdited plants a comment whose UpdateAuthor is set even when it
	// resolved to no account ID (an anonymized editor), for the cases the
	// editor-identity half of the gate must still catch.
	plantEdited := func(id string, author, editor jira.User, created, updated string) {
		adf, adfErr := jira.MarkdownToADF(foreignBody)
		require.NoError(t, adfErr)
		fake.Comments["PROJ-42"] = append(fake.Comments["PROJ-42"], jira.Comment{
			ID:           id,
			Body:         adf,
			Author:       author,
			UpdateAuthor: editor,
			Created:      created,
			Updated:      updated,
		})
	}
	// The bot's display name, but a different account.
	plant("901",
		jira.User{AccountID: "acct-mallory", DisplayName: "fullsend-bot"},
		jira.User{}, "", "")
	// The bot's display name, but no account ID at all: identity missing,
	// so no display-name fallback may select it.
	plant("902",
		jira.User{DisplayName: "fullsend-bot"},
		jira.User{}, "", "")
	// The bot's own account, but last edited by a foreign account.
	plant("903",
		jira.User{AccountID: "fake-bot-account-id", DisplayName: "fullsend-bot"},
		jira.User{AccountID: "acct-mallory", DisplayName: "Mallory"},
		"2026-08-06T00:00:00.000+0000", "2026-08-06T00:01:00.000+0000")
	// The bot's own account, edited by an anonymized editor whose
	// UpdateAuthor resolved to no account ID while the timestamps
	// confirm the edit: "cannot confirm the edit" must not read as
	// "unedited", or the comment is rewritten on the author axis alone.
	plantEdited("905",
		jira.User{AccountID: "fake-bot-account-id", DisplayName: "fullsend-bot"},
		jira.User{DisplayName: "Anonymized Editor"},
		"2026-08-06T00:00:00.000+0000", "2026-08-06T00:02:00.000+0000")
	// The bot's own account, with a foreign account named as UpdateAuthor
	// but timestamps that do not confirm the edit (Updated == Created):
	// the named foreign editor is proof of a foreign edit for
	// authorization purposes even without the timestamp confirmation.
	plantEdited("906",
		jira.User{AccountID: "fake-bot-account-id", DisplayName: "fullsend-bot"},
		jira.User{AccountID: "acct-mallory", DisplayName: "Mallory"},
		"2026-08-06T00:00:00.000+0000", "2026-08-06T00:00:00.000+0000")

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	startID := n.startCommentID
	require.NotEmpty(t, startID, "start comment should have been posted")
	require.NoError(t, n.PostCompletion(ctx, "Triaging issue", "success"))

	comments, err := fake.ListComments(ctx, "PROJ-42")
	require.NoError(t, err)
	// Each planted comment is pinned present, the way the file's second
	// test pins its foreign comment: an absent plant must fail here, not
	// pass silently because the loop found nothing to assert on.
	for _, id := range []string{"901", "902", "903", "905", "906"} {
		var planted *jira.Comment
		for i, c := range comments {
			if c.ID == id {
				planted = &comments[i]
			}
		}
		require.NotNil(t, planted, "planted comment %s must still be present after the merge", id)
		assert.Equal(t, foreignBody, jira.ADFToMarkdown(planted.Body),
			"comment %s (not the authenticated account's) must not be rewritten", id)
		isStatus, statusErr := tc.IsStatusComment(ctx, "PROJ", 42, id)
		require.NoError(t, statusErr)
		assert.False(t, isStatus,
			"comment %s must not be tagged as this run's status comment", id)
	}

	// The run still reaches a terminal state — on a comment the
	// authenticated account authored, never on a foreign one — and the
	// separate-completion rule deletes its start comment, matching the
	// GitHub leg's delete pin: no comment of this run keeps a
	// non-terminal marker.
	for _, c := range comments {
		assert.NotEqual(t, startID, c.ID,
			"the start comment must be deleted after the separate completion")
	}
	var terminalIDs []string
	for _, c := range comments {
		if c.Author.AccountID != "fake-bot-account-id" {
			continue
		}
		if body := jira.ADFToMarkdown(c.Body); strings.Contains(body, "Finished Triaging issue") {
			terminalIDs = append(terminalIDs, c.ID)
		}
	}
	require.NotEmpty(t, terminalIDs, "the run's terminal completion must be recorded on a bot-authored comment")
	for _, id := range terminalIDs {
		assert.NotContains(t, []string{"901", "902", "903", "905", "906"}, id,
			"the terminal status must not live on a foreign comment")
	}
}

// The identity gate fails closed when the tracker resolves no account ID
// without error: the timeline analysis takes its error path and the start
// comment — the bot's own — is finalized in place. Falling back to
// display-name comparison on an empty account ID would reopen the
// weakness the gate exists to close: any account can pick the bot's
// display name (#9335).
func TestPostCompletion_JiraFailsClosedOnEmptyAccountID(t *testing.T) {
	tc, fake, err := tracker.NewFakeJiraClientWithFake("https://jira.example.com")
	require.NoError(t, err)

	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n := New(tc, cfg, "PROJ", 42, "https://ci/run/42", "a1b2c3d4e5f6789", "run-42")
	n.now = fixedTime

	ctx := context.Background()
	require.NoError(t, n.PostStart(ctx, "Triaging issue"))
	require.NotEmpty(t, n.startCommentID, "start comment should have been posted")

	// The tracker's authenticated account resolves to no account ID (its
	// display name is set, its account ID is not), without an error.
	fake.Myself = jira.User{DisplayName: "fullsend-bot"}

	// A foreign comment carrying the bot's display name — the exact
	// comparison a display-name fallback would select.
	const foreignBody = "**Triage complete**\n\n- P1: parser drops unknown flags"
	adf, adfErr := jira.MarkdownToADF(foreignBody)
	require.NoError(t, adfErr)
	fake.Comments["PROJ-42"] = append(fake.Comments["PROJ-42"], jira.Comment{
		ID:     "904",
		Body:   adf,
		Author: jira.User{DisplayName: "fullsend-bot"},
	})

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(ctx, "Triaging issue", "success"))

	comments, err := fake.ListComments(ctx, "PROJ-42")
	require.NoError(t, err)
	var start, foreign *jira.Comment
	for i, c := range comments {
		switch c.ID {
		case n.startCommentID:
			start = &comments[i]
		case "904":
			foreign = &comments[i]
		}
	}
	require.NotNil(t, foreign, "the planted foreign comment must still be there")
	assert.Equal(t, foreignBody, jira.ADFToMarkdown(foreign.Body),
		"a display-name match must not select the foreign comment when the account ID resolves empty")
	require.NotNil(t, start, "the start comment must be kept and finalized in place")
	assert.Contains(t, jira.ADFToMarkdown(start.Body), "Finished Triaging issue",
		"the start comment is finalized in place when the identity gate fails closed")
}
