package poll

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
)

// DefaultFixBotIterationCap is the bot-triggered fix iteration cap the
// shipped fix harness sets (ITERATION_CAP in the agents repository's
// harness/fix.yaml, which pre-fix.sh also defaults to).
const DefaultFixBotIterationCap = 5

// fixStage is the fix agent's stage name, as the router emits it.
const fixStage = "fix"

// fixAgentCommitAuthor is the commit author name the fix agent commits
// under. run-agent-job.sh counts MR commits with this author_name to
// compute FIX_ITERATION; fixBotCapReached counts the same commits. Keep the
// two counts in sync so the pre-dispatch check and the in-job check agree.
const fixAgentCommitAuthor = "fullsend-fix"

// fixCommitScanLimit is how many MR commits run-agent-job.sh reads when it
// counts fix-agent commits (5 pages of 100). Only the same leading commits
// are counted here so both counts agree on very long merge requests.
const fixCommitScanLimit = 500

// fixBudgetLabelPrefix is the per-MR automatic fix budget label
// (fullsend-fix-budget/N) that pre-fix.sh honors: a valid N lowers the bot
// cap for that merge request, and never raises it.
const fixBudgetLabelPrefix = "fullsend-fix-budget/"

// fixBudgetLabelPrefixCanonical is the ADR 0103 spelling of the same
// control. Readers accept both before writers switch, so a budget set with
// either name reaches this gate. BoundTransportLabels keeps the smallest
// valid budget across both spellings, not two copies of the same N.
const fixBudgetLabelPrefixCanonical = "fs:fix:budget/"

// fixCapReachedMarker identifies the poller's "bot fix cap reached" note,
// so the note is posted once per merge request rather than on every
// capped review.
const fixCapReachedMarker = "<!-- fullsend:fix-bot-cap-reached -->"

// fixBotCap returns the bot fix iteration cap from the poller options, or
// 0 when the pre-dispatch check is disabled.
func (p *Poller) fixBotCap() int {
	switch c := p.opts.FixBotIterationCap; {
	case c < 0:
		return 0
	case c == 0:
		return DefaultFixBotIterationCap
	default:
		return c
	}
}

// fixBudgetFromLabels returns the smallest valid budget label value lower
// than botCap, or 0 when no label applies. Both the legacy
// fullsend-fix-budget/N and the canonical fs:fix:budget/N spellings are
// read, and the smallest valid value wins across the two. It mirrors
// fix_budget_from_labels in the agents repository's fix-ops library: N
// must be a positive integer of at most 9 digits without leading zeros.
func fixBudgetFromLabels(labels []string, botCap int) int {
	best := 0
	for _, label := range labels {
		raw, ok := strings.CutPrefix(label, fixBudgetLabelPrefix)
		if !ok {
			raw, ok = strings.CutPrefix(label, fixBudgetLabelPrefixCanonical)
		}
		if !ok || raw == "" || len(raw) > 9 || raw[0] == '0' {
			continue
		}
		if strings.Trim(raw, "0123456789") != "" {
			continue
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n >= botCap {
			continue
		}
		if best == 0 || n < best {
			best = n
		}
	}
	return best
}

// countFixCommits counts the fix-agent commits among the first
// fixCommitScanLimit commits, the count run-agent-job.sh uses.
func countFixCommits(commits []Commit) int {
	if len(commits) > fixCommitScanLimit {
		commits = commits[:fixCommitScanLimit]
	}
	n := 0
	for _, c := range commits {
		if c.AuthorName == fixAgentCommitAuthor {
			n++
		}
	}
	return n
}

// fixBotCapReached reports whether a bot-triggered fix run for event would
// exceed the bot iteration cap, using the iteration the job would compute
// (previous fix-agent commits + 1) and the cap pre-fix.sh would apply,
// including a fullsend-fix-budget/N label. Human-triggered runs, which use
// the separate human cap, are never gated here. Any lookup failure returns
// false so the pipeline is dispatched and the in-job check decides.
func (p *Poller) fixBotCapReached(ctx context.Context, owner, repo string, event RoutableEvent) (reached bool, limit, fixCommits int) {
	botCap := p.fixBotCap()
	if !p.isBotEvent(event) || botCap == 0 || !strings.HasPrefix(event.Type, "mr_") || event.IID == 0 {
		return false, 0, 0
	}
	limit = botCap
	if budget := fixBudgetFromLabels(event.Labels, botCap); budget != 0 {
		limit = budget
	}
	commits, err := p.client.ListMergeRequestCommits(ctx, owner, repo, event.IID)
	if err != nil {
		log.Printf("  ⚠ could not count fix commits on !%d, dispatching fix and leaving the iteration cap to the job: %v", event.IID, err)
		return false, limit, 0
	}
	fixCommits = countFixCommits(commits)
	return fixCommits+1 > limit, limit, fixCommits
}

// fixCapReachedNote is the note posted on a merge request when bot-triggered
// fix runs stop at the iteration cap.
func fixCapReachedNote(limit, fixCommits int) string {
	return fmt.Sprintf("%s\nAutomatic fix runs have stopped on this merge request: it already has %d fix-agent commit(s), "+
		"and the bot-triggered fix iteration cap is %d. A human needs to take over: address the remaining review "+
		"feedback directly, or direct the fix agent with `/fs-fix <instruction>` (human-triggered runs have a separate, higher cap).",
		fixCapReachedMarker, fixCommits, limit)
}

// noteFixCapReached posts fixCapReachedNote on the merge request unless the
// poller already posted one there. A failed notes lookup skips the note
// rather than risk duplicating it; a later capped review tries again.
// Failures are logged and never fail the dispatch: the cap decision stands
// whether or not the note lands.
func (p *Poller) noteFixCapReached(ctx context.Context, owner, repo string, event RoutableEvent, limit, fixCommits int) {
	notes, err := p.client.ListMergeRequestNotes(ctx, owner, repo, event.IID)
	if err != nil {
		log.Printf("  ⚠ could not list notes on !%d, skipping the fix cap note: %v", event.IID, err)
		return
	}
	for _, n := range notes {
		if n.Author.ID == p.botUserID && strings.Contains(n.Body, fixCapReachedMarker) {
			return
		}
	}
	if err := p.client.CreateMergeRequestNote(ctx, owner, repo, event.IID, fixCapReachedNote(limit, fixCommits)); err != nil {
		log.Printf("  ⚠ could not post the fix cap note on !%d: %v", event.IID, err)
	}
}
