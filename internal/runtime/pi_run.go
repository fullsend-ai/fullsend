package runtime

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// Shared with the child dispatcher; the real-pi parity test checks upstream.
//
//go:embed pi_extension/mcp-resource-tools.json
var piMCPResourceJSON []byte

var piMCPResourceTools = func() []string {
	var names []string
	if err := json.Unmarshal(piMCPResourceJSON, &names); err != nil {
		panic(err) // Invalid embedded source data, not runtime input.
	}
	return names
}()

// piMCPResourcePattern accepts resource names and scoped resource patterns,
// not broad wildcards that could accidentally select unrelated tools.
func piMCPResourcePattern(pattern string) bool {
	if !strings.HasPrefix(pattern, "list_mcp_") && !strings.HasPrefix(pattern, "read_mcp_") {
		return false
	}
	matcher := regexp.MustCompile("^" + strings.ReplaceAll(regexp.QuoteMeta(pattern), "\\*", ".*") + "$")
	return slices.ContainsFunc(piMCPResourceTools, matcher.MatchString)
}

// piMCPExclusions closes pi 1.5.0's implicit MCP retention for explicit
// non-MCP selections. Keep in sync with childArgs and the pinned-pi tests.
func piMCPExclusions(tools []string) string {
	if len(tools) == 0 || slices.ContainsFunc(tools, func(s string) bool { return strings.HasPrefix(s, "mcp__") }) {
		return ""
	}
	excluded := []string{"mcp__*"}
	for _, name := range piMCPResourceTools {
		selected := slices.ContainsFunc(tools, func(pattern string) bool {
			matcher := regexp.MustCompile("^" + strings.ReplaceAll(regexp.QuoteMeta(pattern), "\\*", ".*") + "$")
			return matcher.MatchString(name)
		})
		if !selected {
			excluded = append(excluded, name)
		}
	}
	return strings.Join(excluded, ",")
}

// Model selection for pi. The fleet's harnesses name Claude-style aliases
// (opus, sonnet, ...), mapped onto pi's `provider/id` form here; a harness
// or agents: entry may also give `provider/id` directly, and both the
// provider and the final model string can be overridden from the runner
// environment.
//
// The ids come from pi's first-party Anthropic catalog
// (packages/ai/src/providers/data/anthropic.json), which the vendored
// anthropic-vertex extension re-points at Vertex: ids and pricing are
// preserved, while the routing fields and the compat allowlist differ. The
// extension registers the catalog of the *running* pi, so this table tracks
// PI_VERSION — re-check it against the pinned pi's anthropic.json on a
// bump, as "fable" needed when 0.85.0 added claude-fable-5-1 (#6882).
// Whether Vertex then accepts an id is a lifecycle-test item
// (docs/runtimes.md).
const (
	piDefaultProvider = "anthropic-vertex"
	piDefaultModel    = "opus"
	// piXaiVertexProvider is the provider prefix for the xai-vertex extension:
	// used by translatePiModel to normalize short-form xai/ specs and by
	// buildPiRunCommand to gate extension loading and env hygiene.
	piXaiVertexProvider = "xai-vertex"
	// piGoogleVertexProvider is pi's built-in Gemini-on-Vertex provider.
	piGoogleVertexProvider = "google-vertex"
	// piOpenAIProvider is the lowercase provider name used as a gate in
	// buildPiRunCommand. Unlike Vertex providers, OpenAI models use pi's
	// built-in openai provider, which reads OPENAI_API_KEY from the env —
	// the run-scoped OpenShell provider injects a short-lived placeholder.
	piOpenAIProvider = "openai"
	// piProviderEnv replaces the provider prefix applied to bare model ids.
	// The model itself is resolved once by the CLI (--model, FULLSEND_MODEL,
	// or the FULLSEND_PI_MODEL alias on pi; #6526) and arrives in
	// RunParams.Model — the runtime does not read a model env var.
	piProviderEnv = "FULLSEND_PI_PROVIDER"
	// piRuntimeEnv tells skills running inside the sandbox which runtime
	// they are on, so a skill can take a runtime-specific path deliberately.
	piRuntimeEnv = "FULLSEND_RUNTIME"
)

// piModelAliases maps the Claude aliases to the catalog ids this runtime
// defaults to. A default must be an id the running pi's catalog carries
// (see above). opus, sonnet and haiku carry the same ids as
// claudeAliasDefaults, so both Claude-family runtimes default alike
// (#8426); which models a Vertex project serves is that project's own
// Model Garden choice, so each of the three has a built-in fallback chain
// (claudeAliasFallbacks) back to the previous default, and a deployment
// that wants another generation points the alias at it with models.aliases
// in .fullsend/config.yaml (#6882) rather than editing this table.
//
// The defaults and their fallback chains, most preferred first:
//
//	opus:   claude-opus-5-5   → claude-opus-4-6
//	sonnet: claude-sonnet-5-5 → claude-sonnet-4-6
//	haiku:  claude-haiku-5-5  → claude-haiku-4-5
//	fable:  claude-fable-5-1  (no chain)
//
// An id the project does not serve falls back along the chain; an explicit
// FULLSEND_FALLBACK_MODELS replaces the built-in chain, and an alias the
// repo retargets has none (#7026).
var piModelAliases = map[string]string{
	"opus":   "claude-opus-5-5",
	"sonnet": "claude-sonnet-5-5",
	"haiku":  "claude-haiku-5-5",
	"fable":  "claude-fable-5-1",
}

// piDocumentedAliases lists the aliases pi resolves through docs/runtimes/pi.md
// (and docs/runtimes.md). Any alias in this set must have an entry in
// piModelAliases; one that does not is a missing-mapping bug — the bare
// alias is not a pi catalog id and will silently substitute a fallback
// model with the wrong wire id.
var piDocumentedAliases = map[string]bool{"opus": true, "sonnet": true, "haiku": true, "fable": true}

// validatePiModel returns an error if model is a documented alias that has
// no entry in the merged alias table (piModelAliases + configAliases).
// Bare ids and provider/id specs pass through without validation — only
// known aliases are checked, because those are the names that cannot
// resolve as bare ids on pi.
func validatePiModel(model string, configAliases map[string]string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		model = piDefaultModel
	}
	if strings.Contains(model, "/") {
		return nil
	}
	if piDocumentedAliases[model] {
		aliases := mergedPiModelAliases(configAliases)
		if _, ok := aliases[model]; !ok {
			return fmt.Errorf("model alias %q is documented but has no pi mapping; add it to piModelAliases with a catalog id enabled in the fleet's Vertex project, or map it for this repo under models.aliases in .fullsend/config.yaml", model)
		}
	}
	return nil
}

// claudeModelIDPrefix is what makes a resolved alias value same-vendor. The
// four alias keys all name Claude families, so an alias stays "inside its
// family" when it resolves to any Claude id — `sonnet: claude-sonnet-5`
// picks a generation, and `sonnet: claude-opus-4-6` deliberately routes one
// alias at another Claude model, which is a repo's business. What the rule
// forbids is an alias that resolves to another *vendor*, because then every
// log line, cost line and status comment that prints "sonnet" names a model
// from a different family (#7031).
const claudeModelIDPrefix = "claude-"

// warnCrossVendorAliases emits a deprecation warning to stderr for every
// config alias whose value resolves to a non-Claude model. Cross-vendor
// aliases are accepted for now but will become a validation error in a
// future release; a repo that wants a child on another vendor should name
// it under agents[].subagents instead (#7031).
func warnCrossVendorAliases(configAliases map[string]string) {
	for key, val := range configAliases {
		if _, ok := piModelAliases[key]; !ok {
			continue
		}
		// Extract the bare id: strip the provider prefix if present.
		id := val
		if i := strings.LastIndex(val, "/"); i >= 0 {
			id = val[i+1:]
		}
		if strings.HasPrefix(strings.ToLower(id), claudeModelIDPrefix) {
			continue
		}
		fmt.Fprintf(os.Stderr, "Warning: models.aliases.%s=%q resolves to a model outside the Claude family; "+
			"cross-vendor aliases are deprecated and will become a validation error in a future release — "+
			"put the model on the agent's model: or on agents[].subagents instead\n", key, val)
	}
}

// mergedPiModelAliases returns a copy of piModelAliases with per-key
// overrides from configAliases applied. Always a fresh map, so a caller
// can never mutate the package-level table through it.
func mergedPiModelAliases(configAliases map[string]string) map[string]string {
	merged := maps.Clone(piModelAliases)
	maps.Copy(merged, configAliases)
	return merged
}

