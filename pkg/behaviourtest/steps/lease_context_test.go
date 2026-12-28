package steps

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cucumber/godog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	scmgh "github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/scm/github"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/world"
)

// Acceptance tests for running the lease ownership check under the
// step's context (#10244). They drive the real registered steps through
// the same godog machinery the behaviour suite uses — a scenario context
// the test fully controls, the step wrappers, the step implementations —
// with an offline World whose LeaseOwned is stubbed and an SCM driver
// shaped like the real one: a drivers/scm/github Driver over a forge
// client stub. Everything they observe is behaviour: the context the
// guarded mutation and its ownership check ran on, what the client was
// asked to send, and the error the step surface returned.
//
// They pin no internal helper signature, so they compile on the base
// state and fail at runtime for the one reason the story is about: the
// ownership check (and the guarded mutation context it serves) ignoring
// the step's cancellation and deadline. The godog step wrappers are the
// only step-time entry point that carries a context, so every test runs
// its scenario through them instead of calling into the guard helpers.

// contextSafetyValve bounds how long any stubbed in-flight operation
// waits for a context that never ends (on the base state the guard
// passes a fresh context.Background()). Such an operation gives up after
// this long and reports that, so a regression fails the test instead of
// hanging the suite under go test's 20-minute timeout.
const contextSafetyValve = 3 * time.Second

// leaseScenarioResult collects what one godog scenario reports: the
// scenario's step error, as an After hook observes it, and the suite's
// status (0 passed, 1 failed, 2 the run itself did not work).
type leaseScenarioResult struct {
	scenarioErr error
	status      int
}

// runLeaseScenario runs one scenario text through the real step
// registrations. decorate receives godog's scenario context and returns
// the context the scenario runs under (it attaches the World, exactly
// like suite.beforeScenario does, plus whatever wrapping the test
// needs); an After hook captures the scenario's step error in res. The
// run's own output is discarded — the stubs and the captured error are
// the oracles.
func runLeaseScenario(t *testing.T, res *leaseScenarioResult, scenarioName, stepText string, decorate func(context.Context) context.Context) {
	t.Helper()
	feature := fmt.Sprintf("Feature: lease ownership under the step's context\n  Scenario: %s\n    %s\n", scenarioName, stepText)
	suite := godog.TestSuite{
		Name: "lease-context-" + scenarioName,
		ScenarioInitializer: func(sc *godog.ScenarioContext) {
			sc.Before(func(ctx context.Context, scenario *godog.Scenario) (context.Context, error) {
				return decorate(ctx), nil
			})
			Register(sc)
			sc.After(func(ctx context.Context, scenario *godog.Scenario, err error) (context.Context, error) {
				res.scenarioErr = err
				return ctx, nil
			})
		},
		Options: &godog.Options{
			Format: "progress",
			Output: io.Discard,
			FeatureContents: []godog.Feature{
				{Name: scenarioName + ".feature", Contents: []byte(feature)},
			},
		},
	}
	res.status = suite.Run()
	require.NotEqual(t, 2, res.status, "the godog run itself must work: status 2 means the scenario could not run")
}

// The runner-secret step performs one guarded step-time name-based
// mutation: it hands the mutation context the guard built to the SCM
// driver's client. Every test below drives that same step, so one step
// text serves the whole file.
const leaseCtxStepText = `When the repository has the runner secret "CTX_PROBE"`

// runnerSecretsProbeClient stands in for the forge client behind a real
// SCM driver. It plays by the same context rules as the HTTP transport
// and the real client code: nothing is sent on a context that is
// already done, and the retry guard installed in the mutation context
// is consulted before a request is resent after a rate-limit wait. What
// it did — sends, resends, the mutation context it was handed — is
// recorded for the assertions; script overrides the behaviour after the
// first send.
type runnerSecretsProbeClient struct {
	forge.Client // the step only calls CreateRepoSecret
	script       func(ctx context.Context, c *runnerSecretsProbeClient) error

	mu         sync.Mutex
	sends      int
	resends    int
	requestCtx context.Context
}

// CreateRepoSecret models the client's context contract: a done context
// sends nothing (the transport answers with the context error), a live
// one sends exactly once, and anything the script does after that —
// waits, guard consultations, resends — is the client's own.
func (c *runnerSecretsProbeClient) CreateRepoSecret(ctx context.Context, owner, repo, name, value string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.requestCtx = ctx
	c.sends++
	c.mu.Unlock()
	if c.script == nil {
		return nil
	}
	return c.script(ctx, c)
}

// resend records a resend that actually went out.
func (c *runnerSecretsProbeClient) resend() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resends++
}

func (c *runnerSecretsProbeClient) mutationCtx() context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.requestCtx
}

func (c *runnerSecretsProbeClient) sendsMade() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sends
}

