package runtime

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fullsend-ai/fullsend/internal/pluginformat"
	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/security"
)

// Files PiRuntime.Bootstrap writes under ConfigDir (PI_CODING_AGENT_DIR).
const (
	// piManifestFile carries everything Run and the hook extension need from
	// Bootstrap: Bootstrap and Run are separate calls on a value receiver, so
	// the sandbox is the only state shared between them.
	piManifestFile = "fullsend-manifest.json"
	// piHooksExtensionFile is the embedded pi extension that runs the
	// sandbox hook scripts; loaded explicitly with -e, never auto-discovered
	// (Run passes --no-extensions).
	piHooksExtensionFile = "fullsend-hooks.js"
	// piAgentExtensionFile is the embedded pi extension that provides Claude
	// Code's Agent tool (sub-agents as child pi processes); loaded with -e
	// after the hook adapter when the agent's tools allow it (#6527).
	piAgentExtensionFile = "fullsend-agent.js"
	// piAgentUsageFile is where the Agent extension appends one JSON line
	// per child (model, usage, stop reason); Run folds it into RunMetrics
	// and ExtractTranscripts saves it next to the child session files.
	piAgentUsageFile = "subagents/usage.jsonl"
	// piAppendSystemFile is pi's hook for appending to its default system
	// prompt (packages/coding-agent README "System Prompt"); the agent body
	// goes here rather than SYSTEM.md so pi's tool guidance is kept.
	piAppendSystemFile = "APPEND_SYSTEM.md"
	piSettingsFile     = "settings.json"
	piDebugLogFile     = "pi-debug.log"
)

//go:embed pi_extension/fullsend-hooks.js
var piHooksExtensionJS []byte

//go:embed pi_extension/fullsend-agent.js
var piAgentExtensionJS []byte

// Agent tool defaults written into the manifest for the extension.
const (
	// piAgentThinkingEnv overrides the --thinking level children run at.
	// The default is pi's own "medium", not the parent's "high": the
	// verified pr-review roster at high overran the 20-minute review
	// budget (research, 2026-08-29).
	piAgentThinkingEnv      = "FULLSEND_PI_SUBAGENT_THINKING"
	piAgentDefaultThinking  = "medium"
	piAgentMaxConcurrent    = 4
	piAgentTimeoutSeconds   = 900
	piAgentProbeMaxBytes    = 4096
	piAgentProbeFallbackBin = "pi"
)

// piAgentManifest is the `agent` block of fullsend-manifest.json, read by
// fullsend-agent.js. Absent when the agent's tools: frontmatter leaves out
// Agent/Task, which is also when Run does not load the extension.
type piAgentManifest struct {
	Enabled bool `json:"enabled"`
	// PiBin is the pi binary the Bootstrap probe found ("pi" when it found
	// nothing). Children start through the pi and node the launch pinned
	// instead (piChildLaunchExport).
	PiBin       string `json:"piBin"`
	SessionsDir string `json:"sessionsDir"`
	// Extensions are the -e paths every child gets, in order: the provider
	// extensions present in the image, then the hook adapter when security
	// is enabled. childArgs adds the strict selector separately.
	Extensions []string `json:"extensions"`
	// DeclaredExtensions are the vetted harness plugins inherited by children.
	// The dispatcher rechecks their tree hashes before every child launch.
	DeclaredExtensions []piManifestExtension `json:"declaredExtensions,omitempty"`
	ToolSelector       string                `json:"toolSelector,omitempty"`
	MCPResourceTools   []string              `json:"mcpResourceTools"`
	// ExtensionDigests holds sha256 (hex) digests for runner-written child
	// extensions and the dispatcher: always fullsend-tools.js and
	// fullsend-agent.js, plus hook/repair adapters when used.
	// The dispatcher re-hashes them before every dispatch; see
	// piAgentExtensionDigests for why the vendored ones are absent.
	ExtensionDigests map[string]string `json:"extensionDigests,omitempty"`
	// GatewayConfigDigest is the sha256 (hex) of the inference-gateway.json
	// the runner rendered, set only when an inference gateway run is
	// registered for the sandbox (SetPiGatewayRun). Children load the
	// inference-gateway extension, which reads that file and any
	// inference-gateway.local.json overlay from the agent-writable config
	// dir, so the extension re-checks both before every dispatch, the way
	// it re-checks ExtensionDigests: the launch guard (piGatewayConfigGuard)
	// fires only before the parent starts.
	GatewayConfigDigest string `json:"gatewayConfigDigest,omitempty"`
	// EditRepairExtension is the edit-repair extension's -e path (see
	// pi_edit_repair.go), empty when the children's tool set has no edit.
	// Every child has an explicit --tools list that filters extension tools.
	// Keeping edit-repair out of Extensions avoids loading an unused extension
	// and registering edit unnecessarily: the dispatcher adds it only when
	// the child's --tools list names edit.
	EditRepairExtension string `json:"editRepairExtension,omitempty"`
	// Models maps "default" (the agent's model) and the Claude aliases to
	// pi model specs; the extension translates a child's `model` through
	// it and rejects anything else it cannot serve.
	Models map[string]string `json:"models"`
	// ModelFallbacks maps an alias in Models to the specs a child that
	// asked for it by name falls back to, in order, when the run's Vertex
	// project does not serve the alias's spec (#8426). Only an alias on
	// its built-in default has an entry (piAgentModelFallbacks).
	ModelFallbacks map[string][]string `json:"modelFallbacks,omitempty"`
	// ProviderModels lists the model ids of the providers pi serves without
	// an extension and without a Models entry (google-vertex). The
	// extension accepts a `provider/id` spec only when the id is in this
	// list, so an id the model invented is rejected at dispatch instead of
	// reaching the API as an unknown model.
	ProviderModels map[string][]string `json:"providerModels,omitempty"`
	Thinking       string              `json:"thinking"`
	// Tools is the built-in set a child gets (the parent's, minus
	// Agent/Task); ExploreTools the read-only set for subagent_type Explore.
	ToolMode       string   `json:"toolMode,omitempty"` // default or explicit (empty for older manifests)
	Tools          []string `json:"tools"`
	ExploreTools   []string `json:"exploreTools"`
	MaxConcurrent  int      `json:"maxConcurrent"`
	TimeoutSeconds int      `json:"timeoutSeconds"`
	UsageFile      string   `json:"usageFile"`
	// Personas maps discovered sub-agent persona names to their resolved
	// model spec and tool set. The extension dispatches subagent_type
	// values that name a persona using these specs (#7031).
	Personas map[string]piPersonaManifestEntry `json:"personas,omitempty"`
	// SubagentDefault is the canonicalised agents[].subagents.default spec:
	// the model a child that names no persona runs on when the orchestrator
	// passes no model argument. It outranks the parent's live model, which
	// is the whole point — a repo sets it so children stop inheriting an
	// expensive parent — but an explicit argument still wins (#7031).
	SubagentDefault string `json:"subagentDefault,omitempty"`
	// SubagentDefaultFallbacks are SubagentDefault's fallback specs when
	// subagents.default names an alias with a ModelFallbacks entry.
	SubagentDefaultFallbacks []string `json:"subagentDefaultFallbacks,omitempty"`
	// SkippedPersonas maps a persona file that did not register to the
	// reason, so a dispatch naming it is rejected with that reason.
	SkippedPersonas map[string]string `json:"skippedPersonas,omitempty"`
}

