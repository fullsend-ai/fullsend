package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// forgeTimestampFormats are the created/updated timestamp layouts the
// forges return: Jira Cloud's millisecond-offset form, and the RFC 3339
// GitHub and GitLab use. This is the one shared copy of the two-layout
// parser — the status comment timeline reads comment CreatedAt through
// ParseForgeTimestamp too (statuscomment.parseCommentTime) — so a future
// format change is one edit here, not one per copy (#9335).
// jirapoll/discover.go keeps its own unexported layouts: that copy
// predates this change and its integration is not stabilized yet.
var forgeTimestampFormats = []string{
	"2006-01-02T15:04:05.000-0700",
	time.RFC3339,
}

// ParseForgeTimestamp parses a created/updated timestamp a forge returns,
// covering both layouts in forgeTimestampFormats. Callers that treat an
// unparseable timestamp as "no time" compare the returned error and fall
// back to the zero time.
func ParseForgeTimestamp(s string) (time.Time, error) {
	for _, format := range forgeTimestampFormats {
		if t, err := time.Parse(format, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unparseable timestamp: %q", s)
}

// parseJiraTimestamp parses a Jira timestamp string.
func parseJiraTimestamp(s string) (time.Time, error) {
	return ParseForgeTimestamp(s)
}

// stickyPropertyKey is the Jira comment entity property key under which
// sticky-comment markers are stored. Using a namespaced key avoids
// collisions with other Jira apps.
const stickyPropertyKey = "fullsend.sticky-marker"

// statusPropertyKey stores run-status bookkeeping outside the visible Jira
// comment body. Jira renders HTML comments as text, unlike GitHub and GitLab.
const statusPropertyKey = "fullsend.agent-status"

// stickyMarkerProperty is object-shaped because Jira rejects top-level JSON
// strings in the properties array of the create-comment request.
type stickyMarkerProperty struct {
	Marker string `json:"marker"`
}

type statusCommentProperty struct {
	Marker   string `json:"marker"`
	Terminal bool   `json:"terminal"`
}

// jiraClient is the Jira API surface this adapter needs. Implemented by
// jira.LiveClient; faked in tests.
type jiraClient interface {
	AddIssueLabel(ctx context.Context, issueIDOrKey, label string) error
	RemoveIssueLabel(ctx context.Context, issueIDOrKey, label string) error
	ListProjectComponents(ctx context.Context, projectIDOrKey string) ([]jira.Component, error)
	AddIssueComponent(ctx context.Context, issueIDOrKey, name string, authorize func(project string) error) error
	RemoveIssueComponent(ctx context.Context, issueIDOrKey, name string, authorize func(project string) error) error
	LabelExists(ctx context.Context, label string) (bool, error)
	GetIssue(ctx context.Context, issueIDOrKey string) (*jira.Issue, error)
	CreateIssue(ctx context.Context, in jira.CreateIssueInput) (*jira.CreatedIssue, error)
	ListComments(ctx context.Context, issueIDOrKey string) ([]jira.Comment, error)
	ListCommentsWithCompleteness(ctx context.Context, issueIDOrKey string) ([]jira.Comment, bool, error)
	ListNewestComments(ctx context.Context, issueIDOrKey string, n int) ([]jira.Comment, int, error)
	SearchIssuesBounded(ctx context.Context, jql string, fields []string, maxResults int) ([]jira.Issue, bool, error)
	CreateComment(ctx context.Context, issueIDOrKey, body string) (*jira.Comment, error)
	CreateCommentWithProperties(ctx context.Context, issueIDOrKey, body string, properties []jira.CommentProperty) (*jira.Comment, error)
	UpdateComment(ctx context.Context, issueIDOrKey, commentID, body string) error
	SetCommentProperty(ctx context.Context, issueIDOrKey, commentID, propertyKey string, value any) error
	DeleteComment(ctx context.Context, issueIDOrKey, commentID string) error
	GetMyself(ctx context.Context) (*jira.User, error)
	LinkIssues(ctx context.Context, inwardIssueKey, outwardIssueKey, linkTypeName string) error
}

var _ jiraClient = (*jira.LiveClient)(nil)

// JiraClient adapts a Jira client to tracker.Client. project is a Jira
// project key (e.g. "PROJ"); (project, number) maps to the issue key
// "PROJ-123".
type JiraClient struct {
	jira    jiraClient
	baseURL string // for browse URLs: {baseURL}/browse/{key}
}

// NewJiraClient returns a tracker.Client backed by jc. baseURL is the
// Jira instance's base URL (e.g. "https://acme.atlassian.net"), used to
// build issue browse URLs. Returns an error if baseURL embeds credentials
// (https://user:token@host): those would otherwise propagate into every
// Issue.URL this client returns, which are commonly logged or displayed.
func NewJiraClient(jc jiraClient, baseURL string) (*JiraClient, error) {
	trimmed := strings.TrimRight(baseURL, "/")
	if err := jira.ValidateBaseURL(trimmed); err != nil {
		return nil, err
	}
	return &JiraClient{jira: jc, baseURL: trimmed}, nil
}

// AuthenticatedUser returns the account ID this client is authenticated
// as (GET /myself), so a caller can tell its own comments from anyone
// else's by Comment.Author.AccountID. Display names are not identities.
func (c *JiraClient) AuthenticatedUser(ctx context.Context) (string, error) {
	me, err := c.jira.GetMyself(ctx)
	if err != nil {
		return "", err
	}
	return me.AccountID, nil
}

// AuthenticatedAccountID implements tracker.CommentAuthorIdentity: the
// stable account ID behind Comment.AuthorID/EditorID, for callers that
// must decide whether a Jira comment is this account's before rewriting
// it. It is a separate method from AuthenticatedUser so a type assertion
// on the interface cannot accidentally match ForgeClient, whose
// AuthenticatedUser returns a login in a different identity namespace.
func (c *JiraClient) AuthenticatedAccountID(ctx context.Context) (string, error) {
	return c.AuthenticatedUser(ctx)
}

// issueKey builds a Jira issue key from a project key and issue number,
// e.g. issueKey("PROJ", 123) = "PROJ-123".
func issueKey(project string, number int) string {
	return fmt.Sprintf("%s-%d", project, number)
}

// GetIssue implements Client.
func (c *JiraClient) GetIssue(ctx context.Context, project string, number int) (*Issue, error) {
	key := issueKey(project, number)
	issue, err := c.jira.GetIssue(ctx, key)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	var issueType string
	if issue.Fields.IssueType != nil {
		issueType = issue.Fields.IssueType.Name
	}
	var containerID int64
	var projectKey string
	if issue.Fields.Project != nil {
		containerID = parseJiraID(issue.Fields.Project.ID)
		projectKey = issue.Fields.Project.Key
	}
	components := make([]string, len(issue.Fields.Components))
	for i, component := range issue.Fields.Components {
		components[i] = component.Name
	}
	canonicalKey := issue.Key
	if canonicalKey == "" {
		canonicalKey = key
	}
	assignees := []Person{}
	if a := jiraPerson(issue.Fields.Assignee); a != nil {
		assignees = append(assignees, *a)
	}
	var parent *IssueRef
	if p := issue.Fields.Parent; p != nil && p.Key != "" {
		parent = &IssueRef{Key: p.Key, Title: p.Fields.Summary, URL: c.baseURL + "/browse/" + p.Key}
	}
	links := []IssueLink{}
	for _, l := range issue.Fields.IssueLinks {
		link := IssueLink{Type: l.Type.Name}
		other := l.OutwardIssue
		if other != nil {
			link.Direction, link.Relation = "outward", l.Type.Outward
		} else {
			other = l.InwardIssue
			link.Direction, link.Relation = "inward", l.Type.Inward
		}
		if other == nil || other.Key == "" {
			continue
		}
		link.Issue = IssueRef{Key: other.Key, Title: other.Fields.Summary, URL: c.baseURL + "/browse/" + other.Key}
		links = append(links, link)
	}
	return &Issue{
		ID:           parseJiraID(issue.ID),
		ContainerID:  containerID,
		ProjectKey:   projectKey,
		Number:       number,
		Title:        issue.Fields.Summary,
		Body:         Body(jira.ADFToMarkdown(issue.Fields.Description)),
		URL:          c.baseURL + "/browse/" + canonicalKey,
		Labels:       issue.Fields.Labels,
		Components:   components,
		IssueType:    issueType,
		CustomFields: issue.Fields.CustomFields,
		Key:          canonicalKey,
		State:        jiraIssueState(issue.Fields.Status),
		Status:       issue.Fields.Status.Name,
		CreatedAt:    issue.Fields.Created,
		UpdatedAt:    issue.Fields.Updated,
		Reporter:     jiraPerson(issue.Fields.Reporter),
		Assignees:    assignees,
		Parent:       parent,
		Links:        links,
	}, nil
}

// jiraPerson converts a Jira user to a Person, or nil when Jira reported
// none (an unassigned issue's null assignee decodes to the zero User).
func jiraPerson(u jira.User) *Person {
	if u.AccountID == "" && u.DisplayName == "" {
		return nil
	}
	return &Person{Name: u.DisplayName, AccountID: u.AccountID}
}

// jiraIssueState derives Issue.State from a Jira status: closed when its
// category is "done", open for any other category, and empty when Jira
// reported no category.
func jiraIssueState(status jira.Status) string {
	switch status.StatusCategory.Key {
	case "":
		return ""
	case "done":
		return IssueStateClosed
	default:
		return IssueStateOpen
	}
}

// titleSearchFields are the issue fields SearchIssuesByTitle requests.
var titleSearchFields = []string{"summary", "status"}

// jqlString quotes s as a JQL string literal, escaping backslashes and
// double quotes.
func jqlString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// SearchIssuesByTitle implements TitleSearcher with a JQL search of
// project: one "summary ~" text clause per term, so Jira's text search
// requires every term, and a status category clause for an open (not
// Done) or closed (Done) state. The JQL is built here from plain words;
// callers never supply it. Results are ordered by creation so the cursor
// does not shift as issues are updated. The search index lags writes.
func (c *JiraClient) SearchIssuesByTitle(ctx context.Context, project string, q TitleQuery) (*TitleSearchResult, error) {
	clauses := []string{"project = " + jqlString(project)}
	for _, term := range q.Terms {
		clauses = append(clauses, "summary ~ "+jqlString(term))
	}
	switch q.State {
	case IssueStateOpen:
		clauses = append(clauses, "statusCategory != Done")
	case IssueStateClosed:
		clauses = append(clauses, "statusCategory = Done")
	case IssueStateAll:
	default:
		return nil, fmt.Errorf("tracker: unsupported issue state %q", q.State)
	}
	jql := strings.Join(clauses, " AND ") + " ORDER BY created ASC"
	issues, complete, err := c.jira.SearchIssuesBounded(ctx, jql, titleSearchFields, q.MaxResults)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	out := &TitleSearchResult{Issues: make([]Issue, len(issues)), Complete: complete}
	for i, issue := range issues {
		number, err := issueNumberFromKey(issue.Key)
		if err != nil {
			return nil, err
		}
		out.Issues[i] = Issue{
			ID:     parseJiraID(issue.ID),
			Number: number,
			Key:    issue.Key,
			Title:  issue.Fields.Summary,
			URL:    c.baseURL + "/browse/" + issue.Key,
			State:  jiraIssueState(issue.Fields.Status),
			Status: issue.Fields.Status.Name,
		}
	}
	return out, nil
}

// CreateIssue implements Client. opts.IssueType is required (Jira rejects
// a create without an issue type); opts.Parent, when set, makes the new
// issue a child (e.g. a sub-task) of that issue key. body is converted to
// ADF by the underlying client. The returned Issue.Number is parsed from
// the new issue key, so it addresses the issue as (project, number) like
// every other JiraClient method.
func (c *JiraClient) CreateIssue(ctx context.Context, project, title string, body Body, opts CreateIssueOptions) (*Issue, error) {
	if opts.IssueType == "" {
		return nil, fmt.Errorf("tracker: Jira requires an issue type to create an issue")
	}
	created, err := c.jira.CreateIssue(ctx, jira.CreateIssueInput{
		ProjectKey:  project,
		IssueType:   opts.IssueType,
		ParentKey:   opts.Parent,
		Summary:     title,
		Description: string(body),
	})
	if err != nil {
		return nil, wrapNotFound(err)
	}
	number, err := issueNumberFromKey(created.Key)
	if err != nil {
		return nil, err
	}
	return &Issue{
		ID:     parseJiraID(created.ID),
		Number: number,
		Title:  title,
		Body:   body,
		URL:    c.baseURL + "/browse/" + created.Key,
		Key:    created.Key,
	}, nil
}

// parseJiraID converts a Jira issue or project ID string to the immutable
// int64 identity. Jira returns positive numeric ID strings; an invalid value
// yields 0, which callers must treat as an unresolved identity rather than
// guessing (FR-002). jirapoll's poller-side equivalent reports its invalid
// ids via the event-skip warning.
func parseJiraID(id string) int64 {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n < 1 {
		log.Printf("WARNING: invalid Jira id %q, using 0", id)
		return 0
	}
	return n
}

// issueNumberFromKey returns the numeric part of a Jira issue key, e.g.
// issueNumberFromKey("PROJ-123") = 123.
func issueNumberFromKey(key string) (int, error) {
	idx := strings.LastIndex(key, "-")
	if idx <= 0 {
		return 0, fmt.Errorf("tracker: unexpected Jira issue key %q", key)
	}
	number, err := strconv.Atoi(key[idx+1:])
	if err != nil || number <= 0 {
		return 0, fmt.Errorf("tracker: unexpected Jira issue key %q", key)
	}
	return number, nil
}

// ListComments implements Client.
func (c *JiraClient) ListComments(ctx context.Context, project string, number int) ([]Comment, error) {
	key := issueKey(project, number)
	comments, err := c.jira.ListComments(ctx, key)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	result := make([]Comment, len(comments))
	for i, comment := range comments {
		result[i] = fromJiraComment(comment)
	}
	return result, nil
}

// ListCommentsWithCompleteness implements CompletenessCommentLister:
// complete is false when the Jira client's pagination cap stopped the
// listing with comments remaining.
func (c *JiraClient) ListCommentsWithCompleteness(ctx context.Context, project string, number int) ([]Comment, bool, error) {
	key := issueKey(project, number)
	comments, complete, err := c.jira.ListCommentsWithCompleteness(ctx, key)
	if err != nil {
		return nil, false, wrapNotFound(err)
	}
	result := make([]Comment, len(comments))
	for i, comment := range comments {
		result[i] = fromJiraComment(comment)
	}
	return result, complete, nil
}

// ListNewestComments implements NewestCommentLister: it reads the
// issue's comments newest-first, so the newest n are returned even when
// the issue has more comments than ListCommentsWithCompleteness can page.
func (c *JiraClient) ListNewestComments(ctx context.Context, project string, number int, n int) ([]Comment, int, error) {
	key := issueKey(project, number)
	comments, total, err := c.jira.ListNewestComments(ctx, key, n)
	if err != nil {
		return nil, 0, wrapNotFound(err)
	}
	result := make([]Comment, len(comments))
	for i, comment := range comments {
		result[i] = fromJiraComment(comment)
	}
	return result, total, nil
}

// ListJiraComments returns the raw jira.Comment objects (including
// entity properties) for use by FindCommentByMarkerProperty. This is
// separate from ListComments because the generic tracker.Comment type
// does not carry Jira-specific property data.
func (c *JiraClient) ListJiraComments(ctx context.Context, project string, number int) ([]jira.Comment, error) {
	key := issueKey(project, number)
	comments, err := c.jira.ListComments(ctx, key)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	return comments, nil
}

// CreateComment implements Client. The returned Comment's Body is
// ADFToMarkdown(comment.Body), the same representation ListComments uses,
// so tracker.Comment.Body has a stable meaning regardless of which method
// produced it.
func (c *JiraClient) CreateComment(ctx context.Context, project string, number int, body Body) (*Comment, error) {
	key := issueKey(project, number)
	comment, err := c.jira.CreateComment(ctx, key, string(body))
	if err != nil {
		return nil, wrapNotFound(err)
	}
	result := fromJiraComment(*comment)
	return &result, nil
}

// CreateStatusComment implements StatusCommentClient by storing run identity
// and terminal state in a Jira comment entity property.
func (c *JiraClient) CreateStatusComment(ctx context.Context, project string, number int, body Body, marker string, terminal bool) (*Comment, error) {
	key := issueKey(project, number)
	// statusCommentProperty contains only a string and bool, so marshaling
	// cannot fail.
	value, _ := json.Marshal(statusCommentProperty{Marker: marker, Terminal: terminal})
	comment, err := c.jira.CreateCommentWithProperties(ctx, key, string(body), []jira.CommentProperty{{
		Key: statusPropertyKey, Value: value,
	}})
	if err != nil {
		return nil, wrapNotFound(err)
	}
	result := fromJiraComment(*comment)
	return &result, nil
}

// UpdateStatusComment implements StatusCommentClient. The visible body is
// written first and the status property only after that write succeeded:
// writing the property first would tag the comment as the run's status
// comment even when the body update (or its Markdown→ADF conversion)
// fails or is rejected for size, leaving the agent's unchanged result
// classified as a status comment (#10275). A body-update failure means
// no property write happens at all, so the comment keeps whatever
// classification it had before.
func (c *JiraClient) UpdateStatusComment(ctx context.Context, project string, number int, commentID string, body Body, marker string, terminal bool) error {
	key := issueKey(project, number)
	if err := wrapNotFound(c.jira.UpdateComment(ctx, key, commentID, fitStatusBodyForJira(string(body)))); err != nil {
		return err
	}
	property := statusCommentProperty{Marker: marker, Terminal: terminal}
	if err := c.jira.SetCommentProperty(ctx, key, commentID, statusPropertyKey, property); err != nil {
		return fmt.Errorf("setting status property on comment %s of %s: %w", commentID, key, err)
	}
	return nil
}

// trimmedResultNotice ends the result content of a merged status body
// that was cut to fit Jira's comment size limit.
const trimmedResultNotice = "...(result trimmed to fit Jira's comment size limit)"

// fitStatusBodyForJira trims a merged status body so it fits under
// jira.MaxMarkdownBytes, the size at which jira.MarkdownToADF rejects
// input rather than storing a truncated comment — which is how a merged
// body near the cap would otherwise fail the whole merge (#10275).
//
// A merged body is the terminal status header, the agent's original
// result content, and the run-details <details> section, in that order.
// The trim always preserves the header (everything up to the first
// newline) and the runner-owned tail (from the last <details> block to
// the end — the run-details summary the merge builder appends last; a
// result that itself unfolds <details> blocks only makes that tail start
// earlier, preserving more) — but only while the frame around the tail
// (header, separators, trim notice, tail) itself fits the cap: a tail
// the frame cannot carry is trimmed away with the content, because a
// merge that still exceeds the cap fails the whole update, the very
// failure this trim exists to avoid. What gets cut is the original
// result content, from the bottom, at a line boundary; the cut content
// ends with trimmedResultNotice so a reader knows the merge posted a
// partial result. When the cut lands inside a fenced code block the
// fence is closed, and the closer's bytes are counted against the cap
// like any other kept byte: the assembled body never grows past the
// limit — overruns drop one more line of content and reassemble. Only
// bodies already over the limit take this path, so shorter updates
// round-trip byte-for-byte as before.
//
// A body with no newline has no header to preserve (and cannot be a
// merged body); it is returned unchanged so the conversion fails
// visibly rather than corrupting it.
func fitStatusBodyForJira(body string) string {
	if len(body) <= jira.MaxMarkdownBytes {
		return body
	}
	headEnd := strings.IndexByte(body, '\n')
	if headEnd < 0 {
		return body
	}
	// head: the status header plus the blank line separating it from
	// the result content.
	head := body[:headEnd+1]
	if strings.HasPrefix(body[headEnd+1:], "\n") {
		head = body[:headEnd+2]
	}
	// tail: from the last <details> block to the end, without its
	// leading blank line (that separator is re-added on assembly). A
	// tail is preserved only when the fixed frame around it fits the
	// cap even with no result content at all; otherwise it is ordinary
	// content and is trimmed with the rest.
	tail := ""
	if tailStart := strings.LastIndex(body, "\n\n<details>"); tailStart >= len(head) {
		if candidate := body[tailStart+2:]; len(head)+len(candidate)+2*len("\n\n")+len(trimmedResultNotice) <= jira.MaxMarkdownBytes {
			tail = candidate
		}
	}
	middle := body[len(head) : len(body)-len(tail)]
	// The result content keeps what fits between the separator lines
	// around it and the trim notice. The assembly is bounded by the cap:
	// a fence closer the kept block needs is part of the kept bytes, and
	// an assembly that still overshoots drops one more line of content
	// and reassembles.
	budget := jira.MaxMarkdownBytes - len(head) - len(tail) - 2*len("\n\n") - len(trimmedResultNotice)
	if budget < 0 {
		budget = 0
	}
	if budget > len(middle) {
		budget = len(middle)
	}
	for {
		for budget > 0 && middle[budget-1] != '\n' {
			budget-- // never cut a line in half (also keeps UTF-8 valid)
		}
		kept := strings.TrimRight(middle[:budget], "\n")
		if closer, open := unclosedFenceCloser(kept); open {
			// The cut can land inside a fenced code block; close the
			// fence so the trim notice and the run-details tail below
			// render outside it instead of being swallowed as code
			// content — and the closer's bytes count against the cap,
			// so the loop below drops another line when they push the
			// assembly back over.
			kept += "\n" + closer
		}
		out := head + kept + "\n\n" + trimmedResultNotice
		if tail != "" {
			out += "\n\n" + tail
		}
		if len(out) <= jira.MaxMarkdownBytes || budget == 0 {
			return out
		}
		// Still over the cap (the fence closer's bytes, or a frame that
		// crowds the content out): drop one more line of result content
		// and reassemble.
		budget = strings.LastIndexByte(middle[:budget-1], '\n') + 1
	}
}

// unclosedFenceCloser reports the closing delimiter line needed when
// body ends inside an unclosed fenced code block, and whether one is
// open at all. It recognizes the CommonMark subset that matters here:
// fences opened by a run of three or more backticks or tildes with up
// to three leading spaces of indentation (a backtick fence's info
// string cannot contain a backtick), closed only by a run of the
// opening character at least as long with no trailing content. Unlike
// statuscomment's container-aware openCodeFence it does not track list
// items; the trim is best effort for a body this large, and a mis-guessed
// cut only changes how the trimmed tail renders, never what the trim
// preserves.
func unclosedFenceCloser(body string) (closer string, open bool) {
	var (
		ch    byte
		width int
	)
	for body != "" {
		line := body
		if i := strings.IndexByte(body, '\n'); i >= 0 {
			line, body = body[:i], body[i+1:]
		} else {
			body = ""
		}
		trimmed := strings.TrimLeft(line, " ")
		if len(line)-len(trimmed) > 3 {
			continue // deeper indentation never opens or closes a fence
		}
		if ch != 0 {
			// Inside a fence: only a run of the opening character, at
			// least as long and alone on the line (besides indentation),
			// closes it.
			if t := strings.TrimRight(trimmed, " "); len(t) >= width && strings.TrimLeft(t, string(ch)) == "" {
				ch, width = 0, 0
			}
			continue
		}
		c, run, ok := fenceOpener(trimmed)
		if ok {
			ch, width = c, run
		}
	}
	if ch == 0 {
		return "", false
	}
	return strings.Repeat(string(ch), width), true
}

// fenceOpener reports whether line opens a fenced code block, returning
// the fence character and the delimiter run's length.
func fenceOpener(line string) (ch byte, run int, ok bool) {
	if len(line) < 3 || (line[0] != '`' && line[0] != '~') {
		return 0, 0, false
	}
	c := line[0]
	n := 0
	for n < len(line) && line[n] == c {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	if c == '`' && strings.ContainsAny(line[n:], "`") {
		return 0, 0, false // a backtick fence's info string cannot contain a backtick
	}
	return c, n, true
}

// FindStatusComment returns the first comment FindStatusComments matches
// by marker, with its terminal state — the one-comment form of the group
// scan, for callers that need only the first match. The reconciler uses
// the group form so a run's state is resolved within all of its comments
// (#9335).
func (c *JiraClient) FindStatusComment(ctx context.Context, project string, number int, marker string) (*Comment, bool, error) {
	matches, err := c.FindStatusComments(ctx, project, number, marker)
	if err != nil || len(matches) == 0 {
		return nil, false, err
	}
	return &matches[0].Comment, matches[0].Terminal, nil
}

// FindStatusComments implements StatusCommentClient. Property lookup is the
// primary path; visible-body scanning keeps pre-property comments compatible.
// The body scan only considers comments with no fullsend property whose
// body opens with marker (see legacyMarkdown and hasLegacyMarker). Every
// comment whose bookkeeping carries marker is returned, oldest first
// within each phase, so the caller resolves the run's state within the
// whole group (#9335): a merged result made terminal and a start comment
// a hard kill left non-terminal can both carry the marker.
func (c *JiraClient) FindStatusComments(ctx context.Context, project string, number int, marker string) ([]StatusCommentMatch, error) {
	key := issueKey(project, number)
	comments, err := c.jira.ListComments(ctx, key)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	var matches []StatusCommentMatch
	for i := range comments {
		for _, prop := range comments[i].Properties {
			if prop.Key != statusPropertyKey {
				continue
			}
			var stored statusCommentProperty
			if json.Unmarshal(prop.Value, &stored) == nil && stored.Marker == marker {
				matches = append(matches, StatusCommentMatch{
					Comment:  fromJiraComment(comments[i]),
					Terminal: stored.Terminal,
				})
			}
		}
	}
	for i := range comments {
		if body, ok := legacyMarkdown(comments[i]); ok && hasLegacyMarker(body, marker) {
			matches = append(matches, StatusCommentMatch{
				Comment:  fromJiraComment(comments[i]),
				Terminal: strings.Contains(body, "fullsend:status:terminal"),
			})
		}
	}
	return matches, nil
}

// IsStatusComment reports whether the comment is a run-status comment by
// Jira's own bookkeeping: a fullsend agent-status comment entity property,
// or the legacy body layout for pre-property comments (isStatusComment,
// the same reduction fromJiraComment fills into Comment.StatusProp, so
// the one-comment lookup and the listed form cannot drift). Timeline
// analysis reads the listed form and never calls this, so a completion
// costs one comment listing for the whole scan, not one per candidate
// (#9335). The legacy body check only matches a comment with no fullsend
// property whose body opens with a status marker, so agent text that
// quotes one is not counted.
func (c *JiraClient) IsStatusComment(ctx context.Context, project string, number int, commentID string) (bool, error) {
	key := issueKey(project, number)
	comments, err := c.jira.ListComments(ctx, key)
	if err != nil {
		return false, wrapNotFound(err)
	}
	for i := range comments {
		if comments[i].ID != commentID {
			continue
		}
		return isStatusComment(comments[i]), nil
	}
	return false, nil
}

// isStatusComment is the single reduction that decides whether a Jira
// comment is a run-status comment: a fullsend agent-status comment entity
// property, or — only for a comment carrying no fullsend property at all —
// the legacy body layout, a body that opens with the status marker.
// fromJiraComment fills the result into Comment.StatusProp for every
// listed comment and IsStatusComment reads it for one comment, so the
// scan and the lookup answer identically (#9335).
func isStatusComment(c jira.Comment) bool {
	for _, prop := range c.Properties {
		if prop.Key == statusPropertyKey {
			return true
		}
	}
	body, ok := legacyMarkdown(c)
	return ok && hasLegacyMarker(body, StatusMarkerOpener)
}

// CreateCommentWithMarker creates a comment with the sticky marker
// stored as a Jira comment entity property instead of embedded in the
// visible ADF body. This keeps implementation bookkeeping out of the
// user-visible conversation on Jira (which lacks HTML comments and
// would render the marker as plain text).
func (c *JiraClient) CreateCommentWithMarker(ctx context.Context, project string, number int, body Body, marker string) (*Comment, error) {
	key := issueKey(project, number)
	markerValue, err := json.Marshal(stickyMarkerProperty{Marker: marker})
	if err != nil {
		return nil, fmt.Errorf("marshal sticky marker: %w", err)
	}
	props := []jira.CommentProperty{
		{Key: stickyPropertyKey, Value: markerValue},
	}
	comment, err := c.jira.CreateCommentWithProperties(ctx, key, string(body), props)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	result := fromJiraComment(*comment)
	return &result, nil
}

// stickyMarkerOf returns the sticky marker the posting door stored on c
// as a comment entity property, exactly as the door chose it — run scope
// included — or "" when the comment carries no sticky property.
// fromJiraComment fills the result into Comment.StoredMarker for every
// listed comment, so timeline analysis reads the run-affine claim text on
// Jira — where the other trackers read the body — from the listing it
// already made, with no per-comment call (#9335). A comment with no
// property keeps the legacy body-embedded marker, which the caller still
// reads from the body, so "" never hides a legacy claim.
func stickyMarkerOf(c jira.Comment) string {
	for _, prop := range c.Properties {
		if prop.Key != stickyPropertyKey {
			continue
		}
		var stored stickyMarkerProperty
		if json.Unmarshal(prop.Value, &stored) == nil {
			return stored.Marker
		}
		return ""
	}
	return ""
}

// FindCommentByMarkerProperty returns the first comment that carries
// the sticky marker as a comment entity property, or nil if none is
// found. This is the property-based equivalent of the body-scanning
// approach used for GitHub/GitLab.
//
// If no property match is found, a legacy fallback scans comment bodies
// for the marker string (the old behavior before property-based storage).
// It only matches a comment that carries no fullsend property and whose
// body opens with the marker, the layout legacy comments were written in,
// so another comment that quotes the marker is never picked.
func (c *JiraClient) FindCommentByMarkerProperty(comments []jira.Comment, marker string) *jira.Comment {
	// Primary: match by entity property.
	for i := range comments {
		if hasStickyMarkerProperty(comments[i], marker) {
			return &comments[i]
		}
	}
	// Legacy fallback: match by body text for pre-property comments.
	for i := range comments {
		if md, ok := legacyMarkdown(comments[i]); ok && hasLegacyMarker(md, marker) {
			return &comments[i]
		}
	}
	return nil
}

// hasStickyMarkerProperty reports whether c carries a sticky marker
// property whose value decodes and matches marker. Mere presence of the
// property key, a malformed value, or a different marker is not a match.
// The stored value is the marker exactly as the posting door chose it,
// run scope included, so a lookup accepts the whole marker family — the
// exact form, the plain base older CLIs stored, and any run's scoped
// form of it (#10277, #9335); the stored value is never rewritten, so no
// speculative scope is ever recorded.
func hasStickyMarkerProperty(c jira.Comment, marker string) bool {
	markerBase, _ := UnscopeMarker(marker)
	for _, prop := range c.Properties {
		if prop.Key != stickyPropertyKey {
			continue
		}
		var stored stickyMarkerProperty
		if json.Unmarshal(prop.Value, &stored) != nil || stored.Marker == "" {
			continue
		}
		if stored.Marker == marker {
			return true
		}
		storedBase, _ := UnscopeMarker(stored.Marker)
		if storedBase == markerBase && markerBase != "" {
			return true
		}
	}
	return false
}

// fullsendPropertyPrefix is the key prefix shared by every comment entity
// property fullsend writes (stickyPropertyKey, statusPropertyKey).
const fullsendPropertyPrefix = "fullsend."

// legacyMarkdown returns c's visible body as Markdown, with leading
// whitespace trimmed, for the legacy body-embedded marker checks. ok is
// false when c carries any fullsend comment property: such a comment was
// written under the property-based scheme, so a marker in its body is
// agent- or runner-written text, never the comment's own marker.
func legacyMarkdown(c jira.Comment) (md string, ok bool) {
	for _, prop := range c.Properties {
		if strings.HasPrefix(prop.Key, fullsendPropertyPrefix) {
			return "", false
		}
	}
	return strings.TrimLeftFunc(jira.ADFToMarkdown(c.Body), unicode.IsSpace), true
}

// hasLegacyMarker reports whether md (from legacyMarkdown) opens with
// marker, the layout the body-embedded scheme wrote: the marker first,
// the content after it. Matching only that position keeps a marker
// quoted inside agent-written text from identifying the comment.
func hasLegacyMarker(md, marker string) bool {
	return marker != "" && strings.HasPrefix(md, marker)
}

// UpdateComment implements Client. Unlike GitHub/GitLab, Jira's
// update-comment endpoint needs the issue key, which is why number is
// part of the signature here.
func (c *JiraClient) UpdateComment(ctx context.Context, project string, number int, commentID string, body Body) error {
	key := issueKey(project, number)
	return wrapNotFound(c.jira.UpdateComment(ctx, key, commentID, string(body)))
}

// DeleteComment implements Client.
func (c *JiraClient) DeleteComment(ctx context.Context, project string, number int, commentID string) error {
	key := issueKey(project, number)
	return wrapNotFound(c.jira.DeleteComment(ctx, key, commentID))
}

// LinkIssues implements Linker. The from issue is sent as Jira's
// inwardIssue and the to issue as its outwardIssue, so Jira records the
// link in the link type's outward direction: for "Blocks", the from issue
// blocks the to issue.
func (c *JiraClient) LinkIssues(ctx context.Context, fromProject string, fromNumber int, toProject string, toNumber int, linkType string) error {
	return wrapNotFound(c.jira.LinkIssues(ctx, issueKey(fromProject, fromNumber), issueKey(toProject, toNumber), linkType))
}

// fromJiraComment converts a jira.Comment to a tracker.Comment. HTMLURL is
// deliberately left empty: Jira's comment permalink format isn't confirmed
// against real Jira Cloud behavior, so rather than guess at a URL shape
// that might be wrong, it's left unset instead of risking a broken link.
//
// Author is UpdateAuthor when the comment has been edited, not Author:
// someone with Edit-All-Comments can rewrite another user's comment, and
// this is adapted from jirapoll/discover.go's attribute-to-the-editor
// logic (ADR 0054) so edited content isn't misattributed to the original
// author. Note that tracker.Comment.Author is a display name only —
// unlike jirapoll, which authorizes on the stable AccountID — so
// AuthorID and EditorID carry the stable account identifiers (original
// author, and last editor) for callers that must make authorization
// decisions; a caller comparing display names instead is trusting a
// value any account can pick.
//
// EditorID is filled more broadly than the Author attribution, because
// authorization must fail closed where attribution may stay with the
// heuristic: a different account named as UpdateAuthor is proof of a
// foreign edit even when commentEdited's timestamp gate cannot confirm
// it, and an edit the timestamps do confirm whose UpdateAuthor resolved
// to no account ID (an anonymized or deleted editor) is "edited, editor
// unknown" — EditorIdentityMissing — not "unedited" (#9335).
func fromJiraComment(c jira.Comment) Comment {
	author := c.Author.DisplayName
	if commentEdited(c) {
		author = c.UpdateAuthor.DisplayName
	}
	editorID := ""
	switch {
	case c.UpdateAuthor.AccountID != "":
		if c.UpdateAuthor.AccountID != c.Author.AccountID || commentEdited(c) {
			editorID = c.UpdateAuthor.AccountID
		}
	case timestampsConfirmEdit(c):
		editorID = EditorIdentityMissing
	}
	return Comment{
		ID:        c.ID,
		Body:      Body(jira.ADFToMarkdown(c.Body)),
		Author:    author,
		AuthorID:  c.Author.AccountID,
		EditorID:  editorID,
		CreatedAt: c.Created,
		// The two fullsend markers live in comment entity properties,
		// which the listing already carried here: filling them keeps a
		// timeline scan that listed the comments from re-listing them
		// once per candidate (#9335), the same reason AuthorID and
		// EditorID are populated above.
		StatusProp:   isStatusComment(c),
		StoredMarker: stickyMarkerOf(c),
	}
}

// commentEdited reports whether c has genuinely been edited since
// creation. UpdateAuthor.AccountID alone is Jira's signal for this
// (observed Cloud behavior, not a documented contract — see
// jirapoll/discover.go's identical hedge), so this additionally requires
// Updated to parse and be after Created, mirroring jirapoll's own
// edit-detection gate for defense in depth against that signal alone
// being wrong.
func commentEdited(c jira.Comment) bool {
	if c.UpdateAuthor.AccountID == "" {
		return false
	}
	return timestampsConfirmEdit(c)
}

// timestampsConfirmEdit reports whether c's timestamps alone prove an
// edit: Updated parses and is strictly after Created. It is the
// editor-identity half of the edit evidence, usable even when
// UpdateAuthor resolved to no account ID.
func timestampsConfirmEdit(c jira.Comment) bool {
	created, err := parseJiraTimestamp(c.Created)
	if err != nil {
		return false
	}
	updated, err := parseJiraTimestamp(c.Updated)
	if err != nil {
		return false
	}
	return updated.After(created)
}

// AddIssueLabel adds a label to a Jira work item, preserving existing labels.
// It implements Labeler; an already present label sends no update.
func (c *JiraClient) AddIssueLabel(ctx context.Context, project string, number int, label string) error {
	return c.jira.AddIssueLabel(ctx, issueKey(project, number), label)
}

// RemoveIssueLabel removes a label from a Jira work item, preserving the
// other labels. It implements Labeler; an absent label sends no update.
func (c *JiraClient) RemoveIssueLabel(ctx context.Context, project string, number int, label string) error {
	return c.jira.RemoveIssueLabel(ctx, issueKey(project, number), label)
}

// ListProjectComponents implements Componenter. project is a Jira project
// key.
func (c *JiraClient) ListProjectComponents(ctx context.Context, project string) ([]Component, error) {
	components, err := c.jira.ListProjectComponents(ctx, project)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	result := make([]Component, len(components))
	for i, component := range components {
		result[i] = Component{ID: component.ID, Name: component.Name, Description: component.Description}
	}
	return result, nil
}

// AddIssueComponent adds a project component to a Jira work item,
// preserving its other components. It implements Componenter; an already
// present component sends no update, and a component the issue's project
// does not define is an error satisfying IsNotFound. authorize is applied
// as described on Componenter.
func (c *JiraClient) AddIssueComponent(ctx context.Context, project string, number int, component string, authorize ProjectAuthorizer) error {
	return wrapNotFound(c.jira.AddIssueComponent(ctx, issueKey(project, number), component, authorize))
}

// RemoveIssueComponent removes a component from a Jira work item,
// preserving its other components. It implements Componenter; an absent
// component sends no update. authorize is applied as described on
// Componenter.
func (c *JiraClient) RemoveIssueComponent(ctx context.Context, project string, number int, component string, authorize ProjectAuthorizer) error {
	return wrapNotFound(c.jira.RemoveIssueComponent(ctx, issueKey(project, number), component, authorize))
}

// LabelExists implements LabelCatalog. Jira labels have no per-project
// definition, so a label exists when it is already used on the site;
// project is not consulted.
func (c *JiraClient) LabelExists(ctx context.Context, _ string, label string) (bool, error) {
	return c.jira.LabelExists(ctx, label)
}

// EnsureLabel implements LabelCatalog. Jira labels need no definition and
// carry no color or description, so there is nothing to create: the label
// is recorded when it is first applied.
func (c *JiraClient) EnsureLabel(context.Context, string, string, LabelSpec) error {
	return nil
}
