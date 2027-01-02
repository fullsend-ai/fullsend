package steps

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/failclass"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/world"
)

func TestGivenFork_SetsWorldState(t *testing.T) {
	w := &world.World{
		RepoOwner: "org",
		RepoName:  "repo",
		SCM:       &fakeForkSCM{forkRepo: "repo-fork"},
	}
	err := givenFork(w, "repo-fork")
	require.NoError(t, err)
	assert.Equal(t, "org", w.ForkOwner)
	assert.Equal(t, "repo-fork", w.ForkRepo)
}

func TestGivenFork_ErrorsWhenNoRepoConfigured(t *testing.T) {
	w := &world.World{
		Org: "auto-org",
		SCM: &fakeForkSCM{forkRepo: "auto-repo-fork"},
	}
	err := givenFork(w, "auto-repo-fork")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no repo configured")
}

func TestGivenFork_CreateForkError(t *testing.T) {
	w := &world.World{
		RepoOwner: "org",
		RepoName:  "repo",
		SCM:       &fakeForkSCM{createForkErr: fmt.Errorf("fork conflict")},
	}
	err := givenFork(w, "repo-fork")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "creating fork")
	assert.Contains(t, err.Error(), "fork conflict")
}

func TestGivenActorFork_ForksIntoActorAccount(t *testing.T) {
	e2e := &fakeForkSCM{}
	outsider := &fakeForkSCM{userForkOwner: "fstest-outsider"}
	w := &world.World{
		RepoOwner:   "org",
		RepoName:    "test-repo-07",
		SCM:         e2e,
		OutsiderSCM: outsider,
	}
	err := givenActorFork(w, actorOutsider)
	require.NoError(t, err)
	assert.Equal(t, "fstest-outsider", w.ForkOwner)
	assert.Equal(t, "test-repo-07", w.ForkRepo)
	assert.Same(t, outsider, w.ForkSCM)
	assert.True(t, outsider.createUserForkCalled)
	// Readiness is polled through the fork owner's driver; the e2e
	// identity is not used at all.
	assert.Positive(t, outsider.getBranchRefCalls)
	assert.False(t, e2e.createForkCalled)
	assert.False(t, e2e.createUserForkCalled)
	assert.Zero(t, e2e.getDefaultBranchCalls)
	assert.Zero(t, e2e.getBranchRefCalls)
}

func TestGivenActorFork_Errors(t *testing.T) {
	tests := []struct {
		name    string
		w       *world.World
		wantErr string
	}{
		{
			name:    "no repo configured",
			w:       &world.World{OutsiderSCM: &fakeForkSCM{}},
			wantErr: "no repo configured",
		},
		{
			name:    "actor PAT not set",
			w:       &world.World{RepoOwner: "org", RepoName: "repo", SCM: &fakeForkSCM{}},
			wantErr: "TEST_ACTOR_OUTSIDER_PAT not set",
		},
		{
			name: "fork creation fails",
			w: &world.World{
				RepoOwner:   "org",
				RepoName:    "repo",
				OutsiderSCM: &fakeForkSCM{createUserForkErr: fmt.Errorf("forking disabled")},
			},
			wantErr: "creating fork of org/repo as the outsider: forking disabled",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := givenActorFork(tt.w, actorOutsider)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Nil(t, tt.w.ForkSCM)
		})
	}
}

func TestWhenForkPullRequestOpenedBy_ActorOwnedFork(t *testing.T) {
	e2e := &fakeForkSCM{}
	outsider := &fakeForkSCM{prNumber: 7}
	w := &world.World{
		RepoOwner:   "org",
		RepoName:    "repo",
		ForkOwner:   "fstest-outsider",
		ForkRepo:    "repo",
		ForkSCM:     outsider,
		SCM:         e2e,
		OutsiderSCM: outsider,
	}
	err := whenForkPullRequestOpenedBy(w, actorOutsider)
	require.NoError(t, err)
	assert.Equal(t, 7, w.ForkPRNumber)
	assert.NotEmpty(t, w.ForkPRBranch)
	assert.False(t, w.ScenarioStart.IsZero())
	assert.True(t, outsider.createBranchCalled)
	assert.True(t, outsider.commitToForkCalled)
	assert.True(t, outsider.createForkPRCalled)
	assert.False(t, e2e.createBranchCalled)
	assert.False(t, e2e.commitToForkCalled)
	assert.False(t, e2e.createForkPRCalled)
}

func TestWhenForkPullRequestOpenedBy_E2EOwnedFork(t *testing.T) {
	// A fork owned by the e2e identity: the head branch is prepared by
	// the e2e identity, the pull request is opened by the actor.
	e2e := &fakeForkSCM{}
	writer := &fakeForkSCM{prNumber: 8}
	w := &world.World{
		RepoOwner: "org",
		RepoName:  "repo",
		ForkOwner: "org",
		ForkRepo:  "repo-fork",
		SCM:       e2e,
		WriteSCM:  writer,
	}
	err := whenForkPullRequestOpenedBy(w, actorWrite)
	require.NoError(t, err)
	assert.Equal(t, 8, w.ForkPRNumber)
	assert.True(t, e2e.createBranchCalled)
	assert.True(t, e2e.commitToForkCalled)
	assert.False(t, e2e.createForkPRCalled)
	assert.True(t, writer.createForkPRCalled)
	assert.False(t, writer.createBranchCalled)
}

func TestWhenForkPullRequestOpenedBy_ActorPATNotSet(t *testing.T) {
	e2e := &fakeForkSCM{}
	w := &world.World{
		RepoOwner: "org",
		RepoName:  "repo",
		ForkOwner: "org",
		ForkRepo:  "repo-fork",
		SCM:       e2e,
	}
	err := whenForkPullRequestOpenedBy(w, actorOutsider)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "TEST_ACTOR_OUTSIDER_PAT not set")
	assert.False(t, e2e.createBranchCalled)
}

func TestWhenCommitPushedToForkPR_UsesForkOwnerDriver(t *testing.T) {
	e2e := &fakeForkSCM{}
	outsider := &fakeForkSCM{}
	w := &world.World{
		ForkPRNumber: 10,
		ForkOwner:    "fstest-outsider",
		ForkRepo:     "repo",
		ForkPRBranch: "test-branch",
		ForkSCM:      outsider,
		SCM:          e2e,
	}
	require.NoError(t, whenCommitPushedToForkPR(w))
	assert.True(t, outsider.commitToForkCalled)
	assert.False(t, e2e.commitToForkCalled)
}

