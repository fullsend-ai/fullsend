package common

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
)

// CLIRunnerFunc is the signature for running a fullsend CLI command.
type CLIRunnerFunc = func(binary, token string, args ...string) (string, error)

// GitHubSetupOpts configures how RunGitHubSetupWithOpts invokes
// `fullsend github setup`. Use DefaultGitHubSetupOpts() for
// vendored-mode defaults (zero value is non-vendored).
type GitHubSetupOpts struct {
	// Vendor controls whether --vendor is passed. When false,
	// FullsendRef must be set so the shim references a remote ref
	// instead of a vendored binary.
	Vendor bool

	// FullsendRef is passed as --fullsend-ref when non-empty. Used in
	// non-vendored mode to pin the reusable workflow ref (e.g. "main").
	FullsendRef string

	// ConfigPreset is passed as --config when non-empty (a local path
	// or HTTPS URL to a config base layer preset). When set, --runtime
	// dummy is omitted so the preset's runtime: dummy is inherited
	// rather than pinned in the overlay.
	ConfigPreset string

	// Runtime overrides the runtime passed to github setup. When empty,
	// github setup uses the normal "dummy" runtime. Playback suites set
	// this to "dummy-playback" while retaining the standard repo-pool
	// lifecycle (allocation, install, validation, teardown).
	Runtime string

	// AppSet selects the GitHub App identities used by the configured mint.
	AppSet string

	// ResolveWIFProvider, when set, returns the inference WIF provider
	// for target in project. Callers use it to cache or serialise the
	// lookup. When nil, ResolveInferenceWIFProvider is used.
	ResolveWIFProvider func(target, project string) (string, error)
}

// DefaultGitHubSetupOpts returns vendored-mode defaults.
func DefaultGitHubSetupOpts() GitHubSetupOpts {
	return GitHubSetupOpts{Vendor: true}
}

// RunGitHubSetup runs fullsend github setup for the given target with the
// provided mint URL. If gcpProjectID is non-empty, the inference WIF
// provider is resolved first (see ResolveInferenceWIFProvider) and
// threaded to setup.
func RunGitHubSetup(
	binary, token, target, mintURL, gcpProjectID string,
	runCLI CLIRunnerFunc,
	logf func(string, ...any),
) error {
	return RunGitHubSetupWithOpts(binary, token, target, mintURL, gcpProjectID, DefaultGitHubSetupOpts(), runCLI, logf)
}

// RunGitHubSetupWithOpts is like RunGitHubSetup but accepts GitHubSetupOpts
// to control vendoring and fullsend-ref behaviour.
func RunGitHubSetupWithOpts(
	binary, token, target, mintURL, gcpProjectID string,
	opts GitHubSetupOpts,
	runCLI CLIRunnerFunc,
	logf func(string, ...any),
) error {
	if !opts.Vendor && opts.FullsendRef == "" {
		return fmt.Errorf("github setup %s: non-vendored mode requires FullsendRef to be set", target)
	}
	if opts.Vendor && opts.FullsendRef != "" {
		return fmt.Errorf("github setup %s: vendored mode conflicts with FullsendRef %q — use one or the other", target, opts.FullsendRef)
	}
	args := []string{
		"github", "setup", target,
		"--direct",
		"--mint-url", mintURL,
	}
	if opts.AppSet != "" {
		args = append(args, "--app-set", opts.AppSet)
	}
	// Omit the implicit default runtime when a preset is supplied so the
	// preset's runtime is inherited rather than pinned in the overlay.
	// When the caller explicitly set Runtime (e.g. "dummy-playback"), it
	// must still win over the preset's embedded runtime — otherwise the
	// install runs the preset's runtime while doEnsure's post-install
	// validation checks against opts.Runtime, a mismatch.
	if preset := strings.TrimSpace(opts.ConfigPreset); preset != "" {
		args = append(args, "--config", preset)
		if opts.Runtime != "" {
			args = append(args, "--runtime", opts.Runtime)
		}
	} else {
		runtime := opts.Runtime
		if runtime == "" {
			runtime = "dummy"
		}
		args = append(args, "--runtime", runtime)
	}
	if opts.Vendor {
		args = append(args, "--vendor")
	}
	if opts.FullsendRef != "" {
		args = append(args, "--fullsend-ref", opts.FullsendRef)
	}
	if project := strings.TrimSpace(gcpProjectID); project != "" {
		resolve := opts.ResolveWIFProvider
		if resolve == nil {
			resolve = func(target, project string) (string, error) {
				return ResolveInferenceWIFProvider(binary, token, target, project, runCLI, logf)
			}
		}
		wifProvider, err := resolve(target, project)
		if err != nil {
			return err
		}
		args = append(args, "--inference-project", project, "--inference-wif-provider", wifProvider)
	}

	logf("[install] running fullsend %s", strings.Join(args, " "))
	if _, err := runCLI(binary, token, args...); err != nil {
		return markGitHubSetupTransient(fmt.Errorf("github setup %s: %w", target, err))
	}
	return nil
}

