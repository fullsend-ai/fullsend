package cli

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// blockingGetRefClient is a forge client whose GetRef blocks until its
// context ends, standing in for a lookup stuck behind a rate-limit wait.
type blockingGetRefClient struct {
	*forge.FakeClient
	hadDeadline atomic.Bool
}

func (c *blockingGetRefClient) GetRef(ctx context.Context, _, _, _ string) (string, error) {
	_, ok := ctx.Deadline()
	c.hadDeadline.Store(ok)
	<-ctx.Done()
	return "", ctx.Err()
}

func setAgentsRepoPinTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := agentsRepoPinTimeout
	agentsRepoPinTimeout = d
	t.Cleanup(func() { agentsRepoPinTimeout = old })
}

// TestResolveAgentsRepoPin_LookupIsBounded covers #10214: a ref lookup that
// does not answer is cut off at agentsRepoPinTimeout, and the warning says
// so, instead of holding the job until the lookup gives up on its own.
func TestResolveAgentsRepoPin_LookupIsBounded(t *testing.T) {
	setAgentsRepoPinTimeout(t, 50*time.Millisecond)
	client := &blockingGetRefClient{FakeClient: forge.NewFakeClient()}
	var out bytes.Buffer

	start := time.Now()
	_, ok := resolveAgentsRepoPin(context.Background(), client, ui.New(&out))
	elapsed := time.Since(start)

	assert.False(t, ok)
	assert.True(t, client.hadDeadline.Load(), "GetRef must run with a deadline")
	assert.Less(t, elapsed, 5*time.Second, "lookup must stop at the deadline")
	assert.Contains(t, out.String(), "lookup did not finish within 50ms")
	assert.Contains(t, out.String(), "fullsend-ai/agents@")
}

// TestResolveAgentsRepoPin_CallerCancelIsNotReportedAsTimeout checks that a
// lookup ended by the caller's own context is not blamed on the deadline.
func TestResolveAgentsRepoPin_CallerCancelIsNotReportedAsTimeout(t *testing.T) {
	client := &blockingGetRefClient{FakeClient: forge.NewFakeClient()}
	var out bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, ok := resolveAgentsRepoPin(ctx, client, ui.New(&out))

	assert.False(t, ok)
	assert.NotContains(t, out.String(), "did not finish within")
	assert.Contains(t, out.String(), context.Canceled.Error())
}

// TestResolveAgentsRepoPin_PrimaryRateLimitFailsFast covers #10214 with the
// real GitHub client: an exhausted primary quota whose reset is beyond the
// lookup deadline fails at once with a rate-limit warning rather than
// sleeping until X-RateLimit-Reset.
func TestResolveAgentsRepoPin_PrimaryRateLimitFailsFast(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("X-RateLimit-Limit", "60")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(30*time.Minute).Unix(), 10))
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
	}))
	t.Cleanup(srv.Close)
	client := gh.New("").WithBaseURL(srv.URL)
	var out bytes.Buffer

	start := time.Now()
	_, ok := resolveAgentsRepoPin(context.Background(), client, ui.New(&out))
	elapsed := time.Since(start)

	require.False(t, ok)
	assert.Less(t, elapsed, 5*time.Second, "must not wait for the rate-limit reset")
	assert.Equal(t, int32(1), calls.Load(), "an exhausted primary quota is not retried")
	assert.Contains(t, out.String(), "rate limit")
}

// TestResolveAgentsRepoPin_ResolvesWithinDeadline checks the healthy path is
// unchanged: the ref resolves to its commit.
func TestResolveAgentsRepoPin_ResolvesWithinDeadline(t *testing.T) {
	client := forge.NewFakeClient()
	sha := "abc123def456789012345678901234567890abcd"
	client.Refs["fullsend-ai/agents/heads/main"] = sha

	pin, ok := resolveAgentsRepoPin(context.Background(), client, ui.New(&bytes.Buffer{}))

	require.True(t, ok)
	assert.Equal(t, sha, pin.sha)
	assert.Equal(t, "main", pin.displayRef)
}
