package jira

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noBackoff makes retries immediate in tests.
func noBackoff(*http.Response, int) time.Duration { return 0 }

// roundTripFunc adapts a function to http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// testResponse returns a response with status and body for req.
func testResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

// connectErr is the error a dial that never completes returns.
func connectErr() error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: &timeoutErr{}}
}

// timeoutErr is a net.Error that reports a timeout.
type timeoutErr struct{}

func (*timeoutErr) Error() string   { return "i/o timeout" }
func (*timeoutErr) Timeout() bool   { return true }
func (*timeoutErr) Temporary() bool { return true }

const tenantInfoBody = `{"cloudId":"` + testCloudID + `"}`

// newTenantClient returns a gateway client whose requests go to rt, with
// no backoff between retries.
func newTenantClient(t *testing.T, rt http.RoundTripper, opts ...Option) *LiveClient {
	t.Helper()
	all := append([]Option{WithHTTPClient(&http.Client{Transport: rt})}, opts...)
	client, err := NewScoped(ScopedConfig{BaseURL: "https://example.atlassian.net", APIURL: "https://api.example.com"},
		Credentials{Token: testToken}, all...)
	require.NoError(t, err)
	client.backoff = noBackoff
	return client
}

func TestFetchCloudID_RetriesTransientErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		fail func(req *http.Request) (*http.Response, error)
	}{
		{name: "connect timeout", fail: func(*http.Request) (*http.Response, error) { return nil, connectErr() }},
		{name: "response timeout", fail: func(*http.Request) (*http.Response, error) { return nil, &timeoutErr{} }},
		{name: "connection reset", fail: func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF }},
		{name: "503", fail: func(req *http.Request) (*http.Response, error) {
			return testResponse(req, http.StatusServiceUnavailable, ""), nil
		}},
		{name: "429", fail: func(req *http.Request) (*http.Response, error) {
			return testResponse(req, http.StatusTooManyRequests, ""), nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			client := newTenantClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) <= 2 {
					return tt.fail(req)
				}
				return testResponse(req, http.StatusOK, tenantInfoBody), nil
			}))
			got, err := client.fetchCloudID(context.Background())
			require.NoError(t, err)
			assert.Equal(t, testCloudID, got)
			assert.Equal(t, int32(3), calls.Load())
		})
	}
}

func TestFetchCloudID_GivesUpAfterMaxRetries(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	client := newTenantClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		n := calls.Add(1)
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: fmt.Errorf("attempt %d failed", n)}
	}))
	_, err := client.fetchCloudID(context.Background())
	require.Error(t, err)
	assert.Equal(t, int32(maxRetries), calls.Load())
	assert.Contains(t, err.Error(), "discover cloud ID")
	assert.Contains(t, err.Error(), fmt.Sprintf("attempt %d failed", maxRetries), "the last error is returned")
}

func TestFetchCloudID_DoesNotRetryPermanentErrors(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	client := newTenantClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		return testResponse(req, http.StatusNotFound, "{}"), nil
	}))
	_, err := client.fetchCloudID(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected status 404")
	assert.Equal(t, int32(1), calls.Load())
}

func TestFetchCloudID_HonoursContextCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	client := newTenantClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, connectErr()
	}))
	client.backoff = func(*http.Response, int) time.Duration {
		cancel()
		return time.Hour
	}
	_, err := client.fetchCloudID(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, err.Error(), "discover cloud ID", "the last attempt's error is kept")
	assert.Equal(t, int32(1), calls.Load())
}

func TestFetchCloudID_StopsWhenContextEndsDuringAttempt(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	client := newTenantClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		cancel()
		return nil, context.Canceled
	}))
	_, err := client.fetchCloudID(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int32(1), calls.Load())
}

