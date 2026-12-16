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
// reset, and the exhaustion wrappers pin the terminal path: a forge
// whose config reads never come back runs the retries out, logs the
// skip exactly once at the cleanup call site, and commits nothing.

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

// TestCleanupScenario_ReactionProbeRetriesTransientReadError pins the
// probe's retry behaviour: one transient forge error on the probe's
// config read (429, 5xx, EOF) must not skip the reaction reset — the
// read is idempotent, so it is retried through cleanupRetry like the
// guarded steps' preparatory reads, and the disable still commits. The
// retry is counted through the fixture, so a rewording of the
// transient-error logging does not break the pin. A
// probe cut at the cleanup ceiling is a different failure (not
// transient, fails fast) and stays pinned by the cut test above.
func TestCleanupScenario_ReactionProbeRetriesTransientReadError(t *testing.T) {
	speedUpCleanupRetries(t)

	// A config with reaction notifications on — the world the reaction
	// cleanup section exists for — behind a forge whose first config
	// read blips with a transient error.
	scm := &transientReadAtSCM{
		fakeCleanupSCM: &fakeCleanupSCM{
			fileContent: slotConfig(t, func(c config.PerRepoConfigWriter) {
				c.SetStatusNotifications(&config.StatusNotificationConfig{
					Comment:  config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
					Reaction: config.ReactionNotificationConfig{Start: "enabled", Completion: "enabled"},
				})
			}),
		},
		failRead: 1,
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
		"the transient probe read is retried instead of skipping the reset, so the reaction disable still commits")
	rec := scm.commits[0]
	assert.Equal(t, filepath.Join(".fullsend", "config.yaml"), rec.path)
	parsed, err := config.ParsePerRepoConfigWriter(rec.content)
	require.NoError(t, err)
	assert.Nil(t, parsed.StatusNotifications(), "the committed config no longer carries status_notifications")
	joined := strings.Join(logs, "\n")
	assert.Equal(t, 3, scm.reads,
		"the blipped probe read runs exactly twice through cleanupRetry before the disable's single read: three config reads in all, counted through the fixture rather than through log wording")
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
// read is retried and the disable commit still lands. The retry is
// counted through the fixture, so a rewording of the transient-error
// logging does not break the pin. A lost lease is a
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
	assert.Equal(t, 3, scm.reads,
		"the probe reads once and the blipped disable read runs exactly twice through guardedCleanupRetry: three config reads in all, counted through the fixture rather than through log wording")
	assert.NotContains(t, joined, "behaviour cleanup: disable reaction notifications: reading config:",
		"a transient error the retry repairs is not logged as a failed disable")
}

// transientReadsFromSCM wraps fakeCleanupSCM so every config read from
// the given 1-based read number on fails with the given transient
// error: the forge whose config reads never come back. Reads are
// counted so the retry attempt counts are pinned through the fixture
// rather than through log wording. Only GetFileContent is intercepted;
// every other scm.Driver method keeps fakeCleanupSCM's behaviour.
type transientReadsFromSCM struct {
	*fakeCleanupSCM
	failFrom int // 1-based config-read number from which every read fails
	failWith error
	mu       sync.Mutex
	reads    int
}

// GetFileContent fails every call from failFrom on with the transient
// error, and delegates the earlier calls to the serving fake.
func (f *transientReadsFromSCM) GetFileContent(ctx context.Context, owner, repo, path string) ([]byte, error) {
	f.mu.Lock()
	f.reads++
	n := f.reads
	f.mu.Unlock()
	if n >= f.failFrom {
		return nil, f.failWith
	}
	return f.fakeCleanupSCM.GetFileContent(ctx, owner, repo, path)
}

// requireFailureLoggedOnceAfterRetries asserts the logging contract of
// an exhausted cleanup retry: the failure is logged exactly once, at
// the cleanup call site, and only after the retries ran out. The
// failure line is matched exactly (the call-site prefix and the wrapped
// read error), and every other line carrying the prefix counts as a
// retry line whatever wording the retry logging uses, so a rewording of
// the retry logging does not break the pin while a regression that
// logs the failure on every attempt fails the count.
func requireFailureLoggedOnceAfterRetries(t *testing.T, logs []string, desc string) {
	t.Helper()
	prefix := "behaviour cleanup: " + desc + ":"
	failure := prefix + " reading config: connection reset by peer"
	lastRetry, failureCount, failureAt := -1, 0, -1
	for i, line := range logs {
		switch {
		case strings.Contains(line, failure):
			failureCount++
			failureAt = i
		case strings.Contains(line, prefix):
			lastRetry = i
		}
	}
	assert.Equal(t, 1, failureCount,
		"the %s failure is logged exactly once at the cleanup call site, never per attempt", desc)
	require.NotEqual(t, -1, failureAt,
		"the %s failure is logged at the cleanup call site", desc)
	assert.Greater(t, failureAt, lastRetry,
		"the %s failure is logged only after the retries run out", desc)
}

