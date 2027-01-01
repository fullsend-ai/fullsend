package forge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFakeClient_ListPullRequestCommits(t *testing.T) {
	f := NewFakeClient()
	f.PRCommits = map[string][]string{"o/r/7": {"a", "b"}}

	shas, err := f.ListPullRequestCommits(context.Background(), "o", "r", 7)
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, shas)

	shas, err = f.ListPullRequestCommits(context.Background(), "o", "r", 8)
	require.NoError(t, err)
	assert.Empty(t, shas)

	f.Errors["ListPullRequestCommits"] = errors.New("boom")
	_, err = f.ListPullRequestCommits(context.Background(), "o", "r", 7)
	require.Error(t, err)
}

func TestFakeClient_ListPullRequestReviewThreads(t *testing.T) {
	page := ReviewThreadPage{
		Threads:   []ReviewThread{{ID: "thread-1", IsResolved: true, Path: "main.go"}},
		Truncated: true,
	}
	f := NewFakeClient()
	f.PRReviewThreads = map[string]ReviewThreadPage{"o/r/7": page}

	got, err := f.ListPullRequestReviewThreads(context.Background(), "o", "r", 7)
	require.NoError(t, err)
	assert.Equal(t, page, got)

	got, err = f.ListPullRequestReviewThreads(context.Background(), "o", "r", 8)
	require.NoError(t, err)
	assert.Empty(t, got.Threads)

	f.Errors["ListPullRequestReviewThreads"] = errors.New("boom")
	_, err = f.ListPullRequestReviewThreads(context.Background(), "o", "r", 7)
	require.Error(t, err)
}

func TestFakeClient_ResolvePullRequestReviewThread(t *testing.T) {
	page := ReviewThreadPage{
		Threads: []ReviewThread{
			{ID: "thread-1", IsResolved: false, Path: "main.go"},
			{ID: "thread-2", IsResolved: false, Path: "util.go"},
		},
	}
	f := NewFakeClient()
	f.PRReviewThreads = map[string]ReviewThreadPage{"o/r/7": page}

	err := f.ResolvePullRequestReviewThread(context.Background(), "o", "r", 7, "thread-1")
	require.NoError(t, err)
	require.Len(t, f.ResolvedPRReviewThreads, 1)
	assert.Equal(t, ResolvedReviewThreadRecord{Owner: "o", Repo: "r", Number: 7, ThreadID: "thread-1"}, f.ResolvedPRReviewThreads[0])
	assert.True(t, f.PRReviewThreads["o/r/7"].Threads[0].IsResolved)
	assert.False(t, f.PRReviewThreads["o/r/7"].Threads[1].IsResolved)

	f.Errors["ResolvePullRequestReviewThread"] = errors.New("boom")
	err = f.ResolvePullRequestReviewThread(context.Background(), "o", "r", 7, "thread-2")
	require.Error(t, err)
	assert.Equal(t, "boom", err.Error())
	assert.Len(t, f.ResolvedPRReviewThreads, 1, "failed resolution must not record a resolved thread")
	assert.False(t, f.PRReviewThreads["o/r/7"].Threads[1].IsResolved, "failed thread must remain unresolved")
}

func TestFakeClient_ListOrgRepos(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{
		Repos: []Repository{
			{Name: "active", FullName: "org/active"},
			{Name: "archived", FullName: "org/archived", Archived: true},
			{Name: "forked", FullName: "org/forked", Fork: true},
			{Name: "also-active", FullName: "org/also-active"},
		},
	}

	repos, err := fc.ListOrgRepos(ctx, "org", false)
	require.NoError(t, err)
	assert.Len(t, repos, 2)
	assert.Equal(t, "active", repos[0].Name)
	assert.Equal(t, "also-active", repos[1].Name)
}

func TestFakeClient_ListOrgRepos_IncludePrivate(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{
		Repos: []Repository{
			{Name: "public", FullName: "org/public"},
			{Name: "private", FullName: "org/private", Private: true},
			{Name: "archived", FullName: "org/archived", Archived: true},
			{Name: "forked", FullName: "org/forked", Fork: true},
		},
	}

	// includePrivate=false excludes private repos.
	repos, err := fc.ListOrgRepos(ctx, "org", false)
	require.NoError(t, err)
	require.Len(t, repos, 1)
	assert.Equal(t, "public", repos[0].Name)

	// includePrivate=true includes private repos but still excludes archived/fork.
	repos, err = fc.ListOrgRepos(ctx, "org", true)
	require.NoError(t, err)
	require.Len(t, repos, 2)
	assert.Equal(t, "public", repos[0].Name)
	assert.Equal(t, "private", repos[1].Name)
	assert.True(t, repos[1].Private)
}

func TestFakeClient_CreateRepo(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{}

	repo, err := fc.CreateRepo(ctx, "org", "new-repo", "a description", true)
	require.NoError(t, err)
	assert.Equal(t, "new-repo", repo.Name)
	assert.Equal(t, "org/new-repo", repo.FullName)
	assert.True(t, repo.Private)
	assert.Equal(t, "main", repo.DefaultBranch)

	require.Len(t, fc.CreatedRepos, 1)
	assert.Equal(t, "new-repo", fc.CreatedRepos[0].Name)
}

func TestFakeClient_CreateRepo_DuplicateReturnsErrAlreadyExists(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{}

	_, err := fc.CreateRepo(ctx, "org", "repo", "desc", false)
	require.NoError(t, err)

	// Second create of the same repo should return ErrAlreadyExists.
	_, err = fc.CreateRepo(ctx, "org", "repo", "desc", false)
	require.Error(t, err)
	assert.True(t, IsAlreadyExists(err), "duplicate CreateRepo should wrap ErrAlreadyExists")
}

func TestFakeClient_CreateFile(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{}

	content := []byte("hello world")
	err := fc.CreateFile(ctx, "owner", "repo", "README.md", "initial commit", content)
	require.NoError(t, err)

	require.Len(t, fc.CreatedFiles, 1)
	rec := fc.CreatedFiles[0]
	assert.Equal(t, "owner", rec.Owner)
	assert.Equal(t, "repo", rec.Repo)
	assert.Equal(t, "README.md", rec.Path)
	assert.Equal(t, "initial commit", rec.Message)
	assert.Equal(t, content, rec.Content)
	assert.Empty(t, rec.Branch)
}

func TestFakeClient_DeleteProjectServiceAccount(t *testing.T) {
	fc := NewFakeClient()
	require.NoError(t, fc.DeleteProjectServiceAccount(context.Background(), "g", "p", 77))
	assert.Equal(t, []int{77}, fc.DeletedProjectServiceAccounts)
	fc.Errors["DeleteProjectServiceAccount"] = errors.New("refused")
	require.Error(t, fc.DeleteProjectServiceAccount(context.Background(), "g", "p", 88))
	assert.Equal(t, []int{77}, fc.DeletedProjectServiceAccounts)
}

func TestFakeClient_CreateFileOnBranch(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{}

	content := []byte("branch content")
	err := fc.CreateFileOnBranch(ctx, "owner", "repo", "feature", "file.txt", "add file", content)
	require.NoError(t, err)

	require.Len(t, fc.CreatedFiles, 1)
	assert.Equal(t, "feature", fc.CreatedFiles[0].Branch)
}

func TestFakeClient_DeleteFiles(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{
		FileContents: map[string][]byte{
			"owner/repo/a.txt": []byte("a"),
			"owner/repo/b.txt": []byte("b"),
		},
	}

	deleted, err := fc.DeleteFiles(ctx, "owner", "repo", "cleanup", []string{"a.txt", "missing.txt", "b.txt"})
	require.NoError(t, err)
	assert.Equal(t, 2, deleted)
	assert.Len(t, fc.DeletedFiles, 2)
	_, ok := fc.FileContents["owner/repo/a.txt"]
	assert.False(t, ok)
}

func TestFakeClient_GetWorkflow(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{
		Workflows: map[string]*Workflow{
			"owner/repo/ci.yml": {Name: "CI", Path: ".github/workflows/ci.yml", State: "active"},
		},
	}

	wf, err := fc.GetWorkflow(ctx, "owner", "repo", "ci.yml")
	require.NoError(t, err)
	assert.Equal(t, "CI", wf.Name)

	wf, err = fc.GetWorkflow(ctx, "owner", "repo", "other.yml")
	require.NoError(t, err)
	assert.Equal(t, "other.yml", wf.Name)
	assert.Equal(t, "active", wf.State)
}

func TestFakeClient_GetFileContent(t *testing.T) {
	ctx := context.Background()

	t.Run("found", func(t *testing.T) {
		fc := &FakeClient{
			FileContents: map[string][]byte{
				"owner/repo/config.yaml": []byte("key: value"),
			},
		}

		data, err := fc.GetFileContent(ctx, "owner", "repo", "config.yaml")
		require.NoError(t, err)
		assert.Equal(t, []byte("key: value"), data)
	})

	t.Run("not found", func(t *testing.T) {
		fc := &FakeClient{
			FileContents: map[string][]byte{},
		}

		_, err := fc.GetFileContent(ctx, "owner", "repo", "missing.txt")
		require.Error(t, err)
		assert.True(t, IsNotFound(err), "expected IsNotFound to be true")
	})
}

func TestFakeClient_CreateOrUpdateFile(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{}

	content := []byte("updated")
	err := fc.CreateOrUpdateFile(ctx, "owner", "repo", "file.txt", "update", content)
	require.NoError(t, err)

	// Should be recorded.
	require.Len(t, fc.CreatedFiles, 1)

	// Should also be stored in FileContents for later retrieval.
	data, err := fc.GetFileContent(ctx, "owner", "repo", "file.txt")
	require.NoError(t, err)
	assert.Equal(t, content, data)
}

func TestFakeClient_DeleteRepo(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{}

	err := fc.DeleteRepo(ctx, "owner", "repo")
	require.NoError(t, err)
	assert.Equal(t, []string{"owner/repo"}, fc.DeletedRepos)
}

func TestFakeClient_CreateBranch(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{}

	err := fc.CreateBranch(ctx, "owner", "repo", "feature-branch")
	require.NoError(t, err)
	assert.Equal(t, []string{"owner/repo/feature-branch"}, fc.CreatedBranches)
}

func TestFakeClient_DeleteBranch(t *testing.T) {
	ctx := context.Background()

	t.Run("records deletion and clears ExistingBranches", func(t *testing.T) {
		fc := NewFakeClient()
		fc.ExistingBranches["owner/repo/feature-branch"] = true

		err := fc.DeleteBranch(ctx, "owner", "repo", "feature-branch")
		require.NoError(t, err)
		assert.Equal(t, []string{"owner/repo/feature-branch"}, fc.DeletedBranches)
		assert.False(t, fc.ExistingBranches["owner/repo/feature-branch"])

		// Subsequent create should succeed now that the branch was deleted.
		err = fc.CreateBranch(ctx, "owner", "repo", "feature-branch")
		require.NoError(t, err)
	})

	t.Run("returns injected error", func(t *testing.T) {
		fc := NewFakeClient()
		fc.Errors["DeleteBranch"] = errors.New("api down")
		err := fc.DeleteBranch(ctx, "owner", "repo", "feature-branch")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "api down")
		assert.Empty(t, fc.DeletedBranches)
	})
}

func TestFakeClient_CreateBranch_ExistingBranches(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()
	fc.ExistingBranches["owner/repo/feature-branch"] = true

	err := fc.CreateBranch(ctx, "owner", "repo", "feature-branch")
	require.Error(t, err)
	assert.True(t, IsAlreadyExists(err))
	assert.Empty(t, fc.CreatedBranches)
}

func TestFakeClient_CreateBranchFromSHA_ExistingBranches(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()
	fc.ExistingBranches["owner/repo/feature"] = true

	err := fc.CreateBranchFromSHA(ctx, "owner", "repo", "feature", "abc123")
	require.Error(t, err)
	assert.True(t, IsAlreadyExists(err))
	assert.Empty(t, fc.CreatedBranchSHAs)
}

func TestFakeClient_DeleteRef(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{}

	err := fc.DeleteRef(ctx, "owner", "repo", "heads/my-branch")
	require.NoError(t, err)
	assert.Equal(t, []string{"owner/repo/heads/my-branch"}, fc.DeletedRefs)

	// Append a second ref.
	err = fc.DeleteRef(ctx, "owner", "repo", "tags/v1.0")
	require.NoError(t, err)
	assert.Len(t, fc.DeletedRefs, 2)
}

func TestFakeClient_CreateCrossRepoChangeProposal(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{}

	cp, err := fc.CreateCrossRepoChangeProposal(ctx,
		"base-owner", "base-repo", "head-owner", "head-repo",
		"PR title", "PR body", "feature-branch", "main",
	)
	require.NoError(t, err)
	assert.Equal(t, 1, cp.Number)
	assert.Equal(t, "PR title", cp.Title)
	assert.Equal(t, "head-owner:feature-branch", cp.Head)
	assert.Equal(t, "head-owner/head-repo", cp.HeadRepo)
	assert.Equal(t, "main", cp.Base)
	assert.Contains(t, cp.URL, "base-owner/base-repo/pull/1")
	assert.Positive(t, cp.ID)
	assert.NotEqual(t, int64(cp.Number), cp.ID)

	// Second proposal gets incremented number.
	cp2, err := fc.CreateCrossRepoChangeProposal(ctx,
		"base-owner", "base-repo", "head-owner", "head-repo",
		"title2", "body2", "branch2", "main",
	)
	require.NoError(t, err)
	assert.Equal(t, 2, cp2.Number)
	assert.Len(t, fc.CreatedProposals, 2)
	assert.NotEqual(t, cp.ID, cp2.ID)
	assert.Equal(t, []ChangeProposal{*cp, *cp2}, fc.CreatedProposals)
}

func TestFakeClient_CreateChangeProposal(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{}

	cp, err := fc.CreateChangeProposal(ctx, "owner", "repo", "title", "body", "head", "main")
	require.NoError(t, err)
	assert.Equal(t, 1, cp.Number)
	assert.Equal(t, "title", cp.Title)
	assert.Contains(t, cp.URL, "owner/repo/pull/1")

	// Second proposal gets incremented number.
	cp2, err := fc.CreateChangeProposal(ctx, "owner", "repo", "title2", "body2", "head2", "main")
	require.NoError(t, err)
	assert.Equal(t, 2, cp2.Number)

	assert.Len(t, fc.CreatedProposals, 2)
}

func TestFakeClient_GetAuthenticatedUser(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{AuthenticatedUser: "test-bot"}

	user, err := fc.GetAuthenticatedUser(ctx)
	require.NoError(t, err)
	assert.Equal(t, "test-bot", user)
}

func TestFakeClient_GetAuthenticatedUserIdentity(t *testing.T) {
	ctx := context.Background()

	t.Run("returns configured identity", func(t *testing.T) {
		fc := &FakeClient{
			AuthenticatedUserIdentity: &UserIdentity{Name: "Test User", Email: "test@example.com"},
		}
		id, err := fc.GetAuthenticatedUserIdentity(ctx)
		require.NoError(t, err)
		assert.Equal(t, "Test User", id.Name)
		assert.Equal(t, "test@example.com", id.Email)
	})

	t.Run("returns ErrNotFound when not configured", func(t *testing.T) {
		fc := &FakeClient{}
		_, err := fc.GetAuthenticatedUserIdentity(ctx)
		require.Error(t, err)
		assert.True(t, IsNotFound(err))
	})
}

func TestFakeClient_Secrets(t *testing.T) {
	ctx := context.Background()

	t.Run("create", func(t *testing.T) {
		fc := &FakeClient{}
		err := fc.CreateRepoSecret(ctx, "owner", "repo", "TOKEN", "s3cret")
		require.NoError(t, err)
		require.Len(t, fc.CreatedSecrets, 1)
		assert.Equal(t, "TOKEN", fc.CreatedSecrets[0].Name)
		assert.Equal(t, "s3cret", fc.CreatedSecrets[0].Value)
	})

	t.Run("exists", func(t *testing.T) {
		fc := &FakeClient{
			Secrets: map[string]bool{"owner/repo/TOKEN": true},
		}
		exists, err := fc.RepoSecretExists(ctx, "owner", "repo", "TOKEN")
		require.NoError(t, err)
		assert.True(t, exists)

		exists, err = fc.RepoSecretExists(ctx, "owner", "repo", "MISSING")
		require.NoError(t, err)
		assert.False(t, exists)
	})

	t.Run("exists nil map", func(t *testing.T) {
		fc := &FakeClient{}
		exists, err := fc.RepoSecretExists(ctx, "owner", "repo", "TOKEN")
		require.NoError(t, err)
		assert.False(t, exists)
	})
}

func TestFakeClient_Variables(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{}

	err := fc.CreateOrUpdateRepoVariable(ctx, "owner", "repo", "ENV", "production")
	require.NoError(t, err)
	require.Len(t, fc.Variables, 1)
	assert.Equal(t, "ENV", fc.Variables[0].Name)
	assert.Equal(t, "production", fc.Variables[0].Value)
}

func TestFakeClient_WorkflowRuns(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{
		WorkflowRuns: map[string]*WorkflowRun{
			"owner/repo/ci.yml": {
				ID:         42,
				Name:       "CI",
				Status:     "completed",
				Conclusion: "success",
			},
		},
	}

	t.Run("get latest", func(t *testing.T) {
		run, err := fc.GetLatestWorkflowRun(ctx, "owner", "repo", "ci.yml")
		require.NoError(t, err)
		assert.Equal(t, 42, run.ID)
		assert.Equal(t, "success", run.Conclusion)
	})

	t.Run("get latest not found", func(t *testing.T) {
		_, err := fc.GetLatestWorkflowRun(ctx, "owner", "repo", "missing.yml")
		require.Error(t, err)
	})

	t.Run("get by id", func(t *testing.T) {
		run, err := fc.GetWorkflowRun(ctx, "owner", "repo", 42)
		require.NoError(t, err)
		assert.Equal(t, "CI", run.Name)
	})

	t.Run("get by id not found", func(t *testing.T) {
		_, err := fc.GetWorkflowRun(ctx, "owner", "repo", 999)
		require.Error(t, err)
	})
}

func TestFakeClient_Installations(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{
		Installations: []Installation{
			{ID: 1, AppID: 100, AppSlug: "fullsend-bot"},
		},
	}

	installs, err := fc.ListOrgInstallations(ctx, "org")
	require.NoError(t, err)
	require.Len(t, installs, 1)
	assert.Equal(t, "fullsend-bot", installs[0].AppSlug)
}

