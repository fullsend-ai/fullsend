// Package supersede folds an agent's earlier result comments once a newer
// one is posted (#9957). It depends only on forge and ui, so both sticky
// and tracker can share it: tracker cannot import sticky, which imports
// tracker through statuscomment.
package supersede

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// MarkerStartsLine reports whether body carries marker at the start of a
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
// comments' agent text. MarkerStartsLine is the line-start heuristic
// only: callers that must not trust a copy bound their matching to the
// runner-controlled preamble of the body (nextwork's run grouping reads
// only its opening), while Minimize pairs it with an exact author match,
// so a copy can at worst fold one of the copying bot's own comments.
func MarkerStartsLine(body, marker string) bool {
	return strings.HasPrefix(body, marker) || strings.Contains(body, "\n"+marker)
}

// fullsendMarkerOpener and fullsendMarkerCloser bracket the name inside
// every fullsend HTML-comment marker. A run-ID scope is read only
// between them, at a colon of the marker's own — never at the one the
// opener carries.
const (
	fullsendMarkerOpener = "<!-- fullsend:"
	fullsendMarkerCloser = " -->"
)

// runScopeRe is the run-ID charset a marker's scope accepts, matching
// the IDs the posting doors splice in (#10277).
var runScopeRe = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// unscopedMarker splits a run-scoped result marker into its base form
// and reports whether it carried a run scope:
// "<!-- fullsend:review-agent:123 -->" has base
// "<!-- fullsend:review-agent -->". The scope is stripped at the last
// colon of the marker's name — the part between the "<!-- fullsend:"
// opener and the " -->" closer — and only when the name before that
// colon contains no colon and what follows the colon is a bare run ID
// ([a-zA-Z0-9_-]+); the opener's own colon is never a boundary, and a
// name with no colon of its own, like "<!-- fullsend:risk-assessment
// -->", is never split (#10277).
func unscopedMarker(marker string) (base string, scoped bool) {
	if !strings.HasPrefix(marker, fullsendMarkerOpener) || !strings.HasSuffix(marker, fullsendMarkerCloser) {
		return marker, false
	}
	name := marker[len(fullsendMarkerOpener) : len(marker)-len(fullsendMarkerCloser)]
	colon := strings.LastIndex(name, ":")
	if colon <= 0 || strings.Contains(name[:colon], ":") || !runScopeRe.MatchString(name[colon+1:]) {
		return marker, false
	}
	return fullsendMarkerOpener + name[:colon] + fullsendMarkerCloser, true
}

// resultMarkerFoldMatch returns the body test Minimize applies for
// marker: MarkerStartsLine's exact match for a plain marker (today's
// rule), and a family match for a run-scoped marker (#10277,
// "<!-- fullsend:review-agent:<runID> -->" is the scoped form of
// "<!-- fullsend:review-agent -->"): the comments a scoped result
// supersedes were posted by earlier runs of the same bot under their own
// run IDs, or by older CLIs under the plain marker, so the fold reaches
// the whole marker family — the exact scoped form and the plain base
// first, then any run's scoped form.
func resultMarkerFoldMatch(marker string) func(body string) bool {
	base, scoped := unscopedMarker(marker)
	if !scoped {
		return func(body string) bool { return MarkerStartsLine(body, marker) }
	}
	scopedFamily := regexp.MustCompile(
		"(?m)^" + regexp.QuoteMeta(strings.TrimSuffix(base, fullsendMarkerCloser)) +
			":[a-zA-Z0-9_-]+" + regexp.QuoteMeta(fullsendMarkerCloser))
	return func(body string) bool {
		return MarkerStartsLine(body, marker) ||
			MarkerStartsLine(body, base) ||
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
