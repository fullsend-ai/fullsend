package oidcfetch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/retry"
)

func TestGet_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "bearer tok", r.Header.Get("Authorization"))
		_, _ = io.WriteString(w, `{"value":"jwt"}`)
	}))
	defer srv.Close()

	body, err := Get(context.Background(), srv.Client(), srv.URL, "bearer tok", 0)
	require.NoError(t, err)
	assert.Equal(t, `{"value":"jwt"}`, string(body))
}

func TestGet_StatusClassification(t *testing.T) {
	tests := []struct {
		status    int
		retryable bool
	}{
		{http.StatusInternalServerError, true},
		{http.StatusServiceUnavailable, true},
		{http.StatusTooManyRequests, true},
		{http.StatusBadRequest, false},
		{http.StatusUnauthorized, false},
		{http.StatusForbidden, false},
		{http.StatusNotFound, false},
		{http.StatusNoContent, false},
	}
	for _, tt := range tests {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
			}))
			defer srv.Close()

			_, err := Get(context.Background(), srv.Client(), srv.URL, "bearer tok", 0)
			require.Error(t, err)
			assert.Equal(t, tt.retryable, retry.IsRetryable(err))
			assert.Contains(t, err.Error(), "OIDC endpoint returned HTTP")
		})
	}
}

func TestGet_ErrorExcerpt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "  "+strings.Repeat("x", 50)+"  ")
	}))
	defer srv.Close()

	_, err := Get(context.Background(), srv.Client(), srv.URL, "bearer tok", 0)
	require.Error(t, err)
	assert.Equal(t, "OIDC endpoint returned HTTP 503", err.Error(), "no body without an excerpt length")

	_, err = Get(context.Background(), srv.Client(), srv.URL, "bearer tok", 10)
	require.Error(t, err)
	assert.Equal(t, "OIDC endpoint returned HTTP 503: "+strings.Repeat("x", 10)+"...", err.Error())
	assert.True(t, retry.IsRetryable(err))
}

func TestGet_TransportErrorRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	addr := srv.URL
	srv.Close()

	_, err := Get(context.Background(), http.DefaultClient, addr, "bearer tok", 0)
	require.Error(t, err)
	assert.True(t, retry.IsRetryable(err))
	assert.Contains(t, err.Error(), "requesting OIDC token")
}

func TestGet_CancelledContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := Get(ctx, srv.Client(), srv.URL, "bearer tok", 0)
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.Canceled))
}

// stalledBody blocks Read until its context is done, then returns the
// context's error, like a response body cut off by a caller deadline.
type stalledBody struct{ ctx context.Context }

func (b stalledBody) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}
func (stalledBody) Close() error { return nil }

type stalledDoer struct{ status int }

func (d stalledDoer) Do(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: d.status, Body: stalledBody{req.Context()}}, nil
}

// A non-200 whose body stalls until the caller's context ends keeps the
// context cause in the returned error.
func TestGet_NonOKBodyReadKeepsContextCause(t *testing.T) {
	for name, mk := range map[string]func() (context.Context, context.CancelFunc){
		"canceled": func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(10*time.Millisecond, cancel)
			return ctx, cancel
		},
		"deadline": func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 10*time.Millisecond)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := mk()
			defer cancel()

			_, err := Get(ctx, stalledDoer{http.StatusServiceUnavailable}, "http://example.invalid", "bearer tok", 0)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ctx.Err()), "got %v", err)
			assert.Contains(t, err.Error(), "OIDC endpoint returned HTTP 503")
		})
	}
}

func TestGet_BuildRequestErrorNotRetryable(t *testing.T) {
	_, err := Get(context.Background(), http.DefaultClient, "http://bad\x7furl", "bearer tok", 0)
	require.Error(t, err)
	assert.False(t, retry.IsRetryable(err))
}

// A 200 whose body is cut off mid-read is retryable.
func TestGet_BodyReadFailureRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "short")
	}))
	defer srv.Close()

	_, err := Get(context.Background(), srv.Client(), srv.URL, "bearer tok", 0)
	require.Error(t, err)
	assert.True(t, retry.IsRetryable(err))
	assert.Contains(t, err.Error(), "reading OIDC token response")
}

// A 200 body longer than maxBody is rejected, not truncated, and is not
// retried; a body of exactly maxBody bytes is accepted.
func TestGet_OversizedBodyRejected(t *testing.T) {
	// A valid JSON prefix followed by padding past the limit must not be
	// accepted as its truncated prefix.
	pad := func(n int) string { return `{"value":"jwt"}` + strings.Repeat(" ", n-len(`{"value":"jwt"}`)) }

	for name, tt := range map[string]struct {
		size    int
		wantErr bool
	}{
		"exactly at the limit": {size: maxBody},
		"one byte over":        {size: maxBody + 1, wantErr: true},
		"far over":             {size: 1 << 20, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, pad(tt.size))
			}))
			defer srv.Close()

			body, err := Get(context.Background(), srv.Client(), srv.URL, "bearer tok", 0)
			if !tt.wantErr {
				require.NoError(t, err)
				assert.Len(t, body, tt.size)
				return
			}
			require.Error(t, err)
			assert.False(t, retry.IsRetryable(err))
			assert.Contains(t, err.Error(), "exceeds 65536 bytes")
		})
	}
}

// DefaultRetryPolicy is the schedule shared by the mint client and the
// Vertex credential setup: 1s doubling to an 8s cap, no new attempt after
// 60s, jittered, with MaxAttempts above what the window allows.
func TestDefaultRetryPolicy(t *testing.T) {
	p := DefaultRetryPolicy
	assert.Equal(t, time.Second, p.BaseDelay)
	assert.Equal(t, 8*time.Second, p.MaxDelay)
	assert.Equal(t, 60*time.Second, p.Window)
	assert.Equal(t, 20, p.MaxAttempts)
	require.NotNil(t, p.Jitter)

	got := p.Jitter(8 * time.Second)
	assert.GreaterOrEqual(t, got, 4*time.Second)
	assert.LessOrEqual(t, got, 8*time.Second)

	p.Jitter = nil
	for attempts, want := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second} {
		delay, ok := p.NextDelay(attempts+1, 0)
		assert.True(t, ok)
		assert.Equal(t, want, delay, "attempts=%d", attempts+1)
	}
	_, ok := p.NextDelay(10, 60*time.Second)
	assert.False(t, ok)

	// With fast failures the window, not MaxAttempts, ends the retries,
	// even when every delay draws the minimum jitter.
	p.Jitter = func(d time.Duration) time.Duration { return d / 2 }
	var lastStart time.Duration
	attempts := 1
	for ; attempts < p.MaxAttempts; attempts++ {
		d, ok := p.NextDelay(attempts, lastStart)
		if !ok {
			break
		}
		lastStart += d
	}
	assert.Equal(t, p.Window, lastStart)
	assert.Less(t, attempts, p.MaxAttempts)
}