func TestFakeClient_GetAppClientID(t *testing.T) {
	ctx := context.Background()

	t.Run("found", func(t *testing.T) {
		fc := &FakeClient{
			AppClientIDs: map[string]string{
				"myorg-fullsend": "Iv1.abc123",
			},
		}
		clientID, err := fc.GetAppClientID(ctx, "myorg-fullsend")
		require.NoError(t, err)
		assert.Equal(t, "Iv1.abc123", clientID)
	})

	t.Run("not found", func(t *testing.T) {
		fc := &FakeClient{}
		_, err := fc.GetAppClientID(ctx, "nonexistent")
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("error injection", func(t *testing.T) {
		fc := &FakeClient{
			Errors: map[string]error{"GetAppClientID": errors.New("api down")},
		}
		_, err := fc.GetAppClientID(ctx, "myorg-fullsend")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "api down")
	})
}

func TestFakeClient_GetOrgMembership(t *testing.T) {
	ctx := context.Background()

	t.Run("found", func(t *testing.T) {
		fc := &FakeClient{
			OrgMemberships: map[string]OrgMembership{
				"org/fstest-write": {State: "active", Role: "member"},
			},
		}
		got, err := fc.GetOrgMembership(ctx, "org", "fstest-write")
		require.NoError(t, err)
		assert.Equal(t, OrgMembership{State: "active", Role: "member"}, got)
	})

	t.Run("not found", func(t *testing.T) {
		fc := &FakeClient{}
		_, err := fc.GetOrgMembership(ctx, "org", "nobody")
		require.Error(t, err)
		assert.True(t, IsNotFound(err))
	})

	t.Run("error injection", func(t *testing.T) {
		fc := &FakeClient{Errors: map[string]error{"GetOrgMembership": errors.New("api down")}}
		_, err := fc.GetOrgMembership(ctx, "org", "alice")
		require.ErrorContains(t, err, "api down")
	})
}

func TestFakeClient_OrgSecretExists(t *testing.T) {
	ctx := context.Background()

	t.Run("exists", func(t *testing.T) {
		fc := &FakeClient{
			OrgSecrets: map[string]bool{"myorg/TOKEN": true},
		}
		exists, err := fc.OrgSecretExists(ctx, "myorg", "TOKEN")
		require.NoError(t, err)
		assert.True(t, exists)
	})

	t.Run("not exists", func(t *testing.T) {
		fc := &FakeClient{
			OrgSecrets: map[string]bool{},
		}
		exists, err := fc.OrgSecretExists(ctx, "myorg", "MISSING")
		require.NoError(t, err)
		assert.False(t, exists)
	})

	t.Run("nil map", func(t *testing.T) {
		fc := &FakeClient{}
		exists, err := fc.OrgSecretExists(ctx, "myorg", "TOKEN")
		require.NoError(t, err)
		assert.False(t, exists)
	})
}

func TestFakeClient_GetOrgVariable(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{
		OrgVariables:      map[string]bool{"myorg/FOREIGN": true},
		OrgVariableValues: map[string]string{"myorg/FOREIGN": "caller/repo"},
	}

	value, exists, err := fc.GetOrgVariable(ctx, "myorg", "FOREIGN")
	require.NoError(t, err)
	assert.True(t, exists)
	assert.Equal(t, "caller/repo", value)

	_, exists, err = fc.GetOrgVariable(ctx, "myorg", "MISSING")
	require.NoError(t, err)
	assert.False(t, exists)
}

func TestFakeClient_ListOrgVariables(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{
		OrgVariables:      map[string]bool{"myorg/A": true, "myorg/B": true, "other/C": true},
		OrgVariableValues: map[string]string{"myorg/A": "1", "myorg/B": "2"},
	}

	vars, err := fc.ListOrgVariables(ctx, "myorg")
	require.NoError(t, err)
	require.Len(t, vars, 2)
}

func TestFakeClient_IsInstallationToken(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{InstallationToken: true}
	ok, err := fc.IsInstallationToken(ctx)
	require.NoError(t, err)
	assert.True(t, ok)

	fc.InstallationToken = false
	ok, err = fc.IsInstallationToken(ctx)
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestFakeClient_CreateOrUpdateOrgVariableAll(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{}
	require.NoError(t, fc.CreateOrUpdateOrgVariableAll(ctx, "myorg", "FOREIGN", "caller"))

	// Should be recorded.
	require.Len(t, fc.CreatedOrgVariables, 1)
	assert.Equal(t, "myorg", fc.CreatedOrgVariables[0].Org)
	assert.Equal(t, "FOREIGN", fc.CreatedOrgVariables[0].Name)
	assert.Equal(t, "caller", fc.CreatedOrgVariables[0].Value)

	// Should be queryable.
	value, exists, err := fc.GetOrgVariable(ctx, "myorg", "FOREIGN")
	require.NoError(t, err)
	assert.True(t, exists)
	assert.Equal(t, "caller", value)
}

func TestFakeClient_DeleteOrgVariable(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{}

	err := fc.DeleteOrgVariable(ctx, "myorg", "DISPATCH_URL")
	require.NoError(t, err)

	require.Len(t, fc.DeletedOrgVariables, 1)
	assert.Equal(t, "myorg/DISPATCH_URL", fc.DeletedOrgVariables[0])
}

func TestFakeClient_DeleteRepoVariable(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{
		VariableValues: map[string]string{
			"myorg/myrepo/FULLSEND_PER_REPO_INSTALL": "true",
		},
		VariablesExist: map[string]bool{
			"myorg/myrepo/FULLSEND_PER_REPO_INSTALL": true,
		},
	}

	err := fc.DeleteRepoVariable(ctx, "myorg", "myrepo", "FULLSEND_PER_REPO_INSTALL")
	require.NoError(t, err)

	// Verify deletion from both maps
	_, existsInValues := fc.VariableValues["myorg/myrepo/FULLSEND_PER_REPO_INSTALL"]
	assert.False(t, existsInValues)
	_, existsInExists := fc.VariablesExist["myorg/myrepo/FULLSEND_PER_REPO_INSTALL"]
	assert.False(t, existsInExists)
}

func TestFakeClient_ListRepoVariables(t *testing.T) {
	ctx := context.Background()

	t.Run("returns matching variables", func(t *testing.T) {
		fc := &FakeClient{
			VariableValues: map[string]string{
				"org/repo/FOO":       "bar",
				"org/repo/BAZ":       "qux",
				"org/other-repo/FOO": "other",
			},
		}

		vars, err := fc.ListRepoVariables(ctx, "org", "repo")
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"FOO": "bar", "BAZ": "qux"}, vars)
	})

	t.Run("empty when no variables", func(t *testing.T) {
		fc := &FakeClient{}
		vars, err := fc.ListRepoVariables(ctx, "org", "repo")
		require.NoError(t, err)
		assert.Empty(t, vars)
	})

	t.Run("error injection", func(t *testing.T) {
		fc := &FakeClient{Errors: map[string]error{"ListRepoVariables": errors.New("fail")}}
		_, err := fc.ListRepoVariables(ctx, "org", "repo")
		assert.Error(t, err)
	})
}

func TestFakeClient_DeleteRepoSecret(t *testing.T) {
	ctx := context.Background()

	t.Run("deletes existing secret", func(t *testing.T) {
		fc := &FakeClient{
			Secrets: map[string]bool{
				"org/repo/MY_SECRET": true,
			},
		}

		err := fc.DeleteRepoSecret(ctx, "org", "repo", "MY_SECRET")
		require.NoError(t, err)
		assert.False(t, fc.Secrets["org/repo/MY_SECRET"])
		require.Len(t, fc.DeletedSecrets, 1)
		assert.Equal(t, "MY_SECRET", fc.DeletedSecrets[0].Name)
	})

	t.Run("idempotent when nil secrets map", func(t *testing.T) {
		fc := &FakeClient{}
		err := fc.DeleteRepoSecret(ctx, "org", "repo", "NONEXISTENT")
		require.NoError(t, err)
		require.Len(t, fc.DeletedSecrets, 1)
	})

	t.Run("error injection", func(t *testing.T) {
		fc := &FakeClient{Errors: map[string]error{"DeleteRepoSecret": errors.New("fail")}}
		err := fc.DeleteRepoSecret(ctx, "org", "repo", "SECRET")
		assert.Error(t, err)
	})
}

func TestFakeClient_CreateThenListVariables(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{}

	err := fc.CreateOrUpdateRepoVariable(ctx, "org", "repo", "FOO", "bar")
	require.NoError(t, err)
	err = fc.CreateOrUpdateRepoVariable(ctx, "org", "repo", "BAZ", "qux")
	require.NoError(t, err)

	vars, err := fc.ListRepoVariables(ctx, "org", "repo")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"FOO": "bar", "BAZ": "qux"}, vars)
}

func TestFakeClient_CompareCommits(t *testing.T) {
	ctx := context.Background()

	t.Run("returns status from CommitAncestry", func(t *testing.T) {
		fc := &FakeClient{
			CommitAncestry: map[string]string{
				"owner/repo/abc123/def456": "ahead",
			},
		}
		status, err := fc.CompareCommits(ctx, "owner", "repo", "abc123", "def456")
		require.NoError(t, err)
		assert.Equal(t, "ahead", status)
	})

	t.Run("returns ErrNotFound for missing entry", func(t *testing.T) {
		fc := &FakeClient{
			CommitAncestry: map[string]string{},
		}
		_, err := fc.CompareCommits(ctx, "owner", "repo", "abc", "def")
		require.Error(t, err)
		assert.True(t, IsNotFound(err))
	})

	t.Run("returns ErrNotFound with nil map", func(t *testing.T) {
		fc := &FakeClient{}
		_, err := fc.CompareCommits(ctx, "owner", "repo", "abc", "def")
		require.Error(t, err)
		assert.True(t, IsNotFound(err))
	})

	t.Run("returns injected error", func(t *testing.T) {
		fc := &FakeClient{
			Errors: map[string]error{"CompareCommits": errors.New("api down")},
			CommitAncestry: map[string]string{
				"owner/repo/abc/def": "ahead",
			},
		}
		_, err := fc.CompareCommits(ctx, "owner", "repo", "abc", "def")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "api down")
	})
}

func TestFakeClient_ErrorInjection(t *testing.T) {
	ctx := context.Background()
	injected := errors.New("injected error")

	calls := fakeClientCalls(ctx)
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			fc := NewFakeClient()
			fc.Errors[name] = injected
			err := returnedError(call(fc))
			assert.ErrorIs(t, err, injected)
		})
	}
}

// returnedError returns the error value from a fake method's packed results.
func returnedError(results []any) error {
	for _, result := range results {
		if err, ok := result.(error); ok {
			return err
		}
	}
	return nil
}

// newThreadSafetyFake seeds one shared "o/r" fixture so the readers and the
// in-place writers in fakeClientCalls touch the same stored entries.
func newThreadSafetyFake() *FakeClient {
	fc := NewFakeClient()
	fc.Repos = []Repository{{Name: "r", FullName: "o/r"}}
	fc.FileContents["o/r/p"] = []byte("content")
	fc.AuthenticatedUser = "bot"
	fc.WorkflowRuns["o/r/ci.yml"] = &WorkflowRun{ID: 1, Status: "completed", Conclusion: "success"}
	fc.Installations = []Installation{{ID: 1, AppSlug: "app"}}
	fc.ProtectedBranchRules["o/r/main"] = &ProtectedBranchRule{Name: "main", MergeAccessLevels: []ProtectedBranchAccess{{ID: 1, UserID: 1}}}
	fc.Secrets["o/r/n"] = true
	fc.VariablesExist["o/r/n"] = true
	fc.VariableValues["o/r/n"] = "v"
	fc.OrgSecrets = map[string]bool{"o/n": true}
	fc.OrgVariables = map[string]bool{"o/n": true}
	fc.OrgVariableValues = map[string]string{"o/n": "v"}
	fc.OpenIssues = map[string][]Issue{"o/r": {{Number: 1, Labels: []string{"bug"}}}}
	fc.IssueComments = map[string][]IssueComment{"o/r/1": {{ID: 1, Body: "b"}}}
	fc.PRReviews = map[string][]PullRequestReview{"o/r/1": {{ID: 1, State: "APPROVED"}}}
	fc.PipelineSchedules["o/r"] = []PipelineSchedule{{ID: 1, Variables: map[string]string{"K": "v"}}}
	return fc
}

