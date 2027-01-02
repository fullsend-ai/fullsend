package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// FakeJiraClient is an in-memory fake implementing the jiraClient
// interface, exported (unlike its ecosystem forge.FakeClient
// counterpart, which lives alongside it) so tests in other packages can
// exercise tracker.Client's Jira path — including its real
// jira.MarkdownToADF/ADFToMarkdown round-trip — without a live Jira
// instance. CreateComment/UpdateComment store the body as real ADF
// (mirroring Jira echoing back what it stored), so ListComments/GetIssue
// read it back through the same escaping/decoding logic a live Jira
// instance would apply.
type FakeJiraClient struct {
	Issues   map[string]*jira.Issue
	Comments map[string][]jira.Comment
	// ProjectIDs supplies immutable project IDs for created issue reads.
	ProjectIDs map[string]string

	// CommentProperties maps "issueKey/commentID" to a map of
	// propertyKey -> value, mirroring Jira's per-comment entity
	// property store.
	CommentProperties map[string]map[string]json.RawMessage

	// GetIssueError, when non-nil, is returned by GetIssue once
	// GetIssueErrorAfter reads have succeeded (0 fails the first).
	// GetIssueReads counts the reads that succeeded, including the ones
	// other fake methods make through GetIssue.
	GetIssueError      error
	GetIssueErrorAfter int
	GetIssueReads      int

	// ListCommentsError, when non-nil, is returned by ListComments and
	// the listings built on it.
	ListCommentsError error

	// CommentListCalls counts ListComments calls. Tests use it to pin
	// that a timeline scan costs one listing for the whole pass, not one
	// per candidate comment (#9335).
	CommentListCalls int

	CreatedBody      string
	UpdatedIssueKey  string
	UpdatedCommentID string
	UpdatedBody      string

	// CreatedIssues records every CreateIssue input, in call order.
	// CreateIssueError, when non-nil, is returned by CreateIssue.
	CreatedIssues    []jira.CreateIssueInput
	CreateIssueError error

	// CreateCommentError, when non-nil, is returned by
	// CreateCommentWithProperties.
	CreateCommentError error

	// ApplyTransitionError, when non-nil, is returned by ApplyTransition.
	ApplyTransitionError error

	// PropertyError, when non-nil, is returned by SetCommentProperty
	// to simulate permission failures.
	PropertyError error

	// PropertyWrites counts SetCommentProperty calls, including ones
	// that fail with PropertyError.
	PropertyWrites int

	// UpdateError, when non-nil, is returned by UpdateComment to
	// simulate update failures.
	UpdateError error

	// Myself is the account GetMyself returns and new comments are
	// authored by; the zero value means FakeJiraBot. MyselfError, when
	// non-nil, is returned by GetMyself.
	Myself      jira.User
	MyselfError error

	// Links records every LinkIssues call in order. LinkError, when
	// non-nil, is returned by LinkIssues instead of recording the link.
	Links     []FakeJiraLink
	LinkError error

	// LabelWrites counts label adds and removes that changed an issue.
	// LabelError, when non-nil, is returned instead of making such a
	// change.
	LabelWrites int
	LabelError  error

	// ProjectComponents maps a project key to the components the project
	// defines. ListProjectComponents reports a project missing from the
	// map as not found.
	ProjectComponents map[string][]jira.Component
	// ComponentWrites counts component adds and removes that changed an
	// issue. ComponentError, when non-nil, is returned instead of making
	// such a change.
	ComponentWrites int
	ComponentError  error

	// CatalogLabels lists labels LabelExists reports in addition to the
	// labels on Issues. CatalogError, when non-nil, is returned by
	// LabelExists.
	CatalogLabels []string
	CatalogError  error

	// FieldState holds the field definitions, values, and issue entity
	// properties the field API (ListFields, UpdateIssueFields, ...) reads
	// and writes. See FakeJiraFields.
	FieldState *FakeJiraFields

	// IncompleteComments lists issue keys whose comment listing
	// ListCommentsWithCompleteness reports as incomplete, as when the
	// live client's page cap stops it.
	IncompleteComments map[string]bool
	// IncompleteCommentsRead, for an issue in IncompleteComments, is how
	// many of its oldest comments the incomplete listing returns (0: all).
	IncompleteCommentsRead map[string]int

	// SearchResults are the issues SearchIssuesBounded returns, whatever
	// the JQL, up to its maxResults. SearchIncomplete makes it report an
	// incomplete search even within that bound; SearchError, when
	// non-nil, is returned instead. Searches records every call.
	SearchResults    []jira.Issue
	SearchIncomplete bool
	SearchError      error
	Searches         []FakeJiraSearch
}

