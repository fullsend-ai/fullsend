package cli

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

const (
	gpMainSHA     = "1111111111111111111111111111111111111111"
	gpTagObjSHA   = "2222222222222222222222222222222222222222"
	gpTagCommit   = "3333333333333333333333333333333333333333"
	gpLightTagSHA = "4444444444444444444444444444444444444444"
	gpAPISHA      = "5555555555555555555555555555555555555555"
)

// gpPkt encodes s as one pkt-line.
func gpPkt(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

// gpAdvert builds a v0 upload-pack advertisement from "<sha> <refname>"
// lines; the first carries a capability list, as git sends it.
func gpAdvert(refs ...string) string {
	var b strings.Builder
	b.WriteString(gpPkt("# service=git-upload-pack\n"))
	b.WriteString("0000")
	for i, r := range refs {
		if i == 0 {
			r += "\x00multi_ack thin-pack side-band agent=git/test"
		}
		b.WriteString(gpPkt(r + "\n"))
	}
	b.WriteString("0000")
	return b.String()
}

func gpStandardAdvert() string {
	return gpAdvert(
		gpMainSHA+" HEAD",
		gpMainSHA+" refs/heads/main",
		"6666666666666666666666666666666666666666 refs/pull/1/head",
		gpTagObjSHA+" refs/tags/v1.2.3",
		gpTagCommit+" refs/tags/v1.2.3^{}",
		gpLightTagSHA+" refs/tags/v1.3.0",
		"7777777777777777777777777777777777777777 refs/tags/v1.4.0",
		"8888888888888888888888888888888888888888 refs/tags/v1.4.0^{}",
	)
}

// gitProtoServer serves a REST API (under /api/v3) and a git smart-HTTP
// advertisement from one host, counting requests to each.
type gitProtoServer struct {
	*httptest.Server
	apiCalls atomic.Int32
	gitCalls atomic.Int32
}

// newGitProtoServer starts the server. advert and gitStatus describe the
// git endpoint; apiStatus is the status the REST API ref endpoint returns
// (200 serves gpAPISHA for any ref).
func newGitProtoServer(t *testing.T, advert string, gitStatus, apiStatus int) *gitProtoServer {
	t.Helper()
	s := &gitProtoServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v3/"):
			s.apiCalls.Add(1)
			if apiStatus != http.StatusOK {
				if apiStatus == http.StatusTooManyRequests {
					// A rate-limit response that asks for a wait far
					// beyond the lookup budget.
					w.Header().Set("Retry-After", "60")
				}
				w.WriteHeader(apiStatus)
				_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{"object":{"sha":%q,"type":"commit"}}`, gpAPISHA)
		case r.URL.Path == "/fullsend-ai/agents.git/info/refs" && r.URL.Query().Get("service") == "git-upload-pack":
			s.gitCalls.Add(1)
			assert.Empty(t, r.Header.Get("Authorization"), "the git request must not carry credentials")
			w.WriteHeader(gitStatus)
			_, _ = w.Write([]byte(advert))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	old := githubServerBaseURLFn
	githubServerBaseURLFn = func() string { return s.URL }
	t.Cleanup(func() { githubServerBaseURLFn = old })
	return s
}

func (s *gitProtoServer) client(token string) *gh.LiveClient {
	return gh.New(token).WithBaseURL(s.URL + "/api/v3")
}

func TestResolveAgentsRefViaGitProtocol(t *testing.T) {
	t.Run("branch", func(t *testing.T) {
		srv := newGitProtoServer(t, gpStandardAdvert(), http.StatusOK, http.StatusOK)
		sha, err := resolveAgentsRefViaGitProtocol(context.Background(), srv.client(""), "heads/main")
		require.NoError(t, err)
		assert.Equal(t, gpMainSHA, sha)
		assert.Equal(t, int32(1), srv.gitCalls.Load())
		assert.Zero(t, srv.apiCalls.Load())
	})
	t.Run("annotated tag", func(t *testing.T) {
		srv := newGitProtoServer(t, gpStandardAdvert(), http.StatusOK, http.StatusOK)
		sha, err := resolveAgentsRefViaGitProtocol(context.Background(), srv.client(""), "tags/v1.2.3")
		require.NoError(t, err)
		assert.Equal(t, gpTagCommit, sha)
	})
	t.Run("lightweight tag", func(t *testing.T) {
		srv := newGitProtoServer(t, gpStandardAdvert(), http.StatusOK, http.StatusOK)
		sha, err := resolveAgentsRefViaGitProtocol(context.Background(), srv.client(""), "tags/v1.3.0")
		require.NoError(t, err)
		assert.Equal(t, gpLightTagSHA, sha)
	})
	t.Run("non-200", func(t *testing.T) {
		srv := newGitProtoServer(t, "nope", http.StatusForbidden, http.StatusOK)
		_, err := resolveAgentsRefViaGitProtocol(context.Background(), srv.client(""), "heads/main")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "HTTP status 403")
	})
	t.Run("missing ref", func(t *testing.T) {
		srv := newGitProtoServer(t, gpStandardAdvert(), http.StatusOK, http.StatusOK)
		_, err := resolveAgentsRefViaGitProtocol(context.Background(), srv.client(""), "tags/v0.0.1")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})
	t.Run("a client that is not a GitHub API client is refused", func(t *testing.T) {
		_, err := resolveAgentsRefViaGitProtocol(context.Background(), forge.NewFakeClient(), "heads/main")
		require.Error(t, err)
	})
}

func TestAgentsRepoGitHostURL(t *testing.T) {
	assert.Equal(t, "https://github.com", agentsRepoGitHostURL(gh.New("")), "github.com by default")
	assert.Equal(t, "", agentsRepoGitHostURL(forge.NewFakeClient()))

	old := githubServerBaseURLFn
	t.Cleanup(func() { githubServerBaseURLFn = old })
	githubServerBaseURLFn = func() string { return "https://ghe.example.com" }
	assert.Equal(t, "https://ghe.example.com",
		agentsRepoGitHostURL(gh.New("").WithBaseURL("https://ghe.example.com/api/v3")),
		"the configured instance for a client on its API")
	assert.Equal(t, "", agentsRepoGitHostURL(gh.New("").WithBaseURL("https://other.example.com/api/v3")),
		"an API that is neither github.com nor the configured instance's")
}

func TestResolveAgentsRepoPin_NoTokenUsesGitProtocolFirst(t *testing.T) {
	srv := newGitProtoServer(t, gpStandardAdvert(), http.StatusOK, http.StatusOK)
	var out bytes.Buffer

	pin, ok := resolveAgentsRepoPin(context.Background(), srv.client(""), ui.New(&out))

	require.True(t, ok)
	assert.Equal(t, gpMainSHA, pin.sha)
	assert.Equal(t, int32(1), srv.gitCalls.Load())
	assert.Zero(t, srv.apiCalls.Load(), "GetRef must not spend the unauthenticated API quota")
	assert.NotContains(t, out.String(), "resolved via", "no fallback was used")
}

func TestResolveAgentsRepoPin_NoTokenFallsBackToAPI(t *testing.T) {
	srv := newGitProtoServer(t, "broken", http.StatusBadGateway, http.StatusOK)
	var out bytes.Buffer

	pin, ok := resolveAgentsRepoPin(context.Background(), srv.client(""), ui.New(&out))

	require.True(t, ok)
	assert.Equal(t, gpAPISHA, pin.sha)
	assert.Equal(t, int32(1), srv.gitCalls.Load())
	assert.Equal(t, int32(1), srv.apiCalls.Load())
	assert.Contains(t, out.String(), "git protocol lookup")
	assert.Contains(t, out.String(), "resolved via GitHub API")
}

func TestResolveAgentsRepoPin_TokenRateLimitedFallsBackToGitProtocol(t *testing.T) {
	srv := newGitProtoServer(t, gpStandardAdvert(), http.StatusOK, http.StatusTooManyRequests)
	var out bytes.Buffer

	pin, ok := resolveAgentsRepoPin(context.Background(), srv.client("tok"), ui.New(&out))

	require.True(t, ok)
	assert.Equal(t, gpMainSHA, pin.sha)
	assert.Equal(t, int32(1), srv.gitCalls.Load())
	assert.GreaterOrEqual(t, srv.apiCalls.Load(), int32(1))
	warn := out.String()
	assert.Contains(t, warn, "GitHub API lookup of fullsend-ai/agents@main failed")
	assert.Contains(t, warn, "rate limit")
	assert.Contains(t, warn, "resolved via git protocol")
}

// A rate-limited REST lookup of a client with a token is not waited out, so
// the git lookup that follows still has the budget, for a 429 with a long
// Retry-After as for a secondary-limit 403 without one.
func TestResolveAgentsRepoPin_TokenRateLimitWaitDoesNotStarveGitFallback(t *testing.T) {
	tests := []struct {
		name   string
		status int
		header string
		body   string
	}{
		{name: "429 with Retry-After beyond the budget", status: http.StatusTooManyRequests, header: "60"},
		{
			name: "secondary-limit 403 without Retry-After", status: http.StatusForbidden,
			body: `{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var apiCalls, gitCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/api/v3/") {
					apiCalls.Add(1)
					if tt.header != "" {
						w.Header().Set("Retry-After", tt.header)
					}
					w.WriteHeader(tt.status)
					_, _ = w.Write([]byte(tt.body))
					return
				}
				gitCalls.Add(1)
				_, _ = w.Write([]byte(gpStandardAdvert()))
			}))
			t.Cleanup(srv.Close)
			old := githubServerBaseURLFn
			githubServerBaseURLFn = func() string { return srv.URL }
			t.Cleanup(func() { githubServerBaseURLFn = old })
			var out bytes.Buffer

			start := time.Now()
			pin, ok := resolveAgentsRepoPin(context.Background(), gh.New("tok").WithBaseURL(srv.URL+"/api/v3"), ui.New(&out))
			elapsed := time.Since(start)

			require.True(t, ok, out.String())
			assert.Equal(t, gpMainSHA, pin.sha)
			assert.Less(t, elapsed, 10*time.Second, "within the lookup deadline")
			assert.Equal(t, int32(1), apiCalls.Load(), "the rate-limited request is not retried")
			assert.Equal(t, int32(1), gitCalls.Load())
			assert.Contains(t, out.String(), "resolved via git protocol")
		})
	}
}

