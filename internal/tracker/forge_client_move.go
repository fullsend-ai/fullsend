package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

const (
	moveMarkerOpen  = "<!-- fullsend-move:"
	moveMarkerClose = " -->"
)

// moveMarker is the hidden HTML payload that records a close-and-recreate
// move. It lives in the destination issue body and in bot-authored
// comments so a later call can finish a partial move without creating a
// second destination, and so later agents can recognize a moved issue.
type moveMarker struct {
	Source string `json:"source,omitempty"`
	Dest   string `json:"dest,omitempty"`
}

// MoveIssue implements Mover with close-and-recreate: file a copy in
// targetProject, write provenance on both sides, and close the source.
// Labels and comments are not copied — unknown labels fail issue create
// on GitHub, and comments would replay discussion under the bot's name.
//
// It does not fall back to a native transfer. A destination identity
// recorded on the source by this identity is reused so a later call can
// close the source after a previous attempt created the destination.
func (c *ForgeClient) MoveIssue(ctx context.Context, sourceProject string, number int, targetProject string) (*MoveResult, error) {
	if _, _, err := splitProject(sourceProject); err != nil {
		return nil, err
	}
	if _, _, err := splitProject(targetProject); err != nil {
		return nil, err
	}
	if strings.EqualFold(sourceProject, targetProject) {
		return nil, fmt.Errorf("source and destination are the same project %q", sourceProject)
	}

	src, err := c.GetIssue(ctx, sourceProject, number)
	if err != nil {
		return nil, fmt.Errorf("getting source issue %s#%d: %w", sourceProject, number, err)
	}

	srcRepo, err := c.repo(ctx, sourceProject)
	if err != nil {
		return nil, fmt.Errorf("getting source repository %s: %w", sourceProject, err)
	}
	dstRepo, err := c.repo(ctx, targetProject)
	if err != nil {
		return nil, fmt.Errorf("getting destination repository %s: %w", targetProject, err)
	}
	if srcRepo.Private && !dstRepo.Private {
		return nil, fmt.Errorf("refusing to move a private issue from %s into the public repository %s", sourceProject, targetProject)
	}

	self, err := c.AuthenticatedUser(ctx)
	if err != nil {
		return nil, fmt.Errorf("identifying authenticated user: %w", err)
	}
	if self == "" {
		return nil, fmt.Errorf("authenticated user is empty; cannot attribute move provenance")
	}

	sourceRef := issueRef(sourceProject, number)
	dest, created, err := c.resolveDestination(ctx, sourceProject, number, targetProject, self, src)
	if err != nil {
		return nil, err
	}

	destRef := issueRef(targetProject, dest.Number)
	srcComment := "Moved to " + destRef + ".\n\n" + formatMoveMarker(moveMarker{Dest: destRef})
	if err := c.ensureOwnComment(ctx, sourceProject, number, srcComment, destRef, self); err != nil {
		if created {
			return nil, fmt.Errorf("created %s (%s) but failed to record the destination on the source issue: %w", destRef, dest.URL, err)
		}
		return nil, fmt.Errorf("recording destination %s on the source issue: %w", destRef, err)
	}

	dstComment := "This issue was moved from " + sourceRef + ". Comments on the original were not copied.\n\n" +
		formatMoveMarker(moveMarker{Source: sourceRef})
	if err := c.ensureOwnComment(ctx, targetProject, dest.Number, dstComment, sourceRef, self); err != nil {
		return nil, fmt.Errorf("recording source %s on the destination issue: %w", sourceRef, err)
	}

	if err := c.closeIssue(ctx, sourceProject, number); err != nil {
		return nil, fmt.Errorf("created %s (%s) but failed to close the source issue: %w", destRef, dest.URL, err)
	}

	return &MoveResult{
		SourceProject: sourceProject,
		SourceNumber:  number,
		DestProject:   targetProject,
		DestNumber:    dest.Number,
		DestURL:       dest.URL,
		Method:        MoveMethodCloseAndRecreate,
	}, nil
}

func (c *ForgeClient) repo(ctx context.Context, project string) (*forge.Repository, error) {
	owner, repo, err := splitProject(project)
	if err != nil {
		return nil, err
	}
	got, err := c.forge.GetRepo(ctx, owner, repo)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	return got, nil
}

