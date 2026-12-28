package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

const (
	moveMarkerOpen  = "<!-- fullsend:move:"
	moveMarkerClose = " -->"
)

// ErrMoveSourceLocation means the forge could not confirm the authorized
// project and issue number before any part of the move was written.
var ErrMoveSourceLocation = errors.New("source location refused")

// Label only the pre-write source read. A 403 on a later comment or
// close may leave a partial move and must remain a regular failure.
type moveSourceReadError struct {
	ref string
	err error
}

func (e *moveSourceReadError) Error() string {
	return fmt.Sprintf("getting source issue %s: %s", e.ref, e.err)
}

func (e *moveSourceReadError) Unwrap() error { return e.err }

// IsMoveSourceReadForbidden reports an HTTP 403 while re-reading the
// source issue before a move makes any changes.
func IsMoveSourceReadForbidden(err error) bool {
	var read *moveSourceReadError
	return errors.As(err, &read) && forge.IsForbidden(read.err)
}

// DestCreateError is returned when creating the destination issue failed.
// Callers can tell a destination-create refusal from later comment or
// close failures.
type DestCreateError struct {
	Project string
	Err     error
}

func (e *DestCreateError) Error() string {
	return fmt.Sprintf("creating destination issue in %s: %s", e.Project, e.Err)
}

func (e *DestCreateError) Unwrap() error { return e.Err }

// IsDestCreateForbidden reports whether err is a destination-create
// refusal (HTTP 403) rather than a later comment or close failure.
func IsDestCreateForbidden(err error) bool {
	var dest *DestCreateError
	return errors.As(err, &dest) && forge.IsForbidden(err)
}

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
// close the source after a previous attempt created the destination. The
// destination is recorded in the source body right after it is created, so
// a failed source comment does not lose it.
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
		return nil, &moveSourceReadError{ref: issueRef(sourceProject, number), err: err}
	}
	// The CLI authorizes the issue's location with its own earlier read. An
	// issue transferred in between would be followed here by redirect, so
	// confirm this read still reports the authorized repository and number.
	if err := c.checkSourceLocation(src, sourceProject, number); err != nil {
		return nil, err
	}
	if src.IsPullRequest {
		return nil, fmt.Errorf("refusing to move pull request %s#%d; source must be an issue", sourceProject, number)
	}
	if src.Confidential {
		return nil, fmt.Errorf("refusing to move confidential issue %s#%d: destination create cannot preserve confidentiality", sourceProject, number)
	}

	srcRepo, err := c.repo(ctx, sourceProject)
	if err != nil {
		return nil, fmt.Errorf("getting source repository %s: %w", sourceProject, err)
	}
	dstRepo, err := c.repo(ctx, targetProject)
	if err != nil {
		return nil, fmt.Errorf("getting destination repository %s: %w", targetProject, err)
	}
	// The CLI allowlist runs on the typed --target. A renamed or redirected
	// repository resolves to a different canonical name, so refuse before
	// any mutation rather than file the copy somewhere the allowlist never
	// named. Callers must pass the canonical name.
	if !strings.EqualFold(dstRepo.FullName, targetProject) {
		return nil, fmt.Errorf("destination %s resolves to %q; pass the canonical repository name", targetProject, dstRepo.FullName)
	}
	// Two typed names can resolve to one repository after a rename or
	// redirect; refuse before any mutation.
	if strings.EqualFold(srcRepo.FullName, dstRepo.FullName) {
		return nil, fmt.Errorf("source %s and destination %s resolve to the same repository %q", sourceProject, targetProject, srcRepo.FullName)
	}
	// The CLI authorizes the source's current location, so the source must
	// also be named canonically: a renamed or redirected source would mutate
	// and close an issue in a repository the allowlist never named.
	if !strings.EqualFold(srcRepo.FullName, sourceProject) {
		return nil, fmt.Errorf("%w: source %s resolves to %q; pass the canonical repository name", ErrMoveSourceLocation, sourceProject, srcRepo.FullName)
	}
	if repoRestriction(srcRepo) > repoRestriction(dstRepo) {
		return nil, fmt.Errorf("refusing to move a %s issue from %s into the %s repository %s",
			repoVisibilityLabel(srcRepo), sourceProject, repoVisibilityLabel(dstRepo), targetProject)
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
	srcMarker := moveMarker{Dest: destRef}
	srcComment := "Moved to " + destRef + ".\n\n" + formatMoveMarker(srcMarker)
	if err := c.ensureOwnComment(ctx, sourceProject, number, srcComment, srcMarker, self); err != nil {
		if created {
			return nil, fmt.Errorf("created %s (%s) but failed to record the destination on the source issue: %w", destRef, dest.URL, err)
		}
		return nil, fmt.Errorf("recording destination %s on the source issue: %w", destRef, err)
	}

	dstMarker := moveMarker{Source: sourceRef}
	dstComment := "This issue was moved from " + sourceRef + ". Comments on the original were not copied.\n\n" +
		formatMoveMarker(dstMarker)
	if err := c.ensureOwnComment(ctx, targetProject, dest.Number, dstComment, dstMarker, self); err != nil {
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

// checkSourceLocation fails closed unless the fetched source issue reports
// the number and repository the caller authorized. The URL path must be
// exactly <root>/<project> followed by /issues/<n> on GitHub or either
// /-/issues/<n> or /-/work_items/<n> on GitLab. Only the configured
// instance URL can supply the root. Any extra prefix changes the namespace.
func (c *ForgeClient) checkSourceLocation(src *Issue, sourceProject string, number int) error {
	ref := issueRef(sourceProject, number)
	if src.Number > 0 && src.Number != number {
		return fmt.Errorf("%w: source issue %s now reports number %d; refusing to move an issue that changed location", ErrMoveSourceLocation, ref, src.Number)
	}
	u, err := url.Parse(src.URL)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%w: source issue %s did not report its location; refusing to move it", ErrMoveSourceLocation, ref)
	}
	path := strings.ToLower(strings.TrimRight(u.Path, "/"))
	base := c.instanceRoot + "/" + strings.ToLower(sourceProject)
	n := strconv.Itoa(number)
	if path != base+"/issues/"+n && path != base+"/-/issues/"+n && path != base+"/-/work_items/"+n {
		return fmt.Errorf("%w: source issue %s reports location %q; refusing to move an issue that changed location", ErrMoveSourceLocation, ref, src.URL)
	}
	return nil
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
	existing, err = c.destFromSourceBody(ctx, sourceProject, number, targetProject, src)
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
		return nil, false, &DestCreateError{Project: targetProject, Err: err}
	}

	// Record the destination on the source before any comment, so a later
	// call finds it even if the source comment fails.
	destRef := issueRef(targetProject, filed.Number)
	owner, repo, err := splitProject(sourceProject)
	if err != nil {
		return filed, true, err
	}
	// Re-read the body right before the write: the snapshot taken at the
	// start of the move may be stale, and a human edit made since must not
	// be overwritten. The marker is appended to whatever the body is now.
	current, err := c.GetIssue(ctx, sourceProject, number)
	if err == nil {
		recorded := strings.TrimRight(string(current.Body), "\n")
		if strings.TrimSpace(recorded) != "" {
			recorded += "\n\n"
		}
		recorded += formatMoveMarker(moveMarker{Dest: destRef})
		err = wrapNotFound(c.forge.UpdateIssueBody(ctx, owner, repo, number, recorded))
	}
	if err != nil {
		srcMarker := moveMarker{Dest: destRef}
		srcComment := "Moved to " + destRef + ".\n\n" + formatMoveMarker(srcMarker)
		if cerr := c.ensureOwnComment(ctx, sourceProject, number, srcComment, srcMarker, self); cerr != nil {
			return filed, true, fmt.Errorf("created %s (%s) but failed to record the destination on the source issue: %w", destRef, filed.URL, errors.Join(err, cerr))
		}
		return filed, true, fmt.Errorf("created %s (%s) but failed to record the destination on the source issue body: %w", destRef, filed.URL, err)
	}
	return filed, true, nil
}

