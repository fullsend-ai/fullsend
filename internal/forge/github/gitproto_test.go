package github

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

const (
	gpMainSHA     = "1111111111111111111111111111111111111111"
	gpTagObjSHA   = "2222222222222222222222222222222222222222"
	gpTagCommit   = "3333333333333333333333333333333333333333"
	gpLightTagSHA = "4444444444444444444444444444444444444444"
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

func TestParseGitRefAdvertisement(t *testing.T) {
	std := gpStandardAdvert()
	tests := []struct {
		name    string
		advert  string
		ref     string
		want    string
		wantErr string
	}{
		{name: "branch", advert: std, ref: "heads/main", want: gpMainSHA},
		{name: "annotated tag uses the peeled entry", advert: std, ref: "tags/v1.2.3", want: gpTagCommit},
		{name: "lightweight tag", advert: std, ref: "tags/v1.3.0", want: gpLightTagSHA},
		{name: "last tag with a peeled entry at the end", advert: std, ref: "tags/v1.4.0", want: "8888888888888888888888888888888888888888"},
		{
			name:   "lightweight tag at the end of the advertisement",
			advert: gpAdvert(gpMainSHA+" refs/heads/main", gpLightTagSHA+" refs/tags/v9"),
			ref:    "tags/v9", want: gpLightTagSHA,
		},
		{name: "missing ref", advert: std, ref: "tags/v9.9.9", wantErr: "refs/tags/v9.9.9 not found"},
		{name: "a tag is not matched by prefix", advert: std, ref: "tags/v1.2", wantErr: "not found"},
		{name: "empty repository", advert: gpAdvert(), ref: "heads/main", wantErr: "not found"},
		{
			name:    "non-hex SHA",
			advert:  gpAdvert("zzzz" + gpMainSHA[4:] + " refs/heads/main"),
			ref:     "heads/main",
			wantErr: "bad ref line",
		},
		{
			name:    "short SHA",
			advert:  gpAdvert("abc123 refs/heads/main"),
			ref:     "heads/main",
			wantErr: "bad ref line",
		},
		{
			name:    "uppercase SHA",
			advert:  gpAdvert(strings.Repeat("A", 40) + " refs/heads/main"),
			ref:     "heads/main",
			wantErr: "bad ref line",
		},
		{
			name:    "ref line without a name",
			advert:  gpAdvert(gpMainSHA),
			ref:     "heads/main",
			wantErr: "bad ref line",
		},
		{name: "not an advertisement", advert: "<html>captive portal</html>", ref: "heads/main", wantErr: "not a git-upload-pack"},
		{name: "empty body", advert: "", ref: "heads/main", wantErr: "not a git-upload-pack"},
		{
			name:    "bad pkt-line length",
			advert:  gpPkt("# service=git-upload-pack\n") + "0000" + "00zz" + gpMainSHA,
			ref:     "heads/main",
			wantErr: "bad pkt-line length",
		},
		{
			name:    "pkt-line length below the header size",
			advert:  gpPkt("# service=git-upload-pack\n") + "0000" + "0003",
			ref:     "heads/main",
			wantErr: "bad pkt-line length",
		},
		{
			name:    "truncated pkt-line",
			advert:  gpPkt("# service=git-upload-pack\n") + "0000" + "0100" + gpMainSHA,
			ref:     "heads/main",
			wantErr: "unexpected EOF",
		},
		{
			name:    "no flush after the service line",
			advert:  gpPkt("# service=git-upload-pack\n") + gpPkt(gpMainSHA+" refs/heads/main\n"),
			ref:     "heads/main",
			wantErr: "no flush-pkt",
		},
		{
			name:    "ends without a flush-pkt",
			advert:  gpPkt("# service=git-upload-pack\n") + "0000" + gpPkt(gpMainSHA+" refs/heads/dev\n"),
			ref:     "heads/main",
			wantErr: "before its flush-pkt",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseGitRefAdvertisement(strings.NewReader(tt.advert), tt.ref)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestParseGitRefAdvertisement_OversizedBodyIsRejected(t *testing.T) {
	// A pkt-line claims 0xffff bytes, then the body keeps going past the
	// read limit without a flush-pkt.
	body := gpPkt("# service=git-upload-pack\n") + "0000" + strings.Repeat(gpPkt(gpMainSHA+" refs/heads/other\n"), gitAdvertisementMaxBytes/60+10)
	_, err := parseGitRefAdvertisement(strings.NewReader(body), "heads/main")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "larger than")
}

func TestResolveRefViaGitProtocol(t *testing.T) {
	newServer := func(t *testing.T, advert string, status int) (*httptest.Server, *int) {
		t.Helper()
		calls := new(int)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/fullsend-ai/agents.git/info/refs" || r.URL.Query().Get("service") != "git-upload-pack" {
				http.NotFound(w, r)
				return
			}
			*calls++
			assert.Empty(t, r.Header.Get("Authorization"), "the git request must not carry credentials")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(advert))
		}))
		t.Cleanup(srv.Close)
		return srv, calls
	}
	resolve := func(srv *httptest.Server, token, ref string) (string, error) {
		return New(token).ResolveRefViaGitProtocol(context.Background(), srv.URL, "fullsend-ai", "agents", ref)
	}

	t.Run("branch", func(t *testing.T) {
		srv, calls := newServer(t, gpStandardAdvert(), http.StatusOK)
		sha, err := resolve(srv, "tok", "heads/main")
		require.NoError(t, err)
		assert.Equal(t, gpMainSHA, sha)
		assert.Equal(t, 1, *calls)
	})
	t.Run("annotated tag", func(t *testing.T) {
		srv, _ := newServer(t, gpStandardAdvert(), http.StatusOK)
		sha, err := resolve(srv, "", "tags/v1.2.3")
		require.NoError(t, err)
		assert.Equal(t, gpTagCommit, sha)
	})
	t.Run("lightweight tag", func(t *testing.T) {
		srv, _ := newServer(t, gpStandardAdvert(), http.StatusOK)
		sha, err := resolve(srv, "", "tags/v1.3.0")
		require.NoError(t, err)
		assert.Equal(t, gpLightTagSHA, sha)
	})
	t.Run("non-200", func(t *testing.T) {
		srv, _ := newServer(t, "nope", http.StatusForbidden)
		_, err := resolve(srv, "", "heads/main")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "HTTP status 403")
	})
	t.Run("missing ref", func(t *testing.T) {
		srv, _ := newServer(t, gpStandardAdvert(), http.StatusOK)
		_, err := resolve(srv, "", "tags/v0.0.1")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})
	t.Run("a trailing slash on the host URL is tolerated", func(t *testing.T) {
		srv, _ := newServer(t, gpStandardAdvert(), http.StatusOK)
		sha, err := New("").ResolveRefViaGitProtocol(context.Background(), srv.URL+"/", "fullsend-ai", "agents", "heads/main")
		require.NoError(t, err)
		assert.Equal(t, gpMainSHA, sha)
	})
	t.Run("no host URL", func(t *testing.T) {
		_, err := New("").ResolveRefViaGitProtocol(context.Background(), "", "fullsend-ai", "agents", "heads/main")
		require.Error(t, err)
	})
}