// githubSetupTransientSignatures are the anchored patterns that identify
// a GitHub-side failure in the final "Error: " line of a failed
// `fullsend github setup` run. Setup runs in a subprocess, so the
// harness receives only its exit status and combined output: the typed
// *gh.APIError that failclass.Classify recognizes in process is gone,
// and the CLI's message is all that is left (#9497).
//
// Each pattern names a failure the behaviour suite has observed while
// setting up a pool repo:
//
//   - "setup: github server error" — the forge client gave up on a
//     500–504 response. Its APIError renders as "github api: <status>
//     <message>", and a retryable 5xx it stops on always carries one of
//     its retry loop's two give-up messages: "retryable error after N
//     attempts on ..." (retries used up) or "server error on ... (not
//     retried: the request may have been applied)". Observed: HTTP 500 on PATCH
//     git/refs during setup. This is the subprocess counterpart of
//     gh.IsServerError's REST rule. The pattern is built from the
//     client's gh.RetryGiveUpPrefix and gh.ServerErrorNotRetriedPrefix,
//     so rewording those messages cannot silently stop the match.
//   - "setup: github graphql server error" — GitHub failed a GraphQL
//     request on its side: an error with no type whose message starts
//     with gh.GraphQLServerErrorPrefix, the subprocess counterpart of
//     gh.IsServerError's GraphQL rule. Observed: on create commit on
//     branch, in two repos within seconds of the suite's own calls
//     failing the same way. A typed GraphQL error stays scenario.
//   - "setup: github timeout" — the forge client used up its attempts
//     and the last one ended in "Client.Timeout exceeded while awaiting
//     headers". The client prints a path for a REST request and the
//     full URL for a GraphQL one, such as create commit on branch.
//     Observed: on create blob for the vendored binary. The client's
//     time limit includes sending the body, so an upload grown too
//     large ends the same way; one that always times out fails the
//     infrastructure retry too, and the job summary then says that a
//     repeated failure can be a regression. Other timeouts, such as a
//     TLS handshake or dial timeout, stay scenario.
//   - "setup: github stream reset" — GitHub reset the HTTP/2 stream with
//     CANCEL while the client read a response, rendered by the Go HTTP/2
//     transport as "stream error: stream ID N; CANCEL; received from
//     peer". Observed: on create blob, while committing scaffold files.
//     Other reset codes, connection resets and unexpected EOFs have not
//     been observed here and stay scenario.
//   - "setup: github not found on fresh repo" — GitHub answered 404 on
//     the just-created repo, which the suite had already confirmed
//     visible, while setup wrote git data or an Actions variable, or
//     read the Actions secrets public key. The line must end in the
//     client's "github api: 404 Not Found" directly after one of the
//     step prefixes the forge client prints for those calls: "create
//     blob for <path>: " (with or without the inner "create blob: "),
//     "create tree: ", "create commit: ", "update ref: ", "get public
//     key: " or "create variable <name>: ".
//     Observed: 404s on create blob, create commit and get public key
//     in four orgs at once (#10324), and later on update ref and create
//     variable in three orgs at once. A 404 that persists, such as an
//     App not installed on the repo, fails the infrastructure retry
//     too, so it is still reported, labelled infrastructure.
//
// Any other GitHub 4xx — including a 404 on another step, such as an
// App installation — a validation error, a panic, or any other message
// matches no pattern and stays scenario, so a real `github setup`
// regression still fails the run without the automatic retry. The 404
// on the repo lookup matches no pattern either: installFullsend re-runs
// setup on it and marks it when that does not help.
var githubSetupTransientSignatures = []struct {
	re     *regexp.Regexp
	reason string
}{
	{
		re: regexp.MustCompile(`\bgithub api: 50[0-4] (?:` +
			regexp.QuoteMeta(gh.RetryGiveUpPrefix) + `\d+ attempts on |` +
			regexp.QuoteMeta(gh.ServerErrorNotRetriedPrefix) + `)`),
		reason: "setup: github server error",
	},
	{
		re:     regexp.MustCompile(`\bgithub graphql: : ` + regexp.QuoteMeta(gh.GraphQLServerErrorPrefix)),
		reason: "setup: github graphql server error",
	},
	{
		re: regexp.MustCompile(`\bhttp [A-Z]+ (?:https?:/)?/.*` +
			regexp.QuoteMeta(`(Client.Timeout exceeded while awaiting headers)`) + ` \(after \d+ attempts\)$`),
		reason: "setup: github timeout",
	},
	{
		re:     regexp.MustCompile(`\bstream error: stream ID \d+; CANCEL; received from peer\b`),
		reason: "setup: github stream reset",
	},
	{
		re: regexp.MustCompile(`(?:^|: )(?:create blob for [^:]+: (?:create blob: )?|` +
			`create tree: |create commit: |update ref: |get public key: |create variable \w+: )` +
			`github api: 404 Not Found$`),
		reason: "setup: github not found on fresh repo",
	},
}