// FakeJiraSearch is a search recorded by FakeJiraClient.SearchIssuesBounded.
type FakeJiraSearch struct {
	JQL        string
	Fields     []string
	MaxResults int
}

// FakeJiraLink is an issue link recorded by FakeJiraClient.LinkIssues.
type FakeJiraLink struct {
	Type         string
	InwardIssue  string
	OutwardIssue string
}

// FakeJiraBot is the account a FakeJiraClient posts as by default.
var FakeJiraBot = jira.User{AccountID: "fake-bot-account-id", DisplayName: "fullsend-bot"}

func (f *FakeJiraClient) myself() jira.User {
	if f.Myself.AccountID == "" && f.Myself.DisplayName == "" {
		return FakeJiraBot
	}
	return f.Myself
}

func (f *FakeJiraClient) GetMyself(_ context.Context) (*jira.User, error) {
	if f.MyselfError != nil {
		return nil, f.MyselfError
	}
	me := f.myself()
	return &me, nil
}

func (f *FakeJiraClient) GetIssue(_ context.Context, issueIDOrKey string) (*jira.Issue, error) {
	if f.GetIssueError != nil && f.GetIssueReads >= f.GetIssueErrorAfter {
		return nil, f.GetIssueError
	}
	issue, ok := f.Issues[issueIDOrKey]
	if !ok {
		return nil, fmt.Errorf("get issue %s: %w", issueIDOrKey, forge.ErrNotFound)
	}
	f.GetIssueReads++
	return issue, nil
}

// CreateIssue stores a new issue under the first unused key
// "<ProjectKey>-<n>" (n counting up from 1), with its description stored
// as real ADF so GetIssue reads it back the way a live Jira instance would.
func (f *FakeJiraClient) CreateIssue(_ context.Context, in jira.CreateIssueInput) (*jira.CreatedIssue, error) {
	if f.CreateIssueError != nil {
		return nil, f.CreateIssueError
	}
	f.CreatedIssues = append(f.CreatedIssues, in)
	var description any
	if strings.TrimSpace(in.Description) != "" {
		adf, err := jira.MarkdownToADF(in.Description)
		if err != nil {
			return nil, err
		}
		description = adf
	}
	if f.Issues == nil {
		f.Issues = make(map[string]*jira.Issue)
	}
	n := 1
	for f.Issues[fmt.Sprintf("%s-%d", in.ProjectKey, n)] != nil {
		n++
	}
	key := fmt.Sprintf("%s-%d", in.ProjectKey, n)
	issueType := &jira.IssueType{}
	isID := in.IssueType != ""
	for _, r := range in.IssueType {
		if r < '0' || r > '9' {
			isID = false
			break
		}
	}
	if isID {
		issueType.ID = in.IssueType
	} else {
		issueType.Name = in.IssueType
	}
	f.Issues[key] = &jira.Issue{
		ID:  fmt.Sprintf("%d", 10000+len(f.CreatedIssues)),
		Key: key,
		Fields: jira.IssueFields{
			Summary: in.Summary, Description: description, IssueType: issueType,
			Project: &jira.ProjectRef{ID: f.ProjectIDs[in.ProjectKey], Key: in.ProjectKey},
			Status:  jira.Status{Name: "To Do", StatusCategory: jira.StatusCategory{Key: "new"}},
		},
	}
	return &jira.CreatedIssue{ID: fmt.Sprintf("%d", 10000+len(f.CreatedIssues)), Key: key}, nil
}

func (f *FakeJiraClient) ListComments(_ context.Context, issueIDOrKey string) ([]jira.Comment, error) {
	f.CommentListCalls++
	if f.ListCommentsError != nil {
		return nil, f.ListCommentsError
	}
	comments := f.Comments[issueIDOrKey]
	// Attach properties to each comment, mirroring the
	// ?expand=properties behavior of the real API.
	result := make([]jira.Comment, len(comments))
	copy(result, comments)
	for i := range result {
		propKey := issueIDOrKey + "/" + result[i].ID
		if props, ok := f.CommentProperties[propKey]; ok {
			for k, v := range props {
				result[i].Properties = append(result[i].Properties, jira.CommentProperty{
					Key:   k,
					Value: v,
				})
			}
		}
	}
	return result, nil
}

