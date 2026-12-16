package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/repos"
)

// errDefaultBranchKillSwitchUnreadable stops a GitHub Actions run whose
// default-branch kill switch could not be read. Its message differs from
// the kill switch one, so an API outage is not mistaken for an active
// switch.
var errDefaultBranchKillSwitchUnreadable = errors.New("could not read kill_switch from the default-branch config; the run stopped because the switch may be on")

// defaultBranchKillSwitchAttempts and defaultBranchKillSwitchRetryDelay
// bound the retry of a failed default-branch read. The GitHub client
// already retries transient server errors and timeouts inside each attempt;
// these retries also cover failures it returns at once, such as a refused
// connection. Variables so tests can drop the delay.
var (
	defaultBranchKillSwitchAttempts   = 3
	defaultBranchKillSwitchRetryDelay = 2 * time.Second
)

// defaultBranchKillSwitchTimeout bounds the whole default-branch read,
// retries included, so a rate-limit wait cannot hold the job.
const defaultBranchKillSwitchTimeout = 90 * time.Second

// killSwitchForgeClientFn builds the client that reads the default-branch
// config. Override in tests to supply a stub or fake forge client.
var killSwitchForgeClientFn = func(token string) forge.Client {
	return newConfiguredHostGitHubClient(token)
}

// checkDefaultBranchKillSwitchFn is the default-branch check runAgent calls.
// Override in tests that run runAgent with GITHUB_ACTIONS=true but no
// checkout to read, so they do not need a GitHub Actions workspace.
var checkDefaultBranchKillSwitchFn = checkDefaultBranchKillSwitch

type killSwitchReadOptions struct {
	hasLocalConfig bool
	offline        bool
}

// checkDefaultBranchKillSwitch reports whether kill_switch is on in the
// config on the default branch of the repository a GitHub Actions run
// checked --fullsend-dir out from (#10393).
//
// A dispatched run reads its config from the commit it started with, so a
// switch merged after dispatch (a queued job, a matrix job of an earlier
// Jira poll, a re-run) would not stop it. GitLab's agent job fetches the
// default branch for the same reason (run-agent-job.sh).
//
// The read happens only on the GitHub forge inside GitHub Actions. It maps
// --fullsend-dir to a path in $GITHUB_REPOSITORY through its place under the
// root of the git checkout that contains it (a checkout may sit below
// $GITHUB_WORKSPACE), after checking that the checkout's origin is
// $GITHUB_REPOSITORY. Any failure to resolve that target or to read the
// config, including a missing token, returns an error wrapping
// errDefaultBranchKillSwitchUnreadable.
func checkDefaultBranchKillSwitch(ctx context.Context, forgePlatform, absFullsendDir, token string, getenv func(string) string, opts killSwitchReadOptions) (bool, error) {
	if forgePlatform != repos.ForgeGitHub || getenv("GITHUB_ACTIONS") != "true" {
		return false, nil
	}
	if opts.offline {
		return false, fmt.Errorf("%w: --offline prevents checking the default branch in GitHub Actions", errDefaultBranchKillSwitchUnreadable)
	}
	owner, repo, dirs, err := defaultBranchKillSwitchTarget(absFullsendDir, getenv)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errDefaultBranchKillSwitchUnreadable, err)
	}
	if token == "" {
		return false, fmt.Errorf("%w: no GitHub token to read %s/%s", errDefaultBranchKillSwitchUnreadable, owner, repo)
	}

	rCtx, cancel := context.WithTimeout(ctx, defaultBranchKillSwitchTimeout)
	defer cancel()
	client := killSwitchForgeClientFn(token)
	var lastErr error
	for attempt := range defaultBranchKillSwitchAttempts {
		if attempt > 0 {
			select {
			case <-time.After(defaultBranchKillSwitchRetryDelay):
			case <-rCtx.Done():
				return false, fmt.Errorf("%w: %s/%s: %w", errDefaultBranchKillSwitchUnreadable, owner, repo, errors.Join(lastErr, rCtx.Err()))
			}
		}
		active, err := readDefaultBranchKillSwitch(rCtx, client, owner, repo, dirs, opts.hasLocalConfig)
		if err == nil {
			return active, nil
		}
		lastErr = err
		var parseErr *killSwitchParseError
		if errors.As(err, &parseErr) || rCtx.Err() != nil {
			break
		}
	}
	return false, fmt.Errorf("%w: %s/%s: %w", errDefaultBranchKillSwitchUnreadable, owner, repo, lastErr)
}

