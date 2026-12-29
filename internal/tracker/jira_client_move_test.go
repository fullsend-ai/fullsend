package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

func seedOpenJiraIssue(t *testing.T, f *FakeJiraClient, key, summary, description, issueType string) {
	t.Helper()
	if issueType == "" {
		issueType = "Task"
	}
	var desc any
	if strings.TrimSpace(description) != "" {
		adf, err := jira.MarkdownToADF(description)
		if err != nil {
			t.Fatalf("MarkdownToADF: %v", err)
		}
		desc = adf
	}
	project, _, err := splitJiraKey(key)
	if err != nil {
		t.Fatalf("splitJiraKey(%q): %v", key, err)
	}
	if f.Issues == nil {
		f.Issues = map[string]*jira.Issue{}
	}
	f.Issues[key] = &jira.Issue{
		Key: key,
		Fields: jira.IssueFields{
			Summary:     summary,
			Description: desc,
			IssueType:   &jira.IssueType{Name: issueType},
			Labels:      []string{"bug", "needs-triage"},
			Status:      jira.Status{Name: "To Do", StatusCategory: jira.StatusCategory{Key: "new"}},
			Project:     &jira.ProjectRef{Key: project},
		},
	}
}

func newJiraMoveClient(t *testing.T) (*JiraClient, *FakeJiraClient) {
	t.Helper()
	c, f, err := NewFakeJiraClientWithFake("https://acme.atlassian.net")
	if err != nil {
		t.Fatal(err)
	}
	seedOpenJiraIssue(t, f, "PROJ-42", "Widget is broken", "steps to reproduce", "Bug")
	return c, f
}

func commentBodies(t *testing.T, f *FakeJiraClient, key string) []string {
	t.Helper()
	comments, err := f.ListComments(context.Background(), key)
	if err != nil {
		t.Fatalf("ListComments(%s): %v", key, err)
	}
	out := make([]string, len(comments))
	for i, c := range comments {
		out[i] = jira.ADFToMarkdown(c.Body)
	}
	return out
}

func TestJiraClient_MoveIssue(t *testing.T) {
	c, f := newJiraMoveClient(t)

	got, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}
	if got.Method != MoveMethodCloseAndRecreate {
		t.Fatalf("Method = %q, want %q", got.Method, MoveMethodCloseAndRecreate)
	}
	if got.SourceProject != "PROJ" || got.SourceNumber != 42 {
		t.Fatalf("source = %s-%d", got.SourceProject, got.SourceNumber)
	}
	if got.DestProject != "OPS" || got.DestNumber != 1 {
		t.Fatalf("dest = %s-%d", got.DestProject, got.DestNumber)
	}
	if got.DestURL != "https://acme.atlassian.net/browse/OPS-1" {
		t.Fatalf("DestURL = %q", got.DestURL)
	}

	if len(f.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d, want 1", len(f.CreatedIssues))
	}
	created := f.CreatedIssues[0]
	if created.ProjectKey != "OPS" {
		t.Fatalf("created in %s", created.ProjectKey)
	}
	if created.Summary != "Widget is broken" {
		t.Fatalf("summary = %q", created.Summary)
	}
	if created.IssueType != "Bug" {
		t.Fatalf("issue type = %q, want source type", created.IssueType)
	}
	if !strings.Contains(created.Description, "steps to reproduce") {
		t.Fatalf("body missing original text: %q", created.Description)
	}
	if !strings.Contains(created.Description, "Moved from PROJ-42") {
		t.Fatalf("body missing provenance: %q", created.Description)
	}
	if strings.Contains(created.Description, "<!--") {
		t.Fatalf("Jira dest body must not embed HTML markers: %q", created.Description)
	}

	src := f.Issues["PROJ-42"]
	if src.Fields.Status.StatusCategory.Key != "done" {
		t.Fatalf("source status category = %q, want done", src.Fields.Status.StatusCategory.Key)
	}

	srcComments := commentBodies(t, f, "PROJ-42")
	if len(srcComments) != 1 || !strings.Contains(srcComments[0], "Moved to OPS-1") {
		t.Fatalf("source comments = %v", srcComments)
	}
	if strings.Contains(srcComments[0], "<!--") {
		t.Fatalf("source comment must not embed HTML markers: %q", srcComments[0])
	}
	dstComments := commentBodies(t, f, "OPS-1")
	if len(dstComments) != 1 || !strings.Contains(dstComments[0], "moved from PROJ-42") {
		t.Fatalf("dest comments = %v", dstComments)
	}

	comments, err := f.ListComments(context.Background(), "PROJ-42")
	if err != nil {
		t.Fatal(err)
	}
	marker, ok := moveMarkerFromComment(comments[0])
	if !ok || marker.Dest != "OPS-1" {
		t.Fatalf("source comment property = %+v, ok=%t", marker, ok)
	}
}

func TestJiraClient_MoveIssue_DefaultIssueType(t *testing.T) {
	c, f := newJiraMoveClient(t)
	f.Issues["PROJ-42"].Fields.IssueType = nil

	if _, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS"); err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}
	if f.CreatedIssues[0].IssueType != defaultJiraMoveIssueType {
		t.Fatalf("issue type = %q, want %q", f.CreatedIssues[0].IssueType, defaultJiraMoveIssueType)
	}
}

func TestJiraClient_MoveIssue_SubtaskRejected(t *testing.T) {
	c, f := newJiraMoveClient(t)
	f.Issues["PROJ-42"].Fields.IssueType = &jira.IssueType{Name: "Sub-task", Subtask: true}

	_, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err == nil || !strings.Contains(err.Error(), "sub-task") {
		t.Fatalf("error = %v, want sub-task refusal", err)
	}
	if len(f.CreatedIssues) != 0 {
		t.Fatalf("created dest for a sub-task")
	}
}

func TestJiraClient_MoveIssue_SameProject(t *testing.T) {
	c, f := newJiraMoveClient(t)

	_, err := c.MoveIssue(context.Background(), "PROJ", 42, "proj")
	if err == nil || !strings.Contains(err.Error(), "same project") {
		t.Fatalf("error = %v, want same project", err)
	}
	if len(f.CreatedIssues) != 0 {
		t.Fatalf("created issue in same project")
	}
}

func TestJiraClient_MoveIssue_EmptyProjects(t *testing.T) {
	c, _ := newJiraMoveClient(t)
	if _, err := c.MoveIssue(context.Background(), " ", 42, "OPS"); err == nil {
		t.Fatal("want error for empty source project")
	}
	if _, err := c.MoveIssue(context.Background(), "PROJ", 42, " "); err == nil {
		t.Fatal("want error for empty dest project")
	}
}

