package steps

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/world"
)

// The deterministic step-side pin for the detached ownership check: once
// a guarded step's check has started, cancelling the step must not abort
// it. The client consults the retry guard after its send, the probe
// blocks inside that consult's ownership read, cancels the step's
// context while the read is in flight, and hands the check's own context
// out for the assertions: it stays live through the caller's
// cancellation, carries its own leaseVerifyTimeout bound, and the read
// completes with the lease verdict — so the already-sent mutation stands
// and nothing is replayed. A future change re-deriving the check context
// from the caller's (context.WithTimeout(ctx, ...)) fails here: the read
// would observe the cancellation and report the caller's error instead
// of the verdict, and the check context would read as done.
func TestRunnerSecretStep_CancelWhileOwnershipCheckInFlight_CheckCompletesOnItsOwnBound(t *testing.T) {
	var cancelMu sync.Mutex
	cancelStep := func() {} // set by the scenario's Before hook, before any step runs
	checkReport := make(chan context.Context, 1)
	client := &runnerSecretsProbeClient{script: func(ctx context.Context, c *runnerSecretsProbeClient) error {
		guard := forge.RetryGuard(ctx)
		if guard == nil {
			return errors.New("no retry guard on the mutation context")
		}
		// The ownership check blocks inside this consult: the probe that
		// backs World.LeaseOwned cancels the step's context while the
		// read is in flight, then answers with the lease verdict.
		if err := guard(ctx); err != nil {
			return fmt.Errorf("PUT repository secret: not replayed: %w", err)
		}
		return nil // the verdict is in: the already-sent mutation stands
	}}
	w := offlineRunnerSecretWorld(client)
	w.LeaseOwned = func(ctx context.Context) (bool, error) {
		cancelMu.Lock()
		cancel := cancelStep
		cancelMu.Unlock()
		cancel() // the caller is cancelled while the read is in flight
		select {
		case checkReport <- ctx: // reported once; later calls (a retry) find it full
		default:
		}
		if err := ctx.Err(); err != nil {
			// the check must not observe the caller's cancellation
			return false, err
		}
		return true, nil // the read completes on its own bound: the lease verdict
	}

	res := &leaseScenarioResult{}
	runLeaseScenario(t, res, "step cancelled while its ownership check is in flight", leaseCtxStepText, func(ctx context.Context) context.Context {
		ctx, cancel := context.WithCancel(ctx)
		cancelMu.Lock()
		cancelStep = cancel
		cancelMu.Unlock()
		return world.WithWorld(ctx, w)
	})

	// The scenario's result is asserted before the receive: a scenario
	// that fails before any ownership consult fails as its own error
	// instead of hanging on an empty channel, and a completed scenario
	// guarantees the consult reported (the step's only paths reach the
	// guard consult or fail with an error of their own), so the receive
	// never waits.
	require.NoError(t, res.scenarioErr,
		"the step completes: the check reported the lease verdict on its own bound, so the send that already went out stands")
	checkCtx := <-checkReport
	require.NoError(t, checkCtx.Err(),
		"the in-flight check's own context stays live: it must not observe the caller's cancellation")
	deadline, hasDeadline := checkCtx.Deadline()
	require.True(t, hasDeadline, "the check context must carry its own bound")
	assert.LessOrEqual(t, time.Until(deadline), leaseVerifyTimeout,
		"the check runs on its own leaseVerifyTimeout bound, not the caller's deadline")
	assert.Equal(t, 1, client.sendsMade(), "the mutation was sent exactly once")
	assert.Zero(t, client.resendsMade(), "the mutation is not replayed after the caller's cancellation")
}
