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
	"github.com/fullsend-ai/fullsend/internal/marker"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// markerStartsLine reports whether body carries marker at the start of a
// line: as the body's first line, or on the line a merged result comment
// (#9335) carries it on, behind the run's status preamble (status marker,
// terminal tag, status header). A marker quoted mid-line does not match.
//
// A line-start match alone does not promise the marker is the runner's
// own: agent-written marker copies are escaped at the fullsend CLI
// posting doors (the sticky and issues commands, whose NeutralizeMarkers
// turns the marker's "<" into "&lt;"), but doors outside the CLI — the
// fullsend-ai/agents post-scripts post with gh issue comment directly —
// do not neutralize, so a live marker line can occur inside their
// comments' agent text. markerStartsLine is the line-start heuristic
// only: callers that must not trust a copy bound their matching to the
// runner-controlled preamble of the body (nextwork's run grouping reads
// only its opening), while Minimize pairs it with an exact author match,
// so a copy can at worst fold one of the copying bot's own comments.
func markerStartsLine(body, marker string) bool {
	return strings.HasPrefix(body, marker) || strings.Contains(body, "\n"+marker)
}

// The fullsend marker grammar — the "<!-- fullsend:" opener, the " -->"
// closer, the [a-zA-Z0-9_-] run-ID charset and the colon-scope rule —
// lives in internal/marker, the one source of truth every reader derives
// from (#9335): tracker's result-marker helpers and the statuscomment
// claim helpers import it too, so a copy cannot drift on where a colon
// is accepted. marker.Unscope is the split this package used to
// re-implement, and marker.ScopedFamilyRe the line-anchored family match
// the fold built by hand below.

// unscopedMarker splits a run-scoped result marker into its base form
// and reports whether it carried a run scope:
// "<!-- fullsend:review-agent:123 -->" has base
// "<!-- fullsend:review-agent -->" (#10277). The grammar — which colon
// is a scope boundary, which charset a scope accepts — is
// marker.Unscope's.
func unscopedMarker(m string) (base string, scoped bool) {
	return marker.Unscope(m)
}

// resultMarkerFoldMatch returns the body test Minimize applies for
// marker: markerStartsLine's exact match plus the marker's run-scoped
// family (#10277, "<!-- fullsend:review-agent:<runID> -->" is the scoped
// form of "<!-- fullsend:review-agent -->"): the comments a result
// supersedes were posted by earlier runs of the same bot under their own
// run IDs, or by older CLIs under the plain marker, so the fold reaches
// the whole marker family whether the new comment carries the plain form
// or this run's scoped one — the exact form first, then the plain base,
// then any run's scoped form.
func resultMarkerFoldMatch(m string) func(body string) bool {
	base, scoped := unscopedMarker(m)
	if !scoped {
		base = m
	}
	scopedFamily := marker.ScopedFamilyRe(base)
	return func(body string) bool {
		return markerStartsLine(body, m) ||
			markerStartsLine(body, base) ||
			scopedFamily.MatchString(body)
	}
}

// Minimize folds, as OUTDATED, the comments on the thread that the newly
// created comment newest supersedes: comments posted before it whose body
// carries marker at the start of a line — first line, or the line a
// merged result comment (#9335) carries it on behind the run's status
// preamble — and whose author is exactly newest's author — the identity
// that just posted. A run-scoped marker folds its whole family, not just
// its exact string (#10277); see resultMarkerFoldMatch. newest itself
// stays visible, and so does any comment from another author or one
// posted after newest. When newest's author is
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
	foldMatches := resultMarkerFoldMatch(marker)
	var stale []forge.IssueComment
	for _, c := range comments {
		// Comment IDs increase, so a higher ID was posted later (by a
		// concurrent run) and is not superseded. Comparing IDs holds even
		// when a lagging listing lacks newest.
		if c.ID >= newest.ID {
			continue
		}
		if c.Author == newest.Author && c.NodeID != "" && foldMatches(c.Body) {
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