func TestJiraClient_MoveIssue_EmptyAuthenticatedUser(t *testing.T) {
	c, f := newJiraMoveClient(t)
	f.Myself = jira.User{DisplayName: "no-id"}

	_, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err == nil || !strings.Contains(err.Error(), "authenticated user is empty") {
		t.Fatalf("error = %v", err)
	}
	if len(f.CreatedIssues) != 0 {
		t.Fatalf("created without provenance identity")
	}
}

func TestJiraClient_MoveIssue_AuthenticatedUserError(t *testing.T) {
	c, f := newJiraMoveClient(t)
	f.MyselfError = errors.New("401")

	_, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err == nil || !strings.Contains(err.Error(), "identifying authenticated user: 401") {
		t.Fatalf("error = %v, want wrapped identity failure", err)
	}
	if !errors.Is(err, f.MyselfError) {
		t.Fatalf("error = %v, want GetMyself error in the chain", err)
	}
	if len(f.CreatedIssues) != 0 {
		t.Fatalf("created without provenance identity")
	}
}

// TestJiraClient_MoveIssue_SourceReadErrors covers the source reads that
// run before any write: the raw issue read after the tracker read, and the
// source comment listing that looks for a recorded destination. A
// not-found read stays tracker.IsNotFound; any other error is passed
// through unchanged.
func TestJiraClient_MoveIssue_SourceReadErrors(t *testing.T) {
	for _, tt := range []struct {
		name     string
		setup    func(f *FakeJiraClient, err error)
		wantMsg  string
		err      error
		notFound bool
	}{
		{
			name:     "raw issue read not found",
			setup:    func(f *FakeJiraClient, err error) { f.GetIssueError, f.GetIssueErrorAfter = err, 1 },
			wantMsg:  "getting source issue PROJ-42",
			err:      fmt.Errorf("get issue PROJ-42: %w", forge.ErrNotFound),
			notFound: true,
		},
		{
			name:    "raw issue read forbidden",
			setup:   func(f *FakeJiraClient, err error) { f.GetIssueError, f.GetIssueErrorAfter = err, 1 },
			wantMsg: "getting source issue PROJ-42",
			err:     fmt.Errorf("get issue PROJ-42: %w", forge.ErrForbidden),
		},
		{
			name:     "source comments not found",
			setup:    func(f *FakeJiraClient, err error) { f.ListCommentsError = err },
			wantMsg:  "listing source comments",
			err:      fmt.Errorf("list comments for PROJ-42: %w", forge.ErrNotFound),
			notFound: true,
		},
		{
			name:    "source comments forbidden",
			setup:   func(f *FakeJiraClient, err error) { f.ListCommentsError = err },
			wantMsg: "listing source comments",
			err:     fmt.Errorf("list comments for PROJ-42: %w", forge.ErrForbidden),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := newJiraMoveClient(t)
			tt.setup(f, tt.err)

			_, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
			if err == nil || !strings.Contains(err.Error(), tt.wantMsg) {
				t.Fatalf("error = %v, want %q", err, tt.wantMsg)
			}
			if !errors.Is(err, tt.err) {
				t.Fatalf("error = %v, want read error in the chain", err)
			}
			if IsNotFound(err) != tt.notFound {
				t.Fatalf("IsNotFound(%v) = %t, want %t", err, IsNotFound(err), tt.notFound)
			}
			if len(f.CreatedIssues) != 0 {
				t.Fatalf("created dest after a failed source read")
			}
			if got := f.Issues["PROJ-42"].Fields.Status.StatusCategory.Key; got != "new" {
				t.Fatalf("source status category = %q, want new", got)
			}
			if len(f.Comments["PROJ-42"]) != 0 || len(f.CommentProperties) != 0 || len(f.fields().Properties) != 0 {
				t.Fatalf("wrote comments or properties after a failed source read")
			}
		})
	}
}

func TestFakeJiraClient_ReadErrors(t *testing.T) {
	ctx := context.Background()
	f := &FakeJiraClient{}
	seedOpenJiraIssue(t, f, "PROJ-42", "Widget is broken", "", "")
	f.GetIssueError, f.GetIssueErrorAfter = forge.ErrForbidden, 1

	if _, err := f.GetIssue(ctx, "PROJ-42"); err != nil {
		t.Fatalf("first read: %v", err)
	}
	if _, err := f.GetIssue(ctx, "PROJ-42"); !errors.Is(err, forge.ErrForbidden) {
		t.Fatalf("second read error = %v, want GetIssueError", err)
	}
	if f.GetIssueReads != 1 {
		t.Fatalf("GetIssueReads = %d, want 1", f.GetIssueReads)
	}

	f.ListCommentsError = forge.ErrForbidden
	if _, err := f.ListComments(ctx, "PROJ-42"); !errors.Is(err, forge.ErrForbidden) {
		t.Fatalf("ListComments error = %v", err)
	}
	if _, _, err := f.ListCommentsWithCompleteness(ctx, "PROJ-42"); !errors.Is(err, forge.ErrForbidden) {
		t.Fatalf("ListCommentsWithCompleteness error = %v", err)
	}
	if _, _, err := f.ListNewestComments(ctx, "PROJ-42", 1); !errors.Is(err, forge.ErrForbidden) {
		t.Fatalf("ListNewestComments error = %v", err)
	}
}

func TestJiraClient_MoveIssue_CreateError(t *testing.T) {
	c, f := newJiraMoveClient(t)
	f.CreateIssueError = errors.New("boom")

	_, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error = %v", err)
	}
	var dest *DestCreateError
	if !errors.As(err, &dest) {
		t.Fatalf("error = %v, want DestCreateError", err)
	}
	if f.Issues["PROJ-42"].Fields.Status.StatusCategory.Key == "done" {
		t.Fatal("closed source after create failure")
	}
}

func TestJiraClient_MoveIssue_ForbiddenCreate(t *testing.T) {
	c, f := newJiraMoveClient(t)
	f.CreateIssueError = forge.ErrForbidden

	_, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if !IsDestCreateForbidden(err) {
		t.Fatalf("error = %v, want dest-create forbidden", err)
	}
}

func TestJiraClient_MoveIssue_CloseErrorNamesDest(t *testing.T) {
	c, f := newJiraMoveClient(t)
	f.ApplyTransitionError = errors.New("locked")

	_, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err == nil || !strings.Contains(err.Error(), "OPS-1") || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("error = %v, want dest identity and close failure", err)
	}
	if len(f.CreatedIssues) != 1 {
		t.Fatalf("destination should still have been created")
	}
}

