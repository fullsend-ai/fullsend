package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/fullsend-ai/fullsend/internal/randutil"
)

const (
	// SandboxWorkspace is the workspace directory inside the sandbox.
	SandboxWorkspace = "/sandbox/workspace" //nolint:gosec // not a credential
	// SandboxClaudeConfig is the Claude config directory inside the sandbox.
	SandboxClaudeConfig = "/sandbox/claude-config" //nolint:gosec // not a credential
	// SandboxCodexConfig is the codex config directory inside the sandbox.
	// Exported as CODEX_HOME. Outside the cloned repo tree, like
	// SandboxClaudeConfig and SandboxPiConfig, so repo contents cannot
	// pre-seed it and workspace resets do not clear it. It is not a
	// permission boundary: the agent process runs as the same user, so the
	// runner-written files under it (config.toml, hooks, the auth helper)
	// have to be checksum-guarded before every launch rather than trusted.
	// codex refuses to start when CODEX_HOME does not exist; the sandbox
	// image creates it (images/sandbox/Containerfile).
	SandboxCodexConfig = "/sandbox/codex-config" //nolint:gosec // not a credential
	// SandboxPiConfig is the pi config directory inside the sandbox.
	// Exported as PI_CODING_AGENT_DIR. Outside the cloned repo tree, like
	// SandboxClaudeConfig, so repo contents cannot pre-seed it and workspace
	// resets do not clear it. It is not a permission boundary: the agent
	// process runs as the same user, and pi loads extensions from
	// <dir>/extensions/, so Bootstrap must pass --no-extensions plus the
	// runner-supplied adapter explicitly.
	SandboxPiConfig = "/sandbox/pi-config" //nolint:gosec // not a credential
	// SandboxPiExtensionsDir holds runner-vetted pi extensions baked into the
	// sandbox image (images/sandbox/Containerfile), root-owned and outside
	// PI_CODING_AGENT_DIR so pi never auto-loads them; PiRuntime.Run passes
	// each one explicitly with -e.
	SandboxPiExtensionsDir = "/usr/local/share/pi-extensions"
	// SandboxOpenCodeConfig is the OpenCode config directory inside the
	// sandbox. Exported as OPENCODE_CONFIG_DIR (OpenCodeRuntime.EnvExports).
	// Outside the cloned repo tree, like SandboxClaudeConfig and
	// SandboxPiConfig, so the target repo cannot pre-seed it and a workspace
	// reset does not clear it. Unlike pi's config dir, OpenCode takes an
	// explicit env pointer to it, so the agent-writable workspace .opencode/
	// is never on the config search path. Path convention pinned by #515
	// (the hook plugin adapter lives under this dir at plugins/, integrity-
	// gated before .env is sourced, mirroring pi's piHooksGuard).
	SandboxOpenCodeConfig = "/sandbox/opencode-config" //nolint:gosec // not a credential
	// SandboxJiraDir holds SandboxJiraTokenFile. Outside the cloned repo
	// tree, so the target repo cannot pre-seed it and a workspace reset does
	// not clear it.
	SandboxJiraDir = "/sandbox/fullsend-jira" //nolint:gosec // not a credential
	// SandboxJiraTokenFile holds the current JIRA_TOKEN placeholder when the
	// runner mints the sandbox's Jira access token (the fullsend-jira
	// provider with OAuth 2.0 client credentials, fullsend#9220). The runner
	// rewrites it after every refresh, because a running process keeps the
	// placeholder it started with and OpenShell resolves that one to the
	// old, expired token (ADR 0092). Jira skills read the token from this
	// file per call and fall back to $JIRA_TOKEN when it is absent. It holds
	// only the placeholder, never the token.
	SandboxJiraTokenFile = SandboxJiraDir + "/token" //nolint:gosec // not a credential

	// KeepAliveCommand is the sandbox's canonical main process, started by
	// createOnce so the sandbox stays Ready between `sandbox exec` calls
	// (OpenShell 0.0.111+ makes a sandbox terminal once its main process
	// exits). It runs as the sandbox user, so anything that sweeps the
	// sandbox user's processes (runtime.killStrayProcesses) must spare
	// exactly this argv — keep the two in sync through this constant.
	KeepAliveCommand = "sleep infinity"

	readyTimeout    = 120 * time.Second
	readyPoll       = 2 * time.Second
	maxReadyTimeout = 600 * time.Second
	existsTimeout   = 30 * time.Second
	transferTimeout = 5 * time.Minute
	providerTimeout = 30 * time.Second

	DefaultMaxCreateAttempts = 3
	retryInitialBackoff      = 5 * time.Second
	retryMaxBackoff          = 15 * time.Second

	// providerRetries is the number of times EnsureProvider retries on
	// transient errors caused by concurrent fullsend runs sharing a
	// gateway: "unsupported provider type or profile" (a concurrent
	// ImportProfile deleting and reimporting a changed profile) and the
	// gateway's optimistic-concurrency rejection of a provider update
	// ("provider was modified concurrently").
	providerRetries      = 3
	providerRetryBackoff = 500 * time.Millisecond
)

// readyCtxBuffer is added to the ready timeout to bound both the create
// command and the context of the readiness wait, so the last `sandbox get`
// can finish. It is a variable only so tests can shorten it.
var readyCtxBuffer = 10 * time.Second

// RetrySleepFn is the function called between retry attempts in
// CreateWithRetry. When nil (the default) the backoff is a cancellable
// timer. Override in tests to avoid real delays.
var RetrySleepFn func(time.Duration)

// ImportProfile imports a single openshell provider profile from a YAML
// file. The profile defines a provider type schema (credentials, endpoints).
//
// Idempotency is hash-based: the function computes a SHA-256 digest of the
// profile file and compares it against a cached value in a temp file keyed
// by the profile id. When the hash matches (content unchanged), the import
// is skipped entirely. This makes parallel fullsend run invocations safe —
// only the first process imports, and subsequent processes see the cache hit.
//
// Concurrency safety: the delete+reimport critical section is protected by
// a cross-process file lock (flock) keyed by profile id. This prevents the
// race where a concurrent process deletes a profile between another
// process's import and provider creation. Processes that block on the lock
// re-check the cache after acquiring it (double-check pattern) and skip
// the import if the winner already wrote the cache.
//
// When content has changed (hash mismatch or no cache), the existing profile
// is deleted and reimported. The delete is best-effort: it fails while a
// provider still references the profile, and the reimport then fails with
// "already exists" even though the gateway may still hold the old content.
// So "already exists" is only treated as success if the gateway's exported
// content matches profilePath; otherwise an error is returned. See #7973.
func ImportProfile(ctx context.Context, id, profilePath string) error {
	currentHash, err := hashProfileFile(profilePath)
	if err != nil {
		return fmt.Errorf("hashing profile %q: %w", filepath.Base(profilePath), err)
	}

	// Fast path: check cache before acquiring the lock.
	cachePath := profileFileCachePath(id)
	if cached, readErr := os.ReadFile(cachePath); readErr == nil {
		if strings.TrimSpace(string(cached)) == currentHash {
			return nil
		}
	}

	// Acquire a cross-process file lock so only one process at a time
	// performs the non-atomic delete+reimport sequence for this profile.
	lockPath := profileFileLockPath(id)
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("opening profile lock for %q: %w", id, err)
	}
	defer lockFile.Close()

	// NOTE: LOCK_EX blocks without respecting ctx cancellation. This is
	// acceptable because the lock holder's critical section is short: just
	// a delete + reimport, each bounded by providerTimeout (30 s), so the
	// worst-case wait is ~60 s. If stricter context-awareness is ever
	// needed, switch to LOCK_NB in a poll loop that checks ctx.Done()
	// between attempts.
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("acquiring profile lock for %q: %w", id, err)
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) //nolint:errcheck

	// Double-check: the process that held the lock before us may have
	// already imported this profile and written the cache.
	if cached, readErr := os.ReadFile(cachePath); readErr == nil {
		if strings.TrimSpace(string(cached)) == currentHash {
			return nil
		}
	}

	// Best-effort delete so content changes propagate.
	delCtx, delCancel := context.WithTimeout(ctx, providerTimeout)
	exec.CommandContext(delCtx, "openshell", "provider", "profile", "delete", id).CombinedOutput() //nolint:errcheck
	delCancel()

	importCtx, importCancel := context.WithTimeout(ctx, providerTimeout)
	defer importCancel()
	cmd := exec.CommandContext(importCtx, "openshell", "provider", "profile", "import", "--file", profilePath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		outStr := strings.ToLower(string(out))
		if strings.Contains(outStr, "already exists") {
			matches, matchErr := gatewayProfileMatches(ctx, id, profilePath)
			if matchErr != nil {
				return fmt.Errorf("profile import %q reported \"already exists\", and the gateway's current content could not be verified: %w", filepath.Base(profilePath), matchErr)
			}
			if !matches {
				return fmt.Errorf("profile import %q failed: openshell reported the profile %q already exists, but its content on the gateway does not match %q; the preceding delete was likely blocked because a provider still references the profile — remove that provider (or delete the profile manually) and retry", filepath.Base(profilePath), id, filepath.Base(profilePath))
			}
			// A parallel process already applied this exact content — safe to continue.
			os.WriteFile(cachePath, []byte(currentHash), 0o600) //nolint:errcheck
			return nil
		}
		return fmt.Errorf("profile import %q failed: openshell: %w\noutput: %s", filepath.Base(profilePath), err, bytes.TrimSpace(out))
	}
	os.WriteFile(cachePath, []byte(currentHash), 0o600) //nolint:errcheck
	return nil
}

// gatewayProfileMatches reports whether the gateway's current content for
// profile id matches the local file at profilePath. It is called after a
// reimport reports "already exists" to distinguish an already-applied profile
// from a stale one left by a blocked delete (see #7973).
func gatewayProfileMatches(ctx context.Context, id, profilePath string) (bool, error) {
	local, err := os.ReadFile(profilePath)
	if err != nil {
		return false, fmt.Errorf("reading local profile %q: %w", filepath.Base(profilePath), err)
	}

	exportCtx, cancel := context.WithTimeout(ctx, providerTimeout)
	defer cancel()
	cmd := exec.CommandContext(exportCtx, "openshell", "provider", "profile", "export", id)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	exported, err := cmd.Output()
	if err != nil {
		return false, fmt.Errorf("exporting provider profile %q: %w (stderr: %s)", id, err, strings.TrimSpace(stderr.String()))
	}

	return profileContentEqual(local, exported)
}

