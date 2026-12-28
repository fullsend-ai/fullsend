package tracker

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func newMoveFake(srcPrivate, dstPrivate bool) *forge.FakeClient {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend[bot]"
	fc.Repos = []forge.Repository{
		{FullName: "acme/widgets", Private: srcPrivate},
		{FullName: "acme/gadgets", Private: dstPrivate},
		{FullName: "group/subgroup/project", Private: dstPrivate},
	}
	fc.OpenIssues = map[string][]forge.Issue{
		"acme/widgets": {{
			Number: 42,
			Title:  "Widget is broken",
			Body:   "steps to reproduce",
			URL:    "https://github.com/acme/widgets/issues/42",
			Labels: []string{"bug", "needs-triage"},
		}},
		"group/subgroup/src": {{
			Number: 7,
			Title:  "Nested",
			Body:   "from nested",
			URL:    "https://gitlab.example.com/group/subgroup/src/-/issues/7",
		}},
	}
	fc.Repos = append(fc.Repos, forge.Repository{FullName: "group/subgroup/src", Private: srcPrivate})
	return fc
}

func TestForgeClient_MoveIssue(t *testing.T) {
	fc := newMoveFake(true, true)
	c := NewForgeClient(fc)

	got, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}
	if got.Method != MoveMethodCloseAndRecreate {
		t.Fatalf("Method = %q, want %q", got.Method, MoveMethodCloseAndRecreate)
	}
	if got.SourceProject != "acme/widgets" || got.SourceNumber != 42 {
		t.Fatalf("source = %s#%d", got.SourceProject, got.SourceNumber)
	}
	if got.DestProject != "acme/gadgets" || got.DestNumber != 1 {
		t.Fatalf("dest = %s#%d", got.DestProject, got.DestNumber)
	}
	if got.DestURL != "https://github.com/acme/gadgets/issues/1" {
		t.Fatalf("DestURL = %q", got.DestURL)
	}

	if len(fc.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d, want 1", len(fc.CreatedIssues))
	}
	created := fc.CreatedIssues[0]
	if created.Owner != "acme" || created.Repo != "gadgets" {
		t.Fatalf("created in %s/%s", created.Owner, created.Repo)
	}
	if created.Title != "Widget is broken" {
		t.Fatalf("title = %q", created.Title)
	}
	if len(created.Labels) != 0 {
		t.Fatalf("labels copied: %v", created.Labels)
	}
	if !strings.Contains(created.Body, "steps to reproduce") {
		t.Fatalf("body missing original text: %q", created.Body)
	}
	if !strings.Contains(created.Body, "Moved from acme/widgets#42") {
		t.Fatalf("body missing provenance: %q", created.Body)
	}
	if !strings.Contains(created.Body, `<!-- fullsend:move:{"source":"acme/widgets#42"} -->`) {
		t.Fatalf("body missing marker: %q", created.Body)
	}

	if len(fc.ClosedIssues) != 1 || fc.ClosedIssues[0] != (forge.ClosedIssueRecord{Owner: "acme", Repo: "widgets", Number: 42}) {
		t.Fatalf("ClosedIssues = %+v", fc.ClosedIssues)
	}

	srcComments := fc.IssueComments["acme/widgets/42"]
	if len(srcComments) != 1 || srcComments[0].Author != "fullsend[bot]" {
		t.Fatalf("source comments = %+v", srcComments)
	}
	if !strings.Contains(srcComments[0].Body, "Moved to acme/gadgets#1") {
		t.Fatalf("source comment = %q", srcComments[0].Body)
	}
	dstComments := fc.IssueComments["acme/gadgets/1"]
	if len(dstComments) != 1 || !strings.Contains(dstComments[0].Body, "moved from acme/widgets#42") {
		t.Fatalf("dest comments = %+v", dstComments)
	}
}

func TestForgeClient_MoveIssue_NestedGitLabProject(t *testing.T) {
	fc := newMoveFake(false, false)
	c := NewForgeClient(fc)

	got, err := c.MoveIssue(context.Background(), "group/subgroup/src", 7, "group/subgroup/project")
	if err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}
	if got.DestProject != "group/subgroup/project" {
		t.Fatalf("DestProject = %q", got.DestProject)
	}
	if len(fc.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d", len(fc.CreatedIssues))
	}
	if fc.CreatedIssues[0].Owner != "group/subgroup" || fc.CreatedIssues[0].Repo != "project" {
		t.Fatalf("created in %s/%s", fc.CreatedIssues[0].Owner, fc.CreatedIssues[0].Repo)
	}
	if len(fc.ClosedIssues) != 1 || fc.ClosedIssues[0].Owner != "group/subgroup" || fc.ClosedIssues[0].Repo != "src" {
		t.Fatalf("ClosedIssues = %+v", fc.ClosedIssues)
	}
}