// defaultBranchKillSwitchTarget maps absFullsendDir to the repository and
// the requested and resolved config paths relative to the verified checkout.
// A nested checkout can sit below $GITHUB_WORKSPACE.
func defaultBranchKillSwitchTarget(absFullsendDir string, getenv func(string) string) (owner, repo string, dirs []string, err error) {
	owner, repo, ok := strings.Cut(getenv("GITHUB_REPOSITORY"), "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return "", "", nil, errors.New("GITHUB_REPOSITORY is not set to owner/repo")
	}
	workspace := getenv("GITHUB_WORKSPACE")
	if workspace == "" {
		return "", "", nil, errors.New("GITHUB_WORKSPACE is not set")
	}
	absWorkspace, err := filepath.Abs(workspace)
	if err != nil {
		return "", "", nil, fmt.Errorf("resolving GITHUB_WORKSPACE: %w", err)
	}
	workspaceRoot, err := filepath.EvalSymlinks(absWorkspace)
	if err != nil {
		return "", "", nil, fmt.Errorf("resolving GITHUB_WORKSPACE symlinks: %w", err)
	}
	// A relative --fullsend-dir may expand under the real workspace
	// even when GITHUB_WORKSPACE names a symlink to it. Bound both
	// checkout searches to the workspace.
	if !isWithinDir(absWorkspace, absFullsendDir) {
		if !isWithinDir(workspaceRoot, absFullsendDir) {
			return "", "", nil, errors.New("--fullsend-dir is outside GITHUB_WORKSPACE")
		}
		absWorkspace = workspaceRoot
	}
	configDir, err := resolveKillSwitchConfigDir(absFullsendDir)
	if err != nil {
		return "", "", nil, fmt.Errorf("resolving --fullsend-dir: %w", err)
	}
	if !isWithinDir(workspaceRoot, configDir) {
		return "", "", nil, errors.New("--fullsend-dir is outside GITHUB_WORKSPACE")
	}
	root, err := findGitCheckoutRoot(workspaceRoot, configDir)
	if err != nil {
		return "", "", nil, err
	}
	originHost, originOwner, originRepo, err := checkoutOriginRepo(root)
	if err != nil {
		return "", "", nil, err
	}
	serverHost, err := githubServerHost(getenv("GITHUB_SERVER_URL"))
	if err != nil {
		return "", "", nil, err
	}
	// The read goes through newConfiguredHostGitHubClient, which falls back
	// to api.github.com when it cannot derive the API endpoint of a
	// non-github.com server. A same-named repository on github.com must not
	// answer for the repository on that server, so require the endpoint.
	if !strings.EqualFold(serverHost, "github.com") &&
		githubAPIURLForServer(config.GitHubServerBaseURL(getenv("GITHUB_SERVER_URL")), getenv("GITHUB_API_URL")) == "" {
		return "", "", nil, fmt.Errorf("GITHUB_API_URL is not the API of the GitHub instance %q that GITHUB_SERVER_URL names, so the default-branch config cannot be read from it", serverHost)
	}
	if !strings.EqualFold(originHost, serverHost) {
		return "", "", nil, fmt.Errorf("the checkout containing --fullsend-dir is on %q, not on the GitHub instance %q that GITHUB_SERVER_URL names", originHost, serverHost)
	}
	if !strings.EqualFold(originOwner, owner) || !strings.EqualFold(originRepo, repo) {
		return "", "", nil, fmt.Errorf("the checkout containing --fullsend-dir is of %s/%s, not GITHUB_REPOSITORY %s/%s", originOwner, originRepo, owner, repo)
	}
	dirs, err = killSwitchConfigDirs(absWorkspace, root, absFullsendDir, configDir)
	return owner, repo, dirs, err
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

// checkoutOriginRepo returns the host, owner and repository that the origin
// remote in root's .git/config points to.
func checkoutOriginRepo(root string) (host, owner, repo string, err error) {
	data, err := os.ReadFile(filepath.Join(root, ".git", "config"))
	if err != nil {
		return "", "", "", fmt.Errorf("reading the checkout's git config: %w", err)
	}
	inOrigin := false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			inOrigin = line == `[remote "origin"]`
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !inOrigin || !ok || strings.TrimSpace(key) != "url" {
			continue
		}
		return parseRemoteOwnerRepo(strings.TrimSpace(value))
	}
	return "", "", "", errors.New("the checkout has no origin remote URL")
}

