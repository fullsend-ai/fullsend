package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/inference/openaiwif"
	"github.com/fullsend-ai/fullsend/internal/randutil"
	"github.com/fullsend-ai/fullsend/internal/runtime"
	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
	"github.com/fullsend-ai/fullsend/internal/security"
	"github.com/fullsend-ai/fullsend/internal/ui"

	"gopkg.in/yaml.v3"
)

// OpenAI on pi (#6689, ADR 0092): the credential is a short-lived access
// token the runner obtains itself — through OpenAI Workload Identity
// Federation from the job's GitHub OIDC token, or from OPENAI_API_KEY in
// the runner environment for local runs — and hands to a run-scoped
// OpenShell provider. The sandbox only ever sees the gateway's placeholder.

// openAIProviderType is the provider profile id that selects this path
// (internal/scaffold/fullsend-repo/profiles/fullsend-openai.yaml).
const openAIProviderType = "fullsend-openai"

// openAIDefaultCredentialKey is used when the provider definition declares
// no credential keys at all.
const openAIDefaultCredentialKey = "OPENAI_API_KEY"

// Runner environment variables for the WIF path. All three are non-secret
// identifiers; they are also in oidcDenyKeys so they never reach the
// sandbox or user scripts.
const (
	openAIAudienceEnv           = forge.VarOpenAIAudience
	openAIIdentityProviderIDEnv = forge.VarOpenAIIdentityProviderID
	openAIServiceAccountIDEnv   = forge.VarOpenAIServiceAccountID
	openAIStaticKeyEnv          = "OPENAI_API_KEY"
	// openAIRepoSecretName is the GitHub Actions secret workflows export as
	// OPENAI_API_KEY. Named FULLSEND_* so an unrelated repository secret is
	// never picked up by accident (#7295).
	openAIRepoSecretName = "FULLSEND_OPENAI_API_KEY"
)

// openAIExchange is the WIF exchange; tests substitute it.
var openAIExchange = openaiwif.Exchange

// openAIStaticKeyLifetime bounds a provider instance backed by a static
// OPENAI_API_KEY. The key itself does not expire, but the run-scoped
// provider must: if the runner dies before the deferred delete, the gateway
// fails placeholder resolution closed after this long instead of serving the
// key indefinitely. The refresher extends it while the run is alive.
const openAIStaticKeyLifetime = time.Hour

// Refresh schedule (#6464 Track D). A WIF token lives at most an hour and
// never longer than the GitHub assertion it came from — minutes in
// practice — and OpenAI issues no refresh token, so the runner re-exchanges
// a fresh assertion before expiry and updates the run-scoped provider; a
// static key only needs its provider expiry pushed out. The running agent
// process follows every update because the runner re-seeds the credential
// file that process re-reads per request — the file and the shell fragment
// that writes it come from the selected backend
// (runtime.OpenAICredentialSeeder), so this path is not pi-specific.
// Variables, not constants, so tests can shrink them.
var (
	// openAIRefreshMargin is how long before expiry a refresh is attempted,
	// capped at half the remaining lifetime for short-lived tokens.
	openAIRefreshMargin = 5 * time.Minute
	// openAIRefreshJitter spreads concurrent runs' refreshes apart.
	openAIRefreshJitter = time.Minute
	// openAIRefreshMinDelay keeps a short-lived token from spinning the loop.
	openAIRefreshMinDelay = 30 * time.Second
	// openAIDeleteRetries/Backoff wait out the gateway releasing a deleted
	// sandbox's reference to the provider at cleanup (OpenShell 0.0.115 still
	// reports the provider attached for a while after `sandbox delete`
	// returns; 18 s was measured as not enough, so allow a minute).
	openAIDeleteRetries  = 20
	openAIRefreshRetries = 3
	openAIRefreshBackoff = 15 * time.Second
	// openAIRefreshMaxRoundDelay caps the wait between rounds of retries:
	// after an exhausted round the refresher waits openAIRefreshMinDelay,
	// doubling per consecutive failed round up to this cap.
	openAIRefreshMaxRoundDelay = 5 * time.Minute
	// openAIUnrecordedMax bounds the generations whose hand-off failed
	// that the refresher carries into the next re-seed (see
	// openAIProviderHandle.unrecorded). Reaching it fails the route closed;
	// see runOpenAIRefresh for why the older ones are not dropped instead.
	// Each failed attempt adds at most one generation, so 16 is just over
	// five rounds of openAIRefreshRetries (3) attempts: with every hand-off
	// failing, the route fails closed in the sixth round. Under the default
	// backoff that is roughly 15 minutes of waiting (in-round 15 s gaps plus
	// round delays of 30 s, 1 m, 2 m, 4 m, 5 m), not counting the attempts
	// themselves, so a transient outage has a few minutes to clear while the
	// re-seed command stays bounded.
	openAIUnrecordedMax = 16
)

// openAIProviderHandle describes a run-scoped provider instance created by
// ensureOpenAIProvider: what to refresh and what to clean up.
type openAIProviderHandle struct {
	name      string
	keys      []string
	source    string
	expiresAt time.Time
	// sandbox is the run's sandbox name; authSeed is the shell fragment
	// that writes the sandbox's current OPENAI_API_KEY placeholder into the
	// selected runtime's credential file (runtime.OpenAICredentialSeeder),
	// re-run after a refresh. Empty when the backend has no seeder: the
	// provider is still created and refreshed, nothing is re-seeded.
	sandbox  string
	authSeed string
	// ids is the committed inference.openai block, the fallback when the
	// FULLSEND_OPENAI_* variables are unset (also used by refresh).
	ids config.OpenAIWIFConfig
	// sandboxUp is set by the run once the sandbox is Ready: before that a
	// refresh only updates the provider (the agent has not started, so its
	// launch seed will pick up the current placeholder); after it a refresh
	// must also re-seed the runtime's credential file.
	sandboxUp *atomic.Bool
	// refreshMu is held for the whole of a refresh (refreshOpenAIProvider),
	// from its readiness check to the end of its hand-off. A sandbox
	// replacement takes it before deleting the sandbox, so no refresh is
	// still reading the old sandbox when it goes (#10474). Nil in tests
	// that build a handle by hand.
	refreshMu *sync.Mutex
	// authFile is that credential file inside the sandbox
	// (runtime.OpenAICredentialSeeder.OpenAIAuthFile), checked after a
	// re-seed.
	authFile string
	// unrecorded remembers generations the refresher saw in the sandbox
	// whose hand-off failed before the seed recorded them; the next re-seed
	// retires them too. Shared by every copy of the handle; nil in a handle
	// that carries none. runOpenAIRefresh keeps it within
	// openAIUnrecordedMax.
	unrecorded *seedGenerations
}

// seedGenerations is a set of placeholders a refresher saw in the sandbox
// but could not hand off. A later rotation retires them, so a seed holding
// one must still be recognized as stale (see runtime.SeedReplacing). Only one
// refresher per handle runs at a time, but the lock keeps a restart's
// stop-and-wait ordering from mattering. The methods accept a nil receiver.
type seedGenerations struct {
	mu   sync.Mutex
	list []string
}

func (g *seedGenerations) snapshot() []string {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.list...)
}

func (g *seedGenerations) len() int {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.list)
}

func (g *seedGenerations) has(p string) bool {
	return slices.Contains(g.snapshot(), p)
}

func (g *seedGenerations) add(p string) {
	if g == nil || p == "" || g.has(p) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.list = append(g.list, p)
}

func (g *seedGenerations) clear() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.list = nil
}

