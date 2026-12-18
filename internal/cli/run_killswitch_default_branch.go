package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
)

// errDefaultBranchKillSwitchUnreadable marks a run that
// --check-default-branch-kill-switch stopped because kill_switch could not
// be read from the default branch. It is kept apart from the active-switch
// error, so a failed read is never reported as a switch someone set.
var errDefaultBranchKillSwitchUnreadable = errors.New("could not read kill_switch from the default branch")

// defaultBranchKillSwitchTimeout bounds the whole default-branch read,
// the client's own retries included. A rate limit that resets later than
// this fails the read at once instead of holding the job until the reset.
const defaultBranchKillSwitchTimeout = 2 * time.Minute

// The default-branch layers, at the repository root: the files a shipped
// agent job reads from its checkout with fullsend-dir: .fullsend.
const (
	defaultBranchOverlayConfig = ".fullsend/" + config.OverlayConfigFile
	defaultBranchBaseConfig    = ".fullsend/" + config.BaseConfigFile
)

// readDefaultBranchKillSwitch reports whether kill_switch is on in
// .fullsend/config.yaml over .fullsend/config.base.yaml at the head of the
// default branch of GITHUB_REPOSITORY, read with token through the client
// newClient builds. Any failure, including a repository with neither file
// there, is an error wrapping errDefaultBranchKillSwitchUnreadable.
func readDefaultBranchKillSwitch(ctx context.Context, token string, newClient func(token string) *gh.LiveClient) (bool, error) {
	active, err := defaultBranchKillSwitch(ctx, token, newClient)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errDefaultBranchKillSwitchUnreadable, err)
	}
	return active, nil
}

// defaultBranchKillSwitch does readDefaultBranchKillSwitch's read. Both
// files are read at the commit the branch ref resolves to, so they come
// from the same commit. The ref lookup needs contents read, so a file that
// is then not found is absent, not hidden from the token.
func defaultBranchKillSwitch(ctx context.Context, token string, newClient func(token string) *gh.LiveClient) (bool, error) {
	repo := os.Getenv("GITHUB_REPOSITORY")
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return false, fmt.Errorf("GITHUB_REPOSITORY %q is not owner/repo", repo)
	}
	if err := checkGitHubServerUsable(); err != nil {
		return false, err
	}
	if token == "" {
		return false, errGitHubTokenMissing
	}
	ctx, cancel := context.WithTimeout(ctx, defaultBranchKillSwitchTimeout)
	defer cancel()
	client := newClient(token)
	info, err := client.GetRepo(ctx, owner, name)
	if err != nil {
		return false, err
	}
	branch := info.DefaultBranch
	if branch == "" {
		return false, fmt.Errorf("%q reports no default branch", repo)
	}
	sha, err := client.GetBranchRef(ctx, owner, name, branch)
	if err != nil {
		return false, fmt.Errorf("resolve branch %q: %w", branch, err)
	}
	overlay, haveOverlay, err := readConfigFileAtCommit(ctx, client, owner, name, defaultBranchOverlayConfig, sha)
	if err != nil {
		return false, err
	}
	base, haveBase, err := readConfigFileAtCommit(ctx, client, owner, name, defaultBranchBaseConfig, sha)
	if err != nil {
		return false, err
	}
	if !haveOverlay && !haveBase {
		return false, fmt.Errorf("neither %s nor %s is on branch %q at %s (a .fullsend that is a symlink or a submodule is not followed)",
			defaultBranchOverlayConfig, defaultBranchBaseConfig, branch, sha)
	}
	return config.KillSwitchFromLayers(overlay, base)
}

// readConfigFileAtCommit reads path at sha in full (the raw media type, so
// a file over the contents API's 1 MiB JSON limit is not read as empty).
// found is false only when the file is not there.
func readConfigFileAtCommit(ctx context.Context, client *gh.LiveClient, owner, repo, path, sha string) (data []byte, found bool, err error) {
	data, err = client.GetRawFileContentAtRef(ctx, owner, repo, path, sha)
	if errors.Is(err, forge.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	return data, true, nil
}