// fakeClientCalls holds one call per exported FakeClient method.
// TestFakeClient_ErrorInjection and TestFakeClient_ThreadSafety execute it,
// and TestFakeClient_CoversAllMethods keeps it complete. Each call returns its
// results so callers can read them: -race only flags a fake that hands out its
// internal storage when the returned data is read.
func fakeClientCalls(ctx context.Context) map[string]func(fc *FakeClient) []any {
	pack := func(v ...any) []any { return v }
	return map[string]func(fc *FakeClient) []any{
		// Client
		"ListOrgRepos":         func(fc *FakeClient) []any { return pack(fc.ListOrgRepos(ctx, "o", true)) },
		"GetRepo":              func(fc *FakeClient) []any { return pack(fc.GetRepo(ctx, "o", "r")) },
		"CreateRepo":           func(fc *FakeClient) []any { return pack(fc.CreateRepo(ctx, "o", "new", "d", false)) },
		"UpdateRepoVisibility": func(fc *FakeClient) []any { return pack(fc.UpdateRepoVisibility(ctx, "o", "r", true)) },
		"DeleteRepo":           func(fc *FakeClient) []any { return pack(fc.DeleteRepo(ctx, "o", "gone")) },
		"FindExistingFork": func(fc *FakeClient) []any {
			return pack(fc.FindExistingFork(ctx, "o", "r"))
		},
		"CreateFork":      func(fc *FakeClient) []any { return pack(fc.CreateFork(ctx, "o", "r")) },
		"CreateForkInOrg": func(fc *FakeClient) []any { return pack(fc.CreateForkInOrg(ctx, "o", "r", "org", "fork")) },
		"DeleteProjectServiceAccount": func(fc *FakeClient) []any {
			return pack(fc.DeleteProjectServiceAccount(ctx, "o", "r", 1))
		},
		"CreateFile": func(fc *FakeClient) []any { return pack(fc.CreateFile(ctx, "o", "r", "p", "m", []byte("data"))) },
		"CreateOrUpdateFile": func(fc *FakeClient) []any {
			return pack(fc.CreateOrUpdateFile(ctx, "o", "r", "p", "m", []byte("data")))
		},
		"GetFileContent": func(fc *FakeClient) []any { return pack(fc.GetFileContent(ctx, "o", "r", "p")) },
		"ReadFirstRegularFile": func(fc *FakeClient) []any {
			return pack(fc.ReadFirstRegularFile(ctx, "o", "r", []string{"p"}))
		},
		"DeleteFile":  func(fc *FakeClient) []any { return pack(fc.DeleteFile(ctx, "o", "r", "gone", "m")) },
		"DeleteFiles": func(fc *FakeClient) []any { return pack(fc.DeleteFiles(ctx, "o", "r", "m", []string{"gone"})) },
		"UpdateFileIfMatch": func(fc *FakeClient) []any {
			return pack(fc.UpdateFileIfMatch(ctx, "o", "r", "p", "m", []byte("data"), GitBlobSHA([]byte("content"))))
		},
		"ListDirectoryContents": func(fc *FakeClient) []any {
			return pack(fc.ListDirectoryContents(ctx, "o", "r", "p", "main", false))
		},
		"ListRepositoryFiles": func(fc *FakeClient) []any { return pack(fc.ListRepositoryFiles(ctx, "o", "r")) },
		"ReadVersionedFile":   func(fc *FakeClient) []any { return pack(fc.ReadVersionedFile(ctx, "o", "r", "b", "p")) },
		"WriteFileIfRevision": func(fc *FakeClient) []any {
			return pack(fc.WriteFileIfRevision(ctx, "o", "r", "b", "p", "", "m", []byte("c")))
		},
		"GetFileContentAtRef": func(fc *FakeClient) []any { return pack(fc.GetFileContentAtRef(ctx, "o", "r", "p", "main")) },
		"CommitFiles": func(fc *FakeClient) []any {
			return pack(fc.CommitFiles(ctx, "o", "r", "m", []TreeFile{{Path: "p", Content: []byte("c"), Mode: "100644"}}))
		},
		"CommitFilesToBranch": func(fc *FakeClient) []any {
			return pack(fc.CommitFilesToBranch(ctx, "o", "r", "b", "m", []TreeFile{{Path: "p", Content: []byte("c"), Mode: "100644"}}))
		},
		"ForceCommitFileToBranch": func(fc *FakeClient) []any {
			return pack(fc.ForceCommitFileToBranch(ctx, "o", "r", "state-branch", "state.json", "m", []byte("data")))
		},
		"GetRef":              func(fc *FakeClient) []any { return pack(fc.GetRef(ctx, "o", "r", "heads/main")) },
		"GetBranchRef":        func(fc *FakeClient) []any { return pack(fc.GetBranchRef(ctx, "o", "r", "main")) },
		"CreateBranch":        func(fc *FakeClient) []any { return pack(fc.CreateBranch(ctx, "o", "r", "b")) },
		"CreateBranchFromSHA": func(fc *FakeClient) []any { return pack(fc.CreateBranchFromSHA(ctx, "o", "r", "sha-branch", "abc123")) },
		"DeleteBranch":        func(fc *FakeClient) []any { return pack(fc.DeleteBranch(ctx, "o", "r", "b")) },
		"DeleteRef":           func(fc *FakeClient) []any { return pack(fc.DeleteRef(ctx, "o", "r", "heads/b")) },
		"CreateFileOnBranch": func(fc *FakeClient) []any {
			return pack(fc.CreateFileOnBranch(ctx, "o", "r", "b", "p", "m", []byte("data")))
		},
		"CreateOrUpdateFileOnBranch": func(fc *FakeClient) []any {
			return pack(fc.CreateOrUpdateFileOnBranch(ctx, "o", "r", "b", "p", "m", []byte("data")))
		},
		"CreateChangeProposal": func(fc *FakeClient) []any {
			return pack(fc.CreateChangeProposal(ctx, "o", "r", "t", "b", "h", "base"))
		},
		"CreateCrossRepoChangeProposal": func(fc *FakeClient) []any {
			return pack(fc.CreateCrossRepoChangeProposal(ctx, "o", "r", "ho", "hr", "t", "b", "h", "base"))
		},
		"ListRepoPullRequests":         func(fc *FakeClient) []any { return pack(fc.ListRepoPullRequests(ctx, "o", "r")) },
		"CloseChangeProposal":          func(fc *FakeClient) []any { return pack(fc.CloseChangeProposal(ctx, "o", "r", 1)) },
		"GetOrgPlan":                   func(fc *FakeClient) []any { return pack(fc.GetOrgPlan(ctx, "o")) },
		"GetAuthenticatedUser":         func(fc *FakeClient) []any { return pack(fc.GetAuthenticatedUser(ctx)) },
		"GetAuthenticatedUserIdentity": func(fc *FakeClient) []any { return pack(fc.GetAuthenticatedUserIdentity(ctx)) },
		"GetTokenScopes":               func(fc *FakeClient) []any { return pack(fc.GetTokenScopes(ctx)) },
		"IsInstallationToken":          func(fc *FakeClient) []any { return pack(fc.IsInstallationToken(ctx)) },
		"CreateRepoSecret":             func(fc *FakeClient) []any { return pack(fc.CreateRepoSecret(ctx, "o", "r", "n", "v")) },
		"RepoSecretExists":             func(fc *FakeClient) []any { return pack(fc.RepoSecretExists(ctx, "o", "r", "n")) },
		"InheritedRepoSecretExists": func(fc *FakeClient) []any {
			return pack(fc.InheritedRepoSecretExists(ctx, "o", "r", "n"))
		},
		"GetRepoSecretProtection": func(fc *FakeClient) []any {
			return pack(fc.GetRepoSecretProtection(ctx, "o", "r", "n"))
		},
		"DeleteRepoSecret": func(fc *FakeClient) []any { return pack(fc.DeleteRepoSecret(ctx, "o", "r", "n")) },
		"CreateOrUpdateRepoVariable": func(fc *FakeClient) []any {
			return pack(fc.CreateOrUpdateRepoVariable(ctx, "o", "r", "n", "v"))
		},
		"RepoVariableExists":  func(fc *FakeClient) []any { return pack(fc.RepoVariableExists(ctx, "o", "r", "n")) },
		"GetRepoVariable":     func(fc *FakeClient) []any { return pack(fc.GetRepoVariable(ctx, "o", "r", "n")) },
		"GetRepoVariableInfo": func(fc *FakeClient) []any { return pack(fc.GetRepoVariableInfo(ctx, "o", "r", "n")) },
		"ListRepoVariables":   func(fc *FakeClient) []any { return pack(fc.ListRepoVariables(ctx, "o", "r")) },
		"DeleteRepoVariable":  func(fc *FakeClient) []any { return pack(fc.DeleteRepoVariable(ctx, "o", "r", "n")) },
		"OrgSecretExists":     func(fc *FakeClient) []any { return pack(fc.OrgSecretExists(ctx, "o", "n")) },
		"DeleteOrgSecret":     func(fc *FakeClient) []any { return pack(fc.DeleteOrgSecret(ctx, "o", "n")) },
		"CreateOrUpdateOrgVariableAll": func(fc *FakeClient) []any {
			return pack(fc.CreateOrUpdateOrgVariableAll(ctx, "o", "n", "v"))
		},
		"GetOrgVariable":             func(fc *FakeClient) []any { return pack(fc.GetOrgVariable(ctx, "o", "n")) },
		"ListOrgVariables":           func(fc *FakeClient) []any { return pack(fc.ListOrgVariables(ctx, "o")) },
		"ListInheritedRepoVariables": func(fc *FakeClient) []any { return pack(fc.ListInheritedRepoVariables(ctx, "o", "r")) },
		"ListInstanceVariables":      func(fc *FakeClient) []any { return pack(fc.ListInstanceVariables(ctx)) },
		"DeleteOrgVariable":          func(fc *FakeClient) []any { return pack(fc.DeleteOrgVariable(ctx, "o", "n")) },
		"GetWorkflow":                func(fc *FakeClient) []any { return pack(fc.GetWorkflow(ctx, "o", "r", "ci.yml")) },
		"GetLatestWorkflowRun":       func(fc *FakeClient) []any { return pack(fc.GetLatestWorkflowRun(ctx, "o", "r", "ci.yml")) },
		"GetWorkflowRun":             func(fc *FakeClient) []any { return pack(fc.GetWorkflowRun(ctx, "o", "r", 1)) },
		"DispatchWorkflow": func(fc *FakeClient) []any {
			return pack(fc.DispatchWorkflow(ctx, "o", "r", "ci.yml", "main", map[string]string{"k": "v"}))
		},
		"CreateIssue":           func(fc *FakeClient) []any { return pack(fc.CreateIssue(ctx, "o", "r", "t", "b", "bug")) },
		"AddIssueLabels":        func(fc *FakeClient) []any { return pack(fc.AddIssueLabels(ctx, "o", "r", 1, "triaged")) },
		"AddMergeRequestLabels": func(fc *FakeClient) []any { return pack(fc.AddMergeRequestLabels(ctx, "o", "r", 1, "triaged")) },
		"EnsureLabel":           func(fc *FakeClient) []any { return pack(fc.EnsureLabel(ctx, "o", "r", "do-it")) },
		"LabelExists":           func(fc *FakeClient) []any { return pack(fc.LabelExists(ctx, "o", "r", "do-it")) },
		"CreateLabel": func(fc *FakeClient) []any {
			return pack(fc.CreateLabel(ctx, "o", "r", LabelDefinition{Name: "do-it", Color: "0e8a16", Description: "d"}))
		},
		"GetIssue":   func(fc *FakeClient) []any { return pack(fc.GetIssue(ctx, "o", "r", 1)) },
		"CloseIssue": func(fc *FakeClient) []any { return pack(fc.CloseIssue(ctx, "o", "r", 1)) },
		"CloseIssueWithReason": func(fc *FakeClient) []any {
			return pack(fc.CloseIssueWithReason(ctx, "o", "r", 1, IssueCloseReasonNotPlanned))
		},
		"UpdateIssueBody": func(fc *FakeClient) []any {
			return pack(fc.UpdateIssueBody(ctx, "o", "r", 1, "updated"))
		},
		"ListOpenIssues": func(fc *FakeClient) []any { return pack(fc.ListOpenIssues(ctx, "o", "r")) },
		"SearchIssuesByTitle": func(fc *FakeClient) []any {
			return pack(fc.SearchIssuesByTitle(ctx, "o", "r", IssueTitleQuery{Terms: []string{"x"}, State: IssueStateAll, MaxResults: 1}))
		},
		"ListIssueComments": func(fc *FakeClient) []any { return pack(fc.ListIssueComments(ctx, "o", "r", 1)) },
		"CreateIssueComment": func(fc *FakeClient) []any {
			return pack(fc.CreateIssueComment(ctx, "o", "r", 1, "b"))
		},
		"GetIssueComment":    func(fc *FakeClient) []any { return pack(fc.GetIssueComment(ctx, "o", "r", 1)) },
		"UpdateIssueComment": func(fc *FakeClient) []any { return pack(fc.UpdateIssueComment(ctx, "o", "r", 1, "edited")) },
		"DeleteIssueComment": func(fc *FakeClient) []any { return pack(fc.DeleteIssueComment(ctx, "o", "r", 2)) },
		"MinimizeComment":    func(fc *FakeClient) []any { return pack(fc.MinimizeComment(ctx, "node", "OUTDATED")) },
		"ListCommentMinimizedStates": func(fc *FakeClient) []any {
			return pack(fc.ListCommentMinimizedStates(ctx, "o", "r", 1))
		},
		"AddIssueReaction": func(fc *FakeClient) []any { return pack(fc.AddIssueReaction(ctx, "o", "r", 1, "eyes")) },
		"DeleteIssueReaction": func(fc *FakeClient) []any {
			return pack(fc.DeleteIssueReaction(ctx, "o", "r", 1, 1))
		},
		"AddIssueCommentReaction": func(fc *FakeClient) []any {
			return pack(fc.AddIssueCommentReaction(ctx, "o", "r", 1, "eyes"))
		},
		"DeleteIssueCommentReaction": func(fc *FakeClient) []any {
			return pack(fc.DeleteIssueCommentReaction(ctx, "o", "r", 1, 1))
		},
		"ListIssueReactions": func(fc *FakeClient) []any { return pack(fc.ListIssueReactions(ctx, "o", "r", 1)) },
		"GetPullRequestInfo": func(fc *FakeClient) []any { return pack(fc.GetPullRequestInfo(ctx, "o", "r", 1)) },
		"GetPullRequestAuthorizationContext": func(fc *FakeClient) []any {
			return pack(fc.GetPullRequestAuthorizationContext(ctx, "o", "r", 1))
		},
		"ListIssueLabelEvents":  func(fc *FakeClient) []any { return pack(fc.ListIssueLabelEvents(ctx, "o", "r", 1)) },
		"RemoveIssueLabel":      func(fc *FakeClient) []any { return pack(fc.RemoveIssueLabel(ctx, "o", "r", 1, "ok-to-test")) },
		"GetPullRequestHeadSHA": func(fc *FakeClient) []any { return pack(fc.GetPullRequestHeadSHA(ctx, "o", "r", 1)) },
		"ListPullRequestFiles":  func(fc *FakeClient) []any { return pack(fc.ListPullRequestFiles(ctx, "o", "r", 1)) },
		"ListPullRequestCommits": func(fc *FakeClient) []any {
			return pack(fc.ListPullRequestCommits(ctx, "o", "r", 1))
		},
		"ListPullRequestFileDiffs": func(fc *FakeClient) []any {
			return pack(fc.ListPullRequestFileDiffs(ctx, "o", "r", 1))
		},
		"CreatePullRequestReview": func(fc *FakeClient) []any {
			return pack(fc.CreatePullRequestReview(ctx, "o", "r", 1, "COMMENT", "b", "sha", []ReviewComment{{Path: "p", Line: 1, Body: "b"}}))
		},
		"ListPullRequestReviews": func(fc *FakeClient) []any {
			return pack(fc.ListPullRequestReviews(ctx, "o", "r", 1))
		},
		"ListPullRequestReviewThreads": func(fc *FakeClient) []any {
			return pack(fc.ListPullRequestReviewThreads(ctx, "o", "r", 1))
		},
		"ResolvePullRequestReviewThread": func(fc *FakeClient) []any {
			return pack(fc.ResolvePullRequestReviewThread(ctx, "o", "r", 1, "t1"))
		},
		"DismissPullRequestReview": func(fc *FakeClient) []any {
			return pack(fc.DismissPullRequestReview(ctx, "o", "r", 1, 1, "m"))
		},
		"MergeChangeProposal":     func(fc *FakeClient) []any { return pack(fc.MergeChangeProposal(ctx, "o", "r", 1)) },
		"UpdatePullRequestBranch": func(fc *FakeClient) []any { return pack(fc.UpdatePullRequestBranch(ctx, "o", "r", 1)) },
		"ListWorkflowRuns":        func(fc *FakeClient) []any { return pack(fc.ListWorkflowRuns(ctx, "o", "r", "ci.yml")) },
		"ListWorkflowRunsSince": func(fc *FakeClient) []any {
			return pack(fc.ListWorkflowRunsSince(ctx, "o", "r", "ci.yml", time.Time{}))
		},
		"ListRecentWorkflowRuns": func(fc *FakeClient) []any { return pack(fc.ListRecentWorkflowRuns(ctx, "o", "r", 10)) },
		"ListWorkflowRunJobs":    func(fc *FakeClient) []any { return pack(fc.ListWorkflowRunJobs(ctx, "o", "r", 1)) },
		"ListWorkflowRunArtifacts": func(fc *FakeClient) []any {
			return pack(fc.ListWorkflowRunArtifacts(ctx, "o", "r", 1))
		},
		"DownloadWorkflowRunArtifact": func(fc *FakeClient) []any {
			return pack(fc.DownloadWorkflowRunArtifact(ctx, "o", "r", 1))
		},
		"ListRepositoryArtifacts": func(fc *FakeClient) []any {
			return pack(fc.ListRepositoryArtifacts(ctx, "o", "r", 10))
		},
		"GetWorkflowRunLogs": func(fc *FakeClient) []any { return pack(fc.GetWorkflowRunLogs(ctx, "o", "r", 1)) },
		"GetWorkflowRunAnnotations": func(fc *FakeClient) []any {
			return pack(fc.GetWorkflowRunAnnotations(ctx, "o", "r", 1))
		},
		"IsProtectedBranch":  func(fc *FakeClient) []any { return pack(fc.IsProtectedBranch(ctx, "o", "r", "main")) },
		"ListBranchRulesets": func(fc *FakeClient) []any { return pack(fc.ListBranchRulesets(ctx, "o", "r", "main")) },
		"EligibleCodeOwners": func(fc *FakeClient) []any {
			return pack(fc.EligibleCodeOwners(ctx, "o", "r", []string{"@u"}))
		},
		"GetProtectedBranch":    func(fc *FakeClient) []any { return pack(fc.GetProtectedBranch(ctx, "o", "r", "main")) },
		"ListProtectedBranches": func(fc *FakeClient) []any { return pack(fc.ListProtectedBranches(ctx, "o", "r")) },
		"ListProtectedTags":     func(fc *FakeClient) []any { return pack(fc.ListProtectedTags(ctx, "o", "r")) },
		"GrantProtectedBranchMergeUser": func(fc *FakeClient) []any {
			return pack(fc.GrantProtectedBranchMergeUser(ctx, "o", "r", "main", 2))
		},
		"RevokeProtectedBranchMergeUserEntry": func(fc *FakeClient) []any {
			return pack(fc.RevokeProtectedBranchMergeUserEntry(ctx, "o", "r", "main", 1, 1))
		},
		"CreatePipeline": func(fc *FakeClient) []any {
			return pack(fc.CreatePipeline(ctx, "o", "r", "main", map[string]string{"k": "v"}))
		},
		"CreatePipelineWithInputs": func(fc *FakeClient) []any {
			return pack(fc.CreatePipelineWithInputs(ctx, "o", "r", "main", map[string]PipelineInputValue{"k": StringInput("v")}))
		},
		"CreatePipelineSchedule": func(fc *FakeClient) []any {
			return pack(fc.CreatePipelineSchedule(ctx, "o", "r", "main", "d", "0 * * * *", map[string]string{"K": "v"}))
		},
		"CreatePipelineScheduleWithActive": func(fc *FakeClient) []any {
			return pack(fc.CreatePipelineScheduleWithActive(ctx, "o", "r", "main", "d", "0 * * * *", map[string]string{"K": "v"}, false))
		},
		"DeletePipelineSchedule": func(fc *FakeClient) []any { return pack(fc.DeletePipelineSchedule(ctx, "o", "r", 2)) },
		"GetPipelineSchedule":    func(fc *FakeClient) []any { return pack(fc.GetPipelineSchedule(ctx, "o", "r", 1)) },
		"ListPipelineSchedules":  func(fc *FakeClient) []any { return pack(fc.ListPipelineSchedules(ctx, "o", "r")) },
		"UpdatePipelineSchedule": func(fc *FakeClient) []any { return pack(fc.UpdatePipelineSchedule(ctx, "o", "r", 1, true)) },
		"UpdateCIVariable":       func(fc *FakeClient) []any { return pack(fc.UpdateCIVariable(ctx, "o", "r", "n", "v", true)) },
		"CreateProtectedCIVariable": func(fc *FakeClient) []any {
			return pack(fc.CreateProtectedCIVariable(ctx, "o", "r", "n", "v"))
		},
		"CreatePipelineTriggerToken": func(fc *FakeClient) []any {
			return pack(fc.CreatePipelineTriggerToken(ctx, "o", "r", "d"))
		},
		"ListPipelineTriggerTokens": func(fc *FakeClient) []any { return pack(fc.ListPipelineTriggerTokens(ctx, "o", "r")) },
		"RevokePipelineTriggerToken": func(fc *FakeClient) []any {
			return pack(fc.RevokePipelineTriggerToken(ctx, "o", "r", 1))
		},
		"GetProjectMemberAccessLevel": func(fc *FakeClient) []any {
			return pack(fc.GetProjectMemberAccessLevel(ctx, "o", "r", 1))
		},
		"CreateProjectHook": func(fc *FakeClient) []any {
			return pack(fc.CreateProjectHook(ctx, "o", "r", ProjectHook{URL: "https://example.test"}))
		},
		"ListProjectHooks":  func(fc *FakeClient) []any { return pack(fc.ListProjectHooks(ctx, "o", "r")) },
		"UpdateProjectHook": func(fc *FakeClient) []any { return pack(fc.UpdateProjectHook(ctx, "o", "r", 1, ProjectHook{})) },
		"DeleteProjectHook": func(fc *FakeClient) []any { return pack(fc.DeleteProjectHook(ctx, "o", "r", 2)) },
		"GetPipelineVariablesMinimumOverrideRole": func(fc *FakeClient) []any {
			return pack(fc.GetPipelineVariablesMinimumOverrideRole(ctx, "o", "r"))
		},
		"SetPipelineVariablesMinimumOverrideRole": func(fc *FakeClient) []any {
			return pack(fc.SetPipelineVariablesMinimumOverrideRole(ctx, "o", "r", PipelineVarOverrideOwner))
		},
		"GetJobTokenRepositoryPushAllowed": func(fc *FakeClient) []any {
			return pack(fc.GetJobTokenRepositoryPushAllowed(ctx, "o", "r"))
		},
		"GetPushRuleBranchNameRegex": func(fc *FakeClient) []any {
			return pack(fc.GetPushRuleBranchNameRegex(ctx, "o", "r"))
		},
		"CompareCommits": func(fc *FakeClient) []any { return pack(fc.CompareCommits(ctx, "o", "r", "a", "b")) },

		// GitHubExtensions
		"ListOrgInstallations": func(fc *FakeClient) []any { return pack(fc.ListOrgInstallations(ctx, "o")) },
		"GetAppClientID":       func(fc *FakeClient) []any { return pack(fc.GetAppClientID(ctx, "app")) },
		"GetCollaboratorPermission": func(fc *FakeClient) []any {
			return pack(fc.GetCollaboratorPermission(ctx, "o", "r", "u"))
		},
		"GetCollaboratorPermissionDetail": func(fc *FakeClient) []any {
			return pack(fc.GetCollaboratorPermissionDetail(ctx, "o", "r", "u"))
		},
		"AddCollaborator":  func(fc *FakeClient) []any { return pack(fc.AddCollaborator(ctx, "o", "r", "u", "push")) },
		"GetOrgMembership": func(fc *FakeClient) []any { return pack(fc.GetOrgMembership(ctx, "o", "u")) },
		"GetIssueOrPullRequestNodeID": func(fc *FakeClient) []any {
			return pack(fc.GetIssueOrPullRequestNodeID(ctx, "o", "r", 1))
		},
		"GetCommentActor": func(fc *FakeClient) []any { return pack(fc.GetCommentActor(ctx, "node")) },

		// GitLabExtensions
		"GetNoteOnParent":          func(fc *FakeClient) []any { return pack(fc.GetNoteOnParent(ctx, "o", "r", "issue", 1, 1)) },
		"ProjectHasUntaggedRunner": func(fc *FakeClient) []any { return pack(fc.ProjectHasUntaggedRunner(ctx, "o", "r")) },
		"UpdateNoteOnParent": func(fc *FakeClient) []any {
			return pack(fc.UpdateNoteOnParent(ctx, "o", "r", "issue", 1, 1, "edited"))
		},

		// ProjectLeaser
		"AcquireProjectLease": func(fc *FakeClient) []any { return pack(fc.AcquireProjectLease(ctx, "o", "r", "n", "h")) },
		"ReleaseProjectLease": func(fc *FakeClient) []any { return pack(fc.ReleaseProjectLease(ctx, "o", "r", "n", "h")) },
	}
}

