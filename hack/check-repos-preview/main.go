// Command check-repos-preview checks the PR manifest before the plan job
// requests installer access. Both environment variables come from the runner.
package main

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/repos"
)

func main() {
	os.Exit(run())
}

func run() int {
	workspace := os.Getenv("GITHUB_WORKSPACE")
	server := os.Getenv("GITHUB_SERVER_URL")
	u, err := url.Parse(server)
	if !filepath.IsAbs(workspace) || err != nil || u.Scheme != "https" || u.Hostname() == "" ||
		repos.RejectExtraneousURLParts(u, "GITHUB_SERVER_URL") != nil {
		fmt.Fprintln(os.Stderr, "Expected a GitHub Actions workspace and HTTPS server.")
		return 1
	}

	// Use the dry run's parser and root file. Never log PR-controlled
	// values or parse errors, which can include the manifest contents.
	m, err := repos.LoadManifest(context.Background(), filepath.Join(workspace, "repos.yaml"))
	if err != nil || m.GitHub == nil {
		fmt.Fprintln(os.Stderr, "Expected a readable repos.yaml with a GitHub section.")
		return 1
	}
	target := m.GitHub.URL
	if target == "" {
		target = repos.DefaultGitHubURL
	}
	if strings.TrimSuffix(target, "/") != strings.TrimSuffix(server, "/") {
		fmt.Fprintln(os.Stderr, "The repos.yaml github.url must match the GitHub server for this pull request.")
		return 1
	}
	return 0
}