// piManifest is the JSON document at ConfigDir/fullsend-manifest.json.
type piManifest struct {
	AgentName   string `json:"agentName"`
	Description string `json:"description,omitempty"`
	// Model is the agent definition's model; the harness model wins at Run.
	Model string `json:"model,omitempty"`
	// Tools are pi tool names for --tools; nil means the settings.json
	// defaultTools set (piDefaultTools).
	Tools       []string `json:"tools"`
	StrictTools bool     `json:"strictTools"`
	NativeTools []string `json:"nativeTools,omitempty"`
	// BashAllowlist is the Bash(a,b) first-token allowlist from the agent
	// definition. Under Claude Code it is steering, not a security control
	// (ADR 0027: the sandbox is the boundary and tool-level restrictions are
	// bypassable), so by default the extension only logs violations;
	// BashAllowlistMode "enforce" (FULLSEND_PI_BASH_ALLOWLIST=enforce in
	// the runner environment) makes it block.
	BashAllowlist     []string `json:"bashAllowlist"`
	BashAllowlistMode string   `json:"bashAllowlistMode"`
	PiVersion         string   `json:"piVersion,omitempty"`
	// Hooks is nil when the harness has security disabled.
	Hooks *piHooksManifest `json:"hooks"`
	// Extensions are the harness's declared pi extensions as uploaded
	// (ADR 0094). Informational for the hook adapter; Run's preflight uses
	// hashes recomputed from the host, not these.
	Extensions []piManifestExtension `json:"extensions,omitempty"`
	// Agent configures the fullsend-agent.js extension; nil when the Agent
	// tool is not enabled for this agent.
	Agent *piAgentManifest `json:"agent,omitempty"`
}

type piHooksManifest struct {
	Dir    string        `json:"dir"`
	Groups []piHookGroup `json:"groups"`
	// ToolNames maps pi tool names to the Claude names the scripts expect.
	ToolNames map[string]string `json:"toolNames"`
}

type piHookGroup struct {
	Phase   string   `json:"phase"`
	Tools   []string `json:"tools"`
	Scripts []string `json:"scripts"`
}

func (r PiRuntime) piHooksDir() string { return r.ConfigDir() + "/hooks" }

func (r PiRuntime) piManifestPath() string { return r.ConfigDir() + "/" + piManifestFile }

func (r PiRuntime) piSessionsDir() string { return r.ConfigDir() + "/sessions" }

func (r PiRuntime) piAgentUsagePath() string { return r.ConfigDir() + "/" + piAgentUsageFile }