// sandboxReady reports whether a refresh has a running sandbox to re-seed.
func (h openAIProviderHandle) sandboxReady() bool {
	return h.sandboxUp != nil && h.sandboxUp.Load() && h.sandbox != "" && h.authSeed != ""
}

// openAIPlaceholderSettle bounds how long a refresh waits for the sandbox
// to observe the new credential generation (a fresh `sandbox exec`
// environment carries the new placeholder; ~20s was measured on OpenShell
// 0.0.115) before re-seeding the runtime's credential file with whatever it
// holds.
var openAIPlaceholderSettle = 90 * time.Second

// openAIPlaceholderPoll is the interval between those checks.
var openAIPlaceholderPoll = 5 * time.Second

// openAIPlaceholderExecTimeout bounds each `sandbox exec` the refresh runs.
const openAIPlaceholderExecTimeout = 30 * time.Second

// openAIBaselineAttempts is how many times the placeholder the agent
// currently holds is read before a rotation; without it the settle wait
// below could not tell a new generation from the old one.
const openAIBaselineAttempts = 3

// openAIDeleteBackoff is the wait between cleanup delete attempts while the
// gateway still lists the deleted sandbox as attached (see openAIDeleteRetries).
var openAIDeleteBackoff = 3 * time.Second

// placeholderEnvKeyPattern is a shell identifier: a route's placeholder
// env key must match it before it is interpolated into a command.
var placeholderEnvKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// sandboxPlaceholder returns the placeholder a new process in the sandbox
// receives right now under envKey, a route's placeholder env key
// (runtime.CredentialSeed.PlaceholderEnv). envKey is a runner constant, but
// it is checked anyway because it is interpolated into a shell command.
func sandboxPlaceholder(ctx context.Context, sandboxName, envKey string) (string, error) {
	if !placeholderEnvKeyPattern.MatchString(envKey) {
		return "", fmt.Errorf("reading the sandbox placeholder: %q is not an env var name", envKey)
	}
	// ExecContext already wraps the command in `sh -c`. Held under the
	// sandbox lock so the between-iteration sweep never kills this exec.
	var out, stderr string
	var code int
	err := withSandboxLock(ctx, nil, func() error {
		var execErr error
		out, stderr, code, execErr = sandbox.ExecContext(ctx, sandboxName, `printf %s "${`+envKey+`:-}"`, openAIPlaceholderExecTimeout)
		return execErr
	})
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("reading the sandbox placeholder: exit %d: %s", code, strings.TrimSpace(stderr))
	}
	return strings.TrimSpace(out), nil
}

// baselineOpenAIPlaceholder reads the placeholder the agent currently
// holds, with bounded retries; it runs before the provider is rotated.
func baselineOpenAIPlaceholder(ctx context.Context, sandboxName string) (string, error) {
	return baselinePlaceholder(ctx, sandboxName, openAIDefaultCredentialKey)
}

// baselinePlaceholder is baselineOpenAIPlaceholder for any route's
// placeholder env key.
func baselinePlaceholder(ctx context.Context, sandboxName, envKey string) (string, error) {
	var lastErr error
	for attempt := 0; attempt < openAIBaselineAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(openAIPlaceholderPoll):
			}
		}
		p, err := sandboxPlaceholder(ctx, sandboxName, envKey)
		if err == nil && p != "" {
			return p, nil
		}
		if err == nil {
			err = fmt.Errorf("the sandbox environment has no %s placeholder", envKey)
		}
		lastErr = err
	}
	return "", lastErr
}

// reseedOpenAIAuth waits until the sandbox hands new processes a placeholder
// other than previous (the generation the runtime's credential file names),
// then re-runs the backend's seed fragment so the agent's next request
// carries the refreshed credential, and returns the placeholder that was
// seeded. previous must be known: with no baseline the wait could not tell
// the new generation from the old one. A settle timeout is an error —
// re-seeding the old placeholder would tell the refresher the rotation
// reached the agent when it did not — and so is a re-seed whose result
// cannot be verified after two attempts: the caller then keeps the old
// placeholder and retries, rather than recording a generation the agent
// may not hold.
func reseedOpenAIAuth(ctx context.Context, h openAIProviderHandle, previous string, printer *ui.Printer) (string, error) {
	return reseedCredential(ctx, h.sandbox, "OpenAI", runtime.CredentialSeed{
		PlaceholderEnv: openAIDefaultCredentialKey,
		Seed:           h.authSeed,
		File:           h.authFile,
	}, previous, h.unrecorded, nil, printer)
}

// reseedSeedAttempts is how many times reseedCredential seeds and verifies
// the credential file once the sandbox hands out the new generation: one
// seed-and-grep pair per attempt.
const reseedSeedAttempts = 2

// handOffTimeout bounds one hand-off by what reseedCredential can do: the
// settle wait, one placeholder read that may start just before it ends,
// then reseedSeedAttempts seed-and-verify pairs, plus one poll.
func handOffTimeout() time.Duration {
	return openAIPlaceholderSettle + openAIPlaceholderExecTimeout + time.Duration(2*reseedSeedAttempts)*openAIPlaceholderExecTimeout + openAIPlaceholderPoll
}

// failOpenAIClosed stops the OpenAI route after a hand-off whose new
// generation never reached the sandbox, as failGatewayClosed does for the
// gateway route: each credential's expiry moves back to heldExpiresAt, the
// expiry of the generation the agent holds, so placeholder resolution
// fails closed then.
func failOpenAIClosed(h openAIProviderHandle, heldExpiresAt time.Time, cause error, printer *ui.Printer) {
	printer.StepWarn(fmt.Sprintf("OpenAI credential refresh for %s stopped: %v. The route fails closed at the expiry of the credential the running agent holds, %s", h.name, cause, heldExpiresAt.UTC().Format(time.RFC3339)))
	for _, k := range h.keys {
		if err := setProviderCredentialExpiryFn(context.Background(), h.name, k, heldExpiresAt); err != nil {
			printer.StepWarn(fmt.Sprintf("OpenAI provider %s: moving the expiry of %s back to %s failed: %v", h.name, k, heldExpiresAt.UTC().Format(time.RFC3339), err))
		}
	}
}

// generationNotObservedError is reseedCredential's error when the new
// generation was never seen in the sandbox: the settle wait ran out
// (cause nil), or reading the placeholder failed or was cut short before
// it changed (cause set). Nothing was seeded, and there is no evidence of
// which rotation a generation that shows up later belongs to, so the
// refreshers fail closed on it rather than rotating again.
type generationNotObservedError struct {
	label  string
	settle time.Duration
	cause  error
}

func (e *generationNotObservedError) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("the new %s placeholder was not observed in the sandbox: %v; the agent keeps the generation it holds", e.label, e.cause)
	}
	return fmt.Sprintf("the sandbox still hands out the previous %s placeholder after %s; the agent keeps the generation it holds", e.label, e.settle)
}

func (e *generationNotObservedError) Unwrap() error { return e.cause }

