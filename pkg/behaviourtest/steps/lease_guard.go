package steps

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/install"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/world"
)

// errLeaseLost is returned by verifyLease when the repository under the
// scenario's leased slot name is no longer this scenario's lease, so a
// name-based mutation could land on another holder's resources.
// verifyLease returns it marked as an infrastructure failure
// (behaviourfail.Mark): the slot was taken away by the environment —
// reclaimed or taken over mid-run, after the guard failed closed before
// any write — and the suite's single retry re-runs the scenario on a
// fresh slot. errors.Is still matches the sentinel through the mark.
// The provisioning-time lease races the install path raises stay
// unmarked (scenario) by design.
var errLeaseLost = errors.New("leased slot is no longer this scenario's; refusing to mutate by name")

// leaseLostInfraReason is the reason verifyLease marks a lost lease
// with, so the suite's single infrastructure retry re-runs the scenario
// on a fresh slot.
const leaseLostInfraReason = "lease: slot lost while the scenario held it"

// LeaseOwnership returns the check a scenario uses to confirm the slot
// (org, name) is still this scenario's lease, or nil when the driver
// leases by repo name alone (no shared slot to lose). A driver that
// leases across orgs but cannot verify yields a check that always
// fails, so callers fail closed rather than mutating by name.
//
// It is installed when the scenario acquires its leased repository
// (givenEnrolledTestRepository), so step-time mutations through
// mutationCtx are guarded while the scenario runs, and re-installed by
// the suite's After hook for cleanup; both use this one implementation.
func LeaseOwnership(driver install.Driver, org, name string) func(context.Context) (bool, error) {
	if org == "" {
		return nil
	}
	if lv, ok := driver.(install.LeaseVerifier); ok {
		return func(ctx context.Context) (bool, error) {
			return lv.StillOwnsLease(ctx, org, name)
		}
	}
	if _, ok := driver.(install.LeaseDriver); ok {
		return func(context.Context) (bool, error) {
			return false, fmt.Errorf("%T cannot verify lease ownership of %s/%s", driver, org, name)
		}
	}
	return nil
}

// leaseVerifyTimeout bounds one guarded ownership verification, a plain
// read (the lease verifier's GetRepo) that normally takes a second or
// two, so a hung forge cannot stall a step or the After hook's cleanup.
// The read is not always quick: with the org's primary quota exhausted
// the GitHub client waits out X-RateLimit-Reset inside the request, and
// when the reset lands past this bound the check fails closed with the
// rate-limit error, which cleanupRetry's short backoff cannot out-wait —
// the mutation is skipped and logged (a "behaviour cleanup: ..." line);
// what it leaves behind in the leased repo goes with that repo, which
// the next lease recreates (a sibling repo the sweep did not reach — the
// harness-hosting repo — stays; the next scenario adopts it as-is).
// Raise this bound only if behaviour e2e logs show cleanup
// mutations skipped by rate limiting, not by a hung forge.
const leaseVerifyTimeout = 2 * time.Minute

// verifyLeaseCtx returns the context an ownership check runs on: the
// caller's own context's values, detached from its cancellation and
// bounded by leaseVerifyTimeout. The check is read-only, so once it has
// started the caller must not be able to abort it mid-flight and leave
// the lease unverifiable; and the caller — a step, the retry guard, the
// After hook's cleanup — cancels its own context as soon as it returns,
// which must not relabel a check that ran live and bounded as a
// cancelled one for anyone who inspects the check context afterwards
// (the locked acceptance tests hold the check context past the
// scenario's end — the scenario context is torn down — and assert it is
// live and bounded: steps/lease_context_test.go's probeLeaseOwner holds
// it past the run and asserts it live, and suite/lease_context_test.go's
// detachedCleanupDriver asserts its deadline). The
// deadline itself releases the context; holding the cancel costs one
// timer per check, for at most leaseVerifyTimeout. Once a check has
// started, this bound replaces the caller's own deadline, so a check
// begun just under a caller deadline — the After hook's ten-minute
// cleanup ceiling — can finish up to leaseVerifyTimeout past it.
func verifyLeaseCtx(ctx context.Context) context.Context {
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), leaseVerifyTimeout)
	_ = cancel // released by the deadline; see above
	return checkCtx
}