// readDeep loads every value reachable from v, so -race sees the caller
// reading any storage a fake method returned.
func readDeep(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			readDeep(v.Elem())
		}
	case reflect.Struct:
		for i := range v.NumField() {
			readDeep(v.Field(i))
		}
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			readDeep(v.Index(i))
		}
	case reflect.Map:
		for it := v.MapRange(); it.Next(); {
			readDeep(it.Key())
			readDeep(it.Value())
		}
	case reflect.String:
		_ = v.String()
	case reflect.Bool:
		_ = v.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		_ = v.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		_ = v.Uint()
	case reflect.Float32, reflect.Float64:
		_ = v.Float()
	}
}

func TestFakeClient_ThreadSafety(t *testing.T) {
	ctx := context.Background()
	fc := newThreadSafetyFake()
	calls := fakeClientCalls(ctx)

	var wg sync.WaitGroup
	const goroutines = 20

	// Map iteration order differs per goroutine, which varies the interleavings.
	for range goroutines {
		wg.Go(func() {
			for _, call := range calls {
				readDeep(reflect.ValueOf(call(fc)))
			}
		})
	}

	wg.Wait()
}

// TestFakeClient_CoversAllMethods fails when an exported FakeClient method
// (every forge.Client, GitHubExtensions, GitLabExtensions, ProjectLeaser and
// GitLabRunnerInspector method) has no entry in fakeClientCalls, or when an entry names a method
// that no longer exists.
func TestFakeClient_CoversAllMethods(t *testing.T) {
	calls := fakeClientCalls(context.Background())
	methods := reflect.TypeFor[*FakeClient]()
	want := make(map[string]bool, methods.NumMethod())
	for i := range methods.NumMethod() {
		name := methods.Method(i).Name
		want[name] = true
		assert.Contains(t, calls, name, "add %s to fakeClientCalls so error injection and thread safety tests cover it", name)
	}
	for name := range calls {
		assert.True(t, want[name], "fakeClientCalls has an entry for %s, which is not a FakeClient method", name)
	}
}

func TestFakeClient_CloseIssueWithReason(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()
	for _, reason := range []string{IssueCloseReasonCompleted, IssueCloseReasonNotPlanned, IssueCloseReasonDuplicate} {
		require.True(t, ValidIssueCloseReason(reason))
		require.NoError(t, fc.CloseIssueWithReason(ctx, "o", "r", 1, reason))
	}
	for _, reason := range []string{"", "not-planned", "reopened"} {
		assert.False(t, ValidIssueCloseReason(reason))
		require.ErrorContains(t, fc.CloseIssueWithReason(ctx, "o", "r", 2, reason), "unsupported issue close reason")
	}
	assert.Equal(t, []ClosedIssueRecord{
		{Owner: "o", Repo: "r", Number: 1, Reason: IssueCloseReasonCompleted},
		{Owner: "o", Repo: "r", Number: 1, Reason: IssueCloseReasonNotPlanned},
		{Owner: "o", Repo: "r", Number: 1, Reason: IssueCloseReasonDuplicate},
	}, fc.ClosedIssues)
}

func TestFakeClient_UpdateFileIfMatch(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()

	require.NoError(t, fc.UpdateFileIfMatch(ctx, "o", "r", "s.json", "create", []byte("v1"), ""))
	err := fc.UpdateFileIfMatch(ctx, "o", "r", "s.json", "create again", []byte("x"), "")
	require.True(t, IsConflict(err), "create over an existing file: %v", err)

	read, err := fc.GetFileContent(ctx, "o", "r", "s.json")
	require.NoError(t, err)
	stale := GitBlobSHA(read)
	require.NoError(t, fc.UpdateFileIfMatch(ctx, "o", "r", "s.json", "update", []byte("v2"), stale))

	err = fc.UpdateFileIfMatch(ctx, "o", "r", "s.json", "stale", []byte("v3"), stale)
	require.True(t, IsConflict(err), "stale SHA: %v", err)
	got, err := fc.GetFileContent(ctx, "o", "r", "s.json")
	require.NoError(t, err)
	assert.Equal(t, "v2", string(got), "a conflicting write leaves the file unchanged")

	err = fc.UpdateFileIfMatch(ctx, "o", "r", "missing.json", "update", []byte("v"), stale)
	require.True(t, IsConflict(err), "update of a missing file: %v", err)

	injected := errors.New("injected")
	fc.Errors = map[string]error{"UpdateFileIfMatch": injected}
	require.ErrorIs(t, fc.UpdateFileIfMatch(ctx, "o", "r", "s.json", "m", []byte("v"), ""), injected)
}

func TestGitBlobSHA(t *testing.T) {
	// git hash-object of an empty file and of "hello\n".
	assert.Equal(t, "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391", GitBlobSHA(nil))
	assert.Equal(t, "ce013625030ba8dba906f756967f9e9ca394464a", GitBlobSHA([]byte("hello\n")))
}

func TestFakeClient_FindExistingFork(t *testing.T) {
	ctx := context.Background()

	t.Run("returns fork owner and repo when entry exists", func(t *testing.T) {
		fc := &FakeClient{
			ExistingForks: map[string]string{
				"upstream/repo": "contributor",
			},
		}
		forkOwner, forkRepo, err := fc.FindExistingFork(ctx, "upstream", "repo")
		require.NoError(t, err)
		assert.Equal(t, "contributor", forkOwner)
		assert.Equal(t, "repo", forkRepo)
	})

	t.Run("returns empty when no entry exists", func(t *testing.T) {
		fc := &FakeClient{}
		forkOwner, forkRepo, err := fc.FindExistingFork(ctx, "upstream", "repo")
		require.NoError(t, err)
		assert.Empty(t, forkOwner)
		assert.Empty(t, forkRepo)
	})

	t.Run("returns error when injected", func(t *testing.T) {
		fc := &FakeClient{
			Errors: map[string]error{
				"FindExistingFork": errors.New("api error"),
			},
		}
		_, _, err := fc.FindExistingFork(ctx, "upstream", "repo")
		require.Error(t, err)
	})
}

func TestFakeClient_CreateFork(t *testing.T) {
	ctx := context.Background()

	t.Run("uses ForkOwner when set", func(t *testing.T) {
		fc := &FakeClient{
			ForkOwner: "org-fork",
		}
		forkOwner, forkRepo, err := fc.CreateFork(ctx, "upstream", "repo")
		require.NoError(t, err)
		assert.Equal(t, "org-fork", forkOwner)
		assert.Equal(t, "repo", forkRepo)
		assert.Equal(t, []string{"upstream/repo"}, fc.CreatedForks)
	})

	t.Run("falls back to AuthenticatedUser", func(t *testing.T) {
		fc := &FakeClient{
			AuthenticatedUser: "contributor",
		}
		forkOwner, forkRepo, err := fc.CreateFork(ctx, "upstream", "repo")
		require.NoError(t, err)
		assert.Equal(t, "contributor", forkOwner)
		assert.Equal(t, "repo", forkRepo)
		assert.Equal(t, []string{"upstream/repo"}, fc.CreatedForks)
	})

	t.Run("returns error when injected", func(t *testing.T) {
		fc := &FakeClient{
			Errors: map[string]error{
				"CreateFork": errors.New("api error"),
			},
		}
		_, _, err := fc.CreateFork(ctx, "upstream", "repo")
		require.Error(t, err)
	})

	t.Run("returns default owner when AuthenticatedUser is empty", func(t *testing.T) {
		fc := &FakeClient{}
		forkOwner, forkRepo, err := fc.CreateFork(ctx, "upstream", "repo")
		require.NoError(t, err)
		assert.Equal(t, "fake-fork-owner", forkOwner,
			"should return a sane default when both ForkOwner and AuthenticatedUser are empty")
		assert.Equal(t, "repo", forkRepo)
	})

	t.Run("auto-populates Repos so GetRepo finds the fork", func(t *testing.T) {
		fc := NewFakeClient()
		fc.AuthenticatedUser = "contributor"

		forkOwner, forkRepo, err := fc.CreateFork(ctx, "upstream", "api")
		require.NoError(t, err)
		assert.Equal(t, "contributor", forkOwner)
		assert.Equal(t, "api", forkRepo)

		// GetRepo should find the auto-populated fork.
		repo, err := fc.GetRepo(ctx, "contributor", "api")
		require.NoError(t, err)
		assert.Equal(t, "contributor/api", repo.FullName)
		assert.True(t, repo.Fork, "auto-populated repo should be marked as a fork")
		assert.Equal(t, "main", repo.DefaultBranch)
	})

	t.Run("auto-populates Repos with default owner fallback", func(t *testing.T) {
		fc := NewFakeClient()
		// Both ForkOwner and AuthenticatedUser are empty.

		forkOwner, _, err := fc.CreateFork(ctx, "upstream", "repo")
		require.NoError(t, err)
		assert.Equal(t, "fake-fork-owner", forkOwner)

		// GetRepo should find it under the default owner.
		repo, err := fc.GetRepo(ctx, "fake-fork-owner", "repo")
		require.NoError(t, err)
		assert.Equal(t, "fake-fork-owner/repo", repo.FullName)
	})
}

func TestFakeClient_CreateBranchFromSHA(t *testing.T) {
	ctx := context.Background()

	t.Run("records both CreatedBranches and CreatedBranchSHAs", func(t *testing.T) {
		fc := NewFakeClient()
		err := fc.CreateBranchFromSHA(ctx, "owner", "repo", "feature", "abc123sha")
		require.NoError(t, err)
		assert.Equal(t, []string{"owner/repo/feature"}, fc.CreatedBranches)
		require.Len(t, fc.CreatedBranchSHAs, 1)
		assert.Equal(t, BranchSHARecord{
			Owner: "owner", Repo: "repo", Branch: "feature", SHA: "abc123sha",
		}, fc.CreatedBranchSHAs[0])
	})

	t.Run("returns per-repo error", func(t *testing.T) {
		fc := NewFakeClient()
		fc.CreateBranchErrors = map[string]error{
			"owner/repo": ErrForbidden,
		}
		err := fc.CreateBranchFromSHA(ctx, "owner", "repo", "feature", "sha")
		require.Error(t, err)
		assert.True(t, IsForbidden(err))
		assert.Empty(t, fc.CreatedBranchSHAs, "should not record on error")
	})

	t.Run("per-repo error takes precedence over generic", func(t *testing.T) {
		fc := NewFakeClient()
		fc.CreateBranchErrors = map[string]error{
			"owner/repo": ErrForbidden,
		}
		fc.Errors["CreateBranchFromSHA"] = ErrAlreadyExists
		err := fc.CreateBranchFromSHA(ctx, "owner", "repo", "feature", "sha")
		require.Error(t, err)
		assert.True(t, IsForbidden(err), "per-repo error should take precedence")
	})

	t.Run("falls through to generic error", func(t *testing.T) {
		fc := NewFakeClient()
		fc.Errors["CreateBranchFromSHA"] = ErrAlreadyExists
		err := fc.CreateBranchFromSHA(ctx, "owner", "repo", "feature", "sha")
		require.Error(t, err)
		assert.True(t, IsAlreadyExists(err))
	})

	t.Run("no per-repo match falls through", func(t *testing.T) {
		fc := NewFakeClient()
		fc.CreateBranchErrors = map[string]error{
			"other/repo": ErrForbidden,
		}
		err := fc.CreateBranchFromSHA(ctx, "owner", "repo", "feature", "abc123")
		require.NoError(t, err)
		require.Len(t, fc.CreatedBranchSHAs, 1)
	})
}

func TestFakeClient_CreateBranch_PerRepoErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("returns per-repo error over generic error", func(t *testing.T) {
		fc := &FakeClient{
			CreateBranchErrors: map[string]error{
				"upstream/repo": ErrForbidden,
			},
			Errors: map[string]error{
				"CreateBranch": errors.New("generic"),
			},
		}
		err := fc.CreateBranch(ctx, "upstream", "repo", "branch")
		require.Error(t, err)
		assert.True(t, IsForbidden(err))
	})

	t.Run("falls through to generic error", func(t *testing.T) {
		fc := &FakeClient{
			Errors: map[string]error{
				"CreateBranch": ErrAlreadyExists,
			},
		}
		err := fc.CreateBranch(ctx, "upstream", "repo", "branch")
		require.Error(t, err)
		assert.True(t, IsAlreadyExists(err))
	})
}