func TestJiraClient_MoveIssue_RetryAfterSourceRecord(t *testing.T) {
	c, f := newJiraMoveClient(t)

	first, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err != nil {
		t.Fatalf("first MoveIssue: %v", err)
	}
	f.CreateIssueError = errors.New("must not create again")
	f.Issues["PROJ-42"].Fields.Status = jira.Status{Name: "To Do", StatusCategory: jira.StatusCategory{Key: "new"}}

	second, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err != nil {
		t.Fatalf("retry MoveIssue: %v", err)
	}
	if second.DestNumber != first.DestNumber || second.DestURL != first.DestURL {
		t.Fatalf("retry dest = %+v, first = %+v", second, first)
	}
	if len(f.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d, want 1", len(f.CreatedIssues))
	}
	if f.Issues["PROJ-42"].Fields.Status.StatusCategory.Key != "done" {
		t.Fatal("retry did not close the source")
	}
	if len(commentBodies(t, f, "PROJ-42")) != 1 {
		t.Fatalf("duplicated source comments: %v", commentBodies(t, f, "PROJ-42"))
	}
	if len(commentBodies(t, f, "OPS-1")) != 1 {
		t.Fatalf("duplicated dest comments: %v", commentBodies(t, f, "OPS-1"))
	}
}

func TestJiraClient_MoveIssue_OrdinaryMentionIsNotProvenance(t *testing.T) {
	c, f := newJiraMoveClient(t)
	if _, err := f.CreateComment(context.Background(), "PROJ-42", "See OPS-1 for related work."); err != nil {
		t.Fatal(err)
	}

	if _, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS"); err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}
	if len(commentBodies(t, f, "PROJ-42")) != 2 {
		t.Fatalf("source comments = %v, want mention plus move marker", commentBodies(t, f, "PROJ-42"))
	}
	if len(f.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d", len(f.CreatedIssues))
	}
}

func TestJiraClient_MoveIssue_IgnoresPlantedMarker(t *testing.T) {
	c, f := newJiraMoveClient(t)
	value, err := json.Marshal(moveMarker{Dest: "OPS-99"})
	if err != nil {
		t.Fatal(err)
	}
	f.Myself = jira.User{AccountID: "mallory", DisplayName: "mallory"}
	if _, err := f.CreateCommentWithProperties(context.Background(), "PROJ-42", "Moved to OPS-99.", []jira.CommentProperty{{
		Key: movePropertyKey, Value: value,
	}}); err != nil {
		t.Fatal(err)
	}
	f.Myself = FakeJiraBot

	got, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}
	if got.DestNumber != 1 {
		t.Fatalf("used planted dest #%d", got.DestNumber)
	}
	if len(f.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d", len(f.CreatedIssues))
	}
}

func TestJiraClient_MoveIssue_EmptyBody(t *testing.T) {
	c, f := newJiraMoveClient(t)
	f.Issues["PROJ-42"].Fields.Description = nil

	if _, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS"); err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}
	body := f.CreatedIssues[0].Description
	if strings.Contains(body, "---") {
		t.Fatalf("empty source body should not add a --- separator: %q", body)
	}
	if !strings.HasPrefix(body, "Moved from PROJ-42") {
		t.Fatalf("body = %q", body)
	}
}

func TestJiraClient_MoveIssue_SourceNotFound(t *testing.T) {
	c, _ := newJiraMoveClient(t)

	_, err := c.MoveIssue(context.Background(), "PROJ", 99, "OPS")
	if !IsNotFound(err) {
		t.Fatalf("error = %v, want IsNotFound", err)
	}
}

func TestJiraClient_MoveIssue_RecordedDestMissing(t *testing.T) {
	c, f := newJiraMoveClient(t)
	value, err := json.Marshal(moveMarker{Dest: "OPS-99"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateCommentWithProperties(context.Background(), "PROJ-42", "Moved to OPS-99.", []jira.CommentProperty{{
		Key: movePropertyKey, Value: value,
	}}); err != nil {
		t.Fatal(err)
	}

	_, err = c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if !IsNotFound(err) {
		t.Fatalf("error = %v, want IsNotFound for recorded dest", err)
	}
	if len(f.CreatedIssues) != 0 {
		t.Fatalf("recreated dest after a recorded destination went missing")
	}
}

func TestJiraClient_MoveIssue_IgnoresDestForOtherProject(t *testing.T) {
	c, f := newJiraMoveClient(t)
	value, err := json.Marshal(moveMarker{Dest: "SEC-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateCommentWithProperties(context.Background(), "PROJ-42", "Moved to SEC-1.", []jira.CommentProperty{{
		Key: movePropertyKey, Value: value,
	}}); err != nil {
		t.Fatal(err)
	}

	got, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}
	if got.DestProject != "OPS" {
		t.Fatalf("DestProject = %q", got.DestProject)
	}
	if len(f.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d", len(f.CreatedIssues))
	}
}

func TestJiraClient_MoveIssue_PropertyWriteFailsFallsBackToComment(t *testing.T) {
	c, f := newJiraMoveClient(t)
	f.FieldState = &FakeJiraFields{PropertyError: errors.New("no properties")}

	_, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err == nil || !strings.Contains(err.Error(), "source issue property") || !strings.Contains(err.Error(), "OPS-1") {
		t.Fatalf("error = %v, want named dest and property failure", err)
	}
	if len(f.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d", len(f.CreatedIssues))
	}
	if len(commentBodies(t, f, "PROJ-42")) != 1 {
		t.Fatalf("fallback comment missing: %v", commentBodies(t, f, "PROJ-42"))
	}

	f.CreateIssueError = errors.New("must not create again")
	f.FieldState.PropertyError = nil
	if _, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS"); err != nil {
		t.Fatalf("retry after comment fallback: %v", err)
	}
	if len(f.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues after retry = %d", len(f.CreatedIssues))
	}
}

func TestJiraClient_MoveIssue_PropertyAndCommentFail(t *testing.T) {
	c, f := newJiraMoveClient(t)
	f.FieldState = &FakeJiraFields{PropertyError: errors.New("no properties")}
	f.CreateCommentError = errors.New("no comments")

	_, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err == nil || !strings.Contains(err.Error(), "OPS-1") || !strings.Contains(err.Error(), "no comments") {
		t.Fatalf("error = %v, want dest identity and both failures", err)
	}
}

