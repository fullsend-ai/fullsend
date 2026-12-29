package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/stretchr/testify/require"
)

// Keep the repository name unchanged. A valid manifest for a different
// server must fail the step that gates both minting and the dry run.
func TestPreviewRejectsOtherServerBeforeReads(t *testing.T) {
	var requests atomic.Int32
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	defer other.Close()
	dir := t.TempDir()
	t.Setenv("GITHUB_WORKSPACE", dir)
	t.Setenv("GITHUB_SERVER_URL", repos.DefaultGitHubURL)
	path := filepath.Join(dir, "repos.yaml")
	for _, server := range []string{repos.DefaultGitHubURL, other.URL} {
		manifest := "version: 1\ngithub:\n  url: " + server + "\n  repos:\n    - name: acme/api\n"
		require.NoError(t, os.WriteFile(path, []byte(manifest), 0o600))
		m, err := repos.LoadManifest(t.Context(), path)
		require.NoError(t, err)
		require.NoError(t, m.Validate())
		if server == other.URL {
			require.NotZero(t, run())
		} else {
			require.Zero(t, run())
		}
	}
	require.Zero(t, requests.Load())
}

func TestPreviewServer(t *testing.T) {
	const (
		cloud      = "https://github.com"
		enterprise = "https://github.example.org:8443"
	)
	for _, tc := range []struct {
		name, server, github string
		want                 int
	}{
		{"default", cloud, "{}", 0},
		{"explicit", cloud, "{url: https://github.com/}", 0},
		{"enterprise", enterprise + "/", "{url: " + enterprise + "}", 0},
		{"similar name", cloud, "{url: https://github.com.example.org}", 1},
		{"different port", cloud, "{url: https://github.com:8443}", 1},
		{"different scheme", cloud, "{url: http://github.com}", 1},
		{"path", cloud, "{url: https://github.com/api/v3}", 1},
		{"userinfo", cloud, "{url: https://user@github.com}", 1},
		{"implicit cloud on enterprise", enterprise, "{}", 1},
		{"missing event server", "", "{}", 1},
		{"invalid event server", "http://github.com", "{url: http://github.com}", 1},
		{"missing GitHub section", cloud, "null", 1},
		{"malformed manifest", cloud, "{", 1},
		{"duplicate URL", cloud, "{url: https://github.com, url: https://other.example.org}", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("GITHUB_WORKSPACE", dir)
			t.Setenv("GITHUB_SERVER_URL", tc.server)
			manifest := "version: 1\ngithub: " + tc.github + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, "repos.yaml"), []byte(manifest), 0o600))
			require.Equal(t, tc.want, run())
		})
	}
}
