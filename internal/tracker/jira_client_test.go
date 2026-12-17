package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// newTestJiraClient constructs a JiraClient for tests, failing immediately
// on a validation error so call sites can stay a single line.
func newTestJiraClient(t *testing.T, jc jiraClient, baseURL string) *JiraClient {
	t.Helper()
	c, err := NewJiraClient(jc, baseURL)
	if err != nil {
		t.Fatalf("NewJiraClient(%q) returned error: %v", baseURL, err)
	}
	return c
}

// TestJiraClient_ScopedClientBrowseLinksUseSiteURL checks that a client
// built with jira.NewScoped sends REST calls through the API gateway while
// issue browse links stay on the site URL.
func TestJiraClient_ScopedClientBrowseLinksUseSiteURL(t *testing.T) {
	const cloudID = "11111111-2222-3333-4444-555555555555"
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	site := srv.URL + "/site"
	mux.HandleFunc("/site/_edge/tenant_info", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"cloudId":"` + cloudID + `"}`))
	})
	mux.HandleFunc("/gw/ex/jira/"+cloudID+"/rest/api/3/issue/PROJ-7", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"key":"PROJ-7","fields":{"summary":"title"}}`))
	})

	jc, err := jira.NewScoped(jira.ScopedConfig{BaseURL: site, APIURL: srv.URL + "/gw"}, jira.Credentials{Token: "tok"})
	if err != nil {
		t.Fatalf("NewScoped: %v", err)
	}
	issue, err := newTestJiraClient(t, jc, site).GetIssue(context.Background(), "PROJ", 7)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if want := site + "/browse/PROJ-7"; issue.URL != want {
		t.Errorf("issue.URL = %q, want %q", issue.URL, want)
	}
}

// TestJiraDefaultAPIURLMatchesConfig keeps the client default gateway in
// step with the tracker.jira.api_url default.
func TestJiraDefaultAPIURLMatchesConfig(t *testing.T) {
	if jira.DefaultAPIURL != config.DefaultJiraAPIURL {
		t.Errorf("jira.DefaultAPIURL = %q, config.DefaultJiraAPIURL = %q", jira.DefaultAPIURL, config.DefaultJiraAPIURL)
	}
}

func TestNewJiraClient_RejectsCredentialBaseURL(t *testing.T) {
	_, err := NewJiraClient(&FakeJiraClient{}, "https://user:token@acme.atlassian.net")
	if err == nil {
		t.Fatal("NewJiraClient with credential-bearing base URL: got nil error, want an error")
	}
}

func TestJiraClient_GetIssue(t *testing.T) {
	fc := &FakeJiraClient{
		Issues: map[string]*jira.Issue{
			"PROJ-42": {
				Key: "PROJ-42",
				Fields: jira.IssueFields{
					Summary: "Widget is broken",
					Description: map[string]any{
						"type":    "doc",
						"version": 1,
						"content": []any{
							map[string]any{
								"type": "paragraph",
								"content": []any{
									map[string]any{"type": "text", "text": "details here"},
								},
							},
						},
					},
					Labels: []string{"bug"},
				},
			},
		},
	}

	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")
	issue, err := c.GetIssue(context.Background(), "PROJ", 42)
	if err != nil {
		t.Fatalf("GetIssue returned error: %v", err)
	}
	if issue.Number != 42 {
		t.Errorf("issue.Number = %d, want 42", issue.Number)
	}
	if issue.Title != "Widget is broken" {
		t.Errorf("issue.Title = %q, want %q", issue.Title, "Widget is broken")
	}
	if issue.Body != "details here" {
		t.Errorf("issue.Body = %q, want %q", issue.Body, "details here")
	}
	if len(issue.Labels) != 1 || issue.Labels[0] != "bug" {
		t.Errorf("issue.Labels = %+v, want [bug]", issue.Labels)
	}
	if issue.URL != "https://acme.atlassian.net/browse/PROJ-42" {
		t.Errorf("issue.URL = %q, want %q", issue.URL, "https://acme.atlassian.net/browse/PROJ-42")
	}
	if issue.Key != "PROJ-42" {
		t.Errorf("issue.Key = %q, want %q", issue.Key, "PROJ-42")
	}
}

func TestJiraClient_GetIssue_UsesCanonicalKey(t *testing.T) {
	fc := &FakeJiraClient{Issues: map[string]*jira.Issue{
		"proj-42": {Key: "PROJ-42"},
		"proj-43": {},
	}}
	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")
	for _, tt := range []struct {
		number int
		key    string
	}{
		{42, "PROJ-42"},
		{43, "proj-43"},
	} {
		issue, err := c.GetIssue(context.Background(), "proj", tt.number)
		if err != nil {
			t.Fatal(err)
		}
		if issue.Key != tt.key || issue.URL != "https://acme.atlassian.net/browse/"+tt.key {
			t.Errorf("GetIssue(%d) = %+v, want key and URL for %q", tt.number, issue, tt.key)
		}
	}
}

func TestJiraClient_GetIssue_IssueTypeAndCustomFields(t *testing.T) {
	custom := map[string]json.RawMessage{
		"customfield_10875": json.RawMessage(`"https://github.com/acme/widgets/pull/7"`),
	}
	fc := &FakeJiraClient{
		Issues: map[string]*jira.Issue{
			"PROJ-7": {
				Key: "PROJ-7",
				Fields: jira.IssueFields{
					Summary:      "Typed",
					IssueType:    &jira.IssueType{ID: "10001", Name: "Story"},
					CustomFields: custom,
				},
			},
			"PROJ-8": {Key: "PROJ-8", Fields: jira.IssueFields{Summary: "Untyped"}},
		},
	}
	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")

	issue, err := c.GetIssue(context.Background(), "PROJ", 7)
	if err != nil {
		t.Fatalf("GetIssue returned error: %v", err)
	}
	if issue.IssueType != "Story" {
		t.Errorf("issue.IssueType = %q, want %q", issue.IssueType, "Story")
	}
	if got := string(issue.CustomFields["customfield_10875"]); got != `"https://github.com/acme/widgets/pull/7"` {
		t.Errorf("issue.CustomFields[customfield_10875] = %s, want the PR URL", got)
	}

	issue, err = c.GetIssue(context.Background(), "PROJ", 8)
	if err != nil {
		t.Fatalf("GetIssue returned error: %v", err)
	}
	if issue.IssueType != "" || issue.CustomFields != nil {
		t.Errorf("issue without type/custom fields: IssueType = %q, CustomFields = %v; want empty", issue.IssueType, issue.CustomFields)
	}
}

func TestJiraClient_GetIssue_NotFound(t *testing.T) {
	fc := &FakeJiraClient{Issues: map[string]*jira.Issue{}}
	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")

	_, err := c.GetIssue(context.Background(), "PROJ", 999)
	if !IsNotFound(err) {
		t.Errorf("GetIssue error = %v, want tracker.IsNotFound", err)
	}
}