// destFromSourceBody returns a destination recorded in the source issue
// body. The body is not authored only by this identity, so the destination
// is accepted only when its own body carries the move marker for this
// source.
func (c *ForgeClient) destFromSourceBody(ctx context.Context, sourceProject string, number int, targetProject string, src *Issue) (*Issue, error) {
	wantSource := issueRef(sourceProject, number)
	for _, marker := range parseMoveMarkers(string(src.Body)) {
		if marker.Dest == "" {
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
		for _, destMarker := range parseMoveMarkers(string(issue.Body)) {
			if destMarker.Source == wantSource {
				return issue, nil
			}
		}
	}
	return nil, nil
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
		for _, marker := range parseMoveMarkers(string(comment.Body)) {
			if marker.Dest == "" {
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
	}
	return nil, nil
}

func (c *ForgeClient) ensureOwnComment(ctx context.Context, project string, number int, body string, expected moveMarker, self string) error {
	comments, err := c.ListComments(ctx, project, number)
	if err != nil {
		return err
	}
	for _, comment := range comments {
		if comment.Author != self {
			continue
		}
		for _, got := range parseMoveMarkers(string(comment.Body)) {
			if expected.Dest != "" && got.Dest == expected.Dest {
				return nil
			}
			if expected.Source != "" && got.Source == expected.Source {
				return nil
			}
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
	all := parseMoveMarkers(body)
	if len(all) == 0 {
		return moveMarker{}, false
	}
	return all[0], true
}

func parseMoveMarkers(body string) []moveMarker {
	var out []moveMarker
	rest := body
	for {
		i := strings.Index(rest, moveMarkerOpen)
		if i < 0 {
			return out
		}
		rest = rest[i+len(moveMarkerOpen):]
		j := strings.Index(rest, moveMarkerClose)
		if j < 0 {
			return out
		}
		var m moveMarker
		if err := json.Unmarshal([]byte(rest[:j]), &m); err == nil {
			out = append(out, m)
		}
		rest = rest[j+len(moveMarkerClose):]
	}
}

// repoRestriction ranks forge visibility so a move cannot widen access.
// GitLab internal projects are Private=true, so callers must use Visibility
// (see forge.Repository). Empty Visibility falls back to the Private flag.
func repoRestriction(r *forge.Repository) int {
	switch strings.ToLower(r.Visibility) {
	case "private":
		return 2
	case "internal":
		return 1
	case "public":
		return 0
	}
	if r.Private {
		return 2
	}
	return 0
}

func repoVisibilityLabel(r *forge.Repository) string {
	switch strings.ToLower(r.Visibility) {
	case "private", "internal", "public":
		return strings.ToLower(r.Visibility)
	}
	if r.Private {
		return "private"
	}
	return "public"
}