// parseRemoteOwnerRepo extracts host, owner and repository from a git remote
// URL (https, ssh:// or scp-like form). Its errors never include the URL,
// which can carry credentials.
func parseRemoteOwnerRepo(remote string) (host, owner, repo string, err error) {
	p := remote
	authority := ""
	if i := strings.Index(p, "://"); i >= 0 {
		authority, p, _ = strings.Cut(p[i+3:], "/")
	} else if before, after, ok := strings.Cut(p, ":"); ok {
		authority, p = before, after
	}
	if i := strings.LastIndex(authority, "@"); i >= 0 {
		authority = authority[i+1:]
	}
	host = authority
	if h, _, splitErr := net.SplitHostPort(authority); splitErr == nil {
		host = h
	}
	p = strings.TrimSuffix(strings.Trim(p, "/"), ".git")
	owner, repo, ok := strings.Cut(p, "/")
	if !ok || host == "" || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return "", "", "", errors.New("cannot read a host and owner/repo from the checkout's origin URL")
	}
	return host, owner, repo, nil
}

// killSwitchParseError marks a default-branch config that was read but
// could not be parsed. Reading it again would not help, so it is not
// retried.
type killSwitchParseError struct {
	err error
}

func (e *killSwitchParseError) Error() string { return e.err.Error() }
func (e *killSwitchParseError) Unwrap() error { return e.err }

// readDefaultBranchKillSwitch checks both paths at one commit. Moving the
// switch between files during a read must not mix layers from different
// revisions. A root listing distinguishes a missing config from a token
// that can see repository metadata but gets 404s for all contents.
func readDefaultBranchKillSwitch(ctx context.Context, client forge.Client, owner, repo string, dirs []string, hasLocalConfig bool) (bool, error) {
	r, err := client.GetRepo(ctx, owner, repo)
	if err != nil {
		return false, fmt.Errorf("looking up the repository: %w", err)
	}
	if r == nil || r.DefaultBranch == "" {
		return false, errors.New("the repository reports no default branch")
	}
	ref, err := client.GetBranchRef(ctx, owner, repo, r.DefaultBranch)
	if err != nil {
		return false, fmt.Errorf("looking up the default branch: %w", err)
	}
	if ref == "" {
		return false, errors.New("the default branch reports no commit")
	}
	if _, err := client.ListDirectoryContents(ctx, owner, repo, "", ref, false); err != nil {
		return false, fmt.Errorf("listing the root of %s to confirm contents access: %w", ref, err)
	}

	// The checkout and the default branch can point the same link at
	// different directories. Resolve each checkout candidate at this ref
	// before selecting its layers, so an alias cannot select a second,
	// unrelated fallback below a directory that already has config.yaml.
	var checked []string
	found := false
	for _, candidate := range dirs {
		dir, err := resolveRemoteSymlinks(ctx, client, owner, repo, ref, ".", candidate)
		if err != nil {
			return false, err
		}
		if slices.Contains(checked, dir) {
			continue
		}
		checked = append(checked, dir)
		cfg, err := readKillSwitchConfig(ctx, client, owner, repo, ref, dir)
		if err != nil {
			return false, err
		}
		if cfg != nil {
			found = true
			if cfg.IsKillSwitchActive() {
				return true, nil
			}
		}
	}
	if hasLocalConfig && !found {
		return false, errors.New("the checkout has a config but none was found on the default branch")
	}
	return false, nil
}

// symlinkTargetReader is implemented by forge clients that can tell whether
// a path is a symlink at a ref (gh.LiveClient.GetSymlinkTargetAtRef). It is
// kept local to this check rather than added to forge.Client, like
// rawFileContentReader.
type symlinkTargetReader interface {
	GetSymlinkTargetAtRef(ctx context.Context, owner, repo, path, ref string) (target string, isSymlink bool, err error)
}

// maxRemoteSymlinkHops bounds the symlinks followed to resolve one path.
const maxRemoteSymlinkHops = 8

