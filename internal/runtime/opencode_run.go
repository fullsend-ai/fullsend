package runtime

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"os"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// Model selection. Claude-style aliases (opus, sonnet, ...) map to OpenCode's
// provider/model form; provider/model specs pass through. The default provider
// is the Vertex-backed Anthropic one OPENCODE_CONFIG_CONTENT registers.
const (
	openCodeDefaultProvider = "google-vertex-anthropic"
	openCodeDefaultModel    = "opus"
	// openCodeVertexVersionSuffix is appended to bare ids on
	// openCodeDefaultProvider, whose catalog requires an @version suffix.
	openCodeVertexVersionSuffix = "@default"
	// openCodeProviderEnv overrides the provider prefix for bare model ids.
	openCodeProviderEnv = "FULLSEND_OPENCODE_PROVIDER"
	// openCodeRuntimeEnv tells in-sandbox skills which runtime they are on.
	openCodeRuntimeEnv = "FULLSEND_RUNTIME"
)

var openCodeModelAliases = map[string]string{
	"opus":   "claude-opus-5-5@default",
	"sonnet": "claude-sonnet-5-5@default",
	"haiku":  "claude-haiku-5-5@default",
	"fable":  "claude-fable-5-1@default",
}

// openCodeDocumentedAliases is the set of alias keys the docs and
// config.ValidModelAliasKeys expose. Each must exist in openCodeModelAliases,
// or a live run fails at the first model call.
var openCodeDocumentedAliases = map[string]bool{
	"opus": true, "sonnet": true, "haiku": true, "fable": true,
}

// translateOpenCodeModel resolves the model into OpenCode's --model value:
// aliases map to catalog ids, bare ids get the provider prefix (and @default
// on google-vertex-anthropic when they have no @ suffix), provider/model
// passes through. configAliases overrides openCodeModelAliases per key
// (#6882, models.aliases in .fullsend/config.yaml).
func translateOpenCodeModel(model string, configAliases map[string]string) string {
	provider := strings.TrimSpace(os.Getenv(openCodeProviderEnv))
	if provider == "" {
		provider = openCodeDefaultProvider
	}
	model = strings.TrimSpace(model)
	if model == "" {
		model = openCodeDefaultModel
	}
	// Resolve the alias before the "/" check: an alias may map to a
	// provider/id spec.
	if id, ok := mergedOpenCodeModelAliases(configAliases)[model]; ok {
		model = id
	}
	if strings.Contains(model, "/") {
		return model
	}
	// google-vertex-anthropic catalog ids all carry an @version suffix
	// (#7823), so a bare id such as a models.aliases override
	// (sonnet: claude-sonnet-5) gets @default rather than failing with
	// ProviderModelNotFoundError.
	if provider == openCodeDefaultProvider && !strings.Contains(model, "@") {
		model += openCodeVertexVersionSuffix
	}
	return provider + "/" + model
}

// mergedOpenCodeModelAliases returns a fresh copy of openCodeModelAliases with
// configAliases applied, so callers cannot mutate the package table.
func mergedOpenCodeModelAliases(configAliases map[string]string) map[string]string {
	merged := maps.Clone(openCodeModelAliases)
	maps.Copy(merged, configAliases)
	return merged
}

// openCodeBareModelID strips only the first (provider) segment, like
// piBareModelID, so a publisher-qualified id keeps the rest.
func openCodeBareModelID(spec string) string {
	if _, after, ok := strings.Cut(spec, "/"); ok {
		return after
	}
	return spec
}

// openCodeHooksMissingExit is the exit code when #515's hook plugin adapter is
// expected but missing or its SHA-256 does not match (same as pi's
// piHooksMissingExit).
const openCodeHooksMissingExit = 97

// openCodeHookActivationMissingExit is returned when the iteration has no
// valid activation signal from the hash-checked adapter.
const openCodeHookActivationMissingExit = 99

const (
	openCodeBinaryVar             = "FULLSEND_OPENCODE_BIN"
	openCodeNodeVar               = "FULLSEND_OPENCODE_NODE"
	openCodeTestVar               = "FULLSEND_OPENCODE_TEST_BIN"
	openCodeSHA256Var             = "FULLSEND_OPENCODE_SHA256SUM_BIN"
	openCodeCutVar                = "FULLSEND_OPENCODE_CUT_BIN"
	openCodePrintfVar             = "FULLSEND_OPENCODE_PRINTF_BIN"
	openCodeTeeVar                = "FULLSEND_OPENCODE_TEE_BIN"
	openCodeCatVar                = "FULLSEND_OPENCODE_CAT_BIN"
	openCodeRmVar                 = "FULLSEND_OPENCODE_RM_BIN"
	openCodeConfigContentPinVar   = "FULLSEND_OPENCODE_CONFIG_CONTENT"
	openCodeCredentialsPathPinVar = "FULLSEND_OPENCODE_GOOGLE_APPLICATION_CREDENTIALS"
	openCodeHomePinVar            = "FULLSEND_OPENCODE_HOME"
	openCodePathPinVar            = "FULLSEND_OPENCODE_PATH"
)