// TestFetchCloudID_HungAttemptIsRetried checks that each attempt carries its
// own deadline of at most cloudIDAttemptTimeout, so a hung attempt ends and
// the next one, on a fresh request, can succeed.
func TestFetchCloudID_HungAttemptIsRetried(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	client := newTenantClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		deadline, ok := req.Context().Deadline()
		if !ok || time.Until(deadline) > cloudIDAttemptTimeout {
			return nil, errors.New("attempt has no per-attempt deadline")
		}
		if calls.Add(1) == 1 {
			return nil, fmt.Errorf("hung: %w", context.DeadlineExceeded)
		}
		return testResponse(req, http.StatusOK, tenantInfoBody), nil
	}))
	got, err := client.fetchCloudID(context.Background())
	require.NoError(t, err)
	assert.Equal(t, testCloudID, got)
	assert.Equal(t, int32(2), calls.Load())
}

func TestCloudIDDiscoveryTimeout_FitsEveryAttempt(t *testing.T) {
	t.Parallel()
	var backoff time.Duration
	for attempt := range maxRetries - 1 {
		backoff += time.Duration(1<<attempt) * time.Second
	}
	assert.Equal(t, maxBackoffTotal, backoff)
	assert.Equal(t, maxRetries*cloudIDAttemptTimeout+backoff, CloudIDDiscoveryTimeout)
}

func TestCloudIDWait_CapsAtBackoff(t *testing.T) {
	t.Parallel()
	assert.Equal(t, 1*time.Second, cloudIDWait(300*time.Second, 0))
	assert.Equal(t, 8*time.Second, cloudIDWait(120*time.Second, 3))
	assert.Equal(t, 500*time.Millisecond, cloudIDWait(500*time.Millisecond, 2), "shorter delays are kept")
	var total time.Duration
	for attempt := range maxRetries - 1 {
		total += cloudIDWait(300*time.Second, attempt)
	}
	assert.Equal(t, maxBackoffTotal, total)
}

// TestFetchCloudID_LongRetryAfterStillRetries checks that a Retry-After far
// beyond the discovery budget does not use up the caller's deadline before
// the second attempt.
func TestFetchCloudID_LongRetryAfterStillRetries(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	client := newTenantClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			resp := testResponse(req, http.StatusServiceUnavailable, "")
			resp.Header.Set("Retry-After", "120")
			return resp, nil
		}
		return testResponse(req, http.StatusOK, tenantInfoBody), nil
	}))
	client.backoff = retryDelay
	ctx, cancel := context.WithTimeout(context.Background(), CloudIDDiscoveryTimeout)
	defer cancel()
	got, err := client.fetchCloudID(ctx)
	require.NoError(t, err)
	assert.Equal(t, testCloudID, got)
	assert.Equal(t, int32(2), calls.Load())
}

func TestWithCloudID_SkipsDiscovery(t *testing.T) {
	t.Parallel()
	var tenantCalls atomic.Int32
	var gotPath atomic.Value
	client := newTenantClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/_edge/tenant_info" {
			tenantCalls.Add(1)
			return testResponse(req, http.StatusOK, tenantInfoBody), nil
		}
		gotPath.Store(req.URL.Path)
		return testResponse(req, http.StatusOK, `{"accountId":"acct-1"}`), nil
	}), WithCloudID(testCloudID))
	user, err := client.GetMyself(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "acct-1", user.AccountID)
	assert.Equal(t, "/ex/jira/"+testCloudID+"/rest/api/3/myself", gotPath.Load())
	assert.Equal(t, int32(0), tenantCalls.Load(), "a supplied cloud ID is not rediscovered")
}

