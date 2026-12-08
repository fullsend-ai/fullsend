// Package supersede folds an agent's earlier result comments once a newer
// one is posted (#9957). It depends only on forge and ui, so both sticky
// and tracker can share it: tracker cannot import sticky, which imports
// tracker through statuscomment.
package supersede

import (
	"context"
	"fmt"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// MarkerStartsLine reports whether body carries marker at the start of a
// line: as the body's first line, or on the line a merged result comment
// (#9335) carries it on, behind the run's status preamble (status marker,
// terminal tag, status header). A marker quoted mid-line does not match:
// agent-written marker copies are escaped at every posting door, so a
// live marker that begins a line of a bot-authored comment is the
// runner's own.
func MarkerStartsLine(body, marker string) bool {
	return strings.HasPrefix(body, marker) || strings.Contains(body, "\n"+marker)
}

// Minimize folds, as OUTDATED, the comments on the thread that the newly
// created comment newest supersedes: comments posted before it whose body
// carries marker at the start of a line — first line, or the line a
// merged result comment (#9335) carries it on behind the run's status
// preamble — and whose author is exactly newest's author — the identity
// that just posted. newest itself stays visible, and so does any comment
// from another author or one posted after newest. When newest's author is
// unknown nothing is minimized: matching on the marker alone would fold a
// comment anyone could write. Nothing is minimized either when newest's
// ID is unknown (0).
//
// It is best effort and returns nothing: the new comment is already
// posted, so a listing or minimize failure is logged and the earlier
// comments stay visible. Forges that cannot minimize (GitLab, Forgejo)
// leave every earlier comment as it is.
func Minimize(ctx context.Context, client forge.Client, owner, repo string, number int, marker string, newest *forge.IssueComment, printer *ui.Printer) {
	if newest == nil || newest.Author == "" || strings.TrimSpace(marker) == "" {
		printer.StepInfo("Posting identity unknown; earlier comments left visible")
		return
	}
	// Without newest's ID there is no way to tell older comments from newer.
	if newest.ID == 0 {
		printer.StepInfo("New comment ID unknown; earlier comments left visible")
		return
	}
	comments, err := client.ListIssueComments(ctx, owner, repo, number)
	if err != nil {
		printer.StepWarn(fmt.Sprintf("Could not list comments to fold superseded results: %v", err))
		return
	}
	var stale []forge.IssueComment
	for _, c := range comments {
		// Comment IDs increase, so a higher ID was posted later (by a
		// concurrent run) and is not superseded. Comparing IDs holds even
		// when a lagging listing lacks newest.
		if c.ID >= newest.ID {
			continue
		}
		if c.Author == newest.Author && c.NodeID != "" && MarkerStartsLine(c.Body, marker) {
			stale = append(stale, c)
		}
	}
	if len(stale) == 0 {
		return
	}

	printer.StepStart(fmt.Sprintf("Minimizing %d superseded comment(s)", len(stale)))
	for _, c := range stale {
		if err := client.MinimizeComment(ctx, c.NodeID, "OUTDATED"); err != nil {
			if forge.IsNotSupported(err) {
				printer.StepInfo("Minimize not supported on this forge; earlier comments left visible")
				return
			}
			printer.StepWarn(fmt.Sprintf("Could not minimize comment %d: %v", c.ID, err))
		}
	}
	printer.StepDone("Superseded comments minimized")
}