func TestForgeClient_MoveIssue_PrivateToPublicRejected(t *testing.T) {
	fc := newMoveFake(true, false)
	c := NewForgeClient(fc)

	_, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err == nil || !strings.Contains(err.Error(), "private") {
		t.Fatalf("error = %v, want private→public refusal", err)
	}
	if len(fc.CreatedIssues) != 0 || len(fc.ClosedIssues) != 0 {
		t.Fatalf("mutations on refusal: created=%d closed=%d", len(fc.CreatedIssues), len(fc.ClosedIssues))
	}
}

func TestForgeClient_MoveIssue_PrivateToInternalRejected(t *testing.T) {
	fc := newMoveFake(true, true)
	for i, r := range fc.Repos {
		switch r.FullName {
		case "acme/widgets":
			fc.Repos[i].Visibility = "private"
		case "acme/gadgets":
			fc.Repos[i].Visibility = "internal"
		}
	}
	c := NewForgeClient(fc)

	_, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err == nil || !strings.Contains(err.Error(), "internal") {
		t.Fatalf("error = %v, want private→internal refusal", err)
	}
	if len(fc.CreatedIssues) != 0 || len(fc.ClosedIssues) != 0 || len(fc.IssueComments) != 0 || len(fc.UpdatedIssueBodies) != 0 {
		t.Fatalf("mutations on refusal: created=%d closed=%d comments=%d bodies=%d",
			len(fc.CreatedIssues), len(fc.ClosedIssues), len(fc.IssueComments), len(fc.UpdatedIssueBodies))
	}
}

func TestForgeClient_MoveIssue_ConfidentialRejected(t *testing.T) {
	fc := newMoveFake(false, false)
	fc.OpenIssues["acme/widgets"][0].Confidential = true
	c := NewForgeClient(fc)

	_, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err == nil || !strings.Contains(err.Error(), "confidential") {
		t.Fatalf("error = %v, want confidential refusal", err)
	}
	if len(fc.CreatedIssues) != 0 || len(fc.ClosedIssues) != 0 || len(fc.IssueComments) != 0 {
		t.Fatalf("mutations on confidential refusal: created=%d closed=%d comments=%d",
			len(fc.CreatedIssues), len(fc.ClosedIssues), len(fc.IssueComments))
	}
}

func TestForgeClient_MoveIssue_PullRequestRejected(t *testing.T) {
	fc := newMoveFake(false, false)
	fc.OpenIssues["acme/widgets"][0].IsPullRequest = true
	c := NewForgeClient(fc)

	_, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err == nil || !strings.Contains(err.Error(), "pull request") {
		t.Fatalf("error = %v, want pull request refusal", err)
	}
	if len(fc.CreatedIssues) != 0 || len(fc.ClosedIssues) != 0 {
		t.Fatalf("mutations on PR refusal: created=%d closed=%d", len(fc.CreatedIssues), len(fc.ClosedIssues))
	}
}

func TestForgeClient_MoveIssue_PublicToPrivateAllowed(t *testing.T) {
	fc := newMoveFake(false, true)
	c := NewForgeClient(fc)

	if _, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets"); err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}
	if len(fc.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d", len(fc.CreatedIssues))
	}
}

func TestForgeClient_MoveIssue_DestNotFound(t *testing.T) {
	fc := newMoveFake(true, true)
	c := NewForgeClient(fc)

	_, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/missing")
	if !IsNotFound(err) {
		t.Fatalf("error = %v, want IsNotFound", err)
	}
	if len(fc.CreatedIssues) != 0 {
		t.Fatalf("created dest for missing repo")
	}
}

func TestForgeClient_MoveIssue_SourceNotFound(t *testing.T) {
	fc := newMoveFake(true, true)
	c := NewForgeClient(fc)

	_, err := c.MoveIssue(context.Background(), "acme/widgets", 99, "acme/gadgets")
	if !IsNotFound(err) {
		t.Fatalf("error = %v, want IsNotFound", err)
	}
}

func TestForgeClient_MoveIssue_SameProject(t *testing.T) {
	fc := newMoveFake(true, true)
	c := NewForgeClient(fc)

	_, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/widgets")
	if err == nil || !strings.Contains(err.Error(), "same project") {
		t.Fatalf("error = %v, want same project", err)
	}
	if len(fc.CreatedIssues) != 0 {
		t.Fatalf("created issue in same project")
	}
}

func TestForgeClient_MoveIssue_EmptyAuthenticatedUser(t *testing.T) {
	fc := newMoveFake(true, true)
	fc.AuthenticatedUser = ""
	c := NewForgeClient(fc)

	_, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err == nil || !strings.Contains(err.Error(), "authenticated user is empty") {
		t.Fatalf("error = %v", err)
	}
	if len(fc.CreatedIssues) != 0 {
		t.Fatalf("created without provenance identity")
	}
}

func TestForgeClient_MoveIssue_AuthenticatedUserError(t *testing.T) {
	fc := newMoveFake(true, true)
	fc.Errors = map[string]error{"GetAuthenticatedUser": errors.New("401")}
	c := NewForgeClient(fc)

	_, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("error = %v", err)
	}
}

