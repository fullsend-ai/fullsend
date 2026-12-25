package tracker

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/supersede"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// ForgeClient adapts a forge.Client to the tracker.Client interface. It
// works for both the GitHub and GitLab forge.Client implementations, since
// forge.Client already abstracts over the two — this adapter only needs to
// split the tracker's single "project" string back into the owner/repo
// pair that forge.Client expects, and convert forge.IssueComment's numeric
// ID to the string form tracker.Comment uses.
type ForgeClient struct {
	forge forge.Client
	// exactLabels makes label matching case-sensitive. GitHub label names
	// are case-insensitive, but GitLab allows labels that differ only by
	// case, so a GitLab client must compare names exactly.
	exactLabels bool
	// githubProject, when set, selects the GitHub project whose fields are
	// the issue's visible fields (see WithGitHubProject).
	githubProject *forge.GitHubProjectRef
	// instanceRoot is the path of the instance URL (a GitLab relative URL
	// root, lowercased, no trailing slash). MoveIssue strips exactly this
	// prefix from an issue's web URL before comparing the project path.
	instanceRoot string
}

// NewForgeClient returns a tracker.Client backed by fc.
func NewForgeClient(fc forge.Client) *ForgeClient {
	return &ForgeClient{forge: fc}
}

// WithExactLabels returns a copy of c that matches label names exactly
// (case-sensitively) in AddIssueLabel and RemoveIssueLabel, as GitLab
// requires. Without it, label names are matched without regard to case, as
// GitHub does.
func (c *ForgeClient) WithExactLabels() *ForgeClient {
	cp := *c
	cp.exactLabels = true
	return &cp
}

// WithInstanceURL returns a copy of c that knows the instance URL of its
// forge. The path of that URL (a GitLab relative URL root) is the only
// prefix MoveIssue ignores when it compares the project an issue reports in
// its web URL with the project the caller authorized.
func (c *ForgeClient) WithInstanceURL(instanceURL string) *ForgeClient {
	cp := *c
	cp.instanceRoot = ""
	if u, err := url.Parse(strings.TrimSpace(instanceURL)); err == nil {
		cp.instanceRoot = strings.ToLower(strings.TrimRight(u.Path, "/"))
	}
	return &cp
}

// sameLabel reports whether a and b name the same label for this client's
// provider.
func (c *ForgeClient) sameLabel(a, b string) bool {
	if c.exactLabels {
		return a == b
	}
	return strings.EqualFold(a, b)
}

// AuthenticatedUser returns the login the underlying forge client is
// authenticated as, so a caller can tell the bot's own comments from
// anyone else's.
func (c *ForgeClient) AuthenticatedUser(ctx context.Context) (string, error) {
	return c.forge.GetAuthenticatedUser(ctx)
}

// GetIssue implements Client by splitting project into owner/repo for the
// underlying forge call.
func (c *ForgeClient) GetIssue(ctx context.Context, project string, number int) (*Issue, error) {
	owner, repo, err := splitProject(project)
	if err != nil {
		return nil, err
	}
	issue, err := c.forge.GetIssue(ctx, owner, repo, number)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	var reporter *Person
	if issue.Author != "" {
		reporter = &Person{Name: issue.Author}
	}
	assignees := make([]Person, len(issue.Assignees))
	for i, login := range issue.Assignees {
		assignees[i] = Person{Name: login}
	}
	return &Issue{
		ID:            issue.ID,
		Number:        issue.Number,
		Title:         issue.Title,
		Body:          Body(issue.Body),
		URL:           issue.URL,
		Labels:        issue.Labels,
		IsPullRequest: issue.IsPullRequest,
		Confidential:  issue.Confidential,
		State:         issue.State,
		CreatedAt:     issue.CreatedAt,
		UpdatedAt:     issue.UpdatedAt,
		Reporter:      reporter,
		Assignees:     assignees,
	}, nil
}