// openCodeEnvDataDrop protects the launch pins and prevents .env from
// disabling the required plugin during bootstrap or a later iteration.
var openCodeEnvDataDrop = []string{
	openCodeBinaryVar,
	openCodeNodeVar,
	openCodeTestVar,
	openCodeSHA256Var,
	openCodeCutVar,
	openCodePrintfVar,
	openCodeTeeVar,
	openCodeCatVar,
	openCodeRmVar,
	openCodeConfigContentPinVar,
	openCodeCredentialsPathPinVar,
	openCodeHomePinVar,
	openCodePathPinVar,
	"OPENCODE_PURE",
	"OPENCODE_EXPERIMENTAL*",
}

// Bootstrap captures the initial, trusted OPENCODE_CONFIG_CONTENT before an
// agent runs. Later environment files have no authority over any OPENCODE_ name;
// the runner reconstructs the supported settings from its own policy instead.
var openCodeLaunchEnvDataDrop = append(append([]string(nil), openCodeEnvDataDrop...), "OPENCODE_*")

// Sandbox-side layout. The transcript and the exit-code file live under
// openCodeRunnerSubdir, not output/, so ExtractOutputFiles does not collect
// them and ClearIterationArtifacts wipes them each iteration (a stale rc
// could otherwise mask a prelude failure).
const (
	openCodeOutputSubdir       = "output"
	openCodeRunnerSubdir       = "runner-state"
	openCodeRunRCFile          = "runner-state/opencode-run-rc"
	openCodeHookActivationFile = "runner-state/opencode-hook-activation"
	openCodePromptFile         = "runner-state/opencode-prompt.txt"
)

// openCodeSandboxTranscriptPath is the sandbox file Run tees the --format json
// stream into and ExtractTranscripts downloads.
func openCodeSandboxTranscriptPath() string {
	return sandbox.SandboxWorkspace + "/" + openCodeRunnerSubdir + "/" + openCodeOutputFile
}

// openCodeEffortVariants maps fullsend effort levels to OpenCode's
// provider-specific --variant values. Unmapped levels are dropped with a
// warning because an unrecognized --variant silently has no effect.
var openCodeEffortVariants = map[string]string{
	"low":    "low",
	"medium": "medium",
	"high":   "high",
	"xhigh":  "max", // fullsend's xhigh maps to OpenCode's max
	"max":    "max",
}

// openCodeEffortFor returns the --variant for an effort level, or ("", false)
// when there is none (e.g. "off", "minimal").
func openCodeEffortFor(effort string) (string, bool) {
	v, ok := openCodeEffortVariants[effort]
	return v, ok
}