func TestJiraClient_MoveIssue_ResumeFromIssueProperty(t *testing.T) {
	c, f := newJiraMoveClient(t)
	first, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err != nil {
		t.Fatal(err)
	}
	f.Comments = nil
	f.CommentProperties = nil
	f.CreateIssueError = errors.New("must not create again")
	f.Issues["PROJ-42"].Fields.Status = jira.Status{Name: "To Do", StatusCategory: jira.StatusCategory{Key: "new"}}

	second, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err != nil {
		t.Fatalf("resume from issue property: %v", err)
	}
	if second.DestNumber != first.DestNumber {
		t.Fatalf("resume dest = %+v, first = %+v", second, first)
	}
	if len(f.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d", len(f.CreatedIssues))
	}
}

func TestSplitJiraKey(t *testing.T) {
	project, number, err := splitJiraKey("AISDLC-351")
	if err != nil || project != "AISDLC" || number != 351 {
		t.Fatalf("splitJiraKey = %q, %d, %v", project, number, err)
	}
	if _, _, err := splitJiraKey("OPS"); err == nil {
		t.Fatal("want error for a key with no number")
	}
}

func TestJiraDestFromSourceProperty_NoFieldClient(t *testing.T) {
	c, f := newJiraMoveClient(t)
	c.jira = struct{ jiraClient }{f}
	got, err := c.jiraDestFromSourceProperty(context.Background(), "PROJ", 42, "OPS")
	if err != nil || got != nil {
		t.Fatalf("no field client: got %+v, %v", got, err)
	}
}

type propertyGetErr struct {
	*FakeJiraClient
	err error
}

func (p *propertyGetErr) GetEntityProperty(ctx context.Context, issueIDOrKey, propertyKey string) (json.RawMessage, error) {
	if p.err != nil {
		return nil, p.err
	}
	return p.FakeJiraClient.GetEntityProperty(ctx, issueIDOrKey, propertyKey)
}

func TestJiraDestFromSourceProperty_GetError(t *testing.T) {
	c, f := newJiraMoveClient(t)
	c.jira = &propertyGetErr{FakeJiraClient: f, err: errors.New("property exploded")}
	_, err := c.jiraDestFromSourceProperty(context.Background(), "PROJ", 42, "OPS")
	if err == nil || !strings.Contains(err.Error(), "property exploded") {
		t.Fatalf("error = %v", err)
	}
}

func TestJiraDestFromSourceProperty_InvalidPayloads(t *testing.T) {
	c, f := newJiraMoveClient(t)
	ctx := context.Background()
	f.fields().Properties = map[string]map[string]json.RawMessage{
		"PROJ-42": {movePropertyKey: json.RawMessage(`not-json`)},
	}
	got, err := c.jiraDestFromSourceProperty(ctx, "PROJ", 42, "OPS")
	if err != nil || got != nil {
		t.Fatalf("invalid JSON: got %+v, %v", got, err)
	}

	if err := f.SetEntityProperty(ctx, "PROJ-42", movePropertyKey, moveMarker{Source: "PROJ-42"}); err != nil {
		t.Fatal(err)
	}
	got, err = c.jiraDestFromSourceProperty(ctx, "PROJ", 42, "OPS")
	if err != nil || got != nil {
		t.Fatalf("empty dest: got %+v, %v", got, err)
	}

	if err := f.SetEntityProperty(ctx, "PROJ-42", movePropertyKey, moveMarker{Dest: "OPS"}); err != nil {
		t.Fatal(err)
	}
	got, err = c.jiraDestFromSourceProperty(ctx, "PROJ", 42, "OPS")
	if err != nil || got != nil {
		t.Fatalf("malformed dest key: got %+v, %v", got, err)
	}

	if err := f.SetEntityProperty(ctx, "PROJ-42", movePropertyKey, moveMarker{Dest: "SEC-1"}); err != nil {
		t.Fatal(err)
	}
	got, err = c.jiraDestFromSourceProperty(ctx, "PROJ", 42, "OPS")
	if err != nil || got != nil {
		t.Fatalf("other project: got %+v, %v", got, err)
	}
}

func TestJiraDestFromSourceProperty_DestWithoutProvenance(t *testing.T) {
	c, f := newJiraMoveClient(t)
	seedOpenJiraIssue(t, f, "OPS-1", "unrelated", "no footer", "Task")
	if err := f.SetEntityProperty(context.Background(), "PROJ-42", movePropertyKey, moveMarker{Dest: "OPS-1"}); err != nil {
		t.Fatal(err)
	}
	got, err := c.jiraDestFromSourceProperty(context.Background(), "PROJ", 42, "OPS")
	if err != nil || got != nil {
		t.Fatalf("unrelated dest: got %+v, %v", got, err)
	}
}

func TestJiraDestFromSourceProperty_RecordedDestMissing(t *testing.T) {
	c, f := newJiraMoveClient(t)
	if err := f.SetEntityProperty(context.Background(), "PROJ-42", movePropertyKey, moveMarker{Dest: "OPS-99"}); err != nil {
		t.Fatal(err)
	}
	_, err := c.jiraDestFromSourceProperty(context.Background(), "PROJ", 42, "OPS")
	if !IsNotFound(err) {
		t.Fatalf("error = %v, want IsNotFound", err)
	}
}

type twoDoneTransitions struct{ *FakeJiraClient }

func (t *twoDoneTransitions) ListTransitions(ctx context.Context, issueIDOrKey string) ([]jira.Transition, error) {
	if _, err := t.GetIssue(ctx, issueIDOrKey); err != nil {
		return nil, err
	}
	return []jira.Transition{
		{ID: "1", Name: "Finish", To: jira.Status{Name: "Wonky", StatusCategory: jira.StatusCategory{Key: "done"}}},
		{ID: "2", Name: "Complete", To: jira.Status{Name: "AlsoWonky", StatusCategory: jira.StatusCategory{Key: "done"}}},
	}, nil
}

func TestJiraClient_MoveIssue_SkippedClose(t *testing.T) {
	c, f := newJiraMoveClient(t)
	c.jira = &twoDoneTransitions{f}
	_, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err == nil || !strings.Contains(err.Error(), "OPS-1") || !strings.Contains(err.Error(), "could not close") {
		t.Fatalf("error = %v, want skipped close naming dest", err)
	}
	if len(f.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d", len(f.CreatedIssues))
	}
}

