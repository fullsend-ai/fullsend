package steps

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestCleanupScenario_TruncatedByOwnBoundFailsClosed pins the
// fail-closed half of the cleanupContextTimeout claim: a sweep that
// outlives its bound is cut mid-mutation — every guarded mutation is
// refused at the entry gate and logged, nothing reaches the SCM driver,
// and local cleanup still runs.
func TestCleanupScenario_TruncatedByOwnBoundFailsClosed(t *testing.T) {
	prev := cleanupContextTimeout
	// A deadline in the past, so the cleanup context is cancelled
	// synchronously the moment CleanupScenario builds it: the sweep runs
	// entirely past its bound, exactly the pathologically slow sweep the
	// comment describes.
	cleanupContextTimeout = -time.Millisecond
	t.Cleanup(func() { cleanupContextTimeout = prev })

	scm := &fakeCleanupSCM{}
	w, logs := leaseGuardWorld(t, scm)
	w.LeaseOwned = func(context.Context) (bool, error) { return true, nil }
	jiraDir := w.JiraConfigDir

	CleanupScenario(context.Background(), w)

	assertNoMutations(t, scm)
	assert.True(t, w.GatewayConfigOverridden, "the truncated sweep leaves the gateway override in place, not recorded as done")
	assert.NoFileExists(t, jiraDir, "local cleanup still runs on the truncated sweep")
	joined := strings.Join(*logs, "\n")
	assert.Contains(t, joined, "behaviour cleanup: close issue #7: ownership check not run; the caller's context is done: context deadline exceeded",
		"the guarded issue close is refused at the entry gate and skipped, logged as the cut")
	assert.Contains(t, joined, "behaviour cleanup: delete fork repo org/test-repo-01-fork: ownership check not run; the caller's context is done: context deadline exceeded",
		"the guarded fork delete is refused at the entry gate and skipped, logged as the cut")
}