// gatewayNonZeroDefaults lists the top-level profile fields whose default
// value in the gateway's export is not a zero value (OpenShell 0.1.2). The
// export writes them even when the local file omits them (see #8211), and
// profileContentEqual accepts them only when they hold exactly this value.
var gatewayNonZeroDefaults = map[string]any{
	"category": "other",
	"source":   "user",
	"scope":    "workspace",
}

// gatewayDefaultFalseKeys lists the boolean profile fields where `false`
// means the same as unset (plain bools in OpenShell 0.1.2). The export always
// writes some of them and omits others when false. Any other boolean is
// optional, and `false` can differ from unset: MCP `strict_tool_names` is
// enforced when unset but off when false. profileValueIsEmpty treats `false`
// as empty only for these keys.
var gatewayDefaultFalseKeys = map[string]bool{
	"inference_capable":               true,
	"required":                        true,
	"secret":                          true,
	"allow_encoded_slash":             true,
	"websocket_credential_rewrite":    true,
	"request_body_credential_rewrite": true,
	"allow_uninspected_credentials":   true,
}

// normalizeLocalBinaries rewrites, in place, the entries of the top-level
// `binaries` list in the local profile from the object form
// `{path: <string>}` to the scalar the gateway exports (OpenShell 0.1.2; see
// #8754). An entry is rewritten only when it is an object holding exactly the
// key `path` with a string value, so any other object shape still fails the
// comparison. The gateway export is canonical and is never normalized.
func normalizeLocalBinaries(doc map[string]any) {
	list, ok := doc["binaries"].([]any)
	if !ok {
		return
	}
	for i, entry := range list {
		obj, ok := entry.(map[string]any)
		if !ok || len(obj) != 1 {
			continue
		}
		if path, ok := obj["path"].(string); ok {
			list[i] = path
		}
	}
}

// profileContentEqual reports whether the gateway's export of a profile
// (exported) still carries the content of the local profile YAML document
// (local). It is driven by the local file, not by knowledge of what OpenShell
// writes: every key in local must be present in exported with the same value,
// and keys only the export has (gateway metadata and fields OpenShell filled
// in with zero-value defaults, see #8211) are ignored. Maps are compared the same way
// recursively, and lists must have the same length with matching entries.
//
// Two guards keep #7973 working without a table of OpenShell defaults. A key
// only the export has still counts as a mismatch when it holds any non-empty
// value: a non-empty list or map (e.g. `credentials` or `endpoints` the
// local file dropped, or unknown `annotations`) or a non-zero scalar (e.g. a
// dropped `inference_capable: true`, or a credential `query_param: token`
// or `auth_style`). The gateway keeps such a value when a blocked delete
// leaves the old profile in place, so it must not look like an applied edit.
// Zero values are the only export-only content tolerated, which needs no
// knowledge of what OpenShell writes. The exception is
// gatewayNonZeroDefaults, the few top-level fields the export fills in with
// a non-zero default; a new non-zero default OpenShell adds fails closed
// rather than hiding a stale value.
//
// Before comparing, local `binaries` entries written as `{path: X}` are
// rewritten to the scalar form the export uses (normalizeLocalBinaries).
//
// Unparseable input is an error, not a mismatch.
func profileContentEqual(local, exported []byte) (bool, error) {
	var localDoc map[string]any
	if err := yaml.Unmarshal(local, &localDoc); err != nil {
		return false, fmt.Errorf("parsing local profile: %w", err)
	}
	var exportedDoc map[string]any
	if err := yaml.Unmarshal(exported, &exportedDoc); err != nil {
		return false, fmt.Errorf("parsing exported profile: %w", err)
	}

	// resource_version is gateway bookkeeping; skip it even if the local
	// file happens to carry a stale copy.
	delete(localDoc, "resource_version")
	delete(exportedDoc, "resource_version")

	// The local binaries input form compares as the scalar the export writes.
	normalizeLocalBinaries(localDoc)

	// Top-level fields the export fills in with a non-zero default when the
	// local file omits them. Only the exact default value is tolerated.
	for k, def := range gatewayNonZeroDefaults {
		if _, declared := localDoc[k]; declared {
			continue
		}
		if ev, ok := exportedDoc[k]; ok && reflect.DeepEqual(ev, def) {
			delete(exportedDoc, k)
		}
	}

	return profileMapMatches(localDoc, exportedDoc), nil
}

// profileMapMatches reports whether exported holds every key of local with a
// matching value. A local key the export omits matches only when its value is
// empty (the export may leave defaults out). A key only exported has matches
// only when its value is empty (see profileValueIsEmpty).
func profileMapMatches(local, exported map[string]any) bool {
	for k, lv := range local {
		ev, ok := exported[k]
		if !ok {
			if !profileValueIsEmpty(k, lv) {
				return false
			}
			continue
		}
		if !profileValueMatches(lv, ev) {
			return false
		}
	}
	for k, ev := range exported {
		if _, ok := local[k]; ok {
			continue
		}
		if !profileValueIsEmpty(k, ev) {
			return false
		}
	}
	return true
}

// profileValueMatches compares one local value against the exported value
// for the same key. Maps and list entries are compared with
// profileMapMatches; everything else must be equal.
func profileValueMatches(local, exported any) bool {
	switch l := local.(type) {
	case map[string]any:
		e, ok := exported.(map[string]any)
		return ok && profileMapMatches(l, e)
	case []any:
		e, ok := exported.([]any)
		if !ok || len(l) != len(e) {
			return false
		}
		for i := range l {
			if !profileValueMatches(l[i], e[i]) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(local, exported)
	}
}

// profileValueIsEmpty reports whether v, the value of key, is nil, a zero
// scalar, or an empty list or map. A `false` counts as empty only for
// gatewayDefaultFalseKeys.
func profileValueIsEmpty(key string, v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case bool:
		return !x && gatewayDefaultFalseKeys[key]
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	default:
		return reflect.ValueOf(v).IsZero()
	}
}

// ProfileExists reports whether the gateway lists a provider profile with
// the given id (`openshell provider list-profiles`). ImportProfile trusts a
// local content cache, which goes stale when the gateway is recreated or
// the cache was written against another gateway; callers that must have
// the profile present check here and ForgetProfileCache before importing
// again.
func ProfileExists(ctx context.Context, id string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, providerTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "openshell", "provider", "list-profiles", "-o", "json").CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("listing provider profiles: %w (output: %s)", err, strings.TrimSpace(string(out)))
	}
	return profileListed(out, id), nil
}

// profileListed matches id against `provider list-profiles -o json` (an
// array of objects with an "id" field at OpenShell 0.0.115). Output that is
// not JSON is read as the human table, whose first column is the id.
func profileListed(out []byte, id string) bool {
	var profiles []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &profiles); err == nil {
		for _, p := range profiles {
			if p.ID == id {
				return true
			}
		}
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == id {
			return true
		}
	}
	return false
}

// EffectivePolicy returns the policy the sandbox is enforcing, as YAML, from
// `openshell policy get <name> --full` (the composed policy, including the
// gateway's provider entries). The CLI's metadata header is removed.
func EffectivePolicy(ctx context.Context, name string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, providerTimeout)
	defer cancel()
	// stdout only: the CLI prints the header and the YAML there, and a
	// stray stderr line (an update notice, a gateway warning) must not end
	// up inside the document.
	cmd := exec.CommandContext(ctx, "openshell", "policy", "get", name, "--full")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("reading the effective policy of sandbox %q: %w (stderr: %s)", name, err, strings.TrimSpace(stderr.String()))
	}
	return StripPolicyHeader(out), nil
}

// StripPolicyHeader removes the `Version:/Hash:/Status:` metadata block that
// `openshell policy get` prints before the first `---` document marker. Output
// without a marker is returned unchanged.
func StripPolicyHeader(out []byte) []byte {
	for _, marker := range []string{"\n---\n", "\n---\r\n"} {
		if i := bytes.Index(out, []byte(marker)); i >= 0 {
			return out[i+len(marker):]
		}
	}
	if bytes.HasPrefix(out, []byte("---\n")) {
		return out[4:]
	}
	return out
}

// ForgetProfileCache drops ImportProfile's content cache for a profile id so
// the next ImportProfile re-sends it.
func ForgetProfileCache(id string) {
	os.Remove(profileFileCachePath(id)) //nolint:errcheck
}

// ImportProfileVerified imports a provider profile after dropping any local
// content cache, then confirms the gateway lists it. ImportProfile trusts a
// hash in os.TempDir() and skips the send on a match; that cache can outlive
// the gateway it was written against (a per-job GitLab gateway, a restarted
// local daemon). Callers that must have the profile present — the generic
// URL-resolved import path and the OpenAI scaffold import — use this instead
// of ImportProfile alone. See #7218.
func ImportProfileVerified(ctx context.Context, id, profilePath string) error {
	ForgetProfileCache(id)
	if err := ImportProfile(ctx, id, profilePath); err != nil {
		return err
	}
	present, err := ProfileExists(ctx, id)
	if err != nil {
		return fmt.Errorf("checking provider profile %q: %w", id, err)
	}
	if present {
		return nil
	}
	ForgetProfileCache(id)
	if err := ImportProfile(ctx, id, profilePath); err != nil {
		return err
	}
	if present, err = ProfileExists(ctx, id); err != nil {
		return fmt.Errorf("checking provider profile %q: %w", id, err)
	}
	if !present {
		return fmt.Errorf("provider profile %q is not on the gateway after import", id)
	}
	return nil
}