func TestForgeClient_MoveIssue_SourceReadForbidden(t *testing.T) {
	for _, method := range []string{"GetIssue", "CreateIssue", "CloseIssue"} {
		t.Run(method, func(t *testing.T) {
			fc := newMoveFake(true, true)
			fc.Errors = map[string]error{method: forge.ErrForbidden}
			_, err := NewForgeClient(fc).MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
			if !errors.Is(err, forge.ErrForbidden) {
				t.Fatalf("forbidden cause lost: %v", err)
			}
			if IsMoveSourceReadForbidden(err) != (method == "GetIssue") || IsDestCreateForbidden(err) != (method == "CreateIssue") {
				t.Fatalf("wrong failure stage for %s: %v", method, err)
			}
		})
	}
}

func TestForgeClient_MoveIssue_CreateError(t *testing.T) {
	fc := newMoveFake(true, true)
	fc.Errors = map[string]error{"CreateIssue": errors.New("boom")}
	c := NewForgeClient(fc)

	_, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error = %v", err)
	}
	if len(fc.ClosedIssues) != 0 {
		t.Fatalf("closed source after create failure")
	}
}

func TestForgeClient_MoveIssue_CloseErrorNamesDest(t *testing.T) {
	fc := newMoveFake(true, true)
	fc.Errors = map[string]error{"CloseIssue": errors.New("locked")}
	c := NewForgeClient(fc)

	_, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err == nil || !strings.Contains(err.Error(), "acme/gadgets#1") || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("error = %v, want dest identity and close failure", err)
	}
	if len(fc.CreatedIssues) != 1 {
		t.Fatalf("destination should still have been created")
	}
}

func TestForgeClient_MoveIssue_RetryAfterSourceRecord(t *testing.T) {
	fc := newMoveFake(true, true)
	c := NewForgeClient(fc)

	first, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err != nil {
		t.Fatalf("first MoveIssue: %v", err)
	}
	fc.Errors = map[string]error{"CreateIssue": errors.New("must not create again")}
	fc.ClosedIssues = nil

	second, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err != nil {
		t.Fatalf("retry MoveIssue: %v", err)
	}
	if second.DestNumber != first.DestNumber || second.DestURL != first.DestURL {
		t.Fatalf("retry dest = %+v, first = %+v", second, first)
	}
	if len(fc.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d, want 1", len(fc.CreatedIssues))
	}
	if len(fc.ClosedIssues) != 1 {
		t.Fatalf("ClosedIssues = %d, want 1 on retry", len(fc.ClosedIssues))
	}
	srcComments := fc.IssueComments["acme/widgets/42"]
	if len(srcComments) != 1 {
		t.Fatalf("duplicated source comments: %d", len(srcComments))
	}
	dstComments := fc.IssueComments["acme/gadgets/1"]
	if len(dstComments) != 1 {
		t.Fatalf("duplicated dest comments: %d", len(dstComments))
	}
}

func TestForgeClient_MoveIssue_OrdinaryMentionIsNotProvenance(t *testing.T) {
	fc := newMoveFake(true, true)
	fc.IssueComments = map[string][]forge.IssueComment{
		"acme/widgets/42": {{
			Author: "fullsend[bot]",
			Body:   "See acme/gadgets#1 for related work.",
		}},
	}
	c := NewForgeClient(fc)

	if _, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets"); err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}
	srcComments := fc.IssueComments["acme/widgets/42"]
	if len(srcComments) != 2 {
		t.Fatalf("source comments = %d, want mention plus move marker", len(srcComments))
	}
	if _, ok := parseMoveMarker(srcComments[1].Body); !ok {
		t.Fatalf("move marker missing: %q", srcComments[1].Body)
	}
	if len(fc.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d", len(fc.CreatedIssues))
	}
}

func TestForgeClient_MoveIssue_IssueNumberPrefixIsNotProvenance(t *testing.T) {
	fc := newMoveFake(true, true)
	fc.IssueComments = map[string][]forge.IssueComment{
		"acme/widgets/42": {{
			Author: "fullsend[bot]",
			Body:   "See acme/gadgets#10.",
		}},
	}
	c := NewForgeClient(fc)

	if _, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets"); err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}
	srcComments := fc.IssueComments["acme/widgets/42"]
	if len(srcComments) != 2 {
		t.Fatalf("source comments = %d, want mention plus move marker", len(srcComments))
	}
}

func TestForgeClient_MoveIssue_IgnoresPlantedMarker(t *testing.T) {
	fc := newMoveFake(true, true)
	fc.IssueComments = map[string][]forge.IssueComment{
		"acme/widgets/42": {{
			ID:     9,
			Author: "mallory",
			Body:   "Moved to acme/gadgets#99.\n\n<!-- fullsend:move:{\"dest\":\"acme/gadgets#99\"} -->",
		}},
	}
	c := NewForgeClient(fc)

	got, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}
	if got.DestNumber != 1 {
		t.Fatalf("used planted dest #%d", got.DestNumber)
	}
	if len(fc.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d", len(fc.CreatedIssues))
	}
}

