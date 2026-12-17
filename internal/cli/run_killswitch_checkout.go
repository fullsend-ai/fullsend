package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/config"
)

// killSwitchDirs keeps checkout-relative paths. A workflow can create
// .fullsend locally, so the selected fallback can have its own alias.
type killSwitchDirs struct {
	requested []string
	fallback  string
}

func defaultBranchKillSwitchTarget(ctx context.Context, absFullsendDir, localSource string, getenv func(string) string) (owner, repo string, dirs killSwitchDirs, err error) {
	owner, repo, ok := strings.Cut(getenv("GITHUB_REPOSITORY"), "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return "", "", dirs, errors.New("GITHUB_REPOSITORY is not set to owner/repo")
	}
	root, dirs, err := killSwitchCheckout(absFullsendDir, localSource, getenv)
	if err != nil {
		return "", "", dirs, err
	}
	return owner, repo, dirs, verifyKillSwitchOrigin(ctx, root, owner, repo, getenv)
}

func verifyKillSwitchOrigin(ctx context.Context, root, owner, repo string, getenv func(string) string) error {
	originHost, originOwner, originRepo, err := checkoutOriginRepo(ctx, root)
	if err != nil {
		return err
	}
	serverHost, err := githubServerHost(getenv("GITHUB_SERVER_URL"))
	if err != nil {
		return err
	}
	// The read goes through newConfiguredHostGitHubClient, which falls back
	// to api.github.com when it cannot derive the API endpoint of a
	// non-github.com server. A same-named repository on github.com must not
	// answer for the repository on that server, so require the endpoint.
	if !strings.EqualFold(serverHost, "github.com") &&
		githubAPIURLForServer(config.GitHubServerBaseURL(getenv("GITHUB_SERVER_URL")), getenv("GITHUB_API_URL")) == "" {
		return fmt.Errorf("GITHUB_API_URL is not the API of the GitHub instance %q that GITHUB_SERVER_URL names, so the default-branch config cannot be read from it", serverHost)
	}
	if !strings.EqualFold(originHost, serverHost) {
		return fmt.Errorf("the checkout containing --fullsend-dir does not match the GitHub instance %q that GITHUB_SERVER_URL names", serverHost)
	}
	if !strings.EqualFold(originOwner, owner) || !strings.EqualFold(originRepo, repo) {
		return fmt.Errorf("the checkout containing --fullsend-dir does not match GITHUB_REPOSITORY %s/%s", owner, repo)
	}
	return nil
}

func killSwitchCheckout(absFullsendDir, localSource string, getenv func(string) string) (string, killSwitchDirs, error) {
	workspace := getenv("GITHUB_WORKSPACE")
	if workspace == "" {
		return "", killSwitchDirs{}, errors.New("GITHUB_WORKSPACE is not set")
	}
	absWorkspace, err := filepath.Abs(workspace)
	if err != nil {
		return "", killSwitchDirs{}, fmt.Errorf("resolving GITHUB_WORKSPACE: %w", err)
	}
	workspaceRoot, err := filepath.EvalSymlinks(absWorkspace)
	if err != nil {
		return "", killSwitchDirs{}, fmt.Errorf("resolving GITHUB_WORKSPACE symlinks: %w", err)
	}
	// A relative --fullsend-dir may expand under the real workspace
	// even when GITHUB_WORKSPACE names a symlink to it. Bound both
	// checkout searches to the workspace.
	if !isWithinDir(absWorkspace, absFullsendDir) {
		if !isWithinDir(workspaceRoot, absFullsendDir) {
			return "", killSwitchDirs{}, errors.New("--fullsend-dir is outside GITHUB_WORKSPACE")
		}
		absWorkspace = workspaceRoot
	}
	configDir, err := resolveKillSwitchConfigDir(absFullsendDir)
	if err != nil {
		return "", killSwitchDirs{}, fmt.Errorf("resolving --fullsend-dir: %w", err)
	}
	if !isWithinDir(workspaceRoot, configDir) {
		return "", killSwitchDirs{}, errors.New("--fullsend-dir is outside GITHUB_WORKSPACE")
	}
	root, err := findGitCheckoutRoot(workspaceRoot, configDir)
	if err != nil {
		return "", killSwitchDirs{}, err
	}
	var dirs killSwitchDirs
	dirs.requested, err = killSwitchConfigDirs(absWorkspace, root, absFullsendDir, configDir)
	if err != nil {
		return "", dirs, err
	}
	if localSource != "" && filepath.Dir(localSource) != absFullsendDir {
		dirs.fallback, err = killSwitchFallback(root, configDir, filepath.Dir(localSource))
	}
	return root, dirs, err
}

