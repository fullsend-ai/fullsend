package runtime

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/security"
)

//go:embed opencode_plugin/fullsend-hooks.ts
var openCodeHookAdapter []byte

const openCodeHookConfigEnv = "FULLSEND_OPENCODE_HOOK_CONFIG"
const openCodeHookRuntimeVersion = "1.19.1"

// openCodeSDKDir is image-owned so an earlier sandbox iteration cannot replace
// the SDK that OpenCode loads before the hook plugin can enforce policy.
const openCodeSDKDir = "/usr/local/share/opencode-sdk"

// The configuration travels from Bootstrap to Run on the runner, and from Run
// to the plugin through a reasserted environment variable, never a sandbox file.
// The plugin snapshots it once; nested Task sessions use the same policy.
type openCodeHookConfig struct {
	Dir              string                  `json:"dir"`
	Workspace        string                  `json:"workspace"`
	Python           string                  `json:"python"`
	Env              map[string]string       `json:"env"`
	Groups           []security.HookGroup    `json:"groups"`
	Digests          map[string]string       `json:"digests"`
	ShellHome        string                  `json:"shellHome"`
	Tools            []string                `json:"tools"`
	BashAllowlist    []string                `json:"bashAllowlist"`
	BashBuiltins     []string                `json:"bashBuiltins"`
	BashSafeBuiltins []string                `json:"bashSafeBuiltins"`
	Permission       map[string]any          `json:"permission"`
	Activation       *openCodeHookActivation `json:"activation,omitempty"`
	// Restore is the trusted config the adapter's config hook puts back over
	// the startup barrier (openCodeBarrierConfig).
	Restore *openCodeConfigRestore `json:"restore,omitempty"`
}

// openCodeConfigRestore holds the trusted values of the keys the barrier
// replaces. A null value means the trusted config did not set the key.
type openCodeConfigRestore struct {
	Permission       json.RawMessage `json:"permission"`
	EnabledProviders json.RawMessage `json:"enabled_providers"`
}

// openCodeBarrierProvider matches no provider, so with the barrier in place
// OpenCode resolves no model and sends no request.
const openCodeBarrierProvider = "fullsend-hook-barrier"

// openCodeBarrierConfig returns a hooked run's OPENCODE_CONFIG_CONTENT: no
// usable provider, plus a deny-all permission as defence in depth (agent
// frontmatter permission merges after it, so the provider sentinel is what
// holds). Only the adapter's config hook restores the trusted values, so a run
// whose adapter never loads cannot reach a model: provider/provider.ts reads
// config after plugin config hooks (verified on OpenCode 1.19.1 by the native
// hook probe's healthy and load-failure scenarios; re-verify on an upgrade).
func openCodeBarrierConfig(content string) (string, *openCodeConfigRestore, error) {
	var config map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &config); err != nil || config == nil {
		return "", nil, fmt.Errorf("building the OpenCode startup barrier: invalid OPENCODE_CONFIG_CONTENT")
	}
	var permission map[string]json.RawMessage
	if err := json.Unmarshal(config["permission"], &permission); err != nil || len(permission) == 0 {
		return "", nil, fmt.Errorf("building the OpenCode startup barrier: OPENCODE_CONFIG_CONTENT has no permission object")
	}
	// OpenCode folds `tools` into the permission it loads, which the restore
	// then replaces (validateOpenCodeTrustedEnv rejects it first).
	if _, ok := config["tools"]; ok {
		return "", nil, fmt.Errorf("building the OpenCode startup barrier: %s", openCodeToolsKeyError)
	}
	restore := &openCodeConfigRestore{Permission: config["permission"], EnabledProviders: config["enabled_providers"]}
	config["permission"] = json.RawMessage(`{"*":"deny"}`)
	config["enabled_providers"] = json.RawMessage(`["` + openCodeBarrierProvider + `"]`)
	data, err := json.Marshal(config)
	if err != nil {
		return "", nil, fmt.Errorf("building the OpenCode startup barrier: %w", err)
	}
	return string(data), restore, nil
}

// openCodeHookActivation is a runner-held, per-iteration challenge. The
// adapter writes its token only when OpenCode loads it; Run verifies it after
// the process exits. The adapter clears the configuration from ordinary tool
// subprocess environments, but same-UID processes can still inspect it via
// /proc. This confirms loading but does not close that disclosure or the
// tracked same-user TOCTOU gap.
type openCodeHookActivation struct {
	Path  string `json:"path"`
	Token string `json:"token"`
}

func openCodeHookPolicy(dir, workspace string, def *piAgentDef, rules []openCodePermissionRule) *openCodeHookConfig {
	record := openCodePermissionRecord(def.Tools)
	if def.Tools == nil {
		record["*"] = "allow"
		for _, tool := range openCodeAllToolIDs {
			record[tool] = "allow"
		}
	}
	return &openCodeHookConfig{
		Dir: dir, Workspace: workspace, Env: map[string]string{},
		Groups: []security.HookGroup{}, Digests: map[string]string{},
		Tools: def.Tools, BashAllowlist: def.BashAllowlist,
		BashBuiltins: openCodeBashBuiltins(), BashSafeBuiltins: openCodeBashSafeBuiltins(),
		Permission: intersectPermissionRecord(record, rules),
	}
}