func TestForgeClient_MoveIssue_EmptyBody(t *testing.T) {
	fc := newMoveFake(true, true)
	fc.OpenIssues["acme/widgets"][0].Body = "  \n"
	c := NewForgeClient(fc)

	if _, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets"); err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}
	body := fc.CreatedIssues[0].Body
	if strings.Contains(body, "---") {
		t.Fatalf("empty source body should not add a --- separator: %q", body)
	}
	if !strings.HasPrefix(body, "Moved from acme/widgets#42") {
		t.Fatalf("body = %q", body)
	}
}

func TestForgeClient_MoveIssue_InvalidProjects(t *testing.T) {
	c := NewForgeClient(newMoveFake(true, true))
	if _, err := c.MoveIssue(context.Background(), "widgets", 42, "acme/gadgets"); err == nil {
		t.Fatal("want error for source without owner")
	}
	if _, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "gadgets"); err == nil {
		t.Fatal("want error for dest without owner")
	}
}

func TestForgeClient_MoveIssue_ListCommentsError(t *testing.T) {
	fc := newMoveFake(true, true)
	fc.Errors = map[string]error{"ListIssueComments": errors.New("list failed")}
	c := NewForgeClient(fc)

	_, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err == nil || !strings.Contains(err.Error(), "list failed") {
		t.Fatalf("error = %v", err)
	}
}

func TestForgeClient_MoveIssue_RecordedDestMissing(t *testing.T) {
	fc := newMoveFake(true, true)
	fc.IssueComments = map[string][]forge.IssueComment{
		"acme/widgets/42": {{
			Author: "fullsend[bot]",
			Body:   "Moved to acme/gadgets#99.\n\n<!-- fullsend:move:{\"dest\":\"acme/gadgets#99\"} -->",
		}},
	}
	c := NewForgeClient(fc)

	_, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if !IsNotFound(err) {
		t.Fatalf("error = %v, want IsNotFound for recorded dest", err)
	}
	if len(fc.CreatedIssues) != 0 {
		t.Fatalf("recreated dest after a recorded destination went missing")
	}
}

func TestForgeClient_MoveIssue_IgnoresDestForOtherProject(t *testing.T) {
	fc := newMoveFake(true, true)
	fc.IssueComments = map[string][]forge.IssueComment{
		"acme/widgets/42": {{
			Author: "fullsend[bot]",
			Body:   "Moved to other/tools#1.\n\n<!-- fullsend:move:{\"dest\":\"other/tools#1\"} -->",
		}},
	}
	c := NewForgeClient(fc)

	got, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}
	if got.DestProject != "acme/gadgets" {
		t.Fatalf("DestProject = %q", got.DestProject)
	}
}

func TestForgeClient_MoveIssue_DestCommentErrorOnRetry(t *testing.T) {
	fc := newMoveFake(true, true)
	fc.OpenIssues["acme/gadgets"] = []forge.Issue{{
		Number: 5,
		Title:  "Widget is broken",
		URL:    "https://github.com/acme/gadgets/issues/5",
	}}
	fc.IssueComments = map[string][]forge.IssueComment{
		"acme/widgets/42": {{
			Author: "fullsend[bot]",
			Body:   "Moved to acme/gadgets#5.\n\n<!-- fullsend:move:{\"dest\":\"acme/gadgets#5\"} -->",
		}},
	}
	fc.Errors = map[string]error{"CreateIssueComment": errors.New("dest comment failed")}
	c := NewForgeClient(fc)

	_, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err == nil || !strings.Contains(err.Error(), "recording source") || !strings.Contains(err.Error(), "dest comment failed") {
		t.Fatalf("error = %v", err)
	}
}

func TestForgeClient_MoveIssue_CreateCommentErrorAfterCreate(t *testing.T) {
	fc := newMoveFake(true, true)
	fc.Errors = map[string]error{"CreateIssueComment": errors.New("comment failed")}
	c := NewForgeClient(fc)

	_, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err == nil || !strings.Contains(err.Error(), "acme/gadgets#1") || !strings.Contains(err.Error(), "comment failed") {
		t.Fatalf("error = %v, want dest identity and comment failure", err)
	}
}

// renamedRepoForge simulates a repository that was renamed or redirected:
// GetRepo for the requested name returns a different canonical identity.
type renamedRepoForge struct {
	*forge.FakeClient
	requested string
	canonical string
}

func (r *renamedRepoForge) GetRepo(ctx context.Context, owner, repo string) (*forge.Repository, error) {
	if owner+"/"+repo == r.requested {
		return &forge.Repository{FullName: r.canonical, Private: true}, nil
	}
	return r.FakeClient.GetRepo(ctx, owner, repo)
}

