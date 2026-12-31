package forgejostack

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// registryTimeout is the engine error a registry outage produces before
// the pull starts.
func registryTimeout() error {
	return fmt.Errorf("pulling %s: %w", ForgejoImage, &engineError{
		Method: http.MethodPost, Path: "/images/create", Status: http.StatusInternalServerError,
		Message: `Get "https://codeberg.org/v2/": net/http: TLS handshake timeout`,
	})
}

// recordLogs returns a logf that records its messages, and a reader.
func recordLogs() (func(string, ...any), func() []string) {
	var mu sync.Mutex
	var logs []string
	logf := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		logs = append(logs, fmt.Sprintf(format, args...))
	}
	return logf, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), logs...)
	}
}

func TestPullWithRetry_TransientThenSuccess(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.pullErrs = []error{registryTimeout(), registryTimeout()}
	logf, logs := recordLogs()

	err := pullWithRetry(context.Background(), engine, ForgejoImage, []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}, logf)
	require.NoError(t, err)
	assert.Equal(t, []string{ForgejoImage, ForgejoImage, ForgejoImage}, engine.pulled)
	got := logs()
	require.Len(t, got, 2, "each retry is logged")
	assert.Contains(t, got[0], "pulling "+ForgejoImage+" failed (attempt 1 of 4), retrying in")
	assert.Contains(t, got[0], "TLS handshake timeout")
	assert.Contains(t, got[1], "(attempt 2 of 4)")
}

func TestPullWithRetry_PermanentFailsFast(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.pullErr = fmt.Errorf("pulling %s: %w", ForgejoImage, &engineError{
		Method: http.MethodPost, Path: "/images/create", Status: http.StatusNotFound,
		Message: "manifest for " + ForgejoImage + " not found: manifest unknown",
	})
	logf, logs := recordLogs()

	err := pullWithRetry(context.Background(), engine, ForgejoImage, []time.Duration{time.Millisecond}, logf)
	require.ErrorContains(t, err, "manifest unknown")
	assert.NotContains(t, err.Error(), "gave up")
	assert.Len(t, engine.pulled, 1)
	assert.Empty(t, logs())
}

func TestPullWithRetry_GivesUpAfterMaxAttempts(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.pullErr = registryTimeout()
	logf, logs := recordLogs()

	err := pullWithRetry(context.Background(), engine, ForgejoImage, []time.Duration{time.Millisecond, time.Millisecond}, logf)
	require.ErrorContains(t, err, "TLS handshake timeout (gave up after 3 attempts)")
	var ee *engineError
	require.ErrorAs(t, err, &ee, "the last error stays inspectable")
	assert.Len(t, engine.pulled, 3)
	assert.Len(t, logs(), 2)
}

func TestPullWithRetry_ContextCancelledDuringBackoff(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.pullErr = registryTimeout()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancel as the retry is announced, just before the backoff starts.
	logf := func(string, ...any) { cancel() }

	start := time.Now()
	err := pullWithRetry(ctx, engine, ForgejoImage, []time.Duration{time.Hour}, logf)
	require.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "TLS handshake timeout", "the pull error is kept")
	assert.Less(t, time.Since(start), time.Minute, "the backoff ends with the context")
	assert.Len(t, engine.pulled, 1)
}

func TestPullWithRetry_ContextDoneAfterPull(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.pullErr = registryTimeout()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := pullWithRetry(ctx, engine, ForgejoImage, []time.Duration{time.Millisecond}, func(string, ...any) {})
	require.Error(t, err)
	assert.Len(t, engine.pulled, 1, "no retry once the context is done")
}

func TestTransientPullError(t *testing.T) {
	t.Parallel()
	engineErr := func(status int, msg string) error {
		return fmt.Errorf("pulling x: %w", &engineError{Method: http.MethodPost, Path: "/images/create", Status: status, Message: msg})
	}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"engine 500 TLS handshake timeout", engineErr(500, `Get "https://codeberg.org/v2/": net/http: TLS handshake timeout`), true},
		{"engine 500 client timeout", engineErr(500, `Get "https://codeberg.org/v2/": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`), true},
		{"engine 500 registry 503", engineErr(500, "received unexpected HTTP status: 503 Service Unavailable"), true},
		{"engine 503", engineErr(503, "service unavailable"), true},
		{"engine 429", engineErr(429, "rate limited"), true},
		{"engine 404", engineErr(404, "no such image"), false},
		{"engine 500 manifest unknown", engineErr(500, "manifest unknown"), false},
		{"engine 500 unauthorized", engineErr(500, "unauthorized: authentication required"), false},
		{"engine 500 denied", engineErr(500, "pull access denied"), false},
		{"stream TLS handshake timeout", errors.New("pulling x: net/http: TLS handshake timeout"), true},
		{"stream connection reset", errors.New("pulling x: read tcp: connection reset by peer"), true},
		{"stream unexpected EOF", errors.New("pulling x: unexpected EOF"), true},
		{"stream registry 502", errors.New("pulling x: received unexpected HTTP status: 502 Bad Gateway"), true},
		{"stream manifest unknown", errors.New("pulling x: manifest unknown"), false},
		{"stream denied", errors.New("pulling x: denied: access forbidden"), false},
		{"unrecognised", errors.New("registry unreachable"), false},
		{"context canceled", fmt.Errorf("pulling x: %w", context.Canceled), false},
		{"context deadline", fmt.Errorf("pulling x: %w", context.DeadlineExceeded), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, transientPullError(tc.err))
		})
	}
}

func TestPullJitter(t *testing.T) {
	t.Parallel()
	assert.Equal(t, time.Duration(0), pullJitter(0))
	assert.Equal(t, time.Duration(1), pullJitter(1))
	for range 100 {
		got := pullJitter(10 * time.Second)
		assert.GreaterOrEqual(t, got, 5*time.Second)
		assert.Less(t, got, 10*time.Second)
	}
}

func TestPullRetryDelays_Budget(t *testing.T) {
	t.Parallel()
	var total time.Duration
	for _, d := range pullRetryDelays {
		total += d
	}
	// Jitter waits between half and all of each delay.
	assert.GreaterOrEqual(t, total/2, time.Minute, "the retries outlast a minute-long outage")
	assert.LessOrEqual(t, total, 3*time.Minute, "a lasting outage still fails startup promptly")
}