// buildOpenCodeRunCommand renders the in-sandbox command for one iteration.
// Every interpolated value is shell-quoted because the sandbox receives a
// single `sh -c` string, not an argv array. With hooks enabled
// (params.HooksSettingsPath set or a hook policy recorded during bootstrap),
// the command verifies the adapter's SHA-256 before reading .env and fails
// closed.
func buildOpenCodeRunCommand(params RunParams, agentName string, trustedEnv openCodeTrustedEnv) (string, error) {
	r := OpenCodeRuntime{}
	envFile := sandbox.SandboxWorkspace + "/.env"
	hooksEnabled := params.HooksSettingsPath != "" || trustedEnv.Hooks != nil
	if trustedEnv.Hooks != nil {
		// No usable provider until the adapter's config hook restores the
		// trusted permission and provider settings (openCodeBarrierConfig).
		barrier, restore, err := openCodeBarrierConfig(trustedEnv.ConfigContent)
		if err != nil {
			return "", err
		}
		hooks := *trustedEnv.Hooks
		hooks.Restore = restore
		trustedEnv.ConfigContent, trustedEnv.Hooks = barrier, &hooks
	}

	modelSpec := translateOpenCodeModel(EffectiveModel(params.Model, trustedEnv.AgentModel), params.ModelAliases)

	// The prelude runs in the top-level shell, not the pipe subshell, so the
	// guard's exit 97 is not masked by tee. Joined by && so a failed guard or
	// missing .env short-circuits before opencode runs.
	sandboxTranscript := openCodeSandboxTranscriptPath()
	sandboxTranscriptDir := sandbox.SandboxWorkspace + "/" + openCodeRunnerSubdir
	rcFile := sandbox.SandboxWorkspace + "/" + openCodeRunRCFile

	// The opencode.json that re-attaches AGENTS.md is written after .env is
	// read, overwriting any agent edit to it.
	configJSON := openCodeInstructionsConfig(params.RepoDir)
	configPath := r.ConfigDir() + "/" + openCodeConfigFile
	prelude := []string{
		"cd " + shellQuote(params.RepoDir),
		"&& mkdir -p " + shellQuote(sandboxTranscriptDir) + " " + shellQuote(sandbox.SandboxWorkspace+"/output"),
		"&& " + openCodeBinaryPin(hooksEnabled),
		"&& " + openCodeUtilityPin(),
		"&& " + openCodeTrustedEnvPin(trustedEnv),
	}
	if hooksEnabled {
		// Before .env: that file is agent-writable and could otherwise shadow
		// the guard's tools with functions or a PATH entry.
		prelude = append(prelude, "&& "+openCodeHookGuard(trustedEnv.Hooks))
	}
	prelude = append(prelude,
		// .env is read as data, never sourced (envDataLoad, #8574): no line
		// of it or of an .env.d file runs as shell, and untrusted launch
		// controls (including GOOGLE_SDK_NODE_LOGGING, NODE_DEBUG and
		// BUN_CONFIG_VERBOSE_FETCH) and read-only pins are never taken
		// from it.
		"&& "+envDataLoad(envFile, openCodeLaunchEnvDataDrop...),
		// .env is agent-writable: re-pin config exports, unset injected
		// overrides, and
		// restore the pinned trusted values.
		"&& "+openCodeTrustedEnvRestore(),
		`&& "$`+openCodeRmVar+`" -rf -- `+r.openCodeOverridePaths(false),
		`&& "$`+openCodePrintfVar+`" '%s' `+shellQuote(configJSON)+" > "+shellQuote(configPath),
		"&& "+r.openCodeSDKCacheRestore(),
	)
	if trustedEnv.AgentDefinition != "" {
		// Second layer: redo the override reset after .env and check the
		// agent file restoreOpenCodeAgent verified is unchanged. (Rewriting
		// the file here would exceed openshell's 32 KiB argument limit for a
		// long agent.)
		prelude = append(prelude,
			"&& "+openCodeAgentGuard(trustedEnv.AgentPath, trustedEnv.AgentDefinition),
		)
	}
	prelude = append(prelude,
		// Map fleet env vars to the names the google-vertex-anthropic provider
		// reads; it does not read ANTHROPIC_VERTEX_PROJECT_ID.
		`&& export GOOGLE_CLOUD_PROJECT="${ANTHROPIC_VERTEX_PROJECT_ID:-$GOOGLE_CLOUD_PROJECT}"`,
		"&& "+openCodeCloudLocationExport,
		"&& export "+openCodeRuntimeEnv+"=opencode",
	)
	if hooksEnabled {
		// Re-verify the adapter and export its runner-held hook environment
		// only after untrusted environment handling.
		hookEnv, err := openCodeHookEnvExport(trustedEnv.Hooks)
		if err != nil {
			return "", err
		}
		prelude = append(prelude,
			"&& "+openCodeHookFunctionsUnset,
			"&& "+openCodeHookGuard(trustedEnv.Hooks),
			"&& \"$"+openCodeRmVar+"\" -f -- "+shellQuote(sandbox.SandboxWorkspace+"/"+openCodeHookActivationFile),
			"&& "+hookEnv,
		)
	}

	invocation := []string{
		cliLaunch(openCodeBinaryVar, openCodeNodeVar),
	}
	if params.Debug != "" {
		// Global flags, so they go before `run`; --print-logs sends logs to
		// stderr.
		invocation = append(invocation, "--print-logs", "--log-level", "DEBUG")
	}
	invocation = append(invocation,
		"run",
		"--format json",
		// Without --thinking, reasoning parts are dropped from the stream.
		"--thinking",
	)
	invocation = append(invocation, "--model "+shellQuote(openCodeValidatedArg(modelSpec)))
	if params.Effort != "" {
		if variant, ok := openCodeEffortFor(params.Effort); ok {
			invocation = append(invocation, "--variant "+shellQuote(openCodeValidatedArg(variant)))
		} else {
			fmt.Fprintf(os.Stderr, "Effort %q has no OpenCode --variant equivalent and is ignored\n", params.Effort)
		}
	}
	invocation = append(invocation, "--agent "+shellQuote(openCodeValidatedArg(agentName)))

	// Retry feedback is uploaded separately: putting it in this sh -c
	// argument can exceed OpenShell's 32 KiB limit. OpenCode reads a regular
	// stdin file to EOF without stripping newlines or evaluating its contents.
	if params.Prompt != "" {
		promptPath := sandbox.SandboxWorkspace + "/" + openCodePromptFile
		prelude = append(prelude, "&& "+openCodePromptGuard(promptPath, params.Prompt))
		invocation = append(invocation, "<"+shellQuote(promptPath))
	} else {
		// Close the sandbox exec's open stdin pipe on the first iteration.
		invocation = append(invocation, shellQuote(DefaultAgentPrompt), "</dev/null")
	}
	if params.Debug != "" {
		invocation = append(invocation, "2>>"+shellQuote(sandbox.SandboxWorkspace+"/"+openCodeDebugLogFile))
	}

	// The stream is also tee'd to a sandbox file because ExtractTranscripts
	// downloads it after Run. A bare pipe would report tee's exit code, so
	// opencode's is saved to rcFile and re-raised (POSIX sh, no pipefail in
	// dash). The pipeline only runs if the prelude succeeded, so a stale rc
	// file cannot mask a prelude failure.
	var activation *openCodeHookActivation
	if hooksEnabled && trustedEnv.Hooks != nil {
		activation = trustedEnv.Hooks.Activation
	}
	return strings.Join(prelude, " ") + " && " + openCodeExitPipeline(invocation, rcFile, sandboxTranscript, activation), nil
}