// reservedCredentialKeys are env var names that must not be used as provider
// credential keys. Credential keys become env vars in the openshell child
// process; allowing security-sensitive names would let a URL-fetched provider
// definition influence process loading or shell behavior.
// NOTE: internal/cli's env.sandbox gate checks this list too (#3373).
var reservedCredentialKeys = map[string]bool{
	// Process loading / shell behavior
	"PATH":            true,
	"HOME":            true,
	"SHELL":           true,
	"LD_PRELOAD":      true,
	"LD_LIBRARY_PATH": true,
	"BASH_ENV":        true,
	"ENV":             true,
	// Proxy — could redirect openshell HTTP traffic
	"HTTP_PROXY":  true,
	"HTTPS_PROXY": true,
	"NO_PROXY":    true,
	"ALL_PROXY":   true,
	// Subprocess-influencing runtime vars
	"NODE_OPTIONS":   true,
	"PYTHONPATH":     true,
	"PROMPT_COMMAND": true,
	// Shell / process behavior — IFS affects word splitting, CDPATH affects cd resolution
	"IFS":    true,
	"CDPATH": true,
	// Language runtime injection — can execute arbitrary code at process start
	"JAVA_TOOL_OPTIONS": true,
	"RUBYOPT":           true,
	"PERL5OPT":          true,
	"PYTHONSTARTUP":     true,
	// Dynamic linker audit — equivalent shared-object loading impact to LD_PRELOAD
	"LD_AUDIT": true,
	// macOS dynamic linker — low risk in Linux containers but blocked defensively
	"DYLD_INSERT_LIBRARIES": true,
	// TLS trust chain — could redirect certificate validation to attacker-controlled CA
	"SSL_CERT_FILE":       true,
	"SSL_CERT_DIR":        true,
	"CURL_CA_BUNDLE":      true,
	"NODE_EXTRA_CA_CERTS": true,
	// Hostname resolution redirect
	"HOSTALIASES": true,
	// Git config — could inject hooks or redirect operations
	"GIT_CONFIG_GLOBAL": true,
	"GIT_EXEC_PATH":     true,
	"GIT_SSH_COMMAND":   true,
	"GIT_TEMPLATE_DIR":  true,
	"GIT_ASKPASS":       true,
}

// ReservedCredentialKeys returns the names reservedCredentialKeys refuses as
// provider credential keys. Production code checks membership through
// IsReservedCredentialKey; this accessor exists so tests in other packages
// (internal/cli's env.sandbox gate tests) can enumerate the live list
// instead of copying it.
//
// A name is on this list because letting harness-supplied configuration set it
// in a child process could change process loading, shell behavior, TLS trust
// or git behavior. The doors differ: a credential name reaches the host-side
// `openshell provider` environment, while harness `env.sandbox` is exported
// inside the sandbox. The exposure is the same once the name is in a child's
// environment, so every name here is blocked on both sides — internal/cli's
// env.sandbox gate checks it through IsReservedCredentialKey, so the two
// cannot drift apart (#3373). Absence from this list is not a statement that
// a name is safe — the plugin-env deny-list is deliberately broader, in the
// direction reserved_env_drift_test.go pins: every credential name is also a
// plugin-env name, not the converse. The cross-door invariant is pinned by
// TestReservedSandboxKeys_CoversReservedCredentialKeys in internal/cli.
//
// The result is a fresh sorted slice, so callers cannot edit the blocklist
// and subtests run in a stable order.
func ReservedCredentialKeys() []string {
	keys := make([]string, 0, len(reservedCredentialKeys))
	for k := range reservedCredentialKeys {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// IsReservedCredentialKey reports, case-insensitively, whether name is
// refused as a provider credential key.
func IsReservedCredentialKey(name string) bool {
	return reservedCredentialKeys[strings.ToUpper(name)]
}

// EnsureProvider creates or updates a provider on the gateway. Credential
// values may contain ${VAR} references which are expanded from the host
// environment before being passed to openshell.
//
// Credentials use the bare-key form (--credential KEY) so that secret values
// never appear on the process command line. The expanded values are injected
// into the child process environment, where openshell reads them directly.
// See https://docs.nvidia.com/openshell/latest/sandboxes/manage-providers#bare-key-form
//
// Transient errors from concurrent runs on the same gateway are retried with
// short backoff: "unsupported provider type or profile" occurs when a
// concurrent ImportProfile process temporarily removes a profile during its
// delete+reimport cycle, and "provider was modified concurrently" when two
// runs update the same provider at once (the gateway rejects the stale
// resource_version; the update is idempotent, so retrying is safe).
func EnsureProvider(ctx context.Context, name, providerType string, credentials, config map[string]string, fromURL bool) error {
	if fromURL {
		for k := range credentials {
			if IsReservedCredentialKey(k) {
				return fmt.Errorf("provider %q: credential key %q is a reserved environment variable name", name, k)
			}
		}
	}

	args, extraEnv, secrets := buildProviderArgs(name, providerType, credentials, config, fromURL)
	updateArgs := buildProviderUpdateArgs(name, credentials, config, fromURL)
	return ensureProviderArgs(ctx, name, args, updateArgs, extraEnv, secrets)
}

// EnsureProviderLiteral creates or updates a provider whose credential
// values were resolved in process — a token the runner exchanged or read
// from its own environment — and must be passed to openshell verbatim.
// Unlike EnsureProvider, values are never run through os.ExpandEnv: an
// opaque access token may legitimately contain `$`, and expanding it would
// mangle the credential silently (#6689). Values still travel by bare-key
// form in the child process environment, never on the command line.
func EnsureProviderLiteral(ctx context.Context, name, providerType string, credentials map[string]string) error {
	for k := range credentials {
		if IsReservedCredentialKey(k) {
			return fmt.Errorf("provider %q: credential key %q is a reserved environment variable name", name, k)
		}
	}
	args, extraEnv, secrets := buildProviderArgsLiteral(name, providerType, credentials)
	updateArgs := buildProviderUpdateArgsLiteral(name, credentials)
	return ensureProviderArgs(ctx, name, args, updateArgs, extraEnv, secrets)
}

// UpdateProviderLiteral replaces the credential values of an existing
// provider with in-process values (no expansion), the refresh counterpart
// of EnsureProviderLiteral. OpenShell propagates the new generation to
// running sandboxes within seconds; old placeholders keep resolving by
// credential key.
func UpdateProviderLiteral(ctx context.Context, name string, credentials map[string]string) error {
	_, extraEnv, secrets := literalCredentialArgs(credentials)
	return updateProvider(ctx, name, buildProviderUpdateArgsLiteral(name, credentials), extraEnv, secrets)
}

// UpdateProviderLiteralWithExpiry replaces credential values and records
// their expiry in one `provider update`, so the new value never carries the
// old expiry between two calls.
func UpdateProviderLiteralWithExpiry(ctx context.Context, name string, credentials map[string]string, expiresAt time.Time) error {
	args := buildProviderUpdateArgsLiteral(name, credentials)
	_, extraEnv, secrets := literalCredentialArgs(credentials)
	for _, k := range sortedKeys(credentials) {
		args = append(args, "--credential-expires-at", k+"="+expiresAt.UTC().Format(time.RFC3339))
	}
	return updateProvider(ctx, name, args, extraEnv, secrets)
}

// ensureProviderArgs runs the create-with-retry loop shared by
// EnsureProvider and EnsureProviderLiteral. updateArgs is used when the
// provider already exists.
func ensureProviderArgs(ctx context.Context, name string, args, updateArgs, extraEnv, secrets []string) error {
	var lastErr error
	for attempt := range providerRetries {
		lastErr = tryCreateProvider(ctx, name, args, updateArgs, extraEnv, secrets)
		if lastErr == nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// Retry only on the transient concurrency errors.
		if !isTransientProviderErr(lastErr) {
			return lastErr
		}
		if attempt < providerRetries-1 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(providerRetryBackoff):
			}
		}
	}
	return fmt.Errorf("retries exhausted after %d attempts: %w", providerRetries, lastErr)
}

// isTransientProviderErr reports whether err is one of the openshell
// errors produced by concurrent runs racing on the same gateway: a missing
// or not-yet-reimported profile (OpenShell 0.0.x: "unsupported provider type
// or profile"; 0.1.x: "provider profile '<id>' not found; import a matching
// profile"; 0.1.2: "provider profile '<id>' was not found in the requested
// scope; import a matching profile"), or an optimistic-concurrency rejection
// of a provider update
// ("provider was modified concurrently (current resource_version: N)").
//
// NOTE: This matches literal text from the openshell CLI's stderr output.
// If openshell changes its error wording in a future version, this check
// will silently stop matching and retries will no longer trigger. Update
// the substrings if the upstream messages change.
func isTransientProviderErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unsupported provider type or profile") ||
		providerProfileNotFoundRe.MatchString(msg) ||
		providerModifiedConcurrentlyRe.MatchString(msg)
}

// providerProfileNotFoundRe matches OpenShell 0.1.x's error for a provider
// whose profile is not (yet) registered, which a concurrent run's
// ImportProfile delete+reimport produces. \W+ spans the CLI's line wrap.
// The optional "was" covers 0.1.2's "'<id>' was not found in the requested
// scope" wording alongside the older "'<id>' not found".
var providerProfileNotFoundRe = regexp.MustCompile(`provider\W+profile\W+'[^']+'(?:\W+was)?\W+not\W+found`)

// providerModifiedConcurrentlyRe matches openshell's optimistic-concurrency
// error. The CLI wraps the message across lines with a box-drawing gutter
// (`"provider was modified` / `│ concurrently (current resource_version: 2)"`),
// so the two words are matched across any non-word characters.
var providerModifiedConcurrentlyRe = regexp.MustCompile(`provider was modified\W+concurrently`)

// tryCreateProvider performs a single attempt to create (or update) a
// provider via openshell. Extracted from EnsureProvider to support retry.
func tryCreateProvider(ctx context.Context, name string, args, updateArgs, extraEnv, secrets []string) error {
	createCtx, cancel := context.WithTimeout(ctx, providerTimeout)
	defer cancel()
	cmd := exec.CommandContext(createCtx, "openshell", args...)
	cmd.Env = append(os.Environ(), extraEnv...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		outStr := string(out)
		// openshell emits: code: 'Some entity that we attempted to create already exists', message: "provider already exists"
		if strings.Contains(strings.ToLower(outStr), "provider already exists") {
			// Provider exists from a prior run — update it with current credentials.
			// Pass original ctx (not createCtx) so updateProvider gets a fresh timeout.
			return updateProvider(ctx, name, updateArgs, extraEnv, secrets)
		}
		// Redact known credential values from error output.
		for _, s := range secrets {
			outStr = strings.ReplaceAll(outStr, s, "***")
		}
		return fmt.Errorf("provider create %q failed: %w (output: %s)", name, err, outStr)
	}
	return nil
}

// updateProvider runs openshell provider update for an already-existing
// provider with pre-built args (see buildProviderUpdateArgs and
// buildProviderUpdateArgsLiteral).
func updateProvider(ctx context.Context, name string, args, extraEnv, secrets []string) error {
	ctx, cancel := context.WithTimeout(ctx, providerTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "openshell", args...)
	cmd.Env = append(os.Environ(), extraEnv...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		outStr := string(out)
		for _, s := range secrets {
			outStr = strings.ReplaceAll(outStr, s, "***")
		}
		return fmt.Errorf("provider update %q failed: %w (output: %s)", name, err, outStr)
	}
	return nil
}

