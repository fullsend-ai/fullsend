package jirapoll

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"strings"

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

// commandTooLongComment is the Jira comment posted when a /fs-* command is
// too long to dispatch to the GitLab target. It does not echo the command
// text: the body is attacker-controlled, and the commenter already has it.
func commandTooLongComment(ref string) string {
	return "This /fs-* command was not run: it is too long to dispatch. " +
		"The longest command that can be dispatched is about 3,000 characters " +
		"(fewer when the text contains many <, >, or & characters). " +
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
// command was refused by the GitLab dispatch transport budget and not run
// (#10345). Without it the refusal leaves only a WARNING in the poll job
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
	if _, err := p.client.CreateComment(ctx, issueKey, commandTooLongComment(ref)); err != nil {
		log.Printf("WARNING: could not post the command-too-long reply on %s: %v", issueKey, err)
	}
}
