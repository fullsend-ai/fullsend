package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// preflightGitHubMaxSandboxReplacements limits how many times a run
// replaces its sandbox after the GitHub API connectivity check fails with
// the DNS diagnosis (errPreflightGitHubDNS). The check's own retries all
// run in the same sandbox. A DNS fault there can last as long as the
// sandbox does, while a fresh sandbox resolves the host. See #10474.
const preflightGitHubMaxSandboxReplacements = 2

// replaceSandboxCreateFn creates the replacement sandbox
// (sandbox.CreateWithRetry). Tests replace it to run without a gateway.
var replaceSandboxCreateFn = sandbox.CreateWithRetry

// shouldReplaceSandboxAfterPreflight reports whether a failed connectivity
// check should run again on a fresh sandbox. Only the DNS diagnosis
// qualifies: auth and config failures (HTTP 401/404) and the proxy
// allowlist 403 fail the same way on any sandbox. replacements is how many
// times the run has already replaced its sandbox. --keep-sandbox (keep)
// never replaces, because the failed sandbox is kept for inspection.
func shouldReplaceSandboxAfterPreflight(err error, replacements int, keep bool) bool {
	return err != nil && !keep &&
		replacements < preflightGitHubMaxSandboxReplacements &&
		errors.Is(err, errPreflightGitHubDNS)
}

// preflightGitHubFailure is the run's error for a connectivity check that
// failed for good. It names how many sandboxes were replaced first, so the
// log shows that the fault was not limited to one sandbox.
func preflightGitHubFailure(err error, replacements int) error {
	if replacements > 0 {
		return fmt.Errorf("pre-flight connectivity check (after %d sandbox replacement(s)): %w", replacements, err)
	}
	return fmt.Errorf("pre-flight connectivity check: %w", err)
}

// preflightReplacementFailure is the run's error when replacement n could
// not be made. It keeps the diagnosis that started the replacement but
// not its marker text (errPreflightGitHubDNS): the behaviour suite reads
// that text as the terminal DNS failure, and a run that also failed to
// replace its sandbox is a failure joined with another error, which stays
// a scenario failure (docs/guides/dev/behaviour-testing.md).
func preflightReplacementFailure(preflightErr error, n int, replaceErr error) error {
	cause := strings.ReplaceAll(preflightGitHubFailure(preflightErr, n-1).Error(),
		errPreflightGitHubDNS.Error(), "GitHub API unreachable from sandbox (cannot resolve the API host)")
	return fmt.Errorf("%s (replacing the sandbox failed: %v)", cause, replaceErr)
}

// sandboxReplacement is what replaceRunSandbox needs from the run.
type sandboxReplacement struct {
	// create creates the sandbox again under the same name.
	create func() error
	// reseed writes the credential files a fresh sandbox lacks and marks
	// their handles up again. It runs with refreshLocks held, so it must
	// not take them itself. Nil when there are none.
	reseed func() error
	// upFlags are the sandboxUp flags of credential handles whose
	// refreshers re-seed the sandbox. They are cleared while the sandbox
	// is gone and set again once it is recreated.
	upFlags []*atomic.Bool
	// reseedFlags are cleared while the sandbox is gone. reseed sets them
	// again.
	reseedFlags []*atomic.Bool
	// refreshLocks are the locks the refreshers hold from their readiness
	// check to the end of their hand-off. The replacement holds them while
	// it deletes and creates the sandbox, so it waits for a refresh that is
	// still reading the old sandbox and holds off new ones until the new
	// sandbox is up. They are held through reseed, so a rotation cannot
	// slip in between the new sandbox and its token file and leave the file
	// one generation behind the provider.
	refreshLocks []*sync.Mutex
}

// lockRefresh takes mu, if any, and returns the function that releases it.
func lockRefresh(mu *sync.Mutex) func() {
	if mu == nil {
		return func() {}
	}
	mu.Lock()
	return mu.Unlock
}

// newRunSandboxReplacement builds the replacement for runAgent's sandbox.
// It is created with the same name, providers, image and policy as the
// first one, so the credential egress checks that sandbox passed still
// hold. Only the Jira token file has to be seeded again. The OpenAI
// credential file is written at agent launch, after the replacement.
func newRunSandboxReplacement(ctx context.Context, sandboxName string, providers []string, image, policy string, readyTimeout time.Duration,
	openAI []openAIProviderHandle, gateway []gatewayProviderHandle, jira []jiraProviderHandle, printer *ui.Printer) sandboxReplacement {
	up, reseed := sandboxCredentialFlags(openAI, gateway, jira)
	r := sandboxReplacement{
		create: func() error {
			return replaceSandboxCreateFn(sandboxName, providers, image, policy, sandbox.DefaultMaxCreateAttempts, readyTimeout, false)
		},
		upFlags:      up,
		reseedFlags:  reseed,
		refreshLocks: sandboxRefreshLocks(openAI, gateway, jira),
	}
	if len(jira) > 0 {
		r.reseed = func() error {
			for _, jh := range jira {
				if err := seedJiraAndMarkReadyLocked(ctx, jh, printer); err != nil {
					return fmt.Errorf("seeding the sandbox's Jira token file: %w", err)
				}
			}
			return nil
		}
	}
	return r
}