// Bootstrap prepares the runner-owned pi config directory for one agent run:
// agent body as APPEND_SYSTEM.md, locked-down settings.json, skills, the
// hook scripts plus the fullsend hook extension when the harness enables
// security, and the manifest Run reads. It also preflights the pinned pi
// binary so a broken image fails here rather than as a silent zero-turn run.
func (r PiRuntime) Bootstrap(input BootstrapInput) error {
	agentPath := input.AgentPath()
	if agentPath == "" {
		return fmt.Errorf("agent path is required")
	}
	data, err := os.ReadFile(agentPath)
	if err != nil {
		return fmt.Errorf("reading agent definition: %w", err)
	}
	def, err := parsePiAgent(data)
	if err != nil {
		return err
	}
	// Fail fast when the harness-configured agent name does not match the
	// definition's frontmatter name: — the runtime would silently fall back
	// to the default agent, producing an unconstrained run (#6764).
	if err := validateAgentNameMatch(input.AgentName(), def.Name); err != nil {
		return err
	}
	agentName := input.AgentName()
	if agentName == "" {
		agentName = def.Name
	}
	if agentName == "" {
		agentName = strings.TrimSuffix(agentDestName("", agentPath), ".md")
	}

	sandboxName := input.SandboxName()
	cfg := r.ConfigDir()

	// Resolve (and hash) the declared pi extensions before touching the
	// sandbox so a name collision or an unreadable directory fails early.
	extensions, err := piResolveRunPlugins(input.Plugins())
	if err != nil {
		return err
	}

	mkdirCmd := fmt.Sprintf("mkdir -p %s %s %s %s",
		shellQuote(cfg+"/skills"), shellQuote(r.piExtensionsDir()), shellQuote(r.piSessionsDir()), shellQuote(r.piHooksDir()))
	if _, _, _, err := sandbox.Exec(sandboxName, mkdirCmd, 10*time.Second); err != nil {
		return fmt.Errorf("creating pi config dirs: %w", err)
	}

	// Emit deprecation warnings for cross-vendor model alias overrides (#7031).
	warnCrossVendorAliases(input.ModelAliases())

	hooksInput, hooksEnabled := input.(SandboxHooksBootstrap)
	agentTool := piAgentToolEnabled(def)

	// Persona files are discovered here and validated when the manifest is
	// built; the system prompt is written after that so it lists only what
	// actually registered (#7031).
	var personas []piPersona
	var skipped []piSkippedPersona
	if agentTool {
		var err error
		personas, skipped, err = discoverPersonas(input.SkillDirs(), agentName)
		if err != nil {
			return fmt.Errorf("discovering personas: %w", err)
		}
	}

	settings, err := piSettingsJSON()
	if err != nil {
		return err
	}
	// Every file Bootstrap writes goes up in one archive at the end (see
	// sandbox.UploadFiles), in the order it is queued here. Nothing before
	// that point reads one of them back from the sandbox.
	uploads := []sandbox.FileUpload{{Data: settings, RemotePath: cfg + "/" + piSettingsFile}}

	if err := uploadHarnessSkills(sandboxName, cfg+"/skills", input.SkillDirs()); err != nil {
		return err
	}

	// Extensions land under ConfigDir/extensions/<name>/ — a runner-owned
	// path pi does not auto-discover (Run passes --no-extensions and names
	// each one with -e). The host tree hash in the manifest is what Run's
	// preflight recomputes against the sandbox copy.
	for _, in := range pluginsOfKind(input.Plugins(), pluginformat.KindPi) {
		if err := sandbox.Upload(sandboxName, in.Path, r.piExtensionsDir()+"/"+in.SandboxName()); err != nil {
			return fmt.Errorf("copying extension %q: %w", in.SandboxName(), err)
		}
		fmt.Fprintf(os.Stderr, "Extension %q: uploaded to sandbox\n", in.SandboxName())
	}

	for _, in := range pluginsOfKind(input.Plugins(), pluginformat.KindClaude) {
		fmt.Fprintf(os.Stderr, "Plugin %q: skipped — pi does not support Claude plugins (see docs/runtimes.md)\n", in.SandboxName())
	}

	tools, unsupported := piToolsFor(def.Tools)
	if len(unsupported) != 0 {
		for _, name := range unsupported {
			if claude, builtin := claudeToolForPi[name]; builtin {
				return fmt.Errorf("reserved Pi tool name %q: use Claude spelling %q in tools:", name, claude)
			}
			if piReservedUnmappedToolName(name) {
				return fmt.Errorf("reserved Pi tool name %q has no supported Claude spelling", name)
			}
		}
		return fmt.Errorf("pi tool selections must be exact names (MCP selectors may use supported patterns): %q", unsupported)
	}
	// pi's --tools takes whole tool names, and this runtime reads an
	// argument list only on Bash (the first-token allowlist). On an exact
	// extension tool name the entry would grant the whole tool, where an
	// unmapped name granted nothing before exact selection existed, so it
	// is refused. Any other entry runs without its arguments, as it always
	// has on pi. Nothing said so before, so warn.
	nativeArgs, otherArgs := piToolArgSpecs(def.ToolArgSpecs)
	if len(otherArgs) > 0 {
		fmt.Fprintf(os.Stderr, "Warning: tools: arguments on %q are not applied on the pi runtime; each entry is read without them\n", otherArgs)
	}
	if len(nativeArgs) > 0 {
		return fmt.Errorf("pi extension tool selections take no arguments: %q; each entry would grant the whole tool, so remove the arguments or drop the entry", nativeArgs)
	}
	// Children always have an explicit selection, even for a default-mode parent.
	if err := uploadBytes(sandboxName, cfg+"/"+piToolSelectionExtensionFile, piToolSelectionExtensionJS); err != nil {
		return fmt.Errorf("installing tool selector: %w", err)
	}
	// pi's skills are prompt-driven: the system prompt tells the model to
	// `read` a skill's SKILL.md, and that section is only emitted when the
	// read tool is active (system-prompt.ts). An agent that lists Skill or
	// ships skills therefore needs read, even if its tools: omitted Read.
	if tools != nil && (hasTool(def.Tools, "Skill") || len(input.SkillDirs()) > 0) && !hasTool(tools, "read") {
		tools = append(tools, "read")
	}
	manifest := piManifest{
		AgentName:         agentName,
		Description:       def.Description,
		Model:             def.Model,
		Tools:             tools,
		StrictTools:       def.Tools != nil,
		NativeTools:       piNativeToolsFor(def.Tools),
		BashAllowlist:     def.BashAllowlist,
		BashAllowlistMode: piBashAllowlistMode(),
		Extensions:        extensions,
	}

	// The runner-rendered inference-gateway.json (only when an
	// inference.gateway block applies); Run guards its digest.
	uploads = append(uploads, r.piGatewayConfigUploads(sandboxName)...)

	if piEditRepairEnabled(tools) {
		uploads = append(uploads, sandbox.FileUpload{Data: piEditRepairExtensionJS, RemotePath: cfg + "/" + piEditRepairExtensionFile})
	}

	if hooksEnabled {
		hooks := hooksInput.SandboxHookConfig()
		if err := installHookScripts(sandboxName, r.piHooksDir(), hooks); err != nil {
			return err
		}
		// The hook settings, recorded while .env is still exactly what the
		// runner wrote; the launch re-asserts them after .env.
		securityEnv, err := bootstrapHookEnv(sandboxName, hooks)
		if err != nil {
			return err
		}
		if err := appendHookEnv(sandboxName, hooks); err != nil {
			return err
		}
		recordPiHookEnv(sandboxName, securityEnv)
		uploads = append(uploads, sandbox.FileUpload{Data: piHooksExtensionJS, RemotePath: cfg + "/" + piHooksExtensionFile})
		manifest.Hooks = piHooksManifestFor(r.piHooksDir(), hooks)
		if agentTool {
			// The adapter hands the scripts Claude-vocabulary names; the
			// Agent tool's names already are (Task is the legacy alias).
			manifest.Hooks.ToolNames[piAgentToolName] = piAgentToolName
			manifest.Hooks.ToolNames[piAgentToolAlias] = piAgentToolAlias
		}
	}

	if agentTool {
		uploads = append(uploads, sandbox.FileUpload{Data: piAgentExtensionJS, RemotePath: cfg + "/" + piAgentExtensionFile})
		block, err := r.piAgentManifestFor(sandboxName, def, tools, hooksEnabled, input.ModelAliases(), personas, skipped, input.AgentSubagents(), input.ParentModel(), input.OpenAIProviderAttached())
		if err != nil {
			return err
		}
		block.ToolSelector = cfg + "/" + piToolSelectionExtensionFile
		block.DeclaredExtensions = extensions
		block.MCPResourceTools = append([]string{}, piMCPResourceTools...)
		if block.ExtensionDigests == nil {
			block.ExtensionDigests = map[string]string{}
		}
		sum := sha256.Sum256(piAgentExtensionJS)
		block.ExtensionDigests[block.ToolSelector] = piToolSelectionDigest()
		block.ExtensionDigests[cfg+"/"+piAgentExtensionFile] = hex.EncodeToString(sum[:])
		manifest.Agent = block
	}

	var registered []string
	if manifest.Agent != nil {
		registered = registeredPersonaNames(manifest.Agent.Personas)
	}
	uploads = append(uploads, sandbox.FileUpload{
		Data: piAppendSystem(agentName, def, agentTool, registered), RemotePath: cfg + "/" + piAppendSystemFile,
	})

	version, err := piPreflightVersion(sandboxName)
	if err != nil {
		return err
	}
	manifest.PiVersion = version

	manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding pi manifest: %w", err)
	}
	uploads = append(uploads, sandbox.FileUpload{Data: manifestJSON, RemotePath: r.piManifestPath()})
	if err := sandbox.UploadFiles(sandboxName, uploads); err != nil {
		return fmt.Errorf("writing pi settings, extensions, system prompt and manifest: %w", err)
	}
	recordPiManifestHash(sandboxName, manifestJSON)
	return nil
}