// ListCommentsWithCompleteness returns ListComments, complete unless
// IncompleteComments lists the issue.
func (f *FakeJiraClient) ListCommentsWithCompleteness(ctx context.Context, issueIDOrKey string) ([]jira.Comment, bool, error) {
	comments, err := f.ListComments(ctx, issueIDOrKey)
	if n := f.IncompleteCommentsRead[issueIDOrKey]; f.IncompleteComments[issueIDOrKey] && n > 0 && n < len(comments) {
		comments = comments[:n]
	}
	return comments, !f.IncompleteComments[issueIDOrKey], err
}

// ListNewestComments returns the newest n comments of the issue, oldest
// first, and the issue's total comment count.
func (f *FakeJiraClient) ListNewestComments(ctx context.Context, issueIDOrKey string, n int) ([]jira.Comment, int, error) {
	comments, err := f.ListComments(ctx, issueIDOrKey)
	total := len(comments)
	if n < total {
		comments = comments[total-n:]
	}
	return comments, total, err
}

// SearchIssuesBounded records the search and returns SearchResults (see
// FakeJiraClient.SearchResults).
func (f *FakeJiraClient) SearchIssuesBounded(_ context.Context, jql string, fields []string, maxResults int) ([]jira.Issue, bool, error) {
	f.Searches = append(f.Searches, FakeJiraSearch{JQL: jql, Fields: slices.Clone(fields), MaxResults: maxResults})
	if f.SearchError != nil {
		return nil, false, f.SearchError
	}
	issues := slices.Clone(f.SearchResults)
	complete := !f.SearchIncomplete
	if len(issues) > maxResults {
		issues, complete = issues[:maxResults], false
	}
	return issues, complete, nil
}

func (f *FakeJiraClient) CreateComment(ctx context.Context, issueIDOrKey, body string) (*jira.Comment, error) {
	return f.CreateCommentWithProperties(ctx, issueIDOrKey, body, nil)
}

func (f *FakeJiraClient) CreateCommentWithProperties(_ context.Context, issueIDOrKey, body string, properties []jira.CommentProperty) (*jira.Comment, error) {
	if f.CreateCommentError != nil {
		return nil, f.CreateCommentError
	}
	f.CreatedBody = body
	adf, err := jira.MarkdownToADF(body) // mirrors Jira echoing back the ADF it stored
	if err != nil {
		return nil, err
	}
	comment := jira.Comment{
		ID:      fmt.Sprintf("%d", len(f.Comments[issueIDOrKey])+1),
		Body:    adf,
		Author:  f.myself(),
		Created: "2026-08-06T00:00:00.000+0000",
	}
	if f.Comments == nil {
		f.Comments = make(map[string][]jira.Comment)
	}
	f.Comments[issueIDOrKey] = append(f.Comments[issueIDOrKey], comment)

	// Store properties if provided.
	if len(properties) > 0 {
		if f.CommentProperties == nil {
			f.CommentProperties = make(map[string]map[string]json.RawMessage)
		}
		propKey := issueIDOrKey + "/" + comment.ID
		if f.CommentProperties[propKey] == nil {
			f.CommentProperties[propKey] = make(map[string]json.RawMessage)
		}
		for _, p := range properties {
			f.CommentProperties[propKey][p.Key] = p.Value
		}
	}

	return &comment, nil
}

func (f *FakeJiraClient) UpdateComment(_ context.Context, issueIDOrKey, commentID, body string) error {
	if f.UpdateError != nil {
		return f.UpdateError
	}
	f.UpdatedIssueKey = issueIDOrKey
	f.UpdatedCommentID = commentID
	f.UpdatedBody = body
	adf, err := jira.MarkdownToADF(body) // mirrors Jira echoing back the ADF it stored
	if err != nil {
		return err
	}
	for i, c := range f.Comments[issueIDOrKey] {
		if c.ID == commentID {
			f.Comments[issueIDOrKey][i].Body = adf
			break
		}
	}
	return nil
}