// A fallback selected by loadRunConfig may be a workflow-created symlink.
// Its physical target must belong to this checkout, even when a nested
// checkout happens to have the same origin.
func killSwitchFallback(root, configDir, fallback string) (string, error) {
	target, err := filepath.EvalSymlinks(fallback)
	if err != nil {
		return "", fmt.Errorf("resolving selected .fullsend directory: %w", err)
	}
	if !isWithinDir(root, target) {
		return "", errors.New("selected .fullsend directory is outside the verified checkout")
	}
	targetRoot, err := findGitCheckoutRoot(root, target)
	if err != nil {
		return "", err
	}
	if targetRoot != root {
		return "", errors.New("selected .fullsend directory must share the verified checkout root")
	}
	if target == filepath.Join(configDir, ".fullsend") {
		return "", nil
	}
	rel, err := filepath.Rel(root, target)
	return filepath.ToSlash(rel), err
}

// killSwitchConfigDirs keeps the spelling inside the checkout. A stale
// .fullsend -> cfg link must not hide a new .fullsend/config.yaml, and a
// workflow-created alias may only have a config at its resolved target.
func killSwitchConfigDirs(workspace, root, requested, resolved string) ([]string, error) {
	requestedRoot := root
	if requested != resolved {
		// A symlink between checkouts can change which directory is the
		// repository root, even when both checkouts have the same origin.
		var err error
		requestedRoot, err = findGitCheckoutRoot(workspace, requested)
		if err != nil {
			return nil, err
		}
		target, err := filepath.EvalSymlinks(requestedRoot)
		if err != nil || target != root {
			return nil, errors.New("--fullsend-dir and its symlink target must share the verified checkout root")
		}
	}
	lexical, err := filepath.Rel(requestedRoot, requested)
	if err != nil {
		return nil, fmt.Errorf("locating --fullsend-dir in its checkout: %w", err)
	}
	physical, err := filepath.Rel(root, resolved)
	if err != nil {
		return nil, fmt.Errorf("locating resolved --fullsend-dir in its checkout: %w", err)
	}
	dirs := []string{filepath.ToSlash(lexical)}
	if physical != lexical {
		dirs = append(dirs, filepath.ToSlash(physical))
	}
	return dirs, nil
}

// resolveKillSwitchConfigDir resolves symlinks in an absolute config path.
// The directory can be missing from the checkout and exist on the default
// branch. Resolve the existing parent in that case, but reject dangling links.
func resolveKillSwitchConfigDir(dir string) (string, error) {
	resolved, err := filepath.EvalSymlinks(dir)
	if !errors.Is(err, fs.ErrNotExist) {
		return resolved, err
	}
	if _, statErr := os.Lstat(dir); !errors.Is(statErr, fs.ErrNotExist) {
		return "", err
	}
	parent := filepath.Dir(dir)
	if parent == dir {
		return "", err
	}
	resolvedParent, err := resolveKillSwitchConfigDir(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolvedParent, filepath.Base(dir)), nil
}

// isWithinDir reports whether target is base or below it.
func isWithinDir(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// findGitCheckoutRoot finds the checkout containing dir. A symlink to a
// checkout root may be an alias for the checkout itself, but inside another
// checkout it is part of that checkout's requested config path.
func findGitCheckoutRoot(workspace, dir string) (string, error) {
	var alias string
	for d := dir; ; d = filepath.Dir(d) {
		info, err := os.Lstat(filepath.Join(d, ".git"))
		if err == nil {
			if !info.IsDir() {
				return "", fmt.Errorf("%s/.git is not a directory, so its repository cannot be verified", d)
			}
			entry, err := os.Lstat(d)
			if err != nil {
				return "", fmt.Errorf("checking the checkout root: %w", err)
			}
			if entry.IsDir() {
				return d, nil
			}
			alias = d
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("looking for the git checkout of --fullsend-dir: %w", err)
		}
		if d == workspace || filepath.Dir(d) == d {
			if alias != "" {
				return alias, nil
			}
			return "", errors.New("--fullsend-dir is not in a git checkout under GITHUB_WORKSPACE")
		}
	}
}

// githubServerHost returns the hostname of the GitHub instance that
// GITHUB_SERVER_URL names, or github.com when it is unset. It accepts the
// same values as config.GitHubServerBaseURL, which the API client uses to
// pick its endpoint, so the two never disagree about the instance. A
// github.com URL is accepted in any form, since the client stays on
// api.github.com for it.
func githubServerHost(serverURL string) (string, error) {
	serverURL = strings.TrimSpace(serverURL)
	if serverURL == "" {
		return "github.com", nil
	}
	if base := config.GitHubServerBaseURL(serverURL); base != "" {
		u, err := url.Parse(base)
		if err != nil || u.Hostname() == "" {
			return "", errors.New("GITHUB_SERVER_URL is not a valid URL")
		}
		return u.Hostname(), nil
	}
	if u, err := url.Parse(serverURL); err == nil && strings.EqualFold(u.Hostname(), "github.com") {
		return "github.com", nil
	}
	return "", errors.New("GITHUB_SERVER_URL is not a valid GitHub server URL (an https origin without userinfo, path, query or fragment)")
}