// resolveRemoteSymlinks walks dir from an already resolved directory at ref.
// The contents API cannot read a config through a directory symlink. A
// missing config directory is optional, but every component of a link
// target must exist. Otherwise cleaning a path like missing/../cfg could
// select an unrelated config.
func resolveRemoteSymlinks(ctx context.Context, client forge.Client, owner, repo, ref, base, dir string) (string, error) {
	reader, ok := client.(symlinkTargetReader)
	if !ok {
		return path.Join(base, dir), nil
	}
	pending := strings.Split(dir, "/")
	cur := base
	hops := 0
	required := 0 // number of leading components still inside a symlink target
	for len(pending) > 0 {
		comp := pending[0]
		pending = pending[1:]
		inTarget := required > 0
		if inTarget {
			required--
		}
		switch comp {
		case "", ".":
			continue
		case "..":
			if cur == "." {
				return "", fmt.Errorf("a symlink on %s leaves the repository while resolving %s", ref, dir)
			}
			cur = path.Dir(cur)
			continue
		}
		p := path.Join(cur, comp)
		target, isLink, err := reader.GetSymlinkTargetAtRef(ctx, owner, repo, p, ref)
		if forge.IsNotFound(err) && !inTarget {
			return path.Join(append([]string{p}, pending...)...), nil
		}
		if err != nil {
			return "", fmt.Errorf("checking %s on %s for a symlink: %w", p, ref, err)
		}
		if !isLink {
			cur = p
			continue
		}
		hops++
		if hops > maxRemoteSymlinkHops || path.IsAbs(target) || target == "" {
			return "", fmt.Errorf("the symlink %s on %s cannot be resolved", p, ref)
		}
		parts := strings.Split(target, "/")
		required += len(parts)
		pending = append(parts, pending...)
	}
	return cur, nil
}

// readKillSwitchConfig mirrors runAgent: honor a switch in the requested
// directory first, then check the config loadRunConfig would select.
// A nil config means neither directory had a layer at this ref.
func readKillSwitchConfig(ctx context.Context, client forge.Client, owner, repo, ref, dir string) (config.PerRepoConfigReader, error) {
	overlay, haveOverlay, err := readOptionalFileAtRef(ctx, client, owner, repo, path.Join(dir, config.OverlayConfigFile), ref)
	if err != nil {
		return nil, err
	}
	cfg, err := readKillSwitchBase(ctx, client, owner, repo, ref, dir, overlay, haveOverlay)
	if err != nil || haveOverlay || (cfg != nil && cfg.IsKillSwitchActive()) {
		return cfg, err
	}

	// Probe the sibling overlay first. With no overlays, a requested base
	// wins and the unselected sibling base must not be read.
	siblingDir, err := resolveRemoteSymlinks(ctx, client, owner, repo, ref, dir, ".fullsend")
	if err != nil {
		return nil, err
	}
	siblingOverlay, haveSiblingOverlay, err := readOptionalFileAtRef(ctx, client, owner, repo, path.Join(siblingDir, config.OverlayConfigFile), ref)
	if err != nil {
		return nil, err
	}
	if !haveSiblingOverlay && cfg != nil {
		return cfg, nil
	}
	return readKillSwitchBase(ctx, client, owner, repo, ref, siblingDir, siblingOverlay, haveSiblingOverlay)
}

// readKillSwitchBase layers the supplied overlay over the base in dir.
func readKillSwitchBase(ctx context.Context, client forge.Client, owner, repo, ref, dir string, overlay []byte, haveOverlay bool) (config.PerRepoConfigReader, error) {
	basePath := path.Join(dir, config.BaseConfigFile)
	base, haveBase, err := readOptionalFileAtRef(ctx, client, owner, repo, basePath, ref)
	if err != nil || (!haveOverlay && !haveBase) {
		return nil, err
	}
	cfg, err := config.ParsePerRepoConfigWriterLayered(overlay, base)
	if err != nil {
		overlayPath := path.Join(dir, config.OverlayConfigFile)
		return nil, &killSwitchParseError{err: fmt.Errorf("parsing %s or %s on %s: %w", overlayPath, basePath, ref, err)}
	}
	return cfg, nil
}

// readOptionalFileAtRef reads filePath at ref. A client that can read the
// raw media type reads it that way, so a file over the contents API's 1 MiB
// JSON limit (served with empty content) is returned in full rather than
// read as an empty config; any other client falls back to
// GetFileContentAtRef.
func readOptionalFileAtRef(ctx context.Context, client forge.Client, owner, repo, filePath, ref string) ([]byte, bool, error) {
	read := client.GetFileContentAtRef
	if raw, ok := client.(rawFileContentReader); ok {
		read = raw.GetRawFileContentAtRef
	}
	data, err := read(ctx, owner, repo, filePath, ref)
	if forge.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("reading %s on %s: %w", filePath, ref, err)
	}
	return data, true, nil
}
