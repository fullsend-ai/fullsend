package cli

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	agentruntime "github.com/fullsend-ai/fullsend/internal/runtime"
	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// preflightAuth401Pattern and preflightNotFound404Pattern match HTTP 401/404
// status codes as standalone tokens rather than bare substrings, so a
// transient-403 response body that happens to also contain "401" or "404"
// text (e.g. a proxy deny page, a request ID, or unrelated digits) is not
// misclassified as a permanent auth/config failure. See #6855.
var (
	preflightAuth401Pattern     = regexp.MustCompile(`\b401\b`)
	preflightNotFound404Pattern = regexp.MustCompile(`\b404\b`)
)

const (
	// preflightGitHubTimeout is the maximum time to wait for a single GitHub
	// API connectivity check inside the sandbox. Short because this is a
	// fast pre-flight — if the proxy is blocking, the connection attempt
	// fails quickly (HTTP 403 on CONNECT).
	preflightGitHubTimeout = 30 * time.Second

	// preflightGitHubWaitTimeout bounds how long retryable failures of the
	// connectivity check are retried before the pre-flight gives up. Under
	// load the sandbox network can take 7 to 15 seconds to accept
	// connections after the sandbox starts, and OpenShell can take about 15
	// seconds to publish the policy DNS mapping for the GitHub host, so
	// failures right after start are expected and must be waited out. The
	// last wait is shortened to end at this deadline, and one final attempt
	// runs when the wait window ends (slightly after it if the sleep
	// overshoots); no attempt starts after that. Any attempt may take up to
	// preflightGitHubTimeout. See #9612.
	preflightGitHubWaitTimeout = 60 * time.Second

	// preflightGitHubDNSWaitTimeout is the shorter wait limit that applies
	// when the latest failure is gh's DNS lookup failure. It still covers the
	// roughly 15 second window for OpenShell to publish the policy DNS
	// mapping, but a DNS fault that lasts as long as the sandbox does is
	// answered with a fresh sandbox (shouldReplaceSandboxAfterPreflight), so
	// it must not spend the full preflightGitHubWaitTimeout on each sandbox.
	// See #10206, #10474.
	preflightGitHubDNSWaitTimeout = 20 * time.Second

	// preflightGitHubInitialDelay is the wait after the first retryable
	// failure. Each later wait doubles, up to preflightGitHubMaxDelay.
	preflightGitHubInitialDelay = 2 * time.Second

	// preflightGitHubMaxDelay caps the wait between attempts so the check
	// notices a newly ready sandbox network promptly.
	preflightGitHubMaxDelay = 5 * time.Second
)

// errPreflightGitHubDNS marks the connectivity check's DNS diagnosis. The
// run replaces its sandbox on it (shouldReplaceSandboxAfterPreflight).
var errPreflightGitHubDNS = errors.New("GitHub API unreachable from sandbox (DNS resolution failed)")

// preflightGitHubSleep is the wait between retryable connectivity-check
// failures. Tests replace it to skip real delays and to record the waits.
var preflightGitHubSleep = time.Sleep

// preflightGitHubNowFn is the clock used to enforce
// preflightGitHubWaitTimeout. Override in tests to return a fake clock that
// advances when preflightGitHubSleep is called or when the test advances it
// explicitly, for example to simulate slow attempts.
var preflightGitHubNowFn = time.Now

// preflightGitHubExec runs commands inside the sandbox for the connectivity
// check. Tests replace it with a fake runner.
var preflightGitHubExec sandboxExecFunc = sandbox.Exec

// preflightGitHubResult captures the outcome of a sandbox-side GitHub API
// connectivity check.
type preflightGitHubResult struct {
	// Skipped is true when the check could not run (e.g., GH_TOKEN not set
	// or gh not on PATH inside the sandbox).
	Skipped bool
	// SkipReason explains why the check was skipped.
	SkipReason string
}

