package vertexauth

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fastRetry keeps retry tests quick while exercising the backoff loop.
var fastRetry = retryPolicy{maxAttempts: 3, baseDelay: time.Millisecond, maxDelay: 4 * time.Millisecond}

const testOIDCEndpoint = "https://token.actions.githubusercontent.com/token"

// statusSequenceClient answers each request with the next status in
// statuses (repeating the last one), and a valid token body on 200.
func statusSequenceClient(calls *atomic.Int32, statuses ...int) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		n := int(calls.Add(1)) - 1
		status := statuses[min(n, len(statuses)-1)]
		body := "upstream failure"
		if status == http.StatusOK {
			body = `{"value":"oidc-token"}`
		}
		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(bytes.NewReader([]byte(body))),
			Header:     make(http.Header),
		}, nil
	})}
}

type retryCall struct {
	attempt int
	err     string
	delay   time.Duration
}

func TestFetchOIDCTokenWithRetry_RecoversFromTransient5xx(t *testing.T) {
	var calls atomic.Int32
	client := statusSequenceClient(&calls, http.StatusServiceUnavailable, http.StatusGatewayTimeout, http.StatusOK)
	var retries []retryCall
	token, tokenJSON, err := fetchOIDCTokenWithRetry(context.Background(), client, testOIDCEndpoint, "request-secret", fastRetry,
		func(attempt int, err error, delay time.Duration) {
			retries = append(retries, retryCall{attempt, err.Error(), delay})
		})
	require.NoError(t, err)
	assert.Equal(t, "oidc-token", token)
	assert.JSONEq(t, `{"value":"oidc-token"}`, string(tokenJSON))
	assert.Equal(t, int32(3), calls.Load())
	assert.Equal(t, []retryCall{
		{1, "GitHub OIDC endpoint returned HTTP 503", time.Millisecond},
		{2, "GitHub OIDC endpoint returned HTTP 504", 2 * time.Millisecond},
	}, retries)
}

func TestFetchOIDCTokenWithRetry_GivesUpAfterMaxAttempts(t *testing.T) {
	var calls atomic.Int32
	client := statusSequenceClient(&calls, http.StatusServiceUnavailable)
	retries := 0
	_, _, err := fetchOIDCTokenWithRetry(context.Background(), client, testOIDCEndpoint, "request-secret", fastRetry,
		func(int, error, time.Duration) { retries++ })
	require.ErrorContains(t, err, "GitHub OIDC endpoint returned HTTP 503")
	assert.ErrorContains(t, err, "gave up after 3 attempts")
	assert.NotContains(t, err.Error(), "upstream failure")
	assert.NotContains(t, err.Error(), "request-secret")
	assert.Equal(t, int32(3), calls.Load())
	assert.Equal(t, 2, retries)
}

func TestFetchOIDCTokenWithRetry_RetriesTransportErrors(t *testing.T) {
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return nil, errors.New("connection reset")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader([]byte(`{"value":"oidc-token"}`))),
			Header:     make(http.Header),
		}, nil
	})}
	token, _, err := fetchOIDCTokenWithRetry(context.Background(), client, testOIDCEndpoint, "request-secret", fastRetry, nil)
	require.NoError(t, err)
	assert.Equal(t, "oidc-token", token)
	assert.Equal(t, int32(2), calls.Load())
}

func TestFetchOIDCTokenWithRetry_DoesNotRetryPermanentFailures(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		wantErr string
	}{
		{name: "unauthorized", status: http.StatusUnauthorized, wantErr: "HTTP 401"},
		{name: "forbidden", status: http.StatusForbidden, wantErr: "HTTP 403"},
		{name: "too many requests", status: http.StatusTooManyRequests, wantErr: "HTTP 429"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			client := statusSequenceClient(&calls, tt.status)
			_, _, err := fetchOIDCTokenWithRetry(context.Background(), client, testOIDCEndpoint, "request-secret", fastRetry,
				func(int, error, time.Duration) { t.Fatal("unexpected retry") })
			require.ErrorContains(t, err, tt.wantErr)
			assert.NotContains(t, err.Error(), "gave up")
			assert.Equal(t, int32(1), calls.Load())
		})
	}

	t.Run("invalid body", func(t *testing.T) {
		var calls atomic.Int32
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader([]byte("not-json"))),
				Header:     make(http.Header),
			}, nil
		})}
		_, _, err := fetchOIDCTokenWithRetry(context.Background(), client, testOIDCEndpoint, "request-secret", fastRetry, nil)
		require.ErrorContains(t, err, "invalid token response")
		assert.Equal(t, int32(1), calls.Load())
	})
}

