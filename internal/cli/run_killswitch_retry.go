package cli

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/repos"
)

// Keep a failed read distinct from an active kill switch in the job log
// and the status comment.
var errDefaultBranchKillSwitchUnreadable = errors.New("could not read kill_switch from the default-branch config; the run stopped because the switch may be on")

const (
	defaultBranchKillSwitchAttempts   = 3
	defaultBranchKillSwitchRetryDelay = 2 * time.Second
	defaultBranchKillSwitchTimeout    = 90 * time.Second
)

type killSwitchReadOptions struct {
	hasLocalConfig bool
	offline        bool
	localSource    string
}

type killSwitchCheckFunc func(ctx context.Context, forgePlatform, absFullsendDir, token string, getenv func(string) string, opts killSwitchReadOptions) (bool, error)

// killSwitchReader holds one run's client factory and retry delay. Tests
// can supply a fake client without changing the check used by other runs.
type killSwitchReader struct {
	newClient  func(string) forge.Client
	retryDelay time.Duration
}

// checkDefaultBranchKillSwitch catches a stop merged after a job was
// dispatched. A queued job or re-run can still have the older config in
// its checkout (#10393).
func checkDefaultBranchKillSwitch(ctx context.Context, forgePlatform, absFullsendDir, token string, getenv func(string) string, opts killSwitchReadOptions) (bool, error) {
	reader := killSwitchReader{
		newClient:  func(token string) forge.Client { return newConfiguredHostGitHubClient(token) },
		retryDelay: defaultBranchKillSwitchRetryDelay,
	}
	return reader.check(ctx, forgePlatform, absFullsendDir, token, getenv, opts)
}

func (r killSwitchReader) check(ctx context.Context, forgePlatform, absFullsendDir, token string, getenv func(string) string, opts killSwitchReadOptions) (bool, error) {
	if forgePlatform != repos.ForgeGitHub || getenv("GITHUB_ACTIONS") != "true" {
		return false, nil
	}
	if opts.offline {
		return false, fmt.Errorf("%w: --offline prevents checking the default branch in GitHub Actions", errDefaultBranchKillSwitchUnreadable)
	}

	// Checkout verification, forge requests and backoff share one deadline.
	ctx, cancel := context.WithTimeout(ctx, defaultBranchKillSwitchTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("%w: %w", errDefaultBranchKillSwitchUnreadable, err)
	}
	owner, repo, dirs, err := defaultBranchKillSwitchTarget(ctx, absFullsendDir, opts.localSource, getenv)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errDefaultBranchKillSwitchUnreadable, err)
	}
	if token == "" {
		return false, fmt.Errorf("%w: no GitHub token to read %s/%s", errDefaultBranchKillSwitchUnreadable, owner, repo)
	}
	return r.read(ctx, r.newClient(token), owner, repo, dirs, opts.hasLocalConfig)
}

// read retries failures the GitHub client can return immediately, such as
// a refused connection. Each attempt pins all config reads to one commit.
func (r killSwitchReader) read(ctx context.Context, client forge.Client, owner, repo string, dirs killSwitchDirs, hasLocalConfig bool) (bool, error) {
	var lastErr error
	for attempt := range defaultBranchKillSwitchAttempts {
		if attempt > 0 {
			select {
			case <-time.After(r.retryDelay):
			case <-ctx.Done():
			}
		}
		if ctx.Err() != nil {
			break
		}
		active, err := readDefaultBranchKillSwitch(ctx, client, owner, repo, dirs, hasLocalConfig)
		lastErr = err
		var parseErr *killSwitchParseError
		if ctx.Err() != nil || errors.As(err, &parseErr) {
			break
		}
		if err == nil {
			return active, nil
		}
	}
	if err := ctx.Err(); err != nil && !errors.Is(lastErr, err) {
		lastErr = errors.Join(lastErr, err)
	}
	return false, fmt.Errorf("%w: %s/%s: %w", errDefaultBranchKillSwitchUnreadable, owner, repo, lastErr)
}