// replaceRunSandbox deletes a sandbox whose connectivity check failed with
// the DNS diagnosis and creates it again under the same name. The run's
// cleanup defer, download directory and fetch service all use that name.
// n is the number of this replacement, from 1. The caller then repeats the
// sandbox setup on the new sandbox. The failed sandbox's OpenShell logs go
// to runDir/replaced-sandbox-<n>, so the run's own log collection does not
// overwrite them.
func replaceRunSandbox(sandboxName, runDir string, n int, r sandboxReplacement, printer *ui.Printer) error {
	// The wording must not contain errPreflightGitHubDNS's text: the
	// behaviour suite reads that text in a failed run's log as the
	// terminal DNS failure (sandboxDNSPreflightMarker), and a recovered
	// run is not one.
	printer.StepWarn(fmt.Sprintf("sandbox cannot look up the GitHub API host, replacing the sandbox (%d/%d)",
		n, preflightGitHubMaxSandboxReplacements))
	// Wait for in-flight credential refreshes: one that already saw the
	// sandbox up can still be polling it, and a read of a deleted sandbox
	// would stop its refresher for good (#10474).
	unlock := lockAllRefreshes(r.refreshLocks)
	err := func() error {
		defer unlock()
		for _, f := range r.upFlags {
			f.Store(false)
		}
		for _, f := range r.reseedFlags {
			f.Store(false)
		}
		logsDir := ""
		if runDir != "" {
			logsDir = filepath.Join(runDir, fmt.Sprintf("replaced-sandbox-%d", n))
		}
		collectOpenshellLogsFn(sandboxName, logsDir, printer)
		if err := deleteSandboxFn(sandboxName); err != nil {
			return fmt.Errorf("deleting the sandbox: %w", err)
		}
		printer.StepStart("Recreating sandbox: " + sandboxName)
		if err := r.create(); err != nil {
			return fmt.Errorf("recreating the sandbox: %w", err)
		}
		for _, f := range r.upFlags {
			f.Store(true)
		}
		if r.reseed != nil {
			return r.reseed()
		}
		return nil
	}()
	if err != nil {
		return err
	}
	printer.StepDone("Sandbox recreated")
	return nil
}

// sandboxRefreshLocks collects the locks of the credential refreshers: the
// refresh lock of each OpenAI and gateway handle, and the rotation lock of
// each Jira handle.
func sandboxRefreshLocks(openAI []openAIProviderHandle, gateway []gatewayProviderHandle, jira []jiraProviderHandle) []*sync.Mutex {
	var locks []*sync.Mutex
	for _, h := range openAI {
		if h.refreshMu != nil {
			locks = append(locks, h.refreshMu)
		}
	}
	for _, h := range gateway {
		if h.refreshMu != nil {
			locks = append(locks, h.refreshMu)
		}
	}
	for _, h := range jira {
		if h.state != nil {
			locks = append(locks, &h.state.rotateMu)
		}
	}
	return locks
}

// lockAllRefreshes takes every lock in order and returns the function that
// releases them. Each refresher holds only its own lock, so the fixed order
// cannot deadlock.
func lockAllRefreshes(locks []*sync.Mutex) func() {
	for _, mu := range locks {
		mu.Lock()
	}
	return func() {
		for _, mu := range locks {
			mu.Unlock()
		}
	}
}

// sandboxCredentialFlags collects the sandboxUp flags replaceRunSandbox
// clears while the sandbox is gone. The OpenAI and gateway flags are set
// again once the sandbox is recreated, as after the first create. The
// Jira flags are set again by the re-seed of their token files
// (seedJiraAndMarkReadyLocked).
func sandboxCredentialFlags(openAI []openAIProviderHandle, gateway []gatewayProviderHandle, jira []jiraProviderHandle) (up, reseed []*atomic.Bool) {
	for _, h := range openAI {
		if h.sandboxUp != nil {
			up = append(up, h.sandboxUp)
		}
	}
	for _, h := range gateway {
		if h.sandboxUp != nil {
			up = append(up, h.sandboxUp)
		}
	}
	for _, h := range jira {
		if h.sandboxUp != nil {
			reseed = append(reseed, h.sandboxUp)
		}
	}
	return up, reseed
}