func TestWhenForkPullRequestOpened_RequiresFork(t *testing.T) {
	w := &world.World{}
	err := whenForkPullRequestOpened(w)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no fork created")
}

func TestWhenForkPullRequestOpened_CreateBranchError(t *testing.T) {
	w := &world.World{
		ForkOwner: "org",
		ForkRepo:  "repo-fork",
		RepoOwner: "org",
		RepoName:  "repo",
		SCM:       &fakeForkSCM{createBranchErr: fmt.Errorf("branch creation failed")},
	}
	err := whenForkPullRequestOpened(w)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "creating fork branch")
	assert.Contains(t, err.Error(), "branch creation failed")
}

func TestWhenForkPullRequestOpened_CommitError(t *testing.T) {
	w := &world.World{
		ForkOwner: "org",
		ForkRepo:  "repo-fork",
		RepoOwner: "org",
		RepoName:  "repo",
		SCM:       &fakeForkSCM{commitToForkErr: fmt.Errorf("commit failed")},
	}
	err := whenForkPullRequestOpened(w)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "committing to fork branch")
	// ForkPRBranch must be set even on commit failure so CleanupScenario
	// can delete the already-created branch.
	assert.NotEmpty(t, w.ForkPRBranch, "ForkPRBranch should be set after CreateBranch succeeds, even when CommitFileToFork fails")
}

func TestWhenForkPullRequestOpened_CreatePRError(t *testing.T) {
	w := &world.World{
		ForkOwner: "org",
		ForkRepo:  "repo-fork",
		RepoOwner: "org",
		RepoName:  "repo",
		SCM:       &fakeForkSCM{createForkPRErr: fmt.Errorf("PR creation failed")},
	}
	err := whenForkPullRequestOpened(w)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "creating fork pull request")
	// ForkPRBranch must be set even on PR creation failure so
	// CleanupScenario can delete the already-created branch.
	assert.NotEmpty(t, w.ForkPRBranch, "ForkPRBranch should be set after CreateBranch succeeds, even when CreateForkChangeProposal fails")
}

func TestWhenCommitPushedToForkPR_RequiresPR(t *testing.T) {
	w := &world.World{}
	err := whenCommitPushedToForkPR(w)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no fork pull request opened")
}

func TestWhenCommitPushedToForkPR_CommitError(t *testing.T) {
	w := &world.World{
		ForkPRNumber: 10,
		ForkOwner:    "org",
		ForkRepo:     "repo-fork",
		ForkPRBranch: "test-branch",
		SCM:          &fakeForkSCM{commitToForkErr: fmt.Errorf("push failed")},
	}
	err := whenCommitPushedToForkPR(w)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pushing commit to fork PR")
}

func TestWhenForkPullRequestLabeled_Success(t *testing.T) {
	scmDriver := &fakeForkSCM{}
	w := &world.World{
		RepoOwner:    "org",
		RepoName:     "repo",
		ForkPRNumber: 10,
		SCM:          scmDriver,
	}
	err := whenForkPullRequestLabeled(w, "ready-for-fork-ping")
	require.NoError(t, err)
	assert.False(t, w.ScenarioStart.IsZero(), "ScenarioStart should be set")
	require.Len(t, scmDriver.addedLabels, 1)
	assert.Equal(t, "org", scmDriver.addedLabels[0].owner)
	assert.Equal(t, "repo", scmDriver.addedLabels[0].repo)
	assert.Equal(t, 10, scmDriver.addedLabels[0].number)
	assert.Equal(t, "ready-for-fork-ping", scmDriver.addedLabels[0].label)
}

func TestWhenForkPullRequestLabeled_NoForkPR(t *testing.T) {
	w := &world.World{}
	err := whenForkPullRequestLabeled(w, "some-label")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no fork pull request opened")
}

func TestWhenForkPullRequestLabeled_Error(t *testing.T) {
	scmDriver := &fakeForkSCM{addIssueLabelsErr: fmt.Errorf("label failed")}
	w := &world.World{
		RepoOwner:    "org",
		RepoName:     "repo",
		ForkPRNumber: 10,
		SCM:          scmDriver,
	}
	err := whenForkPullRequestLabeled(w, "some-label")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "label failed")
}

// TestForkSteps_WorldStateTransitions verifies the full fork lifecycle:
// fork created -> PR opened -> commit pushed, checking world state after each step.
func TestForkSteps_WorldStateTransitions(t *testing.T) {
	scmDriver := &fakeForkSCM{forkRepo: "test-repo-fork", prNumber: 42}
	w := &world.World{
		Org:       "test-org",
		RepoOwner: "test-org",
		RepoName:  "test-repo",
		RepoFull:  "test-org/test-repo",
		SCM:       scmDriver,
	}

	// Step 1: Given a fork
	err := givenFork(w, "test-repo-fork")
	require.NoError(t, err)
	assert.Equal(t, "test-org", w.ForkOwner)
	assert.Equal(t, "test-repo-fork", w.ForkRepo)
	assert.True(t, scmDriver.createForkCalled, "CreateFork should have been called")

	// Step 2: When a fork pull request is opened
	err = whenForkPullRequestOpened(w)
	require.NoError(t, err)
	assert.Equal(t, 42, w.ForkPRNumber)
	assert.NotEmpty(t, w.ForkPRBranch)
	assert.False(t, w.ScenarioStart.IsZero())
	assert.True(t, scmDriver.createBranchCalled, "CreateBranch should have been called before committing")
	assert.True(t, scmDriver.commitToForkCalled, "CommitFileToFork should have been called")
	assert.True(t, scmDriver.createForkPRCalled, "CreateForkChangeProposal should have been called")

	// Step 3: When a commit is pushed to the fork pull request
	scmDriver.commitToForkCalled = false // reset to verify second call
	err = whenCommitPushedToForkPR(w)
	require.NoError(t, err)
	assert.True(t, scmDriver.commitToForkCalled, "CommitFileToFork should have been called again")
}

// --- resolveForkName unit tests ---

func TestResolveForkName_NoLease(t *testing.T) {
	w := &world.World{RepoName: "test-repo"}
	got := resolveForkName(w, "test-repo-fork")
	assert.Equal(t, "test-repo-fork", got, "without lease, logical name is unchanged")
}

func TestResolveForkName_LeasedRepoMaps(t *testing.T) {
	w := &world.World{
		LeasedRepoName: "test-repo-07",
		RepoName:       "test-repo-07",
	}
	got := resolveForkName(w, "test-repo-fork")
	assert.Equal(t, "test-repo-07-fork", got,
		"leased repo should remap test-repo-fork to test-repo-07-fork")
}

