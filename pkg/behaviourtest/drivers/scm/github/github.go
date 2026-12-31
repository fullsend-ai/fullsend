package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/scm"
)

// repoVisibleAttempts and repoVisibleDelay bound the wait for a
// just-created repo to become readable (see getNewRepo). With doubling
// backoff, 5 attempts cover about 1+2+4+8 = 15s. repoVisibleDelay is a
// variable so tests can set it to zero.
const repoVisibleAttempts = 5

var repoVisibleDelay = time.Second

// itemVisibleAttempts and itemVisibleDelay bound the wait for an issue
// or pull request the scenario has just created to become visible to
// the acting token (see waitItemVisible). With doubling backoff, 5
// attempts cover about 1+2+4+8 = 15s. itemVisibleDelay is a variable
// so tests can set it to zero.
const itemVisibleAttempts = 5

var itemVisibleDelay = time.Second

// itemNotVisibleReason is the behaviourfail reason waitItemVisible
// marks an exhausted wait with: the step's prerequisite never became
// visible, an environment condition rather than a product failure.
const itemNotVisibleReason = "prerequisite: issue or pull request never visible"

// Driver implements scm.Driver using forge.Client.
type Driver struct {
	Client forge.Client
}

func New(client forge.Client) scm.Driver {
	return &Driver{Client: client}
}

func (d *Driver) CreateIssue(ctx context.Context, owner, repo, title, body string, labels ...string) (*forge.Issue, error) {
	return d.Client.CreateIssue(ctx, owner, repo, title, body, labels...)
}

// AddIssueLabels adds labels to an issue or pull request. Steps call it
// right after the scenario created the target, and GitHub can answer
// 422 "Could not resolve to a node" until the new item is visible
// (#10817), so that error alone is retried (see waitItemVisible). Any
// other error, such as an invalid label, is returned at once.
func (d *Driver) AddIssueLabels(ctx context.Context, owner, repo string, number int, labels ...string) error {
	what := fmt.Sprintf("issue or pull request #%d in %s/%s", number, owner, repo)
	return waitItemVisible(ctx, what, isNodeNotResolved, func() error {
		return d.Client.AddIssueLabels(ctx, owner, repo, number, labels...)
	})
}

func (d *Driver) EnsureLabel(ctx context.Context, owner, repo, name string) error {
	return d.Client.EnsureLabel(ctx, owner, repo, name)
}

func (d *Driver) AddComment(ctx context.Context, owner, repo string, number int, body string) (*forge.IssueComment, error) {
	return d.Client.CreateIssueComment(ctx, owner, repo, number, body)
}

func (d *Driver) CloseIssue(ctx context.Context, owner, repo string, number int) error {
	return d.Client.CloseIssue(ctx, owner, repo, number)
}

func (d *Driver) CommitFile(ctx context.Context, owner, repo, path, message string, content []byte) error {
	_, err := d.Client.CommitFiles(ctx, owner, repo, message, []forge.TreeFile{{
		Path:    path,
		Content: content,
		Mode:    "100644",
	}})
	return err
}

func (d *Driver) GetIssue(ctx context.Context, owner, repo string, number int) (*forge.Issue, error) {
	return d.Client.GetIssue(ctx, owner, repo, number)
}

func (d *Driver) ListOpenIssues(ctx context.Context, owner, repo string, labels ...string) ([]forge.Issue, error) {
	return d.Client.ListOpenIssues(ctx, owner, repo, labels...)
}

func (d *Driver) GetFileContent(ctx context.Context, owner, repo, path string) ([]byte, error) {
	return d.Client.GetFileContent(ctx, owner, repo, path)
}

func (d *Driver) GetFileContentAtRef(ctx context.Context, owner, repo, path, ref string) ([]byte, error) {
	return d.Client.GetFileContentAtRef(ctx, owner, repo, path, ref)
}

func (d *Driver) CreateBranch(ctx context.Context, owner, repo, branch string) error {
	return d.Client.CreateBranch(ctx, owner, repo, branch)
}

func (d *Driver) DeleteBranch(ctx context.Context, owner, repo, branch string) error {
	return d.Client.DeleteRef(ctx, owner, repo, "heads/"+branch)
}

func (d *Driver) CommitFileToBranch(ctx context.Context, owner, repo, branch, path, message string, content []byte) error {
	return d.Client.CreateOrUpdateFileOnBranch(ctx, owner, repo, branch, path, message, content)
}