func TestJiraClient_ListComments(t *testing.T) {
	fc := &FakeJiraClient{
		Comments: map[string][]jira.Comment{
			"PROJ-42": {
				{
					ID:      "1",
					Body:    "plain string body",
					Author:  jira.User{DisplayName: "Jane Doe"},
					Created: "2026-08-06T00:00:00.000+0000",
				},
			},
		},
	}
	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")

	comments, err := c.ListComments(context.Background(), "PROJ", 42)
	if err != nil {
		t.Fatalf("ListComments returned error: %v", err)
	}
	if len(comments) != 1 {
		t.Fatalf("len(comments) = %d, want 1", len(comments))
	}
	if comments[0].Body != "plain string body" {
		t.Errorf("comments[0].Body = %q, want %q", comments[0].Body, "plain string body")
	}
	if comments[0].Author != "Jane Doe" {
		t.Errorf("comments[0].Author = %q, want %q", comments[0].Author, "Jane Doe")
	}
}

func TestJiraClient_ListComments_EditedCommentAttributesToEditor(t *testing.T) {
	// Jira sets UpdateAuthor when a comment has been edited, which may
	// differ from Author if someone with Edit-All-Comments rewrote
	// another user's comment. Consumers of tracker.Comment.Author must
	// see the editor's identity, not the original author's, mirroring
	// jirapoll/discover.go's edit-attribution logic (ADR 0054) so a
	// rewritten comment can't be misattributed to whoever originally
	// posted it.
	fc := &FakeJiraClient{
		Comments: map[string][]jira.Comment{
			"PROJ-42": {
				{
					ID:           "1",
					Body:         "edited body",
					Author:       jira.User{DisplayName: "Original Author"},
					UpdateAuthor: jira.User{AccountID: "acct-2", DisplayName: "Editor"},
					Created:      "2026-08-06T00:00:00.000+0000",
					Updated:      "2026-08-06T01:00:00.000+0000",
				},
				{
					ID:      "2",
					Body:    "unedited body",
					Author:  jira.User{DisplayName: "Original Author"},
					Created: "2026-08-06T00:00:00.000+0000",
				},
			},
		},
	}
	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")

	comments, err := c.ListComments(context.Background(), "PROJ", 42)
	if err != nil {
		t.Fatalf("ListComments returned error: %v", err)
	}
	if len(comments) != 2 {
		t.Fatalf("len(comments) = %d, want 2", len(comments))
	}
	if comments[0].Author != "Editor" {
		t.Errorf("edited comment Author = %q, want %q (the editor, not the original author)", comments[0].Author, "Editor")
	}
	if comments[1].Author != "Original Author" {
		t.Errorf("unedited comment Author = %q, want %q (UpdateAuthor unset, so Author stands)", comments[1].Author, "Original Author")
	}
}

func TestJiraClient_ListComments_UpdateAuthorIgnoredWithoutLaterUpdatedTimestamp(t *testing.T) {
	// UpdateAuthor.AccountID alone isn't a reliable edit signal — mirror
	// jirapoll/discover.go's defense-in-depth gate of also requiring
	// Updated to parse and be after Created before trusting it.
	fc := &FakeJiraClient{
		Comments: map[string][]jira.Comment{
			"PROJ-42": {
				{
					ID:           "1",
					Body:         "not actually edited",
					Author:       jira.User{DisplayName: "Original Author"},
					UpdateAuthor: jira.User{AccountID: "acct-2", DisplayName: "Editor"},
					Created:      "2026-08-06T00:00:00.000+0000",
					Updated:      "2026-08-06T00:00:00.000+0000",
				},
				{
					ID:           "2",
					Body:         "unparseable updated timestamp",
					Author:       jira.User{DisplayName: "Original Author"},
					UpdateAuthor: jira.User{AccountID: "acct-2", DisplayName: "Editor"},
					Created:      "2026-08-06T00:00:00.000+0000",
					Updated:      "not-a-timestamp",
				},
			},
		},
	}
	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")

	comments, err := c.ListComments(context.Background(), "PROJ", 42)
	if err != nil {
		t.Fatalf("ListComments returned error: %v", err)
	}
	if len(comments) != 2 {
		t.Fatalf("len(comments) = %d, want 2", len(comments))
	}
	if comments[0].Author != "Original Author" {
		t.Errorf("Updated == Created comment Author = %q, want %q (not after Created, so not treated as edited)", comments[0].Author, "Original Author")
	}
	if comments[1].Author != "Original Author" {
		t.Errorf("unparseable Updated comment Author = %q, want %q (can't confirm edit, so not treated as edited)", comments[1].Author, "Original Author")
	}
}

func TestJiraClient_CreateComment(t *testing.T) {
	fc := &FakeJiraClient{}
	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")

	comment, err := c.CreateComment(context.Background(), "PROJ", 42, "**hello** there")
	if err != nil {
		t.Fatalf("CreateComment returned error: %v", err)
	}
	if fc.CreatedBody != "**hello** there" {
		t.Errorf("underlying jira client received body %q, want %q", fc.CreatedBody, "**hello** there")
	}
	if _, ok := fc.Comments["PROJ-42"]; !ok {
		t.Fatal("expected comment to be created against issue key PROJ-42")
	}
	if comment.Body != "**hello** there" {
		t.Errorf("comment.Body = %q, want %q (Markdown, consistent with ListComments)", comment.Body, "**hello** there")
	}
}

func TestJiraClient_UpdateComment(t *testing.T) {
	fc := &FakeJiraClient{}
	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")

	if err := c.UpdateComment(context.Background(), "PROJ", 42, "50001", "updated text"); err != nil {
		t.Fatalf("UpdateComment returned error: %v", err)
	}
	if fc.UpdatedIssueKey != "PROJ-42" {
		t.Errorf("underlying jira client received issue key %q, want %q", fc.UpdatedIssueKey, "PROJ-42")
	}
	if fc.UpdatedCommentID != "50001" {
		t.Errorf("underlying jira client received comment ID %q, want %q", fc.UpdatedCommentID, "50001")
	}
	if fc.UpdatedBody != "updated text" {
		t.Errorf("underlying jira client received body %q, want %q", fc.UpdatedBody, "updated text")
	}
}

func TestJiraClient_DeleteComment(t *testing.T) {
	fc := &FakeJiraClient{}
	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")
	ctx := context.Background()

	// Create a comment first so we have something to delete.
	_, err := c.CreateComment(ctx, "PROJ", 42, "to be deleted")
	if err != nil {
		t.Fatalf("CreateComment returned error: %v", err)
	}

	comments, err := c.ListComments(ctx, "PROJ", 42)
	if err != nil {
		t.Fatalf("ListComments returned error: %v", err)
	}
	if len(comments) != 1 {
		t.Fatalf("expected 1 comment before delete, got %d", len(comments))
	}

	if err := c.DeleteComment(ctx, "PROJ", 42, comments[0].ID); err != nil {
		t.Fatalf("DeleteComment returned error: %v", err)
	}

	comments, err = c.ListComments(ctx, "PROJ", 42)
	if err != nil {
		t.Fatalf("ListComments returned error: %v", err)
	}
	if len(comments) != 0 {
		t.Errorf("expected 0 comments after delete, got %d", len(comments))
	}
}