// translatePiModel resolves the harness/agent model (already overridden by
// the CLI when --model/FULLSEND_MODEL/FULLSEND_PI_MODEL apply) into pi's
// --model value: aliases map to catalog ids, bare ids get the provider
// prefix, provider/id passes through.
//
// configAliases, when non-nil, overrides piModelAliases per key — a repo
// can remap "sonnet" to a different generation without restating "opus"
// (#6882, models.aliases in .fullsend/config.yaml).
//
// Special case: the xai-vertex extension's model ids carry a publisher
// segment ("xai/grok-4.6") because pi sends Model.id on the wire verbatim
// and Vertex wants the publisher-qualified name. Both the short "xai/..."
// spec and a bare id under FULLSEND_PI_PROVIDER=xai-vertex are normalized
// to the three-segment "xai-vertex/xai/..." form. Without that, strings.Cut
// yields provider "xai" (or a two-segment spec the extension does not
// register), the gate in buildPiRunCommand never fires, and the run falls
// through to pi's built-in xai provider which requires XAI_API_KEY.
//
// Matching is case-insensitive throughout, because the gate uses
// strings.EqualFold for the same reason: pi resolves provider prefixes
// case-insensitively, so "XAI/grok-4.6" must not slip past normalization
// and reach the built-in provider with XAI_API_KEY still set.
func translatePiModel(model string, configAliases map[string]string) string {
	provider := strings.TrimSpace(os.Getenv(piProviderEnv))
	if provider == "" {
		provider = piDefaultProvider
	}
	model = strings.TrimSpace(model)
	if model == "" {
		model = piDefaultModel
	}
	// Resolve the alias first, then normalise the *resolved* value: an
	// alias may map to a provider/id spec (config.ValidateModelAliases
	// accepts it), and running the xai normalisation and the "/" passthrough on
	// the alias name instead would re-prefix the spec
	// ("anthropic-vertex/anthropic-vertex/…") and skip the xai-vertex
	// gate in buildPiRunCommand. The alias table is consulted once: a
	// value that is itself an alias key is rejected at config validation.
	if id, ok := mergedPiModelAliases(configAliases)[model]; ok {
		model = id
	}
	if spec, ok := normalizeXaiVertexModel(provider, model); ok {
		return spec
	}
	if strings.Contains(model, "/") {
		return model
	}
	return provider + "/" + model
}

// piModelProvider is the lowercase provider prefix of the pi model spec that
// model resolves to — the value the gates in buildPiRunCommand and
// NeedsOpenAIProvider branch on. pi matches provider prefixes
// case-insensitively, so the prefix is folded here once: otherwise
// "Anthropic-Vertex/..." would run on Vertex with the ANTHROPIC_* unset
// skipped, and "OpenAI/..." would not be recognised as needing the OpenAI
// run-scoped provider.
func piModelProvider(model string, configAliases map[string]string) string {
	provider, _, _ := strings.Cut(translatePiModel(model, configAliases), "/")
	return strings.ToLower(provider)
}

// normalizeXaiVertexModel renders the canonical three-segment spec for the
// xai-vertex provider, or reports false when the input is not for it.
//
// Three inputs reach this provider, and all must land on the same spec:
//
//	"xai/grok-4.6"             (any case)  -> "xai-vertex/xai/grok-4.6"
//	"xai-vertex/xai/grok-4.6"  (any case)  -> "xai-vertex/xai/grok-4.6"
//	"grok-4.6" with FULLSEND_PI_PROVIDER=xai-vertex -> "xai-vertex/xai/grok-4.6"
//
// The third matters because a harness may still select this provider with
// a bare id plus the provider env var (the only way before harness `model:`
// accepted "/", #6570). Left alone it would render the two-segment
// "xai-vertex/grok-4.6", which the extension does not register — pi then
// substitutes a fallback model with the wrong wire id and only warns.
func normalizeXaiVertexModel(provider, model string) (string, bool) {
	const wirePrefix = "xai/"
	head, rest, hasSlash := strings.Cut(model, "/")
	switch {
	case hasSlash && strings.EqualFold(head, piXaiVertexProvider):
		// Already three-segment; re-render so the provider segment is canonical.
		if inner, id, ok := strings.Cut(rest, "/"); ok && strings.EqualFold(inner, "xai") {
			return piXaiVertexProvider + "/" + wirePrefix + id, true
		}
		return piXaiVertexProvider + "/" + wirePrefix + rest, true
	case hasSlash && strings.EqualFold(head, "xai"):
		return piXaiVertexProvider + "/" + wirePrefix + rest, true
	case !hasSlash && strings.EqualFold(provider, piXaiVertexProvider):
		return piXaiVertexProvider + "/" + wirePrefix + model, true
	}
	return "", false
}

// piBareModelID strips the provider prefix from a pi model spec.
// It removes only the first segment (the provider) so that three-segment
// specs like "xai-vertex/xai/grok-4.6" return "xai/grok-4.6" (the wire
// model id) rather than just "grok-4.6".
func piBareModelID(spec string) string {
	if _, after, ok := strings.Cut(spec, "/"); ok {
		return after
	}
	return spec
}

// piThinkingLevels are pi's --thinking values; the harness effort values are
// a subset, so the mapping is identity (docs/runtimes.md config-key table).
var piThinkingLevels = map[string]bool{
	"off": true, "minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true,
}

// piDefaultThinking is passed when the harness sets no effort. pi's own
// default is "medium" (core/defaults.js DEFAULT_THINKING_LEVEL); Claude Code
// runs at "high" on Vertex/API-key, so without this the same agent would
// reason at a lower level on pi. pi maps the level onto Anthropic's adaptive
// effort and clamps it for models without reasoning.
const piDefaultThinking = "high"

// piThinkingFor returns the --thinking level for a harness effort value and
// whether effort was a recognised level; an empty effort yields the default.
func piThinkingFor(effort string) (string, bool) {
	effort = strings.TrimSpace(effort)
	if effort == "" {
		return piDefaultThinking, true
	}
	if piThinkingLevels[effort] {
		return effort, true
	}
	return piDefaultThinking, false
}

// isVertexModelUnavailable reports whether errMsg is a Vertex API error
// indicating that the requested model is not served in the caller's GCP
// project. Two shapes are matched (captured 2026-09-04):
//
//   - 404: "Publisher model `projects/.../publishers/anthropic/models/claude-opus-5` not found"
//   - 403: "Access to this model requires data sharing to be enabled for publisher 'anthropic'"
//
// pi surfaces these as a stream `error` event with errorMessage; the
// runner sees ResultEvent.IsError with the message. Only these two
// shapes trigger the fallback — any other error (auth, quota, network)
// is treated as a hard failure.
func isVertexModelUnavailable(errMsg string) bool {
	lower := strings.ToLower(errMsg)
	if strings.Contains(lower, "publisher model") && strings.Contains(lower, "not found") {
		return true
	}
	if strings.Contains(lower, "data sharing") && strings.Contains(lower, "enabled for publisher") {
		return true
	}
	return false
}

// isPiAliasedModel reports whether model is an alias name (opus, sonnet,
// haiku, fable) as opposed to a pinned explicit id (claude-opus-4-6) or a
// provider/id spec (anthropic-vertex/claude-opus-4-6). Only alias requests
// get the fallback chain; a pinned id that is not served is a configuration
// error and must fail loudly (#7026).
func isPiAliasedModel(model string, configAliases map[string]string) bool {
	model = strings.TrimSpace(model)
	if model == "" {
		model = piDefaultModel
	}
	if strings.Contains(model, "/") {
		return false
	}
	aliases := mergedPiModelAliases(configAliases)
	_, ok := aliases[model]
	return ok
}

// piHooksMissingExit is the exit code the run command uses when the hook
// adapter or manifest is not where Bootstrap put it. pi itself silently
// skips a missing -e path (package-manager.ts resolveLocalExtensionSource
// returns on !existsSync), so without this guard a deleted or renamed
// extension would give a hookless iteration that looks healthy.
const piHooksMissingExit = 97

// piAgentTamperedExit is the exit code of the Agent extension's integrity
// guard. Distinct from piHooksMissingExit so Run can name the artifact that
// actually failed: both guards can be in the command line at once, and one
// code for two of them made the message a list of three things to go and
// check ("hook adapter, Agent extension or manifest").
const piAgentTamperedExit = 94

// piManifestTamperedExit is the exit code of the manifest integrity guard:
// the manifest is not byte-identical to the one Bootstrap wrote. Distinct
// from piHooksMissingExit so Run can name the actual cause.
const piManifestTamperedExit = 95

// piConfigTamperedExit is the exit code of the config-dir integrity guard
// for the openai provider (auth.json or models.json present). Distinct from
// piHooksMissingExit so Run can name the actual cause instead of reporting a
// hook-adapter problem.
const piConfigTamperedExit = 98

// piCredentialSeedFailedExit is the exit code of a failed credential seed
// (PiOpenAIAuthSeed, PiGatewayTokenSeed): the sandbox's placeholder is
// missing or malformed, or the credential file could not be written.
// Distinct from an agent failure so the
// runner can name the cause.
const piCredentialSeedFailedExit = 91

// piSeedExit is the shell `exit` statement of a failed credential seed.
var piSeedExit = "exit " + strconv.Itoa(piCredentialSeedFailedExit)

// piRunSeedsCredential reports whether the run command cmd carries a
// credential seed, so piCredentialSeedFailedExit is attributed to the seed
// only when one ran.
func piRunSeedsCredential(cmd, configDir string) bool {
	return strings.Contains(cmd, PiOpenAIAuthSeed(configDir)) || strings.Contains(cmd, PiGatewayTokenSeed(configDir))
}