func TestResolveForkName_CustomNameUnchanged(t *testing.T) {
	w := &world.World{
		LeasedRepoName: "test-repo-07",
		RepoName:       "test-repo-07",
	}
	got := resolveForkName(w, "custom-fork")
	assert.Equal(t, "custom-fork", got,
		"non-prefixed name should be unchanged even with a lease")
}

func TestResolveForkName_DifferentSuffix(t *testing.T) {
	w := &world.World{
		LeasedRepoName: "test-repo-03",
		RepoName:       "test-repo-03",
	}
	got := resolveForkName(w, "test-repo-secondary")
	assert.Equal(t, "test-repo-03-secondary", got,
		"should preserve arbitrary suffix after test-repo prefix")
}

func TestGivenFork_LeasedRepoResolvesForkName(t *testing.T) {
	scmDriver := &fakeForkSCM{}
	w := &world.World{
		Org:            "org",
		RepoOwner:      "org",
		RepoName:       "test-repo-07",
		RepoFull:       "org/test-repo-07",
		LeasedRepoName: "test-repo-07",
		SCM:            scmDriver,
	}
	err := givenFork(w, "test-repo-fork")
	require.NoError(t, err)
	assert.Equal(t, "test-repo-07-fork", scmDriver.createForkName,
		"CreateFork should receive the resolved fork name")
	assert.Equal(t, "test-repo-07-fork", w.ForkRepo)
}

// --- awaitForkReady unit tests ---
//
// awaitForkReady has two phases:
//   1. Resolve the default branch name via GetDefaultBranch (repo metadata).
//   2. Poll GetBranchRef until the git ref is readable (returns a SHA).
//
// Phase 2 is the actual readiness signal — CreateBranch needs the
// default-branch git ref to exist, and repo metadata can report a
// default_branch name before the ref has been replicated.

func TestGivenFork_PollsBranchRef(t *testing.T) {
	// GetDefaultBranch succeeds immediately (repo metadata ready),
	// but GetBranchRef fails once (git ref not yet replicated),
	// then succeeds on the 2nd call. awaitForkReady should retry
	// the ref poll and ultimately succeed.
	//
	// Calls awaitForkReady directly with poll=0 to avoid the 2s
	// real sleep from the production forkReadyPoll constant; the
	// givenFork → awaitForkReady wiring is proven by
	// TestGivenFork_BranchRefImmediateSuccess.
	scmDriver := &fakeForkSCM{
		getBranchRefFailures: 1,
	}
	w := &world.World{
		SCM: scmDriver,
	}
	err := awaitForkReady(context.Background(), w, "org", "repo-fork", 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, scmDriver.getDefaultBranchCalls,
		"GetDefaultBranch should be called once to resolve the branch name")
	assert.Equal(t, 2, scmDriver.getBranchRefCalls,
		"GetBranchRef should be called 1 failure + 1 success = 2 times")
}

func TestGivenFork_BranchRefImmediateSuccess(t *testing.T) {
	// Both GetDefaultBranch and GetBranchRef succeed on the first
	// call — no replication delay. givenFork should return
	// immediately without retries.
	scmDriver := &fakeForkSCM{
		forkRepo: "repo-fork",
	}
	w := &world.World{
		RepoOwner: "org",
		RepoName:  "repo",
		SCM:       scmDriver,
	}
	err := givenFork(w, "repo-fork")
	require.NoError(t, err)
	assert.Equal(t, 1, scmDriver.getDefaultBranchCalls,
		"GetDefaultBranch should be called exactly once")
	assert.Equal(t, 1, scmDriver.getBranchRefCalls,
		"GetBranchRef should be called exactly once on immediate success")
}

