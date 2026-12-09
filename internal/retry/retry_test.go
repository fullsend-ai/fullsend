package retry

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func TestRetryable(t *testing.T) {
	if Retryable(nil) != nil {
		t.Error("Retryable(nil) != nil")
	}
	cause := errors.New("boom")
	err := Retryable(fmt.Errorf("wrapped: %w", cause))
	if !IsRetryable(err) {
		t.Error("IsRetryable(Retryable(err)) = false")
	}
	if !IsRetryable(fmt.Errorf("outer: %w", err)) {
		t.Error("IsRetryable does not see through wrapping")
	}
	if !errors.Is(err, cause) {
		t.Error("marker does not unwrap to its cause")
	}
	if got, want := err.Error(), "wrapped: boom"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
	if IsRetryable(cause) {
		t.Error("IsRetryable(plain) = true")
	}
}

func TestMarkerKeepsErrorsAs(t *testing.T) {
	type custom struct{ error }
	err := Retryable(&custom{errors.New("x")})
	var c *custom
	if !errors.As(err, &c) {
		t.Error("errors.As cannot reach the wrapped error")
	}
}

func TestDo_SuccessFirstAttempt(t *testing.T) {
	calls := 0
	attempts, err := Do(context.Background(), Policy{MaxAttempts: 3}, func() error {
		calls++
		return nil
	})
	if err != nil || attempts != 1 || calls != 1 {
		t.Errorf("Do() = (%d, %v) after %d calls, want (1, nil) after 1", attempts, err, calls)
	}
}

func TestDo_NonRetryableFailsFast(t *testing.T) {
	plain := errors.New("plain")
	calls := 0
	attempts, err := Do(context.Background(), Policy{MaxAttempts: 5}, func() error {
		calls++
		return plain
	})
	if err != plain {
		t.Errorf("error = %v, want the plain error unchanged", err)
	}
	if attempts != 1 || calls != 1 {
		t.Errorf("attempts = %d, calls = %d, want 1", attempts, calls)
	}
}

func TestDo_RecoversAfterRetries(t *testing.T) {
	calls := 0
	attempts, err := Do(context.Background(), Policy{MaxAttempts: 5}, func() error {
		calls++
		if calls < 3 {
			return Retryable(errors.New("503"))
		}
		return nil
	})
	if err != nil || attempts != 3 {
		t.Errorf("Do() = (%d, %v), want (3, nil)", attempts, err)
	}
}

func TestDo_AttemptCap(t *testing.T) {
	last := errors.New("503")
	calls := 0
	attempts, err := Do(context.Background(), Policy{MaxAttempts: 3}, func() error {
		calls++
		return Retryable(last)
	})
	if attempts != 3 || calls != 3 {
		t.Errorf("attempts = %d, calls = %d, want 3", attempts, calls)
	}
	if err == nil || !strings.Contains(err.Error(), "giving up after 3 attempts") {
		t.Errorf("error = %v, want 'giving up after 3 attempts'", err)
	}
	if !errors.Is(err, last) || !IsRetryable(err) {
		t.Errorf("error = %v, want it to wrap the last (retryable) error", err)
	}
}

func TestDo_MaxAttemptsBelowOneRunsOnce(t *testing.T) {
	calls := 0
	attempts, err := Do(context.Background(), Policy{}, func() error {
		calls++
		return Retryable(errors.New("x"))
	})
	if calls != 1 || attempts != 1 || err == nil {
		t.Errorf("calls = %d, attempts = %d, err = %v, want a single failed attempt", calls, attempts, err)
	}
}

func TestDo_WindowStopsSlowRetries(t *testing.T) {
	calls := 0
	start := time.Now()
	// 10ms attempts with backoff doubling from 1ms fit about 8 attempts in a
	// 200ms window; MaxAttempts is far higher so only the window stops it.
	attempts, err := Do(context.Background(), Policy{MaxAttempts: 100, BaseDelay: time.Millisecond, Window: 200 * time.Millisecond}, func() error {
		calls++
		time.Sleep(10 * time.Millisecond)
		return Retryable(errors.New("slow 503"))
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected error")
	}
	if attempts != calls || attempts < 2 || attempts >= 20 {
		t.Errorf("attempts = %d (calls %d), want 2-19 within a 200ms window of 10ms attempts", attempts, calls)
	}
	if want := fmt.Sprintf("giving up after %d attempts", attempts); !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want to contain %q", err.Error(), want)
	}
	if !strings.Contains(err.Error(), "slow 503") {
		t.Errorf("error = %q, want to wrap last error", err.Error())
	}
	if elapsed > 2*time.Second {
		t.Errorf("Do took %s, want the window to bound it", elapsed)
	}
}