// githubSetupErrorLine returns the message of the last line in msg that
// starts with "Error: " — the line cmd/fullsend's main prints for the
// error that ended the run — and false when there is none. Matching
// only that line keeps a warning the CLI logged earlier, and recovered
// from, from deciding the class. Output with a Go panic has no
// trustworthy final error and returns false.
func githubSetupErrorLine(msg string) (string, bool) {
	var last string
	found := false
	for line := range strings.SplitSeq(msg, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "panic: ") {
			return "", false
		}
		if rest, ok := strings.CutPrefix(line, "Error: "); ok {
			last, found = rest, true
		}
	}
	return last, found
}

// markGitHubSetupTransient marks a failed `fullsend github setup` run as
// an infrastructure failure when the CLI's final error matches one of
// githubSetupTransientSignatures, and returns every other error —
// including nil and already-marked errors — unchanged.
func markGitHubSetupTransient(err error) error {
	if err == nil || behaviourfail.Is(err) {
		return err
	}
	line, ok := githubSetupErrorLine(err.Error())
	if !ok {
		return err
	}
	for _, sig := range githubSetupTransientSignatures {
		if sig.re.MatchString(line) {
			return behaviourfail.Mark(err, sig.reason)
		}
	}
	return err
}

// gcpWIFQuotaSignatures are the lowercase substrings that identify a GCP
// quota or rate-limit rejection as it surfaces in errors from the
// `inference provision` and `inference status` CLI calls. The CLI runner
// embeds the command's combined output — cobra's "Error:" line carrying
// GCP's message — in the error string, so signatures are matched against
// the whole lowercased error message.
//
// The known texts, per the GCP client producers in internal/dispatch/gcf:
//
//   - "rate limit" — doWIFRequestWithRetry's IAM-write exhaustion message
//     ("rate limited (HTTP 429) after N attempts") and GCP rate-limit
//     bodies ("Rate limit exceeded ...").
//   - "quota exceeded" — GCP quota bodies ("Quota exceeded for quota
//     project ... of service 'iam.googleapis.com' ...").
//   - "status 429" / "returned 429" — IAM calls without the retry wrapper
//     surface the status directly ("unexpected status 429 deleting WIF
//     pool: ...", "getting WIF provider returned 429: ...").
//
// String matching is acceptable here because it is bounded to the
// inference provision/status call sites — RunInferenceProvision,
// ResolveInferenceWIFProvider and WaitInferenceHealthy (design D3 of the
// behaviour-infra-retry change): a drifted GCP message stops matching and
// degrades to scenario — no retry — which is the safe direction.
var gcpWIFQuotaSignatures = []string{
	"rate limit",
	"quota exceeded",
	"status 429",
	"returned 429",
}