func TestJiraClient_DeleteComment_NotFound(t *testing.T) {
	fc := &FakeJiraClient{}
	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")

	err := c.DeleteComment(context.Background(), "PROJ", 42, "nonexistent")
	if err == nil {
		t.Fatal("DeleteComment on nonexistent comment: got nil error, want error")
	}
	if !IsNotFound(err) {
		t.Errorf("DeleteComment error does not satisfy tracker.IsNotFound: %v", err)
	}
}

func TestJiraClient_NotFoundWrapping(t *testing.T) {
	// JiraClient must wrap forge.ErrNotFound into tracker.ErrNotFound so
	// callers using tracker.IsNotFound get the expected result. Verify
	// that the wrapper also preserves the underlying forge.ErrNotFound.
	fc := &FakeJiraClient{Issues: map[string]*jira.Issue{}}
	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")

	_, err := c.GetIssue(context.Background(), "PROJ", 999)
	if err == nil {
		t.Fatal("GetIssue on missing issue: got nil error, want not-found")
	}
	if !IsNotFound(err) {
		t.Errorf("GetIssue error does not satisfy tracker.IsNotFound: %v", err)
	}
	// The underlying forge.ErrNotFound should still be reachable for debug.
	if !errors.Is(err, forge.ErrNotFound) {
		t.Errorf("GetIssue error does not unwrap to forge.ErrNotFound: %v", err)
	}
}

func TestJiraClient_CreateCommentWithMarker(t *testing.T) {
	fc := &FakeJiraClient{}
	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")

	marker := "<!-- fullsend:triage-agent -->"
	comment, err := c.CreateCommentWithMarker(context.Background(), "PROJ", 42, "hello", marker)
	if err != nil {
		t.Fatalf("CreateCommentWithMarker returned error: %v", err)
	}
	if comment.Body != "hello" {
		t.Errorf("comment.Body = %q, want %q", comment.Body, "hello")
	}

	// Verify property was set.
	propKey := "PROJ-42/" + comment.ID
	props, ok := fc.CommentProperties[propKey]
	if !ok {
		t.Fatal("expected comment properties to be set")
	}
	var stored stickyMarkerProperty
	if err := json.Unmarshal(props[stickyPropertyKey], &stored); err != nil {
		t.Fatalf("unmarshal property value: %v", err)
	}
	if stored.Marker != marker {
		t.Errorf("stored marker = %q, want %q", stored.Marker, marker)
	}
}

func TestJiraClient_StatusCommentProperties(t *testing.T) {
	fc := &FakeJiraClient{}
	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")
	ctx := context.Background()
	marker := "<!-- fullsend:agent-status:run-42 -->"

	created, err := c.CreateStatusComment(ctx, "PROJ", 42, "started", marker, false)
	if err != nil {
		t.Fatalf("CreateStatusComment: %v", err)
	}
	if created.Body != "started" {
		t.Errorf("created body = %q, want %q", created.Body, "started")
	}

	found, terminal, err := c.FindStatusComment(ctx, "PROJ", 42, marker)
	if err != nil {
		t.Fatalf("FindStatusComment: %v", err)
	}
	if found == nil {
		t.Fatal("FindStatusComment returned nil")
	}
	if found.ID != created.ID {
		t.Errorf("found ID = %q, want %q", found.ID, created.ID)
	}
	if terminal {
		t.Error("new start comment unexpectedly terminal")
	}
	isStatus, err := c.IsStatusComment(ctx, "PROJ", 42, created.ID)
	if err != nil {
		t.Fatalf("IsStatusComment: %v", err)
	}
	if !isStatus {
		t.Error("property-backed comment was not recognized as a status comment")
	}
	normal, err := c.CreateComment(ctx, "PROJ", 42, "ordinary comment")
	if err != nil {
		t.Fatalf("CreateComment: %v", err)
	}
	isStatus, err = c.IsStatusComment(ctx, "PROJ", 42, normal.ID)
	if err != nil {
		t.Fatalf("IsStatusComment for ordinary comment: %v", err)
	}
	if isStatus {
		t.Error("ordinary comment was recognized as a status comment")
	}

	if err := c.UpdateStatusComment(ctx, "PROJ", 42, created.ID, "finished", marker, true); err != nil {
		t.Fatalf("UpdateStatusComment: %v", err)
	}
	found, terminal, err = c.FindStatusComment(ctx, "PROJ", 42, marker)
	if err != nil {
		t.Fatalf("FindStatusComment after update: %v", err)
	}
	if found == nil {
		t.Fatal("FindStatusComment after update returned nil")
	}
	if found.Body != "finished" {
		t.Errorf("updated body = %q, want %q", found.Body, "finished")
	}
	if !terminal {
		t.Error("updated completion comment is not terminal")
	}
}

func TestJiraClient_FindStatusComment_LegacyFallback(t *testing.T) {
	fc := &FakeJiraClient{}
	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")
	ctx := context.Background()
	marker := "<!-- fullsend:agent-status:legacy-run -->"

	legacy, err := fc.CreateComment(ctx, "PROJ-42", marker+"\n<!-- fullsend:status:terminal -->\nfinished")
	if err != nil {
		t.Fatalf("CreateComment: %v", err)
	}
	found, terminal, err := c.FindStatusComment(ctx, "PROJ", 42, marker)
	if err != nil {
		t.Fatalf("FindStatusComment: %v", err)
	}
	if found == nil || found.ID != legacy.ID {
		t.Fatalf("legacy status comment not found: %+v", found)
	}
	if !terminal {
		t.Error("legacy terminal marker was not recognized")
	}

	found, terminal, err = c.FindStatusComment(ctx, "PROJ", 42, "<!-- fullsend:agent-status:missing -->")
	if err != nil {
		t.Fatalf("FindStatusComment missing marker: %v", err)
	}
	if found != nil || terminal {
		t.Errorf("missing marker returned comment=%+v terminal=%t", found, terminal)
	}
}

func TestJiraClient_UpdateStatusComment_PropertyError(t *testing.T) {
	propertyErr := errors.New("property denied")
	fc := &FakeJiraClient{PropertyError: propertyErr}
	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")

	err := c.UpdateStatusComment(context.Background(), "PROJ", 42, "1", "finished", "marker", true)
	if !errors.Is(err, propertyErr) {
		t.Errorf("UpdateStatusComment error = %v, want wrapped property error", err)
	}
	// The body update runs first, so a property failure happens after
	// the visible body already carries the new content.
	if fc.UpdatedBody != "finished" {
		t.Errorf("updated body = %q, want %q (body must be written before the property)", fc.UpdatedBody, "finished")
	}
}