func TestResolveAgentsRepoPin_HealthyAPIWithTokenSkipsGitProtocol(t *testing.T) {
	srv := newGitProtoServer(t, gpStandardAdvert(), http.StatusOK, http.StatusOK)
	var out bytes.Buffer

	pin, ok := resolveAgentsRepoPin(context.Background(), srv.client("tok"), ui.New(&out))

	require.True(t, ok)
	assert.Equal(t, gpAPISHA, pin.sha)
	assert.Zero(t, srv.gitCalls.Load(), "no git protocol request when GetRef succeeds")
	assert.NotContains(t, out.String(), "resolved via")
}

func TestResolveAgentsRepoPin_BothMethodsFail(t *testing.T) {
	srv := newGitProtoServer(t, "broken", http.StatusBadGateway, http.StatusTooManyRequests)
	var out bytes.Buffer

	_, ok := resolveAgentsRepoPin(context.Background(), srv.client("tok"), ui.New(&out))

	assert.False(t, ok)
	warn := out.String()
	assert.Contains(t, warn, "Could not resolve fullsend-ai/agents@main")
	assert.Contains(t, warn, "GitHub API:")
	assert.Contains(t, warn, "rate limit")
	assert.Contains(t, warn, "git protocol:")
	assert.Contains(t, warn, "HTTP status 502")
}