// checkSandboxGitHubConnectivity runs a lightweight GitHub API check inside
// the sandbox to verify that api.github.com is reachable through the proxy.
//
// The check reads the sandbox .env file as data (to pick up GH_TOKEN and PATH),
// then calls `gh api /rate_limit`. This validates both network connectivity
// (the HTTPS CONNECT tunnel through the proxy) and token validity in a
// single low-cost API call.
//
// Transient proxy 403s, connection-refused, connect permission-denied,
// timeout, connection-level EOF, connection-reset, and gh's DNS lookup
// failures ("error connecting to <host>") are retried with capped backoff
// until preflightGitHubWaitTimeout has passed (preflightGitHubDNSWaitTimeout
// for the DNS lookup failure), so a sandbox network that is still coming up
// is waited for rather than treated as unreachable. Auth and
// config failures (HTTP 401/404) fail immediately. printer, when non-nil,
// logs each retry so self-resolving transients remain visible in the run
// log.
//
// Returns a non-nil error when the API is unreachable (proxy 403, connection
// refused, DNS failure, etc.). Returns a nil error with Skipped=true when the
// check cannot run (no GH_TOKEN or no gh binary). Callers should treat a
// non-nil error as fatal — the agent will waste its entire timeout retrying
// doomed API calls — except the DNS diagnosis (errPreflightGitHubDNS),
// which a fresh sandbox can clear (shouldReplaceSandboxAfterPreflight).
// See #2143, #6855, #10474.
// hooksEnabled is whether the run has sandbox hooks on; it decides how the
// probe's .env read treats a sandbox user that owns / (EnvDataLoad).
func checkSandboxGitHubConnectivity(sandboxName string, hooksEnabled bool, printer *ui.Printer) (*preflightGitHubResult, error) {
	// .env is read as data, as the launch reads it (EnvDataLoad, #8574), so
	// no .env or .env.d line runs as shell in the probe. The loader's
	// warnings (file and line number) are discarded: they would otherwise
	// land in the output diagnosePreflightGitHubFailure matches for 401/404.
	envLoad := "{ " + agentruntime.EnvDataLoad(sandbox.SandboxWorkspace+"/.env", hooksEnabled) + "; } 2>/dev/null"
	// gh is looked up and run with the trusted PATH recorded before .env, so
	// a PATH that .env sets cannot choose it.
	trustedPath := `PATH="$` + agentruntime.EnvDataTrustedPathVar + `"`

	// First check whether GH_TOKEN is set and gh is available. If neither is
	// present the agent does not need GitHub API access — skip silently.
	probeCmd := envLoad + "; " +
		"if [ -z \"${GH_TOKEN:-}\" ]; then echo NOTOKEN; exit 0; fi; " +
		"if ! (" + trustedPath + "; command -v gh) >/dev/null 2>&1; then echo NOGH; exit 0; fi; " +
		"echo OK"

	stdout, _, exitCode, err := preflightGitHubExec(sandboxName, probeCmd, 10*time.Second)
	if err != nil {
		return &preflightGitHubResult{Skipped: true, SkipReason: "probe command failed: " + err.Error()}, nil
	}
	probe := strings.TrimSpace(stdout)
	if exitCode != 0 || probe == "NOTOKEN" {
		return &preflightGitHubResult{Skipped: true, SkipReason: "GH_TOKEN not set in sandbox"}, nil
	}
	if probe == "NOGH" {
		return &preflightGitHubResult{Skipped: true, SkipReason: "gh CLI not available in sandbox"}, nil
	}

	// GH_TOKEN is set and gh is available — test actual connectivity.
	// Use /rate_limit as the lightest authenticated endpoint.
	checkCmd := envLoad + " && " + trustedPath + " gh api /rate_limit --silent 2>&1"
	start := preflightGitHubNowFn()
	delay := preflightGitHubInitialDelay
	var lastErr error
	attempt := 0
	waitTimeout := preflightGitHubWaitTimeout
	for {
		attempt++
		stdout, stderr, exitCode, err := preflightGitHubExec(sandboxName, checkCmd, preflightGitHubTimeout)
		if err == nil && exitCode == 0 {
			return &preflightGitHubResult{}, nil
		}
		output := strings.TrimSpace(stdout + "\n" + stderr)
		lastErr = diagnosePreflightGitHubFailure(exitCode, err, output)
		if !isRetryablePreflightGitHubFailure(exitCode, err, output) {
			return nil, lastErr
		}
		// The wait limit follows the latest failure, measured from the first
		// attempt, so time already spent on other failures counts toward it.
		waitTimeout = preflightGitHubWaitLimit(exitCode, err, output)
		remaining := start.Add(waitTimeout).Sub(preflightGitHubNowFn())
		if remaining <= 0 {
			break
		}
		wait := min(delay, remaining)
		if printer != nil {
			printer.StepWarn(fmt.Sprintf(
				"GitHub API connectivity check failed (attempt %d): %s — retrying in %s (gives up after %s)",
				attempt, preflightGitHubRetryReason(exitCode, err, output), wait.Round(100*time.Millisecond), waitTimeout))
		}
		preflightGitHubSleep(wait)
		delay = min(delay*2, preflightGitHubMaxDelay)
	}
	waited := preflightGitHubNowFn().Sub(start).Round(time.Second)
	return nil, fmt.Errorf(
		"GitHub API connectivity check failed after %d attempts over %s (wait timeout %s exceeded): %w",
		attempt, waited, waitTimeout, lastErr)
}