func TestPrefersGitProtocolRefLookup(t *testing.T) {
	assert.True(t, New("").PrefersGitProtocolRefLookup(), "no token: the unauthenticated REST quota is shared")
	assert.False(t, New("tok").PrefersGitProtocolRefLookup())
}

// TestWithoutRateLimitWait pins that a rate-limit response is returned at
// once under forge.WithoutRateLimitWait, however long it asks to wait.
func TestWithoutRateLimitWait(t *testing.T) {
	tests := []struct {
		name   string
		status int
		header map[string]string
		body   string
	}{
		{name: "429 with a long Retry-After", status: http.StatusTooManyRequests, header: map[string]string{"Retry-After": "60"}},
		{name: "429 without Retry-After", status: http.StatusTooManyRequests},
		{
			name: "secondary-limit 403", status: http.StatusForbidden,
			body: `{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`,
		},
		{
			name: "secondary-limit 403 with Retry-After", status: http.StatusForbidden,
			header: map[string]string{"Retry-After": "60"},
			body:   `{"message":"You have exceeded a secondary rate limit."}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var hits int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				for k, v := range tt.header {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			t.Cleanup(srv.Close)
			c := New("tok").WithBaseURL(srv.URL)

			ctx, cancel := context.WithTimeout(forge.WithoutRateLimitWait(context.Background()), 30*time.Second)
			defer cancel()
			start := time.Now()
			_, err := c.GetRef(ctx, "o", "r", "heads/main")
			elapsed := time.Since(start)

			require.Error(t, err)
			assert.True(t, IsRateLimitError(err), "got %v", err)
			assert.NoError(t, ctx.Err(), "the caller's budget is not spent")
			assert.Less(t, elapsed, 5*time.Second)
			assert.Equal(t, 1, hits, "a rate-limited request is not retried")
		})
	}
}

// TestWithoutRateLimitWait_CarriesWaitInRetryAfter pins the wait a
// caller pacing its own retries reads from the error: the Retry-After
// header when present, else the reset of an exhausted primary quota.
func TestWithoutRateLimitWait_CarriesWaitInRetryAfter(t *testing.T) {
	reset := strconv.FormatInt(time.Now().Add(90*time.Second).Unix(), 10)
	tests := []struct {
		name     string
		header   map[string]string
		body     string
		min, max time.Duration
		none     bool
	}{
		{
			name:   "exhausted primary quota",
			header: map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset},
			body:   `{"message":"API rate limit exceeded"}`,
			min:    85 * time.Second, max: 95 * time.Second,
		},
		{
			name:   "Retry-After wins over the reset",
			header: map[string]string{"Retry-After": "30", "X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset},
			body:   `{"message":"API rate limit exceeded"}`,
			min:    30 * time.Second, max: 30 * time.Second,
		},
		{
			name:   "secondary limit without Retry-After",
			header: map[string]string{"X-RateLimit-Remaining": "4832"},
			body:   `{"message":"You have exceeded a secondary rate limit."}`,
			none:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for k, v := range tt.header {
					w.Header().Set(k, v)
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(tt.body))
			}))
			t.Cleanup(srv.Close)
			c := New("tok").WithBaseURL(srv.URL)

			_, err := c.GetRef(forge.WithoutRateLimitWait(context.Background()), "o", "r", "heads/main")
			require.Error(t, err)
			require.True(t, IsRateLimitError(err), "got %v", err)
			wait, ok := RetryAfterFromError(err)
			if tt.none {
				assert.False(t, ok, "no wait to carry, got %s", wait)
				return
			}
			require.True(t, ok)
			assert.GreaterOrEqual(t, wait, tt.min)
			assert.LessOrEqual(t, wait, tt.max)
		})
	}
}