// installOpenCodeHooks resets and fills the hook directories and uploads the
// hook adapter together with agentUpload, Bootstrap's agent definition, in one
// archive.
func (r OpenCodeRuntime) installOpenCodeHooks(input BootstrapInput, def *piAgentDef, rules []openCodePermissionRule, agentUpload sandbox.FileUpload) (*openCodeHookConfig, error) {
	name := input.SandboxName()
	cfg := openCodeHookPolicy(r.ConfigDir()+"/hooks", sandbox.SandboxWorkspace, def, rules)
	// Match pi's bootstrap deployment instead of introducing image-owned hook
	// storage in this adapter PR. Hash checks detect modification, but they do
	// not eliminate same-user changes between verification and file loading.
	if err := codexExecOK(name, "rm -rf -- "+shellQuote(cfg.Dir)+" && mkdir -p "+shellQuote(cfg.Dir), "resetting OpenCode hook scripts"); err != nil {
		return nil, err
	}
	if hooksInput, enabled := input.(SandboxHooksBootstrap); enabled {
		hooks := hooksInput.SandboxHookConfig()
		if err := installHookScripts(name, cfg.Dir, hooks); err != nil {
			return nil, err
		}
		python, trustedPath, err := hookPreflightInterpreter(name)
		if err != nil {
			return nil, err
		}
		if trustedPath == "" {
			return nil, fmt.Errorf("resolving the PATH for the OpenCode hooks: empty trusted PATH")
		}
		cfg.Python, cfg.Env["PATH"] = python, trustedPath
		env, err := readHarnessHookEnv(name)
		if err != nil {
			return nil, err
		}
		for _, pair := range append(configHookEnv(hooks), env...) {
			cfg.Env[pair.Key] = pair.Value
		}
		traceID, err := readOpenCodeTraceID(name)
		if err != nil {
			return nil, err
		}
		if traceID != "" {
			cfg.Env["FULLSEND_TRACE_ID"] = traceID
		}
		if groups := security.HookPlan(hooks); groups != nil {
			cfg.Groups = groups
		}
		for file, content := range security.HookFiles(hooks) {
			cfg.Digests[file] = codexAssetSHA256(content)
		}
	}
	plugins := r.ConfigDir() + "/" + openCodePluginsDir
	if err := codexExecOK(name, "rm -rf -- "+shellQuote(plugins)+" && mkdir -p "+shellQuote(plugins), "resetting OpenCode hook plugins"); err != nil {
		return nil, err
	}
	adapterUpload := sandbox.FileUpload{Data: openCodeHookAdapter, RemotePath: r.openCodeHooksExtensionPath()}
	if err := sandbox.UploadFiles(name, []sandbox.FileUpload{agentUpload, adapterUpload}); err != nil {
		return nil, fmt.Errorf("installing OpenCode agent definition and hook adapter: %w", err)
	}
	stdout, stderr, code, err := sandbox.Exec(name, `printf '%s' "$HOME"`, 10*time.Second)
	if err != nil || code != 0 || !filepath.IsAbs(strings.TrimSpace(stdout)) {
		return nil, fmt.Errorf("reading OpenCode command HOME: %v (exit %d): %s", err, code, sanitizeOutput(stderr))
	}
	cfg.ShellHome = strings.TrimSpace(stdout)
	if _, err := openCodeHookConfigJSON(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// readOpenCodeTraceID captures the runner-injected value before an agent can
// edit .env. It is not a hook setting shared by the other runtime adapters.
func readOpenCodeTraceID(sandboxName string) (string, error) {
	cmd := EnvDataLoad(sandbox.SandboxWorkspace+"/.env", true) + ` && printf '%s' "${FULLSEND_TRACE_ID:-}"`
	stdout, stderr, exitCode, err := sandbox.Exec(sandboxName, cmd, 10*time.Second)
	if err != nil {
		return "", fmt.Errorf("reading OpenCode trace ID: %w", err)
	}
	if exitCode != 0 {
		return "", fmt.Errorf("reading OpenCode trace ID: exited %d: %s", exitCode, strings.TrimSpace(sanitizeOutput(stderr)))
	}
	return strings.TrimSpace(stdout), nil
}

func openCodeHookConfigJSON(cfg *openCodeHookConfig) (string, error) {
	data, err := json.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("serializing OpenCode hook configuration: %w", err)
	}
	return string(data), nil
}

func openCodeHookGuard(cfg *openCodeHookConfig) string {
	if cfg == nil {
		return "{ echo 'fullsend: OpenCode hook policy not recorded; refusing to run' >&2; exit 97; }"
	}
	r := OpenCodeRuntime{}
	return openCodeHooksGuard(r.openCodeHooksExtensionPath()) + " && " + codexHookScriptsGuard(filepath.Dir(r.openCodeHooksExtensionPath()), map[string]string{
		openCodeHooksExtensionFile: codexAssetSHA256(openCodeHookAdapter),
	}) + " && " + codexHookScriptsGuard(cfg.Dir, cfg.Digests)
}

// openCodeHookGuardCommand pins the utilities that openCodeHookGuard invokes
// when the guard is executed outside the Run command's already-pinned shell.
func openCodeHookGuardCommand(cfg *openCodeHookConfig) string {
	return openCodeUtilityPin() + " && " + openCodeHookGuard(cfg)
}

// Used after .env, before any command-p based guard: shell functions must not
// impersonate builtins/utilities, and loader variables must not reach them.
const openCodeHookFunctionsUnset = "unset -f command test '[' echo printf cut sha256sum find wc stat"

func openCodeHookActivationGuard(activation *openCodeHookActivation) string {
	if activation == nil || activation.Path == "" || activation.Token == "" {
		return "{ echo 'fullsend: OpenCode hook activation was not recorded; detected an unhooked iteration' >&2; exit 99; }"
	}
	return fmt.Sprintf(`{ "$%s" -f %s && "$%s" "$("$%s" %s 2>/dev/null)" = %s || { "$%s" '%%s\n' 'fullsend: OpenCode hook plugin did not activate; detected an unhooked iteration' >&2; exit %d; }; }`,
		openCodeTestVar, shellQuote(activation.Path), openCodeTestVar, openCodeCatVar,
		shellQuote(activation.Path), shellQuote(activation.Token), openCodePrintfVar, openCodeHookActivationMissingExit)
}

func openCodeBashPatterns(allowlist []string) json.RawMessage {
	rules := []openCodePatternRule{{Pattern: "*", Action: "deny"}}
	for _, program := range allowlist {
		rules = append(rules, openCodePatternRule{Pattern: program, Action: "allow"}, openCodePatternRule{Pattern: program + " *", Action: "allow"})
	}
	return openCodePatternMapJSON(rules)
}

func openCodeApplyBashPatterns(permission map[string]any, allowlist []string, rules []openCodePermissionRule) {
	if len(allowlist) == 0 || permission["bash"] == "deny" || permission["bash"] == "ask" {
		return
	}
	// Arbitrary glob intersections cannot in general be represented by one
	// OpenCode pattern map. Keep a trusted pattern map intact; the plugin
	// independently enforces the agent allowlist, including shell composition.
	trusted := trustedRulesFor(rules, "bash")
	if len(trusted) == 0 || (len(trusted) == 1 && trusted[0].Pattern == "*" && trusted[0].Action == "allow") {
		permission["bash"] = openCodeBashPatterns(allowlist)
	}
}

func openCodeHookEnvExport(cfg *openCodeHookConfig) (string, error) {
	data, err := openCodeHookConfigJSON(cfg)
	if err != nil {
		return "", err
	}
	return "export " + openCodeHookConfigEnv + "=" + shellQuote(data), nil
}

// openCodeHookInterpreterConfigured reports whether Bootstrap recorded an
// absolute interpreter path. It does not validate the plan; an empty plan is
// valid when the harness disables every shared hook stage.
func openCodeHookInterpreterConfigured(cfg *openCodeHookConfig) bool {
	return cfg != nil && filepath.IsAbs(cfg.Python)
}

// OpenCode initializes SDK bookkeeping in its global config as well as the
// custom config dir. Restore that cache from the image's installed SDK after
// clearing user-level config overrides, without a registry download.
func (r OpenCodeRuntime) openCodeSDKCacheRestore() string {
	return openCodeSDKCacheRestoreFrom(openCodeSDKDir, r.ConfigDir())
}

func openCodeSDKCacheRestoreFrom(prefix string, configDirs ...string) string {
	dirs := []string{`"$HOME/.config/opencode"`}
	for _, dir := range configDirs {
		dirs = append(dirs, shellQuote(dir))
	}
	return `{ { test -f ` + shellQuote(prefix+"/package.json") + ` && test -f ` + shellQuote(prefix+"/package-lock.json") + ` && test -d ` + shellQuote(prefix+"/node_modules") + `; } || { echo 'fullsend: OpenCode plugin SDK missing; rebuild the sandbox image' >&2; exit 127; }; ` +
		`for dir in ` + strings.Join(dirs, " ") + `; do command -p rm -rf "$dir/node_modules" && command -p mkdir -p "$dir" && command -p rm -f -- "$dir/package.json" "$dir/package-lock.json" && command -p cp ` + shellQuote(prefix+"/package.json") + ` ` + shellQuote(prefix+"/package-lock.json") + ` "$dir/" && command -p ln -s ` + shellQuote(prefix+"/node_modules") + ` "$dir/node_modules" || exit $?; done; }`
}
