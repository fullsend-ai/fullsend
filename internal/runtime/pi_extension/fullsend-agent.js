// fullsend-agent.js — pi extension that provides Claude Code's `Agent` tool
// (legacy alias `Task`) on the pi runtime, so skills written for Claude
// Code's sub-agent roster (pr-review, retro-analysis) dispatch unchanged
// (fullsend#6527, #6464).
//
// Each call runs one child `pi --print --mode json` to completion inside the
// sandbox, with the same flag set PiRuntime.Run gives the parent: trust off,
// no auto-discovered extensions, the manifest's provider extensions and the
// hook adapter with -e, a strict --tools allowlist, its own session dir.
// pi runs sibling tool calls from one assistant message concurrently, which
// is the parallel dispatch the skills ask for; `run_in_background` is
// accepted and ignored. Children use fullsend-tools.js to restore active tools.
// Older Agent manifests without toolSelector can still load this file in
// child-only mode. FULLSEND_SUBAGENT_DEPTH prevents Agent registration if
// the dispatcher loads in normal mode inside a child.
//
// The prompt goes over the child's stdin, never as a positional argument.
// Without a terminator pi's argv parser (0.84.4 dist/cli/args.js) reads a
// leading "-" as an unknown option (a startup error), a leading "--" as an
// unknown flag that swallows the next word, and a leading "@" as a file
// argument. pi does honour a "--" end-of-options terminator (args.js:23),
// but that is not enough to make argv usable here: after it a positional
// starting with "@" is *still* taken as a file argument (args.js:25), and
// argv is capped by the kernel either way (spawn E2BIG above ~128 KiB on
// Linux), which a context package easily exceeds. In --print mode pi reads
// a non-TTY stdin to EOF (dist/main.js readPipedStdin) and
// buildInitialMessage (dist/cli/initial-message.js) uses it as the initial
// message, so stdin carries an arbitrary prompt verbatim, whatever it
// starts with and however long it is.
//
// A child is stopped with SIGTERM, escalated to SIGKILL after a grace
// period — never SIGKILL first. pi's bash tool spawns commands `detached`
// in their own process group and kills them from its SIGTERM handler
// (dist/modes/print-mode.js -> killTrackedDetachedChildren, then exit 143);
// an unhandleable SIGKILL would leave those grandchildren running.
//
// Loaded explicitly by PiRuntime.Run with `-e` after the hook adapter.
// Everything it needs is the `agent` block of the manifest
// PiRuntime.Bootstrap wrote (FULLSEND_PI_MANIFEST).
import { spawn as nodeSpawn } from "node:child_process";
import { createHash } from "node:crypto";
import { fileURLToPath } from "node:url";
import { appendFileSync, lstatSync, mkdirSync, mkdtempSync, readFileSync, rmSync, statSync, writeFileSync, writeSync } from "node:fs";
import { lstat, readdir, readFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { basename, dirname, join } from "node:path";

export const DEFAULT_MANIFEST_PATH = "/sandbox/pi-config/fullsend-manifest.json";
export const DEPTH_ENV = "FULLSEND_SUBAGENT_DEPTH";

// CHILD_BIN_ENV and CHILD_NODE_ENV carry the pi CLI and the node the launch
// pinned before .env was read (piChildLaunchExport). Children start through
// them: pi is a `#!/usr/bin/env node` script, so spawning it by path would
// have env look node up on the PATH the parent inherited.
export const CHILD_BIN_ENV = "FULLSEND_PI_CHILD_BIN";
export const CHILD_NODE_ENV = "FULLSEND_PI_CHILD_NODE";

// childLaunch returns the command and leading arguments a child starts with:
// the pinned node and pi when a node was pinned, pi alone when it is empty
// (pi is not a node script). It returns null, so no child starts, when the
// pi path is missing or either value is not absolute.
export function childLaunch(env) {
  const bin = env?.[CHILD_BIN_ENV];
  const node = env?.[CHILD_NODE_ENV] ?? "";
  if (typeof bin !== "string" || !bin.startsWith("/")) return null;
  if (node === "") return { command: bin, prefix: [] };
  if (typeof node !== "string" || !node.startsWith("/")) return null;
  return { command: node, prefix: [bin] };
}
// RESULT_MAX_BYTES caps the text handed back to the parent; pi's own
// built-in tools truncate at 50 KB, and a reviewer's findings fit well
// within this.
export const RESULT_MAX_BYTES = 64 * 1024;
const TRUNCATED_MARKER = "\n[truncated]";
const STDERR_TAIL_BYTES = 4 * 1024;
const LOG_PREFIX = "[fullsend-agent]";
const DEFAULT_MAX_CONCURRENT = 4;
const DEFAULT_TIMEOUT_SECONDS = 900;
// MIN_FALLBACK_MS is the least a child fallback attempt is started with
// (the runner's minFallbackAttemptTimeout).
export const MIN_FALLBACK_MS = 1000;
// DEFAULT_LIVENESS_MS paces the progress updates run() emits through pi's
// onUpdate while a child is running. A child's stdout is consumed here, not
// forwarded, so without them the parent's JSON stream is silent for the whole
// child — up to timeoutSeconds, which equals the runner's default stall
// timeout (FULLSEND_STALL_TIMEOUT, 15m) — and the stall watchdog would kill a
// parent whose only fault was waiting on a long sub-agent. Each update is a
// tool_execution_update line on the parent's stream, which the runner counts
// as liveness; 30s matches the watchdog's poll cap. A child that is itself
// wedged is bounded by its own timeoutSeconds, not by the watchdog.
const DEFAULT_LIVENESS_MS = 30_000;
const DEFAULT_THINKING = "medium";
const DEFAULT_EXPLORE_TOOLS = ["read", "grep", "find", "ls"];
// Claude Code's built-in agent types, as the fleet's pinned CLI (2.1.258)
// lists them in "Available agents:". Orchestrators emit these today, so
// they keep the lenient anonymous path even when personas are registered;
// only other unknown names are rejected. Re-check on a Claude Code pin bump.
const CLAUDE_BUILTIN_AGENT_TYPES = new Set(["claude", "explore", "general-purpose", "plan", "statusline-setup"]);
const TOOL_NAME = "Agent";
const TOOL_ALIAS = "Task";
// Providers pi serves without an extension and with the same Vertex ADC
// the sandbox already carries.
const BUILTIN_PROVIDERS = ["google-vertex"];
// GATEWAY_PROVIDER is the provider id the inference-gateway extension
// registers. Its -e directory is named "inference-gateway", so the
// extension basename never admits it (see allowedProviders).
const GATEWAY_PROVIDER = "gateway";
// The inference-gateway extension's config file and its local overlay,
// both read from the config dir (PI_CODING_AGENT_DIR).
export const GATEWAY_CONFIG_FILE = "inference-gateway.json";
export const GATEWAY_LOCAL_CONFIG_FILE = "inference-gateway.local.json";
// GATEWAY_CONFIG_FILE_ENV names the one config file the inference-gateway
// extension (v0.1.2 and later) reads: with it set, no file in the config
// dir and no overlay is read, and a missing file is an error.
export const GATEWAY_CONFIG_FILE_ENV = "INFERENCE_GATEWAY_CONFIG_FILE";
// VERTEX_PROVIDERS authenticate with the sandbox's Google ADC file.
const VERTEX_PROVIDERS = new Set(["anthropic-vertex", "google-vertex", "xai-vertex"]);
// DEFAULT_KILL_GRACE_MS is how long a child gets to handle SIGTERM (kill
// its own detached bash grandchildren and flush the session) before SIGKILL.
export const DEFAULT_KILL_GRACE_MS = 3000;
// MAX_STDOUT_LINE_CHARS bounds one --mode json line, mirroring the Go
// transcript reader's 1 MB cap. A longer line is dropped rather than
// buffered: a child that emits an unbounded line must not grow the
// orchestrator's heap without limit.
export const MAX_STDOUT_LINE_CHARS = 1024 * 1024;
// OVERSIZED_PREFIX_CHARS is how much of a dropped line is looked at, enough
// to tell whether it was the agent_end envelope (see isAgentEndPrefix).
export const OVERSIZED_PREFIX_CHARS = 256;
// AGENT_END_PREFIX matches the start of pi's agent_end event as --mode json
// writes it: every emitter builds it as `{ type: "agent_end", ... }` and
// print mode serializes it with JSON.stringify, so `type` is the first key
// (pi 0.99.2 dist/modes/print-mode.js, dist/core/agent-session.js,
// pi-agent-core dist/agent-loop.js and dist/agent.js).
const AGENT_END_PREFIX = /^\s*\{\s*"type"\s*:\s*"agent_end"\s*[,}]/;
// MESSAGE_END_PREFIX and NON_ASSISTANT_END_PREFIX recognize a message_end
// event the same way, and the ones whose message is provably a user,
// toolResult, custom or system message (those never carry the stop reason or
// the answer). A custom message can be queued during streaming and emitted
// after the final assistant response (pi 0.99.2 sendCustomMessage), so it
// must not be mistaken for a lost assistant message.
const MESSAGE_END_PREFIX = /^\s*\{\s*"type"\s*:\s*"message_end"\s*[,}]/;
const NON_ASSISTANT_END_PREFIX = /^\s*\{\s*"type"\s*:\s*"message_end"\s*,\s*"message"\s*:\s*\{\s*"role"\s*:\s*"(?:user|toolResult|custom|system)"/;
// MAX_DESCRIPTION_BYTES caps the label copied into the usage file. Children
// append to one file concurrently, and only a write below PIPE_BUF (4096 on
// Linux) is atomic; the rest of a record is bounded by construction.
export const MAX_DESCRIPTION_BYTES = 512;
// PI_THINKING_LEVELS are pi's --thinking values, used to recognise (and
// drop) the "provider/id:high" shorthand pi's model resolver accepts
// (0.84.4 dist/core/model-resolver.js parseModelPattern): left in place it
// would silently override the manifest's thinking level for the child.
const PI_THINKING_LEVELS = new Set(["off", "minimal", "low", "medium", "high", "xhigh", "max"]);
// CHILD_SYSTEM_NOTE replaces the parent's APPEND_SYSTEM.md for a child.
// pi discovers PI_CODING_AGENT_DIR/APPEND_SYSTEM.md only when no
// --append-system-prompt was given (0.84.4 dist/core/resource-loader.js:
// the discovery is guarded by `if (!appendSources)`), and children share the
// parent's config dir — so without this flag every child would inherit the
// orchestrator persona, including its "make several Agent calls in one
// message" dispatch note, for a tool it does not have.
export const CHILD_SYSTEM_NOTE =
  "You are a sub-agent dispatched by another agent. Carry out the single task in the message you " +
  "were given and then stop. You have no sub-agent tool of your own and cannot dispatch further " +
  "work. Your final assistant message is the entire result handed back to the agent that " +
  "dispatched you, so make it self-contained.";

// AGENT_TOOL_PARAMETERS is Claude Code's Agent tool input shape as plain
// JSON Schema (pi validates with typebox 1.x, which is JSON-Schema-native,
// so no typebox import is needed and the file stays runnable under node
// alone).
export const AGENT_TOOL_PARAMETERS = {
  type: "object",
  properties: {
    prompt: { type: "string", description: "The full task for the sub-agent, including all context it needs; it starts with no memory of this conversation." },
    description: { type: "string", description: "A short (3-5 word) label for the task, shown in progress output." },
    model: { type: "string", description: "Model for the sub-agent: opus, sonnet, haiku, or a provider/id spec available in this run. Omit to use the model this run configures for sub-agents, else the current one. Ignored when subagent_type names a persona." },
    subagent_type: { type: "string", description: "One of the registered sub-agent personas (the runtime note lists them), or `Explore` for a read-only sub-agent (read, grep, find, ls). A persona runs on the model and tool set the runner resolved for it, and any `model` argument is ignored. Omit for a sub-agent with the current tool set; any other value is rejected when personas are registered." },
    run_in_background: { type: "boolean", description: "Accepted for compatibility; sub-agents always run to completion inside the call." },
  },
  required: ["prompt"],
};

export function loadManifest(path = process.env.FULLSEND_PI_MANIFEST || DEFAULT_MANIFEST_PATH) {
  return JSON.parse(readFileSync(path, "utf8"));
}

function cut(s, sep) {
  const i = s.indexOf(sep);
  return i < 0 ? [s, "", false] : [s.slice(0, i), s.slice(i + sep.length), true];
}

function providerOf(spec) {
  return cut(spec, "/")[0].toLowerCase();
}

// allowedProviders are the provider prefixes a child may name directly:
// those of the manifest's model table, those whose extension the child is
// given (directory basename, the way the sandbox image names them), pi's
// credential-free built-ins on Vertex, and the provider the parent is
// actually running on.
//
// The parent's live provider is in the set so that naming the parent's own
// model explicitly is not stricter than omitting `model` (which inherits
// that same spec). It is also the provider whose credentials this
// iteration demonstrably has: the runner picked it, the child shares the
// sandbox config dir (pi's auth.json) and gets the provider extensions the
// image probe found. Without it a run on a provider that needs no -e
// extension and is not in the model table — openai, whose key the runner
// seeds into auth.json — could not dispatch a sub-agent on its own model
// at all.
function allowedProviders(agent, parentSpec) {
  const out = new Set(BUILTIN_PROVIDERS);
  if (typeof parentSpec === "string" && parentSpec.includes("/")) out.add(providerOf(parentSpec));
  for (const spec of Object.values(agent?.models ?? {})) {
    if (typeof spec === "string" && spec.includes("/")) out.add(providerOf(spec));
  }
  // Bootstrap lists openai ids only for configured children, and only when
  // the run-scoped openai provider is attached (#7981). The ids themselves
  // are still checked exactly by servableSpecs.
  const openaiIDs = agent?.providerModels?.openai;
  if (Array.isArray(openaiIDs) && openaiIDs.length > 0) out.add("openai");
  // Bootstrap lists gateway ids only when an inference gateway run is
  // registered (the rendered inference-gateway.json's models). The
  // extension's -e directory is "inference-gateway", so the basename loop
  // below never adds the provider id itself. servableSpecs still checks
  // each id exactly.
  const gatewayIDs = agent?.providerModels?.[GATEWAY_PROVIDER];
  if (Array.isArray(gatewayIDs) && gatewayIDs.length > 0) out.add(GATEWAY_PROVIDER);
  for (const ext of agent?.extensions ?? []) {
    if (typeof ext !== "string" || ext.endsWith(".js") || ext.endsWith(".ts")) continue;
    const base = ext.replace(/\/+$/, "").split("/").pop();
    if (base) out.add(base.toLowerCase());
  }
  return out;
}

// stripThinkingSuffix removes pi's "<spec>:<thinking level>" shorthand.
// Only a suffix that names a real level is removed; anything else stays so
// the model table rejects it by name instead of silently losing a segment.
function stripThinkingSuffix(spec) {
  const i = spec.lastIndexOf(":");
  if (i < 0) return spec;
  if (!PI_THINKING_LEVELS.has(spec.slice(i + 1).toLowerCase())) return spec;
  return spec.slice(0, i);
}

// childSessionDir is the session dir of child seq: "sessions/<persona>-<seq>"
// for a persona dispatch, "sessions/agent-<seq>" otherwise.
export function childSessionDir(agent, seq, personaName) {
  return `${agent.sessionsDir}/${personaName ? personaName : "agent"}-${seq}`;
}

// isVertexModelUnavailable mirrors the runner's check (pi_run.go): the two
// Vertex error shapes that mean the project does not serve the model — a
// 404 "Publisher model ... not found" and a 403 "... data sharing to be
// enabled for publisher ...". Any other error is not a fallback trigger.
export function isVertexModelUnavailable(msg) {
  const lower = typeof msg === "string" ? msg.toLowerCase() : "";
  if (lower.includes("publisher model") && lower.includes("not found")) return true;
  return lower.includes("data sharing") && lower.includes("enabled for publisher");
}

// childFallbacks returns the specs a child falls back to, in order, when
// its model is not served (#8426): a persona's own chain when the persona
// has a configured model, the alias's chain when the orchestrator named an
// alias, subagents.default's chain when the child takes that default, and
// nothing otherwise — a provider/id or bare id the orchestrator pinned,
// and a child inheriting the parent's live model (the parent has already
// fallen back, if it had to), never fall back. Bootstrap writes the chains.
export function childFallbacks(agent, params, persona) {
  const list = (v) => (Array.isArray(v) ? v.filter((s) => typeof s === "string" && s.trim() !== "") : []);
  if (persona) {
    const model = typeof persona.model === "string" ? persona.model.trim() : "";
    return model === "" ? [] : list(persona.fallbacks);
  }
  let s = typeof params?.model === "string" ? params.model.trim() : "";
  s = stripThinkingSuffix(cut(s, "@")[0]).trim();
  if (s === "") {
    const subagentDefault = typeof agent?.subagentDefault === "string" ? agent.subagentDefault.trim() : "";
    return subagentDefault === "" ? [] : list(agent?.subagentDefaultFallbacks);
  }
  const key = s.toLowerCase();
  if (key === "default" || s.includes("/")) return [];
  return list(agent?.modelFallbacks?.[key]);
}

// childModelNotServed reports whether a child's run failed only because its
// model is not served in this project: pi exited 0 with a complete stream
// (agent_end read, no line dropped) whose error is one of the two "not
// served" shapes, and the model produced nothing — no output tokens, no
// text, no tool or thinking activity. Any other outcome — a timeout, a
// kill, a non-zero exit, an incomplete stream, an assistant message lost
// to the line cap, any output — is final, so a retry never repeats work a
// first model may already have done.
export function childModelNotServed(outcome) {
  if (!outcome || outcome.spawnError || outcome.timedOut || outcome.exitCode !== 0) return false;
  if ((Number(outcome.droppedLines) || 0) > 0) return false;
  const state = outcome.state ?? {};
  if (state.assistantLost || state.ended !== true || state.activity) return false;
  if (state.stopReason !== "error" || !isVertexModelUnavailable(state.errorMessage)) return false;
  return (Number(state.usage?.output) || 0) === 0 && (typeof state.text !== "string" || state.text.trim() === "");
}

// resolveModel turns the orchestrator's `model` argument into the pi spec
// a child is started with. Accepted: empty (the parent's model, else the
// manifest default), the Claude aliases, a Claude id the fleet personas
// use ("claude-sonnet-4-6@default" — the @suffix is dropped), a
// "provider/id" this run can actually serve, and the direct-API forms
// "anthropic/<claude id>" and "xai/<grok id>" translated the way the runner
// translates them for the parent. Anything else — notably a Claude-shaped id
// the model invented — is rejected with the accepted forms, so the
// orchestrator can correct itself instead of losing the dispatch to a
// provider with no credentials.
//
// "This run can serve it" is a closed set, not a provider-prefix check: the
// manifest's model table, the parent's own spec, and the ids the manifest
// lists per provider in providerModels (pi's built-in google-vertex and the
// vendored xai-vertex extension, neither of which has a model-table entry).
// A provider prefix alone is not enough — an invented id under an allowed
// provider ("anthropic-vertex/claude-sonnet-4-20250514",
// "google-vertex/gemini-9", "xai/grok-9") would otherwise be handed to the
// API, which is exactly the failure the rejection exists to prevent for the
// direct-API forms. A manifest without providerModels therefore serves no
// bare provider ids at all: the extension and the manifest are written by
// the same Bootstrap, so the field is absent only when something rewrote it.
//
// A trailing ":<thinking level>" (pi's own "provider/id:high" shorthand) is
// dropped rather than passed through: the child's reasoning effort is the
// manifest's --thinking, and a spec-borne level would silently override it.
export function resolveModel(agent, spec, parentSpec) {
  const models = agent?.models ?? {};
  // subagents.default: the repo's blanket model for children that name no
  // persona. It fills only an empty argument, and outranks the parent so
  // children stop inheriting an expensive one. Bootstrap already checked
  // it against the trusted set.
  const subagentDefault = typeof agent?.subagentDefault === "string" ? agent.subagentDefault.trim() : "";
  const fallback = subagentDefault || (typeof parentSpec === "string" && parentSpec.trim()) || models.default || "";
  let s = typeof spec === "string" ? spec.trim() : "";
  if (s === "") return fallback;
  s = cut(s, "@")[0];
  s = stripThinkingSuffix(s);
  if (s === "") return fallback;

  const aliases = {};
  const byBareID = {};
  const known = new Set();
  for (const [name, value] of Object.entries(models)) {
    if (typeof value !== "string" || value === "") continue;
    known.add(value);
    if (name !== "default") aliases[name.toLowerCase()] = value;
    byBareID[cut(value, "/")[2] ? cut(value, "/")[1].toLowerCase() : value.toLowerCase()] = value;
  }
  // The alias fallback chains' specs (#8426) were the alias defaults
  // before; a child pinned to one by bare id keeps resolving, as Bootstrap's
  // piChildSpecResolver does. An alias entry's own spec wins.
  for (const value of fallbackSpecs(agent)) {
    known.add(value);
    const key = cut(value, "/")[2] ? cut(value, "/")[1].toLowerCase() : value.toLowerCase();
    if (!byBareID[key]) byBareID[key] = value;
  }
  const reject = (what) => {
    const names = Object.keys(aliases).join(", ");
    throw new Error(`model "${spec}": ${what}; use ${names || "the parent's model"}, or one of ${[...known].join(", ")}`);
  };
  const bare = (id) => {
    const key = id.toLowerCase();
    if (aliases[key]) return aliases[key];
    if (byBareID[key]) return byBareID[key];
    return reject(`"${id}" is not available in this sandbox`);
  };

  const [head, rest, hasSlash] = cut(s, "/");
  if (!hasSlash) return bare(s);
  let provider = head.toLowerCase();
  if (provider === "anthropic") return bare(rest);
  // Mirror the runner (normalizeXaiVertexModel): the xai-vertex extension
  // registers publisher-qualified ids ("xai/grok-4.6"), so both the short
  // vendor form and a two-segment spec land on the three-segment one. Only
  // the spelling is normalized here — the result then goes through the same
  // closed set as every other provider, because an allowed provider prefix
  // is not a licence to name an id under it: "xai-vertex/xai/grok-9" would
  // otherwise be handed to Vertex as an unknown model, exactly the failure
  // the closed set exists to prevent.
  let normalized = s;
  if (provider === "xai" || provider === "xai-vertex") {
    provider = "xai-vertex";
    normalized = `xai-vertex/xai/${rest.toLowerCase().startsWith("xai/") ? rest.slice(4) : rest}`;
  }
  const allowed = allowedProviders(agent, parentSpec);
  // The normalized name, not the one written: "xai/grok-4.6" is a spec for
  // the xai-vertex provider and must be reported as one.
  if (!allowed.has(provider)) {
    // The openai credential is attached only for a run whose parent or a
    // configured child needs it (#7981), so name how to get one.
    if (provider === "openai") {
      return reject(`provider "openai" is not available in this run (declare "openai" in the harness providers and set the model on a persona or subagents.default in agents[].subagents, so the run attaches the openai credential)`);
    }
    return reject(`provider "${provider}" is not available in this run`);
  }
  const canonical = servableSpecs(agent, parentSpec).get(normalized.toLowerCase());
  if (canonical) return canonical;
  if (provider === "openai") {
    // Only the ids configured children use are served (#7981).
    return reject(`"${rest}" is not a model this run serves on "openai" (it serves the openai models configured on a persona or subagents.default; set this one there)`);
  }
  return reject(`"${rest}" is not a model this run serves on "${provider}"`);
}

// fallbackSpecs lists every spec in the manifest's modelFallbacks table once,
// in sorted alias order then chain order (Go's piFallbackSpecs).
function fallbackSpecs(agent) {
  const table = agent?.modelFallbacks;
  if (!table || typeof table !== "object") return [];
  const out = [];
  for (const alias of Object.keys(table).sort()) {
    const chain = table[alias];
    if (!Array.isArray(chain)) continue;
    for (const spec of chain) {
      if (typeof spec !== "string") continue;
      const s = spec.trim();
      if (s !== "" && !out.includes(s)) out.push(s);
    }
  }
  return out;
}

// servableSpecs maps the lowercased form of every full "provider/id" spec
// this run can serve to the spec as written: the manifest's model table and
// its alias fallback chains (modelFallbacks), the parent's own model (whose
// credentials this iteration demonstrably has), and each provider id listed
// in the manifest's providerModels.
function servableSpecs(agent, parentSpec) {
  const out = new Map();
  const add = (spec) => {
    if (typeof spec === "string" && spec.includes("/")) out.set(spec.trim().toLowerCase(), spec.trim());
  };
  for (const spec of Object.values(agent?.models ?? {})) add(spec);
  for (const spec of fallbackSpecs(agent)) add(spec);
  add(typeof parentSpec === "string" ? parentSpec.trim() : "");
  for (const [prov, ids] of Object.entries(agent?.providerModels ?? {})) {
    if (!Array.isArray(ids)) continue;
    for (const id of ids) {
      if (typeof id === "string" && id !== "") add(`${prov}/${id}`);
    }
  }
  return out;
}

// childTools is the --tools allowlist for a child: Explore gets the
// read-only set intersected with the parent's, anything else the parent's
// built-in set. When a persona declares tools, the child gets those tools
// intersected with the parent's set. The Agent tool itself is never in it
// (children cannot dispatch).
//
// The intersection matters because a sub-agent must never be able to reach
// past its parent: an agent whose tools: frontmatter withheld `grep` would
// otherwise get it back by dispatching an Explore child. Even default-mode
// children stay within the parent's live active set.
// Resolve patterns against the parent's active tool names, then intersect
// concrete names. Never pass a union of wildcard expressions to the child.
function toolMatches(pattern, name) {
  const escaped = pattern.split("*").map((s) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"));
  return new RegExp(`^${escaped.join(".*")}$`, "u").test(name);
}

export function childTools(agent, subagentType, activeTools, registeredTools = []) {
  const parent = (agent?.tools ?? []).filter((t) => t !== TOOL_NAME && t !== TOOL_ALIAS);
  const explore = typeof subagentType === "string" && subagentType.trim().toLowerCase() === "explore";
  // pi permits nested calls to registered codemode/deferred tools even when
  // inactive. Inactive direct/model-only/hidden registrations are not grants.
  const candidates = [...new Set([
    ...(activeTools ?? parent.filter((t) => !t.includes("*"))),
    ...registeredTools.filter((t) => t.exposure === "codemode" || t.exposure === "deferred").map((t) => t.name),
  ])];
  const allowed = candidates.filter((t) => {
    if (t === TOOL_NAME || t === TOOL_ALIAS) return false;
    if (agent?.toolMode === "default") return true;
    return parent.some((p) => toolMatches(p, t));
  });
  if (explore) return allowed.filter((t) => (agent?.exploreTools ?? DEFAULT_EXPLORE_TOOLS).includes(t));
  // Persona dispatch intersects with the parent, as Explore does. A
  // present-but-empty array means "no tools" and must stay empty --
  // childArgs turns it into --tools ''; widening to the parent
  // here would hand a restricted persona bash, write and edit.
  const persona = lookupPersona(agent, subagentType);
  if (persona && Array.isArray(persona.tools)) {
    return allowed.filter((t) => persona.tools.some((p) => toolMatches(p, t)));
  }
  return allowed;
}

// Same tree digest as piExtensionTreeHash in pi_extensions.go: sorted GNU
// sha256sum-style file lines followed by the digest of the directory listing.
export async function extensionTreeHash(root) {
  const hash = (bytes) => createHash("sha256").update(bytes).digest("hex");
  const files = [], dirs = [];
  const walk = async (rel) => {
    const path = join(root, rel);
    const st = await lstat(path);
    if (/[\n\r\\]/u.test(rel)) throw new Error("invalid extension path");
    if (st.isDirectory()) {
      dirs.push(rel);
      for (const entry of await readdir(path)) await walk(rel === "." ? `./${entry}` : `${rel}/${entry}`);
    } else if (st.isFile()) {
      files.push(`${hash(await readFile(path))}  ${rel}`);
    } else throw new Error("extension contains a non-regular entry");
  };
  await walk(".");
  const lines = (xs) => xs.sort((a, b) => Buffer.compare(Buffer.from(a), Buffer.from(b))).map((x) => x + "\n").join("");
  return hash(lines(files) + `${hash(lines(dirs))}  -\n`);
}

// childArgs renders the child's argv (without the binary): the parent's
// flag set minus the shell hygiene the parent already did. The prompt is
// not here — it goes over stdin (see the file header).
//
function resourcePermissionsError(agent) {
  const resources = agent.mcpResourceTools;
  return !Array.isArray(resources) || resources.some((name) => typeof name !== "string")
    ? "missing MCP resource permissions in child manifest"
    : "";
}

// personaName, when non-empty, names the persona driving the dispatch; the
// session dir becomes "sessions/<persona>-<seq>" instead of
// "sessions/agent-<seq>" so transcripts are labelled by persona (#7031).
export function childArgs(agent, { seq, modelSpec, tools, activeTools = tools, personaName }) {
  const args = [
    "--print", "--mode", "json", "--no-approve", "--no-extensions", "--no-prompt-templates", "--no-themes",
    "--session-dir", childSessionDir(agent, seq, personaName),
  ];
  for (const ext of agent.extensions ?? []) args.push("-e", ext);
  for (const ext of agent.declaredExtensions ?? []) args.push("-e", ext.path, ...(ext.args ?? []));
  // Every child has an explicit --tools list that filters extension tools.
  // Load edit-repair only when edit is selected to avoid an unused extension
  // and an unnecessary edit registration (see fullsend-edit-repair.js).
  if (typeof agent.editRepairExtension === "string" && agent.editRepairExtension !== "" && tools.includes("edit")) {
    args.push("-e", agent.editRepairExtension);
  }
  // --no-builtin-tools leaves extension tools active. An explicit empty
  // --tools value filters those too, so a disjoint intersection fails closed.
  args.push("--tools", tools.join(","));
  // The CLI allowlist controls registration as well as activation. Keep the
  // callable union registered, then restore only the inherited active subset
  // before the first model request. Bootstrap always emits toolSelector for
  // current manifests. The fallback serves older manifests without that field.
  if (agent.toolSelector) {
    args.push("-e", agent.toolSelector, "--fullsend-selected-tools", JSON.stringify({ tools, activeTools }));
  } else if (activeTools.length !== tools.length || activeTools.some((t, i) => t !== tools[i])) {
    args.push("-e", fileURLToPath(import.meta.url), "--fullsend-child-active-tools", JSON.stringify(activeTools));
  }
  // pi 1.5.0 keeps MCP registrations when a nonempty --tools list has no
  // mcp__ entry. They remain callable through codemode/deferred exposure,
  // even if inactive. Resource tools are in the same MCP category. Deny
  // unselected names explicitly, preserving any selected resources.
  if (tools.length > 0 && !tools.some((t) => t.startsWith("mcp__"))) {
    const resources = agent.mcpResourceTools;
    const permissionError = resourcePermissionsError(agent);
    if (permissionError) throw new Error(permissionError);
    args.push("--exclude-tools", ["mcp__*", ...resources.filter((name) => !tools.some((pattern) => toolMatches(pattern, name)))].join(","));
  }
  args.push("--model", modelSpec);
  args.push("--thinking", agent.thinking || DEFAULT_THINKING);
  // Replaces the discovered APPEND_SYSTEM.md, which is the parent's
  // orchestrator persona (see CHILD_SYSTEM_NOTE).
  args.push("--append-system-prompt", CHILD_SYSTEM_NOTE);
  return args;
}

// childEnv is the environment one child runs with. The runner's provider
// hygiene (buildPiRunCommand) is applied to the shell that launched the
// *parent*, so it only ever matched the parent's provider; a child on a
// different provider would otherwise inherit, say, a stray
// ANTHROPIC_API_KEY (which pi's built-in anthropic provider would use for a
// direct-to-Anthropic call) or an ambient GOOGLE_CLOUD_PROJECT. The rules below are the same ones
// pi_run.go applies, per resolved child provider.
//
// google-vertex and openai have no rules here on purpose, matching
// buildPiRunCommand: google-vertex reads the ADC the sandbox already
// carries plus GOOGLE_CLOUD_PROJECT/GOOGLE_CLOUD_LOCATION, which are the
// runner's own exports rather than another provider's credential; and
// pi's built-in openai provider resolves its key from the runner-seeded
// auth.json, which the run deliberately leaves as the only source (Run
// unsets OPENAI_API_KEY itself). There is nothing a child on either of
// them could inherit that a scrub would take away.
export function childEnv(base, modelSpec) {
  const env = { ...base, [DEPTH_ENV]: "1" };
  const provider = providerOf(modelSpec);
  if (provider === "anthropic-vertex") {
    delete env.ANTHROPIC_API_KEY;
    delete env.ANTHROPIC_AUTH_TOKEN;
    delete env.ANTHROPIC_OAUTH_TOKEN;
    delete env.ANTHROPIC_BASE_URL;
    delete env.ANTHROPIC_VERTEX_BASE_URL;
    const project = base.ANTHROPIC_VERTEX_PROJECT_ID || base.GOOGLE_CLOUD_PROJECT;
    if (project) env.GOOGLE_CLOUD_PROJECT = project;
  } else if (provider === "xai-vertex") {
    delete env.XAI_API_KEY;
    const project = base.XAI_VERTEX_PROJECT_ID || base.ANTHROPIC_VERTEX_PROJECT_ID || base.GOOGLE_CLOUD_PROJECT;
    if (project) env.XAI_VERTEX_PROJECT_ID = project;
  }
  return env;
}

// vertexCredentialsUsable reports whether a Vertex child would find an ADC
// file: GOOGLE_APPLICATION_CREDENTIALS (or its lowercase form) when set,
// else gcloud's $HOME/.config/gcloud/application_default_credentials.json.
// The file must be a non-empty regular file (#7980).
export function vertexCredentialsUsable(env, stat = statSync) {
  const usable = (path) => {
    try {
      const st = stat(path);
      return st.isFile() && st.size > 0;
    } catch {
      return false;
    }
  };
  // google-auth-library's order, values used verbatim; a set but unusable one does not fall through.
  for (const key of ["GOOGLE_APPLICATION_CREDENTIALS", "google_application_credentials"]) {
    const value = typeof env?.[key] === "string" ? env[key] : "";
    if (value !== "") return usable(value);
  }
  const home = typeof env?.HOME === "string" ? env.HOME : "";
  return home !== "" && usable(`${home}/.config/gcloud/application_default_credentials.json`);
}

// vertexChildAuthenticated reports whether a child on a Vertex provider can
// authenticate: pi's google-vertex also takes GOOGLE_CLOUD_API_KEY before
// ADC; anthropic-vertex and xai-vertex need the ADC file.
export function vertexChildAuthenticated(provider, env, stat = statSync) {
  if (provider === "google-vertex" && typeof env?.GOOGLE_CLOUD_API_KEY === "string" && env.GOOGLE_CLOUD_API_KEY.trim() !== "") return true;
  return vertexCredentialsUsable(env, stat);
}

// lookupPersona returns the persona entry from the manifest's personas table
// for the given subagent_type, or undefined if it is not a persona name. The
// match is case-insensitive to mirror the CLI's key normalisation.
function lookupPersona(agent, subagentType) {
  if (typeof subagentType !== "string" || subagentType.trim() === "") return undefined;
  const key = subagentType.trim().toLowerCase();
  if (key === "explore") return undefined;
  const personas = agent?.personas;
  if (!personas || typeof personas !== "object") return undefined;
  // The manifest's keys are already lowercase; normalise the lookup for safety.
  for (const [name, entry] of Object.entries(personas)) {
    if (name.toLowerCase() === key) return entry;
  }
  return undefined;
}

// registeredPersonaNames returns the persona names from the manifest, or an
// empty array when none are registered. Used for error messages.
function registeredPersonaNames(agent) {
  const personas = agent?.personas;
  if (!personas || typeof personas !== "object") return [];
  return Object.keys(personas);
}

function joinText(content) {
  if (typeof content === "string") return content;
  if (!Array.isArray(content)) return "";
  return content
    .filter((b) => b && b.type === "text" && typeof b.text === "string")
    .map((b) => b.text)
    .join("\n");
}

function newStreamState() {
  return {
    text: "",
    stopReason: "",
    errorMessage: "",
    model: "",
    provider: "",
    ended: false,
    // assistantLost is set when an assistant message_end was dropped for
    // being over the line cap, and cleared by the next assistant message
    // that is read. While set, text and stopReason may be stale.
    assistantLost: false,
    // activity is set once the stream shows the model did anything: a tool
    // call or result, or an assistant message carrying a tool call or
    // thinking. A child with activity is never retried on another model.
    activity: false,
    usage: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, cost: 0 },
  };
}

function noteAssistant(state, msg) {
  if (!msg || msg.role !== "assistant") return;
  state.assistantLost = false;
  if (Array.isArray(msg.content) && msg.content.some((b) => b && (b.type === "toolCall" || b.type === "thinking"))) state.activity = true;
  const text = joinText(msg.content);
  if (text.trim() !== "") state.text = text;
  if (typeof msg.stopReason === "string") state.stopReason = msg.stopReason;
  if (typeof msg.errorMessage === "string") state.errorMessage = msg.errorMessage;
  if (typeof msg.model === "string" && msg.model) state.model = msg.model;
  if (typeof msg.provider === "string" && msg.provider) state.provider = msg.provider;
}

// consumeLine folds one --mode json event into the stream state:
// message_end accumulates usage and keeps the last assistant text;
// agent_end is the completion marker and its last assistant message is
// authoritative for the stop reason.
export function consumeLine(state, line) {
  const trimmed = line.trim();
  if (trimmed === "") return;
  let evt;
  try {
    evt = JSON.parse(trimmed);
  } catch {
    return;
  }
  if (!evt || typeof evt !== "object") return;
  if (typeof evt.type === "string" && evt.type.startsWith("tool_execution_")) {
    state.activity = true;
    return;
  }
  if (evt.type === "message_end") {
    const msg = evt.message;
    if (msg && msg.role === "toolResult") state.activity = true;
    if (msg && msg.role === "assistant") {
      const u = msg.usage ?? {};
      state.usage.input += Number(u.input) || 0;
      state.usage.output += Number(u.output) || 0;
      state.usage.cacheRead += Number(u.cacheRead) || 0;
      state.usage.cacheWrite += Number(u.cacheWrite) || 0;
      state.usage.cost += Number(u.cost?.total) || 0;
      noteAssistant(state, msg);
    }
  } else if (evt.type === "agent_end") {
    state.ended = true;
    const msgs = Array.isArray(evt.messages) ? evt.messages : [];
    for (let i = msgs.length - 1; i >= 0; i--) {
      if (msgs[i]?.role === "assistant") {
        noteAssistant(state, msgs[i]);
        break;
      }
    }
  }
}

// isAgentEndPrefix reports whether a line dropped for being over
// MAX_STDOUT_LINE_CHARS, given from its start, is the agent_end envelope.
// That envelope grows with the whole run's messages and is the line most
// likely to cross the cap; without this a child that finished cleanly
// would be reported as "produced no agent_end". Only the completion marker
// is taken from it. Its last assistant message was already emitted as a
// message_end (pi emits one for every assistant message, failure ones
// included), so the text and stop reason consumeLine would take from the
// envelope are already in the state, unless that message_end was itself
// dropped (see isAssistantMessageEndPrefix, which makes the run fail). Only the first OVERSIZED_PREFIX_CHARS
// are examined, and the caller keeps the boolean, not the text, so nothing
// of the dropped line outlives it.
export function isAgentEndPrefix(lineStart) {
  return AGENT_END_PREFIX.test(lineStart.slice(0, OVERSIZED_PREFIX_CHARS));
}

// isAssistantMessageEndPrefix reports whether a dropped line, given from its
// start, may be an assistant message_end: any message_end not shown to be a
// user, toolResult, custom or system message. Dropping one loses the text and stop reason it
// carried, which nothing else repeats once the agent_end envelope is also
// dropped, so a caller must not report success on top of it.
export function isAssistantMessageEndPrefix(lineStart) {
  const head = lineStart.slice(0, OVERSIZED_PREFIX_CHARS);
  return MESSAGE_END_PREFIX.test(head) && !NON_ASSISTANT_END_PREFIX.test(head);
}

function capText(text) {
  const trimmed = text.trim();
  if (Buffer.byteLength(trimmed) <= RESULT_MAX_BYTES) return trimmed;
  return Buffer.from(trimmed).subarray(0, RESULT_MAX_BYTES).toString("utf8").replace(/�+$/, "") + TRUNCATED_MARKER;
}

// capBytes truncates on a byte budget without leaving a split code point.
function capBytes(text, max) {
  if (Buffer.byteLength(text) <= max) return text;
  return Buffer.from(text).subarray(0, max).toString("utf8").replace(/�+$/, "");
}

function signalChild(child, signal) {
  try {
    child.kill(signal);
  } catch {
    // already gone
  }
}

// ANSI_ESCAPE matches ANSI CSI sequences, OSC sequences and charset
// designators (the runner's ansiEscRe).
const ANSI_ESCAPE = /\x1b\[[0-9;]*[a-zA-Z]|\x1b\][^\x07]*\x07|\x1b[()][A-Z0-9]/g;

// sanitizeLogLine makes a log line safe for the runner's stderr, which
// reaches the CI log as is: it strips ANSI escapes, breaks "::" so no GitHub
// Actions workflow command can form, blanks encoded line breaks, and turns
// every other control character into a space, as the runner's
// sanitizeOutput does. Values in a log line come from the file system, the
// manifest or the agent's own tool arguments.
export function sanitizeLogLine(text) {
  let s = String(text).replace(ANSI_ESCAPE, "");
  // One pass can rebuild "::" at the seam of two replacements, so repeat
  // until none is left.
  while (s.includes("::")) s = s.replaceAll("::", ": :");
  s = s.replace(/%0[AaDd]/g, " ");
  return s.replace(/[\x00-\x1f\x7f-\x9f]/g, " ");
}

// createAgentTool builds the dispatcher from a manifest. `spawn`, `log` and
// `now` are injectable for tests; every line passed to `log` goes through
// sanitizeLogLine first. run() never throws for a failed child —
// it returns { isError, error } — so the registered execute() decides how
// to surface it (pi marks a result isError only when execute throws).
export function createAgentTool(manifest, { spawn = nodeSpawn, log: rawLog = (m) => console.error(m), now = () => Date.now(), env = process.env, stat = statSync, killGraceMs = DEFAULT_KILL_GRACE_MS, livenessMs = DEFAULT_LIVENESS_MS, manifestPath = "", manifestSum = "", activeTools = () => undefined, registeredTools = () => [], configDir = manifestPath ? dirname(manifestPath) : "" } = {}) {
  const log = (m) => rawLog(sanitizeLogLine(m));
  const agent = manifest?.agent ?? {};
  const maxConcurrent = Math.max(1, Number(agent.maxConcurrent) || DEFAULT_MAX_CONCURRENT);
  const timeoutMs = Math.max(1, (Number(agent.timeoutSeconds) || DEFAULT_TIMEOUT_SECONDS) * 1000);
  let seq = 0;
  let active = 0;
  // waiters are dispatches queued behind maxConcurrent. Each is an object
  // so shutdown (and an abort while queued) can take a specific one out of
  // the queue instead of only ever releasing the head.
  const waiters = [];
  const running = new Set();
  let shuttingDown = false;

  // A slot is held from the moment a ticket is granted one until exactly one
  // release(); `ticket.acquired` records whether this ticket holds one, so
  // only a ticket that does ever gives one back. A waiter therefore settles
  // one of two ways: grant() (the releasing dispatch hands its slot straight
  // over, so `active` is unchanged and the ticket now holds it) or evict()
  // (the dispatch is cancelled and will spawn nothing, so it takes no slot
  // and must not release one). Claiming a slot for an evicted waiter would
  // over-admit: its release() would pass that slot to the next waiter
  // without ever decrementing `active`, and maxConcurrent+1 children would
  // run at once.
  const acquire = (ticket) => {
    if (active < maxConcurrent) {
      active++;
      ticket.acquired = true;
      return Promise.resolve();
    }
    return new Promise((resolve) => {
      ticket.waiter = {
        grant: () => {
          ticket.acquired = true;
          resolve();
        },
        evict: resolve,
      };
      waiters.push(ticket.waiter);
    });
  };
  const release = () => {
    const next = waiters.shift();
    if (next) {
      next.grant();
    } else {
      active--;
    }
  };
  const unqueue = (waiter) => {
    if (!waiter) return;
    const i = waiters.indexOf(waiter);
    if (i < 0) return;
    waiters.splice(i, 1);
    waiter.evict();
  };

  // extensionDigests are the digests Bootstrap recorded for the child -e
  // files it wrote into the config dir — always the dispatcher, plus the
  // optional hook adapter and edit repair, as their launch guards check. They
  // travel inside the manifest, so the manifest digest covers them: a
  // rewrite that drops or edits them is itself a manifest drift, caught
  // first below. The vendored provider extensions under
  // /usr/local/share/pi-extensions carry none on purpose — they are
  // root-owned and read-only in the image, outside anything the agent can
  // write, so there is nothing there to re-check.
  const extensionDigests = Object.entries(agent.extensionDigests ?? {}).filter(
    ([file, want]) => typeof file === "string" && file !== "" && typeof want === "string" && want !== "",
  );

  // gatewayConfigDigest is the digest of the inference-gateway.json the
  // runner rendered, present only when an inference gateway run is
  // registered. Children load the inference-gateway extension, which
  // reads that file, and an inference-gateway.local.json overlay merged
  // over it, from the agent-writable config dir. The runner's guard checks
  // both once, before the parent starts, so they are re-checked here
  // before every dispatch, like extensionDigests.
  const gatewayConfigDigest = typeof agent.gatewayConfigDigest === "string" ? agent.gatewayConfigDigest : "";

  // verifiedGatewayConfig is the runner-rendered config, read once when
  // this extension loads (just after the run command's launch guard
  // checked the same digest) and kept in memory. Children never read the
  // agent-writable file: each gets its own copy of these bytes
  // (writeChildGatewayConfig), named by INFERENCE_GATEWAY_CONFIG_FILE, so
  // a file swapped in the config dir after load cannot reach a child.
  // gatewayConfigLoadError is why it could not be read; every gateway
  // dispatch is then refused.
  let verifiedGatewayConfig = null;
  let gatewayConfigLoadError = "";
  if (gatewayConfigDigest) {
    if (!configDir) {
      gatewayConfigLoadError = "the inference gateway config is pinned but the config dir is unknown; refusing to dispatch";
    } else {
      const cfg = join(configDir, GATEWAY_CONFIG_FILE);
      try {
        const st = lstatSync(cfg);
        if (!st.isFile()) throw new Error("not a regular file");
        const bytes = readFileSync(cfg);
        if (createHash("sha256").update(bytes).digest("hex") !== gatewayConfigDigest) throw new Error("its digest is not the one the runner rendered");
        verifiedGatewayConfig = bytes;
      } catch (err) {
        gatewayConfigLoadError = `cannot load the runner's ${GATEWAY_CONFIG_FILE}: ${err.message}; refusing to dispatch`;
      }
    }
  }

  // writeChildGatewayConfig writes the verified config into a new private
  // directory (mkdtemp, mode 0700; the file 0400) for one child and returns
  // its path and a cleanup. The parent and its children run as one sandbox
  // user, so this is not a permission boundary against a concurrent writer
  // with that uid: what it removes is the shared, predictable, agent-
  // writable path between verification and the child's read. The path is
  // new per child and exists only while the child runs.
  const writeChildGatewayConfig = () => {
    const dir = mkdtempSync(join(tmpdir(), "fullsend-gateway-"));
    const path = join(dir, GATEWAY_CONFIG_FILE);
    try {
      writeFileSync(path, verifiedGatewayConfig, { mode: 0o400, flag: "wx" });
    } catch (err) {
      rmSync(dir, { recursive: true, force: true });
      throw err;
    }
    return { path, cleanup: () => rmSync(dir, { recursive: true, force: true }) };
  };

  // gatewayConfigDrift reports why the gateway config may not be trusted
  // for a child, or "" when it may. It fails closed: no config dir, a
  // config that is not a regular file (a symlink included), a digest
  // mismatch, or any overlay entry at all (a dangling symlink included).
  const gatewayConfigDrift = () => {
    if (!gatewayConfigDigest) return "";
    if (gatewayConfigLoadError) return gatewayConfigLoadError;
    const cfg = join(configDir, GATEWAY_CONFIG_FILE);
    const local = join(configDir, GATEWAY_LOCAL_CONFIG_FILE);
    try {
      lstatSync(local);
      return `${GATEWAY_LOCAL_CONFIG_FILE} is present in the pi config dir; refusing to dispatch`;
    } catch (err) {
      if (err?.code !== "ENOENT") return `cannot check ${local} before dispatching: ${err.message}`;
    }
    let st;
    try {
      st = lstatSync(cfg);
    } catch (err) {
      return `cannot check ${cfg} before dispatching: ${err.message}`;
    }
    if (!st.isFile()) return `${GATEWAY_CONFIG_FILE} is not a regular file; refusing to dispatch`;
    let sum;
    try {
      sum = createHash("sha256").update(readFileSync(cfg)).digest("hex");
    } catch (err) {
      return `cannot re-read ${cfg} before dispatching: ${err.message}`;
    }
    if (sum !== gatewayConfigDigest) return `${GATEWAY_CONFIG_FILE} changed since the runner rendered it; refusing to dispatch`;
    return "";
  };

  // manifestDrift re-reads the manifest and the config-dir extensions it
  // names, and reports whether they still hash to what this extension
  // loaded. The launch guards in buildPiRunCommand check both once, before
  // pi starts; an iteration then runs for minutes with those files sitting
  // in a config dir the agent can write to, and between them they name the
  // binary a child runs, the -e list it loads, its tool allowlist and where
  // its usage is recorded.
  //
  // The hook adapter is the sharper half: nothing re-verifies it after the
  // launch guard, a parent with `write` can replace it mid-iteration, and a
  // rewritten adapter simply omits its own manifest-digest check — so every
  // child dispatched afterwards would come up unhooked. Both are therefore
  // re-checked immediately before every dispatch, inside the slot this
  // dispatch holds. The manifest half is skipped when the caller supplied
  // no digest — the unit tests build a tool from an object, not a file.
  const manifestDrift = async () => {
    if (manifestPath && manifestSum) {
      let sum;
      try {
        sum = createHash("sha256").update(readFileSync(manifestPath)).digest("hex");
      } catch (err) {
        return `cannot re-read ${manifestPath} before dispatching: ${err.message}`;
      }
      if (sum !== manifestSum) return "manifest changed since load; refusing to dispatch";
    }
    for (const [file, want] of extensionDigests) {
      let sum;
      try {
        sum = createHash("sha256").update(readFileSync(file)).digest("hex");
      } catch (err) {
        return `cannot re-read ${file} before dispatching: ${err.message}`;
      }
      if (sum !== want) return `${basename(file)} changed since load; refusing to dispatch`;
    }
    for (const ext of agent.declaredExtensions ?? []) {
      try {
        if (await extensionTreeHash(ext.path) !== ext.sha256) return `${ext.name} changed since load; refusing to dispatch`;
      } catch (err) {
        return `cannot verify extension ${ext.name}: ${err.message}`;
      }
    }
    return gatewayConfigDrift();
  };

  const recordUsage = (record) => {
    if (!agent.usageFile) return;
    try {
      mkdirSync(dirname(agent.usageFile), { recursive: true });
      appendFileSync(agent.usageFile, JSON.stringify(record) + "\n");
    } catch (err) {
      log(`${LOG_PREFIX} cannot write ${agent.usageFile}: ${err.message}`);
    }
  };

  // runChild spawns one child and resolves when it is gone, stopping it as
  // timed out after limitMs. It resolves a handle synchronously through
  // `out` so the caller can terminate the child on abort or shutdown while
  // it is still running.
  const childLoadout = (type) => {
    const active = activeTools();
    const tools = childTools(agent, type, active, registeredTools());
    const activeNames = active ?? childTools(agent, type, undefined);
    return { tools, activeTools: tools.filter((t) => activeNames.includes(t)) };
  };
  const runChild = (id, params, modelSpec, loadout, out, personaName, limitMs) =>
    new Promise((resolve) => {
      const state = newStreamState();
      const startedAt = now();
      const args = childArgs(agent, { seq: id, modelSpec, ...loadout, personaName });
      const spawnEnv = childEnv(env, modelSpec);
      let gatewayCopy;
      if (verifiedGatewayConfig) {
        try {
          gatewayCopy = writeChildGatewayConfig();
        } catch (err) {
          resolve({ state, startedAt, exitCode: null, signal: null, spawnError: `writing the child's inference gateway config: ${err.message}`, stderr: "", timedOut: false, pid: undefined, droppedLines: 0 });
          return;
        }
        spawnEnv[GATEWAY_CONFIG_FILE_ENV] = gatewayCopy.path;
      }
      const launch = childLaunch(env);
      if (launch === null) {
        gatewayCopy?.cleanup();
        resolve({ state, startedAt, exitCode: null, signal: null, spawnError: `${CHILD_BIN_ENV} and ${CHILD_NODE_ENV} do not name an absolute pi and node`, stderr: "", timedOut: false, pid: undefined, droppedLines: 0 });
        return;
      }
      let child;
      try {
        child = spawn(launch.command, [...launch.prefix, ...args], {
          env: spawnEnv,
          // stdin carries the prompt; a child in the parent's process group
          // so `detached` is not set — a killed parent must not leave
          // children spending tokens, and the SIGTERM below is what makes
          // pi clean up its own detached bash grandchildren.
          stdio: ["pipe", "pipe", "pipe"],
        });
      } catch (err) {
        gatewayCopy?.cleanup();
        resolve({ state, startedAt, exitCode: null, signal: null, spawnError: err.message, stderr: "", timedOut: false, pid: undefined, droppedLines: 0 });
        return;
      }
      let timedOut = false;
      let stderr = "";
      let buffered = "";
      let dropping = false;
      // dropAgentEnd records whether the line being dropped began as an
      // agent_end envelope, decided when the buffer first overflows.
      let dropAgentEnd = false;
      let droppedLines = 0;
      let killTimer;
      // terminate is the whole stop sequence: SIGTERM first so pi runs its
      // handler (kills the detached bash processes it tracks, exits 143),
      // SIGKILL only if it is still there after the grace period.
      const terminate = () => {
        if (child.exitCode !== null || child.signalCode !== null) return;
        signalChild(child, "SIGTERM");
        if (killTimer !== undefined) return;
        killTimer = setTimeout(() => signalChild(child, "SIGKILL"), killGraceMs);
        if (typeof killTimer.unref === "function") killTimer.unref();
      };
      const handle = { child, terminate };
      if (out) out.handle = handle;
      running.add(handle);
      const timer = setTimeout(() => {
        timedOut = true;
        terminate();
      }, Math.max(1, limitMs));
      // The prompt is written and the pipe closed at once: pi reads stdin
      // to EOF before it starts. A child that dies first (or never drains a
      // prompt larger than the pipe buffer) makes this EPIPE, which is an
      // ordinary outcome here — `close` already carries the verdict — but
      // an unhandled "error" on the stream would take the parent down.
      child.stdin.on("error", () => {});
      child.stdin.end(params.prompt);
      child.stdout.setEncoding("utf8");
      child.stdout.on("data", (chunk) => {
        buffered += chunk;
        let nl;
        while ((nl = buffered.indexOf("\n")) >= 0) {
          const line = buffered.slice(0, nl);
          buffered = buffered.slice(nl + 1);
          // While dropping, the first complete line is the tail of the
          // oversized one; skip it and resume parsing.
          if (dropping) {
            dropping = false;
            droppedLines++;
            if (dropAgentEnd) state.ended = true;
            dropAgentEnd = false;
            continue;
          }
          // A complete oversized line (its newline arrived in the same
          // chunk that carried the bulk of it) is dropped here; one that
          // has not terminated yet is dropped by the buffer cap below.
          if (line.length > MAX_STDOUT_LINE_CHARS) {
            droppedLines++;
            if (isAgentEndPrefix(line)) state.ended = true;
            if (isAssistantMessageEndPrefix(line)) state.assistantLost = true;
            continue;
          }
          consumeLine(state, line);
        }
        if (buffered.length > MAX_STDOUT_LINE_CHARS) {
          // Only the first overflow holds the line's start; a later one
          // (a line several times the cap) is mid-line content.
          if (!dropping) {
            dropAgentEnd = isAgentEndPrefix(buffered);
            if (isAssistantMessageEndPrefix(buffered)) state.assistantLost = true;
          }
          dropping = true;
          buffered = "";
        }
      });
      child.stderr.setEncoding("utf8");
      child.stderr.on("data", (chunk) => {
        stderr = (stderr + chunk).slice(-STDERR_TAIL_BYTES);
      });
      const finish = (exitCode, signal, spawnError) => {
        gatewayCopy?.cleanup();
        clearTimeout(timer);
        if (killTimer !== undefined) clearTimeout(killTimer);
        running.delete(handle);
        if (!dropping && buffered.trim() !== "") consumeLine(state, buffered);
        // An oversized line still open at EOF is not taken as agent_end
        // even if its prefix says so: pi writes each event and its newline
        // in one write, so a missing newline means the envelope was cut
        // short, and its end cannot be checked the way JSON.parse checks a
        // short unterminated line above.
        if (dropping) droppedLines++;
        resolve({ state, startedAt, exitCode, signal, spawnError, stderr, timedOut, pid: child.pid, droppedLines });
      };
      child.once("error", (err) => finish(null, null, err.message));
      child.once("close", (code, signal) => finish(code, signal, undefined));
    });

  const run = async (params, { parentModel, signal, onUpdate } = {}) => {
    const id = ++seq;
    // Older manifests may omit toolMode, but must still carry the resource
    // permissions needed to construct a safe child loadout. Reject before
    // acquiring a slot rather than letting childArgs reject the run promise.
    const permissionError = resourcePermissionsError(agent);
    if (permissionError) {
      return { seq: id, isError: true, error: permissionError, text: "", stopReason: "rejected", model: "" };
    }
    const description = typeof params?.description === "string" ? params.description : "";
    const subagentType = typeof params?.subagent_type === "string" ? params.subagent_type.trim() : "";
    // Persona dispatch (#7031): when subagent_type names a registered persona,
    // use its resolved model and log if the caller also supplied a model arg.
    const persona = lookupPersona(agent, subagentType);
    let modelSpec;
    if (persona) {
      modelSpec = typeof persona.model === "string" ? persona.model.trim() : "";
      if (typeof params?.model === "string" && params.model.trim() !== "") {
        log(`${LOG_PREFIX} #${id} persona "${subagentType}": ignoring model="${params.model}" — persona model used instead`);
      }
      if (modelSpec === "") {
        // Nothing configured this persona, so inherit the parent's live
        // model. The caller's argument is deliberately not passed: a
        // persona never takes its model from the caller.
        try {
          modelSpec = resolveModel(agent, "", parentModel);
        } catch (err) {
          return { seq: id, isError: true, error: err.message, text: "", stopReason: "rejected", model: "" };
        }
        if (!modelSpec) {
          // Structural guard: falling through to the shared resolve below
          // would consult params.model, and a persona never takes its
          // model from the caller.
          return { seq: id, isError: true, error: `persona "${subagentType}" has no model and this run reports none to inherit`, text: "", stopReason: "rejected", model: "" };
        }
      }
    } else if (subagentType !== "" && agent?.skippedPersonas?.[subagentType.toLowerCase()]) {
      // A persona file that did not register at Bootstrap: say why rather
      // than run the name as an anonymous child with the parent's tools.
      return { seq: id, isError: true, error: `subagent_type "${subagentType}" names a persona that was not registered: ${agent.skippedPersonas[subagentType.toLowerCase()]}`, text: "", stopReason: "rejected", model: "" };
    } else if (subagentType !== "" && !CLAUDE_BUILTIN_AGENT_TYPES.has(subagentType.toLowerCase())) {
      // Unknown non-empty type: reject when personas are registered (the
      // caller likely misspelled a persona name); otherwise accept for
      // forward compatibility.
      const names = registeredPersonaNames(agent);
      if (names.length > 0) {
        return { seq: id, isError: true, error: `subagent_type "${subagentType}" is not a registered persona; available: ${names.join(", ")}`, text: "", stopReason: "rejected", model: "" };
      }
    }
    if (!modelSpec) {
      try {
        modelSpec = resolveModel(agent, params?.model, parentModel);
      } catch (err) {
        return { seq: id, isError: true, error: err.message, text: "", stopReason: "rejected", model: "" };
      }
    }
    // A Vertex child without an ADC file would fail on its first call.
    if (VERTEX_PROVIDERS.has(providerOf(modelSpec)) && !vertexChildAuthenticated(providerOf(modelSpec), env, stat)) {
      const arg = typeof params?.model === "string" ? params.model.trim() : "";
      const subject = persona ? `persona "${subagentType}"` : arg !== "" ? `model "${arg}"` : `the default sub-agent model "${modelSpec}"`;
      const error = `${subject}: provider "${providerOf(modelSpec)}" is not available in this run (Vertex sub-agents need GOOGLE_APPLICATION_CREDENTIALS set on the runner and mounted in host_files)`;
      return { seq: id, isError: true, error, text: "", stopReason: "rejected", model: "" };
    }
    if (typeof params?.prompt !== "string" || params.prompt.trim() === "") {
      return { seq: id, isError: true, error: "prompt is required", text: "", stopReason: "rejected", model: modelSpec };
    }
    const cancelled = () => {
      if (shuttingDown) return { seq: id, isError: true, error: "the session is shutting down", text: "", stopReason: "aborted", model: modelSpec };
      if (signal?.aborted) return { seq: id, isError: true, error: "the tool call was aborted", text: "", stopReason: "aborted", model: modelSpec };
      return null;
    };
    let early = cancelled();
    if (early) return early;
    // The ticket carries the queue entry (before a slot is free) and then
    // the running child, so an abort reaches whichever stage the dispatch
    // is in. The listener is removed on every exit path.
    const ticket = {};
    const onAbort = () => {
      if (ticket.handle) ticket.handle.terminate();
      else unqueue(ticket.waiter);
    };
    signal?.addEventListener?.("abort", onAbort, { once: true });
    let outcome;
    try {
      await acquire(ticket);
      // Re-check: shutdown or an abort can land while this dispatch is
      // queued, and shutdown drains the queue rather than leaving waiters
      // pending forever.
      early = cancelled();
      if (early) {
        // Only a ticket that was granted a slot gives one back; one that was
        // evicted from the queue never held one.
        if (ticket.acquired) release();
        return early;
      }
      let liveness;
      try {
        const drift = await manifestDrift();
        early = cancelled();
        if (early) return early;
        if (drift) {
          return { seq: id, isError: true, error: drift, text: "", stopReason: "rejected", model: modelSpec };
        }
        log(`${LOG_PREFIX} #${id}${persona ? ` [${subagentType}]` : ""} ${modelSpec} start "${capBytes(description, MAX_DESCRIPTION_BYTES)}"`);
        const personaName = persona ? subagentType.trim().toLowerCase() : "";
        // One deadline for the whole dispatch, set once it holds a slot:
        // every attempt of the fallback chain shares it, so a chain never
        // runs longer than a single child could.
        const deadline = now() + timeoutMs;
        // Liveness for the runner's stall watchdog (see DEFAULT_LIVENESS_MS),
        // across every attempt of the fallback chain; unref'd so a pending
        // tick never holds the parent open.
        const startedAt = now();
        liveness = typeof onUpdate === "function"
          ? setInterval(() => onUpdate({
            content: [{ type: "text", text: `sub-agent #${id} running ${Math.round((now() - startedAt) / 1000)}s` }],
            details: { seq: id, model: modelSpec },
          }), livenessMs)
          : undefined;
        if (liveness && typeof liveness.unref === "function") liveness.unref();
        outcome = await runChild(id, params, modelSpec, childLoadout(params?.subagent_type), ticket, personaName, timeoutMs);
        // Walk the alias's fallback chain while the project does not serve
        // the model (#8426). The abandoned attempt's session is removed so
        // it is not extracted as an error on a dispatch that succeeded. A
        // fallback is not started with less than MIN_FALLBACK_MS left; the
        // abandoned attempt is then final.
        const chain = childFallbacks(agent, params, persona).filter((s) => s !== modelSpec);
        for (const next of chain) {
          if (!childModelNotServed(outcome) || cancelled()) break;
          const remainingMs = deadline - now();
          if (remainingMs < MIN_FALLBACK_MS) break;
          const nextDrift = await manifestDrift();
          early = cancelled();
          if (early) return early;
          if (nextDrift) {
            return { seq: id, isError: true, error: nextDrift, text: "", stopReason: "rejected", model: modelSpec };
          }
          log(`${LOG_PREFIX} #${id} model ${modelSpec} is not available (not served in this project); falling back to ${next}`);
          try {
            rmSync(childSessionDir(agent, id, personaName), { recursive: true, force: true });
          } catch (err) {
            log(`${LOG_PREFIX} #${id} cannot remove the abandoned attempt's session: ${err.message}`);
          }
          modelSpec = next;
          outcome = await runChild(id, params, modelSpec, childLoadout(params?.subagent_type), ticket, personaName, remainingMs);
        }
      } finally {
        if (liveness) clearInterval(liveness);
        release();
      }
    } finally {
      signal?.removeEventListener?.("abort", onAbort);
    }
    const { state, startedAt, exitCode, signal: exitSignal, spawnError, stderr, timedOut, pid, droppedLines } = outcome;
    const durationMs = Math.max(0, now() - startedAt);
    const tail = stderr.trim();
    let error = "";
    let stopReason = state.stopReason;
    if (spawnError) {
      error = `could not start pi: ${spawnError}`;
      stopReason = "error";
    } else if (timedOut) {
      error = `sub-agent timed out after ${timeoutMs / 1000}s`;
      stopReason = "timeout";
    } else if ((shuttingDown || signal?.aborted) && exitCode !== 0) {
      error = shuttingDown
        ? "sub-agent was killed because the session shut down"
        : "sub-agent was killed because the tool call was aborted";
      stopReason = "aborted";
    } else if (exitCode !== 0) {
      error = `pi exited ${exitCode ?? `on ${exitSignal}`}${tail ? `: ${tail}` : ""}`;
      stopReason = stopReason || "error";
    } else if (state.assistantLost) {
      // The final assistant message was too large to read, so the text and
      // stop reason in hand may be from an earlier message; fail closed.
      error = `sub-agent's last assistant message exceeded ${MAX_STDOUT_LINE_CHARS} chars and was dropped; its result and stop reason are unknown`;
      stopReason = "incomplete";
    } else if (stopReason === "error" || stopReason === "aborted") {
      error = state.errorMessage || `sub-agent stopped with stopReason ${stopReason}`;
    } else if (!state.ended) {
      error = `sub-agent produced no agent_end${tail ? `: ${tail}` : ""}`;
      stopReason = stopReason || "incomplete";
    }
    const isError = error !== "";
    if (droppedLines > 0) log(`${LOG_PREFIX} #${id} dropped ${droppedLines} stdout line(s) over ${MAX_STDOUT_LINE_CHARS} chars`);
    log(`${LOG_PREFIX} #${id} done ${durationMs}ms ${stopReason || "unknown"}`);
    recordUsage({
      seq: id,
      // The persona this child ran as, so a cost report can say which
      // persona spent what; per-model aggregation is unaffected.
      ...(persona ? { persona: subagentType.trim().toLowerCase() } : {}),
      model: modelSpec,
      provider: state.provider || providerOf(modelSpec),
      description: capBytes(description, MAX_DESCRIPTION_BYTES),
      startedAt: new Date(startedAt).toISOString(),
      durationMs,
      usage: state.usage,
      stopReason,
      isError,
    });
    return { seq: id, isError, error, text: capText(state.text), stopReason, model: modelSpec, pid, durationMs, usage: state.usage };
  };

  const shutdown = () => {
    shuttingDown = true;
    for (const handle of running) handle.terminate();
    // Queued dispatches would otherwise never settle: nothing will call
    // release() for them once the in-flight children are gone. They are
    // evicted, not granted: none of them will spawn a child, so none takes
    // a slot (see acquire).
    for (const waiter of waiters.splice(0)) waiter.evict();
  };

  return { run, shutdown, inFlight: () => running.size };
}

export default function (pi) {
  if (process.argv.includes("--fullsend-child-active-tools")) {
    pi.registerFlag("fullsend-child-active-tools", { type: "string", description: "Inherited child active tool loadout" });
    const restoreActiveTools = () => {
      try {
        const active = JSON.parse(pi.getFlag("fullsend-child-active-tools"));
        if (!Array.isArray(active) || active.some((t) => typeof t !== "string")) throw new Error("invalid child active tools");
        pi.setActiveTools(active);
        const actual = pi.getActiveTools();
        const expected = new Set(active);
        // Unknown names are pending: MCP may register after session_start.
        // Only an extra active tool violates inheritance.
        if (actual.some((t) => !expected.has(t))) {
          throw new Error("child active tools do not match inherited loadout");
        }
      } catch (err) {
        // pi catches session_start throws and continues with the initial
        // callable union active. Exit instead, before any model request.
        try {
          writeSync(2, sanitizeLogLine(`${LOG_PREFIX} cannot restore child active tools: ${err.message}`) + "\n");
        } finally {
          process.exit(1);
        }
      }
    };
    pi.on("session_start", restoreActiveTools);
    // MCP can await startup in before_agent_start. Reapply after those
    // handlers and on later turns as registrations arrive.
    pi.on("before_agent_start", restoreActiveTools);
    pi.on("agent_start", restoreActiveTools);
    pi.on("turn_start", restoreActiveTools);
    return;
  }
  if (process.env[DEPTH_ENV] !== undefined) {
    console.error(`${LOG_PREFIX} ${DEPTH_ENV} is set: this is a sub-agent, the Agent tool is not registered (no recursion)`);
    return;
  }
  const manifestPath = process.env.FULLSEND_PI_MANIFEST || DEFAULT_MANIFEST_PATH;
  let manifest;
  let manifestSum;
  try {
    // The bytes are read once and both hashed and parsed from that one
    // read, so the digest kept for manifestDrift describes exactly the
    // configuration in use.
    const bytes = readFileSync(manifestPath);
    manifestSum = createHash("sha256").update(bytes).digest("hex");
    manifest = JSON.parse(bytes.toString("utf8"));
  } catch (err) {
    console.error(sanitizeLogLine(`${LOG_PREFIX} cannot read manifest: ${err.message}; the Agent tool is not registered`));
    return;
  }
  if (!manifest?.agent?.enabled) {
    console.error(`${LOG_PREFIX} the Agent tool is not enabled for this agent; nothing registered`);
    return;
  }
  const tool = createAgentTool(manifest, { manifestPath, manifestSum, activeTools: () => pi.getActiveTools(), registeredTools: () => pi.getAllTools() });

  const execute = async (_toolCallId, params, signal, onUpdate, ctx) => {
    const m = ctx?.model;
    const parentModel = m && typeof m.provider === "string" && typeof m.id === "string" ? `${m.provider}/${m.id}` : "";
    // pi aborts a tool call when the turn is cancelled; without this the
    // child would keep running (and spending) until its own timeout.
    const res = await tool.run(params ?? {}, { parentModel, signal, onUpdate });
    if (res.isError) {
      throw new Error(res.text ? `${res.error}\n\n${res.text}` : res.error);
    }
    return {
      content: [{ type: "text", text: res.text }],
      details: { seq: res.seq, model: res.model, stopReason: res.stopReason, durationMs: res.durationMs },
    };
  };

  const description = "Launch a sub-agent that runs a task to completion in its own context and returns its final message. " +
    "Several Agent calls in one message run in parallel. The sub-agent starts with no memory of this conversation, so the prompt must carry everything it needs.";
  for (const name of [TOOL_NAME, TOOL_ALIAS]) {
    pi.registerTool({
      name,
      label: name === TOOL_NAME ? "Agent" : "Task (alias of Agent)",
      description,
      promptSnippet: name === TOOL_NAME ? "Run a sub-agent on a self-contained task; parallel dispatch is several Agent calls in one message" : undefined,
      parameters: AGENT_TOOL_PARAMETERS,
      execute,
    });
  }
  pi.on("session_shutdown", () => tool.shutdown());
}