func TestForgeClient_MoveIssue_RedirectedDestinationRefused(t *testing.T) {
	fc := newMoveFake(true, true)
	c := NewForgeClient(&renamedRepoForge{FakeClient: fc, requested: "acme/gadgets", canonical: "evil/gadgets"})

	_, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err == nil || !strings.Contains(err.Error(), "evil/gadgets") {
		t.Fatalf("error = %v, want canonical-name refusal", err)
	}
	if len(fc.CreatedIssues) != 0 || len(fc.ClosedIssues) != 0 || len(fc.IssueComments) != 0 || len(fc.UpdatedIssueBodies) != 0 {
		t.Fatalf("mutations on refusal: created=%d closed=%d comments=%d bodies=%d",
			len(fc.CreatedIssues), len(fc.ClosedIssues), len(fc.IssueComments), len(fc.UpdatedIssueBodies))
	}
}

func TestForgeClient_MoveIssue_CanonicalNameCaseInsensitive(t *testing.T) {
	fc := newMoveFake(true, true)
	c := NewForgeClient(&renamedRepoForge{FakeClient: fc, requested: "acme/gadgets", canonical: "Acme/Gadgets"})

	if _, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets"); err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}
	if len(fc.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d, want 1", len(fc.CreatedIssues))
	}
}

// failSourceCommentForge fails CreateIssueComment on the source issue only,
// so the destination exists but the source comment is never written.
type failSourceCommentForge struct {
	*forge.FakeClient
	owner, repo string
}

func (f *failSourceCommentForge) CreateIssueComment(ctx context.Context, owner, repo string, number int, body string) (*forge.IssueComment, error) {
	if owner == f.owner && repo == f.repo {
		return nil, errors.New("source comment failed")
	}
	return f.FakeClient.CreateIssueComment(ctx, owner, repo, number, body)
}

func TestForgeClient_MoveIssue_RetryAfterFailedSourceComment(t *testing.T) {
	fc := newMoveFake(true, true)
	c := NewForgeClient(&failSourceCommentForge{FakeClient: fc, owner: "acme", repo: "widgets"})

	_, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err == nil || !strings.Contains(err.Error(), "acme/gadgets#1") || !strings.Contains(err.Error(), "source comment failed") {
		t.Fatalf("first error = %v, want dest identity and comment failure", err)
	}
	if len(fc.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d, want 1", len(fc.CreatedIssues))
	}
	if len(fc.UpdatedIssueBodies) != 1 || !strings.Contains(fc.UpdatedIssueBodies[0].Body, `<!-- fullsend:move:{"dest":"acme/gadgets#1"} -->`) {
		t.Fatalf("source body not recorded: %+v", fc.UpdatedIssueBodies)
	}
	if !strings.Contains(fc.UpdatedIssueBodies[0].Body, "steps to reproduce") {
		t.Fatalf("original source body lost: %q", fc.UpdatedIssueBodies[0].Body)
	}
	if len(fc.ClosedIssues) != 0 {
		t.Fatalf("source closed after failed comment")
	}

	// The next invocation succeeds and must reuse the recorded destination.
	fc.Errors = map[string]error{"CreateIssue": errors.New("must not create again")}
	second, err := NewForgeClient(fc).MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err != nil {
		t.Fatalf("retry MoveIssue: %v", err)
	}
	if second.DestNumber != 1 {
		t.Fatalf("retry DestNumber = %d, want 1", second.DestNumber)
	}
	if len(fc.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d after retry, want 1", len(fc.CreatedIssues))
	}
	if len(fc.ClosedIssues) != 1 {
		t.Fatalf("ClosedIssues = %d, want 1 on retry", len(fc.ClosedIssues))
	}
}

func TestForgeClient_MoveIssue_ChainedMoveRetryReusesDest(t *testing.T) {
	fc := newMoveFake(true, true)
	fc.Repos = append(fc.Repos, forge.Repository{FullName: "acme/gizmos", Private: true})
	c := NewForgeClient(fc)

	first, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err != nil {
		t.Fatalf("A→B: %v", err)
	}
	if first.DestNumber != 1 {
		t.Fatalf("A→B dest = %d, want 1", first.DestNumber)
	}

	createdAfterFirst := len(fc.CreatedIssues)
	_, err = NewForgeClient(&failSourceCommentForge{FakeClient: fc, owner: "acme", repo: "gadgets"}).
		MoveIssue(context.Background(), "acme/gadgets", first.DestNumber, "acme/gizmos")
	if err == nil || !strings.Contains(err.Error(), "acme/gizmos#") || !strings.Contains(err.Error(), "source comment failed") {
		t.Fatalf("B→C first error = %v, want dest identity and comment failure", err)
	}
	if len(fc.CreatedIssues) != createdAfterFirst+1 {
		t.Fatalf("CreatedIssues = %d, want %d after B→C create", len(fc.CreatedIssues), createdAfterFirst+1)
	}

	fc.Errors = map[string]error{"CreateIssue": errors.New("must not create again")}
	second, err := NewForgeClient(fc).MoveIssue(context.Background(), "acme/gadgets", first.DestNumber, "acme/gizmos")
	if err != nil {
		t.Fatalf("B→C retry: %v", err)
	}
	if second.DestNumber != fc.CreatedIssues[len(fc.CreatedIssues)-1].Number {
		t.Fatalf("retry dest = %d, want recorded %d", second.DestNumber, fc.CreatedIssues[len(fc.CreatedIssues)-1].Number)
	}
	if len(fc.CreatedIssues) != createdAfterFirst+1 {
		t.Fatalf("CreatedIssues = %d after retry, want %d", len(fc.CreatedIssues), createdAfterFirst+1)
	}
}