// A failed body update must not tag the comment as a status comment
// (#10275): the property write happens only after the body update
// succeeds, so the comment keeps its previous terminal state instead of
// being classified terminal while its visible body never changed.
func TestJiraClient_UpdateStatusComment_BodyError_NoProperty(t *testing.T) {
	updateErr := errors.New("update denied")
	fc := &FakeJiraClient{UpdateError: updateErr}
	c := newTestJiraClient(t, fc, "https://jira.example.com")
	ctx := context.Background()
	marker := "<!-- fullsend:agent-status:run-42 -->"

	created, err := c.CreateStatusComment(ctx, "PROJ", 42, "started", marker, false)
	if err != nil {
		t.Fatalf("CreateStatusComment: %v", err)
	}

	err = c.UpdateStatusComment(ctx, "PROJ", 42, created.ID, "finished", marker, true)
	if !errors.Is(err, updateErr) {
		t.Errorf("UpdateStatusComment error = %v, want wrapped body-update error", err)
	}
	if fc.PropertyWrites != 0 {
		t.Errorf("SetCommentProperty called %d times after a failed body update, want 0", fc.PropertyWrites)
	}
	// The comment keeps its pre-update classification: still found by
	// marker, still non-terminal, body never rewritten.
	found, terminal, err := c.FindStatusComment(ctx, "PROJ", 42, marker)
	if err != nil {
		t.Fatalf("FindStatusComment: %v", err)
	}
	if found == nil {
		t.Fatal("FindStatusComment returned nil")
	}
	if terminal {
		t.Error("comment is terminal after a failed body update; the property must not have been written")
	}
	if found.Body != "started" {
		t.Errorf("comment body = %q, want the unchanged %q", found.Body, "started")
	}
}

// A merged body just over jira.MaxMarkdownBytes still posts: the trim
// keeps the status header, as much of the result as fits, the trim
// notice, and the run-details <details> section, in that order, and the
// result stays under the size at which MarkdownToADF rejects input
// (#10275). The fake's UpdateComment runs the real conversion, so this
// fails without the trim.
func TestJiraClient_UpdateStatusComment_TrimsOverLimitMergedBody(t *testing.T) {
	fc := &FakeJiraClient{}
	c := newTestJiraClient(t, fc, "https://jira.example.com")
	ctx := context.Background()
	marker := "<!-- fullsend:agent-status:run-42 -->"

	created, err := c.CreateStatusComment(ctx, "PROJ", 42, "started", marker, false)
	if err != nil {
		t.Fatalf("CreateStatusComment: %v", err)
	}

	const header = "🤖 Finished Triaging issue · ✅ Success · Started 12:00 PM UTC · Completed 12:05 PM UTC"
	const details = "<details>\n<summary>Run details</summary>\n\nRun: https://ci/run/42 · commit a1b2c3d\n\n</details>"
	// A couple hundred bytes over the 32 KiB conversion cap: the merged
	// body must post trimmed, not fail MarkdownToADF.
	const findings = "finding 0123456789 line one\nfinding 0123456789 line two\n\n"
	merged := header + "\n\n" + strings.Repeat(findings, 600) + "\n\n" + details
	if len(merged) <= jira.MaxMarkdownBytes {
		t.Fatalf("test merged body is %d bytes, want over %d", len(merged), jira.MaxMarkdownBytes)
	}

	if err := c.UpdateStatusComment(ctx, "PROJ", 42, created.ID, Body(merged), marker, true); err != nil {
		t.Fatalf("UpdateStatusComment with over-limit merged body: %v", err)
	}
	if len(fc.UpdatedBody) > jira.MaxMarkdownBytes {
		t.Errorf("updated body is %d bytes, want <= %d", len(fc.UpdatedBody), jira.MaxMarkdownBytes)
	}
	if !strings.HasPrefix(fc.UpdatedBody, header+"\n") {
		t.Errorf("updated body must keep the status header first, got:\n%.200s", fc.UpdatedBody)
	}
	if !strings.Contains(fc.UpdatedBody, trimmedResultNotice) {
		t.Errorf("updated body must say the result was trimmed, got:\n%.200s...%s", fc.UpdatedBody, tailExcerpt(fc.UpdatedBody))
	}
	if !strings.HasSuffix(fc.UpdatedBody, details) {
		t.Errorf("updated body must end with the run-details section, got tail:\n%s", tailExcerpt(fc.UpdatedBody))
	}
	if !strings.Contains(fc.UpdatedBody, "finding 0123456789 line one") {
		t.Error("updated body lost the start of the result content; the trim must keep it from the top")
	}
	found, terminal, err := c.FindStatusComment(ctx, "PROJ", 42, marker)
	if err != nil {
		t.Fatalf("FindStatusComment: %v", err)
	}
	if found == nil || found.ID != created.ID {
		t.Fatalf("status comment not found after update: %+v", found)
	}
	if !terminal {
		t.Error("updated completion comment is not terminal")
	}
}

// tailExcerpt returns the last 300 bytes of s for failure messages.
func tailExcerpt(s string) string {
	if len(s) > 300 {
		return s[len(s)-300:]
	}
	return s
}

// The trim cut can land inside a fenced code block; the fence must be
// closed so the trim notice and run-details tail render outside it. The
// closer's bytes count against the cap like any other kept byte, so the
// assembled body must fit for every header alignment — a cut that lands
// exactly on a line boundary is the alignment that used to leave the
// body len(closer) bytes over, and the padding cases shift the header
// (and so the cut) across several alignments.
func TestJiraClient_UpdateStatusComment_TrimsOverLimitBodyInsideFence(t *testing.T) {
	for _, pad := range []string{"", "xx", "xxxx", "xxxxxx", "xxxxxxx", "xxxxxxxx", "xxxxxxxxx"} {
		t.Run(fmt.Sprintf("header pad %d", len(pad)), func(t *testing.T) {
			fc := &FakeJiraClient{}
			c := newTestJiraClient(t, fc, "https://jira.example.com")
			ctx := context.Background()
			marker := "<!-- fullsend:agent-status:run-42 -->"

			created, err := c.CreateStatusComment(ctx, "PROJ", 42, "started", marker, false)
			if err != nil {
				t.Fatalf("CreateStatusComment: %v", err)
			}

			header := "🤖 Finished Triaging issue · ✅ Success · Started 12:00 PM UTC · Completed 12:05 PM UTC" + pad
			const details = "<details>\n<summary>Run details</summary>\n\nRun: https://ci/run/42 · commit a1b2c3d\n\n</details>"
			// An open code fence running past the trim's cut point: the trimmed
			// body must close it so the notice and details aren't swallowed
			// into the code block.
			fenced := "```bash\n" + strings.Repeat("late line abcdefgh\n", 1800)
			merged := header + "\n\n" + fenced + "\n\n" + details
			if len(merged) <= jira.MaxMarkdownBytes {
				t.Fatalf("test merged body is %d bytes, want over %d", len(merged), jira.MaxMarkdownBytes)
			}

			if err := c.UpdateStatusComment(ctx, "PROJ", 42, created.ID, Body(merged), marker, true); err != nil {
				t.Fatalf("UpdateStatusComment with over-limit fenced body: %v", err)
			}
			if len(fc.UpdatedBody) > jira.MaxMarkdownBytes {
				t.Errorf("updated body is %d bytes, want <= %d — the fence closer must fit inside the cap", len(fc.UpdatedBody), jira.MaxMarkdownBytes)
			}
			if !strings.Contains(fc.UpdatedBody, trimmedResultNotice) {
				t.Errorf("updated body must say the result was trimmed, got tail:\n%s", tailExcerpt(fc.UpdatedBody))
			}
			if !strings.HasSuffix(fc.UpdatedBody, details) {
				t.Errorf("updated body must end with the run-details section, got tail:\n%s", tailExcerpt(fc.UpdatedBody))
			}
			// The trimmed result must end with a closed fence before the notice.
			trimmedEnd := strings.Index(fc.UpdatedBody, trimmedResultNotice)
			if trimmedEnd < 0 {
				t.Fatal("trim notice not found")
			}
			result := strings.TrimRight(fc.UpdatedBody[:trimmedEnd], "\n")
			if !strings.HasSuffix(result, "```") {
				t.Errorf("trimmed result must close the fence it was cut in, got tail:\n%s", tailExcerpt(result))
			}
		})
	}
}