// buildProviderUpdateArgs constructs CLI args for openshell provider update.
// The update subcommand takes a positional name (not --name/--type).
func buildProviderUpdateArgs(name string, credentials, config map[string]string, fromURL bool) []string {
	args := []string{"provider", "update", name}
	credKeys := sortedKeys(credentials)
	for _, k := range credKeys {
		expanded := expandProviderValue(credentials[k])
		if expanded != "" {
			args = append(args, "--credential", k)
		} else {
			// Empty value: use inline KEY= form to avoid env var lookup.
			// See https://github.com/NVIDIA/OpenShell/issues/1978
			args = append(args, "--credential", k+"=")
		}
	}
	cfgKeys := sortedKeys(config)
	for _, k := range cfgKeys {
		v := config[k]
		if !fromURL {
			v = expandProviderConfigValue(v)
		}
		args = append(args, "--config", k+"="+v)
	}
	return args
}

// buildProviderArgs constructs the CLI args and child environment entries for
// openshell provider create. Credentials use the bare-key form (--credential KEY)
// so secret values never appear on the process command line. The expanded values
// are returned as extra env vars to be set on the child process.
// See https://docs.nvidia.com/openshell/latest/sandboxes/manage-providers#bare-key-form
func buildProviderArgs(name, providerType string, credentials, config map[string]string, fromURL bool) (args, extraEnv, secrets []string) {
	args = []string{"provider", "create",
		"--name", name,
		"--type", providerType,
	}

	credKeys := sortedKeys(credentials)
	for _, k := range credKeys {
		expanded := expandProviderValue(credentials[k])
		if expanded != "" {
			secrets = append(secrets, expanded)
			extraEnv = append(extraEnv, fmt.Sprintf("%s=%s", k, expanded))
			args = append(args, "--credential", k)
		} else {
			// Empty value: use inline KEY= form to avoid env var lookup.
			// See https://github.com/NVIDIA/OpenShell/issues/1978
			args = append(args, "--credential", k+"=")
		}
	}
	cfgKeys := sortedKeys(config)
	for _, k := range cfgKeys {
		v := config[k]
		if !fromURL {
			v = expandProviderConfigValue(v)
		}
		args = append(args, "--config", k+"="+v)
	}

	return args, extraEnv, secrets
}

// buildProviderArgsLiteral is buildProviderArgs for in-process credential
// values: no os.ExpandEnv, no config, bare-key form with the value in the
// child environment only. An empty value uses the inline KEY= form.
func buildProviderArgsLiteral(name, providerType string, credentials map[string]string) (args, extraEnv, secrets []string) {
	args = []string{"provider", "create",
		"--name", name,
		"--type", providerType,
	}
	credArgs, extraEnv, secrets := literalCredentialArgs(credentials)
	return append(args, credArgs...), extraEnv, secrets
}

// buildProviderUpdateArgsLiteral is buildProviderUpdateArgs for in-process
// credential values (no expansion).
func buildProviderUpdateArgsLiteral(name string, credentials map[string]string) []string {
	args := []string{"provider", "update", name}
	credArgs, _, _ := literalCredentialArgs(credentials)
	return append(args, credArgs...)
}

func literalCredentialArgs(credentials map[string]string) (args, extraEnv, secrets []string) {
	for _, k := range sortedKeys(credentials) {
		v := credentials[k]
		if v == "" {
			args = append(args, "--credential", k+"=")
			continue
		}
		secrets = append(secrets, v)
		extraEnv = append(extraEnv, k+"="+v)
		args = append(args, "--credential", k)
	}
	return args, extraEnv, secrets
}