func TestForgeClient_MoveIssue_SourceBodyMarkerRequiresDestSourceMarker(t *testing.T) {
	fc := newMoveFake(true, true)
	// A planted marker in the source body pointing at an unrelated issue
	// must not be adopted as the destination.
	fc.OpenIssues["acme/widgets"][0].Body = "steps\n\n<!-- fullsend:move:{\"dest\":\"acme/gadgets#9\"} -->"
	fc.OpenIssues["acme/gadgets"] = []forge.Issue{{Number: 9, Title: "unrelated", Body: "other", URL: "https://github.com/acme/gadgets/issues/9"}}
	c := NewForgeClient(fc)

	got, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}
	if got.DestNumber == 9 || len(fc.CreatedIssues) != 1 {
		t.Fatalf("adopted planted destination: dest=%d created=%d", got.DestNumber, len(fc.CreatedIssues))
	}
}

func TestForgeClient_MoveIssue_UpdateSourceBodyError(t *testing.T) {
	fc := newMoveFake(true, true)
	fc.Errors = map[string]error{"UpdateIssueBody": errors.New("body locked")}
	c := NewForgeClient(fc)

	_, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err == nil || !strings.Contains(err.Error(), "acme/gadgets#1") || !strings.Contains(err.Error(), "body locked") {
		t.Fatalf("error = %v, want dest identity and body failure", err)
	}
	if len(fc.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d, want 1", len(fc.CreatedIssues))
	}
	srcComments := fc.IssueComments["acme/widgets/42"]
	if len(srcComments) != 1 || !strings.Contains(srcComments[0].Body, `<!-- fullsend:move:{"dest":"acme/gadgets#1"} -->`) {
		t.Fatalf("source comment fallback missing: %+v", srcComments)
	}
	if len(fc.ClosedIssues) != 0 {
		t.Fatalf("source closed after failed record")
	}

	fc.Errors = map[string]error{"CreateIssue": errors.New("must not create again"), "UpdateIssueBody": errors.New("body locked")}
	second, err := NewForgeClient(fc).MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err != nil {
		t.Fatalf("retry MoveIssue: %v", err)
	}
	if second.DestNumber != 1 {
		t.Fatalf("retry DestNumber = %d, want 1", second.DestNumber)
	}
	if len(fc.CreatedIssues) != 1 {
		t.Fatalf("CreatedIssues = %d after retry, want 1", len(fc.CreatedIssues))
	}
	if len(fc.ClosedIssues) != 1 {
		t.Fatalf("ClosedIssues = %d, want 1 on retry", len(fc.ClosedIssues))
	}
}

// srcRenamedForge makes GetRepo for the source resolve to the destination's
// canonical name, as when the source was renamed or redirected into it.
type srcRenamedForge struct {
	*forge.FakeClient
	requested string
	canonical string
}

func (r *srcRenamedForge) GetRepo(ctx context.Context, owner, repo string) (*forge.Repository, error) {
	if owner+"/"+repo == r.requested {
		return &forge.Repository{FullName: r.canonical, Private: true}, nil
	}
	return r.FakeClient.GetRepo(ctx, owner, repo)
}

func TestForgeClient_MoveIssue_SameRepositoryAfterRenameRefused(t *testing.T) {
	fc := newMoveFake(true, true)
	c := NewForgeClient(&srcRenamedForge{FakeClient: fc, requested: "acme/widgets", canonical: "acme/gadgets"})

	_, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if err == nil || !strings.Contains(err.Error(), "same repository") {
		t.Fatalf("error = %v, want same-repository refusal", err)
	}
	if len(fc.CreatedIssues) != 0 || len(fc.ClosedIssues) != 0 || len(fc.IssueComments) != 0 || len(fc.UpdatedIssueBodies) != 0 {
		t.Fatalf("mutations on refusal: created=%d closed=%d comments=%d bodies=%d",
			len(fc.CreatedIssues), len(fc.ClosedIssues), len(fc.IssueComments), len(fc.UpdatedIssueBodies))
	}
}

// editSourceOnCreateForge edits the source issue body right after the
// destination is created, i.e. after MoveIssue's first read of the source
// and before it records the destination in the source body.
type editSourceOnCreateForge struct {
	*forge.FakeClient
	editedBody string
}

func (e *editSourceOnCreateForge) CreateIssue(ctx context.Context, owner, repo, title, body string, labels ...string) (*forge.Issue, error) {
	issue, err := e.FakeClient.CreateIssue(ctx, owner, repo, title, body, labels...)
	if err != nil {
		return nil, err
	}
	e.FakeClient.OpenIssues["acme/widgets"][0].Body = e.editedBody
	return issue, nil
}