func (c *runnerSecretsProbeClient) resendsMade() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.resends
}

// probeLeaseOwner backs World.LeaseOwned for these tests, honouring the
// context it is called with the way the real StillOwnsLease GetRepo
// does: a check on a done context fails with that context's error, and
// a blocking check (one whose GetRepo is in flight) waits for its
// context to end — when the context never ends, as on the base state
// where the guard passes context.Background(), it gives up after
// contextSafetyValve and reports that. It records the last context it
// was consulted with.
type probeLeaseOwner struct {
	owned    atomic.Bool
	blocking bool

	mu   sync.Mutex
	seen context.Context
}

// replaceWithReplacementHolder models a lessee that took the slot's name over.
func (o *probeLeaseOwner) replaceWithReplacementHolder() { o.owned.Store(false) }

func (o *probeLeaseOwner) leaseOwned() func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		o.mu.Lock()
		o.seen = ctx
		o.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if o.blocking {
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-time.After(contextSafetyValve):
				return false, errors.New("ownership check still waiting: it was given a context that never ends, so the step's cancellation and deadline are not observed")
			}
		}
		return o.owned.Load(), nil
	}
}

// checkCtx returns the context of the latest ownership check, or nil.
func (o *probeLeaseOwner) checkCtx() context.Context {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.seen
}

// offlineRunnerSecretWorld returns a World whose repository is enrolled
// and whose SCM is a real github Driver over the probe client, so the
// step-time name-based mutation runs offline against the recorder.
func offlineRunnerSecretWorld(client *runnerSecretsProbeClient) *world.World {
	return &world.World{
		Org:       "halfsend-05",
		RepoOwner: "halfsend-05",
		RepoName:  "test-repo-01",
		SCM:       &scmgh.Driver{Client: client},
		Logf:      func(format string, args ...any) {},
	}
}

// TestRunnerSecretStep_CancelledDuringRateLimitWait... pins the
// ownership-verification criterion: the
// step is cancelled while its mutation waits out a rate limit, and the
// ownership check the client runs before resending must observe that
// cancellation — the check returns promptly with the caller's context
// error, wrapped so the caller can tell it is a cancellation and not a
// lost or unverifiable lease, and the resend is refused. On the base
// state the check runs on a fresh context.Background(): it never hears
// about the cancellation and sits out the valve instead.
func TestRunnerSecretStep_CancelledDuringRateLimitWait_OwnershipCheckReportsCancellation(t *testing.T) {
	lease := &probeLeaseOwner{blocking: true}
	var cancelStep context.CancelFunc
	client := &runnerSecretsProbeClient{script: func(ctx context.Context, c *runnerSecretsProbeClient) error {
		// While the client waits past the rate limit, the step that
		// owns this run is cancelled.
		cancelStep()
		// Before resending, the real client consults the retry guard
		// that the mutation context carries.
		guard := forge.RetryGuard(ctx)
		if guard == nil {
			return errors.New("no retry guard on the mutation context")
		}
		if err := guard(ctx); err != nil {
			return fmt.Errorf("PUT repository secret: not retried: %w", err)
		}
		c.resend()
		return nil
	}}
	w := offlineRunnerSecretWorld(client)
	w.LeaseOwned = lease.leaseOwned()

	res := &leaseScenarioResult{}
	start := time.Now()
	runLeaseScenario(t, res, "cancelled during the rate-limit wait", leaseCtxStepText, func(ctx context.Context) context.Context {
		ctx, cancel := context.WithCancel(ctx)
		cancelStep = cancel
		return world.WithWorld(ctx, w)
	})
	if cancelStep != nil {
		defer cancelStep()
	}
	elapsed := time.Since(start)

	require.Error(t, res.scenarioErr, "the step must stop: the lease could not be verified once the step was cancelled")
	assert.ErrorIs(t, res.scenarioErr, context.Canceled,
		"the caller can tell the mutation stopped on the step's cancellation, not on a lease verdict")
	assert.NotErrorIs(t, res.scenarioErr, errLeaseLost, "a cancelled step is not a lost lease")
	assert.True(t, elapsed < contextSafetyValve,
		"the ownership check returns promptly once the step's context is cancelled, not after %s", contextSafetyValve)
	assert.Zero(t, client.resendsMade(), "the resend was refused")
	assert.Equal(t, 1, client.sendsMade(), "only the rate-limited first send happened")
}