// TestCleanupScenario_ReactionProbeRetriesExhausted pins the probe's
// terminal retry path: a forge whose config reads never come back
// drives the probe's cleanupRetry to exhaustion — all three attempts
// run, counted through the fixture — and the skip is logged exactly
// once at the cleanup call site, only after the retries run out.
// Nothing is committed: the failed probe reads as no reactions, so the
// disable never runs and the reset is skipped fail-closed.
func TestCleanupScenario_ReactionProbeRetriesExhausted(t *testing.T) {
	speedUpCleanupRetries(t)

	// A config with reaction notifications on — the world the reaction
	// cleanup section exists for — behind a forge whose every config
	// read fails transiently and never recovers.
	scm := &transientReadsFromSCM{
		fakeCleanupSCM: &fakeCleanupSCM{
			fileContent: slotConfig(t, func(c config.PerRepoConfigWriter) {
				c.SetStatusNotifications(&config.StatusNotificationConfig{
					Comment:  config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
					Reaction: config.ReactionNotificationConfig{Start: "enabled", Completion: "enabled"},
				})
			}),
		},
		failFrom: 1,
		failWith: &fakeTransientError{msg: "connection reset by peer"},
	}
	var logs []string
	w := &world.World{
		Org: "org", RepoOwner: "org", RepoName: "repo", SCM: scm,
		Logf: func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
	}

	CleanupScenario(context.Background(), w)

	assert.Equal(t, 3, scm.reads,
		"every probe attempt runs: cleanupRetry tries the read three times before giving up, counted through the fixture rather than through log wording")
	assert.False(t, scm.commitFileCalled,
		"the exhausted probe reads as no reactions, so the disable never runs and nothing is committed")
	requireFailureLoggedOnceAfterRetries(t, logs, "probe reaction notifications")
}

// TestCleanupScenario_ReactionDisableRetriesExhausted pins the
// disable's terminal retry path: the probe read succeeds (reactions
// on), and a forge whose config reads never come back from the
// disable's first read drives guardedCleanupRetry to exhaustion — all
// three attempts verify the lease and read, counted through the
// fixture — and the skip is logged exactly once at the cleanup call
// site, only after the retries run out. Nothing is committed: the
// reset is skipped fail-closed.
func TestCleanupScenario_ReactionDisableRetriesExhausted(t *testing.T) {
	speedUpCleanupRetries(t)

	// A config with reaction notifications on behind a forge that
	// serves the probe's read and fails every read after it, so the
	// disable's read-modify-commit never gets through.
	scm := &transientReadsFromSCM{
		fakeCleanupSCM: &fakeCleanupSCM{
			fileContent: slotConfig(t, func(c config.PerRepoConfigWriter) {
				c.SetStatusNotifications(&config.StatusNotificationConfig{
					Comment:  config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
					Reaction: config.ReactionNotificationConfig{Start: "enabled", Completion: "enabled"},
				})
			}),
		},
		failFrom: 2,
		failWith: &fakeTransientError{msg: "connection reset by peer"},
	}
	var logs []string
	w := &world.World{
		Org: "org", RepoOwner: "org", RepoName: "repo", SCM: scm,
		Logf: func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
	}
	w.LeaseOwned = func(context.Context) (bool, error) { return true, nil }

	CleanupScenario(context.Background(), w)

	assert.Equal(t, 4, scm.reads,
		"the probe reads once and every disable attempt reads: guardedCleanupRetry tries the disable three times before giving up, counted through the fixture rather than through log wording")
	assert.False(t, scm.commitFileCalled,
		"the exhausted disable skips the reset fail-closed and commits nothing")
	requireFailureLoggedOnceAfterRetries(t, logs, "disable reaction notifications")
}