func TestAwaitForkReady_RefPollExhausted(t *testing.T) {
	// GetDefaultBranch succeeds (repo metadata ready) but
	// GetBranchRef always fails — simulates a fork whose git ref
	// is never replicated. awaitForkReady should return a clear
	// timeout error after exhausting all attempts.
	scmDriver := &fakeForkSCM{
		getBranchRefFailures: -1, // always fail
	}
	w := &world.World{
		SCM: scmDriver,
	}
	err := awaitForkReady(context.Background(), w, "org", "repo-fork", 5, 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not readable after 5 attempts")
	assert.Equal(t, 1, scmDriver.getDefaultBranchCalls,
		"GetDefaultBranch should be called once to resolve branch name")
	assert.Equal(t, 5, scmDriver.getBranchRefCalls,
		"GetBranchRef should be called exactly maxAttempts times")
}

func TestAwaitForkReady_DefaultBranchPollExhausted(t *testing.T) {
	// GetDefaultBranch always fails — repo metadata not available.
	// awaitForkReady should fail in the first phase before reaching
	// the ref poll.
	scmDriver := &fakeForkSCM{
		getDefaultBranchFailures: -1, // always fail
	}
	w := &world.World{
		SCM: scmDriver,
	}
	err := awaitForkReady(context.Background(), w, "org", "repo-fork", 5, 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "default branch name not available after 5 attempts")
	assert.Equal(t, 5, scmDriver.getDefaultBranchCalls)
	assert.Equal(t, 0, scmDriver.getBranchRefCalls,
		"GetBranchRef should not be called if branch name resolution fails")
}

func TestAwaitForkReady_RefRetriesThenSucceeds(t *testing.T) {
	// GetDefaultBranch succeeds immediately; GetBranchRef fails
	// twice then succeeds on the 3rd call.
	scmDriver := &fakeForkSCM{
		getBranchRefFailures: 2,
	}
	w := &world.World{
		SCM: scmDriver,
	}
	err := awaitForkReady(context.Background(), w, "org", "repo-fork", 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, scmDriver.getDefaultBranchCalls,
		"GetDefaultBranch should be called once")
	assert.Equal(t, 3, scmDriver.getBranchRefCalls,
		"GetBranchRef should be called 2 failures + 1 success = 3 times")
}

func TestAwaitForkReady_ContextCancelledDuringRefPoll(t *testing.T) {
	// Verify that awaitForkReady respects context cancellation
	// during the ref-polling phase and does not block indefinitely.
	scmDriver := &fakeForkSCM{
		getBranchRefFailures: -1, // always fail
	}
	w := &world.World{
		SCM: scmDriver,
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately
	err := awaitForkReady(ctx, w, "org", "repo-fork", 30, 2*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "context cancelled")
}

func TestAwaitForkReady_ContextCancelledDuringBranchNamePoll(t *testing.T) {
	// Verify that awaitForkReady respects context cancellation
	// during the branch-name resolution phase.
	scmDriver := &fakeForkSCM{
		getDefaultBranchFailures: -1, // always fail
	}
	w := &world.World{
		SCM: scmDriver,
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately
	err := awaitForkReady(ctx, w, "org", "repo-fork", 30, 2*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "context cancelled")
}

// --- isReplicationError unit tests ---

func TestIsReplicationError_409(t *testing.T) {
	err := fmt.Errorf("get ref for default branch: github api: 409 Git Repository is empty")
	assert.True(t, isReplicationError(err))
}

func TestIsReplicationError_422ObjectDoesNotExist(t *testing.T) {
	err := fmt.Errorf("create branch: github api: 422 Object does not exist")
	assert.True(t, isReplicationError(err))
}

func TestIsReplicationError_422TreeSHADoesNotExist(t *testing.T) {
	err := fmt.Errorf("create tree: github api: 422 Tree SHA does not exist")
	assert.True(t, isReplicationError(err))
}

func TestIsReplicationError_NilError(t *testing.T) {
	assert.False(t, isReplicationError(nil))
}

func TestIsReplicationError_NonReplicationError(t *testing.T) {
	err := fmt.Errorf("permission denied")
	assert.False(t, isReplicationError(err))
}

func TestIsReplicationError_422WithoutObjectMessage(t *testing.T) {
	// 422 without "does not exist" or "empty" is not replication.
	err := fmt.Errorf("github api: 422 Validation Failed (field=sha, code=invalid)")
	assert.False(t, isReplicationError(err))
}

// --- createForkBranch unit tests ---

func TestCreateForkBranch_ImmediateSuccess(t *testing.T) {
	scmDriver := &fakeForkSCM{}
	w := &world.World{SCM: scmDriver}
	err := createForkBranch(context.Background(), w, "org", "repo-fork", "test-branch", 5, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, scmDriver.createBranchCalls)
}

func TestCreateForkBranch_RetriesThenSucceeds(t *testing.T) {
	scmDriver := &fakeForkSCM{
		createBranchFailures:   2,
		createBranchReplicaErr: fmt.Errorf("get ref for default branch: github api: 409 Git Repository is empty"),
	}
	w := &world.World{SCM: scmDriver}
	err := createForkBranch(context.Background(), w, "org", "repo-fork", "test-branch", 5, 0)
	require.NoError(t, err)
	assert.Equal(t, 3, scmDriver.createBranchCalls,
		"CreateBranch should be called 2 failures + 1 success = 3 times")
}

func TestCreateForkBranch_ExhaustsRetries(t *testing.T) {
	scmDriver := &fakeForkSCM{
		createBranchFailures:   -1,
		createBranchReplicaErr: fmt.Errorf("get ref for default branch: github api: 409 Git Repository is empty"),
	}
	w := &world.World{SCM: scmDriver}
	err := createForkBranch(context.Background(), w, "org", "repo-fork", "test-branch", 3, 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "branch creation failed after 3 attempts")
	assert.Contains(t, err.Error(), "409")
	assert.Equal(t, 3, scmDriver.createBranchCalls)
}

func TestCreateForkBranch_NonReplicationErrorNotRetried(t *testing.T) {
	scmDriver := &fakeForkSCM{
		createBranchErr: fmt.Errorf("permission denied"),
	}
	w := &world.World{SCM: scmDriver}
	err := createForkBranch(context.Background(), w, "org", "repo-fork", "test-branch", 5, 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "permission denied")
	assert.Equal(t, 1, scmDriver.createBranchCalls,
		"non-replication errors should not be retried")
}

func TestCreateForkBranch_ContextCancelled(t *testing.T) {
	scmDriver := &fakeForkSCM{
		createBranchFailures:   -1,
		createBranchReplicaErr: fmt.Errorf("github api: 409 Git Repository is empty"),
	}
	w := &world.World{SCM: scmDriver}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := createForkBranch(ctx, w, "org", "repo-fork", "test-branch", 30, 2*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "context cancelled")
}

// --- isNameCollisionError / createFork unit tests ---

func TestIsNameCollisionError_403(t *testing.T) {
	err := fmt.Errorf("create fork of org/repo in org org: github api: 403 Name already exists on this account")
	assert.True(t, isNameCollisionError(err))
}

func TestIsNameCollisionError_422Detail(t *testing.T) {
	err := fmt.Errorf("create fork of org/repo in org org: github api: 422 Validation Failed (name already exists on this account)")
	assert.True(t, isNameCollisionError(err))
}

func TestIsNameCollisionError_NilError(t *testing.T) {
	assert.False(t, isNameCollisionError(nil))
}

func TestIsNameCollisionError_NotFork(t *testing.T) {
	// ErrNotFork is a real collision with a different repo and must
	// not be retried. Its message contains "already exists" but not
	// "name already exists".
	err := fmt.Errorf("repo org/repo-fork already exists and is not a fork: %w", forge.ErrNotFork)
	assert.False(t, isNameCollisionError(err))
}

func TestIsNameCollisionError_NotForkWithNameSuffix(t *testing.T) {
	// If forkName itself ends in "name" (e.g. "foo-name"), the wrapped
	// ErrNotFork message ("repo org/foo-name already exists and is not
	// a fork") contains the substring "name already exists". This must
	// still be classified as a permanent, non-retryable collision.
	err := fmt.Errorf("repo org/foo-name already exists and is not a fork: %w", forge.ErrNotFork)
	assert.False(t, isNameCollisionError(err))
}

func TestIsNameCollisionError_Unrelated(t *testing.T) {
	assert.False(t, isNameCollisionError(fmt.Errorf("permission denied")))
}

func TestCreateFork_ImmediateSuccess(t *testing.T) {
	scmDriver := &fakeForkSCM{forkRepo: "repo-fork"}
	w := &world.World{SCM: scmDriver}
	got, err := createFork(context.Background(), w, "org", "repo", "repo-fork", 5, 0)
	require.NoError(t, err)
	assert.Equal(t, "repo-fork", got)
	assert.Equal(t, 1, scmDriver.createForkCalls)
}

func TestCreateFork_RetriesThenSucceeds(t *testing.T) {
	scmDriver := &fakeForkSCM{
		forkRepo:               "repo-fork",
		createForkFailures:     2,
		createForkCollisionErr: fmt.Errorf("github api: 403 Name already exists on this account"),
	}
	w := &world.World{SCM: scmDriver}
	got, err := createFork(context.Background(), w, "org", "repo", "repo-fork", 5, 0)
	require.NoError(t, err)
	assert.Equal(t, "repo-fork", got)
	assert.Equal(t, 3, scmDriver.createForkCalls,
		"CreateFork should be called 2 failures + 1 success = 3 times")
}

func TestCreateFork_ExhaustsRetries(t *testing.T) {
	scmDriver := &fakeForkSCM{
		createForkFailures:     -1,
		createForkCollisionErr: fmt.Errorf("github api: 403 Name already exists on this account"),
	}
	w := &world.World{SCM: scmDriver}
	_, err := createFork(context.Background(), w, "org", "repo", "repo-fork", 3, 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "creation failed after 3 attempts")
	assert.Contains(t, err.Error(), "Name already exists")
	assert.Equal(t, 3, scmDriver.createForkCalls)
}

func TestCreateFork_NonCollisionErrorNotRetried(t *testing.T) {
	scmDriver := &fakeForkSCM{
		createForkErr: fmt.Errorf("permission denied"),
	}
	w := &world.World{SCM: scmDriver}
	_, err := createFork(context.Background(), w, "org", "repo", "repo-fork", 5, 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "permission denied")
	assert.Equal(t, 1, scmDriver.createForkCalls,
		"non-collision errors should not be retried")
}

func TestCreateFork_NotForkNotRetried(t *testing.T) {
	scmDriver := &fakeForkSCM{
		createForkErr: fmt.Errorf("repo org/repo-fork already exists and is not a fork: %w", forge.ErrNotFork),
	}
	w := &world.World{SCM: scmDriver}
	_, err := createFork(context.Background(), w, "org", "repo", "repo-fork", 5, 0)
	require.Error(t, err)
	assert.ErrorIs(t, err, forge.ErrNotFork)
	assert.Equal(t, 1, scmDriver.createForkCalls,
		"ErrNotFork is a real collision and must not be retried")
}

func TestCreateFork_ContextCancelled(t *testing.T) {
	scmDriver := &fakeForkSCM{
		createForkFailures:     -1,
		createForkCollisionErr: fmt.Errorf("github api: 403 Name already exists on this account"),
	}
	w := &world.World{SCM: scmDriver}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := createFork(ctx, w, "org", "repo", "repo-fork", 30, 2*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "context cancelled")
}

// forkInProgressErr is the forge client's error for GitHub's 403
// "Repository is already being forked", wrapped the way CreateFork
// wraps it.
func forkInProgressErr() error {
	return fmt.Errorf("create fork of org/repo: %w",
		&gh.APIError{StatusCode: http.StatusForbidden, Message: "Repository is already being forked."})
}

func TestIsForkInProgressError(t *testing.T) {
	tests := map[string]struct {
		err  error
		want bool
	}{
		"wrapped 403 already being forked": {err: forkInProgressErr(), want: true},
		"403 with another message": {
			err:  &gh.APIError{StatusCode: http.StatusForbidden, Message: "Must have admin rights to Repository."},
			want: false,
		},
		"same message on another status": {
			err:  &gh.APIError{StatusCode: http.StatusUnprocessableEntity, Message: "Repository is already being forked."},
			want: false,
		},
		"untyped error with the message": {err: fmt.Errorf("403 Repository is already being forked."), want: false},
		"nil":                            {err: nil, want: false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, isForkInProgressError(tt.err))
		})
	}
}

func TestAwaitForkInProgress_UserForkSucceedsAfterInProgress(t *testing.T) {
	outsider := &fakeForkSCM{
		userForkOwner:          "fstest-outsider",
		createUserForkErr:      forkInProgressErr(),
		createUserForkFailures: 2,
	}
	var owner, repo string
	err := awaitForkInProgress(context.Background(), func() error {
		var err error
		owner, repo, err = outsider.CreateUserFork(context.Background(), "org", "repo")
		return err
	}, 5, 0)
	require.NoError(t, err)
	assert.Equal(t, "fstest-outsider", owner)
	assert.Equal(t, "repo", repo)
	assert.Equal(t, 3, outsider.createUserForkCalls,
		"2 in-progress answers, then a successful call")
}

func TestAwaitForkInProgress_OrgForkSucceedsAfterInProgress(t *testing.T) {
	scmDriver := &fakeForkSCM{
		forkRepo:               "repo-fork",
		createForkFailures:     1,
		createForkCollisionErr: forkInProgressErr(),
	}
	w := &world.World{SCM: scmDriver}
	var got string
	err := awaitForkInProgress(context.Background(), func() error {
		var err error
		got, err = createFork(context.Background(), w, "org", "repo", "repo-fork", 5, 0)
		return err
	}, 5, 0)
	require.NoError(t, err)
	assert.Equal(t, "repo-fork", got)
	assert.Equal(t, 2, scmDriver.createForkCalls,
		"createFork must not treat the in-progress 403 as a name collision")
}

// An exhausted wait stays scenario-classified: the cause of this 403 is
// not established, so it must not be masked behind the suite's
// infrastructure retry (#10346).
func TestAwaitForkInProgress_ExhaustedStaysScenario(t *testing.T) {
	outsider := &fakeForkSCM{createUserForkErr: forkInProgressErr()}
	err := awaitForkInProgress(context.Background(), func() error {
		_, _, err := outsider.CreateUserFork(context.Background(), "org", "repo")
		return err
	}, 3, 0)
	require.Error(t, err)
	assert.False(t, behaviourfail.Is(err), "an exhausted wait must stay scenario-classified: %v", err)
	assert.Contains(t, err.Error(), "fork still reported in progress after 3 attempts")
	var apiErr *gh.APIError
	require.ErrorAs(t, err, &apiErr, "the GitHub error stays reachable")
	assert.Contains(t, apiErr.Message, "Repository is already being forked")
	assert.Equal(t, 3, outsider.createUserForkCalls)
}

// The wait also stops at its time budget (maxAttempts*poll), even when
// single calls are slow and attempts remain.
func TestAwaitForkInProgress_StopsAtTimeBudget(t *testing.T) {
	calls := 0
	err := awaitForkInProgress(context.Background(), func() error {
		calls++
		time.Sleep(15 * time.Millisecond)
		return forkInProgressErr()
	}, 3, 10*time.Millisecond)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fork still reported in progress after 30ms")
	assert.False(t, behaviourfail.Is(err))
	assert.Less(t, calls, 3, "slow calls must end the wait before all attempts are used")
}

func TestAwaitForkInProgress_ContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	err := awaitForkInProgress(ctx, func() error {
		calls++
		return forkInProgressErr()
	}, 30, 2*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "context cancelled")
	assert.False(t, behaviourfail.Is(err))
	assert.Equal(t, 1, calls)
}

