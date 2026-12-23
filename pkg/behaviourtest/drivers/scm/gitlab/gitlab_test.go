package gitlab

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/scm"
)

func TestEnsureLabel(t *testing.T) {
	fc := forge.NewFakeClient()
	d := New(fc)

	if err := d.EnsureLabel(context.Background(), "owner", "repo", "do-it"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := fc.RepoLabels["owner/repo"]; len(got) != 1 || got[0] != "do-it" {
		t.Fatalf("RepoLabels = %v, want [do-it]", got)
	}
}

func TestDeleteBranch(t *testing.T) {
	fc := forge.NewFakeClient()
	d := New(fc)

	err := d.DeleteBranch(context.Background(), "owner", "repo", "feature-branch")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(fc.DeletedRefs) != 1 {
		t.Fatalf("expected 1 deleted ref, got %d", len(fc.DeletedRefs))
	}
	// DeleteBranch should prepend "heads/" to the branch name.
	if fc.DeletedRefs[0] != "owner/repo/heads/feature-branch" {
		t.Errorf("expected ref %q, got %q", "owner/repo/heads/feature-branch", fc.DeletedRefs[0])
	}
}

func TestDeleteBranch_Error(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.Errors["DeleteRef"] = errors.New("ref delete failed")
	d := New(fc)

	err := d.DeleteBranch(context.Background(), "owner", "repo", "branch")
	if err == nil || err.Error() != "ref delete failed" {
		t.Fatalf("expected ref delete failed error, got %v", err)
	}
}

func TestCreateRepo_IdempotentAlreadyExists(t *testing.T) {
	fc := forge.NewFakeClient()
	d := New(fc)

	// First create succeeds.
	err := d.CreateRepo(context.Background(), "org", "my-repo", "desc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Second create of the same repo should succeed (idempotent).
	err = d.CreateRepo(context.Background(), "org", "my-repo", "desc")
	if err != nil {
		t.Fatalf("idempotent CreateRepo should not error: %v", err)
	}
}

func TestCreateRepo_Error(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.Errors["CreateRepo"] = errors.New("create failed")
	d := New(fc)

	err := d.CreateRepo(context.Background(), "org", "my-repo", "desc")
	if err == nil || err.Error() != "create failed" {
		t.Fatalf("expected create failed error, got %v", err)
	}
}

func TestCreateUserFork(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "outsider"
	d := New(fc)

	owner, repo, err := d.CreateUserFork(context.Background(), "group", "project")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if owner != "outsider" || repo != "project" {
		t.Errorf("expected fork outsider/project, got %s/%s", owner, repo)
	}
	if len(fc.CreatedForks) != 1 || fc.CreatedForks[0] != "group/project" {
		t.Errorf("expected CreateFork call for group/project, got %v", fc.CreatedForks)
	}
}

func TestCreateUserFork_Error(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.Errors["CreateFork"] = errors.New("create failed")
	d := New(fc)

	_, _, err := d.CreateUserFork(context.Background(), "group", "project")
	if err == nil || err.Error() != "create failed" {
		t.Fatalf("expected create failed error, got %v", err)
	}
}

func TestCreateForkChangeProposal_DiscardsBaseOwnerRepo(t *testing.T) {
	fc := forge.NewFakeClient()
	d := New(fc)

	// GitLab fork MRs are created against the fork project with a plain
	// branch name. The baseOwner and baseRepo parameters are ignored
	// (blank identifiers in the implementation) because GitLab
	// automatically targets the upstream project.
	cp, err := d.CreateForkChangeProposal(context.Background(),
		"upstream", "upstream-repo", // baseOwner, baseRepo — ignored
		"MR title", "MR body",
		"fork-user", "fork-repo", // forkOwner, forkRepo — used
		"feature-branch", "main")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cp == nil {
		t.Fatal("expected non-nil ChangeProposal")
	}
	if cp.Title != "MR title" {
		t.Errorf("expected title %q, got %q", "MR title", cp.Title)
	}
	if cp.Base != "main" {
		t.Errorf("expected base %q, got %q", "main", cp.Base)
	}

	// Verify the proposal was created against the fork project (not the
	// upstream) with a plain branch name (not "owner:branch").
	if len(fc.CreatedProposals) != 1 {
		t.Fatalf("expected 1 proposal, got %d", len(fc.CreatedProposals))
	}
	if fc.CreatedProposals[0].Head != "feature-branch" {
		t.Errorf("expected plain head %q, got %q", "feature-branch", fc.CreatedProposals[0].Head)
	}
}

func TestCreateForkChangeProposal_SameOwner(t *testing.T) {
	fc := forge.NewFakeClient()
	d := New(fc)

	// Same-owner fork: GitLab still uses the fork project's MR endpoint
	// with a plain branch name (no special cross-repo logic needed).
	cp, err := d.CreateForkChangeProposal(context.Background(),
		"org", "repo",
		"MR title", "MR body",
		"org", "repo-fork",
		"feature-branch", "main")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cp == nil {
		t.Fatal("expected non-nil ChangeProposal")
	}

	if len(fc.CreatedProposals) != 1 {
		t.Fatalf("expected 1 proposal, got %d", len(fc.CreatedProposals))
	}
	// Even when owners match, GitLab uses the plain branch name.
	if fc.CreatedProposals[0].Head != "feature-branch" {
		t.Errorf("expected plain head %q, got %q", "feature-branch", fc.CreatedProposals[0].Head)
	}
}

func TestCreateForkChangeProposal_Error(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.Errors["CreateChangeProposal"] = errors.New("mr failed")
	d := New(fc)

	_, err := d.CreateForkChangeProposal(context.Background(),
		"upstream", "repo", "title", "body",
		"fork-user", "fork-repo", "branch", "main")
	if err == nil || err.Error() != "mr failed" {
		t.Fatalf("expected mr failed error, got %v", err)
	}
}

func TestEnsureRepoPublic_AlreadyPublic(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{
		{Name: "repo", FullName: "org/repo", Private: false},
	}
	d := New(fc)

	err := d.EnsureRepoPublic(context.Background(), "org", "repo")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestEnsureRepoPublic_MakesPublic(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{
		{Name: "repo", FullName: "org/repo", Private: true},
	}
	d := New(fc)

	err := d.EnsureRepoPublic(context.Background(), "org", "repo")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// After UpdateRepoVisibility + re-check, repo should be public.
	repo, _ := fc.GetRepo(context.Background(), "org", "repo")
	if repo.Private {
		t.Error("repo should be public after EnsureRepoPublic")
	}
}

func TestEnsureRepoPublic_GetRepoError(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.Errors["GetRepo"] = errors.New("api error")
	d := New(fc)

	err := d.EnsureRepoPublic(context.Background(), "org", "repo")
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestEnsureRepoPublic_UpdateVisibilityError(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{
		{Name: "repo", FullName: "org/repo", Private: true},
	}
	fc.Errors["UpdateRepoVisibility"] = errors.New("org policy prevents public repos")
	d := New(fc)

	err := d.EnsureRepoPublic(context.Background(), "org", "repo")
	if err == nil {
		t.Fatal("expected error when visibility update fails")
	}
}

func TestEnsureRepoPublic_ReVerifyError(t *testing.T) {
	// UpdateRepoVisibility succeeds, but the re-verification GetRepo fails.
	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{
		{Name: "repo", FullName: "org/repo", Private: true},
	}
	d := &Driver{Client: &reVerifyFailClient{FakeClient: fc}}

	err := d.EnsureRepoPublic(context.Background(), "org", "repo")
	if err == nil {
		t.Fatal("expected error when re-verification GetRepo fails")
	}
}

// reVerifyFailClient wraps FakeClient. UpdateRepoVisibility succeeds
// but the second GetRepo call returns an error.
type reVerifyFailClient struct {
	*forge.FakeClient
	getRepoCount int
}

func (c *reVerifyFailClient) GetRepo(ctx context.Context, owner, repo string) (*forge.Repository, error) {
	c.getRepoCount++
	if c.getRepoCount >= 2 {
		return nil, errors.New("re-verify API error")
	}
	return c.FakeClient.GetRepo(ctx, owner, repo)
}

func TestEnsureRepoPublic_StillPrivateAfterUpdate(t *testing.T) {
	// Simulate a repo that stays private even after UpdateRepoVisibility
	// (e.g., org policy override).
	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{
		{Name: "repo", FullName: "org/repo", Private: true},
	}
	d := &Driver{Client: &stillPrivateClient{FakeClient: fc}}

	err := d.EnsureRepoPublic(context.Background(), "org", "repo")
	if err == nil {
		t.Fatal("expected error when repo remains private after update")
	}
}

// stillPrivateClient wraps FakeClient but makes UpdateRepoVisibility
// a no-op so the repo stays private after the call.
type stillPrivateClient struct {
	*forge.FakeClient
}

func (c *stillPrivateClient) UpdateRepoVisibility(_ context.Context, _, _ string, _ bool) error {
	// Intentionally don't change repo visibility to simulate org policy.
	return nil
}

func TestSubmitPullRequestReview(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.PullRequestHeadSHA = "abc123"
	d := New(fc)

	err := d.SubmitPullRequestReview(context.Background(), "owner", "repo", 1, "APPROVE")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(fc.CreatedReviews) != 1 {
		t.Fatalf("expected 1 review, got %d", len(fc.CreatedReviews))
	}
}

func TestSubmitPullRequestReview_GetSHAError(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.Errors["GetPullRequestHeadSHA"] = errors.New("sha lookup failed")
	d := New(fc)

	err := d.SubmitPullRequestReview(context.Background(), "owner", "repo", 1, "APPROVE")
	if err == nil {
		t.Fatal("expected error when GetPullRequestHeadSHA fails")
	}
}

func TestSubmitPullRequestReview_CreateReviewError(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.PullRequestHeadSHA = "abc123"
	fc.Errors["CreatePullRequestReview"] = errors.New("review failed")
	d := New(fc)

	err := d.SubmitPullRequestReview(context.Background(), "owner", "repo", 1, "APPROVE")
	if err == nil {
		t.Fatal("expected error when CreatePullRequestReview fails")
	}
}

func TestListPullRequestReviews(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.PullRequestHeadSHA = "abc123"
	d := New(fc)

	if err := d.SubmitPullRequestReview(context.Background(), "owner", "repo", 1, "APPROVE"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	reviews, err := d.ListPullRequestReviews(context.Background(), "owner", "repo", 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(reviews) != 1 || reviews[0].State != "APPROVE" {
		t.Fatalf("expected 1 APPROVE review, got %+v", reviews)
	}
}

func TestGetPullRequestHeadSHA(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.PullRequestHeadSHA = "abc123"
	d := New(fc)

	sha, err := d.(*Driver).GetPullRequestHeadSHA(context.Background(), "owner", "repo", 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sha != "abc123" {
		t.Fatalf("expected abc123, got %q", sha)
	}
}

func TestListPullRequestCommits(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.PRCommits = map[string][]string{"owner/repo/1": {"first", "second"}}
	d := New(fc)

	shas, err := d.ListPullRequestCommits(context.Background(), "owner", "repo", 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(shas) != 2 || shas[0] != "first" || shas[1] != "second" {
		t.Fatalf("expected [first second], got %v", shas)
	}
}

func TestListPullRequestReviews_Error(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.Errors["ListPullRequestReviews"] = errors.New("list failed")
	d := New(fc)

	_, err := d.ListPullRequestReviews(context.Background(), "owner", "repo", 1)
	if err == nil {
		t.Fatal("expected error when ListPullRequestReviews fails")
	}
}

func TestParseRepo_Success(t *testing.T) {
	owner, repo, err := ParseRepo("acme/widget")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if owner != "acme" || repo != "widget" {
		t.Errorf("expected acme/widget, got %s/%s", owner, repo)
	}
}

func TestParseRepo_Invalid(t *testing.T) {
	_, _, err := ParseRepo("invalid")
	if err == nil {
		t.Fatal("expected error for invalid repo name")
	}
}

func TestListOpenIssues(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.OpenIssues = map[string][]forge.Issue{"owner/repo": {
		{Number: 1, Title: "a", Labels: []string{"bug"}},
		{Number: 2, Title: "b", Labels: []string{"docs"}},
	}}
	d := New(fc)

	issues, err := d.ListOpenIssues(context.Background(), "owner", "repo", "bug")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(issues) != 1 || issues[0].Number != 1 {
		t.Fatalf("expected only issue #1, got %+v", issues)
	}
}

func TestCommitFiles_OneCommit(t *testing.T) {
	fc := forge.NewFakeClient()
	d := New(fc)
	require.Implements(t, (*scm.FilesCommitter)(nil), d)
	files := []forge.TreeFile{{Path: "a", Content: []byte("1"), Mode: "100644"}, {Path: "b", Content: []byte("2"), Mode: "100644"}}
	require.NoError(t, scm.CommitFiles(context.Background(), d, "org", "repo", "msg", files))
	require.Len(t, fc.CommittedFiles, 1)
	assert.Equal(t, files, fc.CommittedFiles[0].Files)
}
