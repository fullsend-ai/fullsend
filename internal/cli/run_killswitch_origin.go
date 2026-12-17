package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// checkoutOriginRepo asks Git to parse only the verified checkout's config.
// Git handles quoting, comments and case folding while keeping the remote
// name case-sensitive. Never include Git's output in errors: URLs can carry
// credentials.
func checkoutOriginRepo(ctx context.Context, root string) (host, owner, repo string, err error) {
	configPath := filepath.Join(root, ".git", "config")
	info, err := os.Lstat(configPath)
	if err != nil {
		return "", "", "", fmt.Errorf("reading the checkout's git config: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", "", "", errors.New("the checkout's git config is not a regular file")
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "config", "--no-includes", "--file", configPath, "-z", "--get-all", "remote.origin.url")
	// Run outside the checkout and drop inherited Git selectors and tracing.
	cmd.Dir = filepath.VolumeName(root) + string(filepath.Separator)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
	}
	cmd.WaitDelay = time.Second
	cmd.Stderr = io.Discard
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", "", "", fmt.Errorf("reading the checkout's git config: %w", ctx.Err())
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return "", "", "", errors.New("the checkout has no origin remote URL")
		}
		return "", "", "", fmt.Errorf("reading the checkout's git config: %w", err)
	}
	// Git fetches from the first URL. A plain --get returns the last.
	remote, _, _ := strings.Cut(string(out), "\x00")
	return parseRemoteOwnerRepo(remote)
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