func (c *ForgeClient) closeIssue(ctx context.Context, project string, number int) error {
	owner, repo, err := splitProject(project)
	if err != nil {
		return err
	}
	return wrapNotFound(c.forge.CloseIssue(ctx, owner, repo, number))
}

// resolveDestination returns an already-recorded destination created by
// this identity, or files a new issue. created is true only when this
// call filed the destination, so a later failure can name it.
func (c *ForgeClient) resolveDestination(ctx context.Context, sourceProject string, number int, targetProject, self string, src *Issue) (dest *Issue, created bool, err error) {
	existing, err := c.destFromSourceComments(ctx, sourceProject, number, targetProject, self)
	if err != nil {
		return nil, false, err
	}
	if existing != nil {
		return existing, false, nil
	}

	sourceRef := issueRef(sourceProject, number)
	// Labels are omitted: GitHub rejects create when a label does not
	// exist in the destination repository.
	filed, err := c.CreateIssue(ctx, targetProject, src.Title, Body(destBody(src.Body, sourceRef)), CreateIssueOptions{})
	if err != nil {
		return nil, false, fmt.Errorf("creating destination issue in %s: %w", targetProject, err)
	}
	return filed, true, nil
}

func (c *ForgeClient) destFromSourceComments(ctx context.Context, sourceProject string, number int, targetProject, self string) (*Issue, error) {
	comments, err := c.ListComments(ctx, sourceProject, number)
	if err != nil {
		return nil, fmt.Errorf("listing source comments: %w", err)
	}
	for _, comment := range comments {
		if comment.Author != self {
			continue
		}
		marker, ok := parseMoveMarker(string(comment.Body))
		if !ok || marker.Dest == "" {
			continue
		}
		destProject, destNumber, ok := parseMoveIssueRef(marker.Dest)
		if !ok || !strings.EqualFold(destProject, targetProject) {
			continue
		}
		issue, err := c.GetIssue(ctx, destProject, destNumber)
		if err != nil {
			return nil, fmt.Errorf("recorded destination %s: %w", marker.Dest, err)
		}
		return issue, nil
	}
	return nil, nil
}

func (c *ForgeClient) ensureOwnComment(ctx context.Context, project string, number int, body, needle, self string) error {
	comments, err := c.ListComments(ctx, project, number)
	if err != nil {
		return err
	}
	for _, comment := range comments {
		if comment.Author == self && strings.Contains(string(comment.Body), needle) {
			return nil
		}
	}
	_, err = c.CreateComment(ctx, project, number, Body(body))
	return err
}

func destBody(original Body, sourceRef string) string {
	footer := "Moved from " + sourceRef + ". Comments on the original were not copied.\n\n" +
		formatMoveMarker(moveMarker{Source: sourceRef})
	if strings.TrimSpace(string(original)) == "" {
		return footer
	}
	return strings.TrimRight(string(original), "\n") + "\n\n---\n\n" + footer
}

func issueRef(project string, number int) string {
	return project + "#" + strconv.Itoa(number)
}

func parseMoveIssueRef(ref string) (project string, number int, ok bool) {
	project, digits, found := strings.Cut(ref, "#")
	if !found || project == "" || digits == "" {
		return "", 0, false
	}
	n, err := strconv.Atoi(digits)
	if err != nil || n <= 0 {
		return "", 0, false
	}
	return project, n, true
}

func formatMoveMarker(m moveMarker) string {
	b, _ := json.Marshal(m)
	return moveMarkerOpen + string(b) + moveMarkerClose
}

func parseMoveMarker(body string) (moveMarker, bool) {
	i := strings.Index(body, moveMarkerOpen)
	if i < 0 {
		return moveMarker{}, false
	}
	rest := body[i+len(moveMarkerOpen):]
	j := strings.Index(rest, moveMarkerClose)
	if j < 0 {
		return moveMarker{}, false
	}
	var m moveMarker
	if err := json.Unmarshal([]byte(rest[:j]), &m); err != nil {
		return moveMarker{}, false
	}
	return m, true
}
