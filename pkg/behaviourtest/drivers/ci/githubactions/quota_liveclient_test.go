package githubactions

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/failclass"
)

// quotaServer answers the first request with a healthy core quota and an
// empty artifact listing, and every later request with GitHub's
// exhausted-quota 403, whose core quota resets at reset.
func quotaServer(t *testing.T, reset time.Time) *httptest.Server {
	t.Helper()
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Resource", "core")
		if requests.Add(1) == 1 {
			w.Header().Set("X-RateLimit-Remaining", "4999")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
			_, _ = w.Write([]byte(`{"total_count":0,"artifacts":[]}`))
			return
		}
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestWaitForHarnessAgent_LiveClientQuotaExhausted runs the wait against
// the real GitHub client, so the client's own handling of an exhausted
// quota decides what the poll returns. The driver's clock is the real
// one, as the client's is, so the reset and the wait's deadline are
// compared on one clock. The client starts healthy: its first response
// carries quota left, and the next one exhausts it.
func TestWaitForHarnessAgent_LiveClientQuotaExhausted(t *testing.T) {
	t.Parallel()

	t.Run("reset past the cached fetch's 10m bound", func(t *testing.T) {
		t.Parallel()

		// The client fails the listing at once with a rate-limit error:
		// the reset is past even the detached fetch's own deadline.
		srv := quotaServer(t, time.Now().Add(30*time.Minute))
		client := gh.New("tok").WithBaseURL(srv.URL)
		d := &Driver{Client: client, afterFunc: instantAfter, nowFunc: time.Now}

		start := time.Now()
		_, err := d.WaitForHarnessAgent(context.Background(), "org", "repo", "triage", start)
		require.Error(t, err)
		assert.Less(t, time.Since(start), 10*time.Second, "the wait must end at once")
		assert.True(t, behaviourfail.Is(err), "the error must carry the infrastructure mark: %v", err)
		assert.Equal(t, behaviourfail.Infrastructure, failclass.Classify(err))
		var apiErr *gh.APIError
		require.True(t, errors.As(err, &apiErr), "the poll's rate-limit error stays reachable: %v", err)
		assert.True(t, gh.IsRateLimitError(apiErr))
		assert.Contains(t, err.Error(), `harness agent "triage" did not complete successfully; github core quota for org "org" is exhausted until `)
	})

	t.Run("reset inside the 10m bound but after the wait deadline", func(t *testing.T) {
		t.Parallel()

		// The cached listing sleeps towards a reset inside its detached
		// fetch's bound, so the poll is cut short by the wait's deadline
		// and records no rate-limit error; the reading it left ends the
		// wait. To keep the test short, the wait started dispatchWait -
		// budget ago: the clock's first reading, which sets the
		// deadline, is backdated, and every later reading is real time,
		// so each poll's budget is real time too.
		// The 2s above pollMinBudget leaves room for a slow -race runner
		// to reach the first poll before less than pollMinBudget remains.
		budget := pollMinBudget + 2*time.Second
		reset := time.Now().Add(8 * time.Minute)
		srv := quotaServer(t, reset)
		// Hold the client's sleep towards the reset until the test ends,
		// then let its retries run out.
		release := make(chan time.Time)
		t.Cleanup(func() { close(release) })
		client := gh.New("tok").WithBaseURL(srv.URL).WithAfterFunc(func(time.Duration) <-chan time.Time { return release })
		var readings atomic.Int64
		d := &Driver{Client: client, afterFunc: instantAfter, nowFunc: func() time.Time {
			if readings.Add(1) == 1 {
				return time.Now().Add(budget - dispatchWait)
			}
			return time.Now()
		}}

		start := time.Now()
		_, err := d.WaitForHarnessAgent(context.Background(), "org", "repo", "triage", start)
		require.Error(t, err)
		elapsed := time.Since(start)
		assert.GreaterOrEqual(t, elapsed, budget-time.Second, "the poll is cut short by the wait's deadline")
		assert.Less(t, elapsed, budget+10*time.Second, "the wait must end at its first poll's deadline")
		assert.True(t, behaviourfail.Is(err), "the error must carry the infrastructure mark: %v", err)
		assert.Equal(t, behaviourfail.Infrastructure, failclass.Classify(err))
		assert.Contains(t, err.Error(), `harness agent "triage" did not complete successfully; github core quota for org "org" is exhausted until `+
			time.Unix(reset.Unix(), 0).UTC().Format(time.RFC3339))
	})
}
