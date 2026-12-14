package suite

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/world"
)

// Acceptance test for #10244's cleanup criterion: when the
// scenario's context is already cancelled when the After hook runs,
// scenario cleanup still verifies lease ownership and mutates under a
// context detached from the cancelled one and bounded by its own
// deadline, so lease-verified cleanup completes as it does today.
//
// It drives afterScenario — the godog After hook the behaviour suite
// registers, the entry point that owns cleanup — directly, the way the
// neighbouring TestAfterScenario tests do. Everything it asserts is
// behaviour: the contexts the ownership checks and the cleanup mutations
// actually ran on, and what got cleaned. On the base state cleanup runs
// on fresh context.Background() contexts: nothing is detached (that much
// survives), but nothing is bounded either, so a cancelled scenario
// yields no cleanup contract at all — the test fails on the missing
// bound, the ownership check having no deadline of its own to run under.

// detachedCleanupDriver is a fake leasing driver that always verifies
// ownership and records the context each StillOwnsLease check ran on.
type detachedCleanupDriver struct {
	*fakeLeaseDriver

	mu     sync.Mutex
	seen   context.Context
	checks int
}

func (d *detachedCleanupDriver) StillOwnsLease(ctx context.Context, org, repo string) (bool, error) {
	d.mu.Lock()
	d.seen = ctx
	d.checks++
	d.mu.Unlock()
	// Like the real StillOwnsLease: a check on a done context fails with
	// that context's error instead of answering.
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return true, nil
}

func (d *detachedCleanupDriver) lastCheckCtx() context.Context {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.seen
}

func (d *detachedCleanupDriver) checkCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.checks
}

// detachedCleanupSCM records, for every cleanup mutation it is asked to
// make, whether it ran on a context that is live and bounded by its own
// deadline — and refuses (like the HTTP transport would) on a context
// that is already done, so a cleanup that inherited the cancelled
// scenario context fails instead of silently mutating.
type detachedCleanupSCM struct {
	recordingSCM

	mu                  sync.Mutex
	sawLiveBounded      bool
	sawDoneOrNoDeadline bool
}

func (s *detachedCleanupSCM) accepts(ctx context.Context) error {
	_, bounded := ctx.Deadline()
	live := ctx.Err() == nil
	s.mu.Lock()
	if bounded && live {
		s.sawLiveBounded = true
	} else {
		s.sawDoneOrNoDeadline = true
	}
	s.mu.Unlock()
	return ctx.Err()
}

func (s *detachedCleanupSCM) CloseIssue(ctx context.Context, owner, repo string, number int) error {
	if err := s.accepts(ctx); err != nil {
		return err
	}
	return s.recordingSCM.CloseIssue(ctx, owner, repo, number)
}

func (s *detachedCleanupSCM) DeleteBranch(ctx context.Context, owner, repo, branch string) error {
	if err := s.accepts(ctx); err != nil {
		return err
	}
	return s.recordingSCM.DeleteBranch(ctx, owner, repo, branch)
}

func (s *detachedCleanupSCM) DeleteRepo(ctx context.Context, owner, repo string) error {
	if err := s.accepts(ctx); err != nil {
		return err
	}
	return s.recordingSCM.DeleteRepo(ctx, owner, repo)
}

func (s *detachedCleanupSCM) CommitFile(ctx context.Context, owner, repo, path, message string, content []byte) error {
	if err := s.accepts(ctx); err != nil {
		return err
	}
	return s.recordingSCM.CommitFile(ctx, owner, repo, path, message, content)
}

func (s *detachedCleanupSCM) everyMutationLiveAndBounded() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sawLiveBounded && !s.sawDoneOrNoDeadline
}

// TestAfterScenario_CancelledScenarioContext_CleanupRunsDetachedAndBounded
// pins the cleanup criterion: the scenario timed out (its context is cancelled) before
// the After hook ran, and cleanup still completes — every ownership
// check and every name-based mutation running under a context detached
// from the cancelled scenario context and carrying its own deadline.
func TestAfterScenario_CancelledScenarioContext_CleanupRunsDetachedAndBounded(t *testing.T) {
	scm := &detachedCleanupSCM{}
	var logs []string
	w := leasedWorldWithResources(&scm.recordingSCM)
	// The fixture stored the embedded *recordingSCM, which would take
	// every cleanup call itself and never dispatch to the wrapper's
	// overridden methods: rebind the world to the wrapper (the same
	// recordingSCM underneath) so the mutations under test route
	// through detachedCleanupSCM and their contexts are recorded.
	w.SCM = scm
	w.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	driver := &detachedCleanupDriver{fakeLeaseDriver: &fakeLeaseDriver{fakeDriver: newFakeDriver(1)}}

	// The scenario timed out before the After hook ran.
	scenarioCtx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := afterScenario(world.WithWorld(scenarioCtx, w), driver, nil)

	// The hook's own error is only deallocation; cleanup failures are
	// logged. What must hold is the cleanup contract:
	require.NoError(t, err)
	assert.Contains(t, scm.recordingSCM.mutations, "close halfsend-05/test-repo-01#7",
		"lease-verified cleanup mutations still complete under a cancelled scenario context")
	assert.Contains(t, scm.recordingSCM.mutations, "delete-branch halfsend-05/test-repo-01:agent/7-fix")
	assert.Contains(t, scm.recordingSCM.mutations, "delete-repo halfsend-05/test-repo-01-fork")
	assert.Equal(t, []string{"halfsend-05/test-repo-01"}, driver.released,
		"the lease is still released after cleanup")

	seen := driver.lastCheckCtx()
	require.NotNil(t, seen, "cleanup verified lease ownership")
	assert.Greater(t, driver.checkCount(), 1, "ownership is verified per mutation, not once")
	assert.NoError(t, seen.Err(), "the ownership check ran on a live context, not the cancelled scenario one")
	_, bounded := seen.Deadline()
	assert.True(t, bounded, "the ownership check ran under a context bounded by its own deadline")

	assert.True(t, scm.everyMutationLiveAndBounded(),
		"every cleanup mutation ran on a live context with its own deadline, detached from the cancelled scenario context")
	for _, line := range logs {
		assert.NotContains(t, line, "context canceled",
			"cleanup must not fail on the inherited scenario cancellation: %s", line)
	}
}