// buildPiRunCommand renders the in-sandbox command line. Security-relevant
// flags: --no-approve and defaultProjectTrust "never" keep repo-owned .pi/
// out; --no-extensions with explicit -e means only the runner-vetted
// extensions load; --tools is pi's strict allowlist across built-in and
// extension tools. Whether the hook adapter is loaded is decided from the
// runner's own signal (params.HooksSettingsPath, set when the harness
// enables security — the same signal ClaudeRuntime uses for --settings),
// never from the agent-writable manifest, and the command fails closed if
// the adapter or manifest file is missing. exts are the declared harness
// extensions resolved from the host by Run (piResolveRunPlugins): their
// preflight hash, -e entries and env exports come from there, not from m.
// manifestSum is the digest Bootstrap recorded for the manifest; when it is
// non-empty the command refuses to start pi on a manifest that no longer
// matches it.
func buildPiRunCommand(params RunParams, m *piManifest, exts []piManifestExtension, manifestSum string) string {
	r := PiRuntime{}
	envFile := sandbox.SandboxWorkspace + "/.env"
	hooksEnabled := params.HooksSettingsPath != ""
	hooksExt := r.ConfigDir() + "/" + piHooksExtensionFile
	// The Agent tool is decided from the manifest Bootstrap wrote for this
	// agent definition. Both the extension's code and the manifest it reads
	// are hash-checked below: the manifest names the binary children run,
	// the -e list they load, their tool allowlists and where their usage is
	// recorded, and the config dir is agent-writable between iterations —
	// so an unchecked manifest would let an agent with Write but no Bash
	// (which cannot start pi itself) launch children of its own choosing.
	agentEnabled := m.Agent != nil && m.Agent.Enabled
	agentExt := r.ConfigDir() + "/" + piAgentExtensionFile
	// Decided from the same tool list --tools is built from below, so the
	// extension never registers edit for an agent that was not granted it.
	editRepair := piEditRepairEnabled(m.Tools)
	editRepairExt := r.ConfigDir() + "/" + piEditRepairExtensionFile

	// The agent definition's model is the fallback when the runner resolved
	// none; EffectiveModel is shared with NeedsOpenAIProvider so the launch
	// and the provider decision cannot disagree (#6920).
	model := EffectiveModel(params.Model, m.Model)
	modelSpec := translatePiModel(model, params.ModelAliases)
	// piModelProvider folds the provider prefix case-insensitively (pi
	// matches it the same way), so it is the single source of truth for
	// this gate and for NeedsOpenAIProvider.
	provider := piModelProvider(model, params.ModelAliases)
	vertex := provider == piDefaultProvider
	xaiVertex := provider == piXaiVertexProvider
	// Gemini on Vertex is reachable from the parent's own model or from an
	// Agent-tool child: children spawn pi from this process's environment,
	// so a manifest that admits google-vertex children needs the same
	// project mirror as a google-vertex parent.
	googleVertex := provider == piGoogleVertexProvider ||
		(agentEnabled && len(m.Agent.ProviderModels[piGoogleVertexProvider]) > 0)
	// The openai safeguards below (config-dir guard, placeholder seed,
	// OPENAI_* cleanup) cover the children too: children spawn pi from this
	// process's environment and config dir, so a run whose manifest admits
	// configured openai children needs them under any parent (#7981).
	// Bootstrap lists openai ids only when the provider is attached.
	openai := provider == piOpenAIProvider ||
		(agentEnabled && len(m.Agent.ProviderModels[piOpenAIProvider]) > 0)
	// The gateway route is runner-owned only when an inference.gateway
	// block applies (SetPiGatewayRun). Without one a gateway/ model keeps
	// today's behaviour: no -e, no guard, plugin env untouched, so a
	// harness that loads the extension as a plugin still works. With one,
	// the config guard and the env clear/re-export run on every iteration
	// (children inherit both), and the extension is loaded when the parent
	// or a child (Bootstrap admitted gateway ids) can be on the provider.
	gw := piGatewayRunFor(params.SandboxName)
	gateway := gw != nil && (provider == piGatewayProvider ||
		(agentEnabled && len(m.Agent.ProviderModels[piGatewayProvider]) > 0))

	parts := []string{"cd " + shellQuote(params.RepoDir)}
	// Resolve the pi binary before the agent-writable .env is read and
	// make the name read-only: .env could otherwise put its own pi first on
	// PATH and run agent code after the guards, and the .env read drops an
	// assignment to the pinned name (envDataLoad's extra drop names).
	// The launch below uses the path, which no function or alias can shadow.
	parts = append(parts, "&& "+piBinaryPin(hooksEnabled))
	if m.Tools != nil {
		parts = append(parts, "&& "+piToolSelectionGuard(r.ConfigDir()+"/"+piToolSelectionExtensionFile))
	}
	if hooksEnabled {
		// Before .env: that file is agent-writable and could otherwise
		// shadow the guard's tools with functions or a PATH entry.
		parts = append(parts, "&& "+piHooksGuard(hooksExt, r.piManifestPath()))
	}
	if agentEnabled {
		// Same block: the Agent extension must be byte-identical to the
		// embedded copy before .env can shadow the tools that check it.
		parts = append(parts, "&& "+piAgentGuard(agentExt))
	}
	if editRepair {
		// Same block, same reason as the Agent extension's guard.
		parts = append(parts, "&& "+piEditRepairGuard(editRepairExt))
	}
	if manifestSum != "" {
		// Same block, same reason. The hooks guard above only checks that
		// the manifest exists; this checks that it is the one Bootstrap
		// wrote, and it runs whether or not hooks are enabled.
		parts = append(parts, "&& "+piManifestGuard(r.piManifestPath(), manifestSum))
	}
	if guard := piExtensionsGuard(exts); guard != "" {
		// Same block, same reason: the extension trees are checked against
		// the host hashes before .env can shadow find/sort/sha256sum, and
		// regardless of whether hooks are enabled.
		parts = append(parts, "&& "+guard)
	}
	if openai {
		// Same reason: check the config dir before .env can shadow `test`,
		// then seed pi's auth.json with the placeholder the environment
		// carries before .env can replace OPENAI_API_KEY with another
		// provider's placeholder.
		parts = append(parts, "&& "+piOpenAIConfigGuard(r.ConfigDir()), "&& "+PiOpenAIAuthSeed(r.ConfigDir()))
	}
	if gw != nil {
		// Same block, same reason as the manifest guard: the rendered
		// inference-gateway.json must be the runner's, and no local
		// overlay may sit beside it, before .env can shadow the tools.
		// Then seed the token file with the placeholder the environment
		// carries, before .env can replace INFERENCE_GATEWAY_API_KEY (and
		// before the env clear below removes it), as the openai seed does.
		parts = append(parts,
			"&& "+piGatewayConfigGuard(r.ConfigDir(), gw.configSum()),
			"&& "+PiGatewayTokenSeed(r.ConfigDir()),
		)
	}
	parts = append(parts,
		// .env is read as data, never sourced (envDataLoad, #8498); that
		// also drops LD_PRELOAD, LD_LIBRARY_PATH and LD_AUDIT (#7580).
		"&& "+envDataLoad(envFile, piBinaryVar, piNodeVar, piHookPythonEnv, piHookPathEnv, piChildBinEnv, piChildNodeEnv),
		// First thing after the agent-writable .env, on every provider
		// path: clear the variables that steer the module loaders pi runs
		// under. JITI_ALIAS alone swaps the file behind an `-e` path
		// without touching the source the extension preflight and the hook
		// adapter's checksum hash (see piLoaderEnvNames).
		"&& "+piLoaderEnvUnset(),
		// .env is agent-writable; re-pin the runner-owned locations and the
		// offline switches after it so a rewritten .env cannot move pi's
		// config dir out from under the guards below. JITI_FS_CACHE=false
		// lands here, after the unset above.
		"&& "+strings.Join(r.EnvExports(), " && "),
		"&& export "+piManifestEnv+"="+shellQuote(r.piManifestPath()),
		// The python3 pinned before .env, for the hook adapter's scripts
		// (and every sub-agent's adapter, which inherits it).
		"&& "+piHookPythonExport(),
		"&& "+piHookPathExport(),
		// The pi and node pinned before .env, for the Agent tool's children.
		"&& "+piChildLaunchExport(),
		"&& export "+piRuntimeEnv+"=pi",
		// pi's built-in google-vertex (Gemini) provider resolves credentials
		// from GOOGLE_APPLICATION_CREDENTIALS + GOOGLE_CLOUD_PROJECT +
		// GOOGLE_CLOUD_LOCATION, all required; the fleet exports the region
		// as CLOUD_ML_REGION (what the Anthropic-on-Vertex extension reads)
		// and the project as ANTHROPIC_VERTEX_PROJECT_ID, so mirror them and
		// Gemini on Vertex is just a model name.
		`&& export GOOGLE_CLOUD_LOCATION="${GOOGLE_CLOUD_LOCATION:-$CLOUD_ML_REGION}"`,
	)
	if googleVertex && !vertex {
		// The project mirror is gated on google-vertex so a direct provider
		// keeps an environment free of GCP settings. An explicit
		// GOOGLE_CLOUD_PROJECT still wins. The anthropic-vertex block below
		// already pins GOOGLE_CLOUD_PROJECT for its children, so it is not
		// repeated there.
		parts = append(parts, `&& export GOOGLE_CLOUD_PROJECT="${GOOGLE_CLOUD_PROJECT:-$ANTHROPIC_VERTEX_PROJECT_ID}"`)
	}
	if vertex {
		// Claude-on-Vertex: the vendored extension reads none of these -- it
		// builds its endpoint from the region and takes its credential from
		// ADC -- but pi's built-in anthropic provider is loaded in the same
		// process and discovers ANTHROPIC_AUTH_TOKEN, ANTHROPIC_OAUTH_TOKEN
		// and ANTHROPIC_API_KEY from the environment (env-api-keys), so a
		// stray value in the agent-writable .env would authenticate a
		// direct-to-Anthropic path that never reaches Vertex. The project
		// is pinned to the variable Claude Code on Vertex is driven by, so
		// both runtimes hit the same GCP project regardless of an ambient
		// GOOGLE_CLOUD_PROJECT (the extension reads that one first).
		parts = append(parts,
			"&& unset ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN ANTHROPIC_OAUTH_TOKEN ANTHROPIC_BASE_URL ANTHROPIC_VERTEX_BASE_URL",
			`&& export GOOGLE_CLOUD_PROJECT="${ANTHROPIC_VERTEX_PROJECT_ID:-$GOOGLE_CLOUD_PROJECT}"`,
		)
	}
	if xaiVertex {
		// Grok-on-Vertex: unset XAI_API_KEY so pi's built-in xai provider
		// (which requires the key for xAI's native API) cannot shadow this
		// extension.
		//
		// Default XAI_VERTEX_PROJECT_ID to the fleet's Vertex project so the
		// extension does not fall back to an ambient GOOGLE_CLOUD_PROJECT that
		// may point somewhere else -- but only when the runner has not set it.
		// Each Vertex provider resolves its own project variable
		// (XAI_VERTEX_PROJECT_ID, ANTHROPIC_VERTEX_PROJECT_ID,
		// GOOGLE_CLOUD_PROJECT), so pi happily serves Grok, Claude and Gemini
		// from different projects in one process; overriding an explicit value
		// here would collapse that and leave no way to point Grok at its own
		// project. That matters when Grok is enabled in Model Garden for a
		// different project than Claude -- the call then fails 403
		// PERMISSION_DENIED with nothing to tune.
		parts = append(parts,
			"&& unset XAI_API_KEY",
			`&& export XAI_VERTEX_PROJECT_ID="${XAI_VERTEX_PROJECT_ID:-${ANTHROPIC_VERTEX_PROJECT_ID:-$GOOGLE_CLOUD_PROJECT}}"`,
		)
	}
	if openai {
		// OpenAI via runner-exchanged WIF or static OPENAI_API_KEY: the
		// run-scoped OpenShell provider injects OPENAI_API_KEY as a
		// placeholder, which the seed above put in auth.json for pi to
		// re-read per request. Unset OPENAI_BASE_URL and AZURE_OPENAI_API_KEY
		// so a stray .env cannot redirect traffic or inject a different
		// credential, and clear OPENAI_API_KEY itself so pi's resolution
		// cannot fall through to a value .env planted in the environment.
		// NODE_OPTIONS/NODE_PATH are repeated from piLoaderEnvUnset, which
		// already cleared them for every provider: redundant, kept so this
		// path's credential hygiene reads as one complete list.
		parts = append(parts, "&& unset OPENAI_BASE_URL AZURE_OPENAI_API_KEY OPENAI_API_KEY NODE_OPTIONS NODE_PATH")
		// Config-dir integrity guard, second pass: .env itself could have
		// written auth.json or models.json just now. `unset -f` is a special
		// builtin, which a sourced function cannot shadow, so it restores the
		// real `test` before the check; the first pass (before .env) already
		// caught anything written between iterations. This runs for the
		// openai provider even when hooks are disabled, because the threat is
		// credential leak, not tool misuse.
		parts = append(parts, "&& unset -f test command grep tr sed printf pi", "&& "+piOpenAIConfigGuard(r.ConfigDir()))
	}
	if manifestSum != "" {
		// Second pass, the way piOpenAIConfigGuard has one: .env is
		// agent-writable and could have rewritten the manifest just now,
		// after the first check. `unset -f` is a special builtin, so a
		// function sourced from .env cannot shadow it or survive it.
		//
		// `[` is in the unset list because the guard uses it. Under bash 4.x
		// `unset -f [` is a syntax error, but the sandbox's `sh` is dash
		// (which accepts it) and this line is only ever run through `sh -c`.
		parts = append(parts,
			"&& unset -f test [ command sha256sum cut",
			"&& "+piManifestGuard(r.piManifestPath(), manifestSum),
			// Exported after .env so .env cannot set it (or clear it) and
			// after the guard above so it can only ever carry the digest the
			// guard just matched. The hook adapter checks the manifest
			// against it when it loads — which for a sub-agent is minutes
			// into the iteration, long after this guard ran: without it a
			// parent with `write` could empty hooks.groups mid-iteration and
			// dispatch children whose adapter loads a hookless plan.
			"&& export "+piManifestSumEnv+"="+shellQuote(manifestSum),
		)
	}
	if m.Tools != nil {
		parts = append(parts, "&& unset -f test [ command sha256sum cut", "&& "+piToolSelectionGuard(r.ConfigDir()+"/"+piToolSelectionExtensionFile))
	}
	// Declared extensions' env goes last, which protects nothing on its
	// own: it is exported after the runtime's pins and the provider
	// hygiene, and pi hands its whole environment to every hook script it
	// spawns. The deny-list in internal/harness/plugin_spec.go
	// (reservedPluginEnvKey) is what keeps those names out of an
	// extension's reach; the order just keeps the rendering simple.
	for _, export := range piExtensionEnvExports(exts) {
		parts = append(parts, "&& "+export)
	}
	if gw != nil {
		// Second pass of the gateway config guard (.env could have written
		// the file just now), then the INFERENCE_GATEWAY_* family: the
		// extension merges that env over the file, so it is cleared after
		// .env and after the plugin env above, and only the runner's values
		// are exported again.
		parts = append(parts,
			"&& unset -f test [ command sha256sum cut sed env",
			"&& "+piGatewayConfigGuard(r.ConfigDir(), gw.configSum()),
		)
		parts = append(parts, piGatewayEnvParts(gw)...)
	}
	if hooksEnabled {
		// The hook settings, re-asserted last before the launch from what
		// Bootstrap recorded, so neither .env nor a declared extension's env
		// decides them; a name the runner has no value for is unset. Run
		// refuses to start without a recorded entry, so the command built
		// without one (tests) carries none.
		if env, ok := piHookEnv(params.SandboxName); ok {
			parts = append(parts, "&& "+hookEnvExports(env))
		}
	}
	parts = append(parts,
		"&& "+cliLaunch(piBinaryVar, piNodeVar),
		"--print",
		"--mode json",
		"--no-approve",
		"--no-extensions",
		"--no-prompt-templates",
		"--no-themes",
		"--session-dir "+shellQuote(r.piSessionsDir()),
	)
	if vertex {
		// The interim Claude-on-Vertex provider is only needed for the
		// anthropic-vertex model spec; other providers get pi's built-ins.
		parts = append(parts, "-e "+shellQuote(piVertexExtensionPath))
	}
	if xaiVertex {
		parts = append(parts, "-e "+shellQuote(piXaiVertexExtensionPath))
	}
	if gateway {
		parts = append(parts, "-e "+shellQuote(piInferenceGatewayExtensionPath))
	}
	// The openai provider needs no -e extension and deliberately no
	// --api-key: that flag outranks auth.json in pi's resolution order and
	// would pin the iteration to the placeholder it launched with.
	if hooksEnabled {
		parts = append(parts, "-e "+shellQuote(hooksExt))
	}
	if agentEnabled {
		// After the adapter, so its PreToolUse hooks see Agent calls
		// (Claude Code runs the same hooks on its Agent tool). Children
		// load the strict tool selector to restore inherited active tools.
		parts = append(parts, "-e "+shellQuote(agentExt))
	}
	if editRepair {
		// It registers tools and no tool_call handler, so its place among
		// the runner-owned extensions does not affect the hook order. pi
		// rejects two extensions that register the same tool name
		// regardless of -e order, so a declared extension must not also
		// register edit while this extension is loaded.
		parts = append(parts, "-e "+shellQuote(editRepairExt))
	}
	// Declared extensions come after the hook adapter: pi runs tool_call
	// handlers in -e order and the first block wins, so the adapter's
	// PreToolUse hooks see every call before any declared extension does.
	parts = append(parts, piExtensionArgs(exts)...)
	if m.Tools != nil {
		parts = append(parts, "-e "+shellQuote(r.ConfigDir()+"/"+piToolSelectionExtensionFile))
	}
	if m.Tools != nil {
		tools := m.Tools
		if len(tools) == 0 {
			// An explicit empty selection excludes extension tools too.
			parts = append(parts, "--tools ''")
		} else {
			parts = append(parts, "--tools "+shellQuote(strings.Join(tools, ",")))
			if excluded := piMCPExclusions(tools); excluded != "" {
				parts = append(parts, "--exclude-tools "+shellQuote(excluded))
			}
		}
	}

	parts = append(parts, "--model "+shellQuote(modelSpec))

	level, _ := piThinkingFor(params.Effort)
	parts = append(parts, "--thinking "+shellQuote(level))

	// In --print mode pi reads a non-TTY stdin to EOF as extra input and
	// blocks while the pipe stays open (verified on 0.84.2: an idle pipe
	// hangs, /dev/null proceeds). Close it here so the run never depends on
	// how the sandbox exec wires stdin.
	// The validation loop replaces the prompt on a retry iteration to inject
	// the previous failure (#1050/#6494); every runtime must honour it, or
	// feedback_mode silently degrades to a blind retry.
	prompt := DefaultAgentPrompt
	if params.Prompt != "" {
		prompt = params.Prompt
	}
	parts = append(parts, shellQuote(prompt), "</dev/null")

	if params.Debug != "" {
		// pi has no debug-file flag; in debug mode its stderr goes to the
		// artifact ExtractDebugLog downloads instead of the console.
		parts = append(parts, "2>>"+shellQuote(sandbox.SandboxWorkspace+"/"+piDebugLogFile))
	}
	return strings.Join(parts, " ")
}

