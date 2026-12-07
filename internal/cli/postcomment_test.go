package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewPostCommentCmd_RequiredFlags(t *testing.T) {
	cmd := newPostCommentCmd()

	// Verify required flags are registered.
	for _, name := range []string{"repo", "number", "marker"} {
		f := cmd.Flags().Lookup(name)
		require.NotNil(t, f, "flag %q should exist", name)
	}
}

func TestNewPostCommentCmd_DefaultFlags(t *testing.T) {
	cmd := newPostCommentCmd()

	result := cmd.Flags().Lookup("result")
	require.NotNil(t, result)
	assert.Equal(t, "-", result.DefValue)

	dryRun := cmd.Flags().Lookup("dry-run")
	require.NotNil(t, dryRun)
	assert.Equal(t, "false", dryRun.DefValue)

	token := cmd.Flags().Lookup("token")
	require.NotNil(t, token)
	assert.Contains(t, token.Usage, "GH_TOKEN")
	assert.Contains(t, token.Usage, "GITHUB_TOKEN")
	assert.Contains(t, token.Usage, "gh auth token")
}

func TestPostCommentCmd_MissingTokenUsesSharedError(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("PATH", "/nonexistent")

	cmd := newPostCommentCmd()
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs([]string{
		"--repo", "owner/repo",
		"--number", "1",
		"--marker", "<!-- fullsend:test -->",
		"--result", "-",
		"--dry-run",
	})
	cmd.SetIn(strings.NewReader("comment body"))

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no GitHub token found")
	assert.Contains(t, err.Error(), "GH_TOKEN")
	assert.Contains(t, err.Error(), "--token")
	assert.Contains(t, err.Error(), "gh auth login")
}

func TestPostCommentCmd_AcceptsGHToken(t *testing.T) {
	var sawAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		switch {
		// A dry run makes no API call (nothing is edited in place
		// anymore, so no identity needs resolving), so the token is
		// observed on the comment it posts.
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/1/comments":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":       1,
				"html_url": "https://github.com/owner/repo/issues/1#issuecomment-1",
				"body":     "comment body",
				"user":     map[string]string{"login": "octocat"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("GITHUB_API_URL", srv.URL)
	t.Setenv("GH_TOKEN", "gho_from_gh_token")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("PATH", "/nonexistent")

	bodyFile := t.TempDir() + "/body.md"
	require.NoError(t, os.WriteFile(bodyFile, []byte("comment body"), 0o644))

	cmd := newPostCommentCmd()
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs([]string{
		"--repo", "owner/repo",
		"--number", "1",
		"--marker", "<!-- fullsend:test -->",
		"--result", bodyFile,
	})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)

	err := cmd.Execute()
	require.NoError(t, err)
	assert.Equal(t, "Bearer gho_from_gh_token", sawAuth,
		"post-comment must authenticate with GH_TOKEN, not only GITHUB_TOKEN")
}

// Issue #9957: posting a superseding result marker folds the poster's
// earlier comments with that marker; any other marker folds nothing.
func TestPostCommentCmd_MinimizesSupersededResults(t *testing.T) {
	for _, tc := range []struct {
		marker string
		want   []string
	}{
		{marker: "<!-- fullsend:risk-assessment -->", want: []string{"IC_10"}},
		{marker: "<!-- fullsend:triage-agent -->", want: []string{"IC_10"}},
		{marker: "<!-- fullsend:prioritize-agent -->", want: []string{"IC_10"}},
		{marker: "<!-- fullsend:custom-agent -->"},
	} {
		t.Run(tc.marker, func(t *testing.T) {
			var minimized []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/1/comments":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id": 12, "node_id": "IC_12", "body": "new",
						"user": map[string]string{"login": "bot[bot]"},
					})
				case r.Method == http.MethodGet && r.URL.Path == "/repos/owner/repo/issues/1/comments":
					_ = json.NewEncoder(w).Encode([]map[string]any{
						{"id": 10, "node_id": "IC_10", "body": tc.marker + "\nold", "user": map[string]string{"login": "bot[bot]"}},
						{"id": 11, "node_id": "IC_11", "body": tc.marker + "\nplanted", "user": map[string]string{"login": "someone"}},
						{"id": 12, "node_id": "IC_12", "body": tc.marker + "\nnew", "user": map[string]string{"login": "bot[bot]"}},
					})
				case r.Method == http.MethodPost && r.URL.Path == "/graphql":
					var body struct {
						Variables map[string]string `json:"variables"`
					}
					_ = json.NewDecoder(r.Body).Decode(&body)
					assert.Equal(t, "OUTDATED", body.Variables["reason"])
					minimized = append(minimized, body.Variables["id"])
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{}})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			t.Setenv("GITHUB_API_URL", srv.URL)
			t.Setenv("GH_TOKEN", "test-token")
			t.Setenv("GITHUB_TOKEN", "")
			t.Setenv("PATH", "/nonexistent")

			bodyFile := t.TempDir() + "/body.md"
			require.NoError(t, os.WriteFile(bodyFile, []byte("new"), 0o644))

			cmd := newPostCommentCmd()
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			cmd.SetArgs([]string{"--repo", "owner/repo", "--number", "1", "--marker", tc.marker, "--result", bodyFile})
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)

			require.NoError(t, cmd.Execute())
			assert.Equal(t, tc.want, minimized)
		})
	}
}