// TestFenceOpener pins the CommonMark subset the Jira size trim's fence
// scanner promises (fenceOpener's doc comment): a run of three or more
// backticks or tildes opens a fence, and a backtick fence's info string
// cannot contain a backtick. The caller strips the up to three leading
// spaces CommonMark allows before it calls in.
func TestFenceOpener(t *testing.T) {
	tests := []struct {
		line string
		ch   byte
		run  int
		ok   bool
	}{
		{"```", '`', 3, true},
		{"```go", '`', 3, true},
		{"````", '`', 4, true},
		{"```bash -lc 'echo hi'", '`', 3, true},
		{"~~~", '~', 3, true},
		{"~~~~sh", '~', 4, true},
		{"~~~info with a backtick `x", '~', 3, true}, // only the backtick fence forbids backticks in the info string
		{"``", 0, 0, false},
		{"~~", 0, 0, false},
		{"```info`with`backticks", 0, 0, false},
		{"text", 0, 0, false},
		{"`", 0, 0, false},
		{"", 0, 0, false},
	}
	for _, tt := range tests {
		ch, run, ok := fenceOpener(tt.line)
		if ch != tt.ch || run != tt.run || ok != tt.ok {
			t.Errorf("fenceOpener(%q) = (%q, %d, %v), want (%q, %d, %v)", tt.line, ch, run, ok, tt.ch, tt.run, tt.ok)
		}
	}
}

// TestUnclosedFenceCloser pins the fence state machine behind the Jira
// size trim: which body ends inside an unclosed fence, which closing
// line closes it, and which indentation never opens or closes one
// (unclosedFenceCloser's doc comment).
func TestUnclosedFenceCloser(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		closer string
		open   bool
	}{
		{"open backtick fence", "```go\ncode", "```", true},
		{"open tilde fence", "~~~~\ncode", "~~~~", true},
		{"closing run of the same length closes", "```\ncode\n```", "", false},
		{"longer closing run closes", "```\ncode\n````", "", false},
		{"shorter closing run never closes", "````\ncode\n```", "````", true},
		{"closing run with trailing content never closes", "```\ncode\n```x", "```", true},
		{"wrong character never closes", "```\ncode\n~~~", "```", true},
		{"up to three leading spaces open", "   ```\ncode", "```", true},
		{"up to three leading spaces close", "```\ncode\n   ```", "", false},
		{"deeper indentation never opens", "    ```\ncode", "", false},
		{"deeper indentation never closes", "```\ncode\n    ```", "```", true},
		{"body outside any fence", "just text", "", false},
		{"empty body", "", "", false},
	}
	for _, tt := range tests {
		closer, open := unclosedFenceCloser(tt.body)
		if closer != tt.closer || open != tt.open {
			t.Errorf("unclosedFenceCloser(%q) = (%q, %v), want (%q, %v) (%s)",
				tt.body, closer, open, tt.closer, tt.open, tt.name)
		}
	}
}

func TestJiraClient_FindCommentByMarkerProperty(t *testing.T) {
	fc := &FakeJiraClient{}
	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")
	ctx := context.Background()
	marker := "<!-- fullsend:triage-agent -->"

	// Create a comment with a property-based marker.
	_, err := c.CreateCommentWithMarker(ctx, "PROJ", 42, "content", marker)
	if err != nil {
		t.Fatalf("CreateCommentWithMarker: %v", err)
	}

	// List raw Jira comments and find by property.
	jiraComments, err := c.ListJiraComments(ctx, "PROJ", 42)
	if err != nil {
		t.Fatalf("ListJiraComments: %v", err)
	}

	found := c.FindCommentByMarkerProperty(jiraComments, marker)
	if found == nil {
		t.Fatal("FindCommentByMarkerProperty returned nil, want a match")
	}
	if found.ID != "1" {
		t.Errorf("found.ID = %q, want %q", found.ID, "1")
	}

	// Search for a different marker: should not find.
	notFound := c.FindCommentByMarkerProperty(jiraComments, "<!-- other -->")
	if notFound != nil {
		t.Errorf("FindCommentByMarkerProperty should return nil for non-matching marker, got %+v", notFound)
	}
}

// A marker property stored in its run-scoped form (#10277,
// "<!-- fullsend:review-agent:<runID> -->") is still found by a lookup
// with the base marker: the property keeps the marker the posting door
// chose, so the lookup must accept the scope without rewriting storage.
func TestJiraClient_FindCommentByMarkerProperty_MatchesRunScopedStorage(t *testing.T) {
	fc := &FakeJiraClient{}
	c := newTestJiraClient(t, fc, "https://jira.example.com")
	ctx := context.Background()
	const base = "<!-- fullsend:review-agent -->"

	_, err := c.CreateCommentWithMarker(ctx, "PROJ", 42, "content", "<!-- fullsend:review-agent:9876543210 -->")
	if err != nil {
		t.Fatalf("CreateCommentWithMarker: %v", err)
	}
	jiraComments, err := c.ListJiraComments(ctx, "PROJ", 42)
	if err != nil {
		t.Fatalf("ListJiraComments: %v", err)
	}

	if found := c.FindCommentByMarkerProperty(jiraComments, base); found == nil {
		t.Fatal("FindCommentByMarkerProperty returned nil for a base lookup over run-scoped storage, want a match")
	}
}

func TestJiraClient_FindCommentByMarkerProperty_LegacyFallback(t *testing.T) {
	fc := &FakeJiraClient{}
	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")
	ctx := context.Background()
	marker := "<!-- fullsend:triage-agent -->"

	// Create a legacy comment: marker in body, no property.
	legacyBody := marker + "\nlegacy content"
	_, err := fc.CreateComment(ctx, "PROJ-42", legacyBody)
	if err != nil {
		t.Fatalf("CreateComment (legacy): %v", err)
	}

	jiraComments, err := c.ListJiraComments(ctx, "PROJ", 42)
	if err != nil {
		t.Fatalf("ListJiraComments: %v", err)
	}

	// Should find via body-text fallback.
	found := c.FindCommentByMarkerProperty(jiraComments, marker)
	if found == nil {
		t.Fatal("FindCommentByMarkerProperty should find legacy comment via body fallback")
	}
}

