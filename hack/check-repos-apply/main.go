// Command check-repos-apply verifies the reviewed target and CLI pin before
// managed apply can request a credential. Never print manifest values.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/repos"
)

var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

func main() {
	if err := check(os.Getenv("GITHUB_WORKSPACE"), os.Getenv("GITHUB_REPOSITORY"),
		os.Getenv("GITHUB_SERVER_URL"), os.Getenv("WORKFLOW_SHA")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func check(workspace, slug, server, sha string) error {
	owner, repo, ok := strings.Cut(slug, "/")
	if !filepath.IsAbs(workspace) || !ok || owner == "" || repo == "" || strings.Contains(repo, "/") ||
		!commitSHA.MatchString(sha) || strings.Trim(sha, "0") == "" {
		return fmt.Errorf("expected the Actions workspace, repository and upstream commit")
	}
	m, err := repos.LoadManifest(context.Background(), filepath.Join(workspace, "repos.yaml"))
	if err != nil || m.GitHub == nil || m.Validate() != nil {
		return fmt.Errorf("expected a valid GitHub repos.yaml")
	}
	target := m.GitHub.URL
	if target == "" {
		target = repos.DefaultGitHubURL
	}
	// Validate limits github.url to an HTTPS origin. Hostnames ignore case,
	// and comparing the whole origin still requires the same scheme and port.
	if !strings.EqualFold(strings.TrimSuffix(target, "/"), strings.TrimSuffix(server, "/")) {
		return fmt.Errorf("repos.yaml must target this GitHub server")
	}
	// Only exact, single-repository manifests are supported initially.
	cfg, found := m.ResolveConfig(owner, repo)
	if !found || cfg.Forge != repos.ForgeGitHub || len(m.GitHub.Repos) != 1 || m.GitLab != nil || m.Forgejo != nil {
		return fmt.Errorf("expected only the calling repository in repos.yaml")
	}
	if cfg.Config != "" {
		return fmt.Errorf("apply cannot verify configuration presets yet")
	}
	if cfg.RequireInferenceAuth() != nil {
		return fmt.Errorf("expected a valid GitHub repos.yaml with inference.auth or a complete inference gateway")
	}
	if !strings.EqualFold(cfg.FullsendRepo, config.DefaultUpstreamRepo) || cfg.FullsendRef != sha {
		return fmt.Errorf("pin fullsend_ref to the upstream workflow commit")
	}
	return nil
}