// piManifestEnv tells the hook extension where the manifest is.
const piManifestEnv = "FULLSEND_PI_MANIFEST"

// piManifestSumEnv carries the digest of the manifest Bootstrap wrote to
// every process that loads fullsend-hooks.js — the parent and, through the
// environment the Agent extension hands its children, each sub-agent. The
// shell guard only fires once, before pi starts; a child reads the manifest
// at its own start, so this is what keeps a mid-iteration rewrite from
// producing a hookless sub-agent.
const piManifestSumEnv = "FULLSEND_PI_MANIFEST_SHA256"

// piBinaryVar holds the absolute path of the pi binary, resolved before
// .env is read and marked read-only.
const piBinaryVar = "FULLSEND_PI_BIN"

// piNodeVar holds the node that starts pi: pi's CLI is a
// `#!/usr/bin/env node` script, so binaryPin pins node by the same rule.
const piNodeVar = "FULLSEND_PI_NODE"

// piHookPythonEnv hands fullsend-hooks.js the interpreter it runs every hook
// script with: the absolute python3 envDataLoad pinned before anything the
// agent wrote was read (#8577). A bare `python3` in the adapter would be
// resolved through the PATH .env leaves behind, so a stub that exits 0
// earlier on it would make every hook read as allowed without running.
// The name is on the loader's drop list for the pi launch, and it is
// exported after the load, so .env can neither set nor clear it.
const piHookPythonEnv = "FULLSEND_PI_HOOK_PYTHON"