func TestWithCloudID_Rejected(t *testing.T) {
	t.Parallel()
	_, err := NewScoped(ScopedConfig{BaseURL: "https://example.atlassian.net"}, Credentials{Token: testToken},
		WithCloudID("../../admin"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid cloud ID")

	_, err = New(testToken, WithBaseURL("https://example.atlassian.net"), WithCloudID(testCloudID))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "API gateway")
}

func TestDo_RetriesNonIdempotentOnlyOnConnectError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		err         error
		wantCalls   int32
		wantErr     bool
		wantUnknown bool
	}{
		{name: "connect timeout: request never sent", err: connectErr(), wantCalls: 2},
		{name: "DNS failure: request never sent", err: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host"}}, wantCalls: 2},
		{name: "response timeout: request may have been processed", err: &timeoutErr{}, wantCalls: 1, wantErr: true, wantUnknown: true},
		{name: "connection reset after write", err: io.ErrUnexpectedEOF, wantCalls: 1, wantErr: true, wantUnknown: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			client := newTenantClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/_edge/tenant_info" {
					return testResponse(req, http.StatusOK, tenantInfoBody), nil
				}
				if calls.Add(1) == 1 {
					return nil, tt.err
				}
				return testResponse(req, http.StatusCreated, `{"id":"10001"}`), nil
			}), WithCloudID(testCloudID))
			var comment Comment
			err := client.do(context.Background(), http.MethodPost, "/issue/PROJ-1/comment", strings.NewReader(`{}`), &comment)
			assert.Equal(t, tt.wantCalls, calls.Load())
			assert.Equal(t, tt.wantUnknown, errors.Is(err, errOutcomeUnknown))
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "10001", comment.ID)
		})
	}
}

func TestDo_DoesNotRetryNonIdempotent4xx(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	client := newTenantClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		return testResponse(req, http.StatusBadRequest, `{"errorMessages":["bad"]}`), nil
	}), WithCloudID(testCloudID))
	_, err := client.CreateComment(context.Background(), "PROJ-1", "x")
	require.Error(t, err)
	assert.Equal(t, int32(1), calls.Load())
}

func TestRetryErrorClass(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		resp *http.Response
		err  error
		want string
	}{
		{name: "status", resp: &http.Response{StatusCode: http.StatusServiceUnavailable}, want: "HTTP 503"},
		{name: "connect timeout", err: connectErr(), want: "connect timeout"},
		{name: "connect refused", err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}, want: "connect error"},
		{name: "TLS handshake timeout", err: errors.New("net/http: TLS handshake timeout"), want: "TLS handshake timeout"},
		{name: "response timeout", err: &timeoutErr{}, want: "response timeout"},
		{name: "other", err: io.ErrUnexpectedEOF, want: "connection error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, retryErrorClass(tt.resp, tt.err))
		})
	}
}

// TestLogRetry is not parallel: it redirects the standard logger.
func TestLogRetry(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	logRetry("POST /issue/PROJ-1/comment", 0, nil, connectErr(), 1500*time.Millisecond)
	logRetry("GET /myself", 1, &http.Response{StatusCode: http.StatusTooManyRequests}, nil, time.Second)

	out := buf.String()
	assert.Contains(t, out, "jira: POST /issue/PROJ-1/comment: attempt 1/5 failed (connect timeout): dial tcp: i/o timeout; retrying in 1.5s")
	assert.Contains(t, out, "jira: GET /myself: attempt 2/5 failed (HTTP 429); retrying in 1s")
}

func TestNewTransport_ConnectTimeouts(t *testing.T) {
	t.Parallel()
	client, err := New(testToken, WithBaseURL("https://example.atlassian.net"))
	require.NoError(t, err)
	tr, ok := client.httpClient.Transport.(*http.Transport)
	require.True(t, ok, "the default client sets its own transport")
	assert.Equal(t, tlsHandshakeTimeout, tr.TLSHandshakeTimeout)
	assert.NotNil(t, tr.DialContext)
	assert.NotNil(t, tr.Proxy, "proxy settings from the environment are kept")
	assert.Equal(t, requestTimeout, client.httpClient.Timeout)
}

// TestNewTransport_DialTimeout checks that the transport reports a
// connection that never opens as a connect error, which do retries for any
// method.
func TestNewTransport_DialTimeout(t *testing.T) {
	t.Parallel()
	tr := newTransport()
	// A context deadline shorter than connectTimeout stands in for a SYN
	// that is never answered; the error must still be a dial error.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	// 192.0.2.0/24 (TEST-NET-1) is reserved and never routed.
	conn, err := tr.DialContext(ctx, "tcp", "192.0.2.1:443")
	if conn != nil {
		_ = conn.Close()
	}
	require.Error(t, err)
	assert.True(t, isConnectError(err), "dial failures are connect errors: %v", err)
}