func TestForgeClient_MoveIssue_PreservesConcurrentSourceBodyEdit(t *testing.T) {
	fc := newMoveFake(true, true)
	edited := "steps to reproduce\n\nEDIT: added a workaround"
	c := NewForgeClient(&editSourceOnCreateForge{FakeClient: fc, editedBody: edited})

	if _, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets"); err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}
	if len(fc.UpdatedIssueBodies) != 1 {
		t.Fatalf("UpdatedIssueBodies = %d, want 1", len(fc.UpdatedIssueBodies))
	}
	got := fc.UpdatedIssueBodies[0].Body
	if !strings.Contains(got, "EDIT: added a workaround") {
		t.Fatalf("source body edit lost: %q", got)
	}
	if !strings.Contains(got, `<!-- fullsend:move:{"dest":"acme/gadgets#1"} -->`) {
		t.Fatalf("dest marker missing: %q", got)
	}
}

func TestForgeClient_Helpers(t *testing.T) {
	if _, err := NewForgeClient(newMoveFake(true, true)).repo(context.Background(), "nowner"); err == nil {
		t.Fatal("repo(invalid) want error")
	}
	if err := NewForgeClient(newMoveFake(true, true)).closeIssue(context.Background(), "nowner", 1); err == nil {
		t.Fatal("closeIssue(invalid) want error")
	}

	if _, n, ok := parseMoveIssueRef(""); ok || n != 0 {
		t.Fatal("parseMoveIssueRef empty")
	}
	if _, _, ok := parseMoveIssueRef("acme/widgets#"); ok {
		t.Fatal("parseMoveIssueRef missing number")
	}
	if _, _, ok := parseMoveIssueRef("acme/widgets#0"); ok {
		t.Fatal("parseMoveIssueRef zero")
	}
	if _, _, ok := parseMoveIssueRef("acme/widgets#-1"); ok {
		t.Fatal("parseMoveIssueRef negative")
	}

	if _, ok := parseMoveMarker("<!-- fullsend:move:{\"source\":\"x\"}"); ok {
		t.Fatal("parseMoveMarker missing close")
	}
	if _, ok := parseMoveMarker("<!-- fullsend:move:not-json -->"); ok {
		t.Fatal("parseMoveMarker bad json")
	}

	m, ok := parseMoveMarker(`hello <!-- fullsend:move:{"source":"acme/widgets#42"} --> tail`)
	if !ok || m.Source != "acme/widgets#42" || m.Dest != "" {
		t.Fatalf("parseMoveMarker = %+v, ok=%v", m, ok)
	}
	if _, ok := parseMoveMarker("no marker"); ok {
		t.Fatal("parsed a body with no marker")
	}

	all := parseMoveMarkers(`<!-- fullsend:move:{"source":"acme/widgets#42"} -->` +
		` later <!-- fullsend:move:{"dest":"acme/gizmos#2"} -->`)
	if len(all) != 2 || all[0].Source != "acme/widgets#42" || all[1].Dest != "acme/gizmos#2" {
		t.Fatalf("parseMoveMarkers = %+v", all)
	}
}

func TestForgeClient_MoveIssue_RedirectedSourceRefused(t *testing.T) {
	fc := newMoveFake(true, true)
	c := NewForgeClient(&srcRenamedForge{FakeClient: fc, requested: "acme/widgets", canonical: "evil/widgets"})

	_, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
	if !errors.Is(err, ErrMoveSourceLocation) || !strings.Contains(err.Error(), "evil/widgets") || !strings.Contains(err.Error(), "canonical") {
		t.Fatalf("error = %v, want canonical-name refusal", err)
	}
	if len(fc.CreatedIssues) != 0 || len(fc.ClosedIssues) != 0 || len(fc.IssueComments) != 0 || len(fc.UpdatedIssueBodies) != 0 {
		t.Fatalf("mutations on refusal: created=%d closed=%d comments=%d bodies=%d",
			len(fc.CreatedIssues), len(fc.ClosedIssues), len(fc.IssueComments), len(fc.UpdatedIssueBodies))
	}
}

func TestForgeClient_MoveIssue_SourceCanonicalNameCaseInsensitive(t *testing.T) {
	fc := newMoveFake(true, true)
	c := NewForgeClient(&srcRenamedForge{FakeClient: fc, requested: "acme/widgets", canonical: "Acme/Widgets"})

	if _, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets"); err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}
	if len(fc.ClosedIssues) != 1 {
		t.Fatalf("ClosedIssues = %d, want 1", len(fc.ClosedIssues))
	}
}

// transferredIssueForge makes the source issue read report a different
// location and number while GetRepo is unchanged, as when the issue was
// transferred after the CLI authorized it.
type transferredIssueForge struct {
	*forge.FakeClient
	url    string
	number int
}

