package runtime

import (
	"fmt"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/sandbox"
)

// OpenCodeRuntime drives the OpenCode agent runtime (anomalyco/opencode),
// selected with `runtime: opencode` (#6035, unbound-force#510). Bootstrap
// translates the Claude-style agent into an OpenCode agent; Run executes
// `opencode run --format json` and normalizes its ndjson stream.
//
// OpenCode reads AGENTS.md natively, so it needs no ContextBridger. Project
// config discovery is disabled (see launchEnvExports), which also drops project
// AGENTS.md discovery; the run prelude re-attaches it via
// openCodeInstructionsConfig.
type OpenCodeRuntime struct{}

func (OpenCodeRuntime) Name() string { return "opencode" }

// System returns the fallback OTEL GenAI provider identity. OpenCode is
// multi-provider and does not implement ProviderResolver yet (#1935), so the
// system is the runtime itself rather than a model vendor.
func (OpenCodeRuntime) System() string { return "opencode" }

// ConfigDir returns the runner-owned OpenCode config directory
// (OPENCODE_CONFIG_DIR). It lives outside the cloned repo so the target repo
// cannot pre-seed it and a workspace reset does not clear it (#515). No
// ".opencode" suffix is needed: OPENCODE_CONFIG_DIR itself counts as a config
// dir (config/config.ts:425).
//
// As with pi, Bootstrap uploads assets here. This is writable sandbox storage,
// not an OS permission boundary; runner-held digests guard launches.
func (OpenCodeRuntime) ConfigDir() string { return sandbox.SandboxOpenCodeConfig }

func (OpenCodeRuntime) WorkspaceDir() string { return sandbox.SandboxWorkspace }

// EnvExports contains only exports safe to persist in the workspace .env.
// Runner-owned OpenCode controls are set directly at launch, after .env loads.
func (OpenCodeRuntime) EnvExports() []string {
	return []string{
		"export BUN_RUNTIME_TRANSPILER_CACHE_PATH=0",
		"export GOOGLE_APPLICATION_CREDENTIALS",
	}
}

// launchEnvExports pins OpenCode's config discovery to the runner-owned dir.
//
// OPENCODE_CONFIG_CONTENT (Vertex provider + permission policy) and
// GOOGLE_APPLICATION_CREDENTIALS (WIF credential file) come from the harness;
// Run restores their pristine values after reading the agent-writable .env.
// The policy must ALLOW the tools an agent needs: headless
// `opencode run` has no TTY and auto-rejects any permission request config
// does not pre-resolve (run.ts:795-808), so a bare "deny" fails every tool
// call. The native hook adapter additionally checks file-tool write paths.
func (r OpenCodeRuntime) launchEnvExports() []string {
	return []string{
		"unset " + strings.Join(openCodeDangerousEnvVars, " "),
		fmt.Sprintf("export OPENCODE_CONFIG_DIR=%s", r.ConfigDir()),
		// Skip the workspace config walk so a hostile repo's
		// .opencode/opencode.json cannot widen tool permissions.
		"export OPENCODE_DISABLE_PROJECT_CONFIG=true",
		// Skip skill discovery from the workspace and $HOME so a hostile repo
		// cannot inject skills; runner-owned skills under ConfigDir still load.
		"export OPENCODE_DISABLE_EXTERNAL_SKILLS=true",
		"export OPENCODE_DISABLE_DEFAULT_PLUGINS=true",
		"export OPENCODE_DISABLE_MODELS_FETCH=true",
		"export BUN_RUNTIME_TRANSPILER_CACHE_PATH=0",
		"export OPENCODE_CONFIG_CONTENT",        // re-export: Vertex provider + permission policy
		"export GOOGLE_APPLICATION_CREDENTIALS", // re-export: WIF credential file
	}
}

// LaunchEnvExports implements LaunchEnvExporter: the environment names
// buildOpenCodeRunCommand sets beyond EnvExports. The Vertex project
// mapping is always exported, and the opencode process is started with its
// own HOME and trusted PATH as prefix assignments; the location is exported
// only when the composed value is non-empty and is recorded flat anyway:
// runtime_specific asks whether the runtime can set the name, not whether
// every configuration does. TestLaunchEnvExportsMatchLaunchCommands pins
// this list to the launch commands.
func (OpenCodeRuntime) LaunchEnvExports() []string {
	return []string{
		openCodeRuntimeEnv,
		openCodeHookConfigEnv,
		"GOOGLE_CLOUD_PROJECT",
		"GOOGLE_CLOUD_LOCATION",
		"HOME",
		"PATH",
		"OPENCODE_CONFIG_DIR",
		"OPENCODE_DISABLE_PROJECT_CONFIG",
		"OPENCODE_DISABLE_EXTERNAL_SKILLS",
		"OPENCODE_DISABLE_DEFAULT_PLUGINS",
		"OPENCODE_DISABLE_MODELS_FETCH",
		"OPENCODE_CONFIG_CONTENT",
	}
}

// Compile-time interface assertions.
var (
	_ Runtime           = OpenCodeRuntime{}
	_ TranscriptHandler = OpenCodeRuntime{}
	_ DebugLogNamer     = OpenCodeRuntime{}
	_ LaunchEnvExporter = OpenCodeRuntime{}
)
