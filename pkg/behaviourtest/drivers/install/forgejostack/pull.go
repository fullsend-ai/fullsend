package forgejostack

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// pullRetryDelays are the waits before each retry of an image pull that
// failed transiently. With jitter (see pullJitter) they add up to about
// one to two minutes, so a short registry outage does not fail startup.
var pullRetryDelays = []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 60 * time.Second}

// permanentPullMarkers are lower-case fragments of pull errors that
// retrying cannot fix: a missing image or tag, or a refused credential.
var permanentPullMarkers = []string{
	"manifest unknown",
	"not found",
	"unauthorized",
	"authentication required",
	"denied",
	"invalid reference format",
}

// transientPullMarkers are lower-case fragments of pull errors reported
// in the engine's progress stream that indicate a registry or network
// hiccup worth retrying.
var transientPullMarkers = []string{
	"timeout",
	"timed out",
	"tls handshake",
	"connection reset",
	"connection refused",
	"unexpected eof",
	"temporar",
	"service unavailable",
	"bad gateway",
	"too many requests",
	"toomanyrequests",
	" 500 ",
	" 502 ",
	" 503 ",
	" 504 ",
}

// pullWithRetry pulls ref, retrying transient failures after each of
// delays (jittered) and logging every retry. A permanent failure, or the
// last failure once delays are used up, is returned; so is the context
// error if ctx ends while waiting.
func pullWithRetry(ctx context.Context, engine Engine, ref string, delays []time.Duration, logf func(string, ...any)) error {
	attempts := len(delays) + 1
	for attempt := 1; ; attempt++ {
		err := engine.PullImage(ctx, ref)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil || !transientPullError(err) {
			return err
		}
		if attempt == attempts {
			return fmt.Errorf("%w (gave up after %d attempts)", err, attempts)
		}
		wait := pullJitter(delays[attempt-1])
		logf("forgejo-dev: pulling %s failed (attempt %d of %d), retrying in %s: %v",
			ref, attempt, attempts, wait.Round(time.Millisecond), err)
		if waitErr := sleepCtx(ctx, wait); waitErr != nil {
			return fmt.Errorf("pulling %s: %w while waiting to retry after: %v", ref, waitErr, err)
		}
	}
}

// transientPullError reports whether a failed pull is worth retrying.
// The engine reports a registry failure before the pull starts as an
// HTTP 5xx (or 429) carrying the registry error, and a failure during
// the pull as a message in its progress stream; the latter is retried
// only when it looks like a network or registry outage.
func transientPullError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, m := range permanentPullMarkers {
		if strings.Contains(msg, m) {
			return false
		}
	}
	var ee *engineError
	if errors.As(err, &ee) {
		return ee.Status >= 500 || ee.Status == 429
	}
	msg = " " + msg + " "
	for _, m := range transientPullMarkers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	return false
}

// pullJitter returns a random duration in [d/2, d), so concurrent
// retries do not hit the registry in lockstep. If no random value can be
// read it returns d/2.
func pullJitter(d time.Duration) time.Duration {
	if d <= 1 {
		return d
	}
	half := d / 2
	n, err := rand.Int(rand.Reader, big.NewInt(int64(d-half)))
	if err != nil {
		return half
	}
	return half + time.Duration(n.Int64())
}