func TestJiraClient_MoveIssue_NoFieldClientRecordsComment(t *testing.T) {
	type noFields struct{ jiraClient }
	c, f := newJiraMoveClient(t)
	c.jira = noFields{f}
	_, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	// Create still works; property write is unsupported; comment fallback
	// records dest, then the call still reports the property failure.
	if err == nil || !strings.Contains(err.Error(), "OPS-1") || !strings.Contains(err.Error(), "source issue property") {
		t.Fatalf("error = %v, want dest named after property failure", err)
	}
	if len(f.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d, want 1", len(f.CreatedIssues))
	}
	srcComments := commentBodies(t, f, "PROJ-42")
	if len(srcComments) != 1 || !strings.Contains(srcComments[0], "Moved to OPS-1") {
		t.Fatalf("source comments = %v, want fallback recording dest", srcComments)
	}
	comments, listErr := f.ListComments(context.Background(), "PROJ-42")
	if listErr != nil {
		t.Fatal(listErr)
	}
	marker, ok := moveMarkerFromComment(comments[0])
	if !ok || marker.Dest != "OPS-1" {
		t.Fatalf("source comment property = %+v, ok=%t", marker, ok)
	}
}

func TestFakeJiraTransitions(t *testing.T) {
	_, f := newJiraMoveClient(t)
	ctx := context.Background()
	trs, err := f.ListTransitions(ctx, "PROJ-42")
	if err != nil || len(trs) != 1 {
		t.Fatalf("ListTransitions open = %v, %v", trs, err)
	}
	f.Issues["PROJ-42"].Fields.Status = jira.Status{Name: "Done", StatusCategory: jira.StatusCategory{Key: "done"}}
	trs, err = f.ListTransitions(ctx, "PROJ-42")
	if err != nil || len(trs) != 0 {
		t.Fatalf("ListTransitions done = %v, %v", trs, err)
	}
	if _, err := f.ListTransitions(ctx, "MISSING-1"); err == nil {
		t.Fatal("want not found")
	}
	if err := f.ApplyTransition(ctx, "MISSING-1", jira.Transition{}, nil, ""); err == nil {
		t.Fatal("want not found")
	}
	f.Issues["PROJ-42"].Fields.Status = jira.Status{Name: "To Do", StatusCategory: jira.StatusCategory{Key: "new"}}
	if err := f.ApplyTransition(ctx, "PROJ-42", jira.Transition{To: jira.Status{Name: "Done", StatusCategory: jira.StatusCategory{Key: "done"}}}, nil, "closing"); err != nil {
		t.Fatalf("ApplyTransition: %v", err)
	}
}

func TestMoveMarkerFromComment_IgnoresOtherProperties(t *testing.T) {
	marker, ok := moveMarkerFromComment(jira.Comment{Properties: []jira.CommentProperty{
		{Key: "other", Value: json.RawMessage(`{"dest":"OPS-1"}`)},
		{Key: movePropertyKey, Value: json.RawMessage(`{`)},
	}})
	if ok {
		t.Fatalf("got %+v from invalid payloads", marker)
	}
}

func TestJiraDestBody(t *testing.T) {
	got := jiraDestBody("details", "PROJ-42")
	if !strings.Contains(got, "details") || !strings.Contains(got, "Moved from PROJ-42") {
		t.Fatalf("jiraDestBody = %q", got)
	}
	if strings.Contains(got, "<!--") {
		t.Fatalf("HTML marker leaked into Jira dest body: %q", got)
	}
	if jiraDestBody("  \n", "PROJ-42") != "Moved from PROJ-42. Comments on the original were not copied." {
		t.Fatalf("empty body footer = %q", jiraDestBody("  \n", "PROJ-42"))
	}
}

func TestJiraClient_MoveIssue_SecurityLevelRefused(t *testing.T) {
	c, f := newJiraMoveClient(t)
	f.Issues["PROJ-42"].Fields.Security = &jira.SecurityLevel{ID: "10000", Name: "Reporter Only"}

	_, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err == nil || !strings.Contains(err.Error(), "security level") || !strings.Contains(err.Error(), "Reporter Only") {
		t.Fatalf("error = %v, want security-level refusal", err)
	}
	if len(f.CreatedIssues) != 0 {
		t.Fatalf("created dest for a restricted issue")
	}
	if got := f.Issues["PROJ-42"].Fields.Status.StatusCategory.Key; got != "new" {
		t.Fatalf("source status category = %q, want unchanged", got)
	}
	if bodies := commentBodies(t, f, "PROJ-42"); len(bodies) != 0 {
		t.Fatalf("commented on source: %v", bodies)
	}
}

func relocateRecordedJiraDest(t *testing.T, f *FakeJiraClient, recordedKey, newKey string) {
	t.Helper()
	issue, ok := f.Issues[recordedKey]
	if !ok {
		t.Fatalf("recorded dest %s missing", recordedKey)
	}
	project, _, err := splitJiraKey(newKey)
	if err != nil {
		t.Fatalf("splitJiraKey(%q): %v", newKey, err)
	}
	issue.Key = newKey
	issue.Fields.Project = &jira.ProjectRef{Key: project}
}

func TestJiraClient_MoveIssue_RecordedDestRelocated(t *testing.T) {
	c, f := newJiraMoveClient(t)
	if _, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS"); err != nil {
		t.Fatalf("first MoveIssue: %v", err)
	}
	f.CreateIssueError = errors.New("must not create again")
	f.Issues["PROJ-42"].Fields.Status = jira.Status{Name: "To Do", StatusCategory: jira.StatusCategory{Key: "new"}}
	relocateRecordedJiraDest(t, f, "OPS-1", "SEC-9")
	srcComments := len(commentBodies(t, f, "PROJ-42"))
	dstComments := len(commentBodies(t, f, "OPS-1"))

	_, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err == nil || !strings.Contains(err.Error(), "OPS-1") || !strings.Contains(err.Error(), "SEC") {
		t.Fatalf("error = %v, want relocated dest refusal", err)
	}
	if len(f.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d, want 1", len(f.CreatedIssues))
	}
	if got := f.Issues["PROJ-42"].Fields.Status.StatusCategory.Key; got != "new" {
		t.Fatalf("source status category = %q, want unchanged", got)
	}
	if got := len(commentBodies(t, f, "PROJ-42")); got != srcComments {
		t.Fatalf("source comments = %d, want %d", got, srcComments)
	}
	if got := len(commentBodies(t, f, "OPS-1")); got != dstComments {
		t.Fatalf("dest comments = %d, want %d", got, dstComments)
	}
}