func TestFakeClient_GetRef(t *testing.T) {
	ctx := context.Background()

	t.Run("returns SHA for existing ref", func(t *testing.T) {
		fc := &FakeClient{
			Refs: map[string]string{
				"owner/repo/tags/v0": "abc123",
			},
		}
		sha, err := fc.GetRef(ctx, "owner", "repo", "tags/v0")
		require.NoError(t, err)
		assert.Equal(t, "abc123", sha)
	})

	t.Run("returns ErrNotFound for missing ref", func(t *testing.T) {
		fc := &FakeClient{
			Refs: map[string]string{},
		}
		_, err := fc.GetRef(ctx, "owner", "repo", "tags/v0")
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("returns injected error", func(t *testing.T) {
		fc := &FakeClient{
			Errors: map[string]error{
				"GetRef": errors.New("boom"),
			},
			Refs: map[string]string{
				"owner/repo/tags/v0": "abc123",
			},
		}
		_, err := fc.GetRef(ctx, "owner", "repo", "tags/v0")
		require.Error(t, err)
		assert.Equal(t, "boom", err.Error())
	})
}

func TestFakeClient_GetBranchRef_DelegatesToGetRef(t *testing.T) {
	ctx := context.Background()

	t.Run("BranchRefs takes priority", func(t *testing.T) {
		fc := &FakeClient{
			BranchRefs: map[string]string{
				"owner/repo/main": "branch-sha",
			},
			Refs: map[string]string{
				"owner/repo/heads/main": "ref-sha",
			},
		}
		sha, err := fc.GetBranchRef(ctx, "owner", "repo", "main")
		require.NoError(t, err)
		assert.Equal(t, "branch-sha", sha)
	})

	t.Run("falls through to GetRef when not in BranchRefs", func(t *testing.T) {
		fc := &FakeClient{
			Refs: map[string]string{
				"owner/repo/heads/main": "ref-sha",
			},
		}
		sha, err := fc.GetBranchRef(ctx, "owner", "repo", "main")
		require.NoError(t, err)
		assert.Equal(t, "ref-sha", sha)
	})

	t.Run("GetBranchRef error injection works independently", func(t *testing.T) {
		fc := &FakeClient{
			Errors: map[string]error{
				"GetBranchRef": errors.New("branch error"),
			},
			BranchRefs: map[string]string{
				"owner/repo/main": "sha",
			},
		}
		_, err := fc.GetBranchRef(ctx, "owner", "repo", "main")
		require.Error(t, err)
		assert.Equal(t, "branch error", err.Error())
	})
}

func TestIsForbidden(t *testing.T) {
	assert.True(t, IsForbidden(ErrForbidden))
	assert.True(t, IsForbidden(errors.Join(errors.New("wrapper"), ErrForbidden)))
	assert.False(t, IsForbidden(errors.New("some error")))
	assert.False(t, IsForbidden(nil))
}

func TestIsNonFastForward(t *testing.T) {
	assert.True(t, IsNonFastForward(ErrNonFastForward))
	assert.True(t, IsNonFastForward(errors.Join(errors.New("wrapper"), ErrNonFastForward)))
	assert.False(t, IsNonFastForward(errors.New("some error")))
	assert.False(t, IsNonFastForward(nil))
}

func TestFakeClient_GetIssue(t *testing.T) {
	fc := NewFakeClient()
	issue, err := fc.CreateIssue(context.Background(), "org", "repo", "t", "b")
	require.NoError(t, err)

	got, err := fc.GetIssue(context.Background(), "org", "repo", issue.Number)
	require.NoError(t, err)
	assert.Equal(t, issue.Number, got.Number)

	_, err = fc.GetIssue(context.Background(), "org", "repo", 999)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestFakeClient_AddIssueLabels(t *testing.T) {
	fc := NewFakeClient()
	issue, err := fc.CreateIssue(context.Background(), "org", "repo", "t", "b")
	require.NoError(t, err)

	require.NoError(t, fc.AddIssueLabels(context.Background(), "org", "repo", issue.Number, "ready-for-triage"))
	got, err := fc.GetIssue(context.Background(), "org", "repo", issue.Number)
	require.NoError(t, err)
	assert.Contains(t, got.Labels, "ready-for-triage")

	require.Error(t, fc.AddIssueLabels(context.Background(), "org", "repo", 999, "x"))
}

func TestFakeClient_AddMergeRequestLabels(t *testing.T) {
	fc := NewFakeClient()
	fc.PullRequests = map[string][]ChangeProposal{
		"org/repo": {{Number: 7}},
	}

	require.NoError(t, fc.AddMergeRequestLabels(context.Background(), "org", "repo", 7, "fullsend-no-fix"))
	assert.Equal(t, []string{"org/repo/7/fullsend-no-fix"}, fc.AddedMergeRequestLabels)

	require.Error(t, fc.AddMergeRequestLabels(context.Background(), "org", "repo", 999, "x"))
}

func TestFakeClient_RemoveIssueLabel(t *testing.T) {
	fc := NewFakeClient()
	issue, err := fc.CreateIssue(context.Background(), "org", "repo", "t", "b", "keep", "drop")
	require.NoError(t, err)

	require.NoError(t, fc.RemoveIssueLabel(context.Background(), "org", "repo", issue.Number, "drop"))
	got, err := fc.GetIssue(context.Background(), "org", "repo", issue.Number)
	require.NoError(t, err)
	assert.Equal(t, []string{"keep"}, got.Labels)
	assert.Equal(t, []string{"org/repo/1/drop"}, fc.RemovedIssueLabels)
}

func TestFakeClient_AddIssueReaction(t *testing.T) {
	fc := NewFakeClient()

	id1, err := fc.AddIssueReaction(context.Background(), "org", "repo", 7, "eyes")
	require.NoError(t, err)
	id2, err := fc.AddIssueReaction(context.Background(), "org", "repo", 7, "+1")
	require.NoError(t, err)

	assert.NotZero(t, id1)
	assert.NotEqual(t, id1, id2)
	require.Len(t, fc.AddedReactions, 2)
	assert.Equal(t, ReactionRecord{ID: id1, Owner: "org", Repo: "repo", Number: 7, Content: "eyes"}, fc.AddedReactions[0])
	assert.Equal(t, ReactionRecord{ID: id2, Owner: "org", Repo: "repo", Number: 7, Content: "+1"}, fc.AddedReactions[1])
}

func TestFakeClient_DeleteIssueReaction(t *testing.T) {
	fc := NewFakeClient()
	id, err := fc.AddIssueReaction(context.Background(), "org", "repo", 7, "eyes")
	require.NoError(t, err)

	require.NoError(t, fc.DeleteIssueReaction(context.Background(), "org", "repo", 7, id))
	assert.Equal(t, []int64{id}, fc.DeletedReactions)
}

func TestFakeClient_ReactionErrorInjection(t *testing.T) {
	fc := NewFakeClient()
	fc.Errors = map[string]error{"AddIssueReaction": errors.New("boom")}

	_, err := fc.AddIssueReaction(context.Background(), "org", "repo", 7, "eyes")
	assert.Error(t, err)
}

func TestFakeClient_GetIssueComment(t *testing.T) {
	fc := NewFakeClient()
	created, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7, "playback-current: 1")
	require.NoError(t, err)

	got, err := fc.GetIssueComment(context.Background(), "org", "repo", created.ID)
	require.NoError(t, err)
	assert.Equal(t, created.ID, got.ID)
	assert.Equal(t, "playback-current: 1", got.Body)
}

func TestFakeClient_GetIssueComment_NotFound(t *testing.T) {
	fc := NewFakeClient()
	_, err := fc.GetIssueComment(context.Background(), "org", "repo", 404)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestFakeClient_GetNoteOnParent(t *testing.T) {
	fc := NewFakeClient()
	created, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7, "playback-current: 1")
	require.NoError(t, err)

	got, err := fc.GetNoteOnParent(context.Background(), "org", "repo", "merge_requests", 7, created.ID)
	require.NoError(t, err)
	assert.Equal(t, created.ID, got.ID)
	require.Len(t, fc.GetNoteOnParentCalls, 1)
	assert.Equal(t, NoteOnParentRecord{
		Owner: "org", Repo: "repo", ParentType: "merge_requests", ParentIID: 7, NoteID: created.ID,
	}, fc.GetNoteOnParentCalls[0])
}

func TestFakeClient_GetNoteOnParent_NotFound(t *testing.T) {
	fc := NewFakeClient()
	_, err := fc.GetNoteOnParent(context.Background(), "org", "repo", "issues", 1, 404)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestFakeClient_GetNoteOnParent_Error(t *testing.T) {
	fc := NewFakeClient()
	fc.Errors = map[string]error{"GetNoteOnParent": errors.New("boom")}
	_, err := fc.GetNoteOnParent(context.Background(), "org", "repo", "issues", 1, 1)
	assert.Error(t, err)
}

func TestFakeClient_UpdateNoteOnParent(t *testing.T) {
	fc := NewFakeClient()
	created, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7, "playback-current: 1")
	require.NoError(t, err)

	err = fc.UpdateNoteOnParent(context.Background(), "org", "repo", "merge_requests", 7, created.ID, "playback-current: 2")
	require.NoError(t, err)
	require.Len(t, fc.UpdateNoteOnParentCalls, 1)
	assert.Equal(t, NoteOnParentRecord{
		Owner: "org", Repo: "repo", ParentType: "merge_requests", ParentIID: 7, NoteID: created.ID, Body: "playback-current: 2",
	}, fc.UpdateNoteOnParentCalls[0])

	got, err := fc.GetIssueComment(context.Background(), "org", "repo", created.ID)
	require.NoError(t, err)
	assert.Equal(t, "playback-current: 2", got.Body)
}

func TestFakeClient_UpdateNoteOnParent_NotFound(t *testing.T) {
	fc := NewFakeClient()
	err := fc.UpdateNoteOnParent(context.Background(), "org", "repo", "issues", 1, 404, "x")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestFakeClient_UpdateNoteOnParent_Error(t *testing.T) {
	fc := NewFakeClient()
	fc.Errors = map[string]error{"UpdateNoteOnParent": errors.New("boom")}
	err := fc.UpdateNoteOnParent(context.Background(), "org", "repo", "issues", 1, 1, "x")
	assert.Error(t, err)
}

func TestFakeClient_AddIssueCommentReaction(t *testing.T) {
	fc := NewFakeClient()

	id1, err := fc.AddIssueCommentReaction(context.Background(), "org", "repo", 555, "eyes")
	require.NoError(t, err)
	id2, err := fc.AddIssueCommentReaction(context.Background(), "org", "repo", 555, "+1")
	require.NoError(t, err)

	assert.NotZero(t, id1)
	assert.NotEqual(t, id1, id2)
	require.Len(t, fc.AddedCommentReactions, 2)
	assert.Equal(t, CommentReactionRecord{Owner: "org", Repo: "repo", CommentID: 555, Content: "eyes"}, fc.AddedCommentReactions[0])
	assert.Equal(t, CommentReactionRecord{Owner: "org", Repo: "repo", CommentID: 555, Content: "+1"}, fc.AddedCommentReactions[1])
}

func TestFakeClient_DeleteIssueCommentReaction(t *testing.T) {
	fc := NewFakeClient()
	id, err := fc.AddIssueCommentReaction(context.Background(), "org", "repo", 555, "eyes")
	require.NoError(t, err)

	require.NoError(t, fc.DeleteIssueCommentReaction(context.Background(), "org", "repo", 555, id))
	assert.Equal(t, []int64{id}, fc.DeletedCommentReactions)
}

func TestFakeClient_CommentReactionErrorInjection(t *testing.T) {
	fc := NewFakeClient()
	fc.Errors = map[string]error{"AddIssueCommentReaction": errors.New("boom")}

	_, err := fc.AddIssueCommentReaction(context.Background(), "org", "repo", 555, "eyes")
	assert.Error(t, err)
}

func TestFakeClient_ListRecentWorkflowRuns(t *testing.T) {
	fc := NewFakeClient()
	fc.RecentWorkflowRuns = map[string][]WorkflowRun{
		"org/repo": {
			{ID: 1, Name: "Triage Agent", Status: "completed", Conclusion: "success", CreatedAt: "2024-01-01T00:00:00Z"},
		},
	}
	runs, err := fc.ListRecentWorkflowRuns(context.Background(), "org", "repo", 10)
	require.NoError(t, err)
	require.Len(t, runs, 1)
}

func TestFakeClient_ListWorkflowRunArtifacts(t *testing.T) {
	fc := NewFakeClient()
	fc.WorkflowRunArtifacts = map[int][]WorkflowArtifact{
		42: {{ID: 5, Name: "fullsend-triage"}},
	}

	arts, err := fc.ListWorkflowRunArtifacts(context.Background(), "org", "repo", 42)
	require.NoError(t, err)
	require.Len(t, arts, 1)
	assert.Equal(t, "fullsend-triage", arts[0].Name)

	arts, err = fc.ListWorkflowRunArtifacts(context.Background(), "org", "repo", 99)
	require.NoError(t, err)
	assert.Nil(t, arts)
}

func TestFakeClient_ListWorkflowRunJobs(t *testing.T) {
	fc := NewFakeClient()
	fc.WorkflowRunJobs = map[int][]WorkflowJob{
		42: {
			{ID: 1, Name: "dispatch / Route", Status: "completed", Conclusion: "success"},
			{ID: 2, Name: "dispatch / Harness run (triage)", Status: "completed", Conclusion: "success"},
		},
	}

	jobs, err := fc.ListWorkflowRunJobs(context.Background(), "org", "repo", 42)
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	assert.Equal(t, "dispatch / Route", jobs[0].Name)
	assert.Equal(t, "dispatch / Harness run (triage)", jobs[1].Name)

	// Missing run returns nil.
	jobs, err = fc.ListWorkflowRunJobs(context.Background(), "org", "repo", 99)
	require.NoError(t, err)
	assert.Nil(t, jobs)

	// Nil map returns nil.
	fc2 := NewFakeClient()
	jobs, err = fc2.ListWorkflowRunJobs(context.Background(), "org", "repo", 1)
	require.NoError(t, err)
	assert.Nil(t, jobs)
}

func TestFakeClient_ListWorkflowRuns_WorkflowRunsList(t *testing.T) {
	fc := NewFakeClient()
	// WorkflowRunsList takes precedence over WorkflowRuns.
	fc.WorkflowRuns = map[string]*WorkflowRun{
		"org/repo/ci.yml": {ID: 1, Status: "completed", Conclusion: "success"},
	}
	fc.WorkflowRunsList = map[string][]WorkflowRun{
		"org/repo/ci.yml": {
			{ID: 10, Status: "completed", Conclusion: "success"},
			{ID: 20, Status: "completed", Conclusion: "failure"},
		},
	}

	runs, err := fc.ListWorkflowRuns(context.Background(), "org", "repo", "ci.yml")
	require.NoError(t, err)
	require.Len(t, runs, 2)
	assert.Equal(t, 10, runs[0].ID)
	assert.Equal(t, 20, runs[1].ID)

	// Missing key falls back to WorkflowRuns (not in WorkflowRunsList).
	fc2 := NewFakeClient()
	fc2.WorkflowRunsList = map[string][]WorkflowRun{
		"org/repo/other.yml": {{ID: 99}},
	}
	fc2.WorkflowRuns = map[string]*WorkflowRun{
		"org/repo/ci.yml": {ID: 1, Status: "completed", Conclusion: "success"},
	}
	runs, err = fc2.ListWorkflowRuns(context.Background(), "org", "repo", "ci.yml")
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, 1, runs[0].ID)
}

// TestFakeClient_ListWorkflowRunsSince is a regression test (#7996 review):
// ListWorkflowRunsSince was added to FakeClient alongside the live GitHub
// and GitLab clients' paginated implementations, but nothing exercised it
// directly within this package, leaving it at 0% patch coverage. It filters
// the same configured runs as ListWorkflowRuns down to those created at or
// after since, and must also surface a ListWorkflowRuns error and treat an
// unparsable CreatedAt as excluded rather than included.
func TestFakeClient_ListWorkflowRunsSince(t *testing.T) {
	fc := NewFakeClient()
	fc.WorkflowRunsList = map[string][]WorkflowRun{
		"org/repo/ci.yml": {
			{ID: 1, Status: "completed", Conclusion: "success", CreatedAt: "2026-01-03T00:00:00Z"},
			{ID: 2, Status: "completed", Conclusion: "success", CreatedAt: "2026-01-01T00:00:00Z"},
			{ID: 3, Status: "completed", Conclusion: "success", CreatedAt: "not-a-time"},
		},
	}

	since := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	runs, err := fc.ListWorkflowRunsSince(context.Background(), "org", "repo", "ci.yml", since)
	require.NoError(t, err)
	require.Len(t, runs, 1, "only the run at or after since with a parsable CreatedAt must be included")
	assert.Equal(t, 1, runs[0].ID)

	fc.Errors = map[string]error{"ListWorkflowRuns": errors.New("boom")}
	_, err = fc.ListWorkflowRunsSince(context.Background(), "org", "repo", "ci.yml", since)
	require.Error(t, err, "an underlying ListWorkflowRuns error must propagate")
}

// TestFakeClient_ListWorkflowRunsSince_OwnErrorKey is a regression test
// (#7996 review): ListWorkflowRunsSince delegated to ListWorkflowRuns, which
// only checks FakeClient.Errors["ListWorkflowRuns"], so tests could not
// inject a failure under the method-name error-injection convention's
// expected key, "ListWorkflowRunsSince".
func TestFakeClient_ListWorkflowRunsSince_OwnErrorKey(t *testing.T) {
	fc := NewFakeClient()
	fc.WorkflowRunsList = map[string][]WorkflowRun{
		"org/repo/ci.yml": {
			{ID: 1, Status: "completed", Conclusion: "success", CreatedAt: "2026-01-03T00:00:00Z"},
		},
	}
	fc.Errors = map[string]error{"ListWorkflowRunsSince": errors.New("boom")}

	since := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	_, err := fc.ListWorkflowRunsSince(context.Background(), "org", "repo", "ci.yml", since)
	require.Error(t, err, "injecting ListWorkflowRunsSince's own error key must fail the call")
}

// TestFakeClient_CreatePipelineScheduleWithActive_OwnErrorKey checks that the
// method honors its own name as an error-injection key, not only the shared
// "CreatePipelineSchedule" key.
func TestFakeClient_CreatePipelineScheduleWithActive_OwnErrorKey(t *testing.T) {
	fc := NewFakeClient()
	fc.Errors = map[string]error{"CreatePipelineScheduleWithActive": errors.New("boom")}

	_, err := fc.CreatePipelineScheduleWithActive(context.Background(), "org", "repo", "main", "d", "0 * * * *", nil, false)
	require.Error(t, err, "injecting the method's own error key must fail the call")
	assert.Empty(t, fc.CreatedSchedules)
}

func TestFakeClient_DownloadWorkflowRunArtifact(t *testing.T) {
	fc := NewFakeClient()
	fc.WorkflowArtifactContents = map[int][]byte{
		9: []byte("artifact-bytes"),
	}

	data, err := fc.DownloadWorkflowRunArtifact(context.Background(), "org", "repo", 9)
	require.NoError(t, err)
	assert.Equal(t, []byte("artifact-bytes"), data)

	_, err = fc.DownloadWorkflowRunArtifact(context.Background(), "org", "repo", 99)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestFakeClient_ListRepositoryArtifacts(t *testing.T) {
	fc := NewFakeClient()
	fc.RepositoryArtifacts = map[string][]RepositoryArtifact{
		"org/repo": {
			{ID: 1, Name: "a"},
			{ID: 2, Name: "b"},
		},
	}

	arts, err := fc.ListRepositoryArtifacts(context.Background(), "org", "repo", 1)
	require.NoError(t, err)
	require.Len(t, arts, 1)
	assert.Equal(t, 1, arts[0].ID)

	arts, err = fc.ListRepositoryArtifacts(context.Background(), "org", "repo", 0)
	require.NoError(t, err)
	assert.Len(t, arts, 2)
}

func TestFakeClient_EnsureLabel(t *testing.T) {
	fc := NewFakeClient()
	ctx := context.Background()

	require.NoError(t, fc.EnsureLabel(ctx, "org", "repo", "do-it"))
	require.NoError(t, fc.EnsureLabel(ctx, "org", "repo", "do-it"), "an existing label is not an error")
	require.NoError(t, fc.EnsureLabel(ctx, "org", "other", "do-it"))
	assert.Equal(t, []string{"do-it"}, fc.RepoLabels["org/repo"])
	assert.Equal(t, []string{"do-it"}, fc.RepoLabels["org/other"])
	assert.Empty(t, fc.CreatedIssues, "no issue is opened")
}

func TestFakeClient_LabelExistsAndCreateLabel(t *testing.T) {
	fc := NewFakeClient()
	ctx := context.Background()

	exists, err := fc.LabelExists(ctx, "org", "repo", "do-it")
	require.NoError(t, err)
	assert.False(t, exists)

	def := LabelDefinition{Name: "do-it", Color: "0e8a16", Description: "Triggers dispatch"}
	require.NoError(t, fc.CreateLabel(ctx, "org", "repo", def))
	exists, err = fc.LabelExists(ctx, "org", "repo", "do-it")
	require.NoError(t, err)
	assert.True(t, exists)

	err = fc.CreateLabel(ctx, "org", "repo", LabelDefinition{Name: "do-it", Color: "ffffff"})
	require.ErrorIs(t, err, ErrAlreadyExists)
	assert.Equal(t, []LabelDefinition{def}, fc.CreatedLabels["org/repo"], "an existing label is not changed")
	assert.Equal(t, []string{"do-it"}, fc.RepoLabels["org/repo"])
}

func TestFakeClient_AddIssueLabels_Idempotent(t *testing.T) {
	fc := NewFakeClient()
	issue, err := fc.CreateIssue(context.Background(), "org", "repo", "t", "b")
	require.NoError(t, err)

	require.NoError(t, fc.AddIssueLabels(context.Background(), "org", "repo", issue.Number, "ready-for-triage", "ready-for-triage"))
	got, err := fc.GetIssue(context.Background(), "org", "repo", issue.Number)
	require.NoError(t, err)
	assert.Equal(t, []string{"ready-for-triage"}, got.Labels)
}

func TestIsNotSupported(t *testing.T) {
	assert.True(t, IsNotSupported(ErrNotSupported))
	assert.True(t, IsNotSupported(fmt.Errorf("wrap: %w", ErrNotSupported)))
	assert.False(t, IsNotSupported(ErrNotFound))
	assert.False(t, IsNotSupported(nil))
}

func TestIsNotFork(t *testing.T) {
	assert.True(t, IsNotFork(ErrNotFork))
	assert.True(t, IsNotFork(fmt.Errorf("wrap: %w", ErrNotFork)))
	assert.False(t, IsNotFork(ErrNotFound))
	assert.False(t, IsNotFork(nil))
}

func TestFakeClient_CreateForkInOrg(t *testing.T) {
	ctx := context.Background()

	t.Run("creates fork when no collision", func(t *testing.T) {
		fc := NewFakeClient()
		forkRepo, err := fc.CreateForkInOrg(ctx, "upstream", "repo", "target-org", "my-fork")
		require.NoError(t, err)
		assert.Equal(t, "my-fork", forkRepo)
		assert.Equal(t, []string{"upstream/repo"}, fc.CreatedForks)
	})

	t.Run("existing non-fork repo returns ErrNotFork", func(t *testing.T) {
		fc := NewFakeClient()
		fc.Repos = []Repository{
			{Name: "my-fork", FullName: "target-org/my-fork", Fork: false},
		}
		_, err := fc.CreateForkInOrg(ctx, "upstream", "repo", "target-org", "my-fork")
		require.Error(t, err)
		assert.True(t, IsNotFork(err))
	})

	t.Run("existing fork of different source returns ErrNotFork", func(t *testing.T) {
		fc := NewFakeClient()
		fc.Repos = []Repository{
			{Name: "my-fork", FullName: "target-org/my-fork", Fork: true},
		}
		fc.ForkParents = map[string]string{
			"target-org/my-fork": "other-owner/other-repo",
		}
		_, err := fc.CreateForkInOrg(ctx, "upstream", "repo", "target-org", "my-fork")
		require.Error(t, err)
		assert.True(t, IsNotFork(err))
	})

	t.Run("existing fork of same source is idempotent", func(t *testing.T) {
		fc := NewFakeClient()
		fc.Repos = []Repository{
			{Name: "my-fork", FullName: "target-org/my-fork", Fork: true},
		}
		fc.ForkParents = map[string]string{
			"target-org/my-fork": "upstream/repo",
		}
		forkRepo, err := fc.CreateForkInOrg(ctx, "upstream", "repo", "target-org", "my-fork")
		require.NoError(t, err)
		assert.Equal(t, "my-fork", forkRepo)
		assert.Empty(t, fc.CreatedForks) // no new fork created
	})

	t.Run("returns error when injected", func(t *testing.T) {
		fc := NewFakeClient()
		fc.Errors["CreateForkInOrg"] = errors.New("api error")
		_, err := fc.CreateForkInOrg(ctx, "upstream", "repo", "target-org", "my-fork")
		require.Error(t, err)
	})
}

func TestNewFakeClient_MapsInitialized(t *testing.T) {
	fc := NewFakeClient()
	assert.NotNil(t, fc.ProtectedBranches)
	assert.NotNil(t, fc.ProtectedBranchRules)
	assert.NotNil(t, fc.PipelineSchedules)
	assert.NotNil(t, fc.PipelineTriggerTokens)
	assert.NotNil(t, fc.ProjectHooks)
}

func TestFakeClient_PipelineScheduleRoundTrip(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()

	id, err := fc.CreatePipelineSchedule(ctx, "org", "repo", "main", "nightly", "0 0 * * *", nil)
	require.NoError(t, err)
	assert.Equal(t, int64(1), id)

	schedules, err := fc.ListPipelineSchedules(ctx, "org", "repo")
	require.NoError(t, err)
	require.Len(t, schedules, 1)
	assert.Equal(t, "nightly", schedules[0].Description)
	assert.Equal(t, "main", schedules[0].Ref)
	assert.Equal(t, "0 0 * * *", schedules[0].Cron)
	assert.True(t, schedules[0].Active)

	err = fc.UpdatePipelineSchedule(ctx, "org", "repo", id, false)
	require.NoError(t, err)
	schedules, err = fc.ListPipelineSchedules(ctx, "org", "repo")
	require.NoError(t, err)
	require.Len(t, schedules, 1)
	assert.False(t, schedules[0].Active)
	assert.Equal(t, []int64{id}, fc.UpdatedScheduleIDs)

	err = fc.UpdatePipelineSchedule(ctx, "org", "repo", 999, true)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrNotFound)

	fc.Errors["UpdatePipelineSchedule"] = errors.New("api error")
	err = fc.UpdatePipelineSchedule(ctx, "org", "repo", id, true)
	require.Error(t, err)
	delete(fc.Errors, "UpdatePipelineSchedule")

	err = fc.DeletePipelineSchedule(ctx, "org", "repo", id)
	require.NoError(t, err)

	schedules, err = fc.ListPipelineSchedules(ctx, "org", "repo")
	require.NoError(t, err)
	assert.Empty(t, schedules)

	assert.Equal(t, []int64{id}, fc.DeletedScheduleIDs)
}

func TestFakeClient_CreatePipeline(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()

	p, err := fc.CreatePipeline(ctx, "org", "repo", "main", map[string]string{"STAGE": "triage"})
	require.NoError(t, err)
	assert.Equal(t, int64(1), p.ID)
	assert.Contains(t, p.WebURL, "pipelines/1")
	require.Len(t, fc.CreatedPipelines, 1)

	p2, err := fc.CreatePipeline(ctx, "org", "repo", "main", nil)
	require.NoError(t, err)
	assert.Equal(t, int64(2), p2.ID)
	require.Len(t, fc.CreatedPipelines, 2)
}

func TestFakeClient_CreatePipeline_Error(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()
	fc.Errors["CreatePipeline"] = fmt.Errorf("forbidden")

	p, err := fc.CreatePipeline(ctx, "org", "repo", "main", nil)
	require.Error(t, err)
	assert.Nil(t, p)
	assert.Empty(t, fc.CreatedPipelines)
}

func TestFakeClient_CreatePipelineWithInputs(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()

	p, err := fc.CreatePipelineWithInputs(ctx, "org", "repo", "main", map[string]PipelineInputValue{
		"STAGE": StringInput("triage"),
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), p.ID)
	assert.Contains(t, p.WebURL, "pipelines/1")
	require.Len(t, fc.PipelineInputsCalls, 1)
	assert.Equal(t, "org", fc.PipelineInputsCalls[0].Owner)
	assert.Equal(t, StringInput("triage"), fc.PipelineInputsCalls[0].Inputs["STAGE"])
	// CreatePipelineWithInputs must never populate the variables-based
	// call record — that would misrepresent the no-user-defined-variable
	// dispatch path this method exists for.
	assert.Empty(t, fc.PipelineCalls)

	p2, err := fc.CreatePipelineWithInputs(ctx, "org", "repo", "main", nil)
	require.NoError(t, err)
	assert.Equal(t, int64(2), p2.ID)
	require.Len(t, fc.PipelineInputsCalls, 2)
}

func TestFakeClient_CreatePipelineWithInputs_Error(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()
	fc.Errors["CreatePipelineWithInputs"] = fmt.Errorf("forbidden")

	p, err := fc.CreatePipelineWithInputs(ctx, "org", "repo", "main", nil)
	require.Error(t, err)
	assert.Nil(t, p)
	assert.Empty(t, fc.CreatedPipelines)
}

func TestFakeClient_PipelineTriggerTokenRoundTrip(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()

	tok, err := fc.CreatePipelineTriggerToken(ctx, "org", "repo", "fullsend-dispatcher")
	require.NoError(t, err)
	require.NotNil(t, tok)
	assert.Equal(t, int64(1), tok.ID)
	assert.Equal(t, "fullsend-dispatcher", tok.Description)
	assert.NotEmpty(t, tok.Token)

	listed, err := fc.ListPipelineTriggerTokens(ctx, "org", "repo")
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, tok.ID, listed[0].ID)
	assert.Empty(t, listed[0].Token, "list must not return the secret")

	err = fc.RevokePipelineTriggerToken(ctx, "org", "repo", tok.ID)
	require.NoError(t, err)
	listed, err = fc.ListPipelineTriggerTokens(ctx, "org", "repo")
	require.NoError(t, err)
	assert.Empty(t, listed)
	assert.Equal(t, []int64{tok.ID}, fc.RevokedTriggerTokenIDs)
}

func TestFakeClient_RevokePipelineTriggerToken_NotFound(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()

	err := fc.RevokePipelineTriggerToken(ctx, "org", "repo", 99)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestFakeClient_ProjectHookRoundTrip(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()

	hook := ProjectHook{
		URL:                   "https://gitlab.example.com/api/v4/projects/org%2F.fullsend/ref/main/trigger/pipeline",
		Name:                  "fullsend-dispatcher",
		Token:                 "webhook-secret",
		IssuesEvents:          true,
		MergeRequestsEvents:   true,
		NoteEvents:            true,
		EnableSSLVerification: true,
	}
	created, err := fc.CreateProjectHook(ctx, "org", "repo", hook)
	require.NoError(t, err)
	require.NotNil(t, created)
	assert.Equal(t, int64(1), created.ID)
	assert.Equal(t, hook.URL, created.URL)
	assert.Empty(t, created.Token, "GitLab never returns the webhook secret")
	require.Len(t, fc.CreatedProjectHooks, 1)
	assert.Equal(t, "webhook-secret", fc.CreatedProjectHooks[0].Token)

	listed, err := fc.ListProjectHooks(ctx, "org", "repo")
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, created.ID, listed[0].ID)
	assert.Empty(t, listed[0].Token, "list must not return the secret")
	assert.True(t, listed[0].IssuesEvents)

	updated, err := fc.UpdateProjectHook(ctx, "org", "repo", created.ID, ProjectHook{
		URL:          hook.URL,
		Token:        "rotated-secret",
		IssuesEvents: false,
		NoteEvents:   true,
	})
	require.NoError(t, err)
	assert.False(t, updated.IssuesEvents)
	assert.True(t, updated.NoteEvents)
	assert.Empty(t, updated.Token, "GitLab never returns the webhook secret")
	require.Len(t, fc.UpdatedProjectHooks, 1)
	assert.Equal(t, "rotated-secret", fc.UpdatedProjectHooks[0].Token,
		"the recorded update call must retain the token so tests can verify rotation")

	err = fc.DeleteProjectHook(ctx, "org", "repo", created.ID)
	require.NoError(t, err)
	listed, err = fc.ListProjectHooks(ctx, "org", "repo")
	require.NoError(t, err)
	assert.Empty(t, listed)
	assert.Equal(t, []int64{created.ID}, fc.DeletedProjectHookIDs)
}

func TestFakeClient_UpdateProjectHook_NotFound(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()

	_, err := fc.UpdateProjectHook(ctx, "org", "repo", 99, ProjectHook{})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestFakeClient_DeleteProjectHook_NotFound(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()

	err := fc.DeleteProjectHook(ctx, "org", "repo", 99)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestFakeClient_UpdateCIVariable_RecordsProtected(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()

	err := fc.UpdateCIVariable(ctx, "org", "repo", "KEY", "val", true)
	require.NoError(t, err)
	require.Len(t, fc.UpdatedVariables, 1)
	assert.True(t, fc.UpdatedVariables[0].Protected)
	assert.Equal(t, "KEY", fc.UpdatedVariables[0].Name)

	err = fc.UpdateCIVariable(ctx, "org", "repo", "KEY2", "val2", false)
	require.NoError(t, err)
	require.Len(t, fc.UpdatedVariables, 2)
	assert.False(t, fc.UpdatedVariables[1].Protected)
}

func TestFakeClient_IsProtectedBranch(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()
	fc.ProtectedBranches["org/repo/main"] = true

	protected, err := fc.IsProtectedBranch(ctx, "org", "repo", "main")
	require.NoError(t, err)
	assert.True(t, protected)

	protected, err = fc.IsProtectedBranch(ctx, "org", "repo", "dev")
	require.NoError(t, err)
	assert.False(t, protected)
}

func TestCloneProtectedBranchRule_Nil(t *testing.T) {
	assert.Nil(t, cloneProtectedBranchRule(nil))
}

func TestFakeClient_GetProtectedBranch(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()

	rule, err := fc.GetProtectedBranch(ctx, "org", "repo", "main")
	require.NoError(t, err)
	assert.Nil(t, rule)

	fc.ProtectedBranches["org/repo/main"] = true
	rule, err = fc.GetProtectedBranch(ctx, "org", "repo", "main")
	require.NoError(t, err)
	require.NotNil(t, rule)
	require.Len(t, rule.MergeAccessLevels, 1)
	assert.Equal(t, 30, rule.MergeAccessLevels[0].AccessLevel)

	fc.ProtectedBranchRules["org/repo/release"] = &ProtectedBranchRule{
		Name:              "release",
		MergeAccessLevels: []ProtectedBranchAccess{{AccessLevel: 40}},
	}
	rule, err = fc.GetProtectedBranch(ctx, "org", "repo", "release")
	require.NoError(t, err)
	require.NotNil(t, rule)
	assert.Equal(t, 40, rule.MergeAccessLevels[0].AccessLevel)
	rule.MergeAccessLevels[0].AccessLevel = 0
	rule2, err := fc.GetProtectedBranch(ctx, "org", "repo", "release")
	require.NoError(t, err)
	assert.Equal(t, 40, rule2.MergeAccessLevels[0].AccessLevel, "returned rule must be a copy")
}

func TestFakeClient_RevokeProtectedBranchMergeUserEntry(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()
	fc.ProtectedBranchRules["org/repo/main"] = &ProtectedBranchRule{
		Name:              "main",
		MergeAccessLevels: []ProtectedBranchAccess{{AccessLevel: 40}, {ID: 5, UserID: 99}},
	}
	require.NoError(t, fc.GrantProtectedBranchMergeUser(ctx, "org", "repo", "main", 7))
	rule, err := fc.GetProtectedBranch(ctx, "org", "repo", "main")
	require.NoError(t, err)
	require.Len(t, rule.MergeAccessLevels, 3)
	added := rule.MergeAccessLevels[2]
	assert.Equal(t, 7, added.UserID)
	assert.Positive(t, added.ID, "a granted entry carries its entry ID")

	// An entry for a different user is refused and left in place.
	err = fc.RevokeProtectedBranchMergeUserEntry(ctx, "org", "repo", "main", added.ID, 99)
	require.Error(t, err)
	rule, _ = fc.GetProtectedBranch(ctx, "org", "repo", "main")
	assert.Len(t, rule.MergeAccessLevels, 3)

	// Invalid identifiers are rejected.
	require.Error(t, fc.RevokeProtectedBranchMergeUserEntry(ctx, "org", "repo", "main", 0, 7))
	require.Error(t, fc.RevokeProtectedBranchMergeUserEntry(ctx, "org", "repo", "main", added.ID, 0))

	// Only the exact entry is removed; the other user's entry survives.
	require.NoError(t, fc.RevokeProtectedBranchMergeUserEntry(ctx, "org", "repo", "main", added.ID, 7))
	rule, _ = fc.GetProtectedBranch(ctx, "org", "repo", "main")
	assert.Equal(t, []ProtectedBranchAccess{{AccessLevel: 40}, {ID: 5, UserID: 99}}, rule.MergeAccessLevels)

	// Removing an entry that is already gone, or on an unknown rule, succeeds.
	require.NoError(t, fc.RevokeProtectedBranchMergeUserEntry(ctx, "org", "repo", "main", added.ID, 7))
	require.NoError(t, fc.RevokeProtectedBranchMergeUserEntry(ctx, "org", "repo", "other", 1, 7))

	fc.Errors["RevokeProtectedBranchMergeUserEntry"] = fmt.Errorf("denied")
	require.Error(t, fc.RevokeProtectedBranchMergeUserEntry(ctx, "org", "repo", "main", 5, 99))
	assert.Len(t, fc.RevokedProtectedBranchMergeEntries, 7, "every call is recorded")
}

func TestFakeClient_GrantProtectedBranchMergeUser(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()

	err := fc.GrantProtectedBranchMergeUser(ctx, "org", "repo", "main", 99)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not protected")

	fc.ProtectedBranchRules["org/repo/main"] = &ProtectedBranchRule{
		Name:              "main",
		MergeAccessLevels: []ProtectedBranchAccess{{AccessLevel: 40}},
	}
	err = fc.GrantProtectedBranchMergeUser(ctx, "org", "repo", "main", 99)
	require.NoError(t, err)
	require.Len(t, fc.GrantedProtectedBranchMergeUsers, 2)
	assert.Equal(t, 99, fc.GrantedProtectedBranchMergeUsers[1].UserID)

	rule, err := fc.GetProtectedBranch(ctx, "org", "repo", "main")
	require.NoError(t, err)
	require.Len(t, rule.MergeAccessLevels, 2)
	assert.Equal(t, 99, rule.MergeAccessLevels[1].UserID)

	protected, err := fc.IsProtectedBranch(ctx, "org", "repo", "main")
	require.NoError(t, err)
	assert.True(t, protected)

	err = fc.GrantProtectedBranchMergeUser(ctx, "org", "repo", "main", 99)
	require.NoError(t, err)

	err = fc.GrantProtectedBranchMergeUser(ctx, "org", "repo", "main", 0)
	require.Error(t, err)

	fc.Errors["GrantProtectedBranchMergeUser"] = fmt.Errorf("denied")
	err = fc.GrantProtectedBranchMergeUser(ctx, "org", "repo", "main", 7)
	require.Error(t, err)
	delete(fc.Errors, "GrantProtectedBranchMergeUser")

	fc.Errors["GetProtectedBranch"] = fmt.Errorf("lookup failed")
	_, err = fc.GetProtectedBranch(ctx, "org", "repo", "main")
	require.Error(t, err)
	delete(fc.Errors, "GetProtectedBranch")

	fc.ProtectedBranches["org/repo/dev"] = true
	err = fc.GrantProtectedBranchMergeUser(ctx, "org", "repo", "dev", 8)
	require.NoError(t, err)
	rule, err = fc.GetProtectedBranch(ctx, "org", "repo", "dev")
	require.NoError(t, err)
	require.NotNil(t, rule)
	found := false
	for _, l := range rule.MergeAccessLevels {
		if l.UserID == 8 {
			found = true
		}
	}
	assert.True(t, found)

	fc.ProtectedBranchRules["org/repo/push"] = &ProtectedBranchRule{
		Name:             "push",
		PushAccessLevels: []ProtectedBranchAccess{{UserID: 9}},
	}
	err = fc.GrantProtectedBranchMergeUser(ctx, "org", "repo", "push", 9)
	require.NoError(t, err)
}

func TestFakeClient_CreateProtectedCIVariable(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()

	err := fc.CreateProtectedCIVariable(ctx, "org", "repo", "SECRET_KEY", "secret-val")
	require.NoError(t, err)
	require.Len(t, fc.CreatedProtectedVars, 1)
	assert.Equal(t, "SECRET_KEY", fc.CreatedProtectedVars[0].Name)
	assert.Equal(t, "secret-val", fc.CreatedProtectedVars[0].Value)
	assert.True(t, fc.CreatedProtectedVars[0].Protected)
}

func TestFakeClient_CommitFiles_LocalPath(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "fullsend")
	content := []byte{0x7f, 0x45, 0x4c, 0x46, 0xff}
	require.NoError(t, os.WriteFile(path, content, 0o755))

	fc := NewFakeClient()
	changed, err := fc.CommitFiles(ctx, "org", "repo", "vendor", []TreeFile{
		{Path: "bin/fullsend", LocalPath: path, Mode: "100755"},
	})
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, content, fc.FileContents["org/repo/bin/fullsend"])
}

func TestFakeClient_CommitFiles_LocalPathMissing(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()
	_, err := fc.CommitFiles(ctx, "org", "repo", "vendor", []TreeFile{
		{Path: "bin/fullsend", LocalPath: filepath.Join(t.TempDir(), "missing"), Mode: "100755"},
	})
	require.Error(t, err)
}

func TestFakeClient_CommitFiles_LocalPathMissingIsAtomic(t *testing.T) {
	ctx := context.Background()
	missing := filepath.Join(t.TempDir(), "missing")
	files := []TreeFile{
		{Path: "update.txt", Content: []byte("new"), Mode: "100644"},
		{Path: "delete.txt", Delete: true},
		{Path: "bin/fullsend", LocalPath: missing, Mode: "100755"},
	}
	setup := func() *FakeClient {
		fc := NewFakeClient()
		fc.FileContents["org/repo/update.txt"] = []byte("old")
		fc.FileContents["org/repo/delete.txt"] = []byte("keep")
		return fc
	}
	assertUnchanged := func(t *testing.T, fc *FakeClient) {
		t.Helper()
		assert.Equal(t, []byte("old"), fc.FileContents["org/repo/update.txt"])
		assert.Equal(t, []byte("keep"), fc.FileContents["org/repo/delete.txt"])
		assert.NotContains(t, fc.FileContents, "org/repo/bin/fullsend")
		assert.Empty(t, fc.CommittedFiles)
		assert.Empty(t, fc.CommittedFilesToBranch)
	}

	t.Run("CommitFiles", func(t *testing.T) {
		fc := setup()
		_, err := fc.CommitFiles(ctx, "org", "repo", "msg", files)
		require.Error(t, err)
		assertUnchanged(t, fc)
	})
	t.Run("CommitFilesToBranch", func(t *testing.T) {
		fc := setup()
		_, err := fc.CommitFilesToBranch(ctx, "org", "repo", "branch", "msg", files)
		require.Error(t, err)
		assertUnchanged(t, fc)
	})
}

func TestFakeClient_CommitFilesErrSeq(t *testing.T) {
	ctx := context.Background()
	files := []TreeFile{{Path: "f.txt", Content: []byte("x"), Mode: "100644"}}

	t.Run("first call errors, second succeeds", func(t *testing.T) {
		fc := &FakeClient{
			CommitFilesErrSeq: []error{ErrNonFastForward},
		}
		_, err := fc.CommitFiles(ctx, "o", "r", "m", files)
		require.ErrorIs(t, err, ErrNonFastForward)

		changed, err := fc.CommitFiles(ctx, "o", "r", "m", files)
		require.NoError(t, err)
		assert.True(t, changed)
	})

	t.Run("nil entry means no error for that call", func(t *testing.T) {
		fc := &FakeClient{
			CommitFilesErrSeq: []error{nil, ErrNonFastForward},
		}
		changed, err := fc.CommitFiles(ctx, "o", "r", "m", files)
		require.NoError(t, err)
		assert.True(t, changed)

		_, err = fc.CommitFiles(ctx, "o", "r", "m", files)
		require.ErrorIs(t, err, ErrNonFastForward)
	})
}

func TestFakeClient_CreateReviewErrSeq(t *testing.T) {
	ctx := context.Background()

	t.Run("first call errors, second succeeds", func(t *testing.T) {
		fc := &FakeClient{
			CreateReviewErrSeq: []error{fmt.Errorf("422 unprocessable")},
		}
		err := fc.CreatePullRequestReview(ctx, "o", "r", 1, "APPROVE", "", "", nil)
		require.Error(t, err)
		assert.Empty(t, fc.CreatedReviews)

		err = fc.CreatePullRequestReview(ctx, "o", "r", 1, "APPROVE", "ok", "", nil)
		require.NoError(t, err)
		require.Len(t, fc.CreatedReviews, 1)
	})

	t.Run("nil entry means no error for that call", func(t *testing.T) {
		fc := &FakeClient{
			CreateReviewErrSeq: []error{nil, fmt.Errorf("fail")},
		}
		err := fc.CreatePullRequestReview(ctx, "o", "r", 1, "APPROVE", "", "", nil)
		require.NoError(t, err)
		require.Len(t, fc.CreatedReviews, 1)

		err = fc.CreatePullRequestReview(ctx, "o", "r", 1, "APPROVE", "", "", nil)
		require.Error(t, err)
	})
}

func TestFakeClient_GetRepo(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{
		Repos: []Repository{{Name: "repo", FullName: "org/repo"}},
	}

	repo, err := fc.GetRepo(ctx, "org", "repo")
	require.NoError(t, err)
	assert.Equal(t, "org/repo", repo.FullName)

	_, err = fc.GetRepo(ctx, "org", "missing")
	require.ErrorIs(t, err, ErrNotFound)
}

// Reads must return copies; callers mutating results must not change fake state.
func TestFakeClient_ReadsReturnCopies(t *testing.T) {
	ctx := context.Background()
	fc := newThreadSafetyFake()
	_, err := fc.CreateRepo(ctx, "o", "created", "d", false)
	require.NoError(t, err)

	for _, name := range []string{"r", "created"} {
		repo, err := fc.GetRepo(ctx, "o", name)
		require.NoError(t, err)
		repo.Private = true
		again, err := fc.GetRepo(ctx, "o", name)
		require.NoError(t, err)
		assert.False(t, again.Private, name)
	}

	comments, err := fc.ListIssueComments(ctx, "o", "r", 1)
	require.NoError(t, err)
	comments[0].Body = "changed"
	assert.Equal(t, "b", fc.IssueComments["o/r/1"][0].Body)

	reviews, err := fc.ListPullRequestReviews(ctx, "o", "r", 1)
	require.NoError(t, err)
	reviews[0].State = "DISMISSED"
	assert.Equal(t, "APPROVED", fc.PRReviews["o/r/1"][0].State)

	schedules, err := fc.ListPipelineSchedules(ctx, "o", "r")
	require.NoError(t, err)
	schedules[0].Active = true
	schedules[0].Variables["K"] = "changed"
	assert.False(t, fc.PipelineSchedules["o/r"][0].Active)
	assert.Equal(t, "v", fc.PipelineSchedules["o/r"][0].Variables["K"])

	none, err := fc.ListPipelineSchedules(ctx, "o", "missing")
	require.NoError(t, err)
	assert.Nil(t, none)

	fc.AuthenticatedUserIdentity = &UserIdentity{Name: "n", Email: "e"}
	fc.TokenScopes = []string{"repo"}
	fc.PRFiles = map[string][]string{"o/r/1": {"a.go"}}
	fc.PRCommits = map[string][]string{"o/r/1": {"sha"}}
	fc.PRFileDiffs = map[string][]PullRequestFileDiff{"o/r/1": {{Path: "a.go"}}}
	line, originalLine, startLine, originalStartLine, oldLine, newLine := 3, 4, 1, 2, 5, 6
	side, startSide, outdated := DiffSideRight, DiffSideLeft, true
	fc.PRReviewThreads = map[string]ReviewThreadPage{"o/r/1": {Threads: []ReviewThread{{
		ID: "t", Side: &side, Line: &line, StartSide: &startSide, StartLine: &startLine,
		OriginalLine: &originalLine, OriginalStartLine: &originalStartLine,
		OldLine: &oldLine, NewLine: &newLine, IsOutdated: &outdated,
		Comments: []ReviewThreadComment{{Author: "u"}},
	}}}}
	fc.Installations[0].Permissions = map[string]string{"contents": "read"}
	fc.FileContents["o/r/f"] = []byte("x")
	fc.FileContentsRef["o/r/f@main"] = []byte("x")
	fc.DirContents["o/r/d@main"] = []DirectoryEntry{{Path: "f"}}
	fc.PullRequests = map[string][]ChangeProposal{"o/r": {{Title: "pr"}}}
	fc.Workflows = map[string]*Workflow{"o/r/ci.yml": {Name: "ci"}}
	fc.Annotations = []Annotation{{Message: "m"}}

	identity, err := fc.GetAuthenticatedUserIdentity(ctx)
	require.NoError(t, err)
	identity.Name = "changed"
	assert.Equal(t, "n", fc.AuthenticatedUserIdentity.Name)

	scopes, err := fc.GetTokenScopes(ctx)
	require.NoError(t, err)
	scopes[0] = "changed"
	assert.Equal(t, "repo", fc.TokenScopes[0])

	latest, err := fc.GetLatestWorkflowRun(ctx, "o", "r", "ci.yml")
	require.NoError(t, err)
	latest.Status = "changed"
	run, err := fc.GetWorkflowRun(ctx, "o", "r", 1)
	require.NoError(t, err)
	run.Conclusion = "changed"
	assert.Equal(t, "completed", fc.WorkflowRuns["o/r/ci.yml"].Status)
	assert.Equal(t, "success", fc.WorkflowRuns["o/r/ci.yml"].Conclusion)

	issue, err := fc.GetIssue(ctx, "o", "r", 1)
	require.NoError(t, err)
	issues, err := fc.ListOpenIssues(ctx, "o", "r")
	require.NoError(t, err)
	filtered, err := fc.ListOpenIssues(ctx, "o", "r", "bug")
	require.NoError(t, err)
	issue.Labels[0] = "changed"
	issues[0].Labels[0] = "changed"
	filtered[0].Labels[0] = "changed"
	assert.Equal(t, "bug", fc.OpenIssues["o/r"][0].Labels[0])

	created, err := fc.CreateIssue(ctx, "o", "new", "t", "b", "bug")
	require.NoError(t, err)
	created.Labels[0] = "changed"
	assert.Equal(t, "bug", fc.OpenIssues["o/new"][0].Labels[0])

	files, err := fc.ListPullRequestFiles(ctx, "o", "r", 1)
	require.NoError(t, err)
	files[0] = "changed"
	assert.Equal(t, "a.go", fc.PRFiles["o/r/1"][0])

	commits, err := fc.ListPullRequestCommits(ctx, "o", "r", 1)
	require.NoError(t, err)
	commits[0] = "changed"
	assert.Equal(t, "sha", fc.PRCommits["o/r/1"][0])

	diffs, err := fc.ListPullRequestFileDiffs(ctx, "o", "r", 1)
	require.NoError(t, err)
	diffs[0].Path = "changed"
	assert.Equal(t, "a.go", fc.PRFileDiffs["o/r/1"][0].Path)

	threads, err := fc.ListPullRequestReviewThreads(ctx, "o", "r", 1)
	require.NoError(t, err)
	threads.Threads[0].ID = "changed"
	threads.Threads[0].Comments[0].Author = "changed"
	assert.Equal(t, "t", fc.PRReviewThreads["o/r/1"].Threads[0].ID)
	assert.Equal(t, "u", fc.PRReviewThreads["o/r/1"].Threads[0].Comments[0].Author)
	*threads.Threads[0].Side = DiffSideLeft
	*threads.Threads[0].Line = 0
	*threads.Threads[0].StartSide = DiffSideRight
	*threads.Threads[0].StartLine = 0
	*threads.Threads[0].OriginalLine = 0
	*threads.Threads[0].OriginalStartLine = 0
	*threads.Threads[0].OldLine = 0
	*threads.Threads[0].NewLine = 0
	*threads.Threads[0].IsOutdated = false
	assert.Equal(t, DiffSideRight, side)
	assert.Equal(t, 3, line)
	assert.Equal(t, DiffSideLeft, startSide)
	assert.Equal(t, 1, startLine)
	assert.Equal(t, 4, originalLine)
	assert.Equal(t, 2, originalStartLine)
	assert.Equal(t, 5, oldLine)
	assert.Equal(t, 6, newLine)
	assert.True(t, outdated)

	annotations, err := fc.GetWorkflowRunAnnotations(ctx, "o", "r", 1)
	require.NoError(t, err)
	annotations[0].Message = "changed"
	assert.Equal(t, "m", fc.Annotations[0].Message)

	installations, err := fc.ListOrgInstallations(ctx, "o")
	require.NoError(t, err)
	installations[0].AppSlug = "changed"
	installations[0].Permissions["contents"] = "write"
	assert.Equal(t, "app", fc.Installations[0].AppSlug)
	assert.Equal(t, "read", fc.Installations[0].Permissions["contents"])

	content, err := fc.GetFileContent(ctx, "o", "r", "f")
	require.NoError(t, err)
	content[0] = 'y'
	assert.Equal(t, "x", string(fc.FileContents["o/r/f"]))

	contentAtRef, err := fc.GetFileContentAtRef(ctx, "o", "r", "f", "main")
	require.NoError(t, err)
	contentAtRef[0] = 'y'
	assert.Equal(t, "x", string(fc.FileContentsRef["o/r/f@main"]))

	entries, err := fc.ListDirectoryContents(ctx, "o", "r", "d", "main", false)
	require.NoError(t, err)
	entries[0].Path = "changed"
	assert.Equal(t, "f", fc.DirContents["o/r/d@main"][0].Path)

	prs, err := fc.ListRepoPullRequests(ctx, "o", "r")
	require.NoError(t, err)
	prs[0].Title = "changed"
	assert.Equal(t, "pr", fc.PullRequests["o/r"][0].Title)

	workflow, err := fc.GetWorkflow(ctx, "o", "r", "ci.yml")
	require.NoError(t, err)
	workflow.Name = "changed"
	assert.Equal(t, "ci", fc.Workflows["o/r/ci.yml"].Name)
}

func TestFakeClient_UpdateRepoVisibility(t *testing.T) {
	ctx := context.Background()

	t.Run("updates repo in Repos", func(t *testing.T) {
		fc := &FakeClient{
			Repos: []Repository{{Name: "repo", FullName: "org/repo", Private: false}},
		}
		err := fc.UpdateRepoVisibility(ctx, "org", "repo", true)
		require.NoError(t, err)
		assert.True(t, fc.Repos[0].Private)

		err = fc.UpdateRepoVisibility(ctx, "org", "repo", false)
		require.NoError(t, err)
		assert.False(t, fc.Repos[0].Private)
	})

	t.Run("updates repo in CreatedRepos", func(t *testing.T) {
		fc := &FakeClient{}
		_, err := fc.CreateRepo(ctx, "org", "new-repo", "desc", true)
		require.NoError(t, err)
		assert.True(t, fc.CreatedRepos[0].Private)

		err = fc.UpdateRepoVisibility(ctx, "org", "new-repo", false)
		require.NoError(t, err)
		assert.False(t, fc.CreatedRepos[0].Private)
	})

	t.Run("keeps a seeded visibility level in step", func(t *testing.T) {
		fc := &FakeClient{
			Repos: []Repository{
				{Name: "repo", FullName: "org/repo", Private: true, Visibility: "internal"},
				{Name: "plain", FullName: "org/plain", Private: true},
			},
		}
		require.NoError(t, fc.UpdateRepoVisibility(ctx, "org", "repo", false))
		assert.Equal(t, "public", fc.Repos[0].Visibility)
		require.NoError(t, fc.UpdateRepoVisibility(ctx, "org", "repo", true))
		assert.Equal(t, "private", fc.Repos[0].Visibility)

		// A repository seeded without a level keeps none.
		require.NoError(t, fc.UpdateRepoVisibility(ctx, "org", "plain", false))
		assert.Empty(t, fc.Repos[1].Visibility)
	})

	t.Run("returns ErrNotFound for missing repo", func(t *testing.T) {
		fc := &FakeClient{}
		err := fc.UpdateRepoVisibility(ctx, "org", "missing", true)
		require.Error(t, err)
		assert.True(t, IsNotFound(err))
	})

	t.Run("returns injected error", func(t *testing.T) {
		fc := &FakeClient{
			Repos:  []Repository{{Name: "repo", FullName: "org/repo"}},
			Errors: map[string]error{"UpdateRepoVisibility": errors.New("forbidden")},
		}
		err := fc.UpdateRepoVisibility(ctx, "org", "repo", true)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "forbidden")
	})
}