// reseedCredential is reseedOpenAIAuth for any credential route: it waits
// for the sandbox to hand out a placeholder other than previous under
// seed.PlaceholderEnv, re-runs seed.Seed and verifies seed.File names the
// new placeholder. label names the route in errors and the log line.
//
// unrecorded (nil for a route that retries its hand-off without rotating
// again) holds generations an earlier failed hand-off saw in the sandbox but
// never recorded. The re-seed retires them along with previous, and the
// settle wait does not take one for the new generation. A generation seen
// here whose seed then fails is added to it; a successful re-seed empties it.
//
// superseded lists further older generations the re-seed retires, for a
// route whose pending hand-off was passed over by a later rotation (the
// gateway route). Unlike unrecorded it is not touched here: the route that
// owns it decides when it is spent, and the settle wait does not exclude it.
func reseedCredential(ctx context.Context, sandboxName, label string, seed runtime.CredentialSeed, previous string, unrecorded *seedGenerations, superseded []string, printer *ui.Printer) (string, error) {
	if previous == "" {
		return "", fmt.Errorf("re-seeding the %s credential file: the placeholder the agent currently holds is unknown", label)
	}
	deadline := time.Now().Add(openAIPlaceholderSettle)
	var current string
	for {
		p, err := sandboxPlaceholder(ctx, sandboxName, seed.PlaceholderEnv)
		if err != nil {
			return "", &generationNotObservedError{label: label, cause: err}
		}
		if p != "" && p != previous && !unrecorded.has(p) {
			current = p
			break
		}
		if time.Now().After(deadline) {
			return "", &generationNotObservedError{label: label, settle: openAIPlaceholderSettle}
		}
		select {
		case <-ctx.Done():
			return "", &generationNotObservedError{label: label, cause: ctx.Err()}
		case <-time.After(openAIPlaceholderPoll):
		}
	}
	// Seed, then confirm the file names the new generation. An iteration
	// starting at this very moment seeds too, from its own exec
	// environment, which may still carry the previous placeholder. The
	// seed fragment keeps that older writer from replacing a newer
	// generation (an in-sandbox lock and generation history, see the
	// runtime's orderedSeedWrite). The re-seed also names previous as the
	// generation it replaces, so a writer holding it that has not yet
	// recorded itself is still refused. The verification and the one retry
	// remain as a check that the write landed.
	// Only the write is taken under the sandbox lock, and one exec at a
	// time: the seed writes atomically (mv -f) but the between-iteration
	// sweep must not kill it mid-run, whereas the grep below only reads and
	// costs nothing if it is killed. Each hold is one exec (30s + slack), so
	// a sweep never waits on the whole retry loop — see sandboxMu's
	// hold budget.
	// lastErr carries the reason the last verification failed: a re-seed
	// whose result cannot be confirmed must not report success, or the
	// refresher records the new placeholder while the file may still name
	// the old one — and the next settle wait would then compare against a
	// generation the agent never held.
	retired := append([]string{previous}, unrecorded.snapshot()...)
	for _, p := range superseded {
		if !slices.Contains(retired, p) {
			retired = append(retired, p)
		}
	}
	doSeed := func() error {
		var lastErr error
		for attempt := 0; attempt < reseedSeedAttempts; attempt++ {
			var stderr string
			var code int
			err := withSandboxLock(ctx, nil, func() error {
				var execErr error
				_, stderr, code, execErr = sandbox.ExecContext(ctx, sandboxName, runtime.SeedReplacing(seed.Seed, retired...), openAIPlaceholderExecTimeout)
				return execErr
			})
			if err != nil {
				return fmt.Errorf("re-seeding the %s credential file: %w", label, err)
			}
			if code != 0 {
				return fmt.Errorf("re-seeding the %s credential file: exit %d: %s", label, code, strings.TrimSpace(stderr))
			}
			if seed.File == "" {
				return nil
			}
			_, _, code, err = sandbox.ExecContext(ctx, sandboxName, "command -p grep -qF "+shellQuote(current)+" "+shellQuote(seed.File), openAIPlaceholderExecTimeout)
			if err == nil && code == 0 {
				return nil
			}
			if err != nil {
				lastErr = fmt.Errorf("verifying the re-seeded %s credential file: %w", label, err)
				continue
			}
			lastErr = fmt.Errorf("verifying the re-seeded %s credential file: %s does not name the refreshed placeholder (grep exit %d)", label, seed.File, code)
		}
		return lastErr
	}
	if err := doSeed(); err != nil {
		// The caller keeps previous and rotates again; the generation just
		// seen would then be missing from the next re-seed's record.
		unrecorded.add(current)
		return "", err
	}
	unrecorded.clear()
	printer.StepInfo("the runtime's " + label + " credential file was re-seeded with the refreshed placeholder")
	return current, nil
}

// shellQuote single-quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// openAICredential is a resolved OpenAI credential and where it came from.
type openAICredential struct {
	value string
	// expiresAt is zero for a static key until ensureOpenAIProvider bounds it.
	expiresAt time.Time
	// source is "wif" or "static"; detail is a printable, secret-free
	// description for the run log; warnings are printed with it.
	source   string
	detail   string
	warnings []string
}

// openAIAllowedScopes are the WIF permissions an agent run may hold. ADR
// 0092's accepted residual (a static placeholder is not endpoint-bound)
// assumes the token can do nothing but model requests, so a mapping that
// grants anything else is refused; a mapping that narrows nothing (empty
// scope) is allowed with a warning, because OpenAI returns no scope at all
// in that case and the run cannot tell what the service account holds.
var openAIAllowedScopes = map[string]bool{
	"api.model.request": true,
	"api.model.read":    true,
}

// checkOpenAIScope validates the scope string of an exchanged token.
func checkOpenAIScope(scope string) (warning string, err error) {
	fields := strings.Fields(scope)
	if len(fields) == 0 {
		return "the service-account mapping does not narrow permissions (no scope in the exchange response); grant api.model.request only on the mapping so the token can do nothing but model requests", nil
	}
	var extra []string
	for _, f := range fields {
		if !openAIAllowedScopes[f] {
			extra = append(extra, f)
		}
	}
	if len(extra) > 0 {
		return "", fmt.Errorf("the service-account mapping grants %s; an agent run may hold only api.model.request (and api.model.read) — narrow the mapping's permissions", strings.Join(extra, ", "))
	}
	return "", nil
}