// piManifestHashes carries the digest of the manifest Bootstrap wrote from
// Bootstrap to Run. The runner drives both from one process for one
// sandbox (internal/cli/run.go bootstraps, then loops Run), so a package
// map is the seam — no Runtime interface method, and nothing on disk in
// the sandbox for the agent to reach.
//
// Run uses the digest to guard the manifest and exports it for extensions
// that verify the manifest at load time. An explicit tool list or a child
// selector requires this entry. Other runs omit the manifest digest guard
// and export when Bootstrap ran in another process.
var piManifestHashes sync.Map // sandboxName -> hex sha256 of the manifest bytes

func recordPiManifestHash(sandboxName string, manifestJSON []byte) {
	sum := sha256.Sum256(manifestJSON)
	piManifestHashes.Store(sandboxName, hex.EncodeToString(sum[:]))
}

// piManifestHash returns the digest recorded for a sandbox, or "" when
// Bootstrap did not run in this process.
func piManifestHash(sandboxName string) string {
	if v, ok := piManifestHashes.Load(sandboxName); ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// piHookEnvs carries the hook settings Bootstrap recorded (bootstrapHookEnv)
// to Run through the same seam as piManifestHashes, so the launch re-asserts
// them after the agent-writable .env. The hook adapter and every sub-agent
// inherit the launch environment (childEnv copies it), so the one export
// covers them all.
var piHookEnvs sync.Map // sandboxName -> []hookEnvPair

func recordPiHookEnv(sandboxName string, env []hookEnvPair) {
	piHookEnvs.Store(sandboxName, env)
}

// piHookEnv returns the hook settings recorded for a sandbox, and false when
// Bootstrap did not run in this process — the same case in which the
// manifest guard is not emitted.
func piHookEnv(sandboxName string) ([]hookEnvPair, bool) {
	v, ok := piHookEnvs.Load(sandboxName)
	if !ok {
		return nil, false
	}
	env, ok := v.([]hookEnvPair)
	return env, ok
}

// piBashAllowlistEnv selects how the extension treats a Bash(a,b) allowlist
// violation: "warn" (default, Claude Code parity) or "enforce".
const piBashAllowlistEnv = "FULLSEND_PI_BASH_ALLOWLIST"

func piBashAllowlistMode() string {
	if strings.EqualFold(strings.TrimSpace(os.Getenv(piBashAllowlistEnv)), "enforce") {
		return "enforce"
	}
	return "warn"
}

// piAppendSystem renders the agent definition for APPEND_SYSTEM.md. Claude
// Code shows the agent its own name/description; pi gets the same header so
// prompts that refer to "this agent" still resolve.
//
// personaNames lists the discovered persona names; when non-empty the runtime
// note includes them so the agent knows which subagent_type values are
// available and that it should omit the model argument for persona dispatch.
func piAppendSystem(agentName string, def *piAgentDef, agentTool bool, personaNames []string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "# Agent: %s\n\n", agentName)
	if def.Description != "" {
		b.WriteString(def.Description)
		b.WriteString("\n\n")
	}
	b.WriteString(def.Body)
	b.WriteString("\n")
	if agentTool {
		b.WriteString(piSubagentNote(personaNames))
	} else {
		b.WriteString(piNoSubagentNote)
	}
	return []byte(b.String())
}

// piSubagentNote tells the agent the Agent tool behaves as under Claude
// Code and how parallel dispatch works on pi, so the skills' "dispatch in
// parallel" text maps onto one assistant message with several calls.
//
// When personaNames is non-empty the note lists the registered personas and
// instructs the agent to dispatch by subagent_type (omitting the model
// argument), so persona-based dispatch works automatically without the
// agent having to know which model each persona resolves to.
func piSubagentNote(personaNames []string) string {
	base := "\n## Runtime note\n\n" +
		"This agent runs on the pi runtime (FULLSEND_RUNTIME=pi). The Agent tool (alias Task) " +
		"dispatches sub-agents as under Claude Code: `prompt` (required), `description`, `model` " +
		"(opus, sonnet, haiku, or a provider/id spec available in this run; omit to take this run's " +
		"sub-agent default, else yours) and " +
		"`subagent_type` (`Explore` for a read-only sub-agent). Each call runs to completion and " +
		"returns the sub-agent's final message; to run sub-agents in parallel, make several Agent " +
		"calls in one message. `run_in_background` is accepted and ignored.\n"
	if len(personaNames) == 0 {
		return base
	}
	return base + "\nRegistered sub-agent personas: " + strings.Join(personaNames, ", ") +
		". Dispatch a persona by setting `subagent_type` to the persona name; omit `model` — " +
		"the runner resolves the correct model for each persona.\n"
}