func TestFakeClient_PipelineVariablesMinimumOverrideRole(t *testing.T) {
	ctx := context.Background()

	t.Run("round-trips a set value through a subsequent get", func(t *testing.T) {
		fc := NewFakeClient()
		err := fc.SetPipelineVariablesMinimumOverrideRole(ctx, "org", "repo", PipelineVarOverrideOwner)
		require.NoError(t, err)

		got, err := fc.GetPipelineVariablesMinimumOverrideRole(ctx, "org", "repo")
		require.NoError(t, err)
		assert.Equal(t, PipelineVarOverrideOwner, got)
	})

	t.Run("get on unset project returns empty string", func(t *testing.T) {
		fc := NewFakeClient()
		got, err := fc.GetPipelineVariablesMinimumOverrideRole(ctx, "org", "missing")
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("returns injected get error", func(t *testing.T) {
		fc := &FakeClient{
			Errors: map[string]error{"GetPipelineVariablesMinimumOverrideRole": errors.New("forbidden")},
		}
		_, err := fc.GetPipelineVariablesMinimumOverrideRole(ctx, "org", "repo")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "forbidden")
	})

	t.Run("returns injected set error", func(t *testing.T) {
		fc := &FakeClient{
			Errors: map[string]error{"SetPipelineVariablesMinimumOverrideRole": errors.New("forbidden")},
		}
		err := fc.SetPipelineVariablesMinimumOverrideRole(ctx, "org", "repo", PipelineVarOverrideOwner)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "forbidden")
	})

	t.Run("rejects an unknown role and does not store it", func(t *testing.T) {
		fc := NewFakeClient()
		err := fc.SetPipelineVariablesMinimumOverrideRole(ctx, "org", "repo", "admin")
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrInvalidPipelineVarOverrideRole)

		got, err := fc.GetPipelineVariablesMinimumOverrideRole(ctx, "org", "repo")
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("PipelineVarOverrideRoles is initialised by NewFakeClient", func(t *testing.T) {
		fc := NewFakeClient()
		// Mirrors the direct-assignment seeding convention used by sibling
		// maps (e.g. ProtectedBranches) elsewhere in this file; would panic
		// on a nil map.
		fc.PipelineVarOverrideRoles["org/repo"] = PipelineVarOverrideOwner
		assert.Equal(t, PipelineVarOverrideOwner, fc.PipelineVarOverrideRoles["org/repo"])
	})
}

func TestFakeClient_GetOrgPlan(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{}

	plan, err := fc.GetOrgPlan(ctx, "org")
	require.NoError(t, err)
	assert.Equal(t, "free", plan)

	fc.OrgPlan = "enterprise"
	plan, err = fc.GetOrgPlan(ctx, "org")
	require.NoError(t, err)
	assert.Equal(t, "enterprise", plan)
}

func TestFakeClient_ListWorkflowRuns(t *testing.T) {
	ctx := context.Background()
	run := WorkflowRun{ID: 42, Status: "completed", Conclusion: "success"}
	fc := &FakeClient{
		WorkflowRuns: map[string]*WorkflowRun{
			"org/repo/ci.yml": &run,
		},
	}

	runs, err := fc.ListWorkflowRuns(ctx, "org", "repo", "ci.yml")
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, 42, runs[0].ID)

	runs, err = fc.ListWorkflowRuns(ctx, "org", "repo", "missing.yml")
	require.NoError(t, err)
	assert.Nil(t, runs)
}