func TestResolveAgentsRepoPin_InvalidSHAIsRejected(t *testing.T) {
	fake := forge.NewFakeClient()
	fake.Refs["fullsend-ai/agents/heads/main"] = "not-a-sha"
	var out bytes.Buffer

	_, ok := resolveAgentsRepoPin(context.Background(), fake, ui.New(&out))

	assert.False(t, ok)
	assert.Contains(t, out.String(), `invalid SHA "not-a-sha"`)
}

func TestResolveAgentsRepoPin_BlockedGitServerStopsAtDeadline(t *testing.T) {
	setAgentsRepoPinTimeout(t, 100*time.Millisecond)
	release := make(chan struct{})
	var apiCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v3/") {
			apiCalls.Add(1)
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	old := githubServerBaseURLFn
	githubServerBaseURLFn = func() string { return srv.URL }
	t.Cleanup(func() { githubServerBaseURLFn = old })
	client := gh.New("").WithBaseURL(srv.URL + "/api/v3")
	var out bytes.Buffer

	start := time.Now()
	_, ok := resolveAgentsRepoPin(context.Background(), client, ui.New(&out))
	elapsed := time.Since(start)

	assert.False(t, ok)
	assert.Less(t, elapsed, 5*time.Second, "the whole lookup stays within the deadline")
	assert.Zero(t, apiCalls.Load(), "no fallback once the shared budget is spent")
	assert.Contains(t, out.String(), "lookup did not finish within 100ms")
}

func TestResolveAgentsRepoPin_CallerCancelDoesNotFallBack(t *testing.T) {
	srv := newGitProtoServer(t, gpStandardAdvert(), http.StatusOK, http.StatusOK)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out bytes.Buffer

	_, ok := resolveAgentsRepoPin(ctx, srv.client("tok"), ui.New(&out))

	assert.False(t, ok)
	assert.Zero(t, srv.gitCalls.Load(), "a cancelled caller gets no fallback attempt")
	assert.NotContains(t, out.String(), "did not finish within")
	assert.NotContains(t, out.String(), "resolved via")
	assert.Contains(t, out.String(), context.Canceled.Error())
}

func TestResolveAgentsRepoPin_ReleaseBuildResolvesTagViaGitProtocol(t *testing.T) {
	oldCommit, oldVersion := commitSHA, version
	commitSHA, version = "abc1234", "v1.2.3"
	t.Cleanup(func() { commitSHA, version = oldCommit, oldVersion })
	srv := newGitProtoServer(t, gpStandardAdvert(), http.StatusOK, http.StatusOK)

	pin, ok := resolveAgentsRepoPin(context.Background(), srv.client(""), ui.New(&bytes.Buffer{}))

	require.True(t, ok)
	assert.Equal(t, gpTagCommit, pin.sha, "the peeled commit of the annotated tag")
	assert.Equal(t, "v1.2.3", pin.displayRef)
}