// SetProviderCredentialExpiry records when a provider credential stops
// being valid (`openshell provider update --credential-expires-at`). The
// gateway then fails placeholder resolution closed after that instant, which
// is the backstop for a run-scoped provider whose runner died before the
// deferred DeleteProvider ran (#6689).
func SetProviderCredentialExpiry(ctx context.Context, name, key string, expiresAt time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, providerTimeout)
	defer cancel()
	args := []string{"provider", "update", name,
		"--credential-expires-at", key + "=" + expiresAt.UTC().Format(time.RFC3339),
	}
	out, err := exec.CommandContext(ctx, "openshell", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("provider %q: setting credential expiry for %s failed: %w (output: %s)", name, key, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// deniedExpansionKeys are runner environment variables that a provider
// definition's ${VAR} syntax must never expand — the runner's own
// credentials (the CLI registers its oidcDenyKeys at start-up). Expansion
// yields an empty string for them, the same outcome as an unset variable.
var (
	deniedExpansionMu   sync.RWMutex
	deniedExpansionKeys = map[string]bool{}
	// credentialOnlyKeys may expand in provider credential values, which
	// reach the provider CLI through the child environment only, but never
	// in config values, which are passed inline on argv (#6649).
	credentialOnlyKeys = map[string]bool{}
)

// DenyExpansionKeys marks environment variable names that provider
// definitions may not expand.
func DenyExpansionKeys(keys ...string) {
	deniedExpansionMu.Lock()
	defer deniedExpansionMu.Unlock()
	for _, k := range keys {
		deniedExpansionKeys[k] = true
	}
}

// expandProviderValue is os.ExpandEnv minus the denied keys.
func expandProviderValue(v string) string {
	deniedExpansionMu.RLock()
	defer deniedExpansionMu.RUnlock()
	return os.Expand(v, func(k string) string {
		if deniedExpansionKeys[k] {
			return ""
		}
		return os.Getenv(k)
	})
}

// ProviderCredentialEmpty reports whether a provider credential value
// expands, as EnsureProvider would expand it, to nothing but whitespace.
// The runner uses it to tell whether a definition has a static value or
// needs one resolved in process (the fullsend-jira provider, fullsend#9220).
// The expanded value itself is not returned.
func ProviderCredentialEmpty(v string) bool {
	return strings.TrimSpace(expandProviderValue(v)) == ""
}

// CredentialOnlyExpansionKeys marks environment variable names that provider
// credential values may expand but provider config values may not.
func CredentialOnlyExpansionKeys(keys ...string) {
	deniedExpansionMu.Lock()
	defer deniedExpansionMu.Unlock()
	for _, k := range keys {
		credentialOnlyKeys[k] = true
	}
}

// expandProviderConfigValue is expandProviderValue that also refuses
// credential-only keys. Config values are passed inline as --config KEY=VALUE,
// so a credential expanded here would appear on the process command line.
func expandProviderConfigValue(v string) string {
	deniedExpansionMu.RLock()
	defer deniedExpansionMu.RUnlock()
	return os.Expand(v, func(k string) string {
		if deniedExpansionKeys[k] || credentialOnlyKeys[k] {
			return ""
		}
		return os.Getenv(k)
	})
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// EnsureAvailable checks that the openshell binary is in PATH.
func EnsureAvailable() error {
	_, err := exec.LookPath("openshell")
	if err != nil {
		return fmt.Errorf("openshell not found in PATH: %w", err)
	}
	return nil
}

// CheckGateway verifies that an openshell gateway is already running.
// The gateway must be started externally (e.g. in CI via the action.yml steps)
// before invoking fullsend run.
func CheckGateway() error {
	// This runs before any other sandbox operation in the `fullsend run` flow
	// (internal/cli/run.go calls EnsureAvailable then CheckGateway first), so
	// applying the container gateway override here — before any openshell
	// subprocess actually needs it — covers every later call in this process.
	//
	// NOTE: os.Setenv (inside ensureContainerGatewayOverride) is not
	// goroutine-safe. This MUST complete before any goroutines that read env
	// vars (sandbox streaming, post-script execution) are launched — true
	// today since CheckGateway runs synchronously and first in run.go.
	ensureContainerGatewayOverride(context.Background())

	out, err := exec.Command("openshell", "gateway", "list").CombinedOutput()
	if err != nil {
		return fmt.Errorf("no openshell gateway running (openshell gateway list: %s) -- start openshell-gateway before running fullsend", strings.TrimSpace(string(out)))
	}
	if strings.TrimSpace(string(out)) == "" {
		return fmt.Errorf("no openshell gateway configured -- start openshell-gateway before running fullsend")
	}
	return nil
}

// hashProfileFile computes a SHA-256 digest of a single profile file's
// contents.
func hashProfileFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// profileTempPath returns a temp file path keyed by profile id with the
// given extension. Used by profileFileCachePath and profileFileLockPath to
// derive deterministic, per-profile paths without duplicating the hashing
// logic.
func profileTempPath(id, ext string) string {
	idHash := sha256.Sum256([]byte(id))
	return filepath.Join(os.TempDir(), "fullsend-profile-"+hex.EncodeToString(idHash[:8])+"."+ext)
}

// profileFileCachePath returns a temp file path for caching the hash of a
// single profile file. The path is keyed to the profile id so that
// different profiles get separate caches.
func profileFileCachePath(id string) string {
	return profileTempPath(id, "sha256")
}

// profileFileLockPath returns a temp file path used as a cross-process
// flock for serializing the delete+reimport critical section in
// ImportProfile. Keyed by profile id so different profiles lock
// independently.
func profileFileLockPath(id string) string {
	return profileTempPath(id, "lock")
}

// EnableProvidersV2 enables the providers_v2_enabled setting globally in the
// openshell gateway. This is idempotent and can be called multiple times.
//
// If OpenShell has dropped the setting (v2 is the sole/default mode), the
// unknown-key error is treated as success so a gateway bump does not abort
// the run.
func EnableProvidersV2() error {
	ctx, cancel := context.WithTimeout(context.Background(), providerTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "openshell", "settings", "set", "--key", "providers_v2_enabled", "--value", "true", "--global", "--yes").CombinedOutput()
	if err != nil {
		if isUnknownProvidersV2Setting(string(out)) {
			return nil
		}
		return fmt.Errorf("failed to enable providers_v2: %w (output: %s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// isUnknownProvidersV2Setting reports whether openshell rejected
// providers_v2_enabled as an unknown settings key. OpenShell is dropping
// that key once v2 is the only mode; matching both the "unknown setting
// key" phrasing and the key name keeps the recover narrow so unrelated
// settings failures still abort the run.
//
// NOTE: This matches literal text from the openshell CLI's stderr output.
// If openshell changes its error wording, this check will silently stop
// matching and EnableProvidersV2 will start failing again. Update the
// substrings if the upstream message changes.
func isUnknownProvidersV2Setting(output string) bool {
	msg := strings.ToLower(output)
	return strings.Contains(msg, "unknown setting key") &&
		strings.Contains(msg, "providers_v2_enabled")
}

// effectiveReadyTimeout returns the sandbox ready timeout to use. Priority:
// explicit override (from harness config) > FULLSEND_SANDBOX_READY_TIMEOUT
// env var > package default.
func effectiveReadyTimeout(override time.Duration) time.Duration {
	t := readyTimeout
	if override > 0 {
		t = override
	} else if envVal := os.Getenv("FULLSEND_SANDBOX_READY_TIMEOUT"); envVal != "" {
		if d, err := time.ParseDuration(envVal); err == nil && d > 0 {
			t = d
		}
	}
	if t > maxReadyTimeout {
		t = maxReadyTimeout
	}
	return t
}

// Create creates a persistent OpenShell sandbox and waits for it to be ready.
// It retries up to DefaultMaxCreateAttempts times with exponential backoff,
// deleting the failed sandbox between attempts.
func Create(name string, providers []string, image, policy string) error {
	return CreateWithRetry(name, providers, image, policy, DefaultMaxCreateAttempts, 0, false)
}

// CreateWithRetry creates a sandbox, retrying up to maxAttempts times with
// exponential backoff on failure. Between attempts the failed sandbox is
// deleted to avoid name conflicts. When it cannot be deleted and still
// exists, the next attempt waits for that sandbox to become ready instead of
// creating it again under the same name. If readyTimeoutOverride is positive,
// it overrides the default ready timeout, which bounds the readiness wait but
// not the create command itself.
//
// If keep is true (--keep-sandbox), a failed attempt is neither deleted nor
// retried: retrying would require deleting the sandbox under the same name,
// which destroys the state the caller asked to keep for inspection.
func CreateWithRetry(name string, providers []string, image, policy string, maxAttempts int, readyTimeoutOverride time.Duration, keep bool) error {
	return CreateWithRetryContext(context.Background(), name, providers, image, policy, maxAttempts, readyTimeoutOverride, keep)
}

// ErrCleanupFailed marks an error from CreateWithRetryContext whose failed
// sandbox could not be deleted, so it may still exist.
var ErrCleanupFailed = errors.New("cleanup failed")

// waitBackoff waits for d, returning ctx.Err() as soon as ctx is cancelled.
// By default it uses a timer, so no goroutine outlives the call. A test hook
// in RetrySleepFn takes no context, so it runs in a goroutine that is waited
// for beside ctx; the hook is read once, before the goroutine starts, so a
// later reassignment of RetrySleepFn cannot race with it.
func waitBackoff(ctx context.Context, d time.Duration) error {
	if sleep := RetrySleepFn; sleep != nil {
		slept := make(chan struct{})
		go func() {
			sleep(d)
			close(slept)
		}()
		select {
		case <-slept:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// CreateWithRetryContext is CreateWithRetry with cancellation. Cancelling ctx
// stops polling and further attempts, then deletes the sandbox (the delete
// does not use ctx, so it still runs) and returns an error wrapping
// ctx.Err(). A failure to delete the failed sandbox is reported on stderr
// and in the returned error.
func CreateWithRetryContext(ctx context.Context, name string, providers []string, image, policy string, maxAttempts int, readyTimeoutOverride time.Duration, keep bool) error {
	if maxAttempts < 1 {
		return fmt.Errorf("maxAttempts must be >= 1, got %d", maxAttempts)
	}

	timeout := effectiveReadyTimeout(readyTimeoutOverride)

	// cleanup deletes the failed sandbox and folds a delete failure into err,
	// so the caller learns the sandbox may still exist.
	cleanup := func(err error) error {
		delErr := Delete(name)
		if delErr == nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "  Warning: cleanup of sandbox %s failed: %v\n", name, delErr)
		return fmt.Errorf("%w (%w for sandbox %s: %v)", err, ErrCleanupFailed, name, delErr)
	}

	var lastErr error
	// adopt is set when the previous attempt's sandbox could not be deleted
	// and still exists, for example because a previous driver operation is
	// still pending. Creating it again under the same name would fail with
	// "already exists", so the next attempt waits for the existing sandbox
	// to become Ready instead.
	adopt := false
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if adopt {
			fmt.Fprintf(os.Stderr, "  Sandbox %s could not be deleted and may still exist; waiting for it to become ready instead of creating it again\n", name)
			lastErr = awaitSandboxReady(ctx, name, policy, timeout, adoptedCreateOutput, nil)
		} else {
			lastErr = createOnceContext(ctx, name, providers, image, policy, timeout)
		}
		if lastErr == nil {
			return nil
		}

		// Keep the failed sandbox in place for inspection and stop.
		if keep {
			return fmt.Errorf("sandbox creation failed (sandbox kept, not retried): %w", lastErr)
		}

		// A global policy source is a stable mismatch — retrying with a
		// new sandbox will not change the gateway-level policy. Clean up
		// the running sandbox (it reached Ready before verifyPolicy
		// detected the mismatch) and return immediately.
		if errors.Is(lastErr, errPolicyGlobal) {
			return cleanup(lastErr)
		}

		lastErr = cleanup(lastErr)

		// A cancelled caller wants no further attempts.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("sandbox creation canceled: %w: %w", ctxErr, lastErr)
		}

		if attempt < maxAttempts {
			// Recreate only when the sandbox is confirmed missing; when
			// the existence check itself fails, keep waiting for it.
			adopt = errors.Is(lastErr, ErrCleanupFailed) && !sandboxMissing(ctx, name)
			shift := uint(attempt - 1)
			if shift > 30 {
				shift = 30
			}
			backoff := retryInitialBackoff * time.Duration(1<<shift)
			if backoff > retryMaxBackoff {
				backoff = retryMaxBackoff
			}
			fmt.Fprintf(os.Stderr, "  Sandbox creation attempt %d/%d failed (%v), retrying in %s...\n", attempt, maxAttempts, lastErr, backoff)
			if err := waitBackoff(ctx, backoff); err != nil {
				return fmt.Errorf("sandbox creation canceled: %w: %w", err, lastErr)
			}
		}
	}
	return fmt.Errorf("sandbox creation failed after %d attempts: %w", maxAttempts, lastErr)
}

// terminalSandboxPhases lists sandbox phases that will never transition to
// Ready on their own. When one is detected during polling, createOnce returns
// immediately instead of burning the full timeout. "Error" is the phase
// OpenShell 0.0.111+ reports once the main process exits; "Completed" is
// reserved for the pending upstream exit-zero mapping (NVIDIA/OpenShell#2884)
// and is inert until that lands.
var terminalSandboxPhases = []string{"Error", "Completed"}

// readySandboxPhase is the phase createOnce waits for.
const readySandboxPhase = "Ready"

// sandboxPhaseRe matches the "Phase:" field of `openshell sandbox get` output.
// The escape sequences cover the case where OpenShell is forced to colorize
// despite writing to a pipe; they are interleaved with the separating
// whitespace because either the label or the value (or both) may be wrapped.
var sandboxPhaseRe = regexp.MustCompile(`(?m)^[ \t]*(?:\x1b\[[0-9;]*m)*Phase:(?:[ \t]|\x1b\[[0-9;]*m)*([A-Za-z]+)`)

// sandboxPhase extracts the reported phase from `openshell sandbox get`
// output, or "" when no phase field is present.
func sandboxPhase(output string) string {
	m := sandboxPhaseRe.FindStringSubmatch(output)
	if m == nil {
		return ""
	}
	return m[1]
}

// terminalSandboxPhase returns the sandbox phase when it is terminal, or ""
// otherwise. Matching is anchored to the "Phase:" field rather than searching
// the whole output, so an unrelated occurrence of a phase name elsewhere in
// the get output (the sandbox name, labels, annotations, or the printed
// policy YAML) cannot be mistaken for a terminal phase.
func terminalSandboxPhase(output string) string {
	phase := sandboxPhase(output)
	for _, terminal := range terminalSandboxPhases {
		if phase == terminal {
			return phase
		}
	}
	return ""
}

// createOnce creates a persistent OpenShell sandbox and waits for it to be
// ready. If providers are given, they are passed as --provider flags. If image
// is non-empty, it is passed as --from to start the sandbox from a container
// image. If policy is non-empty, it is applied at creation time via --policy.
func createOnce(name string, providers []string, image, policy string, timeout time.Duration) error {
	return createOnceContext(context.Background(), name, providers, image, policy, timeout)
}

// createOnceContext is createOnce bounded by parent: cancelling parent stops
// the create command and the readiness polling. The create command and the
// readiness wait have separate deadlines, each timeout+readyCtxBuffer, so a
// create call that runs long does not leave the readiness wait with an
// expired context (#10208).
func createOnceContext(parent context.Context, name string, providers []string, image, policy string, timeout time.Duration) error {
	createOutput, createErr := runSandboxCreate(parent, name, providers, image, policy, timeout)
	return awaitSandboxReady(parent, name, policy, timeout, createOutput, createErr)
}

// adoptedCreateOutput stands in for the create output when
// CreateWithRetryContext waits for a sandbox left by a previous attempt.
const adoptedCreateOutput = "(create not re-run: waiting for the sandbox left by the previous attempt)"

// runSandboxCreate runs `openshell sandbox create --detach` under its own
// deadline of timeout+readyCtxBuffer, derived from the effective ready
// timeout, and returns the trimmed combined output. `sandbox create` streams
// status until the sandbox is Ready, so the ready timeout bounds this call
// as well as the wait that follows it (#10208).
func runSandboxCreate(parent context.Context, name string, providers []string, image, policy string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(parent, timeout+readyCtxBuffer)
	defer cancel()

	args := []string{
		"sandbox", "create",
		"--name", name,
		"--keep",
		"--no-auto-providers",
		"--no-tty",
	}
	if image != "" {
		args = append(args, "--from", image)
	}
	if policy != "" {
		args = append(args, "--policy", policy)
	}
	for _, p := range providers {
		args = append(args, "--provider", p)
	}
	// Keep a long-running process inside the sandbox so it stays alive
	// for subsequent sandbox exec calls. Prior to OpenShell 0.0.111 the
	// `true` command worked because an exited main process left the
	// sandbox Ready; starting with 0.0.111 an exited process makes the
	// sandbox terminal. --detach returns immediately while the keep-alive
	// command continues running in the background.
	args = append(args, "--detach", "--")
	args = append(args, strings.Fields(KeepAliveCommand)...)

	cmd := exec.CommandContext(ctx, "openshell", args...)
	cmd.Stdin = nil
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// sandboxExists reports whether `openshell sandbox get` finds the sandbox.
// The check has its own short deadline under ctx, so it still runs after an
// earlier command used up its own deadline.
func sandboxExists(ctx context.Context, name string) bool {
	ctx, cancel := context.WithTimeout(ctx, existsTimeout)
	defer cancel()
	return exec.CommandContext(ctx, "openshell", "sandbox", "get", name).Run() == nil
}

// sandboxMissing reports whether the gateway positively says the sandbox does
// not exist: `openshell sandbox get` ran, exited non-zero and its output says
// "not found" or "does not exist". Any other failure (a gateway connection
// error, the check's own deadline, openshell not starting) leaves existence
// unknown, so it returns false rather than treating it as proof of absence.
func sandboxMissing(ctx context.Context, name string) bool {
	ctx, cancel := context.WithTimeout(ctx, existsTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "openshell", "sandbox", "get", name).CombinedOutput()
	var exitErr *exec.ExitError
	if err == nil || !errors.As(err, &exitErr) || ctx.Err() != nil {
		return false
	}
	lower := strings.ToLower(string(out))
	return strings.Contains(lower, "not found") || strings.Contains(lower, "does not exist")
}

// awaitSandboxReady waits for the sandbox to become Ready and verifies its
// policy. createOutput and createErr come from the create command; when
// createErr is set, the sandbox is still waited for if it exists. The wait
// runs on a fresh context derived from parent, bounded by
// timeout+readyCtxBuffer, so it does not inherit the create command's
// deadline.
func awaitSandboxReady(parent context.Context, name, policy string, timeout time.Duration, createOutput string, createErr error) error {
	ctx, cancel := context.WithTimeout(parent, timeout+readyCtxBuffer)
	defer cancel()

	if createErr != nil && !sandboxExists(ctx, name) {
		// Wrap createErr too: when openshell cannot execute at all the
		// combined output is empty and it is the only diagnostic.
		return fmt.Errorf("sandbox create failed: %w (output: %s)", createErr, createOutput)
	}
	// Sandbox exists despite any create error — continue to the polling
	// loop, but preserve createOutput for diagnostics.

	// Wait for sandbox to be fully ready (image pull can take a while).
	deadline := time.Now().Add(timeout)
	var lastOutput, lastStderr string
	var lastPolicyErr error

	// checkPolicy runs verifyPolicy against the latest output. It returns:
	//   - (true, nil)  when the policy is verified — createOnce should return nil.
	//   - (true, err)  when the mismatch is stable — createOnce should return err.
	//   - (false, nil) when policy fields may not yet be populated — continue polling.
	checkPolicy := func() (done bool, err error) {
		policyErr := verifyPolicy(name, lastOutput, policy)
		if policyErr == nil {
			return true, nil
		}
		// A global policy source is a stable mismatch that re-polling
		// cannot fix — return immediately.
		if errors.Is(policyErr, errPolicyGlobal) {
			return true, policyErr
		}
		// Policy fields may not yet be populated; record the error and
		// continue polling until the deadline.
		lastPolicyErr = policyErr
		return false, nil
	}

	for time.Now().Before(deadline) {
		check := exec.CommandContext(ctx, "openshell", "sandbox", "get", name)
		var stdoutBuf, stderrBuf strings.Builder
		check.Stdout = &stdoutBuf
		check.Stderr = &stderrBuf
		checkErr := check.Run()
		lastOutput = stdoutBuf.String()
		lastStderr = stderrBuf.String()
		// Both checks read the anchored "Phase:" field rather than
		// searching the whole output, which also carries the sandbox
		// name, labels, annotations and the printed policy YAML — an
		// unanchored search there could abort a healthy creation or
		// report a provisioning sandbox as ready.
		//
		// When no phase field parses at all the output shape has
		// changed, and anchoring alone would time out every healthy
		// creation. Fall back to the historical substring check in that
		// case only: it cannot reintroduce the decoy problem, because a
		// decoy requires a phase field to be present and say otherwise.
		if checkErr == nil {
			switch phase := sandboxPhase(lastOutput); {
			case phase == readySandboxPhase:
				if done, err := checkPolicy(); done {
					return err
				}
			case phase == "" && strings.Contains(lastOutput, readySandboxPhase):
				if done, err := checkPolicy(); done {
					return err
				}
			}
			// Detect terminal phases and fail immediately instead of
			// polling through the full timeout.
			if phase := terminalSandboxPhase(lastOutput); phase != "" {
				// The sandbox still exists here, so its logs are still
				// available; collect them before CreateWithRetry deletes it.
				supervisorLogs, gatewayLogs, containerLogs := collectCreateFailureLogs(name)
				return fmt.Errorf("sandbox %q entered terminal phase %q (will not become Ready)\ncreate output: %s\nstdout: %s\nstderr: %s\nsupervisor logs: %s\ngateway logs: %s\ncontainer logs: %s",
					name, phase, createOutput, lastOutput, lastStderr, supervisorLogs, gatewayLogs, containerLogs)
			}
		}
		select {
		case <-time.After(readyPoll):
		case <-parent.Done():
			return fmt.Errorf("sandbox %q not ready: %w", name, parent.Err())
		}
	}

	// Collect sandbox logs to help diagnose the failure.
	supervisorLogs, gatewayLogs, containerLogs := collectCreateFailureLogs(name)

	if lastPolicyErr != nil {
		return fmt.Errorf("sandbox %q policy verification failed after %s: %w\ncreate output: %s\nstdout: %s\nstderr: %s\nsupervisor logs: %s\ngateway logs: %s\ncontainer logs: %s",
			name, timeout, lastPolicyErr, createOutput, lastOutput, lastStderr, supervisorLogs, gatewayLogs, containerLogs)
	}

	return fmt.Errorf("sandbox %q not ready after %s\ncreate output: %s\nstdout: %s\nstderr: %s\nsupervisor logs: %s\ngateway logs: %s\ncontainer logs: %s",
		name, timeout, createOutput, lastOutput, lastStderr, supervisorLogs, gatewayLogs, containerLogs)
}

// collectCreateFailureLogs gathers the supervisor, gateway and container logs
// of a sandbox whose creation failed, for inclusion in the creation error.
// Collection errors are ignored: a log source with nothing to report must not
// mask the creation failure itself.
func collectCreateFailureLogs(name string) (supervisorLogs, gatewayLogs, containerLogs string) {
	supervisorLogs, _ = CollectLogs(name, "supervisor")
	gatewayLogs, _ = CollectLogs(name, "gateway")
	containerLogs = collectPodmanLogs(name)
	return supervisorLogs, gatewayLogs, containerLogs
}

// errPolicyGlobal is returned by verifyPolicy when the sandbox's policy
// source is "global" instead of "sandbox". This is a stable mismatch that
// re-polling and re-creation cannot fix — the global policy is a
// gateway-level setting, not a per-sandbox override. CreateWithRetry
// classifies it as non-retryable and returns immediately.
var errPolicyGlobal = errors.New("sandbox policy source is global, not sandbox-level")

// ErrProviderNotFound is returned by DeleteProvider when the gateway has no
// provider of that name — already gone, which callers treat as done.
var ErrProviderNotFound = errors.New("provider not found")

// DeleteProvider deletes a named provider from the gateway. Run-scoped
// providers (e.g. openai-<suffix>) must be cleaned up regardless of
// --keep-sandbox so a live-token provider does not outlive the run (#6689).
// The 0.0.115 CLI reports a missing provider as "! Provider <name> not
// found" with exit 0; that and any non-zero "not found" variant surface as
// ErrProviderNotFound. A provider a sandbox still references cannot be
// deleted (FAILED_PRECONDITION) and is reported as an error.
func DeleteProvider(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), providerTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "openshell", "provider", "delete", name).CombinedOutput()
	lower := strings.ToLower(string(out))
	lname := strings.ToLower(name)
	for _, form := range []string{
		"provider " + lname + " not found",
		"provider '" + lname + "' not found",
		"provider " + lname + " does not exist",
		"provider '" + lname + "' does not exist",
	} {
		if strings.Contains(lower, form) {
			return ErrProviderNotFound
		}
	}
	if err != nil {
		return fmt.Errorf("provider delete %q failed: %w (output: %s)", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// verifyPolicy checks that the sandbox has an active policy applied at the
// sandbox level when one was requested at creation time. The openshell CLI
// wraps field labels in ANSI escape sequences (even when stdout is not a
// terminal), so the output is stripped via stripANSI (defined in
// gateway_endpoint.go) before text parsing. The output format reports
// policy metadata as:
//
//	Policy source: sandbox|global
//	Policy:
//	  <yaml>
//
// When no policy was requested (empty string), the check is skipped.
//
// Returns errPolicyGlobal when the source is "global" — a stable mismatch
// that re-polling and re-creation cannot fix. Other errors indicate
// conditions where the policy fields may not yet be populated.
func verifyPolicy(name, output, requestedPolicy string) error {
	if requestedPolicy == "" {
		return nil
	}
	// The openshell CLI emits ANSI colour codes unconditionally (even
	// when stdout is not a terminal), so strip them before parsing.
	output = stripANSI(output)
	truncated := truncatePolicyOutput(output, 512)
	source := parsePolicySource(output)
	if source == "" {
		return fmt.Errorf("sandbox %q is ready but no policy source reported (expected policy %q); output: %s", name, requestedPolicy, truncated)
	}
	if source == "global" {
		return fmt.Errorf("%w: sandbox %q policy source is %q, expected %q (requested policy %q); output: %s", errPolicyGlobal, name, source, "sandbox", requestedPolicy, truncated)
	}
	if source != "sandbox" {
		return fmt.Errorf("sandbox %q policy source is %q, expected %q (requested policy %q); output: %s", name, source, "sandbox", requestedPolicy, truncated)
	}
	if !hasPolicySection(output) {
		return fmt.Errorf("sandbox %q reports policy source %q but no policy content found (expected policy %q); output: %s", name, source, requestedPolicy, truncated)
	}
	return nil
}

// truncatePolicyOutput limits output to maxLen bytes for inclusion in error
// messages, appending an ellipsis if truncated.
func truncatePolicyOutput(output string, maxLen int) string {
	if len(output) <= maxLen {
		return output
	}
	return output[:maxLen] + "..."
}

// parsePolicySource extracts the "Policy source:" field value from
// openshell sandbox get output. Returns "sandbox", "global", or ""
// if the field is not present.
func parsePolicySource(output string) string {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if val, ok := strings.CutPrefix(line, "Policy source:"); ok {
			return strings.TrimSpace(val)
		}
	}
	return ""
}

// hasPolicySection checks whether the output contains a standalone
// "Policy:" section header, indicating that a policy is active.
// This is intentionally a presence-only check — it does not compare the
// policy content against the requested policy YAML. The goal is to
// detect the case where no policy was applied at all (missing section),
// not to verify byte-for-byte content equality. This distinguishes the
// section header from the "Policy source:" metadata field.
func hasPolicySection(output string) bool {
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) == "Policy:" {
			return true
		}
	}
	return false
}

// Delete deletes a sandbox, returning any error for the caller to log.
func Delete(name string) error {
	out, err := exec.Command("openshell", "sandbox", "delete", name).CombinedOutput()
	if err != nil {
		return fmt.Errorf("sandbox delete %q failed: %s", name, string(out))
	}
	return nil
}

// Exec runs a command inside a sandbox and returns stdout, stderr, and exit code.
// It uses context.Background() internally. Use ExecContext for cancellation support.
func Exec(sandboxName, command string, timeout time.Duration) (stdout, stderr string, exitCode int, err error) {
	return ExecContext(context.Background(), sandboxName, command, timeout)
}

// ExecDeadlineSlack is how long past a command's own timeout Exec and
// ExecContext let the local openshell client run before killing it, so a slow
// gateway reply is not cut off. A caller that waits for an exec to return must
// wait at least timeout+ExecDeadlineSlack.
const ExecDeadlineSlack = 10 * time.Second

// ExecContext is like Exec but accepts a parent context for cancellation.
// Cancelling the parent (e.g. on SIGTERM) terminates the subprocess.
func ExecContext(ctx context.Context, sandboxName, command string, timeout time.Duration) (stdout, stderr string, exitCode int, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout+ExecDeadlineSlack)
	defer cancel()

	timeoutSecs := fmt.Sprintf("%d", int(timeout.Seconds()))

	cmd := exec.CommandContext(ctx, "openshell", "sandbox", "exec",
		"--name", sandboxName,
		"--no-tty",
		"--timeout", timeoutSecs,
		"--", "sh", "-c", command,
	)

	var stdoutBuf, stderrBuf strings.Builder
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	runErr := cmd.Run()
	exitCode = -1
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	}

	if runErr != nil && cmd.ProcessState == nil {
		return "", "", exitCode, fmt.Errorf("openshell exec failed to start: %w", runErr)
	}

	if exitCode == 124 {
		return stdoutBuf.String(), stderrBuf.String(), exitCode,
			fmt.Errorf("command timed out after %s", timeout)
	}

	return stdoutBuf.String(), stderrBuf.String(), exitCode, nil
}

// ExecStreamReader runs a command inside a sandbox, returning an io.ReadCloser for
// stdout so the caller can parse structured output. Stderr is forwarded to the
// given writer. The caller must read stdout to completion, then call cmd.Wait().
//
// The parent context is used as the base for the timeout context, so
// cancelling the parent (e.g. on SIGTERM) terminates the subprocess. This
// allows CLI-level signal handling to propagate into long-running sandbox
// commands.
func ExecStreamReader(ctx context.Context, sandboxName, command string, timeout time.Duration, stderrW io.Writer) (io.ReadCloser, *exec.Cmd, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	timeoutSecs := fmt.Sprintf("%d", int(timeout.Seconds()))

	cmd := exec.CommandContext(ctx, "openshell", "sandbox", "exec",
		"--name", sandboxName,
		"--no-tty",
		"--timeout", timeoutSecs,
		"--", "sh", "-c", command,
	)
	cmd.Stderr = stderrW

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, nil, nil, fmt.Errorf("creating stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, nil, nil, fmt.Errorf("starting openshell exec: %w", err)
	}

	return stdout, cmd, cancel, nil
}

// isDirlikeSymlink reports whether info describes a symlink that should be
// routed to the tar-based upload path: one that resolves to a directory, or
// one that can't be resolved at all — missing target, a symlink loop, or a
// permission error walking to it — so the failure surfaces loudly from
// tar's -C rather than silently uploading a content-less symlink entry. A
// symlink that resolves to a regular file returns false so it uploads like
// any other file.
func isDirlikeSymlink(info os.FileInfo, path string) bool {
	if info.Mode()&os.ModeSymlink == 0 {
		return false
	}
	target, err := os.Stat(path)
	if err != nil {
		return true // unresolvable: let UploadDir's tar -C surface a clear error
	}
	return target.IsDir()
}

// Upload copies a local file or directory into a sandbox. Directories, and
// symlinks that resolve to a directory, are transferred via UploadDir's tar
// archive so that directory contents — including symlinked sources such as
// cache-resolved skill or plugin paths (see CacheNamedSymlink) — survive the
// transfer. openshell's own "sandbox upload" archives only the symlink entry
// when the source itself is a symlink, silently dropping the target's
// content; delegating to the tar path here closes that gap for every caller
// instead of relying on each one to remember to call UploadDir directly.
// Regular files are uploaded directly, unchanged from before. A symlink that
// resolves to a regular file is resolved to its real path before upload, so
// correctness doesn't depend on whether openshell's own "sandbox upload"
// dereferences a symlink argument. A symlink whose target is missing is
// still routed to the tar path so it fails loudly (tar's -C can't chdir into
// it) rather than silently uploading a content-less link.
func Upload(sandboxName, localPath, remotePath string) error {
	// "dir/." means "copy the contents of dir into remotePath" rather than
	// wrapping them under a subdirectory named after dir's basename — always
	// a directory operation, regardless of what dir itself resolves to.
	if strings.HasSuffix(localPath, "/.") {
		local := strings.TrimSuffix(localPath, "/.")
		return UploadDir(sandboxName, local, strings.TrimSuffix(remotePath, "/"))
	}

	info, statErr := os.Lstat(localPath)
	if statErr == nil && (info.IsDir() || isDirlikeSymlink(info, localPath)) {
		dest := remotePath
		if strings.HasSuffix(remotePath, "/") {
			dest = strings.TrimSuffix(remotePath, "/") + "/" + filepath.Base(localPath)
		}
		return UploadDir(sandboxName, localPath, dest)
	}

	// Regular file, or a path that doesn't exist locally, in which case
	// openshell's own error message is the more useful diagnostic.
	uploadPath := localPath
	if statErr == nil && info.Mode()&os.ModeSymlink != 0 {
		// isDirlikeSymlink already established this resolves to a regular
		// file. Resolve it ourselves and hand openshell the real path,
		// rather than relying on its own (unverified) dereference behavior
		// for a symlink argument.
		resolved, err := filepath.EvalSymlinks(localPath)
		if err != nil {
			return fmt.Errorf("resolving symlink %q: %w", localPath, err)
		}
		uploadPath = resolved
	}

	ctx, cancel := context.WithTimeout(context.Background(), transferTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "openshell", "sandbox", "upload",
		// fullsend always uploads one file it already chose (UploadDir applies its own excludes); OpenShell's Git filtering must not drop it (NVIDIA/OpenShell#3957).
		"--no-git-ignore",
		sandboxName,
		uploadPath,
		remotePath,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("upload to sandbox %q timed out after %s", sandboxName, transferTimeout)
		}
		return fmt.Errorf("upload to sandbox %q failed: %s: %w", sandboxName, string(out), err)
	}
	return nil
}

// shellQuote wraps s in single quotes with internal single quotes escaped,
// making it safe to interpolate into a sh -c command string.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

const letterBytes = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"

// randStringBytes is a helper to generate random strings
// for the temporal file created by UploadFile
func randStringBytes(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = letterBytes[randutil.IntN(len(letterBytes))]
	}
	return string(b)
}

// UploadFile copies a single local file to an exact destination filename.
// OpenShell upload treats its destination as a directory, so stage the file
// separately and then move it into place. This supports existing files and
// preserves neighboring files; directory destinations are rejected.
func UploadFile(sandboxName, localPath, remotePath string) error {
	stage := "/tmp/fs-upload-" + randStringBytes(20)
	stdout, stderr, code, err := Exec(sandboxName, "mkdir -m 700 -- "+shellQuote(stage), transferTimeout)
	if err != nil || code != 0 {
		return errors.Join(fmt.Errorf("creating upload staging directory: exit %d: %s%s", code, stdout, stderr), err)
	}
	stagedFile := filepath.Join(stage, resolvedBasename(localPath))
	defer func() {
		_, _, _, _ = Exec(sandboxName, "rm -f -- "+shellQuote(stagedFile)+" && rmdir -- "+shellQuote(stage), transferTimeout)
	}()
	if err := Upload(sandboxName, localPath, stage+"/"); err != nil {
		return err
	}
	command := fmt.Sprintf("test -f %s && mkdir -p -- %s && mv -fT -- %s %s",
		shellQuote(stagedFile), shellQuote(filepath.Dir(remotePath)),
		shellQuote(stagedFile), shellQuote(remotePath))
	stdout, stderr, code, err = Exec(sandboxName, command, transferTimeout)
	if err != nil || code != 0 {
		return errors.Join(fmt.Errorf("installing uploaded file %q: exit %d: %s%s", remotePath, code, stdout, stderr), err)
	}
	return nil
}

// resolvedBasename returns filepath.Base of the symlink-resolved path.
// Upload resolves symlinks before handing the path to openshell, so the
// file inside the sandbox has the resolved basename, not the symlink name.
func resolvedBasename(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Base(resolved)
	}
	return filepath.Base(path)
}