// diagnosePreflightGitHubFailure turns a failed gh api /rate_limit invocation
// into the user-facing error returned after retries are exhausted (or skipped).
func diagnosePreflightGitHubFailure(exitCode int, err error, output string) error {
	if err != nil {
		return fmt.Errorf("GitHub API connectivity check failed: %w", err)
	}
	if strings.Contains(output, "403") || strings.Contains(output, "Forbidden") {
		return fmt.Errorf(
			"GitHub API unreachable from sandbox (HTTP 403 — proxy allowlist issue):\n%s\n\n"+
				"The sandbox proxy is blocking HTTPS CONNECT to api.github.com. "+
				"Check the OpenShell gateway network policy and proxy allowlist configuration",
			output)
	}
	// Auth and config failures take precedence over the DNS case, as in
	// isRetryablePreflightGitHubFailure: a 401 beside a DNS error is not
	// one a fresh sandbox clears, so it must not carry the DNS marker.
	if isPreflightAuthOrConfigFailure(output) {
		return fmt.Errorf("GitHub API connectivity check failed (exit %d):\n%s", exitCode, output)
	}
	if strings.Contains(output, "Could not resolve host") || strings.Contains(output, "Name or service not known") ||
		isPreflightGhDNSError(output) {
		return fmt.Errorf(
			"%w:\n%s\n\n"+
				"The sandbox cannot resolve the GitHub API host. "+
				"Check DNS configuration and network policies",
			errPreflightGitHubDNS, output)
	}
	if isPreflightConnectDenied(output) {
		return fmt.Errorf(
			"GitHub API unreachable from sandbox (connection not permitted):\n%s\n\n"+
				"The sandbox network refused the connection on every attempt. "+
				"Check that the OpenShell gateway network policy allows the GitHub API host",
			output)
	}
	if strings.Contains(output, "Connection refused") || strings.Contains(output, "Connection timed out") {
		return fmt.Errorf(
			"GitHub API unreachable from sandbox (connection failed):\n%s\n\n"+
				"The sandbox cannot connect to api.github.com or the HTTPS proxy. "+
				"Check network policies and proxy availability",
			output)
	}

	if isPreflightConnClosed(output) {
		return fmt.Errorf(
			"GitHub API unreachable from sandbox (connection closed before a response):\n%s\n\n"+
				"The connection to api.github.com was closed on every attempt. "+
				"Check that the GitHub provider is attached and that the OpenShell gateway "+
				"network policy allows api.github.com",
			output)
	}

	return fmt.Errorf("GitHub API connectivity check failed (exit %d):\n%s", exitCode, output)
}

// isPreflightAuthOrConfigFailure reports whether output shows an HTTP
// 401/404, a real auth or config problem that no retry or fresh sandbox
// clears.
func isPreflightAuthOrConfigFailure(output string) bool {
	return preflightAuth401Pattern.MatchString(output) || strings.Contains(output, "Unauthorized") ||
		preflightNotFound404Pattern.MatchString(output)
}

// isRetryablePreflightGitHubFailure reports whether a failed connectivity
// check should be retried. HTTP 403 and network-level errors (connection
// refused, timeout (including Go's i/o timeout, TLS handshake timeout and
// Client.Timeout exceeded), connection-level EOF, connection reset, gh's DNS
// lookup failure, and a connect denied before OpenShell publishes the
// policy DNS mapping) are transient proxy/gateway issues. HTTP 401/404
// indicate real auth or config problems and must not be retried. See #6855,
// #7862, #10206.
func isRetryablePreflightGitHubFailure(exitCode int, err error, output string) bool {
	combined := output
	if err != nil {
		combined = strings.TrimSpace(combined + "\n" + err.Error())
	}
	// Auth/config failures take precedence even if the output also matches
	// a retryable substring.
	if isPreflightAuthOrConfigFailure(combined) {
		return false
	}
	if strings.Contains(combined, "403") || strings.Contains(combined, "Forbidden") {
		return true
	}
	if strings.Contains(combined, "Connection refused") || strings.Contains(combined, "connection refused") {
		return true
	}
	if strings.Contains(combined, "Connection timed out") || strings.Contains(combined, "connection timed out") {
		return true
	}
	// Before OpenShell publishes the policy DNS mapping for the GitHub host,
	// the sandbox network refuses a connect to the mapped address with
	// EACCES. The mapping arrives seconds after the sandbox starts.
	if isPreflightConnectDenied(combined) {
		return true
	}
	if isPreflightTimeout(exitCode, combined) {
		return true
	}
	// OpenShell 0.1 policy DNS can drop the first request to an unmapped
	// host with a bare EOF or connection reset instead of a clean denial.
	// A retry re-resolves through the map. See #7862.
	if isPreflightConnClosed(combined) {
		return true
	}
	// gh's DNS lookup failure. In the sandbox it has failed runs that
	// passed when run again later. The retry assumes it is transient, like
	// the policy DNS window above; a lasting failure costs the bounded
	// retry budget before the DNS diagnosis. See #10206.
	if isPreflightGhDNSError(combined) {
		return true
	}
	return false
}