func openCodeExitPipeline(invocation []string, rcFile, transcript string, activation *openCodeHookActivation) string {
	pipeline := "{ " + strings.Join(invocation, " ") + ` ; "$` + openCodePrintfVar + `" '%s\n' "$?" > ` + shellQuote(rcFile) + " ; }" +
		` | "$` + openCodeTeeVar + `" ` + shellQuote(transcript)
	activationGuard := ""
	if activation != nil {
		activationGuard = openCodeHookActivationGuard(activation) + "; "
	}
	// Keep this group on the prelude's && chain, but never put activation
	// verification behind the pipeline or persistence status. The if statements
	// also preserve this ordering when the caller enables shell errexit.
	// Remove any old rc first so a failed write cannot reuse a stale success.
	return `{ "$` + openCodeRmVar + `" -f -- ` + shellQuote(rcFile) + ` || { "$` + openCodePrintfVar + `" '%s\n' 'fullsend: OpenCode exit status could not be reset' >&2; exit 1; }; if ` + pipeline + `; then FULLSEND_OPENCODE_PIPE_RC=0; else FULLSEND_OPENCODE_PIPE_RC=$?; fi; ` +
		`if FULLSEND_OPENCODE_RC="$("$` + openCodeCatVar + `" ` + shellQuote(rcFile) + ` 2>/dev/null)"; then FULLSEND_OPENCODE_RC_READ=0; else FULLSEND_OPENCODE_RC_READ=$?; fi; ` +
		activationGuard +
		`if "$` + openCodeTestVar + `" "$FULLSEND_OPENCODE_PIPE_RC" -ne 0 || "$` + openCodeTestVar + `" "$FULLSEND_OPENCODE_RC_READ" -ne 0; then "$` + openCodePrintfVar + `" '%s\n' 'fullsend: OpenCode transcript or exit status could not be persisted' >&2; exit 1; fi; ` +
		`case "$FULLSEND_OPENCODE_RC" in ''|*[!0-9]*) FULLSEND_OPENCODE_RC=1;; esac; ` +
		`exit "$FULLSEND_OPENCODE_RC"; }`
}

// openCodeBinaryPin is the POSIX sh fragment that records where opencode is,
// held to the trusted-PATH rule; see binaryPin. In the sandbox image opencode
// is an ELF binary, so openCodeNodeVar is pinned empty there.
func openCodeBinaryPin(hooksEnabled bool) string {
	return binaryPin(openCodeBinaryVar, openCodeNodeVar, "opencode", hooksEnabled)
}

// openCodePinnedCommand runs a Bootstrap-time OpenCode command through the
// same trusted-PATH pin that Run uses. Bootstrap must not verify a binary that
// a later iteration cannot safely launch.
func openCodePinnedCommand(env, args string) string {
	return openCodeBinaryPin(false) + " && " + env + cliLaunch(openCodeBinaryVar, openCodeNodeVar) + args
}

// openCodeCloudLocationExport exports GOOGLE_CLOUD_LOCATION only when
// non-empty, otherwise unsets it: JS ?? treats "" as set, so an empty export
// would defeat OpenCode's "global" default.
const openCodeCloudLocationExport = `{ _gcl="${GOOGLE_CLOUD_LOCATION:-$CLOUD_ML_REGION}"; [ -n "$_gcl" ] && export GOOGLE_CLOUD_LOCATION="$_gcl" || unset GOOGLE_CLOUD_LOCATION; }`

func openCodeUtilityPin() string {
	utilities := []struct {
		variable string
		name     string
	}{
		{openCodeTestVar, "test"},
		{openCodeSHA256Var, "sha256sum"},
		{openCodeCutVar, "cut"},
		{openCodePrintfVar, "printf"},
		{openCodeTeeVar, "tee"},
		{openCodeCatVar, "cat"},
		{openCodeRmVar, "rm"},
	}
	assignments := make([]string, 0, len(utilities))
	individualChecks := make([]string, 0, len(utilities))
	for _, utility := range utilities {
		assignments = append(assignments, utility.variable+`=$(for d in /usr/local/bin /usr/bin /bin; do if test -x "$d/`+utility.name+`"; then printf '%s' "$d/`+utility.name+`"; break; fi; done)`)
		individualChecks = append(individualChecks,
			`if ! test -n "$`+utility.variable+`"; then echo 'fullsend: required opencode utility not found: `+utility.name+`' >&2; exit 127; fi`)
	}
	return "readonly " + strings.Join(assignments, " ") + " && " + strings.Join(individualChecks, " && ")
}