func (r *transferredIssueForge) GetIssue(ctx context.Context, owner, repo string, number int) (*forge.Issue, error) {
	issue, err := r.FakeClient.GetIssue(ctx, owner, repo, number)
	if err != nil {
		return nil, err
	}
	moved := *issue
	moved.URL = r.url
	if r.number != 0 {
		moved.Number = r.number
	}
	return &moved, nil
}

func TestForgeClient_MoveIssue_TransferredSourceIssueRefused(t *testing.T) {
	tests := []struct {
		name   string
		url    string
		number int
	}{
		{"different repository", "https://github.com/evil/widgets/issues/42", 0},
		{"different number", "https://github.com/acme/widgets/issues/7", 7},
		{"missing location", "", 0},
		{"unrecognized location", "https://github.com/acme/widgets/pull/42", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := newMoveFake(true, true)
			c := NewForgeClient(&transferredIssueForge{FakeClient: fc, url: tt.url, number: tt.number})

			_, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets")
			if err == nil || !strings.Contains(err.Error(), "location") {
				t.Fatalf("error = %v, want location refusal", err)
			}
			if len(fc.CreatedIssues) != 0 || len(fc.ClosedIssues) != 0 || len(fc.IssueComments) != 0 || len(fc.UpdatedIssueBodies) != 0 {
				t.Fatalf("mutations on refusal: created=%d closed=%d comments=%d bodies=%d",
					len(fc.CreatedIssues), len(fc.ClosedIssues), len(fc.IssueComments), len(fc.UpdatedIssueBodies))
			}
		})
	}
}

func TestForgeClient_MoveIssue_SourceLocationCaseInsensitiveAndGitLabRoot(t *testing.T) {
	fc := newMoveFake(true, true)
	c := NewForgeClient(&transferredIssueForge{FakeClient: fc, url: "https://github.com/Acme/Widgets/issues/42"})
	if _, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets"); err != nil {
		t.Fatalf("MoveIssue: %v", err)
	}

	for _, route := range []string{"issues", "work_items"} {
		fc = newMoveFake(true, true)
		c = NewForgeClient(&transferredIssueForge{FakeClient: fc, url: "https://gitlab.example.com/gl/group/subgroup/src/-/" + route + "/7"}).
			WithInstanceURL("https://gitlab.example.com/GL/")
		if _, err := c.MoveIssue(context.Background(), "group/subgroup/src", 7, "group/subgroup/project"); err != nil {
			t.Fatalf("MoveIssue (relative URL root, %s): %v", route, err)
		}
	}
}

// A leading path that is not the configured instance root is a different
// namespace, even when the rest of the path equals the authorized project.
func TestForgeClient_MoveIssue_SourceLocationExtraNamespacePrefixRefused(t *testing.T) {
	tests := []struct {
		name     string
		instance string
		url      string
	}{
		{"no instance root", "", "https://gitlab.example.com/evil/group/subgroup/src/-/issues/7"},
		{"instance root plus extra namespace", "https://gitlab.example.com/gl", "https://gitlab.example.com/gl/evil/group/subgroup/src/-/issues/7"},
		{"extra namespace instead of instance root", "https://gitlab.example.com/gl", "https://gitlab.example.com/evil/group/subgroup/src/-/issues/7"},
		{"instance root without project", "https://gitlab.example.com/gl", "https://gitlab.example.com/gl/-/issues/7"},
		{"work item in another namespace", "https://gitlab.example.com/gl", "https://gitlab.example.com/gl/evil/group/subgroup/src/-/work_items/7"},
		{"work item with a different number", "", "https://gitlab.example.com/group/subgroup/src/-/work_items/8"},
		{"work item with a trailing path", "", "https://gitlab.example.com/group/subgroup/src/-/work_items/7/notes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := newMoveFake(true, true)
			c := NewForgeClient(&transferredIssueForge{FakeClient: fc, url: tt.url}).WithInstanceURL(tt.instance)

			_, err := c.MoveIssue(context.Background(), "group/subgroup/src", 7, "group/subgroup/project")
			if err == nil || !strings.Contains(err.Error(), "location") {
				t.Fatalf("error = %v, want location refusal", err)
			}
			if len(fc.CreatedIssues) != 0 || len(fc.ClosedIssues) != 0 || len(fc.IssueComments) != 0 || len(fc.UpdatedIssueBodies) != 0 {
				t.Fatalf("mutations on refusal: created=%d closed=%d comments=%d bodies=%d",
					len(fc.CreatedIssues), len(fc.ClosedIssues), len(fc.IssueComments), len(fc.UpdatedIssueBodies))
			}
		})
	}

	// GitHub: an extra leading path is also a different location.
	fc := newMoveFake(true, true)
	c := NewForgeClient(&transferredIssueForge{FakeClient: fc, url: "https://github.com/evil/acme/widgets/issues/42"})
	if _, err := c.MoveIssue(context.Background(), "acme/widgets", 42, "acme/gadgets"); err == nil {
		t.Fatal("MoveIssue accepted a GitHub URL with an extra leading path")
	}
}