func TestJiraClient_MoveIssue_PropertyDestRelocated(t *testing.T) {
	c, f := newJiraMoveClient(t)
	if _, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS"); err != nil {
		t.Fatalf("first MoveIssue: %v", err)
	}
	f.Comments = nil
	f.CommentProperties = nil
	f.CreateIssueError = errors.New("must not create again")
	f.Issues["PROJ-42"].Fields.Status = jira.Status{Name: "To Do", StatusCategory: jira.StatusCategory{Key: "new"}}
	relocateRecordedJiraDest(t, f, "OPS-1", "SEC-9")

	_, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err == nil || !strings.Contains(err.Error(), "OPS-1") || !strings.Contains(err.Error(), "SEC") {
		t.Fatalf("error = %v, want relocated dest refusal", err)
	}
	if len(f.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d, want 1", len(f.CreatedIssues))
	}
	if got := f.Issues["PROJ-42"].Fields.Status.StatusCategory.Key; got != "new" {
		t.Fatalf("source status category = %q, want unchanged", got)
	}
	if bodies := commentBodies(t, f, "PROJ-42"); len(bodies) != 0 {
		t.Fatalf("commented on source: %v", bodies)
	}
	if bodies := commentBodies(t, f, "OPS-1"); len(bodies) != 0 {
		t.Fatalf("commented on dest: %v", bodies)
	}
}

func TestJiraClient_MoveIssue_RecordedDestMissingProjectKey(t *testing.T) {
	c, f := newJiraMoveClient(t)
	if _, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS"); err != nil {
		t.Fatalf("first MoveIssue: %v", err)
	}
	f.CreateIssueError = errors.New("must not create again")
	f.Issues["PROJ-42"].Fields.Status = jira.Status{Name: "To Do", StatusCategory: jira.StatusCategory{Key: "new"}}
	f.Issues["OPS-1"].Fields.Project = nil

	_, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err == nil || !strings.Contains(err.Error(), "no project key") {
		t.Fatalf("error = %v, want missing project key", err)
	}
	if len(f.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d, want 1", len(f.CreatedIssues))
	}
	if got := f.Issues["PROJ-42"].Fields.Status.StatusCategory.Key; got != "new" {
		t.Fatalf("source status category = %q, want unchanged", got)
	}
}

func TestJiraClient_MoveIssue_PrefixOverlapDoesNotReuseDest(t *testing.T) {
	c, f := newJiraMoveClient(t)
	seedOpenJiraIssue(t, f, "OPS-1", "unrelated", "Moved from PROJ-420. Comments on the original were not copied.", "Task")
	if err := f.SetEntityProperty(context.Background(), "PROJ-42", movePropertyKey, moveMarker{Dest: "OPS-1"}); err != nil {
		t.Fatal(err)
	}

	got, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}
	if got.DestNumber != 2 {
		t.Fatalf("DestNumber = %d, want a new copy instead of the prefix-overlapping OPS-1", got.DestNumber)
	}
	if len(f.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d, want 1", len(f.CreatedIssues))
	}
	if got := f.Issues["OPS-1"].Fields.Status.StatusCategory.Key; got != "new" {
		t.Fatalf("unrelated dest status = %q, want unchanged", got)
	}
}

func TestJiraBodyNamesMovedFrom(t *testing.T) {
	if !jiraBodyNamesMovedFrom("Moved from PROJ-42. Comments on the original were not copied.", "PROJ-42") {
		t.Fatal("want match for generated footer")
	}
	if jiraBodyNamesMovedFrom("Moved from PROJ-420. Comments on the original were not copied.", "PROJ-42") {
		t.Fatal("prefix overlap matched PROJ-420")
	}
	if !jiraBodyNamesMovedFrom("see Moved from PROJ-42\nnext", "PROJ-42") {
		t.Fatal("want match at line end")
	}
	if jiraBodyNamesMovedFrom("no provenance", "PROJ-42") {
		t.Fatal("matched missing footer")
	}
	// ADFToMarkdown escapes `_`, so GetIssue returns FOO\_BAR-42 for FOO_BAR-42.
	if !jiraBodyNamesMovedFrom(`Moved from FOO\_BAR-42. Comments on the original were not copied.`, "FOO_BAR-42") {
		t.Fatal("want match for ADF-escaped underscore project key")
	}
	if jiraBodyNamesMovedFrom(`Moved from FOO\_BAR-420. Comments on the original were not copied.`, "FOO_BAR-42") {
		t.Fatal("escaped prefix overlap matched FOO_BAR-420")
	}
	if !jiraBodyNamesMovedFrom("Moved from FOO_BAR-42. Comments on the original were not copied.", "FOO_BAR-42") {
		t.Fatal("want match for unescaped underscore key (pre-ADF body)")
	}
}

func TestJiraClient_MoveIssue_ResumeFromPropertyAfterCommentFail_Underscore(t *testing.T) {
	c, f := newJiraMoveClient(t)
	seedOpenJiraIssue(t, f, "FOO_BAR-42", "Widget is broken", "steps to reproduce", "Bug")
	f.CreateCommentError = errors.New("no comments")

	_, err := c.MoveIssue(context.Background(), "FOO_BAR", 42, "OPS")
	if err == nil || !strings.Contains(err.Error(), "OPS-1") || !strings.Contains(err.Error(), "no comments") {
		t.Fatalf("error = %v, want dest named after comment failure", err)
	}
	if len(f.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d, want 1", len(f.CreatedIssues))
	}
	if bodies := commentBodies(t, f, "FOO_BAR-42"); len(bodies) != 0 {
		t.Fatalf("source comments = %v, want none after CreateCommentError", bodies)
	}

	// Property was recorded; comments were not. Retry must resume via
	// property+footer even though GetIssue returns FOO\_BAR-42.
	f.CreateCommentError = nil
	f.CreateIssueError = errors.New("must not create again")
	f.Issues["FOO_BAR-42"].Fields.Status = jira.Status{Name: "To Do", StatusCategory: jira.StatusCategory{Key: "new"}}

	got, err := c.MoveIssue(context.Background(), "FOO_BAR", 42, "OPS")
	if err != nil {
		t.Fatalf("resume from property with underscore source key: %v", err)
	}
	if got.DestNumber != 1 || got.DestProject != "OPS" {
		t.Fatalf("resume dest = %s-%d, want OPS-1", got.DestProject, got.DestNumber)
	}
	if len(f.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues after resume = %d, want 1", len(f.CreatedIssues))
	}
}