func openCodeTrustedEnvPin(env openCodeTrustedEnv) string {
	return "readonly " + openCodeConfigContentPinVar + "=" + shellQuote(env.ConfigContent) + " " +
		openCodeCredentialsPathPinVar + "=" + shellQuote(env.CredentialsPath) + " " +
		openCodeHomePinVar + `="$HOME" ` +
		openCodePathPinVar + `="$PATH"`
}

// openCodeDangerousEnvVars are unset after reading the agent-writable .env
// because they could widen the permission policy, redirect config/auth/db
// paths, or inject code (CWE-15, CWE-426). HOME and PATH are re-pinned
// instead. Keep in sync with upstream config/config.ts and src/plugin.
var openCodeDangerousEnvVars = []string{
	"OPENCODE_PURE",
	"OPENCODE_PERMISSION",
	"OPENCODE_CONFIG",
	"OPENCODE_TUI_CONFIG",
	"OPENCODE_DISABLE_DEFAULT_PLUGINS",
	"OPENCODE_AUTH_CONTENT",
	"OPENCODE_MODELS_URL",
	"OPENCODE_MODELS_PATH",
	"OPENCODE_DB",
	"OPENCODE_TEST_HOME",
	// XDG vars relocate auth.json and other OpenCode state directories.
	"XDG_CONFIG_HOME",
	"XDG_DATA_HOME",
	"XDG_STATE_HOME",
	"XDG_CACHE_HOME",
	// Loader/linker injection vectors, as codex and pi unset.
	"LD_PRELOAD",
	"LD_LIBRARY_PATH",
	"LD_AUDIT",
	"NODE_OPTIONS",
	"NODE_PATH",
	"BUN_OPTIONS",
	"BUN_RUNTIME_TRANSPILER_CACHE_PATH", "BUN_INSTALL_CACHE_DIR",
	"PYTHONPATH", "PYTHONHOME", "PYTHONSTARTUP", "PYTHONUSERBASE",
	"BASH_ENV", "ENV", "SHELL", "CDPATH", "PS4",
}

func openCodeTrustedEnvRestore() string {
	// The loader drops OPENCODE_ assignments, but inherited flags still
	// exist in the launch shell. Its pinned Python emits only valid names,
	// so word splitting here cannot introduce shell syntax or glob patterns.
	names := `import os, re; print(" ".join(k for k in os.environ if k.startswith("OPENCODE_") and re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", k)))`
	return envDataExportsVar + `="$("$` + envDataPythonVar + `" -I -S -c ` + shellQuote(names) + `)"` +
		" && unset $" + envDataExportsVar + " && unset " + envDataExportsVar +
		" && " + strings.Join((OpenCodeRuntime{}).launchEnvExports(), " && ") +
		` && export OPENCODE_CONFIG_CONTENT="$` + openCodeConfigContentPinVar +
		`" GOOGLE_APPLICATION_CREDENTIALS="$` + openCodeCredentialsPathPinVar +
		`" HOME="$` + openCodeHomePinVar +
		`" PATH="$` + openCodePathPinVar + `" && export OPENCODE_DISABLE_DEFAULT_PLUGINS=true BUN_RUNTIME_TRANSPILER_CACHE_PATH=0`
}

// openCodeValidatedArg strips characters outside a safe charset from
// model/effort/agent-name values, as defense in depth behind shellQuote.
// Inputs are already validated upstream, so it strips rather than fails.
// Callers must treat a changed or empty agent name as an error: OpenCode
// would fall back to its default agent.
func openCodeValidatedArg(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case strings.ContainsRune("-_./@ ", r):
			b.WriteRune(r)
		default:
			// Drop control characters and shell metacharacters.
		}
	}
	return b.String()
}

// openCodeHooksGuard is the POSIX sh fragment that exits
// openCodeHooksMissingExit unless the hook adapter exists and matches the
// runner-vetted copy. It calls utilities through readonly absolute paths
// pinned before .env, so PATH or shell functions cannot stand in for them.
func openCodeHooksGuard(hooksExt string) string {
	sum := sha256.Sum256(openCodeHooksExtensionBytes())
	return fmt.Sprintf(`{ "$%s" -f %s && "$%s" "$("$%s" %s | "$%s" -d' ' -f1)" = %s || { "$%s" '%%s\n' 'fullsend: opencode hook adapter missing or modified; refusing to run unhooked' >&2; exit %d; }; }`,
		openCodeTestVar, shellQuote(hooksExt), openCodeTestVar,
		openCodeSHA256Var, shellQuote(hooksExt), openCodeCutVar,
		shellQuote(hex.EncodeToString(sum[:])), openCodePrintfVar, openCodeHooksMissingExit)
}

// openCodeAgentModifiedExit is the exit code of the run command when the
// agent file changed after restoreOpenCodeAgent verified it.
const openCodeAgentModifiedExit = 98

