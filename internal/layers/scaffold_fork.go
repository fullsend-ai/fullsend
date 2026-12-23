package layers

import (
	"context"
	"fmt"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// ScaffoldFork is a validated fork for a scaffold upgrade. Its zero value
// lets delivery find or create a personal fork.
type ScaffoldFork struct {
	owner, repo string
}

// CheckScaffoldFork checks an explicit fork without creating branches or forks.
func CheckScaffoldFork(ctx context.Context, client forge.Client, owner, repo, fork string) (ScaffoldFork, error) {
	if err := repos.ValidateFullsendRepo(fork); err != nil {
		return ScaffoldFork{}, fmt.Errorf("--scaffold-fork: %w", err)
	}
	forkOwner, forkRepo, _ := strings.Cut(fork, "/")
	head, err := client.GetRepo(ctx, forkOwner, forkRepo)
	if err != nil {
		return ScaffoldFork{}, fmt.Errorf("checking scaffold fork %s: %w", fork, err)
	}
	if !head.Fork || !strings.EqualFold(head.ParentFullName, owner+"/"+repo) {
		return ScaffoldFork{}, fmt.Errorf("%s must be a fork of %s/%s", fork, owner, repo)
	}
	return ScaffoldFork{owner: forkOwner, repo: forkRepo}, nil
}

// CommitScaffoldFromFork delivers an upgrade exclusively from a fork. Unlike
// normal install, it must never fall back to writing the upstream repository.
func CommitScaffoldFromFork(ctx context.Context, client forge.Client, printer *ui.Printer,
	owner, repo, defaultBranch string, fork ScaffoldFork, meta repos.ScaffoldPRMetadata, files []forge.TreeFile) (string, error) {
	forkOwner, forkRepo := fork.owner, fork.repo
	if forkOwner == "" {
		var err error
		forkOwner, forkRepo, err = client.FindExistingFork(ctx, owner, repo)
		if err != nil {
			return "", fmt.Errorf("finding scaffold fork: %w", err)
		}
	}

	var outcome proposalOutcome
	report := func(o proposalOutcome) { outcome = o }
	msg := adaptCommitMsg(ctx, client, printer, owner, repo, meta.CommitMsg)
	var err error
	if forkOwner == "" {
		_, err = forkAndCommit(ctx, client, printer, owner, repo, meta.Branch, defaultBranch,
			msg, meta.PRTitle, meta.PRBody, files, realClock{}, forkWaitTimeout, report)
	} else {
		_, err = commitViaFork(ctx, client, printer, owner, repo, forkOwner, forkRepo,
			meta.Branch, defaultBranch, msg, meta.PRTitle, meta.PRBody, files, report)
	}
	if err != nil {
		return "", err
	}
	if outcome.existing != nil {
		return findExistingProposalURL(ctx, client, printer, *outcome.existing), nil
	}
	return outcome.url, nil
}
