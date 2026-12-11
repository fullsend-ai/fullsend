package jirapoll

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"strings"
	"unicode/utf8"

	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// commandTooLongRefPrefix starts the reference that identifies the
// poller's "command too long" comment. The rest of the reference is
// derived from the issue key and the source comment's ID, which stay the
// same when a later cycle re-detects the same comment, so each refused
// command gets one reply. It is plain visible text because a Jira comment
// has no hidden markup that survives the Markdown-to-ADF conversion.
const commandTooLongRefPrefix = "fullsend-ref: command-too-long-"

// commandTooLongRef returns the reference for a refused command comment. It
// is keyed on the issue and comment identity, not the dispatch payload: the
// payload carries mutable state (labels, actor role, assignee flag) that
// would change the reference for the same comment, and two separate
// identical commands share a payload but not a comment ID. A record with no
// comment ID falls back to the payload, which is the best identity left.
func commandTooLongRef(issueKey string, record DispatchRecord) string {
	var sum [32]byte
	if record.SourceCommentID != "" {
		sum = sha256.Sum256([]byte("comment\x00" + issueKey + "\x00" + record.SourceCommentID))
	} else {
		sum = sha256.Sum256(append([]byte("payload\x00"), record.EventPayload...))
	}
	return commandTooLongRefPrefix + hex.EncodeToString(sum[:6])
}

// githubCommandLimit is the longest /fs-* command comment, in code points,
// that the poller dispatches to a GitHub target. It is the cap the
// normalized-event schema puts on comment.body, and the same limit fullsend
// dispatch applies to a command posted on GitHub: the event reaches the
// agent's job holding the text up to three times in one environment
// variable, which Linux limits to 128 KiB.
const githubCommandLimit = 4096

// commandOverGitHubLimit reports whether event is a /fs-* command comment
// too long to dispatch to a GitHub target. Such a command is refused with a
// reply, not cut and run on its first part: a cut instruction can lose the
// part that says what not to do (#10345). The GitLab target has its own
// refusal, at the dispatch transport budget.
func (p *Poller) commandOverGitHubLimit(event JiraEvent) bool {
	if p.opts.TargetForge == TargetForgeGitLab || event.Type != "comment_added" {
		return false
	}
	cmd, _ := extractCommand(event.CommentBody)
	return cmd != "" && utf8.RuneCountInString(event.CommentBody) > githubCommandLimit
}

// commandTooLongComment is the Jira comment posted when a /fs-* command is
// too long to dispatch. It does not echo the command text: the body is
// attacker-controlled, and the commenter already has it.
func (p *Poller) commandTooLongComment(ref string) string {
	limit := "The longest command that can be dispatched is about 3,000 characters " +
		"(fewer when the text contains many <, >, or & characters). "
	if p.opts.TargetForge != TargetForgeGitLab {
		limit = "The longest command that can be dispatched is 4,096 characters. "
	}
	return "This /fs-* command was not run: it is too long to dispatch. " +
		limit +
		"Nothing was shortened or partly run. Post a shorter command to try again.\n\n" +
		ref
}

// isCommandPayload reports whether a dispatch record's event payload embeds
// a normalized comment event carrying a /fs-* command. A payload that does
// not parse is not.
func isCommandPayload(payload json.RawMessage) bool {
	var p struct {
		Event normevent.Event `json:"_normalized_event"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return false
	}
	c := p.Event.Transition.Comment
	return c != nil && c.Command != ""
}

// replyCommandRefused tells the commenter on issueKey that their /fs-*
// command was refused and not run (#10345): by the GitLab dispatch
// transport budget, or for a GitHub target by commandOverGitHubLimit. Without it the refusal leaves only a WARNING in the poll job
// log. replied holds the references already handled this cycle, so a
// command matched by several agents gets one reply. A comment carrying the
// same reference from the poller's own account suppresses a repeat across
// cycles; a failed comments lookup skips the reply rather than risk a
// duplicate. Failures are logged and never fail the cycle, since the
// refusal stands whether or not the reply lands.
func (p *Poller) replyCommandRefused(ctx context.Context, issueKey string, record DispatchRecord, replied map[string]bool) {
	if !isCommandPayload(record.EventPayload) {
		return
	}
	ref := commandTooLongRef(issueKey, record)
	if replied[ref] {
		return
	}
	replied[ref] = true
	comments, err := p.client.ListComments(ctx, issueKey)
	if err != nil {
		log.Printf("WARNING: could not list comments on %s, skipping the command-too-long reply: %v", issueKey, err)
		return
	}
	for _, c := range comments {
		if p.selfAccountID != "" && userID(c.Author) == p.selfAccountID && strings.Contains(extractPlainText(c.Body), ref) {
			return
		}
	}
	if _, err := p.client.CreateComment(ctx, issueKey, p.commandTooLongComment(ref)); err != nil {
		log.Printf("WARNING: could not post the command-too-long reply on %s: %v", issueKey, err)
	}
}