// SearchIssuesByTitle implements TitleSearcher by splitting project into
// owner/repo for the forge's issue search.
func (c *ForgeClient) SearchIssuesByTitle(ctx context.Context, project string, q TitleQuery) (*TitleSearchResult, error) {
	owner, repo, err := splitProject(project)
	if err != nil {
		return nil, err
	}
	res, err := c.forge.SearchIssuesByTitle(ctx, owner, repo, forge.IssueTitleQuery{
		Terms:      q.Terms,
		State:      q.State,
		MaxResults: q.MaxResults,
	})
	if err != nil {
		return nil, wrapNotFound(err)
	}
	out := &TitleSearchResult{Issues: make([]Issue, len(res.Issues)), Complete: res.Complete}
	for i, issue := range res.Issues {
		out.Issues[i] = Issue{
			ID:     issue.ID,
			Number: issue.Number,
			Title:  issue.Title,
			URL:    issue.URL,
			State:  issue.State,
		}
	}
	return out, nil
}

// CreateIssue implements Client by splitting project into owner/repo for
// the underlying forge call. Issue type and parent are only implemented
// for Jira so far (GitHub and GitLab have their own equivalents, but
// they are not wired up yet), so a non-empty IssueType or Parent is
// rejected with ErrNotSupported instead of being silently dropped.
func (c *ForgeClient) CreateIssue(ctx context.Context, project, title string, body Body, opts CreateIssueOptions) (*Issue, error) {
	if opts.IssueType != "" {
		return nil, fmt.Errorf("tracker: issue type: %w (Jira only)", ErrNotSupported)
	}
	if opts.Parent != "" {
		return nil, fmt.Errorf("tracker: parent issue: %w (Jira only)", ErrNotSupported)
	}
	owner, repo, err := splitProject(project)
	if err != nil {
		return nil, err
	}
	issue, err := c.forge.CreateIssue(ctx, owner, repo, title, string(body))
	if err != nil {
		return nil, wrapNotFound(err)
	}
	return &Issue{
		ID:     issue.ID,
		Number: issue.Number,
		Title:  issue.Title,
		Body:   Body(issue.Body),
		URL:    issue.URL,
		Labels: issue.Labels,
	}, nil
}

// ListComments implements Client by splitting project into owner/repo for
// the underlying forge call.
func (c *ForgeClient) ListComments(ctx context.Context, project string, number int) ([]Comment, error) {
	owner, repo, err := splitProject(project)
	if err != nil {
		return nil, err
	}
	comments, err := c.forge.ListIssueComments(ctx, owner, repo, number)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	result := make([]Comment, len(comments))
	for i, fc := range comments {
		result[i] = fromForgeComment(fc)
	}
	return result, nil
}

// CreateComment implements Client by splitting project into owner/repo for
// the underlying forge call.
func (c *ForgeClient) CreateComment(ctx context.Context, project string, number int, body Body) (*Comment, error) {
	owner, repo, err := splitProject(project)
	if err != nil {
		return nil, err
	}
	comment, err := c.forge.CreateIssueComment(ctx, owner, repo, number, string(body))
	if err != nil {
		return nil, wrapNotFound(err)
	}
	result := fromForgeComment(*comment)
	return &result, nil
}

// UpdateComment implements Client. number is unused here: forge.Client's
// UpdateIssueComment takes only a comment ID, which is sufficient for
// GitHub (comment IDs are globally unique within the repo). GitLab
// actually needs the issue/MR IID to address a note directly — see
// gitlab.LiveClient.updateOrDeleteNote — but forge.Client's
// UpdateIssueComment doesn't expose one, so the GitLab path still falls
// back to that method's documented scan. Jira needs the issue key for an
// unrelated reason: it isn't a forge.Client implementation at all.
func (c *ForgeClient) UpdateComment(ctx context.Context, project string, number int, commentID string, body Body) error {
	owner, repo, err := splitProject(project)
	if err != nil {
		return err
	}
	id, err := strconv.Atoi(commentID)
	if err != nil {
		return fmt.Errorf("tracker: comment ID %q is not numeric: %w", commentID, err)
	}
	return wrapNotFound(c.forge.UpdateIssueComment(ctx, owner, repo, id, string(body)))
}

// DeleteComment implements Client by splitting project into owner/repo for
// the underlying forge call.
func (c *ForgeClient) DeleteComment(ctx context.Context, project string, number int, commentID string) error {
	owner, repo, err := splitProject(project)
	if err != nil {
		return err
	}
	id, err := strconv.Atoi(commentID)
	if err != nil {
		return fmt.Errorf("tracker: comment ID %q is not numeric: %w", commentID, err)
	}
	return wrapNotFound(c.forge.DeleteIssueComment(ctx, owner, repo, id))
}