func TestGivenActorFork_OtherForbiddenKeepsTodaysHandling(t *testing.T) {
	forbidden := fmt.Errorf("create fork of org/repo: %w",
		&gh.APIError{StatusCode: http.StatusForbidden, Message: "Must have admin rights to Repository."})
	outsider := &fakeForkSCM{createUserForkErr: forbidden}
	w := &world.World{RepoOwner: "org", RepoName: "repo", OutsiderSCM: outsider}
	err := givenActorFork(w, actorOutsider)
	require.Error(t, err)
	assert.ErrorIs(t, err, forbidden)
	assert.False(t, behaviourfail.Is(err), "a 403 with another message must stay scenario-classified")
	assert.Equal(t, 1, outsider.createUserForkCalls, "a 403 with another message must not wait or retry")
	assert.Nil(t, w.ForkSCM)
}

// forkRateLimitErr is the forge client's error for a rate-limited POST
// /forks under forge.WithoutRateLimitWait, wrapped the way CreateFork
// wraps it. retryAfter is the
// Retry-After the final response carried, zero for none.
func forkRateLimitErr(retryAfter time.Duration) error {
	return fmt.Errorf("create fork of org/repo: %w", &gh.APIError{
		StatusCode: http.StatusForbidden,
		Message:    `rate limit: not waiting to retry POST /repos/org/repo/forks (Retry-After: "") [remaining=4832/5000 resource=core]`,
		RetryAfter: retryAfter,
	})
}