// openCodeAgentGuard fails the run command with openCodeAgentModifiedExit
// unless the agent file still has the runner's content.
func openCodeAgentGuard(agentPath, definition string) string {
	sum := sha256.Sum256([]byte(definition))
	return fmt.Sprintf(`{ "$%s" "$("$%s" %s | "$%s" -d' ' -f1)" = %s || { "$%s" '%%s\n' 'fullsend: opencode agent file changed after .env; refusing to run' >&2; exit %d; }; }`,
		openCodeTestVar, openCodeSHA256Var, shellQuote(agentPath), openCodeCutVar,
		shellQuote(hex.EncodeToString(sum[:])), openCodePrintfVar, openCodeAgentModifiedExit)
}

// openCodePromptModifiedExit identifies a missing or changed retry prompt.
const openCodePromptModifiedExit = 96

// openCodePromptGuard checks the separately uploaded feedback before launch.
// Like the agent guard, it detects changes but retains the same-user race
// between verification and the CLI opening the file.
func openCodePromptGuard(promptPath, prompt string) string {
	sum := sha256.Sum256([]byte(prompt))
	return fmt.Sprintf(`{ "$%s" "$("$%s" %s | "$%s" -d' ' -f1)" = %s || { "$%s" '%%s\n' 'fullsend: opencode prompt missing or modified; refusing to run' >&2; exit %d; }; }`,
		openCodeTestVar, openCodeSHA256Var, shellQuote(promptPath), openCodeCutVar,
		shellQuote(hex.EncodeToString(sum[:])), openCodePrintfVar, openCodePromptModifiedExit)
}

// openCodeHooksExtensionBytes returns the runner-vetted hook adapter bytes the
// guard hashes.
func openCodeHooksExtensionBytes() []byte { return openCodeHookAdapter }

