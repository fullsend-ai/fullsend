package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/jirapoll"
	"github.com/fullsend-ai/fullsend/internal/mintclient"
	"github.com/fullsend-ai/fullsend/internal/repofinder"
	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// fullsend run takes the repo-finder snapshot itself, where the mint
// route works: a private lead reads a private candidate with a read token
// scoped to it, and the workspace lands where the harness copies it from.
func TestPrepareRepoFinderWorkspace(t *testing.T) {
	repoFinderStep(t)
	minted := repoFinderFakes(t, repoFinderStepForge(), nil)
	var fetched []string
	oldFetch := repoFinderFetch
	repoFinderFetch = func(_ context.Context, cloneURL, token string) (map[string][]byte, error) {
		fetched = append(fetched, cloneURL+" token="+token)
		return map[string][]byte{"README.md": []byte("x")}, nil
	}
	t.Cleanup(func() { repoFinderFetch = oldFetch })
	workspace := t.TempDir()
	t.Setenv(repoFinderWorkspaceEnv, workspace)
	repoDir := t.TempDir()
	require.NoError(t, exec.Command("git", "-C", repoDir, "init", "-q").Run())
	t.Setenv("GITHUB_WORKSPACE", repoDir)
	t.Setenv("GITHUB_REPOSITORY_OWNER", "acme")

	var out bytes.Buffer
	err := prepareRepoFinderWorkspace(context.Background(), leaseConn(), repofinder.Agent, leaseRunOpts, repos.ForgeGitHub, "https://mint.example", leaseTurn(time.Now().Truncate(time.Second)), ui.New(&out))
	require.NoError(t, err)
	assert.Contains(t, out.String(), "repo-finder: read 3 of 3 candidate repositories")
	assert.Equal(t, []mintclient.MintRequest{{MintURL: "https://mint.example", Role: "triage", Level: "read", Repos: []string{"secret"}}}, *minted)
	assert.ElementsMatch(t, []string{"https://github.com/acme/open token=", "https://github.com/acme/secret token=minted"}, fetched)
	m, err := repofinder.ReadManifest(workspace)
	require.NoError(t, err)
	assert.Equal(t, "PROJ-7", m.Issue)
}

// Other agents are left alone; repo-finder outside a shared Jira issue,
// or without what the snapshot needs, fails before the sandbox starts.
func TestPrepareRepoFinderWorkspace_Refusals(t *testing.T) {
	ctx := context.Background()
	var out bytes.Buffer
	printer := ui.New(&out)
	require.NoError(t, prepareRepoFinderWorkspace(ctx, leaseConn(), "triage", leaseRunOpts, repos.ForgeGitHub, "", leaseTurn(time.Now().Truncate(time.Second)), printer))

	github := leaseRunOpts
	github.trackerSource = "github"
	assert.ErrorContains(t, prepareRepoFinderWorkspace(ctx, leaseConn(), repofinder.Agent, github, repos.ForgeGitHub, "", leaseTurn(time.Now().Truncate(time.Second)), printer), "only on Jira issues")
	assert.ErrorContains(t, prepareRepoFinderWorkspace(ctx, leaseConn(), repofinder.Agent, leaseRunOpts, repos.ForgeGitHub, "", leaseTurn(time.Now().Truncate(time.Second)), printer), "only on an issue of a shared Jira project")

	client := repoFinderStep(t)
	noIssue := leaseRunOpts
	noIssue.statusNum = 0
	assert.ErrorContains(t, prepareRepoFinderWorkspace(ctx, leaseConn(), repofinder.Agent, noIssue, repos.ForgeGitHub, "", leaseTurn(time.Now().Truncate(time.Second)), printer), "missing work-item identity")
	noRepo := leaseRunOpts
	noRepo.statusRepo = ""
	assert.ErrorContains(t, prepareRepoFinderWorkspace(ctx, leaseConn(), repofinder.Agent, noRepo, repos.ForgeGitHub, "", leaseTurn(time.Now().Truncate(time.Second)), printer), "missing repository identity")
	t.Setenv(repoFinderWorkspaceEnv, "")
	assert.ErrorContains(t, prepareRepoFinderWorkspace(ctx, leaseConn(), repofinder.Agent, leaseRunOpts, repos.ForgeGitHub, "", leaseTurn(time.Now().Truncate(time.Second)), printer), "FULLSEND_REPO_FINDER_WORKSPACE is not set")
	t.Setenv(repoFinderWorkspaceEnv, t.TempDir())
	assert.ErrorContains(t, prepareRepoFinderWorkspace(ctx, leaseConn(), repofinder.Agent, leaseRunOpts, "bitbucket", "", leaseTurn(time.Now().Truncate(time.Second)), printer), `do not support forge "bitbucket"`)

	// Nothing is read unless the run still leads the step.
	client.changelog = client.changelog[1:] // the lead: addition is gone
	err := prepareRepoFinderWorkspace(ctx, leaseConn(), repofinder.Agent, leaseRunOpts, repos.ForgeGitHub, "", leaseTurn(time.Now().Truncate(time.Second)), printer)
	assert.ErrorContains(t, err, "repo-finder: the Jira lead lease is not held")
	assert.Contains(t, out.String(), "Reading the repo-finder candidates failed")

	client = repoFinderStep(t)
	t.Setenv(repoFinderWorkspaceEnv, t.TempDir())
	var leased bool
	oldClient := newJiraLeaseClient
	newJiraLeaseClient = func(conn config.ResolvedConnection) (jirapoll.LeaseClient, error) {
		if !leased {
			leased = true
			return client, nil
		}
		return nil, errors.New("Jira is down")
	}
	t.Cleanup(func() { newJiraLeaseClient = oldClient })
	err = prepareRepoFinderWorkspace(ctx, leaseConn(), repofinder.Agent, leaseRunOpts, repos.ForgeGitHub, "", leaseTurn(time.Now().Truncate(time.Second)), printer)
	assert.ErrorContains(t, err, "repo-finder snapshot: Jira is down")
}

// Each repo-finder run gets its own private workspace under RUNNER_TEMP,
// named in the environment and removed with its contents at the end; an
// offline run is refused.
func TestNewRepoFinderWorkspace(t *testing.T) {
	_, err := newRepoFinderWorkspace(true)
	assert.ErrorContains(t, err, "--offline refuses it")

	runnerTemp := t.TempDir()
	t.Setenv("RUNNER_TEMP", runnerTemp)
	t.Setenv(repoFinderWorkspaceEnv, "")
	cleanup, err := newRepoFinderWorkspace(false)
	require.NoError(t, err)
	first := os.Getenv(repoFinderWorkspaceEnv)
	assert.Equal(t, runnerTemp, filepath.Dir(first))
	info, err := os.Stat(first)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	require.NoError(t, os.WriteFile(filepath.Join(first, repofinder.ManifestFile), []byte("{}"), 0o600))

	cleanup2, err := newRepoFinderWorkspace(false)
	require.NoError(t, err)
	assert.NotEqual(t, first, os.Getenv(repoFinderWorkspaceEnv), "each run gets its own directory")
	cleanup2()

	cleanup()
	_, err = os.Stat(first)
	assert.True(t, os.IsNotExist(err))
	assert.Empty(t, os.Getenv(repoFinderWorkspaceEnv))

	t.Setenv("RUNNER_TEMP", filepath.Join(runnerTemp, "missing"))
	_, err = newRepoFinderWorkspace(false)
	assert.ErrorContains(t, err, "creating the repo-finder workspace")
}
