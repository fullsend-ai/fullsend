package poll

import (
	"context"
	"fmt"
	"log"
	"strings"
)

// commandTooLongMarkerPrefix identifies the poller's "command too long"
// note. The refused note's ID completes the marker, so each refused
// command gets exactly one reply even if its event is rediscovered.
const commandTooLongMarkerPrefix = "<!-- fullsend:command-too-long:"

// commandTooLongMarker returns the marker for the refused note noteID.
func commandTooLongMarker(noteID int) string {
	return fmt.Sprintf("%s%d -->", commandTooLongMarkerPrefix, noteID)
}

// commandTooLongNote is the note posted when a /fs-* command is too long
// to dispatch. It does not echo the command text: the body is
// attacker-controlled, and the commenter already has it.
func commandTooLongNote(noteID int) string {
	return commandTooLongMarker(noteID) + "\n" +
		"This `/fs-*` command was not run: it is too long to dispatch. " +
		"The longest command that can be dispatched is about 3,000 characters " +
		"(fewer when the text contains many `<`, `>`, or `&` characters). " +
		"Nothing was shortened or partly run. Post a shorter command to try again."
}

// noteCommandRefused tells the commenter that their /fs-* command was
// refused by the dispatch transport budget and not run (#10345). Without
// it the refusal leaves only a WARNING in the poll job log. Events that
// are not slash-command notes are ignored. The reply is posted once per
// refused note: a failed notes lookup skips it rather than risk a
// duplicate. Failures are logged and never fail the cycle, since the
// refusal stands whether or not the reply lands.
func (p *Poller) noteCommandRefused(ctx context.Context, owner, repo string, event RoutableEvent) {
	if !isSlashCommandEvent(event) || event.IID == 0 {
		return
	}
	isMR := strings.HasPrefix(event.Type, "mr_")
	ref := fmt.Sprintf("#%d", event.IID)
	var notes []Note
	var err error
	if isMR {
		ref = fmt.Sprintf("!%d", event.IID)
		notes, err = p.client.ListMergeRequestNotes(ctx, owner, repo, event.IID)
	} else {
		notes, err = p.client.ListIssueNotes(ctx, owner, repo, event.IID)
	}
	if err != nil {
		log.Printf("  ⚠ could not list notes on %s, skipping the command-too-long reply: %v", ref, err)
		return
	}
	marker := commandTooLongMarker(event.NoteID)
	for _, n := range notes {
		if n.Author.ID == p.botUserID && strings.Contains(n.Body, marker) {
			return
		}
	}
	body := commandTooLongNote(event.NoteID)
	if isMR {
		err = p.client.CreateMergeRequestNote(ctx, owner, repo, event.IID, body)
	} else {
		err = p.client.CreateIssueNote(ctx, owner, repo, event.IID, body)
	}
	if err != nil {
		log.Printf("  ⚠ could not post the command-too-long reply on %s: %v", ref, err)
	}
}
