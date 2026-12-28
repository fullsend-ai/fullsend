package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// movePropertyKey is the Jira comment and issue entity property that
// records a close-and-recreate move. Jira renders HTML comments as
// visible text, so provenance lives here instead of in
// <!-- fullsend:move:... --> markers.
const movePropertyKey = "fullsend.move"

const defaultJiraMoveIssueType = "Task"

// MoveIssue implements Mover with close-and-recreate: file a copy in
// targetProject, write provenance on both sides, and close the source.
// Labels and comments are not copied — unknown labels fail issue create
// on GitHub, and comments would replay discussion under the bot's name.
// Jira native bulk-move is not implemented.
//
// Provenance is stored in the fullsend.move comment and issue entity
// properties so it is not visible in the Jira UI. Visible comments still
// name the other issue by key. A destination recorded on the source by
// this identity is reused so a later call can close the source after a
// previous attempt created the destination.
func (c *JiraClient) MoveIssue(ctx context.Context, sourceProject string, number int, targetProject string) (*MoveResult, error) {
	sourceProject = strings.TrimSpace(sourceProject)
	targetProject = strings.TrimSpace(targetProject)
	if sourceProject == "" {
		return nil, fmt.Errorf("source project must not be empty")
	}
	if targetProject == "" {
		return nil, fmt.Errorf("destination project must not be empty")
	}
	if strings.EqualFold(sourceProject, targetProject) {
		return nil, fmt.Errorf("source and destination are the same project %q", sourceProject)
	}

	src, err := c.GetIssue(ctx, sourceProject, number)
	if err != nil {
		return nil, fmt.Errorf("getting source issue %s: %w", issueKey(sourceProject, number), err)
	}
	// Jira resolves an issue's earlier keys after it moves, so the requested
	// key can address an issue that already lives in the destination project.
	if strings.EqualFold(src.ProjectKey, targetProject) {
		return nil, fmt.Errorf("source issue %s already lives in project %q (now %s): refusing to move within the same project",
			issueKey(sourceProject, number), src.ProjectKey, src.Key)
	}
	raw, err := c.jira.GetIssue(ctx, issueKey(sourceProject, number))
	if err != nil {
		return nil, fmt.Errorf("getting source issue %s: %w", issueKey(sourceProject, number), wrapNotFound(err))
	}
	if it := raw.Fields.IssueType; it != nil && it.Subtask {
		return nil, fmt.Errorf("refusing to move sub-task %s: destination create requires a parent in the destination project", issueKey(sourceProject, number))
	}
	if raw.Fields.Security != nil {
		label := strings.TrimSpace(raw.Fields.Security.Name)
		if label == "" {
			label = strings.TrimSpace(raw.Fields.Security.ID)
		}
		if label == "" {
			label = "unknown"
		}
		return nil, fmt.Errorf("refusing to move %s: issue has security level %q; destination create cannot preserve it",
			issueKey(sourceProject, number), label)
	}

	self, err := c.AuthenticatedUser(ctx)
	if err != nil {
		return nil, fmt.Errorf("identifying authenticated user: %w", err)
	}
	if self == "" {
		return nil, fmt.Errorf("authenticated user is empty; cannot attribute move provenance")
	}

	sourceKey := issueKey(sourceProject, number)
	dest, created, err := c.resolveJiraDestination(ctx, sourceProject, number, targetProject, self, src)
	if err != nil {
		return nil, err
	}

	destKey := issueKey(targetProject, dest.Number)
	srcMarker := moveMarker{Dest: destKey}
	srcComment := "Moved to " + destKey + "."
	if err := c.ensureOwnMoveComment(ctx, sourceKey, srcComment, srcMarker, self); err != nil {
		if created {
			return nil, fmt.Errorf("created %s (%s) but failed to record the destination on the source issue: %w", destKey, dest.URL, err)
		}
		return nil, fmt.Errorf("recording destination %s on the source issue: %w", destKey, err)
	}

	dstMarker := moveMarker{Source: sourceKey}
	dstComment := "This issue was moved from " + sourceKey + ". Comments on the original were not copied."
	if err := c.ensureOwnMoveComment(ctx, destKey, dstComment, dstMarker, self); err != nil {
		return nil, fmt.Errorf("recording source %s on the destination issue: %w", sourceKey, err)
	}

	if err := c.closeJiraIssue(ctx, sourceProject, number, destKey, dest.URL); err != nil {
		return nil, err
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

func (c *JiraClient) closeJiraIssue(ctx context.Context, sourceProject string, number int, destKey, destURL string) error {
	result, err := c.TransitionIssue(ctx, sourceProject, number, TransitionOptions{State: StateClosed})
	if err != nil {
		return fmt.Errorf("created %s (%s) but failed to close the source issue: %w", destKey, destURL, err)
	}
	if result != nil && result.Skipped {
		return fmt.Errorf("created %s (%s) but could not close the source issue: %s", destKey, destURL, result.Reason)
	}
	return nil
}

// resolveJiraDestination returns an already-recorded destination created by
// this identity, or files a new issue. created is true only when this
// call filed the destination, so a later failure can name it.
func (c *JiraClient) resolveJiraDestination(ctx context.Context, sourceProject string, number int, targetProject, self string, src *Issue) (dest *Issue, created bool, err error) {
	existing, err := c.jiraDestFromSourceComments(ctx, sourceProject, number, targetProject, self)
	if err != nil {
		return nil, false, err
	}
	if existing != nil {
		return existing, false, nil
	}
	existing, err = c.jiraDestFromSourceProperty(ctx, sourceProject, number, targetProject)
	if err != nil {
		return nil, false, err
	}
	if existing != nil {
		return existing, false, nil
	}

	sourceKey := issueKey(sourceProject, number)
	issueType := strings.TrimSpace(src.IssueType)
	if issueType == "" {
		issueType = defaultJiraMoveIssueType
	}
	filed, err := c.CreateIssue(ctx, targetProject, src.Title, Body(jiraDestBody(src.Body, sourceKey)), CreateIssueOptions{IssueType: issueType})
	if err != nil {
		return nil, false, &DestCreateError{Project: targetProject, Err: err}
	}

	destKey := issueKey(targetProject, filed.Number)
	srcMarker := moveMarker{Dest: destKey}
	if err := c.recordMoveProperty(ctx, sourceKey, srcMarker); err != nil {
		srcComment := "Moved to " + destKey + "."
		if cerr := c.ensureOwnMoveComment(ctx, sourceKey, srcComment, srcMarker, self); cerr != nil {
			return filed, true, fmt.Errorf("created %s (%s) but failed to record the destination on the source issue: %w", destKey, filed.URL, errors.Join(err, cerr))
		}
		return filed, true, fmt.Errorf("created %s (%s) but failed to record the destination on the source issue property: %w", destKey, filed.URL, err)
	}
	_ = c.recordMoveProperty(ctx, destKey, moveMarker{Source: sourceKey})
	return filed, true, nil
}

func (c *JiraClient) jiraDestFromSourceComments(ctx context.Context, sourceProject string, number int, targetProject, self string) (*Issue, error) {
	sourceKey := issueKey(sourceProject, number)
	comments, err := c.jira.ListComments(ctx, sourceKey)
	if err != nil {
		return nil, fmt.Errorf("listing source comments: %w", wrapNotFound(err))
	}
	for _, comment := range comments {
		if comment.Author.AccountID != self {
			continue
		}
		marker, ok := moveMarkerFromComment(comment)
		if !ok || marker.Dest == "" {
			continue
		}
		destProject, destNumber, err := splitJiraKey(marker.Dest)
		if err != nil || !strings.EqualFold(destProject, targetProject) {
			continue
		}
		issue, err := c.GetIssue(ctx, destProject, destNumber)
		if err != nil {
			return nil, fmt.Errorf("recorded destination %s: %w", marker.Dest, err)
		}
		return jiraRecordedDestInTarget(issue, marker.Dest, targetProject)
	}
	return nil, nil
}

func (c *JiraClient) jiraDestFromSourceProperty(ctx context.Context, sourceProject string, number int, targetProject string) (*Issue, error) {
	fc, ok := c.jira.(jiraFieldClient)
	if !ok {
		return nil, nil
	}
	sourceKey := issueKey(sourceProject, number)
	raw, err := fc.GetEntityProperty(ctx, sourceKey, movePropertyKey)
	if err != nil {
		if forge.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading move property on %s: %w", sourceKey, err)
	}
	var marker moveMarker
	if json.Unmarshal(raw, &marker) != nil || marker.Dest == "" {
		return nil, nil
	}
	destProject, destNumber, err := splitJiraKey(marker.Dest)
	if err != nil || !strings.EqualFold(destProject, targetProject) {
		return nil, nil
	}
	issue, err := c.GetIssue(ctx, destProject, destNumber)
	if err != nil {
		return nil, fmt.Errorf("recorded destination %s: %w", marker.Dest, err)
	}
	if _, err := jiraRecordedDestInTarget(issue, marker.Dest, targetProject); err != nil {
		return nil, err
	}
	if !jiraBodyNamesMovedFrom(issue.Body, issueKey(sourceProject, number)) {
		return nil, nil
	}
	return issue, nil
}

// jiraRecordedDestInTarget returns dest when it still lives in
// targetProject. Jira resolves historical keys after later moves, so a
// recorded OPS-1 may now be SEC-9; reuse would comment and close against
// the relocated issue.
func jiraRecordedDestInTarget(dest *Issue, recordedKey, targetProject string) (*Issue, error) {
	if dest == nil {
		return nil, fmt.Errorf("recorded destination %s: missing issue", recordedKey)
	}
	if strings.TrimSpace(dest.ProjectKey) == "" {
		return nil, fmt.Errorf("recorded destination %s has no project key", recordedKey)
	}
	if !strings.EqualFold(dest.ProjectKey, targetProject) {
		now := dest.Key
		if now == "" {
			now = recordedKey
		}
		return nil, fmt.Errorf("recorded destination %s now lives in project %q (now %s): refusing to reuse it as a move to %s",
			recordedKey, dest.ProjectKey, now, targetProject)
	}
	return dest, nil
}

// jiraBodyNamesMovedFrom reports whether body names sourceKey as the
// move source. The match requires a boundary after the key so
// "Moved from PROJ-42" does not match "Moved from PROJ-420".
//
// GetIssue returns descriptions through ADFToMarkdown, which escapes
// Markdown-significant characters. Valid Jira project keys may contain
// `_`, so a footer written for FOO_BAR-42 is read back as FOO\_BAR-42.
func jiraBodyNamesMovedFrom(body Body, sourceKey string) bool {
	s := string(body)
	if jiraBodyHasMovedFromNeedle(s, sourceKey) {
		return true
	}
	// Among mdEscaper characters, only `_` can appear in a Jira project key
	// ([A-Z][A-Z0-9_]*). Match the escaped form GetIssue returns.
	escaped := strings.ReplaceAll(sourceKey, `_`, `\_`)
	if escaped == sourceKey {
		return false
	}
	return jiraBodyHasMovedFromNeedle(s, escaped)
}

func jiraBodyHasMovedFromNeedle(s, sourceKey string) bool {
	needle := "Moved from " + sourceKey
	for {
		i := strings.Index(s, needle)
		if i < 0 {
			return false
		}
		rest := s[i+len(needle):]
		if rest == "" {
			return true
		}
		switch rest[0] {
		case '.', ' ', '\t', '\n', '\r':
			return true
		}
		s = s[i+1:]
	}
}

func (c *JiraClient) recordMoveProperty(ctx context.Context, issueKey string, marker moveMarker) error {
	fc, ok := c.jira.(jiraFieldClient)
	if !ok {
		return fmt.Errorf("issue entity properties: %w", ErrNotSupported)
	}
	if err := fc.SetEntityProperty(ctx, issueKey, movePropertyKey, marker); err != nil {
		return fmt.Errorf("setting move property on %s: %w", issueKey, err)
	}
	return nil
}

func (c *JiraClient) ensureOwnMoveComment(ctx context.Context, issueKey, body string, expected moveMarker, self string) error {
	comments, err := c.jira.ListComments(ctx, issueKey)
	if err != nil {
		return wrapNotFound(err)
	}
	for _, comment := range comments {
		if comment.Author.AccountID != self {
			continue
		}
		got, ok := moveMarkerFromComment(comment)
		if !ok {
			continue
		}
		if expected.Dest != "" && got.Dest == expected.Dest {
			return nil
		}
		if expected.Source != "" && got.Source == expected.Source {
			return nil
		}
	}
	value, err := json.Marshal(expected)
	if err != nil {
		return fmt.Errorf("marshal move marker: %w", err)
	}
	_, err = c.jira.CreateCommentWithProperties(ctx, issueKey, body, []jira.CommentProperty{{
		Key: movePropertyKey, Value: value,
	}})
	return err
}

func moveMarkerFromComment(comment jira.Comment) (moveMarker, bool) {
	for _, prop := range comment.Properties {
		if prop.Key != movePropertyKey {
			continue
		}
		var marker moveMarker
		if json.Unmarshal(prop.Value, &marker) == nil && (marker.Dest != "" || marker.Source != "") {
			return marker, true
		}
	}
	return moveMarker{}, false
}

func jiraDestBody(original Body, sourceKey string) string {
	footer := "Moved from " + sourceKey + ". Comments on the original were not copied."
	if strings.TrimSpace(string(original)) == "" {
		return footer
	}
	return strings.TrimRight(string(original), "\n") + "\n\n---\n\n" + footer
}

func splitJiraKey(key string) (string, int, error) {
	number, err := issueNumberFromKey(key)
	if err != nil {
		return "", 0, err
	}
	idx := strings.LastIndex(key, "-")
	return key[:idx], number, nil
}