func TestFakeClient_DispatchWorkflow(t *testing.T) {
	ctx := context.Background()
	fc := &FakeClient{}
	require.NoError(t, fc.DispatchWorkflow(ctx, "org", "repo", "ci.yml", "main", map[string]string{"k": "v"}))
}

func TestIsTreeTruncated(t *testing.T) {
	assert.True(t, IsTreeTruncated(ErrTreeTruncated))
	assert.True(t, IsTreeTruncated(errors.Join(errors.New("wrapper"), ErrTreeTruncated)))
	assert.False(t, IsTreeTruncated(errors.New("some other error")))
	assert.False(t, IsTreeTruncated(nil))
}

func TestFakeClient_ListRepositoryFiles(t *testing.T) {
	ctx := context.Background()

	t.Run("returns files matching owner/repo prefix", func(t *testing.T) {
		fc := &FakeClient{
			FileContents: map[string][]byte{
				"org/repo/file1.go": []byte("a"),
				"org/repo/dir/f2":   []byte("b"),
				"org/other/nope":    []byte("c"),
			},
		}
		paths, err := fc.ListRepositoryFiles(ctx, "org", "repo")
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"file1.go", "dir/f2"}, paths)
	})

	t.Run("returns nil for empty repo", func(t *testing.T) {
		fc := &FakeClient{FileContents: map[string][]byte{}}
		paths, err := fc.ListRepositoryFiles(ctx, "org", "repo")
		require.NoError(t, err)
		assert.Empty(t, paths)
	})

	t.Run("returns injected error", func(t *testing.T) {
		fc := &FakeClient{
			Errors: map[string]error{
				"ListRepositoryFiles": ErrTreeTruncated,
			},
		}
		_, err := fc.ListRepositoryFiles(ctx, "org", "repo")
		require.ErrorIs(t, err, ErrTreeTruncated)
	})
}