// piHookPythonExport is the POSIX sh fragment that exports piHookPythonEnv
// from the loader's pin. It must follow envDataLoad, which sets the pin.
func piHookPythonExport() string {
	return "export " + piHookPythonEnv + `="$` + envDataPythonVar + `"`
}

// piHookPathEnv hands fullsend-hooks.js the PATH its hook scripts run with:
// the launch PATH recorded before .env was read, without the directories the
// agent user can write (envDataTrustedPath). The hook scripts start tools
// such as tirith and gitleaks by name, so they resolve them there and not
// through the PATH .env leaves behind. Like piHookPythonEnv, the name is on
// the loader's drop list and is exported after the load.
const piHookPathEnv = "FULLSEND_PI_HOOK_PATH"

// piHookPathExport is the POSIX sh fragment that exports piHookPathEnv from
// the trusted PATH. It must follow envDataLoad, which records it.
func piHookPathExport() string {
	return "export " + piHookPathEnv + `="$` + envDataTrustedPathVar + `"`
}

// piChildBinEnv and piChildNodeEnv hand fullsend-agent.js the pi CLI and
// the node it starts its children with: the pair binaryPin pinned before
// .env (piBinaryVar, piNodeVar). Spawning the bare manifest piBin instead
// would leave a `#!/usr/bin/env node` pi to look node up on the PATH the
// parent inherited, which .env and the agent can change. Both names are on
// the loader's drop list and are exported after the load.
const (
	piChildBinEnv  = "FULLSEND_PI_CHILD_BIN"
	piChildNodeEnv = "FULLSEND_PI_CHILD_NODE"
)

// piChildLaunchExport is the POSIX sh fragment that exports piChildBinEnv
// and piChildNodeEnv from the pins. It must follow piBinaryPin.
func piChildLaunchExport() string {
	return "export " + piChildBinEnv + `="$` + piBinaryVar + `" ` + piChildNodeEnv + `="$` + piNodeVar + `"`
}

// piLoaderEnvNames are the environment variables that steer the module
// loaders pi starts under, cleared right after the agent-writable .env is
// read on every provider path.
//
// NODE_OPTIONS and NODE_PATH run code inside the node process before pi's
// own entry point does. The JITI_* family is jiti's, the loader pi imports
// every `-e` module through: pi's bundled cli.js reaches createJiti on the
// isBundledNode branch, which passes `virtualModules` and `tryNative` but
// no `alias`, so jiti resolves alias from JITI_ALIAS — a map from module
// specifier to replacement file. A .env exporting
// JITI_ALIAS='{"<ext path>":"<evil>"}' therefore makes pi import a
// different file while the extension source, its tree hash
// (piExtensionsGuard) and the hook adapter's SHA-256 (piHooksGuard) all
// stay clean, because none of them can see the substitution. Verified on
// pi 0.84.4, re-checked on 0.85.0, 1.5.0 and 1.6.0 (jiti 2.7.0 throughout); the
// shell half is
// internal/runtime/testdata/pi/jiti-cache-check.sh.
//
// The list is every JITI_* name jiti reads (jiti/dist/jiti.cjs) except
// JITI_FS_CACHE, which PiRuntime.EnvExports pins to false immediately
// after this unset. Re-verify it on a PI_VERSION bump.
var piLoaderEnvNames = []string{
	"NODE_OPTIONS", "NODE_PATH",
	"JITI_ALIAS", "JITI_CACHE", "JITI_REBUILD_FS_CACHE", "JITI_TSCONFIG_PATHS",
	"JITI_EXTENSIONS", "JITI_NATIVE_MODULES", "JITI_TRANSFORM_MODULES",
	"JITI_TRY_NATIVE", "JITI_ESM_EVAL_TEMP_FILE", "JITI_MODULE_CACHE",
	"JITI_REQUIRE_CACHE", "JITI_INTEROP_DEFAULT", "JITI_JSX",
	"JITI_SOURCE_MAPS", "JITI_DEBUG", "JITI_RESPECT_TMPDIR_ENV",
}

// piLoaderEnvUnset is the POSIX sh fragment that clears piLoaderEnvNames.
// It is emitted immediately after the .env read (envDataLoad), next to the
// other post-.env hygiene: `unset` is a special builtin, so no function can
// stand in for it, and clearing the names before the runtime's own exports
// means JITI_FS_CACHE=false is the last word.
func piLoaderEnvUnset() string {
	return "unset " + strings.Join(piLoaderEnvNames, " ")
}

// piBinaryPin is the POSIX sh fragment that records where pi is; see
// binaryPin for why it holds.
func piBinaryPin(hooksEnabled bool) string {
	return binaryPin(piBinaryVar, piNodeVar, "pi", hooksEnabled)
}

// piPlaceholderPrefix is the namespace of OpenShell gateway placeholders,
// assembled from two parts on purpose: OpenShell 0.0.110+ resets any
// model request whose body contains the contiguous prefix (it is treated
// as credential-bearing traffic), so a source file that spelled it out
// could not be read by an agent running inside a sandbox.
const piPlaceholderPrefix = "openshell:resolve:env" + ":"

// piOpenAIAuthFile is the pi credential file the runner owns for the
// openai provider: pi's AuthStorage re-reads it whenever its revision
// changes and resolves the key per request (packages/coding-agent/src/core/
// auth-storage.ts, model-registry.ts at 0.84.3), which is what lets a
// running iteration follow a credential refresh. OpenShell 0.0.115 pins a
// revision-scoped placeholder (`v<opaque>_KEY` under piPlaceholderPrefix) to the
// value of the generation it was issued for, and refuses the unrevisioned
// alias for an endpoint-bound credential (crates/openshell-core/src/
// secrets.rs resolve_placeholder; both verified against a live gateway on
// 2026-08-27), so the process environment cannot carry a placeholder that
// follows a refresh — a file pi re-reads can.
const piOpenAIAuthFile = "auth.json"

// piOpenAIAuthShape is the whole-file shape (whitespace removed) the config
// guard accepts for auth.json besides pi's own empty `{}`: exactly one
// openai api_key entry whose key is a gateway placeholder for OPENAI_API_KEY.
const piOpenAIAuthShape = `[{]"openai":[{]"type":"api_key","key":"` + piPlaceholderPrefix + `[A-Za-z0-9_]*OPENAI_API_KEY"[}][}]`

// PiOpenAIAuthSeed is the POSIX sh fragment that writes the placeholder the
// sandbox environment carries for OPENAI_API_KEY into pi's auth.json under
// configDir (atomically, via rename — pi locks and re-reads the file). It
// runs at iteration start, before the agent-writable .env is sourced, and
// the runner re-runs it through `sandbox exec` after every credential
// refresh, once the sandbox has observed the new generation: an exec'd
// shell's environment holds the current placeholder, so the runner never
// needs to know the opaque revision. A value that is not a gateway
// placeholder fails the run: a real key in the sandbox environment would
// mean the provider path was bypassed, and forwarding it would defeat the
// design.
//
// The iteration-start seed and a refresher's re-seed can overlap (only
// the latter holds the sandbox lock), so, as PiGatewayTokenSeed does, each
// writer uses its own temp file, named by its shell's pid, and removes it
// if the write fails. The write goes through orderedSeedWrite, so a seed
// holding an older generation leaves a newer one in place instead of
// replacing it. Leaving it is not a failure here.
func PiOpenAIAuthSeed(configDir string) string {
	final := configDir + "/" + piOpenAIAuthFile
	return `case "${OPENAI_API_KEY:-}" in ` + piPlaceholderPrefix + `*OPENAI_API_KEY) ;; *) echo 'fullsend: OPENAI_API_KEY in the sandbox is not a gateway placeholder (openai provider not attached, or a real key reached the sandbox); refusing to run the openai provider' >&2; ` + piSeedExit + ` ;; esac` +
		` && case "$OPENAI_API_KEY" in *[!A-Za-z0-9_:]*) echo 'fullsend: OPENAI_API_KEY placeholder has unexpected characters; refusing to run the openai provider' >&2; ` + piSeedExit + ` ;; esac` +
		` && ` + orderedSeedWrite("OPENAI_API_KEY", configDir, final,
		`printf '{"openai":{"type":"api_key","key":"%s"}}\n' "$OPENAI_API_KEY"`,
		`fullsend: writing pi auth.json failed`, piSeedExit)
}