// AddIssueLabel implements Labeler. It reads the issue first and sends no
// update when the label is already applied, so a repeated add changes
// nothing and fires no label event. GitHub and GitLab create a missing
// label definition when a label is applied to an issue by name, so no
// separate ensure step is needed. GitHub label names are matched without
// regard to case; a client built with WithExactLabels (GitLab) compares
// them exactly.
func (c *ForgeClient) AddIssueLabel(ctx context.Context, project string, number int, label string) error {
	owner, repo, err := splitProject(project)
	if err != nil {
		return err
	}
	issue, err := c.forge.GetIssue(ctx, owner, repo, number)
	if err != nil {
		return wrapNotFound(err)
	}
	if slices.ContainsFunc(issue.Labels, func(l string) bool { return c.sameLabel(l, label) }) {
		return nil
	}
	return wrapNotFound(c.forge.AddIssueLabels(ctx, owner, repo, number, label))
}

// RemoveIssueLabel implements Labeler. It reads the issue first, so a
// missing issue is reported as not found, and sends no update when the
// label is absent. GitHub label names are case-insensitive, so the label
// is matched without regard to case and removed under the name the issue
// carries (an exact match is preferred). A client built with
// WithExactLabels (GitLab) removes only an exact match, so a label that
// differs only by case is left alone. A label that disappears between the
// read and the removal counts as removed.
func (c *ForgeClient) RemoveIssueLabel(ctx context.Context, project string, number int, label string) error {
	owner, repo, err := splitProject(project)
	if err != nil {
		return err
	}
	issue, err := c.forge.GetIssue(ctx, owner, repo, number)
	if err != nil {
		return wrapNotFound(err)
	}
	applied := ""
	for _, l := range issue.Labels {
		if l == label {
			applied = l
			break
		}
		if applied == "" && c.sameLabel(l, label) {
			applied = l
		}
	}
	if applied == "" {
		return nil
	}
	err = c.forge.RemoveIssueLabel(ctx, owner, repo, number, applied)
	if forge.IsNotFound(err) {
		return nil
	}
	return err
}

// LabelExists implements LabelCatalog by asking the forge whether the
// repository or project has the label definition.
func (c *ForgeClient) LabelExists(ctx context.Context, project, label string) (bool, error) {
	owner, repo, err := splitProject(project)
	if err != nil {
		return false, err
	}
	return c.forge.LabelExists(ctx, owner, repo, label)
}

// EnsureLabel implements LabelCatalog. It creates the label definition
// with spec's metadata only when the forge does not have it; an existing
// label, including one created concurrently between the check and the
// create, is left unchanged.
func (c *ForgeClient) EnsureLabel(ctx context.Context, project, label string, spec LabelSpec) error {
	owner, repo, err := splitProject(project)
	if err != nil {
		return err
	}
	exists, err := c.forge.LabelExists(ctx, owner, repo, label)
	if err != nil || exists {
		return err
	}
	err = c.forge.CreateLabel(ctx, owner, repo, forge.LabelDefinition{
		Name:        label,
		Color:       spec.Color,
		Description: spec.Description,
	})
	if errors.Is(err, forge.ErrAlreadyExists) {
		return nil
	}
	return err
}

// AddIssueReaction implements Reactor by splitting project into owner/repo
// for the underlying forge call.
func (c *ForgeClient) AddIssueReaction(ctx context.Context, project string, number int, content string) (int64, error) {
	owner, repo, err := splitProject(project)
	if err != nil {
		return 0, err
	}
	return c.forge.AddIssueReaction(ctx, owner, repo, number, content)
}

// DeleteIssueReaction implements Reactor by splitting project into
// owner/repo for the underlying forge call.
func (c *ForgeClient) DeleteIssueReaction(ctx context.Context, project string, number int, reactionID int64) error {
	owner, repo, err := splitProject(project)
	if err != nil {
		return err
	}
	return c.forge.DeleteIssueReaction(ctx, owner, repo, number, reactionID)
}

