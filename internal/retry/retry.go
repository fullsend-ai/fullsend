// Package retry runs an operation with exponential backoff, retrying only
// failures the operation marks as retryable. It depends on the standard
// library and internal/randutil (itself standard-library only): logging is
// supplied by the caller through Policy, and so is any jitter other than
// HalfJitter, so any package can use it without pulling in other
// dependencies.
package retry

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/fullsend-ai/fullsend/internal/randutil"
)

// Policy bounds how long Do keeps retrying. Backoff doubles from BaseDelay
// after each failed attempt.
type Policy struct {
	// MaxAttempts is the most attempts made, including the first. Values
	// below 1 are treated as 1.
	MaxAttempts int
	// BaseDelay is the backoff after the first failed attempt. Zero retries
	// immediately.
	BaseDelay time.Duration
	// MaxDelay caps a single backoff delay. Zero leaves it uncapped.
	MaxDelay time.Duration
	// Window, when positive, starts no attempt more than Window after the
	// first attempt began, so the total retry time stays bounded even when
	// each attempt is slow. The last backoff is shortened so one final
	// attempt starts at the window boundary (see NextDelay).
	Window time.Duration
	// Jitter, when non-nil, maps a capped backoff to the delay actually
	// waited. The result is still shortened to the window.
	Jitter func(time.Duration) time.Duration
	// Notify, when non-nil, is called before each backoff wait with the
	// error that failed the attempt and the delay about to be waited.
	Notify func(err error, delay time.Duration)
}

// HalfJitter spreads a backoff delay d into a random duration in [d/2, d], so
// concurrent callers retrying the same outage do not retry in lockstep. It
// is meant for Policy.Jitter; tests that need a deterministic schedule set
// Policy.Jitter to their own function instead. A delay of zero or one
// nanosecond is returned unchanged.
func HalfJitter(d time.Duration) time.Duration {
	if d <= 1 {
		return d
	}
	half := d / 2
	return half + time.Duration(randutil.Int64N(int64(d-half)+1))
}

// retryable marks an error as worth retrying.
type retryable struct{ err error }

func (e *retryable) Error() string { return e.err.Error() }
func (e *retryable) Unwrap() error { return e.err }

// Retryable marks err as retryable by Do. The marker unwraps to err, so
// errors.Is and errors.As see through it. Retryable(nil) is nil.
func Retryable(err error) error {
	if err == nil {
		return nil
	}
	return &retryable{err}
}

// IsRetryable reports whether err, or an error it wraps, was marked with
// Retryable.
func IsRetryable(err error) bool {
	var r *retryable
	return errors.As(err, &r)
}

// backoff returns the capped, unjittered delay after the given number of
// failed attempts. It doubles iteratively and stops at MaxDelay, so it can
// never overflow into a zero or negative duration.
func (p Policy) backoff(attempts int) time.Duration {
	delay := p.BaseDelay
	if delay <= 0 {
		return 0
	}
	for i := 1; i < attempts; i++ {
		if p.MaxDelay > 0 && delay >= p.MaxDelay {
			break
		}
		if delay > math.MaxInt64/2 {
			delay = math.MaxInt64
			break
		}
		delay *= 2
	}
	if p.MaxDelay > 0 && delay > p.MaxDelay {
		delay = p.MaxDelay
	}
	return delay
}

// NextDelay returns the backoff before the next attempt, given how many
// attempts have been made and how long ago the first one began. ok is false
// once the window has run out. A delay that would carry the next attempt
// past the window is shortened to end at the window, so the last attempt
// starts at the window boundary instead of up to MaxDelay before it.
func (p Policy) NextDelay(attempts int, elapsed time.Duration) (delay time.Duration, ok bool) {
	var remaining time.Duration
	if p.Window > 0 {
		remaining = p.Window - elapsed
		if remaining <= 0 {
			return 0, false
		}
	}
	delay = p.backoff(attempts)
	if p.Jitter != nil {
		delay = p.Jitter(delay)
	}
	if p.Window > 0 && delay > remaining {
		delay = remaining
	}
	return delay, true
}

// Do calls fn until it succeeds, returns an error not marked Retryable, or p
// is exhausted, and returns how many attempts were made. A non-retryable
// error is returned unchanged. When retries run out on a retryable error,
// the returned error wraps it and states the attempt count. A cancelled ctx
// stops Do promptly, including during a backoff: it returns ctx.Err() from a
// backoff, or the last error when ctx is already done as fn fails.
func Do(ctx context.Context, p Policy, fn func() error) (attempts int, err error) {
	start := time.Now()
	maxAttempts := max(p.MaxAttempts, 1)
	for {
		err = fn()
		attempts++
		if err == nil {
			return attempts, nil
		}
		if !IsRetryable(err) || ctx.Err() != nil {
			return attempts, err
		}
		if attempts >= maxAttempts {
			break
		}
		delay, ok := p.NextDelay(attempts, time.Since(start))
		if !ok {
			break
		}
		if p.Notify != nil {
			p.Notify(err, delay)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return attempts, ctx.Err()
		case <-timer.C:
		}
	}
	return attempts, fmt.Errorf("giving up after %d attempts: %w", attempts, err)
}