// isGCPWIFQuotaError reports whether err's message carries one of the
// known GCP quota/rate-limit signatures from the WIF provisioning path.
func isGCPWIFQuotaError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, sig := range gcpWIFQuotaSignatures {
		if strings.Contains(msg, sig) {
			return true
		}
	}
	return false
}

// markGCPWIFQuota marks err as an infrastructure failure ("setup: gcp wif
// quota") when its message carries a known GCP WIF quota signature, and
// returns every other error — including nil — unchanged. An error that
// already carries a behaviourfail mark passes through unwrapped so marking
// is never doubled: RunInferenceProvision's and WaitInferenceHealthy's
// marked errors reach ResolveInferenceWIFProvider again through
// ProvisionInference. A cancelled or expired context also passes through
// unmarked: the caller stopped the wait, and an earlier status error
// quoted in its message is not the cause.
func markGCPWIFQuota(err error) error {
	if err == nil || behaviourfail.Is(err) || !isGCPWIFQuotaError(err) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return behaviourfail.Mark(err, "setup: gcp wif quota")
}

// ResolveInferenceWIFProvider returns the healthy WIF provider for target.
// It reads "inference status" first and runs "inference provision" only
// when the provider is missing or not healthy, so an enrolled repo costs
// no IAM writes. A returned error whose message carries a GCP
// quota/rate-limit signature is marked as an infrastructure failure
// (markGCPWIFQuota), so the suite retries the run instead of failing the
// scenario.
func ResolveInferenceWIFProvider(
	binary, token, target, project string,
	runCLI CLIRunnerFunc,
	logf func(string, ...any),
) (string, error) {
	wifProvider, err := InferenceStatusWIFProvider(binary, token, target, project, runCLI, logf)
	if err == nil {
		return wifProvider, nil
	}
	logf("[install] no healthy WIF provider for %s, provisioning: %v", target, err)
	wifProvider, err = ProvisionInference(binary, token, target, project, runCLI, logf)
	return wifProvider, markGCPWIFQuota(err)
}

// InferenceStatusWIFProvider runs "inference status" and returns the WIF
// provider when the status is healthy. Any other status is an error.
func InferenceStatusWIFProvider(
	binary, token, target, project string,
	runCLI CLIRunnerFunc,
	logf func(string, ...any),
) (string, error) {
	statusArgs := []string{"inference", "status", target, "--project", project, "--format", "json"}
	logf("[install] running fullsend %s", strings.Join(statusArgs, " "))
	out, err := runCLI(binary, token, statusArgs...)
	if err != nil {
		return "", fmt.Errorf("inference status %s: %w", target, err)
	}

	wifProvider, err := ParseInferenceStatusWIFProvider(out)
	if err != nil {
		return "", fmt.Errorf("inference status %s: %w", target, err)
	}
	logf("[install] repo-scoped inference WIF provider: %s", wifProvider)
	return wifProvider, nil
}

// postProvisionStatusDelays is the backoff between "inference status"
// reads after "inference provision" succeeds. A just-provisioned repo can
// briefly still report not_provisioned (read-after-write lag), so the
// status is re-read until healthy. The delays sum to 60s; the status is
// read len(postProvisionStatusDelays)+1 times before giving up.
var postProvisionStatusDelays = []time.Duration{
	2 * time.Second,
	4 * time.Second,
	8 * time.Second,
	16 * time.Second,
	30 * time.Second,
}