// AddCommentReaction implements Reactor by splitting project into
// owner/repo for the underlying forge call.
func (c *ForgeClient) AddCommentReaction(ctx context.Context, project string, number int, commentID string, content string) (int64, error) {
	owner, repo, err := splitProject(project)
	if err != nil {
		return 0, err
	}
	id, err := strconv.Atoi(commentID)
	if err != nil {
		return 0, fmt.Errorf("tracker: comment ID %q is not numeric: %w", commentID, err)
	}
	return c.forge.AddIssueCommentReaction(ctx, owner, repo, id, content)
}

// DeleteCommentReaction implements Reactor by splitting project into
// owner/repo for the underlying forge call.
func (c *ForgeClient) DeleteCommentReaction(ctx context.Context, project string, number int, commentID string, reactionID int64) error {
	owner, repo, err := splitProject(project)
	if err != nil {
		return err
	}
	id, err := strconv.Atoi(commentID)
	if err != nil {
		return fmt.Errorf("tracker: comment ID %q is not numeric: %w", commentID, err)
	}
	return c.forge.DeleteIssueCommentReaction(ctx, owner, repo, id, reactionID)
}

// MinimizeSuperseded implements SupersededMinimizer with the same rules as
// sticky.MinimizeSuperseded (see supersede.Minimize). A forge that cannot
// minimize, such as GitLab, leaves the earlier comments visible.
func (c *ForgeClient) MinimizeSuperseded(ctx context.Context, project string, number int, marker string, newest *Comment, printer *ui.Printer) {
	owner, repo, err := splitProject(project)
	if err != nil {
		printer.StepWarn(fmt.Sprintf("Could not fold superseded results: %v", err))
		return
	}
	var fc *forge.IssueComment
	if newest != nil {
		// A non-numeric ID becomes 0, which minimizes nothing.
		id, err := strconv.Atoi(newest.ID)
		if err != nil {
			id = 0
		}
		fc = &forge.IssueComment{ID: id, Author: newest.Author, Body: string(newest.Body), HTMLURL: newest.HTMLURL}
	}
	supersede.Minimize(ctx, c.forge, owner, repo, number, marker, fc, printer)
}

// wrapNotFound translates a forge.ErrNotFound-satisfying error into one
// that also satisfies tracker.ErrNotFound, so ForgeClient upholds the
// Client interface's NotFound contract without leaking forge as part of
// tracker.Client's error surface. Non-NotFound errors, including nil,
// pass through unchanged.
func wrapNotFound(err error) error {
	if !forge.IsNotFound(err) {
		return err
	}
	return &notFoundError{err: err}
}

// notFoundError makes a forge error also satisfy tracker.IsNotFound
// without repeating "not found" in its message — the wrapped forge error's
// text already says that.
type notFoundError struct {
	err error
}

func (e *notFoundError) Error() string   { return e.err.Error() }
func (e *notFoundError) Unwrap() []error { return []error{ErrNotFound, e.err} }

func fromForgeComment(c forge.IssueComment) Comment {
	return Comment{
		ID:        strconv.Itoa(c.ID),
		HTMLURL:   c.HTMLURL,
		Body:      Body(c.Body),
		Author:    c.Author,
		CreatedAt: c.CreatedAt,
	}
}

// splitProject splits "group/subgroup/project" into owner="group/subgroup"
// and repo="project". GitHub projects are always single-level
// ("owner/repo"), which this also handles correctly since there's only one
// "/". GitLab projects may be nested under subgroups, hence splitting on
// the last "/" rather than the first.
//
// It returns an error if project doesn't split into a non-empty owner and
// a non-empty repo, so callers don't silently forward malformed values
// (e.g. missing owner or repo) into forge.Client calls that require both.
func splitProject(project string) (owner, repo string, err error) {
	idx := strings.LastIndex(project, "/")
	if idx < 0 {
		return "", "", fmt.Errorf("tracker: invalid project %q: expected \"owner/repo\"", project)
	}
	owner, repo = project[:idx], project[idx+1:]
	if owner == "" || repo == "" {
		return "", "", fmt.Errorf("tracker: invalid project %q: owner and repo must both be non-empty", project)
	}
	return owner, repo, nil
}