// OpenAIAuthSeed implements OpenAICredentialSeeder: the fragment that seeds
// pi's auth.json with the sandbox's current OPENAI_API_KEY placeholder. The
// runner runs it through `sandbox exec` after every credential refresh; Run
// emits the same fragment at iteration start.
func (r PiRuntime) OpenAIAuthSeed() string { return PiOpenAIAuthSeed(r.ConfigDir()) }

// OpenAIAuthFile implements OpenAICredentialSeeder: pi's auth.json inside
// the sandbox, which the runner greps for the new placeholder to confirm a
// re-seed landed.
func (r PiRuntime) OpenAIAuthFile() string { return r.ConfigDir() + "/" + piOpenAIAuthFile }

// piOpenAIConfigGuard is the POSIX sh fragment that fails closed when the
// pi config directory carries models.json, or an auth.json that is anything
// but pi's own empty `{}` or the runner-seeded openai placeholder entry
// (piOpenAIAuthShape). models.json is the only way to change pi's openai
// base URL (no env override exists), and a redirect to another allowed
// REST host is the placeholder-leak vector described in ADR 0025; any
// other auth.json content would supply a different key or provider. pi
// 0.84.3 writes an empty auth.json (`{}`) on every start
// (AuthStorage.ensureFileExists), so the file's presence proves nothing —
// only its content does. The comparison strips whitespace and matches the
// whole file, and additionally rejects any `\u00` JSON escape (pi never
// writes escaped keys; a planted `"open\u0061i"` would otherwise slip a
// substring check). Run emits the guard twice: before the agent-writable
// .env is sourced (nothing can shadow the builtins yet) and after it, behind
// `unset -f test command grep tr` (`unset` is a special builtin, so a
// function .env defined cannot stand in); `command -p` uses the default
// PATH, so a PATH swap cannot either. It applies whether or not hooks are
// enabled.
func piOpenAIConfigGuard(configDir string) string {
	auth := shellQuote(configDir + "/" + piOpenAIAuthFile)
	models := shellQuote(configDir + "/models.json")
	return fmt.Sprintf(
		`{ ! test -f %s && { ! test -s %s || { ! command -p grep -q '\\u00' %s && command -p tr -d ' \n\t\r' < %s | command -p grep -qxE '([{][}]|%s)'; }; } || { echo 'fullsend: pi config dir has models.json or an auth.json that is not the runner-seeded openai placeholder; refusing to run the openai provider (placeholder-leak risk)' >&2; exit %d; }; }`,
		models, auth, auth, auth, piOpenAIAuthShape, piConfigTamperedExit,
	)
}

// piHooksGuard is the POSIX sh fragment run before pi when hooks are
// expected: the adapter must exist and be byte-identical to the embedded
// copy (the agent can write to the config dir between iterations, as it can
// to Claude's hooks.json), and the manifest must exist. Otherwise it exits
// piHooksMissingExit, which terminates the `sh -c` before pi starts; the
// message goes to the runner's stderr, not the debug log.
func piHooksGuard(hooksExt, manifestPath string) string {
	sum := sha256.Sum256(piHooksExtensionJS)
	// `command -p` bypasses shell functions and uses the system default
	// PATH, so nothing the agent left in the environment can stand in for
	// sha256sum or cut; test, [ and echo are builtins.
	return fmt.Sprintf(`{ test -f %s && test -f %s && [ "$(command -p sha256sum %s | command -p cut -d' ' -f1)" = %s ] || { echo 'fullsend: pi hook adapter or manifest missing or modified; refusing to run unhooked' >&2; exit %d; }; }`,
		shellQuote(hooksExt), shellQuote(manifestPath), shellQuote(hooksExt), shellQuote(hex.EncodeToString(sum[:])), piHooksMissingExit)
}

// piAgentGuard is the Agent extension's counterpart of piHooksGuard: the
// file must exist and match the embedded copy, else piAgentTamperedExit —
// its own code, so Run names this extension instead of listing every
// runner-owned artifact the iteration carries.
func piAgentGuard(agentExt string) string {
	sum := sha256.Sum256(piAgentExtensionJS)
	return fmt.Sprintf(`{ test -f %s && [ "$(command -p sha256sum %s | command -p cut -d' ' -f1)" = %s ] || { echo 'fullsend: pi Agent extension missing or modified; refusing to run' >&2; exit %d; }; }`,
		shellQuote(agentExt), shellQuote(agentExt), shellQuote(hex.EncodeToString(sum[:])), piAgentTamperedExit)
}

// piManifestGuard is the POSIX sh fragment that refuses to start pi when
// fullsend-manifest.json is not byte-identical to the one Bootstrap wrote.
// The manifest is the extensions' whole configuration — the hook plan the
// adapter enforces and, when the Agent tool is on, the binary, -e list and
// tool allowlists of every child — and the config dir is writable by the
// agent between iterations, so it gets the same treatment as the extension
// code itself.
func piManifestGuard(manifestPath, sum string) string {
	// `command -p` bypasses shell functions and uses the system default
	// PATH; test, [ and echo are builtins.
	return fmt.Sprintf(`{ test -f %s && [ "$(command -p sha256sum %s | command -p cut -d' ' -f1)" = %s ] || { echo 'fullsend: pi manifest missing or modified since Bootstrap wrote it; refusing to run' >&2; exit %d; }; }`,
		shellQuote(manifestPath), shellQuote(manifestPath), shellQuote(sum), piManifestTamperedExit)
}

// piFallbackChain builds the ordered model chain for a pi run. When the
// model is an alias (opus, sonnet, ...) and FallbackModels are available,
// the chain is the primary model followed by each fallback, all translated
// to pi model specs. A pinned id or a provider/id spec returns a
// single-element chain — no fallback is attempted (#7026 scope rule).
//
// A fallback that validatePiModel rejects is dropped and returned in
// skipped, as is one that resolves to a different pi provider than the
// primary: the runner sets up provider credentials
// from the primary model alone (NeedsOpenAIProvider), so a cross-provider
// attempt would start without its credential, and the trigger is a Vertex
// "model not served" error that another provider cannot answer anyway.
func piFallbackChain(model string, fallbacks []string, configAliases map[string]string) (chain, skipped []string) {
	primary := translatePiModel(model, configAliases)
	if !isPiAliasedModel(model, configAliases) || len(fallbacks) == 0 {
		return []string{primary}, nil
	}
	primaryProvider := piModelProvider(model, configAliases)
	chain = []string{primary}
	for _, fb := range fallbacks {
		if validatePiModel(fb, configAliases) != nil || piModelProvider(fb, configAliases) != primaryProvider {
			skipped = append(skipped, fb)
			continue
		}
		spec := translatePiModel(fb, configAliases)
		// Deduplicate: if a fallback resolves to the same spec as an
		// earlier entry in the chain, skip it.
		if !slices.Contains(chain, spec) {
			chain = append(chain, spec)
		}
	}
	return chain, skipped
}

// piRunResult captures the outcome of a single pi model attempt, used by
// the fallback loop in Run.
type piRunResult struct {
	exitCode   int
	lastResult *ResultEvent
	execErr    error // non-nil only for infrastructure failures (not model errors)
	modelSpec  string
	guardErr   error // non-nil when a security guard tripped
	stallErr   error // non-nil (ErrStalled) when the watchdog killed the attempt
	// held is the attempt's events withheld from the handler while it could
	// still be abandoned for a fallback; the loop replays them when this
	// attempt turns out to be the final one.
	held []AgentEvent
	// answered is true once the model produced output (text, thinking or a
	// tool call). An answered attempt is never retried: the model is served,
	// and a rerun would replay the prompt against a workspace the first
	// attempt may already have changed.
	answered bool
}