// verifyLease fails closed unless the scenario still owns its leased
// slot. It runs on ctx — the step's own context at step time, or
// cleanup's detached one after the scenario — and observes the caller's
// cancellation and deadline up front: a caller whose context is already
// done fails the check with that error (wrapped so the caller can tell
// a cancellation from a lost or unverifiable lease; no verification is
// attempted for a step or cleanup that has no time left), while a live
// caller's check runs detached on its own bounded context. verifyLease
// returns nil when ownership is not tracked (World.LeaseOwned is nil),
// errLeaseLost when the slot was taken over, and a wrapped error when
// ownership could not be verified. It changes no state.
func verifyLease(ctx context.Context, w *world.World) error {
	if w.LeaseOwned == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("ownership check not run; the caller's context is done: %w", err)
	}
	owns, err := w.LeaseOwned(verifyLeaseCtx(ctx))
	if err != nil {
		return fmt.Errorf("cannot verify the leased slot is still this scenario's; refusing to mutate by name: %w", err)
	}
	if !owns {
		return behaviourfail.Mark(errLeaseLost, leaseLostInfraReason)
	}
	return nil
}

// mutationCtx returns the context for a name-based mutation on the
// leased slot's repositories, derived from ctx — the step's own context
// at step time, or cleanup's detached one after the scenario — so the
// forge client's requests, cancellation and deadline included, observe
// the caller's. When lease ownership is tracked, the client re-verifies
// the lease after every retry wait (a rate-limit wait can outlast the
// lease), immediately before the mutating request of a multi-step
// commit (after its preparatory reads, on the first attempt too) and
// does not replay a request that is not safe to replay (anything other
// than GET/HEAD) after an ambiguous failure, so a replayed write never
// lands on a replacement holder's resources — the risk is the target,
// not the method: a resend could land on a name-based target that was
// replaced in the meantime; reads keep their retries, each resend
// re-verified by the guard. Without ownership tracking it is the plain
// caller's context.
func mutationCtx(ctx context.Context, w *world.World) context.Context {
	if w.LeaseOwned == nil {
		return ctx
	}
	return forge.WithRetryGuard(forge.WithoutAmbiguousRetry(ctx), func(context.Context) error {
		// The guard verifies on the caller's own context, captured
		// here — not the request context it was called with, which
		// belongs to a request under the guard and may itself be
		// cancelled after a rate-limit wait. The caller's context
		// sits above the guard, so the verification request is not
		// subject to it, and it still carries the step's cancellation
		// and deadline, which fail the check closed.
		return verifyLease(ctx, w)
	})
}

// commitVerified commits a file to the leased repository after a
// preparatory read. It verifies lease ownership right before the commit
// request, because a lease can be lost while the preceding read is in
// flight, so a verification done before the read is not enough. The
// guard in mutationCtx repeats the check after the client's own reads
// and before its first write, and after every retry wait; the explicit
// check here also covers SCM drivers that ignore the guard. Both run on
// ctx, the caller's context, so a cancelled or expired caller fails
// before anything is sent.
func commitVerified(ctx context.Context, w *world.World, path, message string, content []byte) error {
	if err := verifyLease(ctx, w); err != nil {
		return err
	}
	return w.SCM.CommitFile(mutationCtx(ctx, w), w.Org, w.RepoName, path, message, content)
}

// guardedCleanupRetry is cleanupRetry for a name-based mutation: every
// attempt, including each retry after a transient error, first verifies
// the scenario still owns its lease, on ctx (cleanup's own detached,
// bounded context). A lost lease is not transient, so it ends the
// retries; an unverifiable lease is retried only when the verification
// error itself is transient.
func guardedCleanupRetry(ctx context.Context, w *world.World, desc string, fn func() error) error {
	return cleanupRetry(w.Logf, desc, func() error {
		if err := verifyLease(ctx, w); err != nil {
			return err
		}
		return fn()
	})
}
