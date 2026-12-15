package steps

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/world"
)

// This file answers the reaction-probe review threads of PR #10458 on
// top of the frozen acceptance scenario
// (cleanup_context_prep_reads_test.go), whose outer assertions —
// cleanup returns within the ceiling and commits nothing — hold
// whether or not the probe read ran. Here the probe itself is pinned:
// a recording wrapper around blockingCleanupSCM captures every config
// read the cleanup context unblocks, so the test fails when cleanup
// skips the probe entirely, and when it tries the disable's second
// read after the probe was cut. The cut probe's log line is asserted
// too: a failed read reports no reactions (fail-closed) but no longer
// passes silently. The transient-read wrappers below pin the retries:
// one blipping forge read on the probe or on the disable's own
// read-modify-commit is retried instead of skipping the reaction
// reset.

// probeReadRecordingSCM wraps blockingCleanupSCM so every config read
// is recorded with the error the cleanup context unblocked it with.
// Only GetFileContent is intercepted; every other scm.Driver method
// keeps blockingCleanupSCM's (and fakeCleanupSCM's) behaviour.
type probeReadRecordingSCM struct {
	*blockingCleanupSCM
	mu    sync.Mutex
	reads []error
}

// GetFileContent blocks until ctx is done (blockingCleanupSCM), then
// records the error it returned before passing it on.
func (f *probeReadRecordingSCM) GetFileContent(ctx context.Context, owner, repo, path string) ([]byte, error) {
	data, err := f.blockingCleanupSCM.GetFileContent(ctx, owner, repo, path)
	f.mu.Lock()
	f.reads = append(f.reads, err)
	f.mu.Unlock()
	return data, err
}

// recordedReads snapshots the reads that have returned so far.
func (f *probeReadRecordingSCM) recordedReads() []error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]error(nil), f.reads...)
}

// TestCleanupScenario_ReactionProbeReadRunsAndIsCutAtTheCeiling pins
// the reaction probe itself, not just the cleanup's outer shape: with
// the forge blocking every config read, the bound shrunk, and a bare
// world whose only cleanup-time config read is the reaction probe,
// exactly one read runs, the cleanup ceiling cuts it, the failure is
// logged at the cleanup call site, and nothing is committed. Zero
// reads means cleanup skipped the probe and would never detect
// reaction settings a scenario left behind; a second read means
// cleanup attempted the disable after the probe was cut.
func TestCleanupScenario_ReactionProbeReadRunsAndIsCutAtTheCeiling(t *testing.T) {
	prev := cleanupContextTimeout
	cleanupContextTimeout = 100 * time.Millisecond
	t.Cleanup(func() { cleanupContextTimeout = prev })

	// A config with reaction notifications on — the world the reaction
	// cleanup section exists for. The blocking forge never serves it;
	// what matters is that the probe reads at all, on the cleanup
	// context.
	scm := &probeReadRecordingSCM{blockingCleanupSCM: &blockingCleanupSCM{&fakeCleanupSCM{
		fileContent: slotConfig(t, func(c config.PerRepoConfigWriter) {
			c.SetStatusNotifications(&config.StatusNotificationConfig{
				Comment:  config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
				Reaction: config.ReactionNotificationConfig{Start: "enabled", Completion: "enabled"},
			})
		}),
	}}}
	var logs []string
	w := &world.World{
		Org: "org", RepoOwner: "org", RepoName: "repo", SCM: scm,
		Logf: func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
	}

	elapsed := requireCompletesWithin(t, "CleanupScenario", 2*time.Second, func() {
		CleanupScenario(context.Background(), w)
	})
	assert.Less(t, elapsed, time.Second, "the blocked probe read is cut at the ceiling, not waited out")
	reads := scm.recordedReads()
	require.Len(t, reads, 1,
		"the reaction probe's config read must run exactly once: zero reads means cleanup skipped the probe and never detects reaction settings left by the scenario; more than one means cleanup tried another config read (the disable) after the probe was cut")
	assert.ErrorIs(t, reads[0], context.DeadlineExceeded, "the probe's read is cut by the cleanup ceiling")
	assert.False(t, scm.commitFileCalled, "the cut probe reads as no reactions; no disable is committed")
	assert.Contains(t, strings.Join(logs, "\n"), "behaviour cleanup: probe reaction notifications",
		"the cut probe is logged at the cleanup call site, not silent")
}

// transientFirstReadSCM wraps fakeCleanupSCM so the first config read
// fails with the given transient error and every later read serves the
// fixture: the forge that blips once (429, 5xx, EOF) and then works.
// Only GetFileContent is intercepted; every other scm.Driver method
// keeps fakeCleanupSCM's behaviour.
type transientFirstReadSCM struct {
	*fakeCleanupSCM
	failFirstWith error
	mu            sync.Mutex
	served        bool
}

// GetFileContent fails the first call with the transient error, then
// delegates to the serving fake.
func (f *transientFirstReadSCM) GetFileContent(ctx context.Context, owner, repo, path string) ([]byte, error) {
	f.mu.Lock()
	first := !f.served
	f.served = true
	f.mu.Unlock()
	if first {
		return nil, f.failFirstWith
	}
	return f.fakeCleanupSCM.GetFileContent(ctx, owner, repo, path)
}

