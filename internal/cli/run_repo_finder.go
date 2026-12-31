package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/fullsend-ai/fullsend/internal/jirapoll"
	"github.com/fullsend-ai/fullsend/internal/repofinder"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// repoFinderWorkspaceEnv names the run's repo-finder workspace.
// harness/repo-finder.yaml copies its files into the sandbox from there,
// and the post-script hands it to `fullsend repo-finder apply`.
const repoFinderWorkspaceEnv = "FULLSEND_REPO_FINDER_WORKSPACE"

// newRepoFinderWorkspace makes a fresh workspace, readable only by the
// runner user, for a run of the repo-finder agent, and names it in the
// environment before the harness is loaded, so its host_files resolve to
// it. Each run gets its own directory under RUNNER_TEMP, so concurrent jobs
// on one host never share a workspace; cleanup removes it, with the
// candidates' code, when the run ends. repo-finder reads its candidates
// over the network, so an offline run is refused.
func newRepoFinderWorkspace(offline bool) (cleanup func(), err error) {
	if offline {
		return nil, errors.New("repo-finder reads its candidate repositories over the network; --offline refuses it")
	}
	dir, err := os.MkdirTemp(os.Getenv("RUNNER_TEMP"), "repo-finder-workspace-")
	if err != nil {
		return nil, fmt.Errorf("creating the repo-finder workspace: %w", err)
	}
	if err := os.Setenv(repoFinderWorkspaceEnv, dir); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("naming the repo-finder workspace: %w", err)
	}
	return func() {
		_ = os.RemoveAll(dir)
		_ = os.Unsetenv(repoFinderWorkspaceEnv)
	}, nil
}

// prepareRepoFinderWorkspace takes the repo-finder snapshot in fullsend run
// itself, after a pre-script that did not skip the run and before the
// sandbox starts, for a run of the repo-finder agent (ADR 0186, "Reading
// candidates"). The route that mints a read token scoped to one candidate
// needs the job's OIDC credentials, and no host-side script ever receives
// those (ADR 0073), so the snapshot cannot be a pre-script. Nothing is
// minted or read unless the run still holds the lead lease of turn, the
// turn it was dispatched for (see dispatchRunTurn). Any
// other agent is left alone. Anything that keeps the snapshot from being
// taken fails the run, since the agent would otherwise choose targets from
// nothing.
func prepareRepoFinderWorkspace(ctx context.Context, jc jiraConn, agentName string, opts statusOpts, forgePlatform, mintURL string, turn jirapoll.RunTurn, printer *ui.Printer) error {
	if agentName != repofinder.Agent {
		return nil
	}
	fail := func(err error) error {
		printer.StepFail("Reading the repo-finder candidates failed")
		return err
	}
	switch {
	case opts.trackerSource != "jira":
		return fail(errors.New("repo-finder runs only on Jira issues"))
	case !sharedJiraEnabled(jc):
		return fail(errors.New("repo-finder runs only on an issue of a shared Jira project"))
	case opts.trackerProject == "" || opts.statusNum <= 0:
		return fail(errors.New("repo-finder: missing work-item identity"))
	case opts.statusRepo == "":
		return fail(errors.New("repo-finder: missing repository identity"))
	}
	out := os.Getenv(repoFinderWorkspaceEnv)
	if out == "" {
		return fail(fmt.Errorf("repo-finder: %s is not set", repoFinderWorkspaceEnv))
	}
	conn, err := jc.get()
	if err != nil {
		return fail(fmt.Errorf("repo-finder: %s", redactFeedback(err.Error(), nil)))
	}
	target, refusal := jiraRunTarget(opts, forgePlatform)
	if refusal != "" {
		return fail(fmt.Errorf("repo-finder: %s", refusal))
	}
	lease, refusal := confirmJiraLease(ctx, jc, agentName, opts, forgePlatform, turn, time.Now())
	if refusal != "" {
		return fail(fmt.Errorf("repo-finder: the Jira lead lease is not held: %s", refusal))
	}
	if lease == nil {
		return fail(errors.New("repo-finder: no lead lease was confirmed"))
	}
	env := runRepoFinderEnv(os.Getenv)
	env.forge, env.repo, env.mintURL = forgePlatform, opts.statusRepo, mintURL
	issueKey := fmt.Sprintf("%s-%d", opts.trackerProject, opts.statusNum)

	printer.StepStart("Reading the repo-finder candidates of " + issueKey)
	snapCtx, cancel := context.WithTimeout(ctx, repoFinderTimeout)
	defer cancel()
	m, err := takeRepoFinderSnapshot(snapCtx, conn, env, target, issueKey, lease.lease.Turn(), out, firstEnv(os.Getenv, "GITHUB_WORKSPACE", "CI_PROJECT_DIR"))
	if err != nil {
		return fail(fmt.Errorf("repo-finder snapshot: %s", redactFeedback(err.Error(), nil)))
	}
	printer.StepDone("repo-finder: " + snapshotSummary(m, out))
	return nil
}