func TestJiraClient_MoveIssue_SourceAlreadyInDestination(t *testing.T) {
	c, f := newJiraMoveClient(t)
	// PROJ-42 is a historical key: the issue now lives in OPS as OPS-7.
	f.Issues["PROJ-42"].Key = "OPS-7"
	f.Issues["PROJ-42"].Fields.Project = &jira.ProjectRef{Key: "OPS"}

	_, err := c.MoveIssue(context.Background(), "PROJ", 42, "ops")
	if err == nil || !strings.Contains(err.Error(), "same project") {
		t.Fatalf("error = %v, want same project", err)
	}
	if len(f.CreatedIssues) != 0 {
		t.Fatalf("created issue although the source already lives in the destination")
	}
	if got := f.Issues["PROJ-42"].Fields.Status.StatusCategory.Key; got != "new" {
		t.Fatalf("source status category = %q, want unchanged", got)
	}
	if bodies := commentBodies(t, f, "PROJ-42"); len(bodies) != 0 {
		t.Fatalf("commented on source: %v", bodies)
	}
}

// relocateJiraSource makes oldKey a historical key of the issue now at
// newKey, as a native Jira move does: both keys read the same issue.
func relocateJiraSource(t *testing.T, f *FakeJiraClient, oldKey, newKey string) {
	t.Helper()
	issue, ok := f.Issues[oldKey]
	if !ok {
		t.Fatalf("source %s missing", oldKey)
	}
	project, _, err := splitJiraKey(newKey)
	if err != nil {
		t.Fatalf("splitJiraKey(%q): %v", newKey, err)
	}
	issue.Key = newKey
	issue.Fields.Project = &jira.ProjectRef{Key: project}
	f.Issues[newKey] = issue
}

func reopenJiraIssue(f *FakeJiraClient, key string) {
	f.Issues[key].Fields.Status = jira.Status{Name: "To Do", StatusCategory: jira.StatusCategory{Key: "new"}}
}

func TestJiraClient_MoveIssue_RelocatedSourceUsesCanonicalKey(t *testing.T) {
	for _, retry := range []struct {
		project string
		number  int
	}{
		{"CUR", 9},
		{"PROJ", 42},
	} {
		t.Run(issueKey(retry.project, retry.number), func(t *testing.T) {
			c, f := newJiraMoveClient(t)
			relocateJiraSource(t, f, "PROJ-42", "CUR-9")
			f.CreateCommentError = errors.New("no comments")

			_, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
			if err == nil || !strings.Contains(err.Error(), "OPS-1") || !strings.Contains(err.Error(), "no comments") {
				t.Fatalf("error = %v, want dest named after comment failure", err)
			}
			if len(f.CreatedIssues) != 1 {
				t.Fatalf("CreatedIssues = %d, want 1", len(f.CreatedIssues))
			}
			desc := f.CreatedIssues[0].Description
			if !strings.Contains(desc, "Moved from CUR-9.") || strings.Contains(desc, "PROJ-42") {
				t.Fatalf("dest footer = %q, want canonical CUR-9", desc)
			}
			props := f.fields().Properties
			if _, ok := props["PROJ-42"]; ok {
				t.Fatalf("wrote move property under historical key: %v", props)
			}
			var srcMarker, dstMarker moveMarker
			if err := json.Unmarshal(props["CUR-9"][movePropertyKey], &srcMarker); err != nil || srcMarker.Dest != "OPS-1" {
				t.Fatalf("source property = %+v, %v", srcMarker, err)
			}
			if err := json.Unmarshal(props["OPS-1"][movePropertyKey], &dstMarker); err != nil || dstMarker.Source != "CUR-9" {
				t.Fatalf("dest property = %+v, %v", dstMarker, err)
			}

			f.CreateCommentError = nil
			f.CreateIssueError = errors.New("must not create again")
			got, err := c.MoveIssue(context.Background(), retry.project, retry.number, "OPS")
			if err != nil {
				t.Fatalf("retry MoveIssue: %v", err)
			}
			if len(f.CreatedIssues) != 1 {
				t.Fatalf("CreatedIssues after retry = %d, want 1", len(f.CreatedIssues))
			}
			if got.SourceProject != "CUR" || got.SourceNumber != 9 {
				t.Fatalf("result source = %s-%d, want CUR-9", got.SourceProject, got.SourceNumber)
			}
			if got.DestProject != "OPS" || got.DestNumber != 1 {
				t.Fatalf("result dest = %s-%d, want OPS-1", got.DestProject, got.DestNumber)
			}
			if bodies := commentBodies(t, f, "CUR-9"); len(bodies) != 1 || !strings.Contains(bodies[0], "Moved to OPS-1") {
				t.Fatalf("source comments = %v", bodies)
			}
			if bodies := commentBodies(t, f, "OPS-1"); len(bodies) != 1 || !strings.Contains(bodies[0], "moved from CUR-9") {
				t.Fatalf("dest comments = %v", bodies)
			}
			if got := f.Issues["CUR-9"].Fields.Status.StatusCategory.Key; got != "done" {
				t.Fatalf("source status category = %q, want done", got)
			}
		})
	}
}

func TestJiraClient_MoveIssue_ReusesLegacyHistoricalFooter(t *testing.T) {
	for _, tt := range []struct {
		name, oldKey, oldProject string
		oldNumber                int
	}{
		{"plain key", "PROJ-42", "PROJ", 42},
		{"underscore key", "FOO_BAR-42", "FOO_BAR", 42},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := newJiraMoveClient(t)
			if tt.oldKey != "PROJ-42" {
				seedOpenJiraIssue(t, f, tt.oldKey, "Widget is broken", "steps to reproduce", "Bug")
			}
			relocateJiraSource(t, f, tt.oldKey, "CUR-9")
			// A destination filed before the fix names the historical key.
			seedOpenJiraIssue(t, f, "OPS-1", "Widget is broken",
				"steps to reproduce\n\n---\n\nMoved from "+tt.oldKey+". Comments on the original were not copied.", "Bug")
			if err := f.SetEntityProperty(context.Background(), "CUR-9", movePropertyKey, moveMarker{Dest: "OPS-1"}); err != nil {
				t.Fatal(err)
			}
			f.CreateIssueError = errors.New("must not create again")

			got, err := c.MoveIssue(context.Background(), "CUR", 9, "OPS")
			if err != nil {
				t.Fatalf("MoveIssue: %v", err)
			}
			if got.DestNumber != 1 || len(f.CreatedIssues) != 0 {
				t.Fatalf("dest = OPS-%d, created = %d; want legacy OPS-1 reused", got.DestNumber, len(f.CreatedIssues))
			}
			if got := f.Issues["CUR-9"].Fields.Status.StatusCategory.Key; got != "done" {
				t.Fatalf("source status category = %q, want done", got)
			}
		})
	}
}