// TestCleanupScenario_ReactionProbeRetriesTransientReadError pins the
// probe's retry behaviour: one transient forge error on the probe's
// config read (429, 5xx, EOF) must not skip the reaction reset — the
// read is idempotent, so it is retried through cleanupRetry like the
// guarded steps' preparatory reads, and the disable still commits. A
// probe cut at the cleanup ceiling is a different failure (not
// transient, fails fast) and stays pinned by the cut test above.
func TestCleanupScenario_ReactionProbeRetriesTransientReadError(t *testing.T) {
	speedUpCleanupRetries(t)

	// A config with reaction notifications on — the world the reaction
	// cleanup section exists for — behind a forge whose first config
	// read blips with a transient error.
	scm := &transientFirstReadSCM{
		fakeCleanupSCM: &fakeCleanupSCM{
			fileContent: slotConfig(t, func(c config.PerRepoConfigWriter) {
				c.SetStatusNotifications(&config.StatusNotificationConfig{
					Comment:  config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
					Reaction: config.ReactionNotificationConfig{Start: "enabled", Completion: "enabled"},
				})
			}),
		},
		failFirstWith: &fakeTransientError{msg: "connection reset by peer"},
	}
	var logs []string
	w := &world.World{
		Org: "org", RepoOwner: "org", RepoName: "repo", SCM: scm,
		Logf: func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
	}
	w.LeaseOwned = func(context.Context) (bool, error) { return true, nil }

	CleanupScenario(context.Background(), w)

	require.Len(t, scm.commits, 1,
		"the transient probe read is retried instead of skipping the reset, so the reaction disable still commits")
	rec := scm.commits[0]
	assert.Equal(t, filepath.Join(".fullsend", "config.yaml"), rec.path)
	parsed, err := config.ParsePerRepoConfigWriter(rec.content)
	require.NoError(t, err)
	assert.Nil(t, parsed.StatusNotifications(), "the committed config no longer carries status_notifications")
	joined := strings.Join(logs, "\n")
	assert.Contains(t, joined, "probe reaction notifications: transient error (attempt 1/3",
		"the blipped read goes through cleanupRetry, the same retry path the guarded cleanup steps use")
	assert.NotContains(t, joined, "behaviour cleanup: probe reaction notifications: reading config:",
		"a transient error the retry repairs is not logged as a failed probe")
}

// transientReadAtSCM wraps fakeCleanupSCM so one chosen config read
// fails with the given transient error and every other read serves the
// fixture. The reaction cleanup reads the config twice when reactions
// are on (the probe, then the disable's read-modify-commit), so
// failing a later read pins the disable's own retry, distinct from the
// probe's.
type transientReadAtSCM struct {
	*fakeCleanupSCM
	failRead int // 1-based config-read number that fails
	failWith error
	mu       sync.Mutex
	reads    int
}

// GetFileContent fails the chosen call with the transient error, and
// delegates every other call to the serving fake.
func (f *transientReadAtSCM) GetFileContent(ctx context.Context, owner, repo, path string) ([]byte, error) {
	f.mu.Lock()
	f.reads++
	n := f.reads
	f.mu.Unlock()
	if n == f.failRead {
		return nil, f.failWith
	}
	return f.fakeCleanupSCM.GetFileContent(ctx, owner, repo, path)
}

// TestCleanupScenario_ReactionDisableRetriesTransientReadError pins the
// disable's own retry behaviour: the probe read succeeds, and one
// transient forge error on the disable's read-modify-commit (429, 5xx,
// EOF) must not skip the reset either — the disable runs through
// guardedCleanupRetry like every other config-restoring step, so the
// read is retried and the disable commit still lands. A lost lease is a
// different failure (not transient, ends the retries) and stays pinned
// by the lease-guard tests.
func TestCleanupScenario_ReactionDisableRetriesTransientReadError(t *testing.T) {
	speedUpCleanupRetries(t)

	// A config with reaction notifications on — the world the reaction
	// cleanup section exists for — behind a forge whose second config
	// read (the disable's) blips with a transient error.
	scm := &transientReadAtSCM{
		fakeCleanupSCM: &fakeCleanupSCM{
			fileContent: slotConfig(t, func(c config.PerRepoConfigWriter) {
				c.SetStatusNotifications(&config.StatusNotificationConfig{
					Comment:  config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
					Reaction: config.ReactionNotificationConfig{Start: "enabled", Completion: "enabled"},
				})
			}),
		},
		failRead: 2,
		failWith: &fakeTransientError{msg: "connection reset by peer"},
	}
	var logs []string
	w := &world.World{
		Org: "org", RepoOwner: "org", RepoName: "repo", SCM: scm,
		Logf: func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
	}
	w.LeaseOwned = func(context.Context) (bool, error) { return true, nil }

	CleanupScenario(context.Background(), w)

	require.Len(t, scm.commits, 1,
		"the transient disable read is retried instead of skipping the reset, so the reaction disable still commits")
	rec := scm.commits[0]
	assert.Equal(t, filepath.Join(".fullsend", "config.yaml"), rec.path)
	parsed, err := config.ParsePerRepoConfigWriter(rec.content)
	require.NoError(t, err)
	assert.Nil(t, parsed.StatusNotifications(), "the committed config no longer carries status_notifications")
	joined := strings.Join(logs, "\n")
	assert.Contains(t, joined, "disable reaction notifications: transient error (attempt 1/3",
		"the blipped disable read goes through guardedCleanupRetry, the same retry path the other config restores use")
	assert.NotContains(t, joined, "behaviour cleanup: disable reaction notifications: reading config:",
		"a transient error the retry repairs is not logged as a failed disable")
}
