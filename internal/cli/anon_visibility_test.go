package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/jirapoll"
	"github.com/stretchr/testify/assert"
)

// No test in this package reads a repository's visibility over the
// network: anonymous reads report unknown unless a test stubs them
// (stubAnonymousVisibility). TestAnonymousVisibility calls
// anonymousVisibility itself, against a local server.
func init() {
	repoFinderAnonymousVisibility = func(context.Context, string) jirapoll.Visibility { return jirapoll.VisibilityUnknown }
}

// An anonymous read proves a repository public only when its own host
// answers 200 and says public; anything else is unknown.
func TestAnonymousVisibility(t *testing.T) {
	var hosts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		switch r.URL.EscapedPath() {
		case "/repos/acme/open":
			_, _ = w.Write([]byte(`{"private":false,"visibility":"public"}`))
		case "/repos/acme/odd":
			_, _ = w.Write([]byte(`{"private":true,"visibility":"public"}`))
		case "/projects/group%2Fsub%2Fproj":
			_, _ = w.Write([]byte(`{"visibility":"public"}`))
		case "/projects/group%2Finternal":
			_, _ = w.Write([]byte(`{"visibility":"internal"}`))
		case "/projects/group%2Fgarbled":
			_, _ = w.Write([]byte(`{`))
		case "/projects/group%2Fmoved":
			http.Redirect(w, r, "/projects/group%2Fsub%2Fproj", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	old := anonymousAPIBase
	anonymousAPIBase = func(host string) string { hosts = append(hosts, host); return srv.URL }
	t.Cleanup(func() { anonymousAPIBase = old })

	ctx := context.Background()
	for id, want := range map[string]jirapoll.Visibility{
		"github.com/acme/open":              jirapoll.VisibilityPublic,
		"github.com/acme/odd":               jirapoll.VisibilityUnknown,
		"github.com/acme/secret":            jirapoll.VisibilityUnknown,
		"github.com/acme/a/b":               jirapoll.VisibilityUnknown,
		"gitlab.example.com/group/sub/proj": jirapoll.VisibilityPublic,
		"gitlab.example.com/group/internal": jirapoll.VisibilityUnknown,
		"gitlab.example.com/group/garbled":  jirapoll.VisibilityUnknown,
		"gitlab.example.com/group/moved":    jirapoll.VisibilityUnknown,
		"Not An ID":                         jirapoll.VisibilityUnknown,
		"github.com":                        jirapoll.VisibilityUnknown,
	} {
		assert.Equal(t, want, anonymousVisibility(ctx, id), id)
	}
	assert.Contains(t, hosts, "github.com")
	assert.Contains(t, hosts, "gitlab.example.com")

	srv.Close()
	assert.Equal(t, jirapoll.VisibilityUnknown, anonymousVisibility(ctx, "github.com/acme/open"), "a failed read is unknown")
	anonymousAPIBase = func(string) string { return "://bad" }
	assert.Equal(t, jirapoll.VisibilityUnknown, anonymousVisibility(ctx, "github.com/acme/open"))
}

// stubAnonymousVisibility makes anonymous visibility reads, for the rest of
// t, report public exactly the repositories named, with no network.
func stubAnonymousVisibility(t *testing.T, public ...string) {
	t.Helper()
	old := repoFinderAnonymousVisibility
	repoFinderAnonymousVisibility = func(_ context.Context, id string) jirapoll.Visibility {
		if slices.Contains(public, id) {
			return jirapoll.VisibilityPublic
		}
		return jirapoll.VisibilityUnknown
	}
	t.Cleanup(func() { repoFinderAnonymousVisibility = old })
}

func TestAnonymousAPIBase(t *testing.T) {
	assert.Equal(t, "https://api.github.com", anonymousAPIBase("github.com"))
	assert.Equal(t, "https://gitlab.example.com/api/v4", anonymousAPIBase("gitlab.example.com"))
}