// resolveOpenAICredential picks the credential source for a fullsend-openai
// provider, in order:
//
//  1. WIF — all three FULLSEND_OPENAI_* ids present, from variables or (with
//     a GitHub OIDC endpoint) the committed config.yaml block: exchange the
//     job's GitHub OIDC token (ACTIONS_ID_TOKEN_REQUEST_URL/_TOKEN) for an
//     OpenAI access token. Wins over a static key whenever the trio is
//     available, in CI or locally.
//  2. Static — OPENAI_API_KEY present in the runner environment: a local
//     run, or a CI run where no WIF trio is configured (ADR 0092).
//  3. Neither — an error naming the variables, before any gateway work.
//
// A partially configured WIF trio is an error rather than a silent fall
// through to a static key, so a typo in one variable cannot switch the run
// onto a different credential.
func resolveOpenAICredential(ctx context.Context, getenv func(string) string, fromConfig config.OpenAIWIFConfig) (openAICredential, error) {
	audience := strings.TrimSpace(getenv(openAIAudienceEnv))
	identityProviderID := strings.TrimSpace(getenv(openAIIdentityProviderIDEnv))
	serviceAccountID := strings.TrimSpace(getenv(openAIServiceAccountIDEnv))
	idSource := "variables"

	// The runner variables win when any of them is set; otherwise the
	// committed inference.openai block supplies the trio. The two sources
	// are never merged: a complete trio comes from one place, so a
	// partially set source is an error rather than a silent fallback.
	fromConfig = fromConfig.Trimmed()
	// A committed block applies where an exchange is possible (a GitHub
	// OIDC endpoint, i.e. in CI) or where nothing else is available: a
	// static key never overrides a usable WIF block, but does win when
	// the block isn't usable here — a developer's OPENAI_API_KEY on a
	// laptop, or a CI run with no committed WIF config, is not blocked
	// by a config.yaml block that can't be exchanged in this run.
	configApplies := !fromConfig.IsZero() && (getenv("ACTIONS_ID_TOKEN_REQUEST_URL") != "" || strings.TrimSpace(getenv(openAIStaticKeyEnv)) == "")
	configIgnored := !fromConfig.IsZero() && !configApplies
	if audience == "" && identityProviderID == "" && serviceAccountID == "" && configApplies {
		if missing := fromConfig.Missing(); len(missing) > 0 {
			return openAICredential{}, fmt.Errorf("inference.openai in config.yaml is partially configured: missing %s", strings.Join(missing, ", "))
		}
		audience, identityProviderID, serviceAccountID = strings.TrimSpace(fromConfig.Audience), strings.TrimSpace(fromConfig.IdentityProviderID), strings.TrimSpace(fromConfig.ServiceAccountID)
		idSource = "config.yaml"
	}

	if audience != "" || identityProviderID != "" || serviceAccountID != "" {
		var missing []string
		for _, kv := range []struct{ k, v string }{
			{openAIAudienceEnv, audience},
			{openAIIdentityProviderIDEnv, identityProviderID},
			{openAIServiceAccountIDEnv, serviceAccountID},
		} {
			if kv.v == "" {
				missing = append(missing, kv.k)
			}
		}
		if len(missing) > 0 {
			return openAICredential{}, fmt.Errorf("OpenAI WIF is partially configured: missing %s", strings.Join(missing, ", "))
		}
		oidcURL := getenv("ACTIONS_ID_TOKEN_REQUEST_URL")
		oidcToken := getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
		if oidcURL == "" || oidcToken == "" {
			return openAICredential{}, fmt.Errorf("OpenAI WIF is configured but the job has no GitHub OIDC endpoint (ACTIONS_ID_TOKEN_REQUEST_URL/ACTIONS_ID_TOKEN_REQUEST_TOKEN unset): the exchange is GitHub Actions only — grant the workflow `permissions: id-token: write`; on GitLab CI or a local run use OPENAI_API_KEY instead")
		}
		tok, err := openAIExchange(ctx, openaiwif.Config{
			Audience:           audience,
			IdentityProviderID: identityProviderID,
			ServiceAccountID:   serviceAccountID,
			OIDCRequestURL:     oidcURL,
			OIDCRequestToken:   oidcToken,
		})
		if err != nil {
			return openAICredential{}, fmt.Errorf("OpenAI WIF exchange failed: %w", err)
		}
		warning, err := checkOpenAIScope(tok.Scope)
		if err != nil {
			return openAICredential{}, fmt.Errorf("OpenAI WIF token refused: %w", err)
		}
		scope := tok.Scope
		if scope == "" {
			scope = "(not narrowed)"
		}
		cred := openAICredential{
			value:     tok.Value,
			expiresAt: tok.ExpiresAt,
			source:    "wif",
			detail: fmt.Sprintf("WIF: identity provider %s, service account %s, audience %s (from %s), expires in %s, scope %s",
				identityProviderID, serviceAccountID, audience, idSource, time.Until(tok.ExpiresAt).Round(time.Second), scope),
		}
		if warning != "" {
			cred.warnings = append(cred.warnings, warning)
		}
		return cred, nil
	}

	if key := strings.TrimSpace(getenv(openAIStaticKeyEnv)); key != "" {
		detail := openAIStaticKeyEnv + " from the runner environment"
		if configIgnored {
			detail += " (inference.openai in config.yaml not used: no GitHub OIDC endpoint here)"
		}
		return openAICredential{
			value:  key,
			source: "static",
			detail: detail,
		}, nil
	}

	return openAICredential{}, fmt.Errorf("no OpenAI credential: set %s, %s and %s (or inference.openai in config.yaml) for Workload Identity Federation (the job needs `permissions: id-token: write`), or set %s in the runner environment for a local run, a masked GitLab CI/CD variable, or the %s GitHub repository secret",
		openAIAudienceEnv, openAIIdentityProviderIDEnv, openAIServiceAccountIDEnv, openAIStaticKeyEnv, openAIRepoSecretName)
}

// runScopedProviderName derives the provider instance name for this run
// from the harness provider name and the sandbox name's hash suffix, e.g.
// "openai-3f9c2a7b1d0e". Two concurrent runs on one gateway therefore never
// share (or overwrite) a provider instance.
func runScopedProviderName(base, sandboxName string) string {
	const suffixLen = 12
	suffix := sandboxName
	if i := strings.LastIndex(sandboxName, "-"); i >= 0 {
		suffix = sandboxName[i+1:]
	}
	if len(suffix) > suffixLen {
		suffix = suffix[:suffixLen]
	}
	return base + "-" + suffix
}

// applyRunScopedProviderNames substitutes run-scoped instance names into
// the list of providers the sandbox attaches, keeping order.
func applyRunScopedProviderNames(names []string, scoped map[string]string) []string {
	if len(scoped) == 0 {
		return names
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		if s, ok := scoped[n]; ok {
			out = append(out, s)
			continue
		}
		out = append(out, n)
	}
	return out
}

// dropSkippedProviders removes the harness provider names the run decided
// not to materialize (see runtime.NeedsOpenAIProvider) from the list the
// sandbox is created with. applyRunScopedProviderNames only substitutes
// names it created an instance for, so without this a skipped entry would
// still be attached to the sandbox under its bare harness name.
func dropSkippedProviders(names []string, skipped map[string]struct{}) []string {
	if len(skipped) == 0 {
		return names
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		if _, ok := skipped[n]; ok {
			continue
		}
		out = append(out, n)
	}
	return out
}

// ensureEmbeddedProfile imports a provider profile from the scaffold
// embedded in this binary — fullsend-openai's for the run-scoped OpenAI
// provider, and (since #7268) every other builtin provider's reserved
// profile id (isReservedProfileID) — so a bare provider name resolves
// end to end with no openshell.profiles entry in the harness. The profile
// is not layered into .fullsend/profiles at run time — importing that
// directory wholesale would replace the canonical profiles the fleet
// resolves from fullsend-ai/agents — and a repository install ships only a
// .gitkeep, so the runner brings its own, version-matched copy.
// ImportProfileVerified drops the content cache, re-sends, and confirms the
// gateway lists it, so a hash match against a recreated (empty) gateway
// cannot skip the import.
func ensureEmbeddedProfile(ctx context.Context, profileID string, printer *ui.Printer) error {
	data, err := scaffold.FullsendRepoFile("profiles/" + profileID + ".yaml")
	if err != nil {
		return fmt.Errorf("provider profile %q is not shipped by this fullsend build: %w", profileID, err)
	}
	// On a GitHub server other than github.com, the GitHub profiles also
	// name that server (bindGitHubForgeHost); others are unchanged.
	data, err = bindGitHubForgeHostBytes(data, os.Getenv)
	if err != nil {
		return fmt.Errorf("adding the GitHub server to provider profile %q: %w", profileID, err)
	}
	return importProfileBytes(ctx, profileID, data, printer)
}

