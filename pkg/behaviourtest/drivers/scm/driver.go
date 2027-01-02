package scm

import (
	"context"
	"fmt"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// Driver abstracts SCM operations for behaviour tests.
//
// Concurrency: the github.Driver and gitlab.Driver implementations are
// immutable wrappers around forge.Client (which is itself safe for
// concurrent use) and hold no unsynchronized mutable fields. Sharing a
// single Driver across goroutines via World.Clone is safe by design for
// GODOG_CONCURRENCY>1. TestConcurrentAccess in packages github and
// gitlab exercises the real driver under -race with a FakeClient.
//
// If a future implementation adds mutable state (caches, counters,
// buffers), it must synchronize access or be deep-copied per scenario
// in World.Clone.
type Driver interface {
	CreateIssue(ctx context.Context, owner, repo, title, body string, labels ...string) (*forge.Issue, error)
	AddIssueLabels(ctx context.Context, owner, repo string, number int, labels ...string) error
	// EnsureLabel creates a repository label, returning nil when it
	// already exists. It fires no issue event, so no workflow run starts.
	EnsureLabel(ctx context.Context, owner, repo, name string) error
	AddComment(ctx context.Context, owner, repo string, number int, body string) (*forge.IssueComment, error)
	GetIssue(ctx context.Context, owner, repo string, number int) (*forge.Issue, error)
	// ListOpenIssues returns the repository's open issues (pull requests
	// excluded), filtered to those carrying every given label.
	ListOpenIssues(ctx context.Context, owner, repo string, labels ...string) ([]forge.Issue, error)
	GetFileContent(ctx context.Context, owner, repo, path string) ([]byte, error)
	// GetFileContentAtRef retrieves the content of a file at a specific
	// ref (commit SHA, branch, or tag), rather than GetFileContent's
	// implicit default-branch/HEAD read.
	GetFileContentAtRef(ctx context.Context, owner, repo, path, ref string) ([]byte, error)
	CommitFile(ctx context.Context, owner, repo, path, message string, content []byte) error
	CreateBranch(ctx context.Context, owner, repo, branch string) error
	// DeleteBranch deletes a branch from a repository. Returns
	// forge.ErrNotFound if the branch does not exist.
	DeleteBranch(ctx context.Context, owner, repo, branch string) error
	CommitFileToBranch(ctx context.Context, owner, repo, branch, path, message string, content []byte) error
	CreateChangeProposal(ctx context.Context, owner, repo, title, body, head, base string) (*forge.ChangeProposal, error)
	SubmitPullRequestReview(ctx context.Context, owner, repo string, number int, event string) error
	CloseIssue(ctx context.Context, owner, repo string, number int) error
	// ListOpenChangeProposals returns the repository's open pull
	// requests, including each proposal's head branch.
	ListOpenChangeProposals(ctx context.Context, owner, repo string) ([]forge.ChangeProposal, error)
	// ListComments returns the comments on an issue or pull request.
	ListComments(ctx context.Context, owner, repo string, number int) ([]forge.IssueComment, error)
	// ListIssueReactions returns the emoji reactions on an issue or
	// pull request. Used by reaction notification assertions.
	ListIssueReactions(ctx context.Context, owner, repo string, number int) ([]forge.Reaction, error)

	// CreateRepo creates a new repository in the given org. It is
	// idempotent — if a repo with the given name already exists,
	// it returns without error.
	CreateRepo(ctx context.Context, org, name, description string) error
	// EnsureRepoPublic verifies that a repository is public and
	// attempts to update its visibility if the org forced it private.
	// Returns an error if the repo cannot be made public.
	EnsureRepoPublic(ctx context.Context, owner, repo string) error
	// GetDefaultBranch returns the name of a repository's default branch.
	GetDefaultBranch(ctx context.Context, owner, repo string) (string, error)
	// GetBranchRef returns the HEAD commit SHA for the named branch.
	// Returns an error if the branch ref does not exist (e.g. the
	// fork's Git data has not been replicated yet).
	GetBranchRef(ctx context.Context, owner, repo, branch string) (string, error)
	// DeleteRepo deletes a repository. Returns forge.ErrNotFound
	// if the repository does not exist.
	DeleteRepo(ctx context.Context, owner, repo string) error

	// CreateFork creates a fork of owner/repo within the same
	// organization as the source repository, using the given
	// forkName. It returns the actual repo name of the created
	// fork. The call is idempotent — if a fork with the given
	// name already exists, it returns without error.
	CreateFork(ctx context.Context, owner, repo, forkName string) (forkRepo string, err error)

	// CreateUserFork creates a fork of owner/repo in the authenticated
	// user's own account (GitHub user / GitLab personal namespace), as
	// an outside contributor would. The forge picks the fork's name; it
	// returns the fork's actual owner and repo name. The call is
	// idempotent — if the user already has a fork of owner/repo, it
	// returns that fork.
	CreateUserFork(ctx context.Context, owner, repo string) (forkOwner, forkRepo string, err error)

	// CommitFileToFork commits a file to a branch on a fork repository.
	// Analogous to CommitFileToBranch but targets the fork.
	CommitFileToFork(ctx context.Context, forkOwner, forkRepo, branch, path, message string, content []byte) error

	// CreateForkChangeProposal opens a cross-fork pull request from
	// forkOwner/forkRepo:head into baseOwner/baseRepo's base branch.
	// The forkRepo parameter is required to disambiguate same-owner forks
	// (where forkOwner == baseOwner) from branches on the base repo.
	CreateForkChangeProposal(ctx context.Context, baseOwner, baseRepo, title, body, forkOwner, forkRepo, head, base string) (*forge.ChangeProposal, error)

	// ListPullRequestReviews returns the formal reviews submitted on a
	// change proposal (pull request / merge request).
	ListPullRequestReviews(ctx context.Context, owner, repo string, number int) ([]forge.PullRequestReview, error)

	// ListPullRequestCommits returns the commit SHAs on a change
	// proposal, oldest first. The result is the proposal's current commit
	// list, so a force-push or rebase of the head branch can replace it;
	// it makes no promise about the commits the proposal was opened with.
	ListPullRequestCommits(ctx context.Context, owner, repo string, number int) ([]string, error)
}

// PullRequestHeadSHAReader is an optional extension of Driver that reads a
// change proposal's current head commit SHA. It is separate so external
// Driver implementations keep compiling.
type PullRequestHeadSHAReader interface {
	GetPullRequestHeadSHA(ctx context.Context, owner, repo string, number int) (string, error)
}

// CommentMinimizedReader is an optional extension of Driver that reads
// which comments on an issue or change proposal are minimized, folded
// out of view on the forge, keyed by forge.IssueComment.NodeID. It is
// separate so external Driver implementations keep compiling, and only
// forges that can minimize a comment implement it.
type CommentMinimizedReader interface {
	ListCommentMinimizedStates(ctx context.Context, owner, repo string, number int) (map[string]bool, error)
}

// FilesCommitter is an optional extension of Driver that commits several
// files to the default branch in one commit. It is separate so external
// Driver implementations keep compiling; use CommitFiles to call it.
type FilesCommitter interface {
	CommitFiles(ctx context.Context, owner, repo, message string, files []forge.TreeFile) error
}

// CommitFiles commits files in one commit when d can, and one by one, in
// order, otherwise. On GitHub each commit costs four core API reads whatever
// its size, so a scenario's setup files should share one. CommitFile writes
// plain content only, so a driver that needs it refuses any other file before
// it commits the first. When a path is listed twice, the last file wins on
// every driver, as if each file were its own commit.
func CommitFiles(ctx context.Context, d Driver, owner, repo, message string, files []forge.TreeFile) error {
	files = lastPerPath(files)
	if fc, ok := d.(FilesCommitter); ok {
		return fc.CommitFiles(ctx, owner, repo, message, files)
	}
	for _, f := range files {
		if f.LocalPath != "" || f.Delete || (f.Mode != "" && f.Mode != "100644") {
			return fmt.Errorf("%s: %T cannot commit a file from disk, a deletion or a file mode", f.Path, d)
		}
	}
	for _, f := range files {
		if err := d.CommitFile(ctx, owner, repo, f.Path, message, f.Content); err != nil {
			return fmt.Errorf("%s: %w", f.Path, err)
		}
	}
	return nil
}

// lastPerPath keeps only the last file for each path. The GitHub client would
// send both in one mutation, and the GitLab client would keep the first.
func lastPerPath(files []forge.TreeFile) []forge.TreeFile {
	last := make(map[string]int, len(files))
	for i, f := range files {
		last[f.Path] = i
	}
	kept := make([]forge.TreeFile, 0, len(last))
	for i, f := range files {
		if last[f.Path] == i {
			kept = append(kept, f)
		}
	}
	return kept
}