func (f *FakeJiraClient) SetCommentProperty(_ context.Context, issueIDOrKey, commentID, propertyKey string, value any) error {
	f.PropertyWrites++
	if f.PropertyError != nil {
		return f.PropertyError
	}
	if f.CommentProperties == nil {
		f.CommentProperties = make(map[string]map[string]json.RawMessage)
	}
	propKey := issueIDOrKey + "/" + commentID
	if f.CommentProperties[propKey] == nil {
		f.CommentProperties[propKey] = make(map[string]json.RawMessage)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	f.CommentProperties[propKey][propertyKey] = raw
	return nil
}

func (f *FakeJiraClient) DeleteComment(_ context.Context, issueIDOrKey, commentID string) error {
	comments := f.Comments[issueIDOrKey]
	for i, c := range comments {
		if c.ID == commentID {
			f.Comments[issueIDOrKey] = append(comments[:i], comments[i+1:]...)
			return nil
		}
	}
	return fmt.Errorf("delete comment %s on %s: %w", commentID, issueIDOrKey, forge.ErrNotFound)
}

func (f *FakeJiraClient) LinkIssues(_ context.Context, inwardIssueKey, outwardIssueKey, linkTypeName string) error {
	if f.LinkError != nil {
		return f.LinkError
	}
	f.Links = append(f.Links, FakeJiraLink{Type: linkTypeName, InwardIssue: inwardIssueKey, OutwardIssue: outwardIssueKey})
	return nil
}

// ListTransitions returns a Done transition when the issue is not already
// in the done category, so TransitionIssue StateClosed can close it.
func (f *FakeJiraClient) ListTransitions(ctx context.Context, issueIDOrKey string) ([]jira.Transition, error) {
	issue, err := f.GetIssue(ctx, issueIDOrKey)
	if err != nil {
		return nil, err
	}
	if issue.Fields.Status.StatusCategory.Key == "done" {
		return nil, nil
	}
	return []jira.Transition{{
		ID:   "31",
		Name: "Done",
		To:   jira.Status{ID: "10001", Name: "Done", StatusCategory: jira.StatusCategory{Key: "done"}},
	}}, nil
}

// ApplyTransition sets the issue status to the transition's target.
func (f *FakeJiraClient) ApplyTransition(ctx context.Context, issueIDOrKey string, tr jira.Transition, _ map[string]any, comment string) error {
	if f.ApplyTransitionError != nil {
		return f.ApplyTransitionError
	}
	issue, err := f.GetIssue(ctx, issueIDOrKey)
	if err != nil {
		return err
	}
	issue.Fields.Status = tr.To
	if comment != "" {
		_, err = f.CreateComment(ctx, issueIDOrKey, comment)
	}
	return err
}

var _ jiraClient = (*FakeJiraClient)(nil)
var _ jiraTransitions = (*FakeJiraClient)(nil)

// NewFakeJiraClient returns a tracker.Client backed by an in-memory fake
// that round-trips comment bodies through the real
// jira.MarkdownToADF/ADFToMarkdown conversions, for tests that need to
// exercise Jira-specific markdown quirks (e.g. mdEscaper) without a live
// Jira instance.
func NewFakeJiraClient(baseURL string) (*JiraClient, error) {
	return NewJiraClient(&FakeJiraClient{}, baseURL)
}

// NewFakeJiraClientWithFake returns both the tracker.Client and the
// underlying FakeJiraClient, giving tests access to the fake's control
// fields (e.g. PropertyError for permission failure simulation).
func NewFakeJiraClientWithFake(baseURL string) (*JiraClient, *FakeJiraClient, error) {
	fc := &FakeJiraClient{}
	tc, err := NewJiraClient(fc, baseURL)
	if err != nil {
		return nil, nil, err
	}
	return tc, fc, nil
}

// AddIssueLabel mirrors Jira's additive label operation. An already present
// label is left alone and not counted in LabelWrites.
func (f *FakeJiraClient) AddIssueLabel(ctx context.Context, issueIDOrKey, label string) error {
	issue, err := f.GetIssue(ctx, issueIDOrKey)
	if err != nil {
		return err
	}
	if !slices.Contains(issue.Fields.Labels, label) {
		if f.LabelError != nil {
			return f.LabelError
		}
		f.LabelWrites++
		issue.Fields.Labels = append(issue.Fields.Labels, label)
	}
	return nil
}

// RemoveIssueLabel mirrors Jira's label remove operation. An absent label
// is left alone and not counted in LabelWrites.
func (f *FakeJiraClient) RemoveIssueLabel(ctx context.Context, issueIDOrKey, label string) error {
	issue, err := f.GetIssue(ctx, issueIDOrKey)
	if err != nil {
		return err
	}
	if slices.Contains(issue.Fields.Labels, label) {
		if f.LabelError != nil {
			return f.LabelError
		}
		f.LabelWrites++
		issue.Fields.Labels = slices.DeleteFunc(issue.Fields.Labels, func(l string) bool { return l == label })
	}
	return nil
}

// ListProjectComponents returns ProjectComponents[projectIDOrKey], or a
// not-found error when the project is missing from the map.
func (f *FakeJiraClient) ListProjectComponents(_ context.Context, projectIDOrKey string) ([]jira.Component, error) {
	components, ok := f.ProjectComponents[projectIDOrKey]
	if !ok {
		return nil, fmt.Errorf("list components of project %s: %w", projectIDOrKey, forge.ErrNotFound)
	}
	return slices.Clone(components), nil
}

// AddIssueComponent mirrors jira.LiveClient.AddIssueComponent: an already
// present component is left alone and not counted in ComponentWrites, and
// a component the issue's project does not define is a not-found error.
func (f *FakeJiraClient) AddIssueComponent(ctx context.Context, issueIDOrKey, name string, authorize func(project string) error) error {
	issue, err := f.GetIssue(ctx, issueIDOrKey)
	if err != nil {
		return err
	}
	if authorize != nil {
		project := ""
		if issue.Fields.Project != nil {
			project = issue.Fields.Project.Key
		}
		if err := authorize(project); err != nil {
			return err
		}
	}
	if _, ok := jira.FindComponent(issue.Fields.Components, name); ok {
		return nil
	}
	if issue.Fields.Project == nil || issue.Fields.Project.Key == "" {
		return fmt.Errorf("add component %q to issue %s: the issue did not report its project", name, issueIDOrKey)
	}
	defined, err := f.ListProjectComponents(ctx, issue.Fields.Project.Key)
	if err != nil {
		return err
	}
	component, ok := jira.FindComponent(defined, name)
	if !ok {
		return fmt.Errorf("add component %q to issue %s: project %s defines no component named %q: %w",
			name, issueIDOrKey, issue.Fields.Project.Key, name, forge.ErrNotFound)
	}
	if f.ComponentError != nil {
		return f.ComponentError
	}
	f.ComponentWrites++
	issue.Fields.Components = append(issue.Fields.Components, component)
	return nil
}

// RemoveIssueComponent mirrors jira.LiveClient.RemoveIssueComponent: an
// absent component is left alone and not counted in ComponentWrites.
func (f *FakeJiraClient) RemoveIssueComponent(ctx context.Context, issueIDOrKey, name string, authorize func(project string) error) error {
	issue, err := f.GetIssue(ctx, issueIDOrKey)
	if err != nil {
		return err
	}
	if authorize != nil {
		project := ""
		if issue.Fields.Project != nil {
			project = issue.Fields.Project.Key
		}
		if err := authorize(project); err != nil {
			return err
		}
	}
	if _, ok := jira.FindComponent(issue.Fields.Components, name); !ok {
		return nil
	}
	if f.ComponentError != nil {
		return f.ComponentError
	}
	f.ComponentWrites++
	issue.Fields.Components = slices.DeleteFunc(issue.Fields.Components, func(c jira.Component) bool { return c.Name == name })
	return nil
}

// LabelExists mirrors Jira's label catalog: a label exists when it is in
// CatalogLabels or on any issue.
func (f *FakeJiraClient) LabelExists(_ context.Context, label string) (bool, error) {
	if f.CatalogError != nil {
		return false, f.CatalogError
	}
	if slices.Contains(f.CatalogLabels, label) {
		return true, nil
	}
	for _, issue := range f.Issues {
		if slices.Contains(issue.Fields.Labels, label) {
			return true, nil
		}
	}
	return false, nil
}