func TestDo_MaxDelayCapsBackoff(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	calls := 0
	attempts, err := Do(ctx, Policy{MaxAttempts: 3, BaseDelay: time.Hour, MaxDelay: time.Millisecond}, func() error {
		calls++
		return Retryable(errors.New("503"))
	})
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Do() error = %v; MaxDelay did not cap the 1h base delay", err)
	}
	if attempts != 3 || calls != 3 {
		t.Errorf("attempts = %d, calls = %d, want 3", attempts, calls)
	}
	if err == nil || !strings.Contains(err.Error(), "giving up after 3 attempts") {
		t.Errorf("error = %v, want 'giving up after 3 attempts'", err)
	}
}

func TestDo_ZeroBaseDelayRetriesImmediately(t *testing.T) {
	start := time.Now()
	calls := 0
	_, err := Do(context.Background(), Policy{MaxAttempts: 50, MaxDelay: time.Hour}, func() error {
		calls++
		return Retryable(errors.New("503"))
	})
	if err == nil || calls != 50 {
		t.Errorf("calls = %d, err = %v, want 50 attempts and an error", calls, err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("zero BaseDelay took %s, want immediate retries", elapsed)
	}
}

func TestDo_ContextCancelDuringBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(10*time.Millisecond, cancel)

	start := time.Now()
	attempts, err := Do(ctx, Policy{MaxAttempts: 15, BaseDelay: time.Hour, Window: time.Hour}, func() error {
		return Retryable(errors.New("503"))
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if attempts != 1 {
		t.Errorf("attempts = %d, want 1", attempts)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("Do took %s after cancel, want prompt return", elapsed)
	}
}

func TestDo_ContextCancelledDuringAttempt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	attempts, err := Do(ctx, Policy{MaxAttempts: 5, BaseDelay: time.Hour}, func() error {
		calls++
		cancel()
		return Retryable(fmt.Errorf("request: %w", ctx.Err()))
	})
	if calls != 1 || attempts != 1 {
		t.Errorf("calls = %d, attempts = %d, want 1: no retry after cancellation", calls, attempts)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want it to wrap context.Canceled", err)
	}
}

func TestDo_NotifyAndJitter(t *testing.T) {
	type note struct {
		err   error
		delay time.Duration
	}
	var notes []note
	p := Policy{
		MaxAttempts: 4,
		BaseDelay:   time.Millisecond,
		MaxDelay:    4 * time.Millisecond,
		Jitter:      func(d time.Duration) time.Duration { return d / 2 },
		Notify:      func(err error, d time.Duration) { notes = append(notes, note{err, d}) },
	}
	cause := errors.New("503")
	_, err := Do(context.Background(), p, func() error { return Retryable(cause) })
	if err == nil {
		t.Fatal("expected error")
	}
	// 4 attempts: notified before each of the 3 backoffs, not after the last.
	want := []time.Duration{500 * time.Microsecond, time.Millisecond, 2 * time.Millisecond}
	if len(notes) != len(want) {
		t.Fatalf("got %d notifications, want %d", len(notes), len(want))
	}
	for i, n := range notes {
		if n.delay != want[i] {
			t.Errorf("notification %d delay = %s, want %s", i, n.delay, want[i])
		}
		if !errors.Is(n.err, cause) {
			t.Errorf("notification %d err = %v, want the attempt's error", i, n.err)
		}
	}
}

func TestNextDelay(t *testing.T) {
	oidc := Policy{MaxAttempts: 15, BaseDelay: time.Second, MaxDelay: 8 * time.Second, Window: 60 * time.Second}
	tests := []struct {
		name     string
		p        Policy
		attempts int
		elapsed  time.Duration
		want     time.Duration
		wantOK   bool
	}{
		{"doubles from base", oidc, 3, 3 * time.Second, 4 * time.Second, true},
		{"capped at MaxDelay", oidc, 6, 23 * time.Second, 8 * time.Second, true},
		// After the attempt at ~55s the full 8s backoff would overshoot the
		// window, so it is shortened to 5s.
		{"shortened to reach window", oidc, 10, 55 * time.Second, 5 * time.Second, true},
		{"window reached", oidc, 11, 60 * time.Second, 0, false},
		{"window passed by slow attempt", oidc, 5, 65 * time.Second, 0, false},
		{"no window never shortens", Policy{BaseDelay: time.Second}, 4, time.Hour, 8 * time.Second, true},
		{"zero base delay", Policy{MaxDelay: time.Second}, 9, 0, 0, true},
		{"negative base delay", Policy{BaseDelay: -time.Second}, 3, 0, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := tt.p.NextDelay(tt.attempts, tt.elapsed)
			if got != tt.want || ok != tt.wantOK {
				t.Errorf("NextDelay(%d, %s) = (%s, %v), want (%s, %v)", tt.attempts, tt.elapsed, got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestNextDelay_JitterIsShortenedToWindow(t *testing.T) {
	p := Policy{
		BaseDelay: 8 * time.Second,
		Window:    time.Minute,
		Jitter:    func(d time.Duration) time.Duration { return d },
	}
	if got, ok := p.NextDelay(1, 55*time.Second); !ok || got != 5*time.Second {
		t.Errorf("NextDelay = (%s, %v), want (5s, true)", got, ok)
	}
	if _, ok := p.NextDelay(1, time.Minute); ok {
		t.Error("NextDelay ok = true at the window boundary, want false")
	}
}

func TestNextDelay_NeverOverflows(t *testing.T) {
	uncapped := Policy{BaseDelay: time.Second}
	capped := Policy{BaseDelay: time.Second, MaxDelay: 32 * time.Second}
	prev := time.Duration(0)
	for attempts := 1; attempts <= 200; attempts++ {
		got, ok := uncapped.NextDelay(attempts, 0)
		if !ok || got <= 0 {
			t.Fatalf("uncapped NextDelay(%d) = (%s, %v), want a positive delay", attempts, got, ok)
		}
		if got < prev {
			t.Fatalf("uncapped NextDelay(%d) = %s, shrank from %s", attempts, got, prev)
		}
		prev = got
		got, ok = capped.NextDelay(attempts, 0)
		if !ok || got <= 0 || got > capped.MaxDelay {
			t.Fatalf("capped NextDelay(%d) = (%s, %v), want 0 < delay <= %s", attempts, got, ok, capped.MaxDelay)
		}
	}
	if prev != time.Duration(math.MaxInt64) {
		t.Errorf("uncapped delay saturates at %d, want MaxInt64", prev)
	}
	huge := Policy{BaseDelay: time.Duration(math.MaxInt64/2 + 1)}
	if got, _ := huge.NextDelay(5, 0); got <= 0 {
		t.Errorf("huge base delay overflowed to %s", got)
	}
}

// TestDo_RecoversAtWindowEnd runs an OIDC-like schedule at 1/100 scale
// against an endpoint that recovers between the ~55s attempt and the 60s
// window end. Without shortening the final backoff to the window, this
// outage would exhaust the retries.
func TestDo_RecoversAtWindowEnd(t *testing.T) {
	const scale = 100
	p := Policy{
		MaxAttempts: 15,
		BaseDelay:   time.Second / scale,
		MaxDelay:    8 * time.Second / scale,
		Window:      60 * time.Second / scale,
	}
	recoverAt := 58 * time.Second / scale

	start := time.Now()
	attempts, err := Do(context.Background(), p, func() error {
		if time.Since(start) < recoverAt {
			return Retryable(errors.New("503"))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Do() error = %v after %d attempts, want success once the endpoint recovers at %s (window %s)",
			err, attempts, recoverAt, p.Window)
	}
}

func TestHalfJitter(t *testing.T) {
	for _, d := range []time.Duration{0, 1, 2, 3, time.Second, 7 * time.Second, time.Duration(math.MaxInt64)} {
		for range 50 {
			got := HalfJitter(d)
			if got < d/2 || got > d {
				t.Fatalf("HalfJitter(%s) = %s, want within [%s, %s]", d, got, d/2, d)
			}
		}
	}
	// The jitter actually spreads: 200 draws over [1s, 2s] are not all equal.
	seen := map[time.Duration]bool{}
	for range 200 {
		seen[HalfJitter(2*time.Second)] = true
	}
	if len(seen) < 2 {
		t.Error("HalfJitter returned the same delay every time")
	}
}