// piNoSubagentNote makes the absence of a sub-agent tool explicit for an
// agent whose tools: frontmatter leaves out Agent/Task, so skills written
// for Claude Code's Agent tool (pr-review, retro) take their single-context
// path deliberately instead of recording a failed dispatch.
const piNoSubagentNote = "\n## Runtime note\n\n" +
	"This agent runs on the pi runtime (FULLSEND_RUNTIME=pi). No sub-agent tool " +
	"(Agent/Task) is available. When a skill says to dispatch sub-agents, execute each " +
	"sub-agent definition yourself, in the listed order, with the same context package, " +
	"and treat each output as that sub-agent's result.\n"

// piAgentManifestFor builds the manifest block for fullsend-agent.js. tools
// is the parent's --tools list (nil for the default set); children get the
// selection minus Agent/Task. Bootstrap calls this only when Agent is enabled,
// so explicit parent lists always contain Agent/Task before removal. A parent
// whose translated list is empty has no dispatcher or child manifest.
//
// personas are the pre-discovered sub-agent personas (from discoverPersonas).
// subagentsCfg is the merged agents[].subagents map from the config, driving
// per-persona model overrides (#7031). openAIProviderAttached is whether the
// run-scoped OpenAI provider was actually created for this run (#7981).
func (r PiRuntime) piAgentManifestFor(sandboxName string, def *piAgentDef, tools []string, hooksEnabled bool, configAliases map[string]string, personas []piPersona, skipped []piSkippedPersona, subagentsCfg map[string]*string, parentModel string, openAIProviderAttached bool) (*piAgentManifest, error) {
	piBin, providerExts, err := piAgentProbe(sandboxName)
	if err != nil {
		return nil, err
	}
	childTools := []string{}
	toolMode := "explicit"
	if tools == nil {
		toolMode = "default"
		childTools = append(childTools, piDefaultTools...)
	} else {
		for _, t := range tools {
			if t != piAgentToolName && t != piAgentToolAlias {
				childTools = append(childTools, t)
			}
		}
	}
	gw := piGatewayRunFor(sandboxName)
	var gatewayIDs []string
	if gw != nil {
		gatewayIDs = gw.ModelIDs
	}
	exts := piAgentProviderExtensions(providerExts, gw != nil)
	hooksExt := r.ConfigDir() + "/" + piHooksExtensionFile
	if hooksEnabled {
		exts = append(exts, hooksExt)
	}
	editRepairExt := r.ConfigDir() + "/" + piEditRepairExtensionFile
	editRepair := piEditRepairEnabled(childTools)
	manifest := &piAgentManifest{
		Enabled:          true,
		PiBin:            piBin,
		SessionsDir:      r.piSessionsDir(),
		Extensions:       exts,
		ExtensionDigests: piAgentExtensionDigests(hooksExt, hooksEnabled, editRepairExt, editRepair),
		Models:           piAgentModels(def.Model, configAliases),
		ModelFallbacks:   piAgentModelFallbacks(configAliases),
		ProviderModels:   piAgentProviderModels(gatewayIDs),
		Thinking:         piAgentThinking(),
		Tools:            childTools,
		ToolMode:         toolMode,
		ExploreTools:     append([]string{}, piExploreTools...),
		MaxConcurrent:    piAgentMaxConcurrent,
		TimeoutSeconds:   piAgentTimeoutSeconds,
		UsageFile:        r.piAgentUsagePath(),
	}
	if editRepair {
		manifest.EditRepairExtension = editRepairExt
	}
	if gw != nil {
		// The same digest piGatewayConfigGuard checks at launch, so the two
		// cannot drift.
		manifest.GatewayConfigDigest = gw.configSum()
	}

	// A pre-configured child — a subagents.<persona> override, subagents.
	// default, or a discovered persona's own frontmatter model: — that
	// resolves to the openai provider is repo-controlled and known before
	// the sandbox starts, unlike a model an Agent call chooses at dispatch
	// time. Admit it into the provider-model allowlist the same way a
	// google-vertex/xai-vertex catalog entry is admitted, but only when the
	// run-scoped OpenAI provider actually attached OPENAI_API_KEY to this
	// sandbox — otherwise the credential a trusted spec implies exists
	// would not (#7981).
	if openAIProviderAttached {
		if ids := piConfiguredOpenAIIDs(personas, subagentsCfg, manifest.Models); len(ids) > 0 {
			manifest.ProviderModels[piOpenAIProvider] = ids
		}
	} else {
		// Without the provider there is no managed OpenAI credential and
		// the launch skips the OpenAI safeguards, so no model-table entry
		// may make an openai child servable: not a models.aliases entry
		// that maps to openai, and not "default" (the agent definition's
		// model) when the run moved the parent off it. A parent that does
		// run on openai has the provider attached, so this never touches
		// it; the extension takes the parent's own spec from pi itself.
		for alias, spec := range manifest.Models {
			if head, _, ok := strings.Cut(spec, "/"); ok && strings.EqualFold(head, piOpenAIProvider) {
				delete(manifest.Models, alias)
			}
		}
	}

	// Resolve per-persona models and the blanket subagents.default (#7031).
	// This runs even when no persona was discovered: `subagents.default`
	// applies to anonymous children (retro dispatches nothing else), and a
	// key naming no persona must be caught rather than silently ignored.
	//
	// Build the trusted spec set first: every value from the models table,
	// every provider-model id (qualified), and the parent's own spec. The
	// resolved persona specs are checked against this set and only then
	// written into the manifest, so a persona can never widen the set that
	// admits it.
	trustedSpecs := piTrustedSpecs(manifest.Models, manifest.ModelFallbacks, manifest.ProviderModels, parentModel, configAliases)

	resolved, defaultSpec, skippedOut, err := resolvePersonaModels(personas, skipped, subagentsCfg, manifest.Models, manifest.ModelFallbacks, trustedSpecs)
	if err != nil {
		return nil, fmt.Errorf("resolving persona models: %w", err)
	}
	if len(resolved) > 0 {
		manifest.Personas = resolved
	}
	if len(skippedOut) > 0 {
		manifest.SkippedPersonas = skippedOut
	}
	manifest.SubagentDefault = defaultSpec
	piApplyChildFallbacks(manifest, personas, subagentsCfg)

	return manifest, nil
}