// Run executes one agent iteration and normalizes OpenCode's --format json
// stream into AgentEvents. A stream that reports an error overrides a 0 exit
// code, as in pi.
func (r OpenCodeRuntime) Run(ctx context.Context, params RunParams, printer *ui.Printer, start time.Time, metrics *RunMetrics) (int, error) {
	agentName := params.AgentBaseName
	if agentName == "" {
		return -1, fmt.Errorf("opencode run: agent base name is required")
	}
	if len(params.FallbackModels) > 0 {
		printer.StepWarn(fmt.Sprintf("fallback models %s are not supported on opencode yet and are ignored", sanitizeOutput(strings.Join(params.FallbackModels, ","))))
	}
	trustedEnv, ok := lookupOpenCodeTrustedEnv(params.SandboxName)
	if !ok {
		return -1, fmt.Errorf("opencode run: trusted environment was not recorded during bootstrap")
	}
	if trustedEnv.Hooks == nil || (params.HooksSettingsPath != "" && !openCodeHookInterpreterConfigured(trustedEnv.Hooks)) {
		return -1, fmt.Errorf("opencode run: hook policy was not installed during bootstrap")
	}
	hooks := *trustedEnv.Hooks
	activation, err := newOpenCodeHookActivation()
	if err != nil {
		return -1, fmt.Errorf("opencode run: %w", err)
	}
	hooks.Activation = activation
	trustedEnv.Hooks = &hooks
	cmd, err := buildOpenCodeRunCommand(params, agentName, trustedEnv)
	if err != nil {
		return -1, fmt.Errorf("opencode run: %w", err)
	}
	if trustedEnv.AgentDefinition != "" {
		if err := r.restoreOpenCodeAgent(params.SandboxName, agentName, trustedEnv); err != nil {
			return -1, fmt.Errorf("opencode run: %w", err)
		}
	}
	if params.Prompt != "" {
		if err := uploadBytes(params.SandboxName, sandbox.SandboxWorkspace+"/"+openCodePromptFile, []byte(params.Prompt)); err != nil {
			return -1, fmt.Errorf("opencode run: uploading retry prompt: %w", err)
		}
	}

	// OpenCode's stderr goes to the job log, or at quiet to the stderr file;
	// mask credentials on the way (stderr_redact.go). The fallback watcher
	// stays outside so it matches its marker on the raw text. The flush is
	// deferred after endAgentStderr, so it runs first, before the file is
	// closed.
	agentStderr, endAgentStderr := openAgentStderr(params, printer)
	defer endAgentStderr()
	stderrW := newStderrRedactingWriter(agentStderr)
	defer func() { _ = stderrW.Flush() }()
	fallback := &openCodeFallbackWatcher{w: stderrW}
	stdout, execCmd, cancel, err := sandbox.ExecStreamReader(ctx, params.SandboxName, cmd, params.Timeout, fallback)
	if err != nil {
		return -1, err
	}
	defer cancel()

	// stallKill terminates the agent inside the sandbox, then cancels the
	// sandbox command's own context (derived inside ExecStreamReader) to
	// release the local exec client — see the stallKill doc. The watchdog
	// never touches ctx, which the caller owns.
	stall := startStallWatchdog(params.StallTimeout, printer,
		stallKill(sandbox.Exec, params.SandboxName, os.Stderr, cancel))
	defer stall.stop()

	var reader io.Reader = stdout
	if params.OutputPath != "" {
		f, ferr := os.Create(params.OutputPath)
		if ferr != nil {
			printer.StepWarn(fmt.Sprintf("Failed to create %s: ", params.OutputPath) + ferr.Error())
		} else {
			defer f.Close()
			reader = io.TeeReader(stdout, f)
		}
	}

	handler := params.OnEvent
	if handler == nil {
		renderer := newEventRendererAt(printer, params.ProgressVerbosity)
		handler = renderer.Handle
	}

	modelSpec := translateOpenCodeModel(EffectiveModel(params.Model, trustedEnv.AgentModel), params.ModelAliases)
	// Bare model id, as for Claude Code and pi, so runs group by model.
	metrics.Model = openCodeBareModelID(modelSpec)
	// The stream carries no model metadata, so InitEvent comes from here.
	handler(InitEvent{Model: metrics.Model})

	var lastResult *ResultEvent
	innerHandler := handler
	handler = func(evt AgentEvent) {
		stall.note()
		switch e := evt.(type) {
		case InitEvent:
			// Drop any future parser InitEvent; one was already emitted above.
			return
		case ResultEvent:
			lastResult = &e
			metrics.NumTurns = e.NumTurns
			metrics.TotalCostUSD = e.TotalCostUSD
			metrics.InputTokens = e.InputTokens
			metrics.OutputTokens = e.OutputTokens
			metrics.ReasoningTokens = e.ReasoningTokens
			metrics.CacheCreationInputTokens = e.CacheCreationInputTokens
			metrics.CacheReadInputTokens = e.CacheReadInputTokens
		case ToolUseEvent:
			metrics.ToolCalls.Add(1)
		}
		innerHandler(evt)
	}

	var streamParseErr error
	var malformedLines int
	// stall.note as the line hook: every well-formed stream line — including
	// lines that map to no AgentEvent — resets the silence clock. A tool_use
	// line is written when the call completes or fails (the only states in
	// the recorded fixtures), so a single long tool call is silent, as on
	// codex.
	if _, ml, parseErr := parseOpenCodeStreamLines(reader, handler, stall.note); parseErr != nil {
		fmt.Fprintf(os.Stderr, "  progress parser: %v\n", sanitizeOutput(parseErr.Error()))
		streamParseErr = parseErr
		cancel()
		io.Copy(io.Discard, reader)
	} else {
		malformedLines = ml
	}
	// The stream is over, so no further event can arrive: disarm before Wait
	// so a slow reap is never mistaken for a stall.
	stall.stop()

	waitErr := execCmd.Wait()
	_ = stderrW.Flush()
	exitCode := -1
	if execCmd.ProcessState != nil {
		exitCode = execCmd.ProcessState.ExitCode()
	}
	// A stall is the cause of whatever Wait reports, so it is checked first.
	if stallErr := stall.stalledErr(ctx); stallErr != nil {
		return exitCode, stallErr
	}
	if waitErr != nil && execCmd.ProcessState == nil {
		return exitCode, fmt.Errorf("openshell exec failed: %w", waitErr)
	}
	if !fallback.fellBack && params.Debug != "" {
		// In debug mode stderr goes to the debug log, not the watcher.
		fallback.fellBack = openCodeDebugLogHasFallback(params.SandboxName, r.WorkspaceDir()+"/"+openCodeDebugLogFile)
	}
	if fallback.fellBack {
		return 1, fmt.Errorf("opencode ran its default agent instead of %q; refusing the result", agentName)
	}
	if exitCode == openCodePromptModifiedExit {
		return exitCode, fmt.Errorf("opencode prompt %s missing or modified; refusing to run", sandbox.SandboxWorkspace+"/"+openCodePromptFile)
	}
	if exitCode == openCodeAgentModifiedExit {
		return exitCode, fmt.Errorf("opencode agent file %s changed after .env was read; refusing to run", trustedEnv.AgentPath)
	}
	if exitCode == openCodeHooksMissingExit {
		return exitCode, fmt.Errorf("opencode hook adapter missing or modified in %s; refusing to run unhooked (was Bootstrap run, or did the agent change it?)", r.ConfigDir())
	}
	if exitCode == openCodeHookActivationMissingExit {
		return exitCode, fmt.Errorf("opencode hook plugin did not activate for this iteration; detected an unhooked iteration")
	}

	// A corrupt or truncated stream must not pass as a successful run.
	if exitCode == 0 && streamParseErr != nil {
		printer.StepWarn("opencode exited 0 but the output stream failed to parse: " + sanitizeOutput(streamParseErr.Error()))
		return 1, nil
	}
	if exitCode == 0 && malformedLines > 0 {
		printer.StepWarn(fmt.Sprintf("opencode exited 0 but the output stream contained %d malformed line(s)", malformedLines))
		return 1, nil
	}
	if exitCode == 0 && lastResult != nil && lastResult.IsError {
		msg := lastResult.ErrorMessage
		if msg == "" {
			msg = "subtype " + lastResult.Subtype
		}
		printer.StepWarn(exitedZeroStreamError("opencode", msg, lastResult.Subtype, params.ProgressVerbosity))
		return 1, nil
	}
	return exitCode, nil
}

