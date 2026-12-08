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
