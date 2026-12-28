package steps

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/world"
)

// Acceptance tests for #10369: the cleanup bound (cleanupContextTimeout)
// must cover the whole cleanup, preparatory forge reads included. Before
// this change the helpers that prepare the guarded mutations read the
// repo config on context.Background(), so a forge that blocks a config
// read until its context is cancelled held the After hook past its
// ceiling — the regression this file pins.
//
// blockingCleanupSCM is the shared fixture: a forge whose config read
// (GetFileContent) blocks until the context it was given is done and
// then fails with that context's error. A read on the cleanup context
// unblocks exactly when the ceiling cuts it; a read on
// context.Background(), as the preparatory reads did before this
// change, never returns — the hang the criteria describe.

// blockingCleanupSCM wraps fakeCleanupSCM so every config read blocks
// until its context is done. Every other scm.Driver method keeps
// fakeCleanupSCM's recording behaviour, so only the reads can hang.
type blockingCleanupSCM struct {
	*fakeCleanupSCM
}

// GetFileContent blocks until ctx is done and then returns ctx's
// error: the blocked-until-its-context-is-cancelled forge config read
// of the acceptance criteria.
func (f *blockingCleanupSCM) GetFileContent(ctx context.Context, _, _, _ string) ([]byte, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// expiredCleanupContext returns a cleanup context already past its
// deadline — the state cleanup's own context is in once the shrunk
// bound (shrunk the way cleanup_truncation_test.go shrinks it) has cut
// the sweep. A preparatory read on it must fail immediately with that
// context's error rather than hang on the blocked forge read.
func expiredCleanupContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), -time.Millisecond)
	t.Cleanup(cancel)
	return ctx
}

// assertPrepReadAbortsOnDoneCtx runs call — a cleanup helper with a
// preparatory config read behind it — on the expired cleanup context,
// against the blocking forge the helper reads through. The helper must
// return promptly with the context's error: the blocked forge read
// only ever returns to a cancelled context, so a helper that stays
// away is reading on a context that is never cancelled (the pre-fix
// context.Background()). It must also commit nothing: a preparatory
// read cut on the cleanup context fails its guarded step before any
// mutation, so a commit on the way out means the helper ignored its
// context's error.
func assertPrepReadAbortsOnDoneCtx(t *testing.T, name string, scm *blockingCleanupSCM, call func(ctx context.Context) error) {
	t.Helper()
	ctx := expiredCleanupContext(t)
	done := make(chan error, 1)
	go func() { done <- call(ctx) }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded,
			"%s must abort its preparatory config read with the cleanup context's error", name)
		assert.False(t, scm.commitFileCalled,
			"%s must not commit after its preparatory read was cut", name)
	case <-time.After(2 * time.Second):
		t.Fatalf("%s did not return on the expired cleanup context: its preparatory forge read hung, so it still reads on a context that is never cancelled", name)
	}
}

// requireCompletesWithin fails the test unless fn returns inside
// window, and reports how long fn took: the shape of a preparatory
// forge read hanging the After hook past its ceiling.
func requireCompletesWithin(t *testing.T, name string, window time.Duration, fn func()) time.Duration {
	t.Helper()
	done := make(chan time.Duration, 1)
	start := time.Now()
	go func() {
		fn()
		done <- time.Since(start)
	}()
	select {
	case elapsed := <-done:
		return elapsed
	case <-time.After(window):
		t.Fatalf("%s did not return within %v: a preparatory forge read that hangs holds the After hook past its ceiling", name, window)
	}
	return 0
}