// importProfileBytes imports a provider profile whose bytes the runner holds
// in memory — an embedded scaffold file (ensureEmbeddedProfile) or one
// rendered per run (ensureGatewayProfile, whose host is configured, not
// fixed) — under profileID, and confirms the gateway lists it.
func importProfileBytes(ctx context.Context, profileID string, data []byte, printer *ui.Printer) error {
	tmp, err := os.CreateTemp("", profileID+"-*.yaml")
	if err != nil {
		return fmt.Errorf("writing provider profile %q: %w", profileID, err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("writing provider profile %q: %w", profileID, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("writing provider profile %q: %w", profileID, err)
	}
	start := time.Now()
	printer.StepStart("Importing provider profile: " + profileID)
	// ImportProfileVerified drops the content cache, imports, and confirms
	// the gateway lists the profile (retrying once). The cache says whether
	// these bytes were sent once, not what the gateway holds now; skipping
	// the send would leave the provider create below failing with
	// "unsupported provider type or profile".
	if err := sandbox.ImportProfileVerified(ctx, profileID, tmp.Name()); err != nil {
		printer.StepFail("Failed to import provider profile " + profileID)
		return fmt.Errorf("importing provider profile %q: %w", profileID, err)
	}
	printer.StepDone(fmt.Sprintf("Provider profile ready: %s (%.1fs)", profileID, time.Since(start).Seconds()))
	return nil
}

// openAICredentialKeys returns the credential keys the run-scoped provider
// carries. The profile declares exactly one, OPENAI_API_KEY, and that is all
// a definition may ask for: the token is never copied under another name
// (a definition naming LD_PRELOAD or PATH as a credential key would
// otherwise put it into the openshell child environment under that name).
// Extra keys in the definition are reported and ignored.
func openAICredentialKeys(pd harness.ProviderDef) ([]string, []string) {
	var ignored []string
	for k := range pd.Credentials {
		if k != openAIDefaultCredentialKey {
			ignored = append(ignored, k)
		}
	}
	sort.Strings(ignored)
	return []string{openAIDefaultCredentialKey}, ignored
}

// ensureOpenAIProvider resolves the credential, registers it for redaction,
// and creates the run-scoped provider instance for a fullsend-openai
// harness provider. It returns the instance name the sandbox must attach
// and the credential keys it carries (for cleanupRunScopedProvider).
//
// The credential value is the same for every key the definition declares
// (normally just OPENAI_API_KEY); literal or ${VAR} values in the
// definition are ignored on purpose — the value is supplied in process.
// openAIAPIHost is the only host the fullsend-openai profile lets the token
// reach; the egress preflight below checks the sandbox policy for it.
const openAIAPIHost = "api.openai.com"

// policyEndpointRule is the subset of a sandbox policy endpoint the egress
// preflight reads. Unknown fields are ignored.
type policyEndpointRule struct {
	Host                        string `yaml:"host"`
	Port                        int    `yaml:"port"`
	Ports                       []int  `yaml:"ports"`
	Protocol                    string `yaml:"protocol"`
	TLS                         string `yaml:"tls"`
	AllowUninspectedCredentials bool   `yaml:"allow_uninspected_credentials"`
}

type policyNetworkRule struct {
	Endpoints []policyEndpointRule `yaml:"endpoints"`
}

// uninspectedEndpointRules returns, sorted, the names of the network_policies
// rules in a sandbox policy that admit host:port over a route the OpenShell
// proxy cannot inspect: no `protocol` (an L4 tunnel) or `tls: skip`, and no
// `allow_uninspected_credentials` opt-in. Since OpenShell 0.0.110 the proxy
// refuses to carry a provider credential over such a route — the sandbox
// only ever sees "credentialed endpoint requires L7 inspection; raw tunnel
// is not explicitly allowed" and the agent sees connection errors — and
// the base sandbox image's default policy ships exactly that shape for
// api.openai.com in its `codex` rule (verified on 0.0.115).
func uninspectedEndpointRules(policy []byte, host string, port int) ([]string, error) {
	var doc struct {
		NetworkPolicies map[string]policyNetworkRule `yaml:"network_policies"`
	}
	if err := yaml.Unmarshal(policy, &doc); err != nil {
		return nil, fmt.Errorf("parsing sandbox policy: %w", err)
	}
	var rules []string
	for name, rule := range doc.NetworkPolicies {
		for _, ep := range rule.Endpoints {
			if !policyHostMatches(ep.Host, host) || !policyPortMatches(ep, port) {
				continue
			}
			// No protocol or `protocol: tcp` is an L4 tunnel; `tls: skip`
			// disables termination. `allow_uninspected_credentials` only
			// stops OpenShell from refusing such a route — the credential is
			// still not injected on it, so it is no better for this run.
			proto := strings.ToLower(strings.TrimSpace(ep.Protocol))
			uninspected := proto == "" || proto == "tcp" || strings.EqualFold(strings.TrimSpace(ep.TLS), "skip")
			if uninspected {
				rules = append(rules, name)
				break
			}
		}
	}
	sort.Strings(rules)
	return rules, nil
}

func policyPortMatches(ep policyEndpointRule, port int) bool {
	if ep.Port == port {
		return true
	}
	if ep.Port == 0 && len(ep.Ports) == 0 {
		return true // no port: the rule covers every port on the host
	}
	for _, p := range ep.Ports {
		if p == port {
			return true
		}
	}
	return false
}

// policyHostMatches applies OpenShell's host selector semantics: exact,
// case-insensitive match, `*` for exactly one DNS label, `**` for one or
// more labels.
func policyHostMatches(pattern, host string) bool {
	pattern, host = strings.ToLower(strings.TrimSpace(pattern)), strings.ToLower(host)
	if !strings.Contains(pattern, "*") {
		return pattern == host
	}
	var b strings.Builder
	b.WriteString("^")
	for i, label := range strings.Split(pattern, ".") {
		if i > 0 {
			b.WriteString(`\.`)
		}
		switch label {
		case "**":
			b.WriteString(`[^.]+(?:\.[^.]+)*`)
		case "*":
			b.WriteString(`[^.]+`)
		default:
			b.WriteString(strings.ReplaceAll(regexp.QuoteMeta(label), `\*`, `[^.]*`))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	return err == nil && re.MatchString(host)
}

// checkOpenAIEgressInspected fails the run before the agent starts when the
// sandbox's effective policy would make the OpenAI credential undeliverable
// (see uninspectedEndpointRules), or when that policy cannot be read or
// parsed: the run would only fail later, at pi's first request, with far
// less to go on.
func checkOpenAIEgressInspected(ctx context.Context, sandboxName string) error {
	return checkEgressInspected(ctx, sandboxName, openAIAPIHost, "OpenAI",
		"The sandbox image's default policy carries such a rule (`codex`): give the harness a `policy:` (the fleet uses policies/base.yaml) or make that endpoint `protocol: rest`")
}

// checkEgressInspected is the host-generic form of checkOpenAIEgressInspected:
// it fails when the sandbox's effective policy admits host:443 over a route
// the OpenShell proxy cannot inspect (uninspectedEndpointRules), or when the
// policy cannot be read or parsed. label names the credential in errors;
// hint, when set, ends the error with the remedy.
func checkEgressInspected(ctx context.Context, sandboxName, host, label, hint string) error {
	policy, err := sandbox.EffectivePolicy(ctx, sandboxName)
	if err != nil {
		return fmt.Errorf("checking the sandbox policy for uninspected %s routes: %w", label, err)
	}
	rules, err := uninspectedEndpointRules(policy, host, 443)
	if err != nil {
		return fmt.Errorf("checking the sandbox policy for uninspected %s routes: %w", label, err)
	}
	if len(rules) == 0 {
		return nil
	}
	msg := fmt.Sprintf("sandbox policy rule %s allows %s:443 without L7 inspection (no `protocol`, `protocol: tcp`, or `tls: skip`); OpenShell 0.0.110+ will not inject the %s credential over an uninspected route, so the agent would only see connection errors",
		strings.Join(rules, ", "), host, label)
	if hint != "" {
		msg += ". " + hint
	}
	return errors.New(msg)
}

// openAICredentialError marks an ensureOpenAIProvider failure to resolve
// the credential itself, before anything was created on the gateway. The
// runner tolerates it when only a persona's own frontmatter wanted the
// provider (#7981).
type openAICredentialError struct{ error }

func (e openAICredentialError) Unwrap() error { return e.error }

// ensureOpenAIProvider creates the run-scoped provider for one
// fullsend-openai definition. backend is the runtime the run selected: when
// it implements runtime.OpenAICredentialSeeder with a non-empty seed, the
// handle carries that runtime's seed fragment and credential file so a
// refresh can hand the new placeholder to the running agent. A backend
// without one (Claude Code, or a seeder still stubbed out) leaves both
// empty and sandboxReady() stays false, so a refresh only updates the
// provider. ciCreds selects the static-key notice: on GitLab it is the
// CI/CD-variable credential line, elsewhere the WIF recommendation.
func ensureOpenAIProvider(ctx context.Context, pd harness.ProviderDef, sandboxName string, ids config.OpenAIWIFConfig, backend runtime.Backend, ciCreds ciVariableCredentialPolicy, printer *ui.Printer) (openAIProviderHandle, error) {
	name := runScopedProviderName(pd.Name, sandboxName)
	printer.StepStart("Resolving OpenAI credential for provider: " + pd.Name)
	cred, err := resolveOpenAICredential(ctx, os.Getenv, ids)
	if err != nil {
		printer.StepFail("OpenAI credential unavailable for provider " + pd.Name)
		return openAIProviderHandle{}, openAICredentialError{fmt.Errorf("provider %q: %w", pd.Name, err)}
	}
	// Two redaction layers: the exact value in the process-wide redactor
	// (the token is opaque — no prefix pattern can be trusted; this is the
	// authoritative control), and the Actions log mask, which is
	// best-effort defence in depth (GitHub masks the value per line and
	// can miss transformed occurrences).
	if !security.RegisterRuntimeSecret(cred.value) {
		return openAIProviderHandle{}, fmt.Errorf("provider %q: the resolved credential is too short to redact reliably; refusing to use it", pd.Name)
	}
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		fmt.Fprintf(os.Stderr, "::add-mask::%s\n", cred.value)
	}
	printer.StepDone("OpenAI credential ready (" + cred.detail + ")")
	for _, w := range cred.warnings {
		printer.StepWarn(w)
	}
	if len(pd.Config) > 0 {
		keys := make([]string, 0, len(pd.Config))
		for k := range pd.Config {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		printer.StepWarn(fmt.Sprintf("provider %q: config keys %s are ignored — the run-scoped OpenAI provider carries only the credential", pd.Name, strings.Join(keys, ", ")))
	}
	if cred.source == "static" {
		if ciCreds.gitLab() {
			// The WIF variables below are GitHub Actions only.
			if ciCreds.reports() && fromCIVariable(openAIStaticKeyEnv, os.Getenv) {
				reportCIVariableLine(ciCreds, ciVariableCredentialLine(pd.Name, pd.Type, openAIDefaultCredentialKey, openAIStaticKeyEnv, os.Getenv), printer)
			}
		} else if os.Getenv("GITHUB_ACTIONS") == "true" || os.Getenv("CI") != "" {
			printer.StepWarn("OpenAI credential is a static OPENAI_API_KEY in CI; prefer Workload Identity Federation (FULLSEND_OPENAI_AUDIENCE, FULLSEND_OPENAI_IDENTITY_PROVIDER_ID, FULLSEND_OPENAI_SERVICE_ACCOUNT_ID) so no long-lived key is stored")
		}
		cred.expiresAt = time.Now().Add(openAIStaticKeyLifetime)
	}

	keys, ignoredKeys := openAICredentialKeys(pd)
	if len(ignoredKeys) > 0 {
		printer.StepWarn(fmt.Sprintf("Provider %q declares credential keys %s; only %s is used", pd.Name, strings.Join(ignoredKeys, ", "), openAIDefaultCredentialKey))
	}
	creds := make(map[string]string, len(keys))
	for _, k := range keys {
		creds[k] = cred.value
	}

	start := time.Now()
	printer.StepStart("Ensuring run-scoped provider: " + name)
	// OpenShell requires a declared credential's value on create and takes
	// an expiry only on update, so the value is stored first and its expiry
	// in the very next call.
	if err := sandbox.EnsureProviderLiteral(ctx, name, pd.Type, creds); err != nil {
		printer.StepFail("Failed to create run-scoped provider " + name)
		return openAIProviderHandle{}, fmt.Errorf("ensuring provider %q: %w", name, err)
	}
	if err := sandbox.UpdateProviderLiteralWithExpiry(ctx, name, creds, cred.expiresAt); err != nil {
		// The caller only registers the deferred delete once this function
		// succeeds, so remove the instance here; if that fails too, expire
		// the credential now (OpenShell refuses an empty value for a declared
		// credential, so it cannot be blanked).
		printer.StepFail("Failed to store the credential on " + name)
		if delErr := sandbox.DeleteProvider(name); delErr != nil && !errors.Is(delErr, sandbox.ErrProviderNotFound) {
			var expireErr error
			for _, k := range keys {
				if expireErr = sandbox.SetProviderCredentialExpiry(context.Background(), name, k, time.Now()); expireErr != nil {
					break
				}
			}
			if expireErr != nil {
				printer.StepWarn(fmt.Sprintf("Run-scoped provider %s could be neither deleted (%v) nor expired (%v); remove it with `openshell provider delete %s`", name, delErr, expireErr, name))
			} else {
				printer.StepWarn(fmt.Sprintf("Run-scoped provider %s could not be deleted (%v); its credential was expired", name, delErr))
			}
		}
		return openAIProviderHandle{}, fmt.Errorf("storing credential on provider %q: %w", name, err)
	}
	printer.StepDone(fmt.Sprintf("Provider ready: %s (%s, expires in %s, %.1fs)", name, cred.source, time.Until(cred.expiresAt).Round(time.Minute), time.Since(start).Seconds()))
	authSeed, authFile := openAICredentialFiles(backend)
	return openAIProviderHandle{
		sandbox:    sandboxName,
		authSeed:   authSeed,
		ids:        ids,
		sandboxUp:  &atomic.Bool{},
		refreshMu:  &sync.Mutex{},
		authFile:   authFile,
		unrecorded: &seedGenerations{},
		name:       name, keys: keys, source: cred.source, expiresAt: cred.expiresAt}, nil
}

// openAICredentialFiles returns the seed fragment and credential file for
// the selected backend, or two empty strings when it has no OpenAI seeder
// (or its seeder is still a stub). Both are empty together: a file with no
// fragment to write it would only make a refresh verify a file nothing
// seeds.
func openAICredentialFiles(backend runtime.Backend) (seed, file string) {
	rs := runtime.OpenAIRouteSeed(backend.Runtime)
	if rs.IsZero() {
		return "", ""
	}
	return rs.Seed, rs.File
}

// openAIRefreshDelay is how long to wait before the next refresh of a
// credential that expires at expiresAt: the margin and a jitter before
// expiry, never less than the minimum delay.
func openAIRefreshDelay(expiresAt, now time.Time, jitter time.Duration) time.Duration {
	remaining := expiresAt.Sub(now)
	lead := openAIRefreshMargin
	if half := remaining / 2; lead > half {
		lead = half
	}
	d := remaining - lead - jitter
	if d < openAIRefreshMinDelay {
		return openAIRefreshMinDelay
	}
	return d
}

// errOpenAISourceChanged and errOpenAIUnredactable are refresh failures a
// retry cannot fix: the credential source is fixed for the run, and a token
// too short to redact stays refused however often it is re-exchanged. Both
// happen before the provider is updated. runOpenAIRefresh stops on them
// (isPermanentOpenAIRefreshError).
var (
	errOpenAISourceChanged = errors.New("credential source changed")
	errOpenAIUnredactable  = errors.New("refreshed credential is too short to redact reliably; refusing to use it")
)

// isPermanentOpenAIRefreshError reports whether err is a refresh failure
// that cannot succeed on retry.
func isPermanentOpenAIRefreshError(err error) bool {
	return errors.Is(err, errOpenAISourceChanged) || errors.Is(err, errOpenAIUnredactable)
}

// openAIRefreshRoundWait is the wait before the next round after
// failedRounds exhausted rounds, with the held expiry at expiresAt and the
// wall clock at now. While the expiry is still ahead the wait is clamped so
// it never passes the expiry: the credential is renewed at the latest as it
// lapses, rather than a doubled delay sleeping well beyond it. Once the
// expiry has passed the gateway already fails closed, so the delay doubles
// as usual (openAIRefreshRoundDelay).
func openAIRefreshRoundWait(failedRounds int, expiresAt, now time.Time) time.Duration {
	wait := openAIRefreshRoundDelay(failedRounds)
	if remaining := expiresAt.Sub(now); remaining > 0 && wait > remaining {
		wait = remaining
	}
	return wait
}

// openAIRefreshRoundDelay is the wait after failedRounds (1 or more)
// consecutive exhausted rounds of retries: openAIRefreshMinDelay, doubled
// per further failed round, never more than openAIRefreshMaxRoundDelay.
func openAIRefreshRoundDelay(failedRounds int) time.Duration {
	d := openAIRefreshMinDelay
	for i := 1; i < failedRounds && d < openAIRefreshMaxRoundDelay; i++ {
		d *= 2
	}
	return min(d, openAIRefreshMaxRoundDelay)
}

// refreshOpenAIProvider renews one run-scoped provider — a WIF credential is
// re-exchanged from a fresh GitHub assertion and hot-updated into the
// provider, a static key has its provider expiry pushed out — and, once the
// sandbox is up, hands the resulting placeholder to the running agent
// through the credential file its backend named. It returns the new expiry
// and the placeholder the agent now holds.
func refreshOpenAIProvider(ctx context.Context, h openAIProviderHandle, placeholder string, budget time.Duration, printer *ui.Printer) (time.Time, string, error) {
	// A sandbox replacement waits for this refresh to finish, and a refresh
	// that starts during one waits for the new sandbox.
	defer lockRefresh(h.refreshMu)()
	// The exchange and the provider update are bounded by what is left of
	// the credential being renewed; the re-seed is not, because it waits
	// for the sandbox to observe the new generation (~20 s measured, up to
	// openAIPlaceholderSettle) and that wait must not be cut short by a
	// token that is about to expire.
	updateCtx, cancelUpdate := context.WithTimeout(ctx, budget)
	defer cancelUpdate()
	reseed := h.sandboxReady()
	if reseed && placeholder == "" {
		// Learn what the agent holds before rotating: after the update the sandbox
		// may already hand out the new placeholder, and the settle wait
		// needs the old one to recognise the change. Any update — a new
		// value or only a new expiry — is a new generation on OpenShell
		// 0.0.115, and the generation the agent holds keeps the expiry it was
		// built with, so both paths must re-seed.
		p, err := baselineOpenAIPlaceholder(updateCtx, h.sandbox)
		if err != nil {
			return time.Time{}, "", fmt.Errorf("reading the placeholder the agent holds before rotating: %w", err)
		}
		placeholder = p
	}
	var expiresAt time.Time
	if h.source == "wif" {
		cred, err := resolveOpenAICredential(updateCtx, os.Getenv, h.ids)
		if err != nil {
			return time.Time{}, placeholder, err
		}
		if cred.source != "wif" {
			return time.Time{}, placeholder, fmt.Errorf("%w to %s during the run", errOpenAISourceChanged, cred.source)
		}
		if !security.RegisterRuntimeSecret(cred.value) {
			return time.Time{}, placeholder, errOpenAIUnredactable
		}
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			fmt.Fprintf(os.Stderr, "::add-mask::%s\n", cred.value)
		}
		creds := make(map[string]string, len(h.keys))
		for _, k := range h.keys {
			creds[k] = cred.value
		}
		// One update carries the value and its expiry, so the new token
		// never sits behind the old expiry between two calls.
		if err := sandbox.UpdateProviderLiteralWithExpiry(updateCtx, h.name, creds, cred.expiresAt); err != nil {
			return time.Time{}, placeholder, err
		}
		expiresAt = cred.expiresAt
	} else {
		expiresAt = time.Now().Add(openAIStaticKeyLifetime)
		for _, k := range h.keys {
			if err := sandbox.SetProviderCredentialExpiry(updateCtx, h.name, k, expiresAt); err != nil {
				return time.Time{}, placeholder, err
			}
		}
	}
	if !reseed {
		// The agent has not started, or the selected backend has no
		// credential file to seed: a backend that does seeds at launch from
		// whatever placeholder the sandbox carries then.
		return expiresAt, placeholder, nil
	}
	// The running agent keeps the placeholder it launched with, and on
	// OpenShell 0.0.115 that placeholder stays pinned to the old generation,
	// so hand the new one over through the file it re-reads per request.
	settleCtx, cancelSettle := context.WithTimeout(ctx, handOffTimeout())
	defer cancelSettle()
	seeded, err := reseedOpenAIAuth(settleCtx, h, placeholder, printer)
	if err != nil {
		return time.Time{}, placeholder, fmt.Errorf("the provider holds the new credential but the running agent was not re-seeded: %w", err)
	}
	return expiresAt, seeded, nil
}

// runOpenAIRefresh keeps a run-scoped provider's credential valid for the
// life of the run. Each cycle waits until shortly before the current
// expiry, then refreshes with bounded retries. When a round of retries is
// exhausted it says so and tries again after openAIRefreshRoundWait — the
// minimum delay, doubling per consecutive failed round up to a cap (and,
// while the held expiry is still ahead, never past it), and back to the
// minimum after a success — until a refresh succeeds: the
// provider's recorded expiry makes the gateway fail closed at that instant,
// so a persistent failure fails the run visibly instead of silently
// outliving its credential. A failure no retry can fix
// (isPermanentOpenAIRefreshError), a generation that never reached the
// sandbox, or too many unrecorded ones stop the refresher at once through
// failOpenAIClosed. Otherwise it runs until ctx is cancelled.
//
// The gateway enforces the expiry on the wall clock, so the expiry is held
// without its monotonic reading and every comparison against it counts time
// the host spent asleep (#7748).
func runOpenAIRefresh(ctx context.Context, h openAIProviderHandle, printer *ui.Printer) {
	expiresAt := h.expiresAt.Round(0)
	// placeholder is the generation the runtime's credential file currently
	// names; learned from the sandbox before the first refresh, then
	// tracked per re-seed.
	placeholder := ""
	for {
		jitter := time.Duration(0)
		if openAIRefreshJitter > 0 {
			jitter = time.Duration(randutil.Int64N(int64(openAIRefreshJitter)))
		}
		now := wallNowFn()
		delay := openAIRefreshDelay(expiresAt, now, jitter)
		if !waitWallClock(ctx, delay, now.Add(delay)) {
			return
		}

		var next time.Time
		// failedRounds counts consecutive exhausted rounds; it starts at zero
		// each cycle, so a success resets the backoff.
		failedRounds := 0
		for {
			var err error
			for attempt := 0; attempt < openAIRefreshRetries; attempt++ {
				if attempt > 0 {
					select {
					case <-ctx.Done():
						return
					case <-time.After(openAIRefreshBackoff):
					}
				}
				// Every failed hand-off adds the generation it saw to
				// unrecorded, and every later re-seed retires the whole set,
				// so with seeding failing on a long run the set and the
				// re-seed command would grow without limit. Dropping the
				// oldest entries is not safe: a dropped generation would no
				// longer be excluded by the settle wait (a copy the sandbox
				// still hands out could be taken for the new generation) nor
				// be named in the re-seed's retired list (a stalled seed
				// holding it may not have recorded it in the sandbox's
				// generation history, so it could write it back over a newer
				// one, fullsend#8311). So stop before a rotation that could
				// add one more and fail closed, as for an unobserved
				// generation.
				if n := h.unrecorded.len(); n >= openAIUnrecordedMax {
					failOpenAIClosed(h, expiresAt, fmt.Errorf("%d new generations were seen in the sandbox but never handed off (limit %d)", n, openAIUnrecordedMax), printer)
					return
				}
				// An attempt is bounded by what is left of the credential it is
				// renewing — but an already-expired credential is exactly when a
				// refresh is needed most (a suspended laptop), so keep a floor.
				budget := expiresAt.Sub(wallNowFn())
				if budget < time.Minute {
					budget = time.Minute
				}
				next, placeholder, err = refreshOpenAIProvider(ctx, h, placeholder, budget, printer)
				if err == nil {
					break
				}
				if ctx.Err() != nil {
					return
				}
				// A new generation that was never observed in the sandbox: a
				// later rotation could take it for its own (OpenShell's
				// placeholder says nothing about the rotation it belongs to),
				// so fail closed rather than rotating again (failOpenAIClosed).
				var notObserved *generationNotObservedError
				if errors.As(err, &notObserved) {
					failOpenAIClosed(h, expiresAt, err, printer)
					return
				}
				// Retrying cannot fix these: stop. This attempt rotated
				// nothing, but an earlier one in the round may have left a
				// newer generation the agent does not hold, so fail closed
				// at the held expiry the same way.
				if isPermanentOpenAIRefreshError(err) {
					failOpenAIClosed(h, expiresAt, err, printer)
					return
				}
				printer.StepWarn(fmt.Sprintf("OpenAI credential refresh attempt %d/%d failed: %v", attempt+1, openAIRefreshRetries, err))
			}
			if err == nil {
				break
			}
			// A refresh that starts in a brief wake can burn its attempts
			// before the gateway is reachable, so do not give up: try
			// again after a backoff until one succeeds or the run ends.
			// The recorded expiry still makes the gateway fail closed, so a
			// persistent failure fails the run visibly.
			failedRounds++
			now := wallNowFn()
			wait := openAIRefreshRoundWait(failedRounds, expiresAt, now)
			printer.StepWarn(fmt.Sprintf("OpenAI credential refresh for %s failed %d attempts; retrying in %s (recorded expiry %s)", h.name, openAIRefreshRetries, wait, expiresAt.UTC().Format(time.RFC3339)))
			if !waitWallClock(ctx, wait, now.Add(wait)) {
				return
			}
		}
		expiresAt = next.Round(0)
		printer.StepDone(fmt.Sprintf("OpenAI credential refreshed for %s (%s, next expiry in %s)", h.name, h.source, expiresAt.Sub(wallNowFn()).Round(time.Minute)))
	}
}

// startOpenAIRefreshers launches one refresh goroutine per handle, mirroring
// the launch in the run-scoped provider creation loop in runAgent. It
// returns one stop-and-wait func per handle, in the same order as handles,
// for the caller to register via `defer` directly (defer is lexically
// scoped, so this helper cannot register the cleanup itself) and to reuse
// when a stage needs to pause and later resume refreshers around a token
// remint's os.Setenv/os.Unsetenv calls — see the pre-script remint call site
// in runAgent, which pauses refreshers around maybeRemintAgentTokenForStage
// and preRestore, then restarts them with this helper so the credential
// keeps refreshing for the sandbox stage that follows.
func startOpenAIRefreshers(handles []openAIProviderHandle, printer *ui.Printer) []func() {
	stops := make([]func(), 0, len(handles))
	for _, handle := range handles {
		refreshCtx, stopRefresh := context.WithCancel(context.Background())
		var refreshWg sync.WaitGroup
		refreshWg.Add(1)
		go func(handle openAIProviderHandle) {
			defer refreshWg.Done()
			runOpenAIRefresh(refreshCtx, handle, printer)
		}(handle)
		stops = append(stops, func() {
			stopRefresh()
			refreshWg.Wait()
		})
	}
	return stops
}

// cleanupRunScopedProvider removes a run-scoped provider at the end of the
// run. OpenShell refuses to delete a provider that a sandbox still
// references (FAILED_PRECONDITION), which is exactly the --keep-sandbox
// case, so when the delete fails the credential is expired in place
// instead: the gateway then fails placeholder resolution closed for the
// kept sandbox while the record stays deletable later. Uses a background
// context because the run's context is usually cancelled by the time the
// deferred cleanup runs.
func cleanupRunScopedProvider(name string, keys []string, sandboxKept bool, printer *ui.Printer) {
	delErr := sandbox.DeleteProvider(name)
	// The sandbox delete that ran just before this can still hold the
	// reference for a few seconds; when the sandbox is gone for good, wait
	// it out instead of leaving an expired record behind.
	for attempt := 0; delErr != nil && !sandboxKept && attempt < openAIDeleteRetries && strings.Contains(delErr.Error(), "attached to sandbox"); attempt++ {
		if attempt == 0 {
			printer.StepInfo("Waiting for the gateway to release the deleted sandbox's provider reference")
		}
		time.Sleep(openAIDeleteBackoff)
		delErr = sandbox.DeleteProvider(name)
	}
	if delErr == nil {
		printer.StepDone("Run-scoped provider deleted: " + name)
		return
	}
	if errors.Is(delErr, sandbox.ErrProviderNotFound) {
		printer.StepDone("Run-scoped provider already gone: " + name)
		return
	}
	now := time.Now()
	var expireErr error
	for _, k := range keys {
		if err := sandbox.SetProviderCredentialExpiry(context.Background(), name, k, now); err != nil {
			expireErr = err
			break
		}
	}
	if expireErr != nil {
		printer.StepWarn(fmt.Sprintf("Run-scoped provider %s could not be deleted (%v) or expired in place (%v); expiry set at creation is the backstop", name, delErr, expireErr))
		return
	}
	if sandboxKept {
		printer.StepWarn(fmt.Sprintf("Run-scoped provider %s expired in place instead of deleted (the kept sandbox still references it: %v); remove it with `openshell provider delete %s` once the sandbox is gone", name, delErr, name))
		return
	}
	printer.StepWarn(fmt.Sprintf("Run-scoped provider %s expired in place instead of deleted (still reported attached after the sandbox was deleted: %v); remove it with `openshell provider delete %s`", name, delErr, name))
}

// anyConfiguredOpenAIChild reports whether a subagents entry (not just a
// persona's frontmatter) resolves to the openai provider.
func anyConfiguredOpenAIChild(children []runtime.PiChild) bool {
	for _, c := range children {
		if c.Configured {
			return true
		}
	}
	return false
}
