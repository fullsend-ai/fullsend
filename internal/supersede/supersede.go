// Package supersede folds an agent's earlier result comments once a newer
// one is posted (#9957). It depends only on forge and ui, so both sticky
// and tracker can share it: tracker cannot import sticky, which imports
// tracker through statuscomment.
package supersede

import (
	"context"
	"fmt"
	"html"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// foldedMarker marks a comment that foldByEditing has already folded, so a
// later run does not fold it again.
const foldedMarker = "<!-- fullsend:superseded -->"

// Minimize folds, as OUTDATED, the comments on the thread that the newly
// created comment newest supersedes: comments posted before it whose body
// starts with marker and whose author is exactly newest's author — the
// identity that just posted. newest itself stays visible, and so does any
// comment from another author or one posted after newest. When newest's
// author is unknown nothing is minimized: matching on the marker alone
// would fold a comment anyone could write. Nothing is minimized either
// when newest's ID is unknown (0).
//
// It is best effort and returns nothing: the new comment is already
// posted, so a listing or minimize failure is logged and the earlier
// comments stay visible.
//
// A forge that cannot minimize but implements forge.CommentFolder (GitLab)
// has the earlier comments edited instead: their text moves into a
// collapsed section and their leading marker lines stay where they are.
// Forges with neither (Forgejo) leave every earlier comment as it is.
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
	folder, foldsByEditing := client.(forge.CommentFolder)
	var stale []forge.IssueComment
	for _, c := range comments {
		// Comment IDs increase, so a higher ID was posted later (by a
		// concurrent run) and is not superseded. Comparing IDs holds even
		// when a lagging listing lacks newest.
		if c.ID >= newest.ID {
			continue
		}
		if c.Author != newest.Author || !strings.HasPrefix(c.Body, marker) {
			continue
		}
		// Minimizing needs a node ID; editing needs a comment that is not
		// folded yet.
		if foldsByEditing && isFolded(c.Body) || !foldsByEditing && c.NodeID == "" {
			continue
		}
		stale = append(stale, c)
	}
	if len(stale) == 0 {
		return
	}
	if foldsByEditing {
		foldByEditing(ctx, folder, owner, repo, number, stale, newest.HTMLURL, printer)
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

// foldByEditing folds each stale comment by rewriting its body. A failed
// edit is logged and does not stop the rest.
func foldByEditing(ctx context.Context, folder forge.CommentFolder, owner, repo string, number int, stale []forge.IssueComment, newestURL string, printer *ui.Printer) {
	printer.StepStart(fmt.Sprintf("Folding %d superseded comment(s)", len(stale)))
	folded := 0
	for _, c := range stale {
		if err := folder.ReplaceCommentBody(ctx, owner, repo, number, c.ID, foldBody(c.Body, newestURL)); err != nil {
			printer.StepWarn(fmt.Sprintf("Could not fold comment %d: %v", c.ID, err))
			continue
		}
		folded++
	}
	printer.StepDone(fmt.Sprintf("Folded %d of %d superseded comment(s)", folded, len(stale)))
}

// foldBody moves the text of a result comment into a collapsed section
// that links to the result replacing it. The leading marker lines stay at
// the top, unchanged: readers find an agent's comments by them and read
// the findings ledger and reviewed head from them.
func foldBody(body, newestURL string) string {
	markers, text := splitLeadingMarkers(body)
	newer := "a newer result"
	if newestURL != "" {
		newer = `<a href="` + html.EscapeString(newestURL) + `">` + newer + `</a>`
	}
	// The blank lines around text keep it rendered as Markdown. Leading
	// blank lines are already in markers, so trimming only the end keeps
	// the indentation of an indented code block on the first line.
	return markers + foldedMarker + "\n<details>\n<summary>Superseded by " + newer + "</summary>\n\n" +
		strings.TrimRight(text, " \t\r\n") + "\n\n</details>\n"
}

// isFolded reports whether foldBody produced body. Only the leading marker
// lines count, so a result that quotes foldedMarker is still folded.
func isFolded(body string) bool {
	markers, _ := splitLeadingMarkers(body)
	for _, line := range strings.Split(markers, "\n") {
		if strings.TrimSpace(line) == foldedMarker {
			return true
		}
	}
	return false
}

// splitLeadingMarkers splits body after its leading run of lines that are
// blank or hold exactly one HTML comment. A non-empty markers part always
// ends in a newline.
func splitLeadingMarkers(body string) (markers, text string) {
	text = body
	for text != "" {
		line, rest, _ := strings.Cut(text, "\n")
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && (!strings.HasPrefix(trimmed, "<!--") || strings.Index(trimmed, "-->") != len(trimmed)-len("-->")) {
			break
		}
		markers += line + "\n"
		text = rest
	}
	return markers, text
}