// PostProvisionSleep waits d between post-provision "inference status"
// reads, returning early with ctx's error when ctx is done. Tests replace
// it to skip the real backoff.
var PostProvisionSleep = func(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// ProvisionInference runs inference provision, then waits for the provider
// to become healthy (WaitInferenceHealthy) and returns the WIF provider
// resource name. A failed provision is returned without reading status.
func ProvisionInference(
	binary, token, target, project string,
	runCLI CLIRunnerFunc,
	logf func(string, ...any),
) (string, error) {
	if err := RunInferenceProvision(binary, token, target, project, runCLI, logf); err != nil {
		return "", err
	}
	return WaitInferenceHealthy(context.Background(), binary, token, target, project, runCLI, logf)
}

// RunInferenceProvision runs "inference provision" for target. Callers
// that serialise provisions (the ensurer's provisionGate) hold their gate
// only around this call, not around WaitInferenceHealthy. A returned
// error whose message carries a GCP quota/rate-limit signature is marked
// as an infrastructure failure (markGCPWIFQuota), so a quota-rejected
// provision classifies as infrastructure on every path that runs it: the
// ensurer calls this directly from its provision gate, bypassing
// ResolveInferenceWIFProvider. The mark lives here — the single producer
// of provision-phase CLI errors — rather than at that call site, keeping
// the signature predicate bounded to this file's inference call sites
// (design D3) and avoiding an exported marker from common (design D1);
// it is never doubled, because ResolveInferenceWIFProvider passes marked
// errors through unwrapped.
func RunInferenceProvision(
	binary, token, target, project string,
	runCLI CLIRunnerFunc,
	logf func(string, ...any),
) error {
	provisionArgs := []string{"inference", "provision", target, "--project", project}
	logf("[install] running fullsend %s", strings.Join(provisionArgs, " "))
	if _, err := runCLI(binary, token, provisionArgs...); err != nil {
		return markGCPWIFQuota(fmt.Errorf("inference provision %s: %w", target, err))
	}
	return nil
}

// WaitInferenceHealthy polls "inference status" after a successful
// provision with a bounded backoff (postProvisionStatusDelays) until the
// provider is healthy, and returns the WIF provider resource name. It fails
// with the last status error once the budget is spent, or with ctx's error
// when ctx is done during a wait. A returned error whose message carries a
// GCP quota/rate-limit signature is marked as an infrastructure failure
// (markGCPWIFQuota), so the suite retries the run instead of failing the
// scenario.
func WaitInferenceHealthy(
	ctx context.Context,
	binary, token, target, project string,
	runCLI CLIRunnerFunc,
	logf func(string, ...any),
) (string, error) {
	attempts := len(postProvisionStatusDelays) + 1
	var budget time.Duration
	for _, d := range postProvisionStatusDelays {
		budget += d
	}
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		logf("[install] post-provision inference status for %s (attempt %d/%d)", target, attempt, attempts)
		wifProvider, err := InferenceStatusWIFProvider(binary, token, target, project, runCLI, logf)
		if err == nil {
			return wifProvider, nil
		}
		lastErr = err
		if attempt == attempts {
			break
		}
		delay := postProvisionStatusDelays[attempt-1]
		logf("[install] inference for %s not healthy yet, retrying in %s: %v", target, delay, err)
		if err := PostProvisionSleep(ctx, delay); err != nil {
			waitErr := fmt.Errorf("waiting for inference for %s to become healthy: %w (last status: %v)", target, err, lastErr)
			return "", markGCPWIFQuota(waitErr)
		}
	}
	return "", markGCPWIFQuota(fmt.Errorf("inference for %s not healthy after provision (%d status reads, %s of backoff): %w",
		target, attempts, budget, lastErr))
}

// ParseInferenceStatusWIFProvider extracts the WIF provider from fullsend
// inference status JSON output.
func ParseInferenceStatusWIFProvider(output string) (string, error) {
	statusKey := `"status":`
	keyIdx := strings.Index(output, statusKey)
	if keyIdx < 0 {
		return "", fmt.Errorf("no JSON status object in output")
	}
	start := strings.LastIndex(output[:keyIdx], "{")
	if start < 0 {
		return "", fmt.Errorf("no JSON status object in output")
	}
	var status struct {
		Status      string `json:"status"`
		WIFProvider string `json:"FULLSEND_GCP_WIF_PROVIDER"`
	}
	if err := json.NewDecoder(strings.NewReader(output[start:])).Decode(&status); err != nil {
		return "", fmt.Errorf("parse JSON: %w", err)
	}
	if status.WIFProvider == "" {
		return "", fmt.Errorf("missing FULLSEND_GCP_WIF_PROVIDER (status=%q)", status.Status)
	}
	if status.Status != "healthy" {
		return "", fmt.Errorf("expected healthy status, got %q", status.Status)
	}
	return status.WIFProvider, nil
}