func (d *Driver) CreateChangeProposal(ctx context.Context, owner, repo, title, body, head, base string) (*forge.ChangeProposal, error) {
	return d.Client.CreateChangeProposal(ctx, owner, repo, title, body, head, base)
}

func (d *Driver) ListOpenChangeProposals(ctx context.Context, owner, repo string) ([]forge.ChangeProposal, error) {
	return d.Client.ListRepoPullRequests(ctx, owner, repo)
}

func (d *Driver) ListComments(ctx context.Context, owner, repo string, number int) ([]forge.IssueComment, error) {
	return d.Client.ListIssueComments(ctx, owner, repo, number)
}

func (d *Driver) ListIssueReactions(ctx context.Context, owner, repo string, number int) ([]forge.Reaction, error) {
	return d.Client.ListIssueReactions(ctx, owner, repo, number)
}

// SubmitPullRequestReview submits a review on the pull request's head
// commit. Steps call it right after the scenario opened the pull
// request, and GitHub can answer 404 for the head-SHA read until the
// new pull request is visible to the acting token (#10817), so a
// not-found is retried (see waitItemVisible).
func (d *Driver) SubmitPullRequestReview(ctx context.Context, owner, repo string, number int, event string) error {
	var sha string
	what := fmt.Sprintf("pull request #%d in %s/%s", number, owner, repo)
	err := waitItemVisible(ctx, what, forge.IsNotFound, func() error {
		var err error
		sha, err = d.Client.GetPullRequestHeadSHA(ctx, owner, repo, number)
		return err
	})
	if err != nil {
		return err
	}
	return d.Client.CreatePullRequestReview(ctx, owner, repo, number, event, "behaviour test review", sha, nil)
}

func (d *Driver) CreateRepo(ctx context.Context, org, name, description string) error {
	_, err := d.Client.CreateRepo(ctx, org, name, description, false)
	if err != nil && forge.IsAlreadyExists(err) {
		return nil
	}
	return err
}

func (d *Driver) GetDefaultBranch(ctx context.Context, owner, repo string) (string, error) {
	r, err := d.Client.GetRepo(ctx, owner, repo)
	if err != nil {
		return "", fmt.Errorf("getting default branch: %w", err)
	}
	return r.DefaultBranch, nil
}

func (d *Driver) GetBranchRef(ctx context.Context, owner, repo, branch string) (string, error) {
	return d.Client.GetBranchRef(ctx, owner, repo, branch)
}

func (d *Driver) EnsureRepoPublic(ctx context.Context, owner, repo string) error {
	r, err := d.getNewRepo(ctx, owner, repo)
	if err != nil {
		return fmt.Errorf("checking repo visibility: %w", err)
	}
	if !r.Private {
		return nil
	}
	// Org may force repos private despite CreateRepo(private=false).
	// Attempt to update visibility.
	if err := d.Client.UpdateRepoVisibility(ctx, owner, repo, false); err != nil {
		return fmt.Errorf("repo %s/%s is private despite requesting public; "+
			"failed to update visibility (org policy may prevent public repos): %w",
			owner, repo, err)
	}
	// Re-verify after update.
	r, err = d.Client.GetRepo(ctx, owner, repo)
	if err != nil {
		return fmt.Errorf("re-checking repo visibility after update: %w", err)
	}
	if r.Private {
		return fmt.Errorf("repo %s/%s is still private after visibility update; "+
			"the org may enforce private-only repos", owner, repo)
	}
	return nil
}

func (d *Driver) DeleteRepo(ctx context.Context, owner, repo string) error {
	return d.Client.DeleteRepo(ctx, owner, repo)
}

func (d *Driver) CreateFork(ctx context.Context, owner, repo, forkName string) (string, error) {
	return d.Client.CreateForkInOrg(ctx, owner, repo, owner, forkName)
}

func (d *Driver) CreateUserFork(ctx context.Context, owner, repo string) (string, string, error) {
	return d.Client.CreateFork(ctx, owner, repo)
}

func (d *Driver) CommitFileToFork(ctx context.Context, forkOwner, forkRepo, branch, path, message string, content []byte) error {
	return d.Client.CreateOrUpdateFileOnBranch(ctx, forkOwner, forkRepo, branch, path, message, content)
}