// UploadDir uploads the contents of a local directory into a sandbox,
// preserving symlinks. It builds a local tar archive (tar preserves symlinks
// by default), uploads it, and extracts it in the sandbox at remotePath.
// localPath itself may be a symlink to a directory — tar's -C follows it via
// chdir(2) before archiving. Upload delegates here automatically whenever its
// source is a directory or a symlink; call this directly only when you
// already know the exact destination directory you want.
//
// remotePath is fully owned and replaced by this call: any existing content
// there is removed before extraction, so two uploads that resolve to the
// same remotePath overwrite deterministically rather than merging files
// from both. Do not point two different, unrelated sources at the same
// remotePath expecting their content to coexist.
func UploadDir(sandboxName, localPath, remotePath string, excludes ...string) error {
	tmp, err := os.CreateTemp("", "openshell-upload-*.tar.gz")
	if err != nil {
		return fmt.Errorf("creating temp tarball: %w", err)
	}
	tmpPath := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpPath)

	members, err := tarRootMembers(localPath, excludes...)
	if err != nil {
		return fmt.Errorf("listing %q for upload: %w", localPath, err)
	}
	tarArgs := []string{"-czf", tmpPath, "-C", localPath}
	if len(members) == 0 {
		// Everything at the root was excluded (or the dir is empty). An
		// empty --files-from list yields an empty archive on GNU tar and
		// bsdtar alike; do not fall back to "." (that would re-include
		// excluded names).
		tarArgs = append(tarArgs, "--files-from", os.DevNull)
	} else {
		tarArgs = append(tarArgs, members...)
	}
	tarCmd := exec.Command("tar", tarArgs...)
	// Suppress macOS AppleDouble (._*) files in the tarball. On macOS,
	// bsdtar generates ._* companion files for any file with extended
	// attributes. These corrupt .git after a sandbox round-trip.
	// COPYFILE_DISABLE is a no-op on Linux.
	tarCmd.Env = append(os.Environ(), "COPYFILE_DISABLE=1")
	if out, tarErr := tarCmd.CombinedOutput(); tarErr != nil {
		return fmt.Errorf("creating tarball of %q: %s: %w", localPath, string(out), tarErr)
	}

	// Include the local tarball's own random suffix (from os.CreateTemp) in
	// the remote name, instead of a name keyed only on sandboxName, so
	// concurrent or partially-failed UploadDir calls against the same
	// sandbox are far less likely to collide on a fixed path. This is a
	// collision-reduction measure, not a cryptographic uniqueness guarantee.
	remoteTar := fmt.Sprintf("/tmp/fs-upload-%s-%s", sandboxName, filepath.Base(tmpPath))
	if err := Upload(sandboxName, tmpPath, remoteTar); err != nil {
		return err
	}

	// rm -rf the destination first so a basename collision between two
	// uploads (e.g. two skills resolving to the same directory name)
	// overwrites deterministically instead of merging files from both.
	// remotePath and remoteTar are shell-quoted because remotePath's
	// basename may originate from a fetched skill/plugin name.
	extractCmd := fmt.Sprintf("rm -rf %s && mkdir -p %s && tar -xzf %s -C %s && rm %s",
		shellQuote(remotePath), shellQuote(remotePath), shellQuote(remoteTar), shellQuote(remotePath), shellQuote(remoteTar))
	_, stderr, exitCode, err := Exec(sandboxName, extractCmd, transferTimeout)
	if err != nil {
		return fmt.Errorf("extracting tarball in sandbox %q: %w", sandboxName, err)
	}
	if exitCode != 0 {
		return fmt.Errorf("extracting tarball in sandbox %q: exit %d: %s", sandboxName, exitCode, stderr)
	}
	return nil
}