// isPreflightTimeout reports whether a failed check timed out: the exec
// timeout (exit 124 or "timed out"), or the timeout text of Go's HTTP client,
// which gh reports as `dial tcp ...: i/o timeout`, `net/http: TLS handshake
// timeout` or `Client.Timeout exceeded while awaiting headers`.
func isPreflightTimeout(exitCode int, output string) bool {
	if exitCode == 124 {
		return true
	}
	lower := strings.ToLower(output)
	return strings.Contains(lower, "timed out") ||
		strings.Contains(lower, "i/o timeout") ||
		strings.Contains(lower, "tls handshake timeout") ||
		strings.Contains(lower, "client.timeout exceeded")
}

// preflightGitHubWaitLimit returns how long a retryable failure is retried
// from the first attempt: preflightGitHubDNSWaitTimeout for gh's DNS lookup
// failure, preflightGitHubWaitTimeout for every other failure.
func preflightGitHubWaitLimit(exitCode int, err error, output string) time.Duration {
	if preflightGitHubRetryReason(exitCode, err, output) == preflightRetryReasonDNS {
		return preflightGitHubDNSWaitTimeout
	}
	return preflightGitHubWaitTimeout
}

// isPreflightGhDNSError reports whether output is gh's report of a failed
// DNS lookup. gh prints "error connecting to <host>" followed by "check
// your internet connection or https://githubstatus.com" only when the
// request failed with a *net.DNSError (printError in cli/cli
// internal/ghcmd/cmd.go); every other error is printed as Go's own text.
// Both lines are matched, so a GH_HOST other than api.github.com is covered.
func isPreflightGhDNSError(output string) bool {
	lower := strings.ToLower(output)
	return strings.Contains(lower, "error connecting to ") &&
		strings.Contains(lower, "check your internet connection or https://githubstatus.com")
}

// preflightConnEOFPattern matches a connection-level EOF as the HTTP client
// reports it (`Get "https://api.github.com/rate_limit": EOF`), not an
// unrelated `unexpected EOF` from, say, a truncated config file.
var preflightConnEOFPattern = regexp.MustCompile(`:\s*EOF\b`)

// isPreflightConnClosed reports whether output shows the connection to the
// GitHub API being closed before a response: a connection-level EOF or a
// connection reset.
func isPreflightConnClosed(output string) bool {
	return preflightConnEOFPattern.MatchString(output) ||
		strings.Contains(strings.ToLower(output), "connection reset by peer")
}

// isPreflightConnectDenied reports whether output shows the socket connect
// itself being refused with EACCES, as the HTTP client reports it
// (`dial tcp 198.18.0.2:443: connect: permission denied`), not an unrelated
// file permission error.
func isPreflightConnectDenied(output string) bool {
	return strings.Contains(strings.ToLower(output), "connect: permission denied")
}

// preflightRetryReasonDNS is the retry label of gh's DNS lookup failure.
const preflightRetryReasonDNS = "DNS lookup failed"

// preflightGitHubRetryReason is a short label for the retry log line.
func preflightGitHubRetryReason(exitCode int, err error, output string) string {
	combined := output
	if err != nil {
		combined = strings.TrimSpace(combined + "\n" + err.Error())
	}
	switch {
	case strings.Contains(combined, "403") || strings.Contains(combined, "Forbidden"):
		return "HTTP 403"
	case strings.Contains(combined, "Connection refused") || strings.Contains(combined, "connection refused"):
		return "connection refused"
	case isPreflightConnectDenied(combined):
		return "connect permission denied"
	case isPreflightTimeout(exitCode, combined):
		return "timeout"
	case preflightConnEOFPattern.MatchString(combined):
		return "EOF"
	case strings.Contains(strings.ToLower(combined), "connection reset by peer"):
		return "connection reset"
	case isPreflightGhDNSError(combined):
		return preflightRetryReasonDNS
	default:
		return "transient network error"
	}
}