func TestFakeClient_CloseChangeProposal(t *testing.T) {
	fc := NewFakeClient()
	err := fc.CloseChangeProposal(context.Background(), "owner", "repo", 42)
	require.NoError(t, err)
	assert.Equal(t, []int{42}, fc.ClosedProposals)

	err = fc.CloseChangeProposal(context.Background(), "owner", "repo", 99)
	require.NoError(t, err)
	assert.Equal(t, []int{42, 99}, fc.ClosedProposals)
}

func TestFakeClient_CloseChangeProposal_Error(t *testing.T) {
	fc := NewFakeClient()
	fc.Errors = map[string]error{
		"CloseChangeProposal": fmt.Errorf("forbidden"),
	}
	err := fc.CloseChangeProposal(context.Background(), "owner", "repo", 1)
	assert.ErrorContains(t, err, "forbidden")
	assert.Empty(t, fc.ClosedProposals)
}

func TestFakeClient_ListRepositoryFiles_ConcurrentSafe(t *testing.T) {
	fc := &FakeClient{
		FileContents: map[string][]byte{
			"org/repo/a": []byte("a"),
			"org/repo/b": []byte("b"),
		},
	}

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := fc.ListRepositoryFiles(context.Background(), "org", "repo")
			assert.NoError(t, err)
		}()
	}
	wg.Wait()
}

func TestFakeClient_ForceCommitFileToBranch(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()

	t.Run("create-on-first-write", func(t *testing.T) {
		_, err := fc.GetBranchRef(ctx, "owner", "repo", "fullsend-poll-state-slash")
		require.ErrorIs(t, err, ErrNotFound)

		err = fc.ForceCommitFileToBranch(ctx, "owner", "repo", "fullsend-poll-state-slash", "state.json", "init", []byte(`{"v":1}`))
		require.NoError(t, err)

		sha, err := fc.GetBranchRef(ctx, "owner", "repo", "fullsend-poll-state-slash")
		require.NoError(t, err)
		assert.NotEmpty(t, sha)

		content, err := fc.GetFileContentAtRef(ctx, "owner", "repo", "state.json", "fullsend-poll-state-slash")
		require.NoError(t, err)
		assert.Equal(t, `{"v":1}`, string(content))

		require.Len(t, fc.ForceCommittedFiles, 1)
		rec := fc.ForceCommittedFiles[0]
		assert.True(t, rec.Force)
		assert.Equal(t, ForceCommitFixedBaseSHA, rec.StartSHA)
		assert.Equal(t, "init [skip ci]", rec.Message)
		assert.Equal(t, 1, fc.ForceReachableCommits["owner/repo/fullsend-poll-state-slash"])
	})

	t.Run("last-write-wins and prune to one commit", func(t *testing.T) {
		fc := NewFakeClient()
		for i := 1; i <= 5; i++ {
			body := []byte(fmt.Sprintf("v%d", i))
			err := fc.ForceCommitFileToBranch(ctx, "o", "r", "state", "state.json", fmt.Sprintf("w%d", i), body)
			require.NoError(t, err)
		}
		assert.Equal(t, 1, fc.ForceReachableCommits["o/r/state"])
		content, err := fc.GetFileContentAtRef(ctx, "o", "r", "state.json", "state")
		require.NoError(t, err)
		assert.Equal(t, "v5", string(content))
		require.Len(t, fc.ForceCommittedFiles, 5)
		for _, rec := range fc.ForceCommittedFiles {
			assert.Equal(t, ForceCommitFixedBaseSHA, rec.StartSHA)
			assert.True(t, rec.Force)
		}
	})

	t.Run("per-branch files do not clobber", func(t *testing.T) {
		fc := NewFakeClient()
		require.NoError(t, fc.ForceCommitFileToBranch(ctx, "o", "r", "slash", "state.json", "s", []byte("fast")))
		require.NoError(t, fc.ForceCommitFileToBranch(ctx, "o", "r", "events", "state.json", "e", []byte("full")))

		fast, err := fc.GetFileContentAtRef(ctx, "o", "r", "state.json", "slash")
		require.NoError(t, err)
		full, err := fc.GetFileContentAtRef(ctx, "o", "r", "state.json", "events")
		require.NoError(t, err)
		assert.Equal(t, "fast", string(fast))
		assert.Equal(t, "full", string(full))
		assert.Equal(t, 1, fc.ForceReachableCommits["o/r/slash"])
		assert.Equal(t, 1, fc.ForceReachableCommits["o/r/events"])
	})

	t.Run("re-root drops sibling files on the same branch", func(t *testing.T) {
		fc := NewFakeClient()
		require.NoError(t, fc.ForceCommitFileToBranch(ctx, "o", "r", "b", "a.json", "a", []byte("A")))
		require.NoError(t, fc.ForceCommitFileToBranch(ctx, "o", "r", "b", "b.json", "b", []byte("B")))

		_, err := fc.GetFileContentAtRef(ctx, "o", "r", "a.json", "b")
		require.ErrorIs(t, err, ErrNotFound)
		got, err := fc.GetFileContentAtRef(ctx, "o", "r", "b.json", "b")
		require.NoError(t, err)
		assert.Equal(t, "B", string(got))
	})

	t.Run("idempotent write of unchanged content still prunes", func(t *testing.T) {
		fc := NewFakeClient()
		body := []byte("same")
		require.NoError(t, fc.ForceCommitFileToBranch(ctx, "o", "r", "b", "f", "m", body))
		require.NoError(t, fc.ForceCommitFileToBranch(ctx, "o", "r", "b", "f", "m", body))
		assert.Equal(t, 1, fc.ForceReachableCommits["o/r/b"])
		got, err := fc.GetFileContentAtRef(ctx, "o", "r", "f", "b")
		require.NoError(t, err)
		assert.Equal(t, "same", string(got))
	})

	t.Run("required args", func(t *testing.T) {
		fc := NewFakeClient()
		err := fc.ForceCommitFileToBranch(ctx, "o", "r", "", "f", "m", []byte("x"))
		require.Error(t, err)
		err = fc.ForceCommitFileToBranch(ctx, "o", "r", "b", "", "m", []byte("x"))
		require.Error(t, err)
		assert.Empty(t, fc.ForceCommittedFiles)
	})

	t.Run("skip ci already present", func(t *testing.T) {
		fc := NewFakeClient()
		require.NoError(t, fc.ForceCommitFileToBranch(ctx, "o", "r", "b", "f", "msg [skip ci]", []byte("x")))
		require.Len(t, fc.ForceCommittedFiles, 1)
		assert.Equal(t, "msg [skip ci]", fc.ForceCommittedFiles[0].Message)
	})

	t.Run("empty message becomes skip ci", func(t *testing.T) {
		fc := &FakeClient{}
		require.NoError(t, fc.ForceCommitFileToBranch(ctx, "o", "r", "b", "f", "", []byte("x")))
		require.Len(t, fc.ForceCommittedFiles, 1)
		assert.Equal(t, "[skip ci]", fc.ForceCommittedFiles[0].Message)
		assert.Equal(t, 1, fc.ForceReachableCommits["o/r/b"])
	})
}

func TestFakeClient_ForceCommitFileToBranch_ConcurrentLastWriteWins(t *testing.T) {
	ctx := context.Background()
	fc := NewFakeClient()

	const goroutines = 12
	var wg sync.WaitGroup
	for i := range goroutines {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_ = fc.ForceCommitFileToBranch(ctx, "o", "r", "state", "state.json", "w", []byte(fmt.Sprintf("v%d", n)))
		}(i)
	}
	wg.Wait()

	assert.Equal(t, 1, fc.ForceReachableCommits["o/r/state"])
	content, err := fc.GetFileContentAtRef(ctx, "o", "r", "state.json", "state")
	require.NoError(t, err)
	assert.NotEmpty(t, content)
	sha, err := fc.GetBranchRef(ctx, "o", "r", "state")
	require.NoError(t, err)
	assert.NotEmpty(t, sha)
}

func TestFakeClient_GetRepoVariableInfo(t *testing.T) {
	f := NewFakeClient()
	ctx := context.Background()
	f.VariableFileTypes["acme/api/IDENTIFIER"] = true
	f.VariableMasked["acme/api/IDENTIFIER"] = true
	v, exists, err := f.GetRepoVariableInfo(ctx, "acme", "api", "IDENTIFIER")
	require.NoError(t, err)
	assert.False(t, exists)
	assert.Equal(t, RepoVariable{}, v)
	f.VariableValues["acme/api/IDENTIFIER"] = "contents"
	f.VariableFileTypes["acme/api/IDENTIFIER"] = true
	f.VariableMasked["acme/api/IDENTIFIER"] = true
	v, exists, err = f.GetRepoVariableInfo(ctx, "acme", "api", "IDENTIFIER")
	require.NoError(t, err)
	assert.True(t, exists)
	assert.Equal(t, RepoVariable{Value: "contents", FileType: true, Masked: true}, v)
	f.Errors["GetRepoVariableInfo"] = errors.New("read failed")
	v, exists, err = f.GetRepoVariableInfo(ctx, "acme", "api", "IDENTIFIER")
	require.ErrorContains(t, err, "read failed")
	assert.False(t, exists)
	assert.Equal(t, RepoVariable{}, v)
}

func TestFakeClient_VariableFileTypeLifecycle(t *testing.T) {
	for _, remove := range []bool{false, true} {
		t.Run(fmt.Sprintf("deleteBeforeRewrite=%t", remove), func(t *testing.T) {
			f := NewFakeClient()
			ctx := context.Background()
			variablePath := "acme/api/IDENTIFIER"
			f.VariableValues[variablePath] = "old contents"
			f.VariableFileTypes[variablePath] = true
			f.VariableMasked[variablePath] = true
			if remove {
				require.NoError(t, f.DeleteRepoVariable(ctx, "acme", "api", "IDENTIFIER"))
				assert.NotContains(t, f.VariableFileTypes, variablePath)
				assert.NotContains(t, f.VariableMasked, variablePath)
				_, exists, err := f.GetRepoVariableInfo(ctx, "acme", "api", "IDENTIFIER")
				require.NoError(t, err)
				assert.False(t, exists)
			}
			require.NoError(t, f.CreateOrUpdateRepoVariable(ctx, "acme", "api", "IDENTIFIER", "new value"))
			value, exists, err := f.GetRepoVariableInfo(ctx, "acme", "api", "IDENTIFIER")
			require.NoError(t, err)
			assert.True(t, exists)
			assert.Equal(t, RepoVariable{Value: "new value"}, value)
		})
	}
}

func TestFakeClient_ProjectLease(t *testing.T) {
	ctx := context.Background()
	f := NewFakeClient()

	ok, err := f.AcquireProjectLease(ctx, "o", "r", "L", "a")
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = f.AcquireProjectLease(ctx, "o", "r", "L", "b")
	require.NoError(t, err)
	assert.False(t, ok, "a held lease cannot be taken again")

	require.NoError(t, f.ReleaseProjectLease(ctx, "o", "r", "L", "b"))
	ok, _ = f.AcquireProjectLease(ctx, "o", "r", "L", "b")
	assert.False(t, ok, "another holder's release leaves the lease in place")

	require.NoError(t, f.ReleaseProjectLease(ctx, "o", "r", "L", "a"))
	ok, _ = f.AcquireProjectLease(ctx, "o", "r", "L", "b")
	assert.True(t, ok)

	f.Errors["AcquireProjectLease"] = errors.New("boom")
	_, err = f.AcquireProjectLease(ctx, "o", "r", "M", "a")
	require.Error(t, err)
	f.Errors["ReleaseProjectLease"] = errors.New("boom")
	require.Error(t, f.ReleaseProjectLease(ctx, "o", "r", "L", "b"))
}

func TestFakeClient_E2EAuthorizationFixtures(t *testing.T) {
	ctx := context.Background()
	f := NewFakeClient()
	f.PullRequestAuthContexts = map[string]PullRequestAuthorizationContext{
		"o/r/1": {AuthorLogin: "author", UpdatedAt: "2026-01-01T00:00:00Z", Labels: []string{"ok-to-test"}},
	}
	f.IssueLabelEvents = map[string][]IssueLabelEvent{
		"o/r/1": {{LabelName: "ok-to-test", ActorLogin: "alice", CreatedAt: "2026-01-02T00:00:00Z"}},
	}

	ctxOut, err := f.GetPullRequestAuthorizationContext(ctx, "o", "r", 1)
	require.NoError(t, err)
	require.Equal(t, "author", ctxOut.AuthorLogin)

	events, err := f.ListIssueLabelEvents(ctx, "o", "r", 1)
	require.NoError(t, err)
	require.Len(t, events, 1)

	_, err = f.GetPullRequestAuthorizationContext(ctx, "o", "r", 99)
	require.ErrorIs(t, err, ErrNotFound)

	events, err = f.ListIssueLabelEvents(ctx, "o", "r", 99)
	require.NoError(t, err)
	require.Nil(t, events)
}

func TestFakeClient_ListCommentMinimizedStates(t *testing.T) {
	ctx := context.Background()
	f := NewFakeClient()
	f.IssueComments = map[string][]IssueComment{
		"o/r/1": {{ID: 1, NodeID: "IC_1"}, {ID: 2, NodeID: "IC_2"}},
		"o/r/2": {{ID: 3, NodeID: "IC_3"}},
	}
	require.NoError(t, f.MinimizeComment(ctx, "IC_1", "OUTDATED"))
	require.NoError(t, f.MinimizeComment(ctx, "IC_3", "OUTDATED"))

	states, err := f.ListCommentMinimizedStates(ctx, "o", "r", 1)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"IC_1": true, "IC_2": false}, states,
		"only the thread's own comments are listed")

	states, err = f.ListCommentMinimizedStates(ctx, "o", "r", 99)
	require.NoError(t, err)
	assert.Empty(t, states)
}

func TestFakeClient_CreateIssueCommentIDExceedsExisting(t *testing.T) {
	ctx := context.Background()
	f := NewFakeClient()
	f.IssueComments = map[string][]IssueComment{"o/r/1": {{ID: 100}}, "o/r/2": {{ID: 205}}}

	c, err := f.CreateIssueComment(ctx, "o", "r", 1, "new")
	require.NoError(t, err)
	assert.Equal(t, 206, c.ID, "a new comment is newer than every seeded one")
	c, err = f.CreateIssueComment(ctx, "o", "r", 3, "next")
	require.NoError(t, err)
	assert.Equal(t, 207, c.ID)
}

func TestFakeClient_ListBranchRulesetsReturnsCopies(t *testing.T) {
	fc := NewFakeClient()
	fc.BranchRulesets["o/r/main"] = []BranchRuleset{{ID: 1, PullRequest: &PullRequestRule{RequireCodeOwnerReview: true}}}

	got, err := fc.ListBranchRulesets(context.Background(), "o", "r", "main")
	if err != nil {
		t.Fatal(err)
	}
	got[0].ID = 2
	got[0].PullRequest.RequireCodeOwnerReview = false
	stored := fc.BranchRulesets["o/r/main"][0]
	if stored.ID != 1 || !stored.PullRequest.RequireCodeOwnerReview {
		t.Errorf("ListBranchRulesets returned the fake's own storage: %+v", stored)
	}
}