// openCodeActivationRand is the entropy source for activation tokens; tests
// replace it to exercise the failure path.
var openCodeActivationRand io.Reader = rand.Reader

func newOpenCodeHookActivation() (*openCodeHookActivation, error) {
	token := make([]byte, 32)
	if _, err := io.ReadFull(openCodeActivationRand, token); err != nil {
		return nil, fmt.Errorf("generating hook activation token: %w", err)
	}
	return &openCodeHookActivation{
		Path:  sandbox.SandboxWorkspace + "/" + openCodeHookActivationFile,
		Token: hex.EncodeToString(token),
	}, nil
}

// openCodeOverridePaths lists shell-quoted mutable override paths for callers
// to remove. It excludes the vetted adapter and harness skills.
func (r OpenCodeRuntime) openCodeOverridePaths(withAgentDir bool) string {
	dirs := []string{"agents", "mode", "modes", "tool", "tools", "command", "commands", "plugin", "skill", "opencode.json", "opencode.jsonc"}
	if withAgentDir {
		dirs = append([]string{openCodeAgentDir}, dirs...)
	}
	paths := make([]string, 0, len(dirs)+4)
	for _, p := range dirs {
		paths = append(paths, shellQuote(r.ConfigDir()+"/"+p))
	}
	return strings.Join(append(paths, `"$HOME/.opencode"`, `"$HOME/.config/opencode"`, `"$HOME/.cache/opencode/models.json"`, `"$HOME/.local/share/opencode/auth.json"`), " ")
}

// restoreOpenCodeAgent undoes overrides an earlier iteration could have left:
// it removes openCodeOverridePaths, re-uploads the Bootstrap agent file, and
// verifies it. The run prelude repeats the reset after reading .env.
func (r OpenCodeRuntime) restoreOpenCodeAgent(sandboxName, agentName string, env openCodeTrustedEnv) error {
	if err := codexExecOK(sandboxName, openCodeHookGuardCommand(env.Hooks), "verifying OpenCode hooks before agent restore"); err != nil {
		return err
	}
	if err := codexExecOK(sandboxName, "rm -rf -- "+r.openCodeOverridePaths(true), "clearing OpenCode agent overrides"); err != nil {
		return err
	}
	if err := codexExecOK(sandboxName, r.openCodeSDKCacheRestore(), "restoring OpenCode plugin SDK cache"); err != nil {
		return err
	}
	if err := uploadBytes(sandboxName, env.AgentPath, []byte(env.AgentDefinition)); err != nil {
		return fmt.Errorf("restoring agent definition: %w", err)
	}
	return openCodeVerifyAgent(sandboxName, agentName, r)
}

// openCodeDebugLogHasFallback reports whether the sandbox debug log holds
// OpenCode's default-agent fallback warning. A failed check counts as a
// fallback, so the run fails closed.
func openCodeDebugLogHasFallback(sandboxName, logPath string) bool {
	// grep exits 0 on a match, 1 on none, 2 on an error.
	_, _, exitCode, err := sandbox.Exec(sandboxName,
		"grep -qF -- "+shellQuote(openCodeAgentFallbackMarker)+" "+shellQuote(logPath), 10*time.Second)
	return err != nil || exitCode != 1
}

// ClearIterationArtifacts terminates processes the previous iteration left
// running, then removes its outputs and the debug log so transcripts and
// output files are per-iteration (mirrors PiRuntime.ClearIterationArtifacts).
func (r OpenCodeRuntime) ClearIterationArtifacts(sandboxName string) error {
	clearStrayProcesses(sandbox.Exec, sandboxName, os.Stderr, "the previous iteration")
	clearCmd := fmt.Sprintf("rm -rf %s/output/* %s/%s/* %s",
		shellQuote(r.WorkspaceDir()),
		shellQuote(r.WorkspaceDir()), openCodeRunnerSubdir,
		shellQuote(r.WorkspaceDir()+"/"+openCodeDebugLogFile))
	_, stderr, exitCode, err := sandbox.Exec(sandboxName, clearCmd, 10*time.Second)
	if err != nil {
		return err
	}
	if exitCode != 0 {
		return fmt.Errorf("clearing opencode iteration artifacts: exited %d: %s", exitCode, strings.TrimSpace(sanitizeOutput(stderr)))
	}
	return nil
}

// DebugLogName implements DebugLogNamer.
func (OpenCodeRuntime) DebugLogName() string { return openCodeDebugLogFile }