// TestCleanupScenario_ReturnsWithinBoundWhenPreparatoryForgeReadsHang pins
// that the ceiling binds the whole cleanup. With a forge that
// blocks every config read until its context is cancelled, the bound
// shrunk the way cleanup_truncation_test.go shrinks it, and a scenario
// that leaves state needing restoration (the kill switch on),
// CleanupScenario returns within the bound: the hanging preparatory
// read is cut by the ceiling, not waited out, and nothing is committed
// on the blocked read's way out.
func TestCleanupScenario_ReturnsWithinBoundWhenPreparatoryForgeReadsHang(t *testing.T) {
	prev := cleanupContextTimeout
	cleanupContextTimeout = 50 * time.Millisecond
	t.Cleanup(func() { cleanupContextTimeout = prev })
	speedUpCleanupRetries(t)

	var logs []string
	scm := &blockingCleanupSCM{&fakeCleanupSCM{}}
	w := &world.World{
		Org:                 "org",
		RepoOwner:           "org",
		RepoName:            "repo",
		KillSwitchActivated: true,
		SCM:                 scm,
		Logf:                func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
	}

	elapsed := requireCompletesWithin(t, "CleanupScenario", 2*time.Second, func() {
		CleanupScenario(context.Background(), w)
	})
	assert.Less(t, elapsed, time.Second, "a hung preparatory read would hold cleanup past this hang ceiling; the cut itself is pinned by the deadline-exceeded log asserted below")
	assert.False(t, scm.commitFileCalled, "a cleanup cut at its ceiling must not commit anything")
	joined := strings.Join(logs, "\n")
	assert.Contains(t, joined, "deactivate kill switch", "the cut kill-switch preparatory read is logged as a failed cleanup step")
	assert.Contains(t, joined, "context deadline exceeded", "the preparatory read aborts with the cleanup context's error")
}

// TestCleanupScenario_ReactionProbeCutByCleanupContextCeiling pins the
// probe half of the reaction criterion: reactionsEnabledInConfig is
// itself a preparatory forge read. With the forge blocking every config
// read, the bound shrunk, and a scenario that leaves reaction
// notifications on, the probe must not hang the After hook: it is cut
// at the ceiling, reports no reactions, and no disable is committed.
func TestCleanupScenario_ReactionProbeCutByCleanupContextCeiling(t *testing.T) {
	prev := cleanupContextTimeout
	cleanupContextTimeout = 100 * time.Millisecond
	t.Cleanup(func() { cleanupContextTimeout = prev })

	// A scenario that left reaction notifications on: the world the
	// reaction cleanup section exists for. The blocking forge never
	// serves the content; what matters is that the probe's read returns
	// only to a cancelled context.
	scm := &blockingCleanupSCM{&fakeCleanupSCM{
		fileContent: slotConfig(t, func(c config.PerRepoConfigWriter) {
			c.SetStatusNotifications(&config.StatusNotificationConfig{
				Comment:  config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
				Reaction: config.ReactionNotificationConfig{Start: "enabled", Completion: "enabled"},
			})
		}),
	}}
	w := &world.World{Org: "org", RepoOwner: "org", RepoName: "repo", SCM: scm}

	elapsed := requireCompletesWithin(t, "CleanupScenario", 2*time.Second, func() {
		CleanupScenario(context.Background(), w)
	})
	assert.Less(t, elapsed, time.Second, "a blocked probe read would hold cleanup past this hang ceiling; the cut itself is pinned by the recorded read in TestCleanupScenario_ReactionProbeReadRunsAndIsCutAtTheCeiling")
	assert.False(t, scm.commitFileCalled, "the cut probe reads as no-reactions before any disable commit")
}

// TestDisableReactionNotifications_PrepReadAbortsOnExpiredCleanupContext
// pins the disable half of the reaction criterion:
// DisableReactionNotifications' preparatory config read aborts promptly
// with the cleanup context's error instead of hanging on the forge
// read.
func TestDisableReactionNotifications_PrepReadAbortsOnExpiredCleanupContext(t *testing.T) {
	t.Parallel()

	scm := &blockingCleanupSCM{&fakeCleanupSCM{}}
	w := &world.World{
		Org:       "org",
		RepoOwner: "org",
		RepoName:  "repo",
		SCM:       scm,
	}
	assertPrepReadAbortsOnDoneCtx(t, "DisableReactionNotifications", scm, func(ctx context.Context) error {
		return DisableReactionNotifications(ctx, w)
	})
}

// TestDeactivateKillSwitch_PrepReadAbortsOnExpiredCleanupContext pins
// the kill-switch criterion for config.yaml: when
// DeactivateKillSwitch runs from cleanup on an expired cleanup context,
// its preparatory config read aborts promptly with the cleanup
// context's error instead of hanging.
func TestDeactivateKillSwitch_PrepReadAbortsOnExpiredCleanupContext(t *testing.T) {
	t.Parallel()

	scm := &blockingCleanupSCM{&fakeCleanupSCM{}}
	w := &world.World{
		Org:       "org",
		RepoOwner: "org",
		RepoName:  "repo",
		SCM:       scm,
	}
	assertPrepReadAbortsOnDoneCtx(t, "DeactivateKillSwitch", scm, func(ctx context.Context) error {
		return DeactivateKillSwitch(ctx, w)
	})
}