func TestJiraClient_MoveIssue_LegacyFooterForOtherIssueNotReused(t *testing.T) {
	c, f := newJiraMoveClient(t)
	relocateJiraSource(t, f, "PROJ-42", "CUR-9")
	seedOpenJiraIssue(t, f, "CUR-90", "other", "", "Task")
	for _, tt := range []struct{ dest, footer string }{
		{"OPS-1", "Moved from CUR-90. Comments on the original were not copied."},   // a different issue
		{"OPS-2", "Moved from GONE-1. Comments on the original were not copied."},   // not found
		{"OPS-3", "Moved from PROJ-420. Comments on the original were not copied."}, // prefix overlap
	} {
		seedOpenJiraIssue(t, f, tt.dest, "unrelated", tt.footer, "Task")
	}
	for _, dest := range []string{"OPS-1", "OPS-2", "OPS-3"} {
		if err := f.SetEntityProperty(context.Background(), "CUR-9", movePropertyKey, moveMarker{Dest: dest}); err != nil {
			t.Fatal(err)
		}
		got, err := c.MoveIssue(context.Background(), "CUR", 9, "OPS")
		if err != nil {
			t.Fatalf("%s: MoveIssue: %v", dest, err)
		}
		if got.DestNumber <= 3 {
			t.Fatalf("%s: reused OPS-%d, want a new copy", dest, got.DestNumber)
		}
		// Reset the source so the next case starts a fresh move.
		reopenJiraIssue(f, "CUR-9")
		f.Comments = nil
		f.CommentProperties = nil
	}
	if len(f.CreatedIssues) != 3 {
		t.Fatalf("CreatedIssues = %d, want 3", len(f.CreatedIssues))
	}
}

func TestJiraClient_MoveIssue_LegacyFooterLookupError(t *testing.T) {
	c, f := newJiraMoveClient(t)
	relocateJiraSource(t, f, "PROJ-42", "CUR-9")
	seedOpenJiraIssue(t, f, "OPS-1", "Widget is broken", "Moved from PROJ-42. Comments on the original were not copied.", "Bug")
	if err := f.SetEntityProperty(context.Background(), "CUR-9", movePropertyKey, moveMarker{Dest: "OPS-1"}); err != nil {
		t.Fatal(err)
	}
	// Reads: source, raw source, recorded dest; the footer lookup fails.
	f.GetIssueError, f.GetIssueErrorAfter = fmt.Errorf("get issue: %w", forge.ErrForbidden), f.GetIssueReads+3

	_, err := c.MoveIssue(context.Background(), "CUR", 9, "OPS")
	if err == nil || !strings.Contains(err.Error(), "resolving move source PROJ-42") || !errors.Is(err, forge.ErrForbidden) {
		t.Fatalf("error = %v, want footer lookup failure", err)
	}
	if len(f.CreatedIssues) != 0 {
		t.Fatalf("created dest after a failed footer lookup")
	}
}

func TestJiraClient_MoveIssue_ReusesLowercaseLegacyFooter(t *testing.T) {
	c, f := newJiraMoveClient(t)
	relocateJiraSource(t, f, "PROJ-42", "CUR-9")
	seedOpenJiraIssue(t, f, "OPS-1", "Widget is broken",
		"steps to reproduce\n\n---\n\nMoved from cur-9. Comments on the original were not copied.", "Bug")
	if err := f.SetEntityProperty(context.Background(), "CUR-9", movePropertyKey, moveMarker{Dest: "OPS-1"}); err != nil {
		t.Fatal(err)
	}
	f.CreateIssueError = errors.New("must not create again")

	got, err := c.MoveIssue(context.Background(), "CUR", 9, "OPS")
	if err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}
	if got.DestNumber != 1 || len(f.CreatedIssues) != 0 {
		t.Fatalf("dest = OPS-%d, created = %d; want OPS-1 reused", got.DestNumber, len(f.CreatedIssues))
	}
}

func TestJiraBodyNamesMoveSource_NonKeyTextNotResolved(t *testing.T) {
	c, f := newJiraMoveClient(t)
	// Any GetIssue call fails, so a lookup of non-key text would surface here.
	f.GetIssueError, f.GetIssueErrorAfter = fmt.Errorf("get issue: %w", forge.ErrForbidden), f.GetIssueReads
	body := Body("Moved from 2025-12 to 2026-01 and Moved from _BAD-1.")

	named, err := c.jiraBodyNamesMoveSource(context.Background(), body, "CUR-9")
	if err != nil || named {
		t.Fatalf("named = %v, err = %v; want false, nil without any lookup", named, err)
	}
}

func TestJiraClient_MoveIssue_SourceWithoutProjectFieldInDestinationRefused(t *testing.T) {
	c, f := newJiraMoveClient(t)
	issue := f.Issues["PROJ-42"]
	issue.Key = "OPS-9"
	issue.Fields.Project = nil
	f.Issues["OPS-9"] = issue

	_, err := c.MoveIssue(context.Background(), "PROJ", 42, "OPS")
	if err == nil || !strings.Contains(err.Error(), "refusing to move within the same project") {
		t.Fatalf("error = %v, want same-project refusal", err)
	}
	if len(f.CreatedIssues) != 0 {
		t.Fatalf("created %d issues, want none", len(f.CreatedIssues))
	}
}

func TestJiraBodyMovedFromKeys(t *testing.T) {
	body := Body("x\n\nMoved from A-1. y\n\nMoved from FOO\\_BAR-42\nMoved from P-12x Moved from -3 Moved from Q- Moved from R-4")
	got := jiraBodyMovedFromKeys(body)
	want := []string{"A-1", "FOO_BAR-42", "R-4"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("keys = %v, want %v", got, want)
	}
	if got := jiraBodyMovedFromKeys("Moved from 2025-12 to 2026-01 Moved from _BAD-1. Moved from \\_BAD-1."); len(got) != 0 {
		t.Fatalf("keys = %v, want none for keys without a leading letter", got)
	}
	if got := jiraBodyMovedFromKeys("no footer"); len(got) != 0 {
		t.Fatalf("keys = %v, want none", got)
	}
}

func TestJiraCanonicalSource(t *testing.T) {
	if p, n := jiraCanonicalSource(&Issue{Key: "CUR-9"}, "OLD", 1); p != "CUR" || n != 9 {
		t.Fatalf("canonical = %s-%d, want CUR-9", p, n)
	}
	if p, n := jiraCanonicalSource(&Issue{Key: "garbage"}, "OLD", 1); p != "OLD" || n != 1 {
		t.Fatalf("fallback = %s-%d, want OLD-1", p, n)
	}
}