func (d *Driver) CreateForkChangeProposal(ctx context.Context, baseOwner, baseRepo, title, body, forkOwner, forkRepo, head, base string) (*forge.ChangeProposal, error) {
	if forkOwner == baseOwner {
		// Same-owner fork: the REST API's "owner:branch" head format is
		// ambiguous because the owner is the same for both repos. Use the
		// cross-repo method which explicitly identifies the head repository.
		return d.Client.CreateCrossRepoChangeProposal(ctx, baseOwner, baseRepo, forkOwner, forkRepo, title, body, head, base)
	}
	// Cross-owner fork: the standard "forkOwner:branch" format works.
	headRef := forkOwner + ":" + head
	return d.Client.CreateChangeProposal(ctx, baseOwner, baseRepo, title, body, headRef, base)
}

func (d *Driver) ListPullRequestReviews(ctx context.Context, owner, repo string, number int) ([]forge.PullRequestReview, error) {
	return d.Client.ListPullRequestReviews(ctx, owner, repo, number)
}

func (d *Driver) ListPullRequestCommits(ctx context.Context, owner, repo string, number int) ([]string, error) {
	return d.Client.ListPullRequestCommits(ctx, owner, repo, number)
}

var _ scm.PullRequestHeadSHAReader = (*Driver)(nil)

// GetPullRequestHeadSHA returns the change proposal's current head commit SHA.
func (d *Driver) GetPullRequestHeadSHA(ctx context.Context, owner, repo string, number int) (string, error) {
	return d.Client.GetPullRequestHeadSHA(ctx, owner, repo, number)
}

var _ scm.CommentMinimizedReader = (*Driver)(nil)

// ListCommentMinimizedStates reports which comments on an issue or pull
// request are minimized, keyed by comment node ID.
func (d *Driver) ListCommentMinimizedStates(ctx context.Context, owner, repo string, number int) (map[string]bool, error) {
	return d.Client.ListCommentMinimizedStates(ctx, owner, repo, number)
}

// ParseRepo splits "owner/repo" into owner and repo name.
func ParseRepo(fullName string) (owner, repo string, err error) {
	return scm.ParseRepo(fullName)
}

// getNewRepo reads a repo that a caller has just created. GitHub can
// return 404 for a moment after CreateRepo succeeds (#7861), so a
// not-found is retried with bounded, context-aware backoff. Any other
// error is returned at once. Only use this where the repo is known to
// exist; elsewhere a 404 means the repo is missing.
func (d *Driver) getNewRepo(ctx context.Context, owner, repo string) (*forge.Repository, error) {
	delay := repoVisibleDelay
	for attempt := 1; ; attempt++ {
		r, err := d.Client.GetRepo(ctx, owner, repo)
		if err == nil || !forge.IsNotFound(err) || attempt == repoVisibleAttempts {
			if err != nil && forge.IsNotFound(err) {
				return nil, fmt.Errorf("repo %s/%s still not found %d attempts after creation: %w", owner, repo, attempt, err)
			}
			return r, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for new repo %s/%s: %w", owner, repo, ctx.Err())
		case <-time.After(delay):
		}
		delay *= 2
	}
}

// waitItemVisible runs op, an action on an issue or pull request (what)
// that the scenario has just created, retrying with bounded,
// context-aware backoff while notVisible reports that GitHub does not
// show the item yet. Any other error is returned at once. When the item
// is still not visible after itemVisibleAttempts, the error is marked as
// an infrastructure failure naming the missing item, so the suite's
// infrastructure retry applies. Only use this where the item is known
// to exist.
func waitItemVisible(ctx context.Context, what string, notVisible func(error) bool, op func() error) error {
	delay := itemVisibleDelay
	for attempt := 1; ; attempt++ {
		err := op()
		if err == nil || !notVisible(err) {
			return err
		}
		if attempt == itemVisibleAttempts {
			return behaviourfail.Mark(
				fmt.Errorf("%s still not visible %d attempts after creation: %w", what, attempt, err),
				itemNotVisibleReason)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for %s to become visible: %w", what, ctx.Err())
		case <-time.After(delay):
		}
		delay *= 2
	}
}

// isNodeNotResolved reports whether err is GitHub's 422 "Could not
// resolve to a node with the global id of ..." validation error, which
// the labels endpoint returns while a just-created issue or pull
// request is not yet visible.
func isNodeNotResolved(err error) bool {
	var apiErr *gh.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnprocessableEntity {
		return false
	}
	return strings.Contains(strings.ToLower(apiErr.Error()), "could not resolve to a node")
}