// TestRunnerSecretStep_DeadlineExpiresDuringRateLimitWait... pins the
// ownership-verification criterion's
// deadline case: the step's deadline passes while its mutation waits out
// a rate limit, and the ownership check before the resend must surface
// the caller's deadline error, promptly, without resending. On the base
// state the mutation context has no deadline to observe, and the check
// runs on a fresh context.Background() that never ends.
func TestRunnerSecretStep_DeadlineExpiresDuringRateLimitWait_OwnershipCheckReportsDeadline(t *testing.T) {
	lease := &probeLeaseOwner{blocking: true}
	client := &runnerSecretsProbeClient{script: func(ctx context.Context, c *runnerSecretsProbeClient) error {
		// The client waits out the rate limit; the run's remaining time
		// (the step's deadline) expires while it waits.
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
		guard := forge.RetryGuard(ctx)
		if guard == nil {
			return errors.New("no retry guard on the mutation context")
		}
		if err := guard(ctx); err != nil {
			return fmt.Errorf("PUT repository secret: not retried: %w", err)
		}
		c.resend()
		return nil
	}}
	w := offlineRunnerSecretWorld(client)
	w.LeaseOwned = lease.leaseOwned()

	res := &leaseScenarioResult{}
	start := time.Now()
	var releaseTimeout context.CancelFunc
	runLeaseScenario(t, res, "deadline expires during the rate-limit wait", leaseCtxStepText, func(ctx context.Context) context.Context {
		ctx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
		releaseTimeout = cancel
		return world.WithWorld(ctx, w)
	})
	defer releaseTimeout()
	elapsed := time.Since(start)

	require.Error(t, res.scenarioErr, "the step must stop: the lease could not be verified once the step's deadline passed")
	assert.ErrorIs(t, res.scenarioErr, context.DeadlineExceeded,
		"the caller can tell the mutation stopped on the step's deadline, not on a lease verdict")
	assert.NotErrorIs(t, res.scenarioErr, errLeaseLost, "an expired deadline is not a lost lease")
	assert.True(t, elapsed < 2*time.Second,
		"the ownership check returns promptly once the step's deadline has passed")
	assert.Zero(t, client.resendsMade(), "the resend was refused")
}

// TestRunnerSecretStep_GuardedMutationContextDerivesFromStepContext pins
// the guarded-mutation-context criterion: with lease ownership tracked, the step's request context is
// what the forge client runs on — bounded by the step's deadline,
// cancelled with the step, still carrying the retry guard and the
// ambiguous-retry opt-out. On the base state the mutation context is a
// fresh context.Background(): no deadline, and it hears nothing when the
// step is cancelled.
func TestRunnerSecretStep_GuardedMutationContextDerivesFromStepContext(t *testing.T) {
	lease := &probeLeaseOwner{}
	lease.owned.Store(true)
	client := &runnerSecretsProbeClient{}
	w := offlineRunnerSecretWorld(client)
	w.LeaseOwned = lease.leaseOwned()

	res := &leaseScenarioResult{}
	var stepDeadline time.Time
	var releaseStep context.CancelFunc
	runLeaseScenario(t, res, "guarded mutation context derives from the step", leaseCtxStepText, func(ctx context.Context) context.Context {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		releaseStep = cancel
		stepDeadline, _ = ctx.Deadline()
		return world.WithWorld(ctx, w)
	})
	defer releaseStep()

	require.NoError(t, res.scenarioErr)
	require.Equal(t, 1, client.sendsMade(), "the guarded mutation ran once")
	seen := client.mutationCtx()
	require.NotNil(t, seen, "the client received a mutation context")

	// The forge client's requests observe the step's deadline…
	deadline, ok := seen.Deadline()
	assert.True(t, ok, "the mutation context carries a deadline")
	if ok {
		assert.False(t, deadline.After(stepDeadline),
			"the mutation context is bounded by the step's deadline, not a fresh unbounded one")
	}
	// …the guarded machinery is intact…
	assert.NotNil(t, forge.RetryGuard(seen), "the guarded context keeps the retry guard")
	assert.True(t, forge.AmbiguousRetryDisabled(seen), "the guarded context keeps the ambiguous-retry opt-out")
	// …and a step cancelled mid-mutation reaches the in-flight client.
	releaseStep()
	select {
	case <-seen.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the guarded mutation context did not observe the step's cancellation")
	}
}

// TestRunnerSecretStep_NoLeaseTracking_MutationContextIsPlainStepContext
// pins the guarded-mutation-context criterion's untracked case: without ownership tracking the mutation
// context is the caller's own context — the step's, carrying its World,
// with no retry guard and no ambiguous-retry opt-out. On the base state
// it is a fresh context.Background() that belongs to no step.
func TestRunnerSecretStep_NoLeaseTracking_MutationContextIsPlainStepContext(t *testing.T) {
	client := &runnerSecretsProbeClient{}
	w := offlineRunnerSecretWorld(client) // no LeaseOwned set

	res := &leaseScenarioResult{}
	runLeaseScenario(t, res, "no lease tracking keeps the plain step context", leaseCtxStepText, func(ctx context.Context) context.Context {
		return world.WithWorld(ctx, w)
	})

	require.NoError(t, res.scenarioErr)
	require.Equal(t, 1, client.sendsMade(), "the unguarded mutation ran once")
	seen := client.mutationCtx()
	require.NotNil(t, seen, "the client received a mutation context")

	assert.Same(t, w, world.FromContext(seen),
		"with no ownership tracking the mutation context is the caller's own context, not a fresh background one")
	assert.Nil(t, forge.RetryGuard(seen), "the untracked context carries no retry guard")
	assert.False(t, forge.AmbiguousRetryDisabled(seen), "the untracked context carries no ambiguous-retry opt-out")
}