// The actor's fork creation, as givenActorFork nests it: a rate limit
// is waited out, then an in-progress 403 is waited out, then the fork
// is created.
func TestAwaitForkRateLimit_SucceedsAfterRateLimit(t *testing.T) {
	outsider := &fakeForkSCM{
		userForkOwner:          "fstest-outsider",
		createUserForkErr:      forkRateLimitErr(0),
		createUserForkFailures: 2,
	}
	inProgressReturned := false
	var owner, repo string
	err := awaitForkRateLimit(context.Background(), func() error {
		return awaitForkInProgress(context.Background(), func() error {
			var err error
			owner, repo, err = outsider.CreateUserFork(context.Background(), "org", "repo")
			if err == nil && !inProgressReturned {
				inProgressReturned = true
				return forkInProgressErr()
			}
			return err
		}, 5, 0)
	}, []time.Duration{time.Millisecond, time.Millisecond}, time.Now().Add(time.Second))
	require.NoError(t, err)
	assert.Equal(t, "fstest-outsider", owner)
	assert.Equal(t, "repo", repo)
	assert.Equal(t, 4, outsider.createUserForkCalls,
		"2 rate-limited calls, an in-progress answer, then a successful call")
}

// Each repeat waits its own step of the schedule.
func TestAwaitForkRateLimit_FollowsSchedule(t *testing.T) {
	waits := []time.Duration{10 * time.Millisecond, 30 * time.Millisecond}
	calls := 0
	start := time.Now()
	err := awaitForkRateLimit(context.Background(), func() error {
		calls++
		if calls <= 2 {
			return forkRateLimitErr(0)
		}
		return nil
	}, waits, time.Now().Add(time.Second))
	require.NoError(t, err)
	assert.Equal(t, 3, calls)
	assert.GreaterOrEqual(t, time.Since(start), 40*time.Millisecond, "both scheduled waits are taken")
}

// A Retry-After longer than the scheduled wait replaces it; a shorter
// one does not shorten it.
func TestAwaitForkRateLimit_HonoursLongerRetryAfter(t *testing.T) {
	tests := map[string]struct {
		retryAfter, scheduled, wantAtLeast time.Duration
	}{
		"longer Retry-After wins": {retryAfter: 40 * time.Millisecond, scheduled: time.Millisecond, wantAtLeast: 40 * time.Millisecond},
		"shorter Retry-After":     {retryAfter: time.Millisecond, scheduled: 40 * time.Millisecond, wantAtLeast: 40 * time.Millisecond},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			calls := 0
			start := time.Now()
			err := awaitForkRateLimit(context.Background(), func() error {
				calls++
				if calls == 1 {
					return forkRateLimitErr(tc.retryAfter)
				}
				return nil
			}, []time.Duration{tc.scheduled}, time.Now().Add(time.Second))
			require.NoError(t, err)
			assert.Equal(t, 2, calls)
			assert.GreaterOrEqual(t, time.Since(start), tc.wantAtLeast)
		})
	}
}

// A limit that never clears ends when the schedule is used up: one call
// per scheduled wait plus the first. The error wraps the client's
// rate-limit error and stays classified infrastructure.
func TestAwaitForkRateLimit_ExhaustedStaysInfrastructure(t *testing.T) {
	outsider := &fakeForkSCM{createUserForkErr: forkRateLimitErr(0)}
	err := awaitForkRateLimit(context.Background(), func() error {
		_, _, err := outsider.CreateUserFork(context.Background(), "org", "repo")
		return err
	}, []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}, time.Now().Add(time.Second))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fork creation still rate limited after 4 attempts over")
	assert.Contains(t, err.Error(), "rate limit: not waiting to retry POST /repos/org/repo/forks")
	assert.True(t, gh.IsRateLimitError(err))
	assert.Equal(t, behaviourfail.Infrastructure, failclass.Classify(err))
	assert.Equal(t, 4, outsider.createUserForkCalls)
}

// A wait that would end after the deadline is not started.
func TestAwaitForkRateLimit_StopsBeforeDeadline(t *testing.T) {
	calls := 0
	start := time.Now()
	err := awaitForkRateLimit(context.Background(), func() error {
		calls++
		return forkRateLimitErr(time.Hour)
	}, []time.Duration{time.Millisecond}, time.Now().Add(time.Second))
	require.Error(t, err)
	assert.Equal(t, 1, calls)
	assert.Less(t, time.Since(start), time.Second, "must not sleep toward a wait that ends after the deadline")
	assert.Contains(t, err.Error(), "another 1h0m0s wait would end after the rate-limit deadline")
	assert.Equal(t, behaviourfail.Infrastructure, failclass.Classify(err))
}

// Forks share the deadline: a fork rate limited once it has passed
// makes one request and fails without waiting.
func TestAwaitForkRateLimit_DeadlinePassedMakesOneRequest(t *testing.T) {
	calls := 0
	err := awaitForkRateLimit(context.Background(), func() error {
		calls++
		return forkRateLimitErr(0)
	}, forkRateLimitWaits, time.Now().Add(-time.Minute))
	require.Error(t, err)
	assert.Equal(t, 1, calls)
	assert.True(t, gh.IsRateLimitError(err))
}