// tarRootMembers lists top-level archive members under localPath, omitting
// excludes. Matching is by top-level entry name only (nested path components
// in an exclude are ignored beyond the first segment), so nested directories
// like sub/output/ are never dropped — unlike tar --exclude on bsdtar,
// which matches the basename at any depth.
func tarRootMembers(localPath string, excludes ...string) ([]string, error) {
	skip := make(map[string]struct{}, len(excludes))
	for _, ex := range excludes {
		name := strings.Trim(ex, `/\`)
		if name == "" {
			continue
		}
		// Top-level basenames only. Rejecting nested paths avoids silently
		// truncating "build/output" to "build" and dropping an entire tree.
		if strings.ContainsAny(name, `/\`) {
			return nil, fmt.Errorf("upload exclude %q must be a top-level name", ex)
		}
		skip[name] = struct{}{}
	}
	entries, err := os.ReadDir(localPath)
	if err != nil {
		return nil, err
	}
	members := make([]string, 0, len(entries))
	for _, e := range entries {
		if _, ok := skip[e.Name()]; ok {
			continue
		}
		members = append(members, "./"+e.Name())
	}
	return members, nil
}

// Download copies a file or directory from a sandbox to the local machine.
// The localPath is always treated as a directory by openshell — for single-file
// downloads use DownloadFile instead.
func Download(sandboxName, remotePath, localPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), transferTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "openshell", "sandbox", "download",
		sandboxName,
		remotePath,
		localPath,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("download from sandbox %q timed out after %s", sandboxName, transferTimeout)
		}
		return fmt.Errorf("download from sandbox %q failed: %s: %w", sandboxName, string(out), err)
	}
	return nil
}

// DownloadFile copies a single file from a sandbox to a specific local path.
// openshell sandbox download always treats the destination as a directory, so
// this downloads to the parent directory and renames if the resulting filename
// differs from the desired local name.
func DownloadFile(sandboxName, remotePath, localPath string) error {
	destDir := filepath.Dir(localPath)
	downloadedPath := filepath.Join(destDir, filepath.Base(remotePath))

	os.Remove(downloadedPath)
	if err := Download(sandboxName, remotePath, destDir); err != nil {
		return err
	}
	if downloadedPath != localPath {
		return os.Rename(downloadedPath, localPath)
	}
	return nil
}

// CollectLogs runs `openshell logs <name> --source <source> -n 0` and returns
// the log output. The -n 0 flag requests all available log lines (no limit).
// This is a host-side command that talks to the gateway — no SSH needed.
func CollectLogs(name, source string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "openshell", "logs", name, "--source", source, "-n", "0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("openshell logs %q --source %s timed out after 30s", name, source)
		}
		return "", fmt.Errorf("openshell logs %q --source %s: %s", name, source, string(out))
	}
	return string(out), nil
}

const (
	podmanLogTimeout   = 15 * time.Second
	maxContainerLogs   = 1 << 20 // 1 MB
	podmanLogTailLines = "200"
)

// collectPodmanLogs gathers recent container logs for diagnostics when a
// sandbox fails to become ready. Filters by sandbox name prefix, caps
// per-container output with --tail, and limits total size.
func collectPodmanLogs(sandboxName string) string {
	if _, err := exec.LookPath("podman"); err != nil {
		return "(podman not available on this host)"
	}

	ctx, cancel := context.WithTimeout(context.Background(), podmanLogTimeout)
	defer cancel()

	listCmd := exec.CommandContext(ctx, "podman", "ps", "-a",
		"--filter", "name="+sandboxName,
		"--format", "{{.Names}}")
	listOut, listErr := listCmd.Output()
	if listErr != nil {
		return fmt.Sprintf("(podman ps failed: %v)", listErr)
	}

	names := strings.TrimSpace(string(listOut))
	if names == "" {
		return "(no matching containers)"
	}

	var b strings.Builder
	for _, cname := range strings.Split(names, "\n") {
		cname = strings.TrimSpace(cname)
		if cname == "" {
			continue
		}
		logCmd := exec.CommandContext(ctx, "podman", "logs", "--tail", podmanLogTailLines, cname)
		logOut, logErr := logCmd.CombinedOutput()
		if logErr != nil {
			chunk := fmt.Sprintf("=== %s === (log collection failed: %v)\n", cname, logErr)
			if b.Len()+len(chunk) > maxContainerLogs {
				b.WriteString("... (truncated)\n")
				break
			}
			b.WriteString(chunk)
			continue
		}
		chunk := fmt.Sprintf("=== %s ===\n%s\n", cname, string(logOut))
		if b.Len()+len(chunk) > maxContainerLogs {
			b.WriteString("... (truncated)\n")
			break
		}
		b.WriteString(chunk)
	}
	return b.String()
}

// ExtractOutputFiles copies all files under a remote directory in the sandbox
// to a local output directory, preserving relative paths.
//
// A listing that openshell itself failed (non-zero exit, e.g. exec refused for
// a sandbox that is not Ready) or a listing in which no file could be
// extracted returns an error, so the caller does not report either as "no
// output". The remote find still runs with "2>/dev/null || true", so a missing
// or unreadable remoteDir reads as an empty listing and returns nil, nil.
//
// Each file that is skipped or not copied prints a line with its path and
// the error. With quiet set (the quiet progress level, ADR 0163) those
// lines are left out, since the agent chose the names; one line gives the
// count.
func ExtractOutputFiles(sandboxName, remoteDir, localDir string, quiet bool) ([]string, error) {
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating local output dir: %w", err)
	}

	root, err := os.OpenRoot(localDir)
	if err != nil {
		return nil, fmt.Errorf("opening output root: %w", err)
	}
	defer root.Close()

	stdout, stderr, exitCode, err := Exec(sandboxName,
		fmt.Sprintf("find %s -type f 2>/dev/null || true", remoteDir),
		10*time.Second,
	)
	if err != nil {
		return nil, fmt.Errorf("listing output files: %w", err)
	}
	// The remote command ends in "|| true", so a non-zero exit can only come
	// from openshell itself (e.g. exec refused for a sandbox that is not Ready).
	if exitCode != 0 {
		return nil, fmt.Errorf("listing output files: exit %d: %s", exitCode, strings.TrimSpace(stderr))
	}

	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return nil, nil
	}
	lines := strings.Split(trimmed, "\n")

	var extracted []string
	listed := 0
	skipped := 0
	skip := func(format string, args ...any) {
		skipped++
		if !quiet {
			fmt.Fprintf(os.Stderr, format, args...)
		}
	}
	defer func() {
		if quiet && skipped > 0 {
			fmt.Fprintf(os.Stderr, "  %d output file(s) skipped or failed to copy\n", skipped)
		}
	}()
	for _, remotePath := range lines {
		remotePath = strings.TrimSpace(remotePath)
		if remotePath == "" {
			continue
		}
		listed++
		relPath := strings.TrimPrefix(remotePath, remoteDir)
		relPath = strings.TrimPrefix(relPath, "/")

		if dir := filepath.Dir(relPath); dir != "." {
			if mkErr := root.MkdirAll(dir, 0o755); mkErr != nil {
				skip("  Skipping (dir rejected): %s: %v\n", relPath, mkErr)
				continue
			}
		}

		// Validate path stays within localDir (kernel-enforced), then remove
		// the probe file so DownloadFile can write the actual content.
		f, createErr := root.Create(relPath)
		if createErr != nil {
			skip("  Skipping (path rejected): %s: %v\n", relPath, createErr)
			continue
		}
		f.Close()

		localPath := filepath.Join(localDir, relPath)
		os.Remove(localPath)

		if dlErr := DownloadFile(sandboxName, remotePath, localPath); dlErr != nil {
			skip("  Failed to copy %s: %v\n", relPath, dlErr)
			continue
		}
		extracted = append(extracted, localPath)
	}

	if listed > 0 && len(extracted) == 0 {
		return nil, fmt.Errorf("copying output files: %d listed, none copied", listed)
	}
	return extracted, nil
}