func TestFetchOIDCTokenWithRetry_StopsWhenContextCancelledDuringBackoff(t *testing.T) {
	var calls atomic.Int32
	client := statusSequenceClient(&calls, http.StatusServiceUnavailable)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	slow := retryPolicy{maxAttempts: 5, baseDelay: time.Hour}
	start := time.Now()
	_, _, err := fetchOIDCTokenWithRetry(ctx, client, testOIDCEndpoint, "request-secret", slow,
		func(int, error, time.Duration) { cancel() })
	require.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "HTTP 503")
	assert.Less(t, time.Since(start), 10*time.Second)
	assert.Equal(t, int32(1), calls.Load())
}

func TestFetchOIDCTokenWithRetry_StopsWhenWindowExpires(t *testing.T) {
	var calls atomic.Int32
	client := statusSequenceClient(&calls, http.StatusServiceUnavailable)
	// A window that has already elapsed after the first attempt allows no
	// retries even though maxAttempts would.
	p := retryPolicy{maxAttempts: 5, baseDelay: time.Millisecond, window: time.Nanosecond}
	_, _, err := fetchOIDCTokenWithRetry(context.Background(), client, testOIDCEndpoint, "request-secret", p, nil)
	require.ErrorContains(t, err, "gave up after 1 attempts")
	assert.Equal(t, int32(1), calls.Load())
}

func TestRetryPolicyNextDelay(t *testing.T) {
	p := retryPolicy{baseDelay: time.Second, maxDelay: 8 * time.Second, window: 60 * time.Second}
	tests := []struct {
		attempts  int
		elapsed   time.Duration
		wantDelay time.Duration
		wantOK    bool
	}{
		{attempts: 1, elapsed: 0, wantDelay: time.Second, wantOK: true},
		{attempts: 3, elapsed: 3 * time.Second, wantDelay: 4 * time.Second, wantOK: true},
		{attempts: 6, elapsed: 20 * time.Second, wantDelay: 8 * time.Second, wantOK: true},
		{attempts: 9, elapsed: 55 * time.Second, wantDelay: 5 * time.Second, wantOK: true},
		{attempts: 10, elapsed: 60 * time.Second, wantDelay: 0, wantOK: false},
	}
	for _, tt := range tests {
		delay, ok := p.nextDelay(tt.attempts, tt.elapsed)
		assert.Equal(t, tt.wantDelay, delay, "attempts=%d elapsed=%s", tt.attempts, tt.elapsed)
		assert.Equal(t, tt.wantOK, ok, "attempts=%d elapsed=%s", tt.attempts, tt.elapsed)
	}
}

func TestDefaultOIDCRetryMatchesMintPolicy(t *testing.T) {
	assert.Equal(t, retryPolicy{
		maxAttempts: 15,
		baseDelay:   time.Second,
		maxDelay:    8 * time.Second,
		window:      60 * time.Second,
	}, defaultOIDCRetry)
}

// The full preparation succeeds when GitHub's OIDC endpoint recovers from
// a transient 503, and reports each retry through Config.OnRetry (#9317).
func TestPrepareGitHubWIFRetriesTransientOIDCFailure(t *testing.T) {
	var oidcCalls atomic.Int32
	oidc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if oidcCalls.Add(1) == 1 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"value":"github-oidc-token"}`)
	}))
	t.Cleanup(oidc.Close)
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"google-access-token","issued_token_type":"urn:ietf:params:oauth:token-type:access_token","token_type":"Bearer","expires_in":3600}`)
	}))
	t.Cleanup(sts.Close)

	var retries []int
	env, cleanup, err := prepareGitHubWIF(context.Background(), Config{
		ProjectID:                "example-project",
		WorkloadIdentityProvider: testWIFProvider,
		OIDCRequestURL:           oidc.URL,
		OIDCRequestToken:         "runner-request-secret",
		TempDir:                  t.TempDir(),
		OnRetry:                  func(attempt int, _ error, _ time.Duration) { retries = append(retries, attempt) },
	}, prepareOptions{stsEndpoint: sts.URL, httpClient: oidc.Client(), oidcRetry: fastRetry})
	require.NoError(t, err)
	t.Cleanup(cleanup)
	assert.FileExists(t, env["GOOGLE_APPLICATION_CREDENTIALS"])
	assert.Equal(t, int32(2), oidcCalls.Load())
	assert.Equal(t, []int{1}, retries)
}