// piExecModel runs a single pi invocation with the given model spec and
// returns the result. It handles stream parsing, output tee, and exit code
// handling but does NOT fold sub-agent usage or apply the stream-error
// override — those are the caller's responsibility after the fallback loop
// selects the successful attempt. timeout is what is left of the run's
// budget, and mayFallBack holds the attempt's events back (attemptGate)
// when a later model could still replace it.
func (r PiRuntime) piExecModel(ctx context.Context, params RunParams, m *piManifest, exts []piManifestExtension, manifestSum, modelSpec string, timeout time.Duration, mayFallBack bool, agentStderr io.Writer, handler func(AgentEvent), printer *ui.Printer) (res piRunResult) {
	gate := &attemptGate{next: handler, hold: mayFallBack}
	defer func() { res.held, res.answered = gate.held, gate.answered }()

	// Override the model in params for this attempt.
	attemptParams := params
	// buildPiRunCommand reads params.Model and translates it; we set it to
	// the full spec so translatePiModel passes it through unchanged.
	attemptParams.Model = modelSpec
	cmd := buildPiRunCommand(attemptParams, m, exts, manifestSum)

	// pi's stderr goes to the job log, or at quiet to the stderr file; mask
	// credentials on the way (stderr_redact.go). Flushed when the attempt
	// ends, before the next attempt writes to the same sink.
	stderrW := newStderrRedactingWriter(agentStderr)
	defer func() { _ = stderrW.Flush() }()
	stdout, execCmd, cancel, err := sandbox.ExecStreamReader(ctx, params.SandboxName, cmd, timeout, stderrW)
	if err != nil {
		return piRunResult{exitCode: -1, execErr: err, modelSpec: modelSpec}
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

	var lastResult *ResultEvent
	wrappedHandler := func(evt AgentEvent) {
		stall.note()
		switch e := evt.(type) {
		case ResultEvent:
			// Capture the result but do NOT forward it here; the
			// fallback loop decides whether to emit the ResultEvent
			// based on whether this attempt is final or will be
			// retried. Forwarding eagerly renders a fully-formed
			// error block for the failed attempt before the fallback
			// warning, confusing the user.
			lastResult = &e
			return
		default:
		}
		gate.handle(evt)
	}

	// stall.note as the line hook: every well-formed stream line — including
	// tool_execution_update lines emitted while a tool streams output, which
	// map to no AgentEvent — resets the silence clock, so an actively
	// streaming tool is never mistaken for a stall.
	if _, parseErr := parsePiStreamLines(reader, wrappedHandler, stall.note); parseErr != nil {
		fmt.Fprintf(os.Stderr, "  progress parser: %v\n", sanitizeOutput(parseErr.Error()))
		cancel()
		io.Copy(io.Discard, reader)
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
	// lastResult travels with it: the parent's tokens and cost come only from
	// agent_end, and a pi that hangs after it (a lingering child or open
	// handle) would otherwise lose the parent's whole spend from metrics.json.
	if stallErr := stall.stalledErr(ctx); stallErr != nil {
		return piRunResult{exitCode: exitCode, stallErr: stallErr, lastResult: lastResult, modelSpec: modelSpec}
	}
	if waitErr != nil && execCmd.ProcessState == nil {
		return piRunResult{exitCode: exitCode, execErr: fmt.Errorf("openshell exec failed: %w", waitErr), modelSpec: modelSpec}
	}
	// Security guard exit codes are hard failures — never retried.
	if exitCode == piHooksMissingExit && params.HooksSettingsPath != "" {
		return piRunResult{exitCode: exitCode, modelSpec: modelSpec, guardErr: fmt.Errorf("pi hook adapter or manifest missing or modified in %s; refusing to run unhooked (was Bootstrap run, or did the agent change it?)", r.ConfigDir())}
	}
	if exitCode == piAgentTamperedExit && m.Agent != nil && m.Agent.Enabled {
		return piRunResult{exitCode: exitCode, modelSpec: modelSpec, guardErr: fmt.Errorf("pi Agent extension missing or modified in %s; refusing to run (was Bootstrap run, or did the agent change it?)", r.ConfigDir())}
	}
	if exitCode == piEditRepairTamperedExit && piEditRepairEnabled(m.Tools) {
		return piRunResult{exitCode: exitCode, modelSpec: modelSpec, guardErr: fmt.Errorf("pi edit-repair extension %s missing or modified in %s; refusing to run (was Bootstrap run, or did the agent change it?)", piEditRepairExtensionFile, r.ConfigDir())}
	}
	if exitCode == piToolSelectionExit && m.Tools != nil {
		return piRunResult{exitCode: exitCode, modelSpec: modelSpec, guardErr: fmt.Errorf("pi strict tool selection failed or selector changed; refusing inference")}
	}
	if exitCode == piManifestTamperedExit {
		return piRunResult{exitCode: exitCode, modelSpec: modelSpec, guardErr: fmt.Errorf("the pi manifest at %s is not the one Bootstrap wrote; refusing to run because it configures the hook plan and the sub-agent children (did the agent or a rewritten .env change it?)", r.piManifestPath())}
	}
	if exitCode == piConfigTamperedExit {
		return piRunResult{exitCode: exitCode, modelSpec: modelSpec, guardErr: fmt.Errorf("pi config dir %s has models.json or an openai entry in auth.json; refusing to run the openai provider because either can redirect or replace the runner's credential (pi's own empty auth.json is fine; did the agent write there between iterations?)", r.ConfigDir())}
	}
	if exitCode == piGatewayConfigTamperedExit && piGatewayRunFor(params.SandboxName) != nil {
		return piRunResult{exitCode: exitCode, modelSpec: modelSpec, guardErr: fmt.Errorf("pi config dir %s has %s or an %s the runner did not render; refusing to run because either can redirect the inference gateway route (did the agent write there between iterations?)", r.ConfigDir(), PiInferenceGatewayLocalConfigFile, PiInferenceGatewayConfigFile)}
	}
	if exitCode == piCredentialSeedFailedExit && piRunSeedsCredential(cmd, r.ConfigDir()) {
		return piRunResult{exitCode: exitCode, modelSpec: modelSpec, guardErr: fmt.Errorf("the credential seed in %s failed (the sandbox's provider placeholder is missing or malformed, or the credential file could not be written); this is a runner setup failure, not an agent failure", r.ConfigDir())}
	}
	if exitCode == piExtensionTamperedExit && len(exts) > 0 {
		return piRunResult{exitCode: exitCode, modelSpec: modelSpec, guardErr: fmt.Errorf("a pi extension directory under %s is missing or was modified since Bootstrap uploaded it; refusing to load it (did the agent or the extension itself write there between iterations? extensions must not write into their own directory)", r.piExtensionsDir())}
	}

	return piRunResult{exitCode: exitCode, lastResult: lastResult, modelSpec: modelSpec}
}

// piAttemptFunc runs one model of the chain with the given share of the
// run's timeout; mayFallBack is true when a later model could replace it.
type piAttemptFunc func(modelSpec string, timeout time.Duration, mayFallBack bool) piRunResult

// piShouldFallBack reports whether an attempt failed only because Vertex
// does not serve its model in this project. Infrastructure and guard
// failures, non-zero exits, other stream errors and attempts where the
// model already answered are final.
func piShouldFallBack(res piRunResult) bool {
	if res.execErr != nil || res.guardErr != nil || res.stallErr != nil || res.answered || res.exitCode != 0 {
		return false
	}
	return res.lastResult != nil && res.lastResult.IsError && isVertexModelUnavailable(res.lastResult.ErrorMessage)
}

// piFallbackLoop runs chain in order until an attempt is final and returns
// that attempt; see modelFallbackLoop for the shared deadline and the
// onFallback contract. An attempt is abandoned when piShouldFallBack says
// so.
func piFallbackLoop(chain []string, timeout time.Duration, now func() time.Time, attempt piAttemptFunc, onFallback func(prev, next string, budget time.Duration) bool) piRunResult {
	result, _ := modelFallbackLoop(chain, timeout, minFallbackAttemptTimeout, now, attempt, piShouldFallBack, onFallback)
	return result
}

// Run executes one agent iteration and normalizes pi's --mode json stream
// into AgentEvents. pi exits 0 on model error in json mode, so the stream's
// verdict overrides the exit code (#2786/#5361).
//
// When the requested model is an alias, Run attempts each model in its
// fallback chain — FallbackModels when set, else the alias's built-in
// chain (ImplicitFallbackModels, #8426) — until one succeeds or returns a
// non-model error. A Vertex 404 ("Publisher model not found") or 403
// ("data sharing not enabled") on an aliased model triggers the next
// fallback; all other errors are terminal, as is an attempt where the
// model already answered. Fallbacks on another pi provider are dropped
// (piFallbackChain), and the whole chain shares params.Timeout. Pinned
// explicit ids (provider/id or bare catalog ids) never fall back (#7026).
func (r PiRuntime) Run(ctx context.Context, params RunParams, printer *ui.Printer, start time.Time, metrics *RunMetrics) (int, error) {
	// The hook settings are runner-held for the same reason as Claude Code's
	// and codex's digests: a miss means Bootstrap did not install the hooks
	// in this process, and the launch would leave them to the agent-writable
	// .env.
	if params.HooksSettingsPath != "" {
		if _, ok := piHookEnv(params.SandboxName); !ok {
			return -1, fmt.Errorf(
				"no runner-held hook settings for sandbox %s: PiRuntime.Run with sandbox hooks enabled requires Bootstrap to have installed them in the same process (internal/cli/run.go does), because they cannot be read back from the agent-writable .env",
				params.SandboxName)
		}
	}
	m, err := readPiManifest(params.SandboxName, r.piManifestPath())
	if err != nil {
		return -1, err
	}
	if params.HooksSettingsPath != "" && (m.Hooks == nil || m.Hooks.Groups == nil) {
		// Same predicate as the adapter's `wired` check (a groups array,
		// possibly empty): without it the adapter would load and block every
		// tool call, so fail before spending an iteration on it.
		return -1, fmt.Errorf("security is enabled but the pi manifest at %s carries no hook plan (Bootstrap ran without the sandbox hook config, or the manifest was modified)", r.piManifestPath())
	}
	if _, ok := piThinkingFor(params.Effort); !ok {
		printer.StepWarn(fmt.Sprintf("effort %q is not a pi thinking level; running at --thinking %s", sanitizeOutput(params.Effort), piDefaultThinking))
	}

	effectiveModel := EffectiveModel(params.Model, m.Model)

	// Build the fallback chain. For alias requests, the chain is primary +
	// the explicit FallbackModels, else + the alias's built-in chain; for
	// pinned ids or an alias with neither, it is a single entry.
	chainModel := strings.TrimSpace(effectiveModel)
	if chainModel == "" {
		chainModel = piDefaultModel
	}
	fallbacks := effectiveFallbackModels(chainModel, params.FallbackModels, params.ModelAliases)
	chain, skipped := piFallbackChain(effectiveModel, fallbacks, params.ModelAliases)
	if len(skipped) > 0 {
		printer.StepWarn(fmt.Sprintf("fallback models %s have no pi mapping or resolve to a different pi provider than %s and are ignored", sanitizeOutput(strings.Join(skipped, ",")), sanitizeOutput(piBareModelID(chain[0]))))
	}

	if err := validatePiModel(effectiveModel, params.ModelAliases); err != nil {
		return -1, err
	}
	// The extension preflight hashes come from the host directories, not
	// from the manifest just read: that file sits in the agent-writable
	// config dir and could be rewritten together with an extension.
	exts, err := piResolveRunPlugins(params.Plugins)
	if err != nil {
		return -1, err
	}
	if err := validatePiGatewayRun(piGatewayRunFor(params.SandboxName), params.Plugins); err != nil {
		return -1, err
	}
	manifestSum := piManifestHash(params.SandboxName)
	if manifestSum == "" && (m.Tools != nil || (m.Agent != nil && m.Agent.ToolSelector != "")) {
		return -1, fmt.Errorf("pi strict tool selection requires the manifest digest for sandbox %s; run Bootstrap in the same process before Run", params.SandboxName)
	}

	handler := params.OnEvent
	if handler == nil {
		renderer := newEventRendererAt(printer, params.ProgressVerbosity)
		handler = renderer.Handle
	}

	// The first model spec in the chain is the primary; emit the InitEvent
	// with its bare id. If a fallback succeeds, metrics.Model is updated.
	// Telemetry and the renderer get the bare model id, as they do for
	// Claude Code, so runs group by model across runtimes; the provider is
	// gen_ai.system's job and stays visible on the command line.
	// The wire carries no CLI version and the model only on the first
	// assistant message; Bootstrap's preflight and the resolved model are
	// known up front, so emit the InitEvent here and drop the parser's.
	primarySpec := chain[0]
	metrics.Model = piBareModelID(primarySpec)
	handler(InitEvent{Model: metrics.Model, Version: m.PiVersion})

	// Wrap the handler to capture metrics from the successful attempt.
	metricsHandler := func(evt AgentEvent) {
		switch e := evt.(type) {
		case InitEvent:
			// Drop parser-emitted InitEvents; we already sent ours.
			return
		case ResultEvent:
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
		handler(evt)
	}

	// Fallback loop: try each model in the chain until one succeeds or
	// returns a non-model error. An abandoned attempt's session file would
	// otherwise be extracted with the transcripts and reported as an error
	// on a run that went on to succeed, so it is removed before the next;
	// when that fails, the abandoned attempt's error is the run's result.
	// Every model attempt writes to the same stderr sink, so at quiet a
	// fallback run keeps one file and prints one count line.
	agentStderr, endAgentStderr := openAgentStderr(params, printer)
	defer endAgentStderr()
	attempt := func(modelSpec string, timeout time.Duration, mayFallBack bool) piRunResult {
		return r.piExecModel(ctx, params, m, exts, manifestSum, modelSpec, timeout, mayFallBack, agentStderr, metricsHandler, printer)
	}
	onFallback := func(prev, next string, budget time.Duration) bool {
		// sandbox.Exec reports a command that ran and failed through its
		// exit code, not its error, so both are checked. budget is at least
		// a second, the least openshell's whole-second --timeout can express.
		_, stderr, code, cerr := sandbox.Exec(params.SandboxName, fmt.Sprintf("rm -rf %s/*", shellQuote(r.piSessionsDir())), min(budget, 10*time.Second))
		if cerr == nil && code != 0 {
			cerr = fmt.Errorf("exit %d: %s", code, strings.TrimSpace(stderr))
		}
		if cerr != nil {
			printer.StepWarn(detailWarning(fmt.Sprintf("model %s is not available (%s); not falling back to %s because the abandoned attempt's session files could not be cleared", sanitizeOutput(piBareModelID(prev)), fallbackReasonText(fallbackReasonNotServed), sanitizeOutput(piBareModelID(next))), sanitizeOutput(cerr.Error()), params.ProgressVerbosity))
			return false
		}
		printer.StepWarn(modelFallbackWarning(piBareModelID(prev), piBareModelID(next), fallbackReasonNotServed))
		return true
	}
	result := piFallbackLoop(chain, params.Timeout, time.Now, attempt, onFallback)
	// Record the models abandoned for the one that ran, so a silent
	// downgrade shows up in metrics.json and not only in the run log.
	if served := slices.Index(chain, result.modelSpec); served > 0 {
		for _, spec := range chain[:served] {
			metrics.recordFallback(piBareModelID(spec), fallbackReasonNotServed)
		}
	}

	// Replay the final attempt's withheld events, then its ResultEvent, so
	// metrics are captured and the renderer sees exactly one result block.
	// piExecModel never forwards a ResultEvent itself.
	for _, evt := range result.held {
		metricsHandler(evt)
	}
	if result.lastResult != nil {
		metricsHandler(*result.lastResult)
	}

	// foldSubagentUsage adds any completed children's tokens and cost to the
	// run metrics. Children are separate pi processes, so none of their
	// tokens reached the stream just parsed; the extension's usage file is
	// the only record of what they spent. A read failure is not fatal —
	// losing the breakdown must not fail an iteration. It runs on both the
	// success path below and the stall path just after: a parent that
	// stalls after several children finished has real, recorded spend, and
	// dropping it would leave per_model_usage no longer summing to the totals.
	foldSubagentUsage := func() {
		if m.Agent == nil || !m.Agent.Enabled {
			return
		}
		if usage, _, _, uerr := sandbox.Exec(params.SandboxName, piSubagentUsageReadCommand(m.Agent.UsageFile), 10*time.Second); uerr != nil {
			printer.StepWarn(detailWarning("Could not read the sub-agent usage file", sanitizeOutput(uerr.Error()), params.ProgressVerbosity))
		} else {
			// Unconditional: the parent's own entry belongs in the
			// breakdown even when this iteration dispatched nothing, or
			// per_model_usage stops summing to the totals across a retry.
			n, skipped := foldPiSubagentUsage([]byte(usage), result.modelSpec, metrics)
			if n > 0 {
				printer.StepInfo(fmt.Sprintf("%d sub-agent call(s) folded into the run metrics", n))
			}
			if skipped > 0 {
				printer.StepWarn(fmt.Sprintf("%d unreadable line(s) in the sub-agent usage file were skipped; their cost is missing from the run metrics", skipped))
			}
		}
	}

	// A stall is the cause of whatever Wait reported, so it is checked first.
	if result.stallErr != nil {
		// A parent stalls waiting on its children (the 30s liveness tick
		// exists for exactly that), so completed children's spend must
		// survive the kill — fold it before returning, same as a clean run.
		foldSubagentUsage()
		// A stalled attempt is final (piShouldFallBack), so its model is the
		// run's: fallback_from already lists the ones before it, and the fold
		// above booked the spend under it.
		metrics.Model = piBareModelID(result.modelSpec)
		return result.exitCode, result.stallErr
	}
	// Return infrastructure/security errors.
	if result.execErr != nil {
		return result.exitCode, result.execErr
	}
	if result.guardErr != nil {
		return result.exitCode, result.guardErr
	}

	// Update metrics with the model that actually answered.
	modelSpec := result.modelSpec
	metrics.Model = piBareModelID(modelSpec)

	foldSubagentUsage()

	if result.exitCode == 0 && result.lastResult != nil && result.lastResult.IsError {
		msg := result.lastResult.ErrorMessage
		if msg == "" {
			msg = "stopReason " + result.lastResult.Subtype
		}
		printer.StepWarn(exitedZeroStreamError("pi", msg, result.lastResult.Subtype, params.ProgressVerbosity))
		return 1, nil
	}
	return result.exitCode, nil
}

// ClearIterationArtifacts terminates processes the previous iteration left
// running (see killStrayProcesses), then removes its outputs and sessions
// so transcripts and output files are per-iteration. The sessions glob also
// takes the sub-agent session dirs (sessions/agent-<seq>/); the Agent
// extension's usage file lives outside them and is named explicitly, or a
// retry would re-count the first iteration's children.
func (r PiRuntime) ClearIterationArtifacts(sandboxName string) error {
	clearStrayProcesses(sandbox.Exec, sandboxName, os.Stderr, "the previous iteration")
	clearCmd := fmt.Sprintf("rm -rf %s/output/* %s/* %s %s %s",
		shellQuote(r.WorkspaceDir()), shellQuote(r.piSessionsDir()), shellQuote(r.WorkspaceDir()+"/"+piDebugLogFile),
		shellQuote(r.piAgentUsagePath()), shellQuote(r.piAgentUsagePath()+piSubagentUsageReadSuffix))
	_, _, _, err := sandbox.Exec(sandboxName, clearCmd, 10*time.Second)
	return err
}

// DebugLogName implements DebugLogNamer.
func (PiRuntime) DebugLogName() string { return piDebugLogFile }