// piAgentModelFallbacks is the manifest's per-alias child fallback table:
// for each alias on its built-in default (ImplicitFallbackModels), the
// chain's ids on the Anthropic Vertex provider, the provider piAgentModels
// resolves the aliases on. An alias the repo retargets has no entry.
func piAgentModelFallbacks(configAliases map[string]string) map[string][]string {
	out := map[string][]string{}
	for alias := range claudeAliasFallbacks {
		chain := ImplicitFallbackModels(alias, configAliases)
		if len(chain) == 0 {
			continue
		}
		specs := make([]string, len(chain))
		for i, id := range chain {
			specs[i] = piDefaultProvider + "/" + id
		}
		out[alias] = specs
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// piChildAliasFallbacks returns the fallback specs for a child whose model
// was configured as model: the alias's ModelFallbacks entry when model is
// a bare alias name (an "@default"-style suffix dropped), else nil — a
// pinned id or provider/id spec never falls back (#7026).
func piChildAliasFallbacks(m *piAgentManifest, model string) []string {
	base, _, _ := strings.Cut(strings.TrimSpace(model), "@")
	return slices.Clone(m.ModelFallbacks[strings.ToLower(strings.TrimSpace(base))])
}

// piApplyChildFallbacks gives subagents.default and every persona whose
// model was configured as an alias the alias's child fallback chain, so a
// persona asking for sonnet runs on sonnet's fallback when the project
// does not serve sonnet's default (#8426). The specs come from the
// manifest's own ModelFallbacks table.
func piApplyChildFallbacks(m *piAgentManifest, personas []piPersona, subagentsCfg map[string]*string) {
	defaultModel := ""
	if v := subagentsCfg["default"]; v != nil {
		defaultModel = *v
	}
	if m.SubagentDefault != "" {
		m.SubagentDefaultFallbacks = piChildAliasFallbacks(m, defaultModel)
	}
	for _, p := range personas {
		entry, ok := m.Personas[p.Name]
		if !ok || entry.Model == "" {
			continue
		}
		model, _ := piPersonaModelSource(p, subagentsCfg, defaultModel)
		if fb := piChildAliasFallbacks(m, model); len(fb) > 0 {
			entry.Fallbacks = fb
			m.Personas[p.Name] = entry
		}
	}
}

// piAgentExtensionDigests records hook/repair digests. Bootstrap additionally
// records the dispatcher and strict selector digests. Together they cover
// the dispatcher, selector, hook adapter (piHooksGuard's bytes), and edit-repair extension
// (piEditRepairGuard's bytes). The dispatcher digest is present even with
// hooks off and no edit tool. fullsend-agent.js re-hashes all these files
// immediately before every dispatch: the launch guard
// fires once, and nothing else re-verifies the adapter afterwards, so a
// parent with `write` could replace it mid-iteration and dispatch
// children whose adapter runs no hooks and silently skips its own
// manifest-digest check. The map travels inside the manifest, so the
// manifest digest already covers it.
//
// The vendored provider extensions under piVertexExtensionPath /
// piXaiVertexExtensionPath are deliberately absent: the image installs them
// root-owned and read-only outside the config dir, so there is nothing
// there for the agent to rewrite and nothing to re-check.
func piAgentExtensionDigests(hooksExt string, hooksEnabled bool, editRepairExt string, editRepair bool) map[string]string {
	digests := map[string]string{}
	if hooksEnabled {
		sum := sha256.Sum256(piHooksExtensionJS)
		digests[hooksExt] = hex.EncodeToString(sum[:])
	}
	if editRepair {
		sum := sha256.Sum256(piEditRepairExtensionJS)
		digests[editRepairExt] = hex.EncodeToString(sum[:])
	}
	if len(digests) == 0 {
		return nil
	}
	return digests
}

// piAgentModels is the child model table: "default" is the agent
// definition's model translated as Run translates the parent's (honouring
// FULLSEND_PI_PROVIDER; the extension prefers the parent's live model when
// pi reports one), and the Claude aliases always resolve on the Anthropic
// Vertex provider, whatever provider the parent runs on. A persona-style
// "@default" suffix is dropped.
//
// configAliases are the per-repo models.aliases overrides (#6882), merged
// in so a child resolves an alias exactly as the parent does (#7020). An
// override may name its own provider, so each value is resolved the way
// Run resolves the parent's:
//
//	xai/grok-4.6                    → xai-vertex/xai/grok-4.6
//	google-vertex/gemini-3.8-flash  → unchanged
//	claude-sonnet-5                 → anthropic-vertex/claude-sonnet-5
//
// Prefixing an already-qualified value would hand the child
// "anthropic-vertex/google-vertex/…", which names no provider; leaving
// "xai/…" short would name pi's built-in xai provider, which wants
// XAI_API_KEY. translatePiModel is not reused here because it reads
// FULLSEND_PI_PROVIDER, which would re-provider the Claude aliases under
// an xai-vertex parent.
func piAgentModels(defModel string, configAliases map[string]string) map[string]string {
	base, _, _ := strings.Cut(strings.TrimSpace(defModel), "@")
	models := map[string]string{"default": translatePiModel(base, configAliases)}
	for alias, id := range mergedPiModelAliases(configAliases) {
		// piDefaultProvider is never xai-vertex, so a bare id cannot take
		// normalizeXaiVertexModel's provider-env branch.
		if spec, ok := normalizeXaiVertexModel(piDefaultProvider, id); ok {
			models[alias] = spec
			continue
		}
		if strings.Contains(id, "/") {
			models[alias] = id
			continue
		}
		models[alias] = piDefaultProvider + "/" + id
	}
	return models
}

// piGoogleVertexModels are the model ids pi's built-in google-vertex
// provider registers, verbatim from the catalog the pinned pi bundles
// (dist/providers/data/google-vertex.json; re-checked against
// @earendil-works/pi-ai 1.12.0, which dropped the gemini-2.5-* ids).
// Re-check it on a pi bump, the way the Anthropic ids in pi_run.go are:
// diff that data file, not the generated wrapper (0.85.0 changed only the
// data file); a missed entry means this table rejects an id the running pi
// actually serves.
// internal/runtime/testdata/pi/check-vertex-catalog.sh does the diff
// against whatever PI_VERSION the Containerfile pins.
//
// Gemini needs no extension and has no entry in the agent's model table, so
// without a closed list the extension would have to pass any
// "google-vertex/<id>" through — including one the model invented, which
// reaches Vertex as an unknown model and loses the dispatch to a confusing
// error instead of the accepted-forms rejection every other bad spec gets.
var piGoogleVertexModels = []string{
	"gemini-3-flash-preview",
	"gemini-3.1-flash-lite",
	"gemini-3.1-pro-preview",
	"gemini-3.1-pro-preview-customtools",
	"gemini-3.5-flash",
	"gemini-3.5-flash-lite",
	"gemini-3.6-flash",
	"gemini-3.7-flash",
	"gemini-3.8-flash",
	"gemini-4-argon",
	"gemini-4-carbon",
	"gemini-4-hydrogen",
	"gemini-4-neon",
	"gemini-robotics-er-2-preview",
}

// piGoogleVertexUnbundledModels are google-vertex model ids the pinned pi
// does not bundle yet but serves through its custom-model fallback: pi logs
// `Model "<id>" not found for provider "google-vertex". Using custom model
// id.` and sends the id to Vertex as is. Keep this list separate from
// piGoogleVertexModels, which stays an exact copy of pi's bundled catalog;
// an id moves to piGoogleVertexModels once pi bundles it, and
// internal/runtime/testdata/pi/check-vertex-catalog.sh fails until it does.
var piGoogleVertexUnbundledModels = []string{
	"gemini-helium",
}

// piXaiVertexModels are the model ids the vendored xai-vertex extension
// registers (fullsend-ai/pi-xai-vertex, pinned by PI_XAI_VERTEX_VERSION in
// images/sandbox/Containerfile). They carry the publisher segment Vertex
// wants on the wire, so the full spec is "xai-vertex/xai/grok-4.6" — the
// same three-segment form normalizeXaiVertexModel renders for the parent.
// Re-check the list on an extension bump, the way the Gemini ids are
// re-checked on a pi bump.
//
// Grok, like Gemini, has no entry in the agent's model table unless the
// agent itself runs on it, so without this list the extension would have to
// pass any "xai/<id>" through on the provider prefix alone — including one
// the model invented, which reaches Vertex as an unknown model.
var piXaiVertexModels = []string{"xai/grok-4.6"}

// piAgentProviderModels is the manifest's per-provider id allowlist for the
// providers a run can serve without an entry in the agent's model table:
// pi's built-in google-vertex (its bundled catalog plus the ids it serves
// through the custom-model fallback) and the vendored xai-vertex extension.
// The remaining credential-free provider a run can be on (openai) needs no
// list because the extension always accepts the parent's own model spec.
//
// gatewayIDs are the model ids of the rendered inference-gateway.json
// (RenderPiGatewayConfig); they are listed under "gateway" only when an
// inference.gateway block applies, so without one no gateway child is
// admitted.
func piAgentProviderModels(gatewayIDs []string) map[string][]string {
	models := map[string][]string{
		piGoogleVertexProvider: slices.Concat(piGoogleVertexModels, piGoogleVertexUnbundledModels),
		piXaiVertexProvider:    append([]string(nil), piXaiVertexModels...),
	}
	if len(gatewayIDs) > 0 {
		models[piGatewayProvider] = append([]string(nil), gatewayIDs...)
	}
	return models
}

// piAgentThinking is the children's --thinking level: the env override when
// it names a pi level, else piAgentDefaultThinking.
func piAgentThinking() string {
	level := strings.TrimSpace(os.Getenv(piAgentThinkingEnv))
	if level == "" {
		return piAgentDefaultThinking
	}
	if !piThinkingLevels[level] {
		fmt.Fprintf(os.Stderr, "%s=%q is not a pi thinking level; sub-agents run at --thinking %s\n", piAgentThinkingEnv, sanitizeOutput(level), piAgentDefaultThinking)
		return piAgentDefaultThinking
	}
	return level
}

// piAgentProbeCommand resolves, inside the sandbox, the pi binary children
// run and which vendored provider extension directories the image has:
// one line for the binary, then one per existing directory.
func piAgentProbeCommand() string {
	return "command -v pi; for d in " + shellQuote(piVertexExtensionPath) + " " + shellQuote(piXaiVertexExtensionPath) +
		" " + shellQuote(piInferenceGatewayExtensionPath) +
		`; do test -d "$d" && echo "$d"; done; true`
}

// parsePiAgentProbe reads the probe output. Only the known provider
// extension paths are accepted as extensions; a missing binary line falls
// back to PATH lookup when the child is spawned. The inference-gateway
// path is reported like the others; piAgentManifestFor drops it unless an
// inference.gateway block applies.
func parsePiAgentProbe(stdout string) (piBin string, exts []string) {
	piBin = piAgentProbeFallbackBin
	binSeen := false
	for _, line := range strings.Split(stdout, "\n") {
		// Per line: sanitizeOutput folds newlines, so it must not see the
		// whole probe output.
		line = strings.TrimSpace(sanitizeOutput(line))
		switch {
		case line == "":
		case line == piVertexExtensionPath || line == piXaiVertexExtensionPath || line == piInferenceGatewayExtensionPath:
			// When `command -v pi` printed nothing the first line is an
			// extension path; never mistake it for the binary.
			exts = append(exts, line)
		case !binSeen:
			piBin = line
			binSeen = true
		}
	}
	return piBin, exts
}

func piAgentProbe(sandboxName string) (string, []string, error) {
	stdout, _, _, err := sandbox.Exec(sandboxName, piAgentProbeCommand(), 10*time.Second)
	if err != nil {
		return "", nil, fmt.Errorf("probing pi for sub-agents: %w", err)
	}
	if len(stdout) > piAgentProbeMaxBytes {
		stdout = stdout[:piAgentProbeMaxBytes]
	}
	piBin, exts := parsePiAgentProbe(stdout)
	return piBin, exts, nil
}

// piDefaultTools is the built-in tool set activated when the agent lists
// no tools: pi 0.84.x itself starts with only read, bash, edit and write
// (packages/coding-agent/src/core/sdk.ts defaultActiveToolNames — grep,
// find and ls are registered but inactive), which left the search tools
// unavailable to every agent without `tools:` frontmatter. The sandbox
// image ships rg and fd for grep/find (images/sandbox/Containerfile).
var piDefaultTools = []string{"read", "bash", "edit", "write", "grep", "find", "ls"}

// piSettingsJSON is the locked-down global settings for the sandbox run.
// defaultProjectTrust "never" means a repo-owned .pi/ (settings, extensions,
// SYSTEM.md) is never loaded in non-interactive modes; skills as slash
// commands are irrelevant headless; retry/compaction stay on so a transient
// provider error or a long session does not end the run
// (parsePiStream models both). defaultTools activates every non-Windows
// built-in (see piDefaultTools; pi also ships powershell); --tools, when
// Run emits it, still replaces this.
//
// The retry block raises both of pi's retry layers above their defaults
// (#7191): the provider layer retries one request and honours Retry-After
// (off unless maxRetries is set); the session layer re-sends the turn with
// 2/4/8/.../256 s backoff. Worst case without Retry-After is about 12 min;
// with it, the iteration timeout is the bound. The numbers and trade-offs
// are in docs/contributing/runtime-implementation.md.
func piSettingsJSON() ([]byte, error) {
	settings := map[string]any{
		"defaultProjectTrust": "never",
		"quietStartup":        true,
		"enableSkillCommands": false,
		"defaultTools":        piDefaultTools,
		"retry": map[string]any{
			"enabled":     true,
			"maxRetries":  8,
			"baseDelayMs": 2000,
			"provider": map[string]any{
				"maxRetries":      6,
				"maxRetryDelayMs": 60000,
			},
		},
		"compaction": map[string]any{"enabled": true},
	}
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encoding pi settings: %w", err)
	}
	return data, nil
}

func piHooksManifestFor(hooksDir string, hooks security.SandboxHookConfig) *piHooksManifest {
	m := &piHooksManifest{Dir: hooksDir, Groups: []piHookGroup{}, ToolNames: maps.Clone(claudeToolForPi)}
	// Every plan group is written, including PostToolUseFailure: the adapter
	// only asks for PreToolUse/PostToolUse, and pi's tool_result event already
	// covers failed calls, so that group maps onto nothing there. The adapter
	// also keeps its own spawn timeout rather than reading one from here.
	for _, g := range security.HookPlan(hooks) {
		m.Groups = append(m.Groups, piHookGroup{
			Phase:   string(g.Phase),
			Tools:   append([]string(nil), g.Tools...),
			Scripts: append([]string(nil), g.Scripts...),
		})
	}
	return m
}

// piPreflightVersion runs `pi --version` in the sandbox. Failure here means
// the pinned binary is missing or broken in the image, which is reported
// before any iteration rather than as an empty transcript.
func piPreflightVersion(sandboxName string) (string, error) {
	stdout, stderr, exitCode, err := sandbox.Exec(sandboxName, "pi --version", 30*time.Second)
	if err != nil {
		return "", fmt.Errorf("pi preflight: %w", err)
	}
	if exitCode != 0 {
		return "", fmt.Errorf("pi preflight: `pi --version` exited %d: %s", exitCode, strings.TrimSpace(sanitizeOutput(stderr)))
	}
	version := strings.TrimSpace(stdout)
	if i := strings.LastIndexByte(version, '\n'); i >= 0 {
		version = strings.TrimSpace(version[i+1:])
	}
	return sanitizeOutput(version), nil
}

// uploadBytes writes data to remotePath in the sandbox through a temp file.
func uploadBytes(sandboxName, remotePath string, data []byte) error {
	tmp, err := os.CreateTemp("", "fullsend-runtime-*")
	if err != nil {
		return fmt.Errorf("creating temp file: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("writing temp file: %w", err)
	}
	tmp.Close()
	return sandbox.UploadFile(sandboxName, tmp.Name(), remotePath)
}

// piManifestMaxBytes bounds the manifest read back through exec stdout; a
// real manifest is a few KiB.
const piManifestMaxBytes = 1 << 20

// readPiManifest fetches the manifest Bootstrap wrote.
func readPiManifest(sandboxName, manifestPath string) (*piManifest, error) {
	stdout, stderr, exitCode, err := sandbox.Exec(sandboxName, "cat "+shellQuote(manifestPath), 10*time.Second)
	if err != nil {
		return nil, fmt.Errorf("reading pi manifest: %w", err)
	}
	if exitCode != 0 {
		return nil, fmt.Errorf("reading pi manifest: exit %d: %s (was Bootstrap run?)", exitCode, strings.TrimSpace(sanitizeOutput(stderr)))
	}
	if len(stdout) > piManifestMaxBytes {
		return nil, fmt.Errorf("reading pi manifest: %d bytes exceeds the %d-byte limit", len(stdout), piManifestMaxBytes)
	}
	var m piManifest
	if err := json.Unmarshal([]byte(stdout), &m); err != nil {
		return nil, fmt.Errorf("decoding pi manifest: %w", err)
	}
	return &m, nil
}