// TestRunnerSecretStep_CancelledStepWithReplacedLease_RefusesInsteadOfBypassing
// pins the fail-closed criterion: with the slot already taken over by a replacement holder
// and the step's context already cancelled, the guarded mutation is
// refused — threading the caller's context adds cancellation
// observation, never a lease bypass. On the base state the mutation
// context ignores the cancelled step entirely, so the write is issued
// against the replacement holder's repository.
func TestRunnerSecretStep_CancelledStepWithReplacedLease_RefusesInsteadOfBypassing(t *testing.T) {
	lease := &probeLeaseOwner{} // owned=false from the start: the slot belongs to a replacement holder
	client := &runnerSecretsProbeClient{}
	w := offlineRunnerSecretWorld(client)
	w.LeaseOwned = lease.leaseOwned()

	res := &leaseScenarioResult{}
	runLeaseScenario(t, res, "cancelled step with a replaced lease", leaseCtxStepText, func(ctx context.Context) context.Context {
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		return world.WithWorld(ctx, w)
	})

	require.Error(t, res.scenarioErr, "with the step cancelled and the slot replaced, no mutation may be issued")
	assert.ErrorIs(t, res.scenarioErr, context.Canceled,
		"the surface error is the step's cancellation, not a lease verdict the caller must guess at")
	assert.Zero(t, client.sendsMade(),
		"nothing was sent: the cancelled step's mutation must not reach the replacement holder's repository")
}

// TestRunnerSecretStep_RetryGuardVerifiesOutsideCancelledGuardedContext
// pins the retry-guard criterion: the forge client holds the guarded context, a rate-limit
// wait costs it its in-flight request (the guarded context it is about
// to resend on is cancelled) and the slot is taken over while it waits;
// the retry guard it consults before resending must verify ownership on
// its own live context — never the cancelled one it was called with —
// and fail closed with the lost lease, refusing the resend. On the base
// state the only interesting half holds too (the guard always verified
// on background contexts); what fails is that the guarded context is
// not the step's own to begin with.
func TestRunnerSecretStep_RetryGuardVerifiesOutsideCancelledGuardedContext(t *testing.T) {
	lease := &probeLeaseOwner{}
	client := &runnerSecretsProbeClient{script: func(ctx context.Context, c *runnerSecretsProbeClient) error {
		// During the rate-limit wait, the held request expires (so the
		// guarded context about to be resent on is cancelled) and the
		// slot changes hands.
		expiredRequest, cancel := context.WithCancel(ctx)
		cancel()
		lease.replaceWithReplacementHolder()
		// The guard is still the one the guarded context carries; the
		// client consults it before resending, passing the request
		// context it needed cancelled.
		guard := forge.RetryGuard(expiredRequest)
		if guard == nil {
			return errors.New("no retry guard on the mutation context")
		}
		if err := guard(expiredRequest); err != nil {
			return fmt.Errorf("PUT repository secret: not retried: %w", err)
		}
		c.resend()
		return nil
	}}
	w := offlineRunnerSecretWorld(client)
	w.LeaseOwned = lease.leaseOwned()

	res := &leaseScenarioResult{}
	runLeaseScenario(t, res, "retry guard verifies outside the cancelled guarded context", leaseCtxStepText, func(ctx context.Context) context.Context {
		return world.WithWorld(ctx, w)
	})

	require.Error(t, res.scenarioErr, "the resend must be refused: the slot was replaced during the wait")
	assert.ErrorIs(t, res.scenarioErr, errLeaseLost,
		"the refusal reports the lost lease, not the cancelled guarded context")
	assert.Zero(t, client.resendsMade(), "the resend was refused")
	assert.Equal(t, 1, client.sendsMade(), "only the rate-limited first send happened")

	seen := lease.checkCtx()
	require.NotNil(t, seen, "the retry guard verified ownership")
	assert.NoError(t, seen.Err(),
		"the ownership check ran on its own live context, never the cancelled guarded one it was called with")

	// And the guarded context the client held was the step's own.
	requestCtx := client.mutationCtx()
	require.NotNil(t, requestCtx, "the client received a mutation context")
	assert.Same(t, w, world.FromContext(requestCtx),
		"the guarded context derives from the step's context, which is what the retry guard protects")
}