// The production schedule and deadline: the waits grow, the schedule
// never outlasts the deadline (setup runs before any fork, so the
// deadline usually cuts the last wait), and the deadline leaves room for
// the build, the in-progress poll and the rest of the scenario inside
// the 40-minute attempt cap.
func TestForkRateLimitSchedule(t *testing.T) {
	var total time.Duration
	for i, wait := range forkRateLimitWaits {
		if i > 0 {
			assert.Greater(t, wait, forkRateLimitWaits[i-1], "each wait is longer than the one before")
		}
		total += wait
	}
	assert.LessOrEqual(t, total, forkRateLimitWaitsEndBy)
	assert.LessOrEqual(t, forkRateLimitWaitsEndBy+3*time.Minute+forkInProgressMaxAttempts*forkInProgressPoll+5*time.Minute, 40*time.Minute)
}

func TestAwaitForkRateLimit_ContextCancelledDuringWait(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	start := time.Now()
	err := awaitForkRateLimit(ctx, func() error {
		calls++
		time.AfterFunc(10*time.Millisecond, cancel)
		return forkRateLimitErr(0)
	}, []time.Duration{time.Hour}, time.Now().Add(2*time.Hour))
	require.Error(t, err)
	assert.Equal(t, 1, calls)
	assert.Less(t, time.Since(start), 10*time.Second, "cancellation must end the wait promptly")
	assert.Contains(t, err.Error(), "context cancelled waiting out a rate limit on fork creation")
	assert.True(t, gh.IsRateLimitError(err), "the rate-limit cause stays reachable")
}

func TestAwaitForkRateLimit_OtherErrorsNotRetried(t *testing.T) {
	tests := map[string]error{
		"success":                nil,
		"403 with other message": &gh.APIError{StatusCode: http.StatusForbidden, Message: "Must have admin rights to Repository."},
		"fork still in progress": fmt.Errorf("fork still reported in progress after 2m0s: %w", forkInProgressErr()),
		"untyped rate limit":     fmt.Errorf("rate limit: something"),
	}
	for name, want := range tests {
		t.Run(name, func(t *testing.T) {
			calls := 0
			err := awaitForkRateLimit(context.Background(), func() error {
				calls++
				return want
			}, []time.Duration{time.Hour}, time.Now().Add(time.Hour))
			assert.Equal(t, want, err)
			assert.Equal(t, 1, calls)
		})
	}
}

// givenActorFork asks the client not to wait out a rate limit itself,
// so awaitForkRateLimit alone paces the fork requests.
func TestGivenActorFork_ForkRequestDoesNotWaitOutRateLimits(t *testing.T) {
	outsider := &fakeForkSCM{userForkOwner: "fstest-outsider"}
	w := &world.World{RepoOwner: "org", RepoName: "repo", OutsiderSCM: outsider}
	require.NoError(t, givenActorFork(w, actorOutsider))
	assert.True(t, outsider.createUserForkNoWait)
}

// fakeForkSCM implements scm.Driver for fork step unit tests.
type fakeForkSCM struct {
	forkRepo           string
	prNumber           int
	createForkCalled   bool
	createForkName     string // records the forkName arg passed to CreateFork
	createForkCalls    int
	createBranchCalled bool
	commitToForkCalled bool
	createForkPRCalled bool
	createForkErr      error
	createBranchErr    error
	commitToForkErr    error
	createForkPRErr    error
	addedLabels        []addedLabelRecord
	addIssueLabelsErr  error

	// getDefaultBranchFailures controls how many times GetDefaultBranch
	// returns an error before succeeding. Each call decrements the
	// counter; when it reaches 0, GetDefaultBranch returns success.
	// A value of -1 means GetDefaultBranch always fails.
	getDefaultBranchFailures int
	getDefaultBranchCalls    int

	// getBranchRefFailures controls how many times GetBranchRef returns
	// an error before succeeding. Works the same way as
	// getDefaultBranchFailures: each call decrements the counter;
	// when it reaches 0, GetBranchRef returns a SHA. A value of -1
	// means GetBranchRef always fails.
	getBranchRefFailures int
	getBranchRefCalls    int

	// createBranchFailures controls how many times CreateBranch
	// returns a replication error before succeeding. Each call
	// decrements the counter; when it reaches 0, CreateBranch
	// returns success. A value of -1 means CreateBranch always fails.
	createBranchFailures   int
	createBranchCalls      int
	createBranchReplicaErr error // error to return on replication failures

	// createForkFailures controls how many times CreateFork returns
	// a name-collision error before succeeding. Each call decrements
	// the counter; when it reaches 0, CreateFork returns success. A
	// value of -1 means CreateFork always fails with the collision.
	createForkFailures     int
	createForkCollisionErr error // error to return on name-collision failures

	// CreateUserFork behaviour: the fork owner returned (the
	// authenticated user's login) and an optional error.
	userForkOwner        string
	createUserForkCalled bool
	createUserForkCalls  int
	createUserForkNoWait bool
	createUserForkErr    error
	// createUserForkFailures, when positive, limits createUserForkErr
	// to that many calls; later calls succeed. Zero means every call
	// returns createUserForkErr.
	createUserForkFailures int
}

func (f *fakeForkSCM) CreateUserFork(ctx context.Context, _, repo string) (string, string, error) {
	f.createUserForkCalled = true
	f.createUserForkNoWait = forge.RateLimitWaitDisabled(ctx)
	f.createUserForkCalls++
	if f.createUserForkErr != nil &&
		(f.createUserForkFailures == 0 || f.createUserForkCalls <= f.createUserForkFailures) {
		return "", "", f.createUserForkErr
	}
	return f.userForkOwner, repo, nil
}

type addedLabelRecord struct {
	owner  string
	repo   string
	number int
	label  string
}

func (f *fakeForkSCM) CreateFork(_ context.Context, _, _, forkName string) (string, error) {
	f.createForkCalled = true
	f.createForkName = forkName
	f.createForkCalls++
	if f.createForkErr != nil {
		return "", f.createForkErr
	}
	// Support counted name-collision failures for retry tests.
	if f.createForkCollisionErr != nil {
		if f.createForkFailures == -1 {
			return "", f.createForkCollisionErr
		}
		if f.createForkFailures > 0 {
			f.createForkFailures--
			return "", f.createForkCollisionErr
		}
	}
	if f.forkRepo != "" {
		return f.forkRepo, nil
	}
	return forkName, nil
}