// A comment that quotes the sticky marker must not be picked by the
// legacy body fallback: neither a sibling agent's property-backed comment
// (even one whose body opens with the quoted marker) nor a property-free
// comment that quotes it below other content.
func TestJiraClient_FindCommentByMarkerProperty_IgnoresQuotedMarker(t *testing.T) {
	fc := &FakeJiraClient{}
	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")
	ctx := context.Background()
	marker := "<!-- fullsend:triage-agent -->"

	if _, err := c.CreateCommentWithMarker(ctx, "PROJ", 42, Body("review notes\n\n"+marker+"\n\nquoted"), "<!-- fullsend:review-agent -->"); err != nil {
		t.Fatalf("CreateCommentWithMarker (mid-body quote): %v", err)
	}
	if _, err := c.CreateCommentWithMarker(ctx, "PROJ", 42, Body(marker+"\nquoted at the top"), "<!-- fullsend:code-agent -->"); err != nil {
		t.Fatalf("CreateCommentWithMarker (top quote): %v", err)
	}
	if _, err := c.CreateStatusComment(ctx, "PROJ", 42, Body(marker+"\nstatus"), "<!-- fullsend:agent-status:run-1 -->", false); err != nil {
		t.Fatalf("CreateStatusComment: %v", err)
	}
	if _, err := fc.CreateComment(ctx, "PROJ-42", "plain comment\n\n"+marker+"\n\nquoted"); err != nil {
		t.Fatalf("CreateComment: %v", err)
	}

	jiraComments, err := c.ListJiraComments(ctx, "PROJ", 42)
	if err != nil {
		t.Fatalf("ListJiraComments: %v", err)
	}
	if found := c.FindCommentByMarkerProperty(jiraComments, marker); found != nil {
		t.Errorf("FindCommentByMarkerProperty matched a comment that only quotes the marker: ID %s", found.ID)
	}

	// A legacy comment (marker at the top, no property) is still found,
	// even after the quoting comments.
	legacy, err := fc.CreateComment(ctx, "PROJ-42", "\n"+marker+"\nlegacy content")
	if err != nil {
		t.Fatalf("CreateComment (legacy): %v", err)
	}
	jiraComments, err = c.ListJiraComments(ctx, "PROJ", 42)
	if err != nil {
		t.Fatalf("ListJiraComments: %v", err)
	}
	found := c.FindCommentByMarkerProperty(jiraComments, marker)
	if found == nil || found.ID != legacy.ID {
		t.Fatalf("FindCommentByMarkerProperty = %+v, want legacy comment %s", found, legacy.ID)
	}
	if got := c.FindCommentByMarkerProperty(jiraComments, ""); got != nil {
		t.Errorf("empty marker matched comment %s via legacy fallback", got.ID)
	}
}

// Agent text that quotes a status marker must not make a comment count as
// a status comment; a legacy status comment (marker at the top, no
// property) still does.
func TestJiraClient_IsStatusComment_IgnoresQuotedStatusMarker(t *testing.T) {
	fc := &FakeJiraClient{}
	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")
	ctx := context.Background()
	statusMarker := StatusMarkerOpener + "run-7 -->"

	sticky, err := c.CreateCommentWithMarker(ctx, "PROJ", 42, Body(statusMarker+"\nagent body opening with a status marker"), "<!-- fullsend:review-agent -->")
	if err != nil {
		t.Fatalf("CreateCommentWithMarker: %v", err)
	}
	quoted, err := fc.CreateComment(ctx, "PROJ-42", "Agent output:\n\n"+statusMarker+"\n\nend")
	if err != nil {
		t.Fatalf("CreateComment (quoted): %v", err)
	}
	prose, err := fc.CreateComment(ctx, "PROJ-42", "mentions "+StatusMarkerPrefix+" in prose")
	if err != nil {
		t.Fatalf("CreateComment (prose): %v", err)
	}
	legacy, err := fc.CreateComment(ctx, "PROJ-42", statusMarker+"\n<!-- fullsend:status:terminal -->\nfinished")
	if err != nil {
		t.Fatalf("CreateComment (legacy): %v", err)
	}

	for _, tc := range []struct {
		name string
		id   string
		want bool
	}{
		{"sticky comment opening with a status marker", sticky.ID, false},
		{"property-free comment quoting a status marker", quoted.ID, false},
		{"prose mentioning the status prefix", prose.ID, false},
		{"legacy status comment", legacy.ID, true},
	} {
		got, err := c.IsStatusComment(ctx, "PROJ", 42, tc.id)
		if err != nil {
			t.Fatalf("%s: IsStatusComment: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: IsStatusComment = %t, want %t", tc.name, got, tc.want)
		}
	}
}

// The legacy status-comment lookup must not match a comment that only
// quotes the run's marker.
func TestJiraClient_FindStatusComment_IgnoresQuotedMarker(t *testing.T) {
	fc := &FakeJiraClient{}
	c := newTestJiraClient(t, fc, "https://acme.atlassian.net")
	ctx := context.Background()
	marker := StatusMarkerOpener + "run-9 -->"

	if _, err := fc.CreateComment(ctx, "PROJ-42", "quoting\n\n"+marker+"\n<!-- fullsend:status:terminal -->"); err != nil {
		t.Fatalf("CreateComment: %v", err)
	}
	if _, err := c.CreateCommentWithMarker(ctx, "PROJ", 42, Body(marker+"\nsticky body"), "<!-- fullsend:review-agent -->"); err != nil {
		t.Fatalf("CreateCommentWithMarker: %v", err)
	}
	found, terminal, err := c.FindStatusComment(ctx, "PROJ", 42, marker)
	if err != nil {
		t.Fatalf("FindStatusComment: %v", err)
	}
	if found != nil || terminal {
		t.Errorf("FindStatusComment = (%+v, %t), want no match for a quoted marker", found, terminal)
	}
}

func TestNewFakeJiraClient(t *testing.T) {
	c, err := NewFakeJiraClient("https://acme.atlassian.net")
	if err != nil {
		t.Fatalf("NewFakeJiraClient returned error: %v", err)
	}

	ctx := context.Background()
	created, err := c.CreateComment(ctx, "PROJ", 42, "test comment")
	if err != nil {
		t.Fatalf("CreateComment returned error: %v", err)
	}
	if created.ID == "" {
		t.Error("CreateComment returned empty ID")
	}
	if created.Body != "test comment" {
		t.Errorf("CreateComment body = %q, want %q", created.Body, "test comment")
	}
}

var _ Client = (*JiraClient)(nil)
var _ StatusCommentClient = (*JiraClient)(nil)
var _ Linker = (*JiraClient)(nil)
var _ Mover = (*JiraClient)(nil)
var _ Labeler = (*JiraClient)(nil)

func TestJiraClient_AuthenticatedUser(t *testing.T) {
	jc, fj, err := NewFakeJiraClientWithFake("https://acme.atlassian.net")
	if err != nil {
		t.Fatal(err)
	}
	got, err := jc.AuthenticatedUser(context.Background())
	if err != nil || got != FakeJiraBot.AccountID {
		t.Fatalf("AuthenticatedUser() = %q, %v; want the account ID, not the display name", got, err)
	}

	fj.Myself = jira.User{DisplayName: "no account id"}
	got, err = jc.AuthenticatedUser(context.Background())
	if err != nil || got != "" {
		t.Fatalf("AuthenticatedUser() = %q, %v; want an empty account ID passed through for the caller to reject", got, err)
	}

	fj.MyselfError = errors.New("401")
	if _, err := jc.AuthenticatedUser(context.Background()); err == nil {
		t.Fatal("AuthenticatedUser() must return the GetMyself error")
	}
}