// TestDeactivateKillSwitchBase_PrepReadAbortsOnExpiredCleanupContext
// pins the kill-switch criterion for config.base.yaml: when
// DeactivateKillSwitchBase runs from cleanup on an expired cleanup
// context, its preparatory config read aborts promptly with the
// cleanup context's error instead of hanging.
func TestDeactivateKillSwitchBase_PrepReadAbortsOnExpiredCleanupContext(t *testing.T) {
	t.Parallel()

	scm := &blockingCleanupSCM{&fakeCleanupSCM{}}
	w := &world.World{
		Org:       "org",
		RepoOwner: "org",
		RepoName:  "repo",
		SCM:       scm,
	}
	assertPrepReadAbortsOnDoneCtx(t, "DeactivateKillSwitchBase", scm, func(ctx context.Context) error {
		return DeactivateKillSwitchBase(ctx, w)
	})
}

// TestDisableOwnersAuth_PrepReadAbortsOnExpiredCleanupContext pins the
// OWNERS-auth criterion: when the OWNERS-auth cleanup runs
// (cleanupOwnersAuth → disableOwnersAuth) on an expired cleanup
// context, the preparatory config read aborts promptly with the cleanup
// context's error instead of hanging.
func TestDisableOwnersAuth_PrepReadAbortsOnExpiredCleanupContext(t *testing.T) {
	t.Parallel()

	scm := &blockingCleanupSCM{&fakeCleanupSCM{}}
	w := &world.World{
		Org:       "org",
		RepoOwner: "org",
		RepoName:  "repo",
		SCM:       scm,
	}
	assertPrepReadAbortsOnDoneCtx(t, "disableOwnersAuth", scm, func(ctx context.Context) error {
		return disableOwnersAuth(ctx, w)
	})
}

// TestRestoreRuntime_PrepReadAbortsOnExpiredCleanupContext pins the
// restore criterion for RestoreRuntime: when RestoreRuntime runs from
// cleanup on an expired cleanup context, its preparatory config
// read — through the shared readPerRepoConfig helper — aborts
// promptly with the cleanup context's error instead of hanging.
func TestRestoreRuntime_PrepReadAbortsOnExpiredCleanupContext(t *testing.T) {
	t.Parallel()

	scm := &blockingCleanupSCM{&fakeCleanupSCM{}}
	w := &world.World{
		Org:       "org",
		RepoOwner: "org",
		RepoName:  "repo",
		SCM:       scm,
	}
	assertPrepReadAbortsOnDoneCtx(t, "RestoreRuntime", scm, func(ctx context.Context) error {
		return RestoreRuntime(ctx, w)
	})
}

// TestRestoreAllowedResources_PrepReadAbortsOnExpiredCleanupContext
// pins the restore criterion for RestoreAllowedResources: when
// RestoreAllowedResources runs from cleanup on an expired cleanup
// context, its preparatory config read aborts promptly with the cleanup
// context's error instead of hanging.
func TestRestoreAllowedResources_PrepReadAbortsOnExpiredCleanupContext(t *testing.T) {
	t.Parallel()

	scm := &blockingCleanupSCM{&fakeCleanupSCM{}}
	w := &world.World{
		Org:       "org",
		RepoOwner: "org",
		RepoName:  "repo",
		SCM:       scm,
	}
	assertPrepReadAbortsOnDoneCtx(t, "RestoreAllowedResources", scm, func(ctx context.Context) error {
		return RestoreAllowedResources(ctx, w)
	})
}

// TestRestoreAgents_PrepReadAbortsOnExpiredCleanupContext pins the
// restore criterion for RestoreAgents: when RestoreAgents runs from
// cleanup on an expired cleanup context, its preparatory config read
// aborts promptly with the cleanup context's error instead of hanging.
func TestRestoreAgents_PrepReadAbortsOnExpiredCleanupContext(t *testing.T) {
	t.Parallel()

	scm := &blockingCleanupSCM{&fakeCleanupSCM{}}
	w := &world.World{
		Org:       "org",
		RepoOwner: "org",
		RepoName:  "repo",
		SCM:       scm,
	}
	assertPrepReadAbortsOnDoneCtx(t, "RestoreAgents", scm, func(ctx context.Context) error {
		return RestoreAgents(ctx, w)
	})
}