func (f *fakeForkSCM) CommitFileToFork(_ context.Context, _, _, _, _, _ string, _ []byte) error {
	f.commitToForkCalled = true
	if f.commitToForkErr != nil {
		return f.commitToForkErr
	}
	return nil
}

func (f *fakeForkSCM) CreateForkChangeProposal(_ context.Context, _, _, _, _, _, _, _, _ string) (*forge.ChangeProposal, error) {
	f.createForkPRCalled = true
	if f.createForkPRErr != nil {
		return nil, f.createForkPRErr
	}
	return &forge.ChangeProposal{Number: f.prNumber, Head: "test-branch"}, nil
}

func (f *fakeForkSCM) ListPullRequestCommits(context.Context, string, string, int) ([]string, error) {
	return nil, nil
}

func (f *fakeForkSCM) ListPullRequestReviews(context.Context, string, string, int) ([]forge.PullRequestReview, error) {
	return nil, nil
}

// Unused scm.Driver methods -- required for interface satisfaction.

func (f *fakeForkSCM) CreateIssue(context.Context, string, string, string, string, ...string) (*forge.Issue, error) {
	return nil, nil
}

func (f *fakeForkSCM) AddIssueLabels(_ context.Context, owner, repo string, number int, labels ...string) error {
	if f.addIssueLabelsErr != nil {
		return f.addIssueLabelsErr
	}
	for _, l := range labels {
		f.addedLabels = append(f.addedLabels, addedLabelRecord{owner: owner, repo: repo, number: number, label: l})
	}
	return nil
}
func (f *fakeForkSCM) EnsureLabel(context.Context, string, string, string) error {
	return nil
}

func (f *fakeForkSCM) AddComment(context.Context, string, string, int, string) (*forge.IssueComment, error) {
	return nil, nil
}

func (f *fakeForkSCM) GetIssue(context.Context, string, string, int) (*forge.Issue, error) {
	return nil, nil
}

func (f *fakeForkSCM) ListOpenIssues(context.Context, string, string, ...string) ([]forge.Issue, error) {
	return nil, nil
}

func (f *fakeForkSCM) GetFileContent(context.Context, string, string, string) ([]byte, error) {
	return nil, nil
}

func (f *fakeForkSCM) GetFileContentAtRef(context.Context, string, string, string, string) ([]byte, error) {
	return nil, nil
}

func (f *fakeForkSCM) CommitFile(context.Context, string, string, string, string, []byte) error {
	return nil
}

func (f *fakeForkSCM) CreateBranch(_ context.Context, _, _, _ string) error {
	f.createBranchCalled = true
	f.createBranchCalls++
	if f.createBranchErr != nil {
		return f.createBranchErr
	}
	// Support counted replication failures for retry tests.
	if f.createBranchReplicaErr != nil {
		if f.createBranchFailures == -1 {
			return f.createBranchReplicaErr
		}
		if f.createBranchFailures > 0 {
			f.createBranchFailures--
			return f.createBranchReplicaErr
		}
	}
	return nil
}

func (f *fakeForkSCM) CommitFileToBranch(context.Context, string, string, string, string, string, []byte) error {
	return nil
}

func (f *fakeForkSCM) CreateChangeProposal(context.Context, string, string, string, string, string, string) (*forge.ChangeProposal, error) {
	return nil, nil
}

func (f *fakeForkSCM) SubmitPullRequestReview(context.Context, string, string, int, string) error {
	return nil
}

func (f *fakeForkSCM) CloseIssue(context.Context, string, string, int) error {
	return nil
}

func (f *fakeForkSCM) DeleteBranch(context.Context, string, string, string) error {
	return nil
}

func (f *fakeForkSCM) DeleteRepo(context.Context, string, string) error {
	return nil
}

func (f *fakeForkSCM) CreateRepo(context.Context, string, string, string) error {
	return nil
}

func (f *fakeForkSCM) ListOpenChangeProposals(context.Context, string, string) ([]forge.ChangeProposal, error) {
	return nil, nil
}

func (f *fakeForkSCM) ListComments(context.Context, string, string, int) ([]forge.IssueComment, error) {
	return nil, nil
}

func (f *fakeForkSCM) EnsureRepoPublic(context.Context, string, string) error {
	return nil
}

func (f *fakeForkSCM) GetDefaultBranch(context.Context, string, string) (string, error) {
	f.getDefaultBranchCalls++
	if f.getDefaultBranchFailures == -1 {
		return "", fmt.Errorf("github api: 409 Git Repository is empty")
	}
	if f.getDefaultBranchFailures > 0 {
		f.getDefaultBranchFailures--
		return "", fmt.Errorf("github api: 409 Git Repository is empty")
	}
	return "main", nil
}

func (f *fakeForkSCM) GetBranchRef(context.Context, string, string, string) (string, error) {
	f.getBranchRefCalls++
	if f.getBranchRefFailures == -1 {
		return "", fmt.Errorf("github api: 409 Git Repository is empty")
	}
	if f.getBranchRefFailures > 0 {
		f.getBranchRefFailures--
		return "", fmt.Errorf("github api: 409 Git Repository is empty")
	}
	return "abc123", nil
}
func (f *fakeForkSCM) ListIssueReactions(context.Context, string, string, int) ([]forge.Reaction, error) {
	return nil, nil
}

// givenActorFork passes the process deadline: once it has passed, a
// rate-limited fork makes one request and fails as infrastructure.
// Not parallel: it rewrites the package-level processStart.
func TestGivenActorFork_RateLimitedPastDeadlineFailsOnce(t *testing.T) {
	saved := processStart
	t.Cleanup(func() { processStart = saved })
	processStart = time.Now().Add(-forkRateLimitWaitsEndBy)

	outsider := &fakeForkSCM{createUserForkErr: forkRateLimitErr(0)}
	var logs []string
	w := &world.World{RepoOwner: "org", RepoName: "repo", OutsiderSCM: outsider, Logf: func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}}
	start := time.Now()
	err := givenActorFork(w, actorOutsider)
	require.Error(t, err)
	assert.Equal(t, []string{"[fork] the outsider's fork request was rate limited 28m0s after the test binary started"}, logs)
	assert.Less(t, time.Since(start), 10*time.Second, "no wait past the deadline")
	assert.Equal(t, 1, outsider.createUserForkCalls)
	assert.Contains(t, err.Error(), "fork creation still rate limited after 1 attempt over")
	assert.Equal(t, behaviourfail.Infrastructure, failclass.Classify(err))
	assert.Nil(t, w.ForkSCM)
}