// TestJiraClient_AuthenticatedAccountID pins the identity method the
// authorization gate asserts (tracker.CommentAuthorIdentity): the
// account ID is returned verbatim — never the display name — an empty
// account ID is passed through for the caller to reject, and the
// GetMyself error surfaces unchanged.
func TestJiraClient_AuthenticatedAccountID(t *testing.T) {
	jc, fj, err := NewFakeJiraClientWithFake("https://acme.atlassian.net")
	if err != nil {
		t.Fatal(err)
	}
	got, err := jc.AuthenticatedAccountID(context.Background())
	if err != nil || got != FakeJiraBot.AccountID {
		t.Fatalf("AuthenticatedAccountID() = %q, %v; want the account ID, not the display name", got, err)
	}

	fj.Myself = jira.User{DisplayName: "no account id"}
	got, err = jc.AuthenticatedAccountID(context.Background())
	if err != nil || got != "" {
		t.Fatalf("AuthenticatedAccountID() = %q, %v; want an empty account ID passed through for the caller to reject", got, err)
	}

	fj.MyselfError = errors.New("401")
	if _, err := jc.AuthenticatedAccountID(context.Background()); err == nil {
		t.Fatal("AuthenticatedAccountID() must return the GetMyself error")
	}
}

func TestJiraClient_LinkIssues(t *testing.T) {
	jc, fj, err := NewFakeJiraClientWithFake("https://acme.atlassian.net")
	if err != nil {
		t.Fatal(err)
	}
	if err := jc.LinkIssues(context.Background(), "PROJ", 123, "OTHER", 456, "Blocks"); err != nil {
		t.Fatalf("LinkIssues returned error: %v", err)
	}
	want := FakeJiraLink{Type: "Blocks", InwardIssue: "PROJ-123", OutwardIssue: "OTHER-456"}
	if len(fj.Links) != 1 || fj.Links[0] != want {
		t.Fatalf("Links = %+v, want [%+v] (from issue as inward, to issue as outward)", fj.Links, want)
	}
}

func TestJiraClient_LinkIssues_NotFound(t *testing.T) {
	jc, fj, err := NewFakeJiraClientWithFake("https://acme.atlassian.net")
	if err != nil {
		t.Fatal(err)
	}
	fj.LinkError = fmt.Errorf("link PROJ-1 to PROJ-2 (Blocks): %w", forge.ErrNotFound)
	err = jc.LinkIssues(context.Background(), "PROJ", 1, "PROJ", 2, "Blocks")
	if !IsNotFound(err) {
		t.Fatalf("LinkIssues error = %v, want one satisfying IsNotFound", err)
	}
	if len(fj.Links) != 0 {
		t.Fatalf("Links = %+v, want none recorded on error", fj.Links)
	}
}

func TestJiraClient_CreateIssue(t *testing.T) {
	jc, fj, err := NewFakeJiraClientWithFake("https://acme.atlassian.net")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	issue, err := jc.CreateIssue(ctx, "PROJ", "Sub-task title", "Some **bold** text", CreateIssueOptions{
		IssueType: "10003",
		Parent:    "PROJ-42",
	})
	if err != nil {
		t.Fatalf("CreateIssue returned error: %v", err)
	}
	want := jira.CreateIssueInput{
		ProjectKey:  "PROJ",
		IssueType:   "10003",
		ParentKey:   "PROJ-42",
		Summary:     "Sub-task title",
		Description: "Some **bold** text",
	}
	if len(fj.CreatedIssues) != 1 || fj.CreatedIssues[0] != want {
		t.Fatalf("CreatedIssues = %+v, want [%+v]", fj.CreatedIssues, want)
	}
	if stored := fj.Issues[issue.Key].Fields.IssueType; stored == nil || stored.ID != "10003" {
		t.Errorf("stored issue type = %+v, want ID 10003", stored)
	}
	if issue.Number != 1 || issue.Title != "Sub-task title" || issue.Body != "Some **bold** text" ||
		issue.URL != "https://acme.atlassian.net/browse/PROJ-1" {
		t.Errorf("CreateIssue returned unexpected issue: %+v", issue)
	}

	// The created issue is addressable through GetIssue with the returned
	// number, and its description round-trips through ADF.
	got, err := jc.GetIssue(ctx, "PROJ", issue.Number)
	if err != nil {
		t.Fatalf("GetIssue returned error: %v", err)
	}
	if got.Title != "Sub-task title" || got.Body != "Some **bold** text" {
		t.Errorf("GetIssue after CreateIssue = %+v", got)
	}
}

func TestJiraClient_CreateIssue_NamedTypeRoundTrips(t *testing.T) {
	jc, _, err := NewFakeJiraClientWithFake("https://acme.atlassian.net")
	if err != nil {
		t.Fatal(err)
	}
	created, err := jc.CreateIssue(context.Background(), "PROJ", "Task title", "body", CreateIssueOptions{IssueType: "Task"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := jc.GetIssue(context.Background(), "PROJ", created.Number)
	if err != nil {
		t.Fatal(err)
	}
	if got.IssueType != "Task" {
		t.Errorf("GetIssue after CreateIssue type = %q, want Task", got.IssueType)
	}
}

func TestJiraClient_CreateIssue_RequiresIssueType(t *testing.T) {
	jc, fj, err := NewFakeJiraClientWithFake("https://acme.atlassian.net")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jc.CreateIssue(context.Background(), "PROJ", "t", "", CreateIssueOptions{}); err == nil {
		t.Fatal("CreateIssue without an issue type should return an error")
	}
	if len(fj.CreatedIssues) != 0 {
		t.Errorf("CreateIssue created %d issues, want none", len(fj.CreatedIssues))
	}
}

func TestJiraClient_CreateIssue_NotFound(t *testing.T) {
	jc, fj, err := NewFakeJiraClientWithFake("https://acme.atlassian.net")
	if err != nil {
		t.Fatal(err)
	}
	fj.CreateIssueError = &jira.APIError{StatusCode: 404, Message: "project not found"}
	_, err = jc.CreateIssue(context.Background(), "NOPE", "t", "", CreateIssueOptions{IssueType: "10003"})
	if !IsNotFound(err) {
		t.Fatalf("CreateIssue error = %v, want IsNotFound", err)
	}
}

// badKeyJiraClient returns a created issue whose key has no numeric part.
type badKeyJiraClient struct {
	FakeJiraClient
	key string
}

func (b *badKeyJiraClient) CreateIssue(_ context.Context, _ jira.CreateIssueInput) (*jira.CreatedIssue, error) {
	return &jira.CreatedIssue{Key: b.key}, nil
}

func TestJiraClient_CreateIssue_ReturnsJiraKey(t *testing.T) {
	// The requested project spelling differs from the key Jira returns.
	c := newTestJiraClient(t, &badKeyJiraClient{key: "PROJ-7"}, "https://acme.atlassian.net")
	issue, err := c.CreateIssue(context.Background(), "proj", "t", "", CreateIssueOptions{IssueType: "10003"})
	if err != nil {
		t.Fatalf("CreateIssue returned error: %v", err)
	}
	if issue.Key != "PROJ-7" || issue.Number != 7 || issue.URL != "https://acme.atlassian.net/browse/PROJ-7" {
		t.Errorf("CreateIssue returned unexpected issue: %+v", issue)
	}
}

func TestJiraClient_CreateIssue_UnexpectedKey(t *testing.T) {
	for _, key := range []string{"", "PROJ", "-1", "PROJ-abc", "PROJ-0"} {
		c := newTestJiraClient(t, &badKeyJiraClient{key: key}, "https://acme.atlassian.net")
		if _, err := c.CreateIssue(context.Background(), "PROJ", "t", "", CreateIssueOptions{IssueType: "10003"}); err == nil {
			t.Errorf("CreateIssue with returned key %q should return an error", key)
		}
	}
}

func TestJiraClient_AddIssueLabel(t *testing.T) {
	fake := &FakeJiraClient{Issues: map[string]*jira.Issue{"PROJ-7": {Fields: jira.IssueFields{Labels: []string{"existing"}}}}}
	client := newTestJiraClient(t, fake, "https://example.atlassian.net")
	for range 2 {
		if err := client.AddIssueLabel(context.Background(), "PROJ", 7, "ai-coding-agent"); err != nil {
			t.Fatal(err)
		}
	}
	labels := fake.Issues["PROJ-7"].Fields.Labels
	if len(labels) != 2 || labels[0] != "existing" || labels[1] != "ai-coding-agent" {
		t.Fatalf("labels = %v", labels)
	}
	if err := client.AddIssueLabel(context.Background(), "PROJ", 999, "ai-coding-agent"); err == nil {
		t.Fatal("expected missing issue error")
	}
	if fake.LabelWrites != 1 {
		t.Fatalf("LabelWrites = %d, want 1 (a repeated add changes nothing)", fake.LabelWrites)
	}
}

func TestJiraClient_RemoveIssueLabel(t *testing.T) {
	fake := &FakeJiraClient{Issues: map[string]*jira.Issue{"PROJ-7": {Fields: jira.IssueFields{Labels: []string{"existing", "ai-coding-agent"}}}}}
	client := newTestJiraClient(t, fake, "https://example.atlassian.net")
	for range 2 {
		if err := client.RemoveIssueLabel(context.Background(), "PROJ", 7, "ai-coding-agent"); err != nil {
			t.Fatal(err)
		}
	}
	labels := fake.Issues["PROJ-7"].Fields.Labels
	if len(labels) != 1 || labels[0] != "existing" {
		t.Fatalf("labels = %v", labels)
	}
	if fake.LabelWrites != 1 {
		t.Fatalf("LabelWrites = %d, want 1 (a repeated remove changes nothing)", fake.LabelWrites)
	}
	if err := client.RemoveIssueLabel(context.Background(), "PROJ", 999, "ai-coding-agent"); err == nil {
		t.Fatal("expected missing issue error")
	}
	fake.LabelError = errors.New("denied")
	if err := client.RemoveIssueLabel(context.Background(), "PROJ", 7, "existing"); err == nil {
		t.Fatal("expected LabelError")
	}
	if err := client.RemoveIssueLabel(context.Background(), "PROJ", 7, "absent"); err != nil {
		t.Fatalf("removing an absent label sends no update, so LabelError is not reached: %v", err)
	}
}

// Direct coverage of fitStatusBodyForJira's edge branches: bodies under
// the limit pass through untouched, bodies with no structure to
// preserve fail visibly rather than being corrupted, and bodies without
// a <details> tail still trim to fit with the header first and the
// notice last.
func TestFitStatusBodyForJira(t *testing.T) {
	t.Run("under limit unchanged", func(t *testing.T) {
		body := "header line\n\nresult content\n\n<details>\nsummary\n\n</details>"
		if got := fitStatusBodyForJira(body); got != body {
			t.Errorf("fitStatusBodyForJira changed an under-limit body:\n%q", got)
		}
	})
	t.Run("single-line over-limit body returned unchanged", func(t *testing.T) {
		// No newline means no header to preserve; the conversion must
		// fail downstream (and so no property write) rather than the
		// trim corrupting the body.
		body := strings.Repeat("x", jira.MaxMarkdownBytes+100)
		if got := fitStatusBodyForJira(body); got != body {
			t.Errorf("fitStatusBodyForJira trimmed a headerless body")
		}
	})
	t.Run("no details section trims to header plus notice", func(t *testing.T) {
		body := "header line\n\n" + strings.Repeat("result para\n\n", 7000)
		got := fitStatusBodyForJira(body)
		if len(got) > jira.MaxMarkdownBytes {
			t.Errorf("trimmed body is %d bytes, want <= %d", len(got), jira.MaxMarkdownBytes)
		}
		if !strings.HasPrefix(got, "header line\n\n") {
			t.Errorf("trimmed body must keep the header first, got:\n%.100s", got)
		}
		if !strings.HasSuffix(got, trimmedResultNotice) {
			t.Errorf("trimmed body must end with the trim notice, got tail:\n%s", tailExcerpt(got))
		}
		if !strings.Contains(got, "result para") {
			t.Error("trimmed body lost the start of the result content")
		}
	})
	t.Run("closed fence before the cut is not re-closed", func(t *testing.T) {
		body := "header line\n\n```bash\nshort\n```\n\n" + strings.Repeat("result para\n\n", 7000)
		got := fitStatusBodyForJira(body)
		trimmedEnd := strings.Index(got, trimmedResultNotice)
		if trimmedEnd < 0 {
			t.Fatal("trim notice not found")
		}
		result := strings.TrimRight(got[:trimmedEnd], "\n")
		if strings.HasSuffix(result, "```") {
			t.Errorf("a fence closed before the cut point must not be re-closed, got tail:\n%s", tailExcerpt(result))
		}
		if len(got) > jira.MaxMarkdownBytes {
			t.Errorf("trimmed body is %d bytes, want <= %d", len(got), jira.MaxMarkdownBytes)
		}
	})
	t.Run("oversized details tail is trimmed with the content", func(t *testing.T) {
		// A body whose last <details> block cannot fit beside the
		// header, separators and trim notice must not be preserved as
		// the tail: preserving it kept the rebuilt comment over the
		// cap and Jira rejected the merge (#10275's failure mode).
		details := "<details>\n<summary>Result details</summary>\n\n" + strings.Repeat("d", jira.MaxMarkdownBytes) + "\n\n</details>"
		body := "header line\n\n" + strings.Repeat("result para\n\n", 7000) + details
		got := fitStatusBodyForJira(body)
		if len(got) > jira.MaxMarkdownBytes {
			t.Errorf("trimmed body is %d bytes, want <= %d", len(got), jira.MaxMarkdownBytes)
		}
		if !strings.HasPrefix(got, "header line\n\n") {
			t.Errorf("trimmed body must keep the header first, got:\n%.100s", got)
		}
		if !strings.HasSuffix(got, trimmedResultNotice) {
			t.Errorf("trimmed body must end with the trim notice, got tail:\n%s", tailExcerpt(got))
		}
		if strings.Contains(got, "<details>") {
			t.Error("a details block the frame cannot carry must be trimmed with the content, not preserved as the tail")
		}
	})
}
