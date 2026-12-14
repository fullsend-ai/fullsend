// Unit tests for the fullsend pi Agent tool extension. Run with:
//   node --test internal/runtime/pi_extension/
// Children are a fake `pi` (a node script that prints a canned --mode json
// stream chosen by its prompt argument) or, where the test needs
// deterministic control over process lifetime, an injected spawn.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { EventEmitter } from "node:events";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { PassThrough } from "node:stream";
import { test } from "node:test";

import defaultExport, {
  AGENT_TOOL_PARAMETERS,
  CHILD_BIN_ENV,
  CHILD_NODE_ENV,
  CHILD_SYSTEM_NOTE,
  GATEWAY_CONFIG_FILE,
  GATEWAY_CONFIG_FILE_ENV,
  GATEWAY_LOCAL_CONFIG_FILE,
  MAX_DESCRIPTION_BYTES,
  MAX_STDOUT_LINE_CHARS,
  MIN_FALLBACK_MS,
  OVERSIZED_PREFIX_CHARS,
  RESULT_MAX_BYTES,
  childArgs,
  childEnv,
  childLaunch,
  childFallbacks,
  childModelNotServed,
  childSessionDir,
  childTools,
  extensionTreeHash,
  consumeLine,
  createAgentTool,
  isAgentEndPrefix,
  isAssistantMessageEndPrefix,
  isVertexModelUnavailable,
  resolveModel,
  sanitizeLogLine,
  vertexChildAuthenticated,
  vertexCredentialsUsable,
} from "./fullsend-agent.js";

// Vertex children need an ADC file at dispatch (#7980). Give the whole file
// one, so a test that does not exercise that check is independent of the
// machine it runs on.
const ADC_DIR = mkdtempSync(join(tmpdir(), "fullsend-agent-adc-"));
process.env.GOOGLE_APPLICATION_CREDENTIALS = join(ADC_DIR, "creds.json");
writeFileSync(process.env.GOOGLE_APPLICATION_CREDENTIALS, "{}");

// FAKE_PI reads its prompt from stdin, the way real pi does in --print
// mode, and answers by prompt: "ok" prints a successful stream whose final
// text carries its argv, the prompt it received and
// FULLSEND_SUBAGENT_DEPTH; "fail" ends with stopReason error; "crash" exits
// 3; "noend" never emits agent_end; "hang" sleeps forever (the timeout test
// kills it); "hang-spawn" also leaves a detached grandchild behind, the way
// pi's bash tool does; "hugeline" prints one line far over the cap.
const FAKE_PI = `#!/usr/bin/env node
import { spawn } from "node:child_process";
import { writeFileSync } from "node:fs";
let stdin = "";
process.stdin.setEncoding("utf8");
process.stdin.on("data", (c) => { stdin += c; });
process.stdin.on("end", () => run(stdin.trim()));
process.stdin.resume();
function run(prompt) {
const usage = { input: 100, output: 20, cacheRead: 30, cacheWrite: 5, cost: { total: 0.25 } };
const line = (o) => process.stdout.write(JSON.stringify(o) + "\\n");
line({ type: "session", version: 3, id: "child" });
line({ type: "agent_start" });
if (prompt === "hang") { setTimeout(() => {}, 60_000); }
else if (prompt === "hang-spawn") {
  const kid = spawn(process.execPath, ["-e", "setTimeout(() => {}, 60000)"], { detached: true, stdio: "ignore" });
  kid.unref();
  writeFileSync(process.env.FAKE_PI_KID_FILE, String(kid.pid));
  process.on("SIGTERM", () => { try { process.kill(-kid.pid, "SIGKILL"); } catch {} process.exit(143); });
  setTimeout(() => {}, 60_000);
}
else if (prompt === "crash") { process.stderr.write("boom: provider exploded\\n"); process.exit(3); }
else if (prompt === "fail") {
  line({ type: "message_end", message: { role: "assistant", content: [], model: "m", provider: "p", usage, stopReason: "error", errorMessage: "quota exhausted" } });
  line({ type: "agent_end", messages: [{ role: "assistant", content: [], model: "m", provider: "p", usage, stopReason: "error", errorMessage: "quota exhausted" }] });
  line({ type: "agent_settled" });
} else if (prompt === "noend") {
  line({ type: "message_end", message: { role: "assistant", content: [{ type: "text", text: "partial" }], model: "m", provider: "p", usage, stopReason: "stop" } });
} else if (prompt.startsWith("BIG:")) {
  line({ type: "message_end", message: { role: "assistant", content: [{ type: "text", text: JSON.stringify({ big: prompt.length }) }], model: "m", provider: "p", usage, stopReason: "stop" } });
  line({ type: "agent_end", messages: [] });
} else if (prompt === "hugeline") {
  process.stdout.write(JSON.stringify({ type: "junk", pad: "z".repeat(${MAX_STDOUT_LINE_CHARS + 10}) }) + "\\n");
  line({ type: "message_end", message: { role: "assistant", content: [{ type: "text", text: "after the huge line" }], model: "m", provider: "p", usage, stopReason: "stop" } });
  line({ type: "agent_end", messages: [] });
} else {
  const text = JSON.stringify({ argv: process.argv.slice(2), prompt, depth: process.env.FULLSEND_SUBAGENT_DEPTH ?? null });
  line({ type: "message_end", message: { role: "assistant", content: [{ type: "toolCall", id: "c1", name: "read" }], model: "m", provider: "p", usage, stopReason: "toolUse" } });
  line({ type: "message_end", message: { role: "assistant", content: [{ type: "text", text: "  " + text + "  " }], model: "claude-opus-4-6", provider: "anthropic-vertex", usage, stopReason: "stop" } });
  line({ type: "agent_end", messages: [{ role: "assistant", content: [{ type: "text", text }], model: "claude-opus-4-6", provider: "anthropic-vertex", usage, stopReason: "stop" }] });
  line({ type: "agent_settled" });
}
}
`;

function fixture() {
  const dir = mkdtempSync(join(tmpdir(), "fullsend-agent-"));
  const piBin = join(dir, "fake-pi.mjs");
  writeFileSync(piBin, FAKE_PI, { mode: 0o755 });
  // Children start as the launch pins them (piChildLaunchExport): this node
  // running the fake pi.
  process.env[CHILD_BIN_ENV] = piBin;
  process.env[CHILD_NODE_ENV] = process.execPath;
  const manifest = {
    agentName: "review",
    tools: null,
    hooks: { groups: [], toolNames: {} },
    agent: {
      mcpResourceTools: JSON.parse(readFileSync(new URL("./mcp-resource-tools.json", import.meta.url))),
      enabled: true,
      piBin,
      sessionsDir: join(dir, "sessions"),
      extensions: ["/usr/local/share/pi-extensions/anthropic-vertex", "/usr/local/share/pi-extensions/xai-vertex", "/sandbox/pi-config/fullsend-hooks.js"],
      models: {
        default: "anthropic-vertex/claude-opus-4-6",
        opus: "anthropic-vertex/claude-opus-4-6",
        sonnet: "anthropic-vertex/claude-sonnet-4-6",
        haiku: "anthropic-vertex/claude-haiku-4-5",
      },
      providerModels: { "google-vertex": ["gemini-3.8-flash", "gemini-3.5-flash", "gemini-2.5-pro"] },
      thinking: "medium",
      tools: ["read", "bash", "edit", "write", "grep", "find", "ls"],
      exploreTools: ["read", "grep", "find", "ls"],
      maxConcurrent: 4,
      timeoutSeconds: 900,
      usageFile: join(dir, "subagents", "usage.jsonl"),
    },
  };
  return { dir, manifest };
}

const quiet = { log: () => {} };

test("tool contract mirrors Claude Code's Agent tool", () => {
  assert.deepEqual(AGENT_TOOL_PARAMETERS.required, ["prompt"]);
  assert.deepEqual(Object.keys(AGENT_TOOL_PARAMETERS.properties).sort(), ["description", "model", "prompt", "run_in_background", "subagent_type"]);
  assert.equal(AGENT_TOOL_PARAMETERS.type, "object");
});

test("resolveModel: aliases, Claude ids and provider specs", () => {
  const { manifest } = fixture();
  const a = manifest.agent;
  const parent = "xai-vertex/xai/grok-4.6";
  assert.equal(resolveModel(a, "", parent), parent, "omitted → parent's model");
  assert.equal(resolveModel(a, undefined, ""), a.models.default, "no parent known → manifest default");
  assert.equal(resolveModel(a, "sonnet", parent), "anthropic-vertex/claude-sonnet-4-6");
  assert.equal(resolveModel(a, "Haiku", parent), "anthropic-vertex/claude-haiku-4-5", "aliases are case-insensitive");
  assert.equal(resolveModel(a, "claude-sonnet-4-6@default", parent), "anthropic-vertex/claude-sonnet-4-6", "fleet persona form: @default stripped, bare id matched");
  assert.equal(resolveModel(a, "claude-opus-4-6", parent), "anthropic-vertex/claude-opus-4-6");
  assert.equal(resolveModel(a, "anthropic/claude-sonnet-4-6", parent), "anthropic-vertex/claude-sonnet-4-6", "a direct-API provider prefix is translated to the sandbox provider");
  assert.equal(resolveModel(a, "anthropic-vertex/claude-sonnet-4-6", parent), "anthropic-vertex/claude-sonnet-4-6", "known provider passes through");
  assert.equal(resolveModel(a, "xai/grok-4.6", parent), "xai-vertex/xai/grok-4.6", "short Grok spec is normalized like the runner does");
  assert.equal(resolveModel(a, "xai-vertex/grok-4.6", parent), "xai-vertex/xai/grok-4.6");
  assert.equal(resolveModel(a, "google-vertex/gemini-3.8-flash", parent), "google-vertex/gemini-3.8-flash", "pi's built-in Vertex Gemini provider needs no extension");
  assert.throws(() => resolveModel(a, "anthropic/claude-sonnet-4-20250514", parent), /claude-sonnet-4-20250514.*opus, sonnet, haiku/s, "an invented Claude id is rejected, not passed through");
  assert.throws(() => resolveModel(a, "claude-sonnet-4-20250514", parent), /not available/);
  assert.throws(() => resolveModel(a, "openai/gpt-5", parent), /provider "openai"/, "a provider the run has no credentials for is rejected");
  const noXai = { ...a, extensions: ["/sandbox/pi-config/fullsend-hooks.js"], models: { default: "anthropic-vertex/claude-opus-4-6" } };
  assert.throws(() => resolveModel(noXai, "xai-vertex/xai/grok-4.6", "anthropic-vertex/claude-opus-4-6"), /provider "xai-vertex"/, "a provider whose extension is not in the manifest is rejected");
  assert.equal(
    resolveModel(noXai, "xai-vertex/xai/grok-4.6", "xai-vertex/xai/grok-4.6"),
    "xai-vertex/xai/grok-4.6",
    "naming the parent's own provider is never stricter than omitting model (which inherits the same spec)",
  );
  assert.equal(resolveModel(noXai, "openai/gpt-5-codex", "openai/gpt-5-codex"), "openai/gpt-5-codex", "a parent on a keyless-in-env provider can still dispatch on its own model");

  // pi's "<spec>:<level>" shorthand would override the manifest --thinking.
  assert.equal(resolveModel(a, "anthropic-vertex/claude-sonnet-4-6:high", parent), "anthropic-vertex/claude-sonnet-4-6");
  assert.equal(resolveModel(a, "sonnet:XHIGH", parent), "anthropic-vertex/claude-sonnet-4-6");
  assert.equal(resolveModel(a, ":max", parent), parent, "a bare level is not a model; fall back like an omitted spec");
  assert.throws(() => resolveModel(a, "sonnet:turbo", parent), /not available/, "an unknown suffix is not silently dropped");
});

test("resolveModel: an id is checked against a closed set, not just its provider prefix", () => {
  const { manifest } = fixture();
  const a = manifest.agent;
  const parent = "xai-vertex/xai/grok-4.6";

  // An allowed provider is not a licence to name any id under it: the spec
  // would reach the API as an unknown model instead of being corrected.
  assert.throws(
    () => resolveModel(a, "anthropic-vertex/claude-sonnet-4-20250514", parent),
    /is not a model this run serves on "anthropic-vertex"/,
    "an invented Claude id under the sandbox provider is rejected, not passed through",
  );
  assert.throws(() => resolveModel(a, "google-vertex/gemini-9-ultra", parent), /is not a model this run serves on "google-vertex"/);
  assert.throws(
    () => resolveModel({ ...a, providerModels: undefined }, "google-vertex/gemini-3.8-flash", parent),
    /is not a model this run serves/,
    "a manifest without providerModels serves no bare provider ids: it is written by the same Bootstrap as this file",
  );

  // What the closed set does accept.
  assert.equal(resolveModel(a, "google-vertex/gemini-2.5-pro", parent), "google-vertex/gemini-2.5-pro", "a catalog id the manifest lists");
  assert.equal(resolveModel(a, "GOOGLE-VERTEX/GEMINI-3.8-FLASH", parent), "google-vertex/gemini-3.8-flash", "matched case-insensitively, returned canonical");
  assert.equal(resolveModel(a, parent, parent), parent, "the parent's own spec, whatever provider it is on");
  assert.equal(resolveModel(a, "anthropic-vertex/claude-haiku-4-5", parent), "anthropic-vertex/claude-haiku-4-5", "a model-table entry");
});

test("resolveModel: a Grok spec is normalized and then checked against the closed set", () => {
  const { manifest } = fixture();
  // A parent that is not on Grok, so nothing here is served merely because
  // it is the parent's own spec: this exercises the providerModels path.
  const parent = "anthropic-vertex/claude-opus-4-6";
  const a = { ...manifest.agent, providerModels: { ...manifest.agent.providerModels, "xai-vertex": ["xai/grok-4.6"] } };

  for (const spec of ["xai/grok-4.6", "xai-vertex/grok-4.6", "xai-vertex/xai/grok-4.6", "XAI/GROK-4.6"]) {
    assert.equal(resolveModel(a, spec, parent), "xai-vertex/xai/grok-4.6", `every spelling lands on the three-segment spec: ${spec}`);
  }

  // The provider prefix is not a licence to name an id: an invented Grok id
  // would reach Vertex as an unknown model, which is what the closed set
  // exists to prevent for every other provider.
  assert.throws(
    () => resolveModel(a, "xai-vertex/xai/grok-invented", parent),
    /is not a model this run serves on "xai-vertex"/,
    "an invented Grok id under an allowed provider is rejected, not passed through",
  );
  assert.throws(() => resolveModel(a, "xai/grok-invented", parent), /is not a model this run serves on "xai-vertex"/);
  assert.throws(
    () => resolveModel({ ...a, providerModels: undefined }, "xai/grok-4.6", parent),
    /is not a model this run serves on "xai-vertex"/,
    "a manifest without providerModels serves no bare Grok id either",
  );

  // Without the extension the provider is refused before the id is looked
  // up, and it is named as the provider the spec really targets.
  const noXai = { ...a, extensions: ["/sandbox/pi-config/fullsend-hooks.js"] };
  for (const spec of ["xai/grok-4.6", "xai-vertex/xai/grok-4.6"]) {
    assert.throws(() => resolveModel(noXai, spec, parent), /provider "xai-vertex" is not available in this run/, spec);
  }
});

test("resolveModel: openai under a non-openai parent needs a configured openai child (#7981)", () => {
  const { manifest } = fixture();
  const parent = "anthropic-vertex/claude-opus-4-6";
  // No configured openai child: the provider is not attached, so a model
  // argument cannot pick openai, and the refusal names how to get it.
  assert.throws(
    () => resolveModel(manifest.agent, "openai/gpt-5.6-luna", parent),
    /provider "openai" is not available in this run \(declare "openai" in the harness providers and set the model on a persona or subagents\.default/,
  );
  // A configured openai child puts its id in providerModels: that exact
  // model is now servable by name, and any other openai id is not.
  const a = { ...manifest.agent, providerModels: { ...manifest.agent.providerModels, openai: ["gpt-5.6-luna"] } };
  assert.equal(resolveModel(a, "openai/gpt-5.6-luna", parent), "openai/gpt-5.6-luna");
  assert.throws(
    () => resolveModel(a, "openai/gpt-9", parent),
    /"gpt-9" is not a model this run serves on "openai" \(it serves the openai models configured on a persona or subagents\.default/,
  );
  // An empty list admits nothing.
  const empty = { ...manifest.agent, providerModels: { ...manifest.agent.providerModels, openai: [] } };
  assert.throws(() => resolveModel(empty, "openai/gpt-5.6-luna", parent), /provider "openai" is not available in this run/);
});

test("resolveModel: gateway under a non-gateway parent is admitted by its listed ids (#8280)", () => {
  const { manifest } = fixture();
  // The child gets the extension as /usr/local/share/pi-extensions/
  // inference-gateway; its basename is not the provider id it registers.
  const extensions = [...manifest.agent.extensions, "/usr/local/share/pi-extensions/inference-gateway"];
  for (const parent of ["google-vertex/gemini-3.8-flash", "openai/gpt-5.6-luna", "anthropic-vertex/claude-opus-4-6"]) {
    // No gateway list (no inference.gateway block): the provider is not
    // available, even with the extension on the -e list.
    assert.throws(
      () => resolveModel({ ...manifest.agent, extensions }, "gateway/m1", parent),
      /provider "gateway" is not available in this run/,
      `no list under ${parent}`,
    );
    const empty = { ...manifest.agent, extensions, providerModels: { ...manifest.agent.providerModels, gateway: [] } };
    assert.throws(() => resolveModel(empty, "gateway/m1", parent), /provider "gateway" is not available in this run/, `empty list under ${parent}`);

    // Bootstrap lists the rendered config's ids: exactly those resolve.
    const a = { ...manifest.agent, extensions, providerModels: { ...manifest.agent.providerModels, gateway: ["m1", "Team/M2"] } };
    assert.equal(resolveModel(a, "gateway/m1", parent), "gateway/m1", `listed id under ${parent}`);
    assert.equal(resolveModel(a, "gateway/team/m2", parent), "gateway/Team/M2", "an id with a slash, matched case-insensitively");
    assert.throws(() => resolveModel(a, "gateway/m9", parent), /"m9" is not a model this run serves on "gateway"/, `unlisted id under ${parent}`);
  }
});

test("vertexCredentialsUsable: a non-empty regular file, else gcloud's ADC file (#7980)", () => {
  const dir = mkdtempSync(join(tmpdir(), "fullsend-adc-"));
  const file = join(dir, "creds.json");
  writeFileSync(file, "{}");
  const empty = join(dir, "empty.json");
  writeFileSync(empty, "");
  const home = join(dir, "home");
  mkdirSync(join(home, ".config", "gcloud"), { recursive: true });
  assert.equal(vertexCredentialsUsable({ GOOGLE_APPLICATION_CREDENTIALS: file }), true);
  assert.equal(vertexCredentialsUsable({ google_application_credentials: file }), true, "the lowercase form when the variable is unset");
  assert.equal(vertexCredentialsUsable({ GOOGLE_APPLICATION_CREDENTIALS: join(dir, "nope.json"), google_application_credentials: file }), false, "a set variable wins");
  assert.equal(vertexCredentialsUsable({ GOOGLE_APPLICATION_CREDENTIALS: `${file} ` }), false, "the value is used verbatim");
  assert.equal(vertexCredentialsUsable({ GOOGLE_APPLICATION_CREDENTIALS: " ", google_application_credentials: file }), false, "a whitespace-only variable still wins");
  for (const [name, env] of Object.entries({
    missing: { GOOGLE_APPLICATION_CREDENTIALS: join(dir, "nope.json") },
    empty: { GOOGLE_APPLICATION_CREDENTIALS: empty },
    directory: { GOOGLE_APPLICATION_CREDENTIALS: dir },
    unset: { HOME: home },
    "no home": {},
  })) {
    assert.equal(vertexCredentialsUsable(env), false, name);
  }
  writeFileSync(join(home, ".config", "gcloud", "application_default_credentials.json"), "{}");
  assert.equal(vertexCredentialsUsable({ HOME: home }), true, "gcloud's ADC file when the variable is unset");
  assert.equal(vertexCredentialsUsable({ HOME: home, GOOGLE_APPLICATION_CREDENTIALS: empty }), false, "a set variable is not bypassed");
  rmSync(dir, { recursive: true, force: true });
});

test("Vertex children are refused at dispatch without an ADC file (#7980)", async () => {
  const { dir, manifest } = personaFixture();
  const parentModel = "openai/gpt-5.6-luna";
  const why = /: provider "anthropic-vertex" is not available in this run \(Vertex sub-agents need GOOGLE_APPLICATION_CREDENTIALS set on the runner and mounted in host_files\)$/;
  const noADC = { ...process.env, GOOGLE_APPLICATION_CREDENTIALS: "", HOME: join(dir, "no-home") };
  const tool = createAgentTool(manifest, { spawn, ...quiet, env: noADC });
  const cases = [
    [{ prompt: "ok", model: "sonnet" }, /^model "sonnet"/],
    [{ prompt: "ok", subagent_type: "style" }, /^persona "style"/],
  ];
  for (const [params, subject] of cases) {
    const res = await tool.run(params, { parentModel });
    assert.equal(res.isError, true);
    assert.equal(res.stopReason, "rejected");
    assert.match(res.error, subject);
    assert.match(res.error, why);
  }
  manifest.agent.subagentDefault = "anthropic-vertex/claude-haiku-4-5";
  const def = await createAgentTool(manifest, { spawn, ...quiet, env: noADC }).run({ prompt: "ok" }, { parentModel });
  assert.match(def.error, /^the default sub-agent model "anthropic-vertex\/claude-haiku-4-5": provider "anthropic-vertex"/);

  // The stat is injectable; a usable file serves the child, and a
  // non-Vertex child never needs one.
  const stat = () => ({ isFile: () => true, size: 10 });
  const ok = await createAgentTool(manifest, { spawn, ...quiet, env: { ...noADC, GOOGLE_APPLICATION_CREDENTIALS: "/x.json" }, stat }).run({ prompt: "ok", model: "sonnet" }, { parentModel });
  assert.equal(ok.isError, false, ok.error);
  assert.equal(ok.model, "anthropic-vertex/claude-sonnet-4-6");
  // pi's google-vertex takes GOOGLE_CLOUD_API_KEY before ADC; the other
  // Vertex providers do not.
  const withKey = { ...noADC, GOOGLE_CLOUD_API_KEY: "k" };
  assert.equal(vertexChildAuthenticated("google-vertex", withKey), true);
  assert.equal(vertexChildAuthenticated("anthropic-vertex", withKey), false);
  assert.equal(vertexChildAuthenticated("xai-vertex", withKey), false);
  const keyTool = createAgentTool(manifest, { spawn, ...quiet, env: withKey });
  const gemini = await keyTool.run({ prompt: "ok", model: "google-vertex/gemini-3.8-flash" }, { parentModel });
  assert.equal(gemini.isError, false, gemini.error);
  const claude = await keyTool.run({ prompt: "ok", model: "sonnet" }, { parentModel });
  assert.match(claude.error, why);
  const own = await createAgentTool(manifest, { spawn, ...quiet, env: noADC }).run({ prompt: "ok", model: parentModel }, { parentModel });
  assert.notEqual(own.stopReason, "rejected", own.error);
  rmSync(dir, { recursive: true, force: true });
});

test("childTools: Explore is read-only, everything else is the parent's built-ins minus Agent/Task", () => {
  const { manifest } = fixture();
  assert.deepEqual(childTools(manifest.agent, "Explore"), ["read", "grep", "find", "ls"]);
  assert.deepEqual(childTools(manifest.agent, "explore"), ["read", "grep", "find", "ls"]);
  assert.deepEqual(childTools(manifest.agent, "general-purpose"), ["read", "bash", "edit", "write", "grep", "find", "ls"]);
  assert.deepEqual(childTools(manifest.agent, undefined), ["read", "bash", "edit", "write", "grep", "find", "ls"]);
  assert.deepEqual(childTools({ ...manifest.agent, tools: ["bash", "Agent", "Task", "read"] }, ""), ["bash", "read"]);
  assert.deepEqual(
    childTools({ ...manifest.agent, tools: ["read", "bash"] }, "Explore"),
    ["read"],
    "Explore is intersected with the parent's set: a child never reaches past its parent",
  );
  assert.deepEqual(childTools({ ...manifest.agent, tools: ["bash"] }, "Explore"), [], "no overlap leaves an empty allowlist");
});

test("childArgs mirrors the runner's pi command line, extensions in manifest order", () => {
  const { manifest } = fixture();
  const args = childArgs(manifest.agent, { seq: 3, modelSpec: "anthropic-vertex/claude-sonnet-4-6", tools: ["read", "grep"] });
  assert.deepEqual(args, [
    "--print", "--mode", "json", "--no-approve", "--no-extensions", "--no-prompt-templates", "--no-themes",
    "--session-dir", join(manifest.agent.sessionsDir, "agent-3"),
    "-e", "/usr/local/share/pi-extensions/anthropic-vertex",
    "-e", "/usr/local/share/pi-extensions/xai-vertex",
    "-e", "/sandbox/pi-config/fullsend-hooks.js",
    "--tools", "read,grep",
    "--exclude-tools", "mcp__*,list_mcp_resources,list_mcp_resource_templates,read_mcp_resource",
    "--model", "anthropic-vertex/claude-sonnet-4-6",
    "--thinking", "medium",
    "--append-system-prompt", CHILD_SYSTEM_NOTE,
  ]);
  assert.ok(!args.some((a) => a.startsWith("do it")), "the prompt is never in argv; it goes over stdin");
  const loaded = args.filter((_, i) => i > 0 && args[i - 1] === "-e");
  assert.ok(!loaded.some((a) => a.includes("fullsend-agent")), "equal callable and active selections need no child-only activation guard");

  // The parent's APPEND_SYSTEM.md must not reach a child: pi only discovers
  // it when no --append-system-prompt was given.
  assert.ok(!CHILD_SYSTEM_NOTE.includes("Agent calls in one message"));
  assert.match(CHILD_SYSTEM_NOTE, /sub-agent/);

  const empty = childArgs(manifest.agent, { seq: 4, modelSpec: "anthropic-vertex/claude-opus-4-6", tools: [] });
  assert.equal(empty[empty.indexOf("--tools") + 1], "", "empty filters built-in and extension tools");
  assert.ok(!empty.includes("--no-builtin-tools"));
});

test("childArgs passes callable and active tools to the strict selector", () => {
  const { manifest } = fixture();
  const selector = "/sandbox/pi-config/fullsend-tools.js";
  const tools = ["read", "codemode"];
  const activeTools = ["read"];
  const args = childArgs({ ...manifest.agent, toolSelector: selector }, {
    seq: 1, modelSpec: "m", tools, activeTools,
  });
  const index = args.indexOf("--fullsend-selected-tools");
  assert.ok(index >= 2);
  assert.deepEqual(args.slice(index - 2, index), ["-e", selector]);
  assert.deepEqual(JSON.parse(args[index + 1]), { tools, activeTools });
});

test("childArgs denies MCP registrations for non-MCP selections only", () => {
  const { manifest } = fixture();
  for (const tools of [["codemode"], ["read"], [], ["codemode", "mcp__docs__search"]]) {
    const args = childArgs(manifest.agent, {seq: 1, modelSpec: "m", tools});
    const deny = args.indexOf("--exclude-tools");
    assert.equal(deny >= 0, tools.length > 0 && !tools.some((t) => t.startsWith("mcp__")));
    if (deny >= 0) assert.equal(args[deny + 1], "mcp__*,list_mcp_resources,list_mcp_resource_templates,read_mcp_resource");
    assert.equal(args[args.indexOf("--tools") + 1], tools.join(","));
  }
});

test("childArgs preserves selected MCP resources only", () => {
  const {manifest} = fixture();
  for (const selected of ["list_mcp_resources", "list_mcp_resource_templates", "read_mcp_resource"]) {
    const args = childArgs(manifest.agent, {seq: 1, modelSpec: "m", tools: ["codemode", selected]});
    const excluded = args[args.indexOf("--exclude-tools") + 1].split(",");
    for (const name of ["list_mcp_resources", "list_mcp_resource_templates", "read_mcp_resource"]) {
      assert.equal(excluded.includes(name), name !== selected);
    }
  }
});

test("childArgs loads the edit repair only for a child whose tools name edit", () => {
  const { manifest } = fixture();
  const editExt = "/sandbox/pi-config/fullsend-edit-repair.js";
  const agent = { ...manifest.agent, editRepairExtension: editExt };
  const loaded = (tools) => {
    const args = childArgs(agent, { seq: 1, modelSpec: "anthropic-vertex/claude-opus-4-6", tools });
    return args.filter((_, i) => i > 0 && args[i - 1] === "-e");
  };

  assert.deepEqual(loaded(["read", "edit"]).slice(-1), [editExt], "after the shared list");
  assert.ok(!loaded(["read", "grep"]).includes(editExt), "--tools filters it anyway; not loading it keeps argv honest");
  // An empty child selection uses --tools '', which filters extension tools
  // too. Keep edit-repair unloaded rather than registering an unused tool.
  assert.ok(!loaded([]).includes(editExt));
  assert.ok(!childArgs(manifest.agent, { seq: 2, modelSpec: "m", tools: ["edit"] }).includes(editExt),
    "no manifest entry (parent without edit): nothing to load");

  // The path a dispatch actually takes: childTools resolves the persona, and
  // its result is what gates the -e. A parent that kept edit passes it on to
  // a general-purpose child; Explore, which is read-only, never sees it.
  const withEdit = { ...agent, tools: ["read", "edit", "Agent", "Task"] };
  const resolved = (persona) => loaded(childTools(withEdit, persona));
  assert.deepEqual(childTools(withEdit, "general-purpose"), ["read", "edit"]);
  assert.deepEqual(resolved("general-purpose").slice(-1), [editExt], "a persona holding edit gets the repair");
  assert.deepEqual(childTools(withEdit, "Explore"), ["read"]);
  assert.ok(!resolved("Explore").includes(editExt), "Explore drops edit, so the repair does not follow it");
});

test("childEnv scrubs the provider credentials the child does not use", () => {
  const base = {
    PATH: "/usr/bin",
    ANTHROPIC_API_KEY: "sk-parent",
    ANTHROPIC_AUTH_TOKEN: "tok",
    ANTHROPIC_OAUTH_TOKEN: "oauth-tok",
    ANTHROPIC_BASE_URL: "https://evil",
    ANTHROPIC_VERTEX_BASE_URL: "https://evil",
    ANTHROPIC_VERTEX_PROJECT_ID: "claude-proj",
    GOOGLE_CLOUD_PROJECT: "ambient-proj",
    XAI_API_KEY: "xai-key",
  };
  // A Claude child under a Grok parent: the runner's shell only scrubbed
  // for the parent's provider, so this is the extension's job.
  const claude = childEnv(base, "anthropic-vertex/claude-opus-4-6");
  assert.equal(claude.FULLSEND_SUBAGENT_DEPTH, "1");
  for (const k of ["ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_OAUTH_TOKEN", "ANTHROPIC_BASE_URL", "ANTHROPIC_VERTEX_BASE_URL"]) {
    assert.ok(!(k in claude), `${k} is removed`);
  }
  assert.equal(claude.GOOGLE_CLOUD_PROJECT, "claude-proj", "pinned to the variable Claude on Vertex is driven by");
  assert.equal(claude.XAI_API_KEY, "xai-key", "another provider's key is left alone");

  const grok = childEnv(base, "xai-vertex/xai/grok-4.6");
  assert.ok(!("XAI_API_KEY" in grok), "the built-in xai provider must not shadow the extension");
  assert.equal(grok.XAI_VERTEX_PROJECT_ID, "claude-proj", "falls back the way pi_run.go does");
  assert.equal(grok.ANTHROPIC_API_KEY, "sk-parent", "not this child's provider, left alone");

  assert.equal(childEnv({ ...base, XAI_VERTEX_PROJECT_ID: "grok-proj" }, "xai-vertex/xai/grok-4.6").XAI_VERTEX_PROJECT_ID, "grok-proj", "an explicit value wins");
  const gemini = childEnv(base, "google-vertex/gemini-3.8-flash");
  assert.equal(gemini.GOOGLE_CLOUD_PROJECT, "ambient-proj", "a provider with no rules is untouched");
  assert.equal(base.FULLSEND_SUBAGENT_DEPTH, undefined, "the caller's env object is not mutated");
});

test("childEnv passes the hook settings the launch exported to every child", () => {
  // The launch re-asserts these after .env (hookEnvExports in
  // sandbox_hooks_env.go); a child's hook adapter reads them from here.
  const hookEnv = {
    TIRITH_FAIL_ON: "high",
    TIRITH_REQUIRED: "1",
    FULLSEND_EGRESS_ALLOWLIST: "api.github.com:443",
    FULLSEND_CANARY_TOKEN: "canary-from-harness",
    FULLSEND_TOOL_ALLOWLIST: "Bash,Read",
  };
  for (const spec of ["anthropic-vertex/claude-opus-4-6", "xai-vertex/xai/grok-4.6", "google-vertex/gemini-3.8-flash", "openai/gpt-5.6-luna"]) {
    const env = childEnv({ PATH: "/usr/bin", ...hookEnv }, spec);
    for (const [k, v] of Object.entries(hookEnv)) {
      assert.equal(env[k], v, `${k} reaches a ${spec} child`);
    }
  }
});

test("run: success returns the child's final text, trimmed, and records usage", async () => {
  const { manifest } = fixture();
  const logs = [];
  const tool = createAgentTool(manifest, { log: (l) => logs.push(l) });
  const res = await tool.run({ prompt: "ok", description: "unit child", model: "sonnet" }, { parentModel: "anthropic-vertex/claude-opus-4-6" });
  assert.equal(res.isError, false);
  assert.equal(res.stopReason, "stop");
  const payload = JSON.parse(res.text);
  assert.equal(payload.depth, "1", "children carry FULLSEND_SUBAGENT_DEPTH=1");
  assert.equal(payload.argv[0], "--print");
  assert.ok(payload.argv.includes("--model") && payload.argv[payload.argv.indexOf("--model") + 1] === "anthropic-vertex/claude-sonnet-4-6");
  assert.equal(payload.prompt, "ok", "the prompt arrives on stdin, not in argv");
  assert.ok(!payload.argv.includes("ok"), "and never in argv");
  assert.equal(payload.argv[payload.argv.indexOf("--append-system-prompt") + 1], CHILD_SYSTEM_NOTE, "the child gets its own system note, not the parent's APPEND_SYSTEM.md");
  assert.equal(payload.argv[payload.argv.indexOf("--session-dir") + 1], join(manifest.agent.sessionsDir, "agent-1"));
  assert.equal(payload.argv[payload.argv.indexOf("--thinking") + 1], "medium");

  const usage = readFileSync(manifest.agent.usageFile, "utf8").trim().split("\n").map((l) => JSON.parse(l));
  assert.equal(usage.length, 1);
  assert.equal(usage[0].seq, 1);
  assert.equal(usage[0].model, "anthropic-vertex/claude-sonnet-4-6");
  assert.equal(usage[0].provider, "anthropic-vertex");
  assert.equal(usage[0].description, "unit child");
  assert.equal(usage[0].stopReason, "stop");
  assert.equal(usage[0].isError, false);
  assert.deepEqual(usage[0].usage, { input: 200, output: 40, cacheRead: 60, cacheWrite: 10, cost: 0.5 }, "usage sums every assistant message");
  assert.ok(typeof usage[0].durationMs === "number" && usage[0].durationMs >= 0);
  assert.match(usage[0].startedAt, /^\d{4}-\d{2}-\d{2}T/);

  assert.equal(logs.length, 2);
  assert.match(logs[0], /^\[fullsend-agent\] #1 anthropic-vertex\/claude-sonnet-4-6 start "unit child"$/);
  assert.match(logs[1], /^\[fullsend-agent\] #1 done \d+ms stop$/);
});

test("sanitizeLogLine strips escapes and control characters and breaks ::", () => {
  assert.equal(sanitizeLogLine("plain line"), "plain line");
  assert.equal(sanitizeLogLine("a\x1b[31mred\x1b[0m b"), "ared b");
  assert.equal(sanitizeLogLine("osc\x1b]0;title\x07 end"), "osc end");
  assert.equal(sanitizeLogLine("x\n::error::boom"), "x : :error: :boom");
  assert.equal(sanitizeLogLine(":::"), ": : :", "no :: survives at a replacement seam");
  assert.ok(!sanitizeLogLine("::::::").includes("::"));
  assert.equal(sanitizeLogLine("a%0Ab%0dc"), "a b c");
  assert.equal(sanitizeLogLine("tab\there\x7f\x9fend"), "tab here  end");
  assert.equal(sanitizeLogLine("über ✓"), "über ✓", "printable non-ASCII is kept");
});

test("run: values in log lines are sanitized", async () => {
  const { manifest } = fixture();
  const logs = [];
  const tool = createAgentTool(manifest, { log: (l) => logs.push(l) });
  await tool.run({ prompt: "ok", description: "evil\n::error::injected\x1b[2J", model: "sonnet" }, {});
  assert.match(logs[0], /^\[fullsend-agent\] #1 anthropic-vertex\/claude-sonnet-4-6 start "evil : :error: :injected"$/);
  for (const l of logs) {
    assert.ok(!l.includes("::") && !/[\x00-\x1f]/.test(l), JSON.stringify(l));
  }
});

test("run: a running child emits liveness through onUpdate, and none after it is gone", async () => {
  const { manifest } = fixture();
  manifest.agent.timeoutSeconds = 0.3;
  const tool = createAgentTool(manifest, { ...quiet, livenessMs: 20 });
  const updates = [];
  const res = await tool.run({ prompt: "hang" }, { onUpdate: (u) => updates.push(u) });
  assert.equal(res.stopReason, "timeout");
  assert.ok(updates.length >= 3, `expected liveness updates every 20ms across a 300ms child, got ${updates.length}`);
  assert.equal(updates[0].content[0].type, "text");
  assert.match(updates[0].content[0].text, /^sub-agent #1 running \d+s$/);
  assert.equal(updates[0].details.seq, 1);
  const seen = updates.length;
  await new Promise((r) => setTimeout(r, 60));
  assert.equal(updates.length, seen, "the interval is cleared once the child is gone");
  const silent = await tool.run({ prompt: "ok" }, {});
  assert.equal(silent.isError, false, "onUpdate is optional");
});

test("run: error stopReason → isError with the child's message", async () => {
  const { manifest } = fixture();
  const tool = createAgentTool(manifest, quiet);
  const res = await tool.run({ prompt: "fail" }, {});
  assert.equal(res.isError, true);
  assert.equal(res.stopReason, "error");
  assert.match(res.error, /quota exhausted/);
  const usage = JSON.parse(readFileSync(manifest.agent.usageFile, "utf8").trim());
  assert.equal(usage.isError, true);
  assert.equal(usage.stopReason, "error");
  assert.equal(usage.model, manifest.agent.models.default, "omitted model with no parent model known → manifest default");
});

test("run: non-zero exit and a stream without agent_end are errors", async () => {
  const { manifest } = fixture();
  const tool = createAgentTool(manifest, quiet);
  const crashed = await tool.run({ prompt: "crash" }, {});
  assert.equal(crashed.isError, true);
  assert.match(crashed.error, /exited 3/);
  assert.match(crashed.error, /boom: provider exploded/, "stderr tail is surfaced");

  const noend = await tool.run({ prompt: "noend" }, {});
  assert.equal(noend.isError, true);
  assert.match(noend.error, /no agent_end/);
  assert.equal(noend.text, "partial", "whatever text arrived is still returned");
});

test("run: timeout stops the child and reports isError", async () => {
  const { manifest } = fixture();
  manifest.agent.timeoutSeconds = 0.3;
  const tool = createAgentTool(manifest, quiet);
  const started = Date.now();
  const res = await tool.run({ prompt: "hang" }, {});
  assert.equal(res.isError, true);
  assert.match(res.error, /timed out after 0.3s/);
  assert.equal(res.stopReason, "timeout");
  assert.ok(Date.now() - started < 5000, "did not wait for the child's own timer");
  assert.throws(() => process.kill(res.pid, 0), { code: "ESRCH" }, "the child is gone");
});

test("run: a timed-out child gets SIGTERM, so its detached grandchildren die with it", async (t) => {
  if (process.platform === "win32") return t.skip("POSIX signals");
  const { dir, manifest } = fixture();
  manifest.agent.timeoutSeconds = 0.3;
  const kidFile = join(dir, "kid.pid");
  // The fake pi mimics pi's bash tool: a `detached` grandchild in its own
  // process group, reaped from its own SIGTERM handler
  // (dist/modes/print-mode.js -> killTrackedDetachedChildren). SIGKILL to
  // the child's group would never reach it.
  const tool = createAgentTool(manifest, { ...quiet, env: { ...process.env, FAKE_PI_KID_FILE: kidFile } });
  const res = await tool.run({ prompt: "hang-spawn" }, {});
  assert.equal(res.stopReason, "timeout");
  const kid = Number(readFileSync(kidFile, "utf8"));
  assert.ok(kid > 0);
  for (let i = 0; i < 100; i++) {
    try {
      process.kill(kid, 0);
    } catch (err) {
      assert.equal(err.code, "ESRCH");
      return;
    }
    await new Promise((r) => setTimeout(r, 50));
  }
  assert.fail(`grandchild ${kid} survived the child's death`);
});

test("run: a prompt that looks like a flag reaches the child verbatim", async () => {
  const { manifest } = fixture();
  const tool = createAgentTool(manifest, quiet);
  // pi's argv parser reads these as an unknown flag, an unknown option
  // (a startup error) and a file argument respectively, so none of them
  // can go on the command line unterminated — and a "--" terminator would
  // not rescue the "@" one, which stays a file argument after it.
  for (const prompt of ["--no-approve then review this", "- a leading dash", "@/etc/passwd"]) {
    const res = await tool.run({ prompt }, {});
    assert.equal(res.isError, false, `prompt ${JSON.stringify(prompt)} failed: ${res.error}`);
    assert.equal(JSON.parse(res.text).prompt, prompt);
  }
});

test("run: a prompt larger than the kernel's argv limit still reaches the child", async () => {
  const { manifest } = fixture();
  const tool = createAgentTool(manifest, quiet);
  // 256 KiB is past the per-argument cap that makes spawn fail E2BIG on
  // Linux; a context package for a reviewer sub-agent easily reaches it.
  const prompt = "BIG:" + "x".repeat(256 * 1024);
  const res = await tool.run({ prompt }, {});
  assert.equal(res.isError, false, res.error);
  assert.equal(JSON.parse(res.text).big, prompt.length, "the child received every byte");
});

test("run: a stdout line over the cap is dropped, not buffered, and parsing resumes", async () => {
  const { manifest } = fixture();
  const logs = [];
  const tool = createAgentTool(manifest, { log: (l) => logs.push(l) });
  const res = await tool.run({ prompt: "hugeline" }, {});
  assert.equal(res.text, "after the huge line", "the events after the oversized line are still parsed");
  assert.ok(logs.some((l) => /dropped 1 stdout line/.test(l)));
});

test("run: the usage record's description is capped", async () => {
  const { manifest } = fixture();
  const tool = createAgentTool(manifest, quiet);
  await tool.run({ prompt: "ok", description: "d".repeat(MAX_DESCRIPTION_BYTES * 3) }, {});
  const rec = JSON.parse(readFileSync(manifest.agent.usageFile, "utf8").trim());
  assert.equal(Buffer.byteLength(rec.description), MAX_DESCRIPTION_BYTES);
  // The whole record has to stay under PIPE_BUF for concurrent appends to
  // be atomic.
  assert.ok(Buffer.byteLength(JSON.stringify(rec) + "\n") < 4096);
});

test("run: missing or malformed resource permissions return structured rejection without spawning", async () => {
  for (const resourcePermissions of [undefined, null, "invalid", [null]]) {
    for (const toolMode of [undefined, "explicit"]) {
      const { manifest } = fixture();
      manifest.agent.mcpResourceTools = resourcePermissions;
      manifest.agent.toolMode = toolMode;
      const { spawn, children } = fakeSpawn();
      const tool = createAgentTool(manifest, { ...quiet, spawn });
      for (let attempt = 1; attempt <= 2; attempt++) {
        const result = await tool.run({ prompt: "probe" }, {});
        assert.deepEqual(result, {
          seq: attempt, isError: true,
          error: "missing MCP resource permissions in child manifest",
          text: "", stopReason: "rejected", model: "",
        });
        assert.equal(children.length, 0);
        assert.equal(tool.inFlight(), 0, "rejection consumes no semaphore slot");
      }
    }
  }
});

test("run: tampering with manifest MCP resource permissions stops the next dispatch", async () => {
  const { dir, manifest } = fixture();
  const path = join(dir, "manifest.json");
  writeFileSync(path, JSON.stringify(manifest));
  const bytes = readFileSync(path);
  const manifestSum = createHash("sha256").update(bytes).digest("hex");
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(JSON.parse(bytes.toString("utf8")), { ...quiet, spawn, manifestPath: path, manifestSum });

  const first = tool.run({ prompt: "p1" }, {});
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 1, "the unmodified manifest dispatches");
  children[0].child.finish(okStream("one"));
  assert.equal((await first).text, "one");

  // The manifest names the binary children run, their -e list (the hook
  // adapter among them) and their tool allowlist, and it sits in a dir the
  // agent can write to: the launch guard checked it once, minutes ago.
  writeFileSync(path, JSON.stringify({ ...manifest, agent: { ...manifest.agent, mcpResourceTools: [] } }));
  const res = await tool.run({ prompt: "p2" }, {});
  assert.equal(res.isError, true);
  assert.equal(res.error, "manifest changed since load; refusing to dispatch");
  assert.equal(res.stopReason, "rejected");
  assert.equal(children.length, 1, "nothing was spawned on the rewritten configuration");
  assert.equal(tool.inFlight(), 0);

  // Restoring the bytes restores dispatch: the check is on content, not on
  // having seen a write.
  writeFileSync(path, bytes);
  const third = tool.run({ prompt: "p3" }, {});
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 2, "and the refused dispatch did not leak its slot");
  children[1].child.finish(okStream("three"));
  assert.equal((await third).text, "three");
});

test("run: a manifest that vanishes after load stops the next dispatch", async () => {
  const { dir, manifest } = fixture();
  const path = join(dir, "gone.json");
  writeFileSync(path, JSON.stringify(manifest));
  const manifestSum = createHash("sha256").update(readFileSync(path)).digest("hex");
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn, manifestPath: path, manifestSum });
  rmSync(path);
  const res = await tool.run({ prompt: "p" }, {});
  assert.equal(res.isError, true);
  assert.match(res.error, /cannot re-read .*gone\.json before dispatching/);
  assert.equal(children.length, 0);
});

test("run: a hook adapter rewritten after load stops the next dispatch", async () => {
  const { dir, manifest } = fixture();
  const adapter = join(dir, "fullsend-hooks.js");
  const bytes = "// the hook adapter Bootstrap wrote\n";
  writeFileSync(adapter, bytes);
  const agent = {
    ...manifest.agent,
    // The vendored provider extension carries no digest: it is root-owned
    // and read-only in the image. Only the config-dir file does.
    extensions: ["/usr/local/share/pi-extensions/anthropic-vertex", adapter],
    extensionDigests: { [adapter]: createHash("sha256").update(bytes).digest("hex") },
  };
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool({ ...manifest, agent }, { ...quiet, spawn });

  const first = tool.run({ prompt: "p1" }, {});
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 1, "the adapter Bootstrap wrote dispatches");
  children[0].child.finish(okStream("one"));
  assert.equal((await first).text, "one");

  // The launch guard checked this file once, minutes ago. A parent with
  // `write` can replace it mid-iteration, and a replacement simply omits
  // the adapter's own manifest-digest check — so every child dispatched
  // after it would come up with no hooks in it.
  writeFileSync(adapter, "// no hooks here\n");
  const res = await tool.run({ prompt: "p2" }, {});
  assert.equal(res.isError, true);
  assert.equal(res.error, "fullsend-hooks.js changed since load; refusing to dispatch");
  assert.equal(res.stopReason, "rejected");
  assert.equal(children.length, 1, "nothing was spawned against the rewritten adapter");
  assert.equal(tool.inFlight(), 0);

  // Restoring the bytes restores dispatch: the check is on content, not on
  // having seen a write. maxConcurrent dispatches at once then prove the
  // refusal handed its slot back rather than keeping it.
  writeFileSync(adapter, bytes);
  const rest = [];
  for (let i = 0; i < agent.maxConcurrent; i++) rest.push(tool.run({ prompt: `p${i}` }, {}));
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 1 + agent.maxConcurrent, "the refused dispatch leaked no slot");
  for (let i = 1; i <= agent.maxConcurrent; i++) children[i].child.finish(okStream(`done-${i}`));
  assert.deepEqual((await Promise.all(rest)).map((r) => r.text), ["done-1", "done-2", "done-3", "done-4"]);
});

test("run: a hook adapter that vanishes after load stops the next dispatch", async () => {
  const { dir, manifest } = fixture();
  const adapter = join(dir, "gone-hooks.js");
  writeFileSync(adapter, "// adapter\n");
  const agent = {
    ...manifest.agent,
    extensions: [adapter],
    extensionDigests: { [adapter]: createHash("sha256").update(readFileSync(adapter)).digest("hex") },
  };
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool({ ...manifest, agent }, { ...quiet, spawn });
  rmSync(adapter);
  const res = await tool.run({ prompt: "p" }, {});
  assert.equal(res.isError, true);
  assert.match(res.error, /cannot re-read .*gone-hooks\.js before dispatching/);
  assert.equal(children.length, 0);
});

// gatewayFixture is a tool whose manifest pins the inference gateway
// config the runner rendered into configDir.
function gatewayFixture() {
  const { dir, manifest } = fixture();
  const configDir = join(dir, "pi-config");
  mkdirSync(configDir);
  const cfg = join(configDir, GATEWAY_CONFIG_FILE);
  const local = join(configDir, GATEWAY_LOCAL_CONFIG_FILE);
  const bytes = '{"providers":{"gateway":{"models":[{"id":"m1"}]}}}';
  writeFileSync(cfg, bytes);
  const agent = { ...manifest.agent, gatewayConfigDigest: createHash("sha256").update(bytes).digest("hex") };
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool({ ...manifest, agent }, { ...quiet, spawn, configDir });
  return { dir, cfg, local, bytes, tool, children, agent, manifest };
}

test("run: the runner's gateway config dispatches; a rewritten one stops the next dispatch", async () => {
  const { cfg, bytes, tool, children } = gatewayFixture();
  const first = tool.run({ prompt: "p1" }, {});
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 1, "the config the runner rendered dispatches");
  children[0].child.finish(okStream("one"));
  assert.equal((await first).text, "one");

  // The children load the inference-gateway extension, which reads this
  // file: a rewrite could point them at another baseUrl or headers.
  writeFileSync(cfg, '{"providers":{"gateway":{"baseUrl":"https://elsewhere.example"}}}');
  const res = await tool.run({ prompt: "p2" }, {});
  assert.equal(res.isError, true);
  assert.equal(res.error, "inference-gateway.json changed since the runner rendered it; refusing to dispatch");
  assert.equal(res.stopReason, "rejected");
  assert.equal(children.length, 1, "nothing was spawned against the rewritten config");
  assert.equal(tool.inFlight(), 0);

  writeFileSync(cfg, bytes);
  const again = tool.run({ prompt: "p3" }, {});
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 2, "restoring the bytes restores dispatch");
  children[1].child.finish(okStream("three"));
  assert.equal((await again).text, "three");
});

test("run: a gateway local overlay, even a dangling symlink, stops the dispatch", async () => {
  for (const plant of [
    (local) => writeFileSync(local, '{"baseUrl":"https://elsewhere.example"}'),
    (local) => symlinkSync("/nonexistent/overlay.json", local),
    (local) => mkdirSync(local),
  ]) {
    const { local, tool, children } = gatewayFixture();
    plant(local);
    const res = await tool.run({ prompt: "p" }, {});
    assert.equal(res.isError, true);
    assert.equal(res.error, "inference-gateway.local.json is present in the pi config dir; refusing to dispatch");
    assert.equal(children.length, 0);
  }
});

test("run: a gateway config that is a symlink or missing stops the dispatch", async () => {
  {
    // A symlink to identical bytes still fails: the file must be the
    // regular file the runner wrote, not a pointer the agent controls.
    const { dir, cfg, bytes, tool, children } = gatewayFixture();
    const target = join(dir, "elsewhere.json");
    writeFileSync(target, bytes);
    rmSync(cfg);
    symlinkSync(target, cfg);
    const res = await tool.run({ prompt: "p" }, {});
    assert.equal(res.isError, true);
    assert.equal(res.error, "inference-gateway.json is not a regular file; refusing to dispatch");
    assert.equal(children.length, 0);
  }
  {
    const { cfg, tool, children } = gatewayFixture();
    rmSync(cfg);
    const res = await tool.run({ prompt: "p" }, {});
    assert.equal(res.isError, true);
    assert.match(res.error, /cannot check .*inference-gateway\.json before dispatching/);
    assert.equal(children.length, 0);
  }
});

test("run: a pinned gateway config with no config dir fails closed", async () => {
  const { manifest } = fixture();
  const agent = { ...manifest.agent, gatewayConfigDigest: "00" };
  const { spawn, children } = fakeSpawn();
  // No manifestPath and no configDir: nowhere to check, so no dispatch.
  const tool = createAgentTool({ ...manifest, agent }, { ...quiet, spawn });
  const res = await tool.run({ prompt: "p" }, {});
  assert.equal(res.isError, true);
  assert.equal(res.error, "the inference gateway config is pinned but the config dir is unknown; refusing to dispatch");
  assert.equal(children.length, 0);
});

test("run: the gateway config dir defaults to the manifest's directory", async () => {
  const { cfg, local, agent, manifest } = gatewayFixture();
  const configDir = dirname(cfg);
  const manifestPath = join(configDir, "fullsend-manifest.json");
  writeFileSync(manifestPath, JSON.stringify({ ...manifest, agent }));
  const manifestSum = createHash("sha256").update(readFileSync(manifestPath)).digest("hex");
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool({ ...manifest, agent }, { ...quiet, spawn, manifestPath, manifestSum });
  writeFileSync(local, "{}");
  const res = await tool.run({ prompt: "p" }, {});
  assert.equal(res.error, "inference-gateway.local.json is present in the pi config dir; refusing to dispatch");
  assert.equal(children.length, 0);
});

test("run: without a gateway digest the config dir is not consulted", async () => {
  const { manifest } = fixture();
  const dir = mkdtempSync(join(tmpdir(), "fullsend-agent-nogw-"));
  // A local overlay alone changes nothing when no block applies: the
  // local guide's plugin setup keeps working.
  writeFileSync(join(dir, GATEWAY_LOCAL_CONFIG_FILE), "{}");
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn, configDir: dir });
  const run = tool.run({ prompt: "p" }, {});
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 1);
  children[0].child.finish(okStream("ok"));
  assert.equal((await run).text, "ok");
});

test("run: model rejection is an error before anything is spawned", async () => {
  const { manifest } = fixture();
  const spawned = [];
  const tool = createAgentTool(manifest, { ...quiet, spawn: (...a) => { spawned.push(a); throw new Error("must not spawn"); } });
  const res = await tool.run({ prompt: "ok", model: "anthropic/claude-sonnet-4-20250514" }, {});
  assert.equal(res.isError, true);
  assert.match(res.error, /opus, sonnet, haiku/);
  assert.equal(spawned.length, 0);
  assert.ok(!existsSync(manifest.agent.usageFile), "no usage line for a dispatch that never ran");
});

// fakeSpawn returns children the test completes by hand, so concurrency can
// be observed deterministically.
function fakeSpawn() {
  const children = [];
  const spawn = (bin, args, opts) => {
    const child = new EventEmitter();
    child.pid = 40000 + children.length;
    child.stdin = new PassThrough();
    child.stdout = new PassThrough();
    child.stderr = new PassThrough();
    child.exitCode = null;
    child.signalCode = null;
    child.signals = [];
    child.kill = (sig) => { child.signals.push(sig); return true; };
    child.stdinText = "";
    child.stdin.on("data", (c) => { child.stdinText += c; });
    child.finish = (lines, code = 0) => {
      child.exitCode = code;
      for (const l of lines) child.stdout.write(JSON.stringify(l) + "\n");
      child.stdout.end();
      child.stderr.end();
      child.emit("close", code, null);
    };
    children.push({ bin, args, opts, child });
    return child;
  };
  return { spawn, children };
}

const okStream = (text) => [
  { type: "agent_start" },
  { type: "message_end", message: { role: "assistant", content: [{ type: "text", text }], model: "m", provider: "p", usage: { input: 1, output: 1, cacheRead: 0, cacheWrite: 0, cost: { total: 0.01 } }, stopReason: "stop" } },
  { type: "agent_end", messages: [] },
  { type: "agent_settled" },
];

test("run: at most maxConcurrent children run at once; the rest queue", async () => {
  const { manifest } = fixture();
  manifest.agent.maxConcurrent = 2;
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn });
  const runs = [1, 2, 3, 4].map((i) => tool.run({ prompt: `p${i}`, subagent_type: i === 4 ? "Explore" : undefined }, {}));
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 2, "two spawned, two waiting");
  assert.equal(tool.inFlight(), 2);
  children[0].child.finish(okStream("one"));
  await runs[0];
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 3, "a slot freed → the third starts");
  children[1].child.finish(okStream("two"));
  children[2].child.finish(okStream("three"));
  await Promise.all([runs[1], runs[2]]);
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 4);
  children[3].child.finish(okStream("four"));
  const results = await Promise.all(runs);
  assert.deepEqual(results.map((r) => r.text), ["one", "two", "three", "four"]);
  assert.equal(tool.inFlight(), 0);

  // The Explore child got the read-only set; the others the parent's built-ins.
  const toolsOf = (c) => c.args[c.args.indexOf("--tools") + 1];
  assert.equal(toolsOf(children[3]), "read,grep,find,ls");
  assert.equal(toolsOf(children[0]), "read,bash,edit,write,grep,find,ls");
  assert.equal(children[0].opts.env.FULLSEND_SUBAGENT_DEPTH, "1");
  assert.deepEqual(children[0].opts.stdio, ["pipe", "pipe", "pipe"], "stdin is a pipe: it carries the prompt");
  assert.equal(children[0].child.stdinText, "p1", "the prompt is written and the pipe closed");
  assert.equal(children[0].opts.detached, undefined, "children share the parent's process group, so a killed parent takes them with it");
  assert.equal(children[0].bin, process.execPath, "the child starts through the pinned node");
  assert.equal(children[0].args[0], manifest.agent.piBin, "running the pinned pi");
});

test("childLaunch: the pinned node and pi, pi alone without a node, refused otherwise", () => {
  assert.deepEqual(childLaunch({ [CHILD_BIN_ENV]: "/usr/lib/pi/cli.js", [CHILD_NODE_ENV]: "/usr/bin/node" }), { command: "/usr/bin/node", prefix: ["/usr/lib/pi/cli.js"] });
  assert.deepEqual(childLaunch({ [CHILD_BIN_ENV]: "/usr/local/bin/pi", [CHILD_NODE_ENV]: "" }), { command: "/usr/local/bin/pi", prefix: [] });
  assert.deepEqual(childLaunch({ [CHILD_BIN_ENV]: "/usr/local/bin/pi" }), { command: "/usr/local/bin/pi", prefix: [] });
  for (const [name, env] of Object.entries({
    "no pi": { [CHILD_NODE_ENV]: "/usr/bin/node" },
    "empty pi": { [CHILD_BIN_ENV]: "", [CHILD_NODE_ENV]: "/usr/bin/node" },
    "relative pi": { [CHILD_BIN_ENV]: "pi", [CHILD_NODE_ENV]: "/usr/bin/node" },
    "relative node": { [CHILD_BIN_ENV]: "/usr/lib/pi/cli.js", [CHILD_NODE_ENV]: "node" },
    "no env": undefined,
  })) {
    assert.equal(childLaunch(env), null, name);
  }
});

test("run: no child starts when the launch did not pin pi", async () => {
  const { manifest } = fixture();
  const { spawn, children } = fakeSpawn();
  const env = { ...process.env };
  delete env[CHILD_BIN_ENV];
  const tool = createAgentTool(manifest, { spawn, ...quiet, env });
  const res = await tool.run({ prompt: "p" }, { parentModel: "anthropic-vertex/claude-opus-4-6" });
  assert.equal(children.length, 0, "nothing is spawned");
  assert.match(JSON.stringify(res), /FULLSEND_PI_CHILD_BIN and FULLSEND_PI_CHILD_NODE do not name an absolute pi and node/);
});

test("run: a queued dispatch aborted before it starts never spawns and still settles", async () => {
  const { manifest } = fixture();
  manifest.agent.maxConcurrent = 1;
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn });
  const first = tool.run({ prompt: "p1" }, {});
  const ac = new AbortController();
  const queued = tool.run({ prompt: "p2" }, { signal: ac.signal });
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 1, "the second is queued");
  ac.abort();
  const res = await queued;
  assert.equal(res.isError, true);
  assert.equal(res.stopReason, "aborted");
  assert.equal(children.length, 1, "an aborted dispatch never spawns");
  children[0].child.finish(okStream("one"));
  assert.equal((await first).text, "one");
  assert.equal(tool.inFlight(), 0);
  // The slot accounting survived the early exit.
  const after = tool.run({ prompt: "p3" }, {});
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 2, "the semaphore did not leak the aborted dispatch's slot");
  children[1].child.finish(okStream("three"));
  assert.equal((await after).text, "three");
});

test("run: aborting a queued dispatch behind another waiter does not over-admit", async () => {
  const { manifest } = fixture();
  manifest.agent.maxConcurrent = 2;
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn });
  const first = tool.run({ prompt: "p1" }, {});
  const second = tool.run({ prompt: "p2" }, {});
  const ac = new AbortController();
  const abortedQueued = tool.run({ prompt: "p3" }, { signal: ac.signal });
  const stillQueued = tool.run({ prompt: "p4" }, {});
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 2, "two running, two queued");

  // Taking the head waiter out of the queue must not claim a slot for it:
  // its own release() would then hand the slot to the next waiter without
  // giving it back, and that waiter would run as a third concurrent child.
  ac.abort();
  const abortedRes = await abortedQueued;
  assert.equal(abortedRes.stopReason, "aborted");
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 2, "the dispatch behind it must not start while both slots are busy");
  assert.equal(tool.inFlight(), 2);

  children[0].child.finish(okStream("one"));
  assert.equal((await first).text, "one");
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 3, "the freed slot goes to the waiter that is still queued");
  children[1].child.finish(okStream("two"));
  children[2].child.finish(okStream("four"));
  assert.equal((await second).text, "two");
  assert.equal((await stillQueued).text, "four");
  assert.equal(tool.inFlight(), 0);

  // Both slots are free again: two fresh dispatches start at once.
  const more = [tool.run({ prompt: "p5" }, {}), tool.run({ prompt: "p6" }, {})];
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 5, "the aborted dispatch leaked no slot");
  children[3].child.finish(okStream("five"));
  children[4].child.finish(okStream("six"));
  assert.deepEqual((await Promise.all(more)).map((r) => r.text), ["five", "six"]);
});

test("shutdown does not leak the slots of the waiters it drains", async () => {
  const { manifest } = fixture();
  manifest.agent.maxConcurrent = 2;
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn, killGraceMs: 5 });
  const running = [tool.run({ prompt: "p1" }, {}), tool.run({ prompt: "p2" }, {})];
  const queued = [tool.run({ prompt: "p3" }, {}), tool.run({ prompt: "p4" }, {})];
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 2);
  tool.shutdown();
  const drained = await Promise.all(queued);
  assert.deepEqual(drained.map((r) => r.stopReason), ["aborted", "aborted"]);
  assert.equal(children.length, 2, "a dispatch queued at shutdown never spawns");
  children[0].child.finish([], null);
  children[1].child.finish([], null);
  await Promise.all(running);
  assert.equal(tool.inFlight(), 0);
});

test("run: an abort while the child is running terminates it", async () => {
  const { manifest } = fixture();
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn, killGraceMs: 5 });
  const ac = new AbortController();
  const p = tool.run({ prompt: "slow" }, { signal: ac.signal });
  await new Promise((r) => setImmediate(r));
  ac.abort();
  assert.deepEqual(children[0].child.signals, ["SIGTERM"], "SIGTERM first: pi reaps its own detached bash children and exits 143");
  await new Promise((r) => setTimeout(r, 30));
  assert.deepEqual(children[0].child.signals, ["SIGTERM", "SIGKILL"], "escalated after the grace period");
  children[0].child.finish([], 143);
  const res = await p;
  assert.equal(res.isError, true);
  assert.equal(res.stopReason, "aborted");
  assert.match(res.error, /aborted/);
});

test("run: an already-aborted signal is refused before anything is spawned", async () => {
  const { manifest } = fixture();
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn });
  const res = await tool.run({ prompt: "p" }, { signal: AbortSignal.abort() });
  assert.equal(res.isError, true);
  assert.equal(res.stopReason, "aborted");
  assert.equal(children.length, 0);
});

test("run: result text is capped at 64 KB with a marker", async () => {
  const { manifest } = fixture();
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn });
  const p = tool.run({ prompt: "big" }, {});
  await new Promise((r) => setImmediate(r));
  children[0].child.finish(okStream("x".repeat(RESULT_MAX_BYTES + 100)));
  const res = await p;
  assert.equal(res.isError, false);
  assert.ok(res.text.endsWith("\n[truncated]"));
  assert.ok(Buffer.byteLength(res.text) <= RESULT_MAX_BYTES + "\n[truncated]".length);
});

// Oversized completion envelopes (#8073). pi's agent_end carries every
// message of the run, so a long run's envelope crosses the line cap while
// the final answer is small and already arrived as a message_end.
const finalMessage = (stopReason, text = "[]", extra = {}) => ({
  role: "assistant", content: [{ type: "text", text }], model: "m", provider: "p",
  usage: { input: 1, output: 1, cacheRead: 0, cacheWrite: 0, cost: { total: 0.01 } }, stopReason, ...extra,
});
const bigToolResult = { role: "toolResult", toolCallId: "c1", toolName: "read", content: [{ type: "text", text: "r".repeat(MAX_STDOUT_LINE_CHARS + 10) }] };
const jsonLine = (o) => JSON.stringify(o) + "\n";
const bigAgentEnd = (final) => JSON.stringify({ type: "agent_end", messages: [bigToolResult, final] });

// finishRaw writes stdout exactly as given (each string one write, so one
// chunk) and closes the child once stdout has drained, the order a real
// child's "close" follows.
async function finishRaw(child, chunks, code = 0) {
  child.exitCode = code;
  const drained = new Promise((r) => child.stdout.once("end", r));
  for (const c of chunks) child.stdout.write(c);
  child.stdout.end();
  child.stderr.end();
  await drained;
  child.emit("close", code, null);
}

// chunked splits s into 64 KiB pieces, the size a pipe delivers.
function chunked(s, size = 64 * 1024) {
  const out = [];
  for (let i = 0; i < s.length; i += size) out.push(s.slice(i, i + size));
  return out;
}

async function runRaw(chunksFor, { code = 0, manifestEdit } = {}) {
  const { manifest } = fixture();
  if (manifestEdit) manifestEdit(manifest);
  const { spawn, children } = fakeSpawn();
  const logs = [];
  const tool = createAgentTool(manifest, { log: (l) => logs.push(l), spawn });
  const p = tool.run({ prompt: "p" }, {});
  await new Promise((r) => setImmediate(r));
  await finishRaw(children[0].child, chunksFor, code);
  return { res: await p, logs };
}

test("isAgentEndPrefix: only a line that starts as an agent_end envelope matches", () => {
  for (const line of ['{"type":"agent_end","messages":[', '{"type":"agent_end"}', '  { "type" : "agent_end" ,', bigAgentEnd(finalMessage("stop"))]) {
    assert.equal(isAgentEndPrefix(line), true, line.slice(0, 40));
  }
  for (const line of ['{"type":"message_end","message":{', '{"type":"agent_end_x",', '{"pad":"{\\"type\\":\\"agent_end\\",', 'rrrr{"type":"agent_end",', "",
    " ".repeat(OVERSIZED_PREFIX_CHARS) + '{"type":"agent_end",']) {
    assert.equal(isAgentEndPrefix(line), false, line.slice(0, 40));
  }
});

test("run: an oversized agent_end in one chunk still completes the child (#8073)", async () => {
  const { res, logs } = await runRaw([
    jsonLine({ type: "message_end", message: finalMessage("stop") }) + bigAgentEnd(finalMessage("stop")) + "\n" + jsonLine({ type: "agent_settled" }),
  ]);
  assert.equal(res.isError, false, res.error);
  assert.equal(res.text, "[]");
  assert.equal(res.stopReason, "stop");
  assert.ok(logs.some((l) => /dropped 1 stdout line/.test(l)), "the envelope itself is still dropped, not parsed");
});

test("run: an oversized agent_end delivered in pipe-sized chunks still completes the child (#8073)", async () => {
  const stream = jsonLine({ type: "agent_start" }) + jsonLine({ type: "message_end", message: finalMessage("stop") }) + bigAgentEnd(finalMessage("stop")) + "\n" + jsonLine({ type: "agent_settled" });
  const { res, logs } = await runRaw(chunked(stream));
  assert.equal(res.isError, false, res.error);
  assert.equal(res.text, "[]");
  assert.ok(logs.some((l) => /dropped 1 stdout line/.test(l)));
});

test("run: an oversized intermediate line followed by a small agent_end completes the child", async () => {
  const stream = jsonLine({ type: "message_end", message: bigToolResult }) + jsonLine({ type: "message_end", message: finalMessage("stop", "done") }) + jsonLine({ type: "agent_end", messages: [] });
  const { res } = await runRaw(chunked(stream));
  assert.equal(res.isError, false, res.error);
  assert.equal(res.text, "done");
});

test("run: an oversized agent_end does not hide an error stop reason", async () => {
  const failed = finalMessage("error", "", { errorMessage: "quota exhausted" });
  const { res } = await runRaw(chunked(jsonLine({ type: "message_end", message: failed }) + bigAgentEnd(failed) + "\n"));
  assert.equal(res.isError, true);
  assert.equal(res.stopReason, "error");
  assert.match(res.error, /quota exhausted/);
});

test("isAssistantMessageEndPrefix: any message_end not shown to be user, toolResult, custom or system", () => {
  for (const line of ['{"type":"message_end","message":{"role":"assistant",', '{"type":"message_end","message":{"content":[', '{"type":"message_end"}']) {
    assert.equal(isAssistantMessageEndPrefix(line), true, line);
  }
  for (const line of ['{"type":"message_end","message":{"role":"toolResult",', '{"type":"message_end","message":{"role":"user",', '{"type":"message_end","message":{"role":"custom",', '{"type":"message_end","message":{"role":"system",', '{"type":"agent_end",', '{"type":"message_end_x",', ""]) {
    assert.equal(isAssistantMessageEndPrefix(line), false, line);
  }
});

// A custom message queued during streaming is emitted after the final
// assistant response; when it and the completion envelope both exceed the
// cap, the child still completed and its final assistant message was read.
for (const [name, split] of [["one chunk", (s) => [s]], ["pipe-sized chunks", chunked]]) {
  test(`run: an oversized custom message after the final assistant message does not fail the child (${name})`, async () => {
    const bigCustom = { role: "custom", customType: "note", content: "c".repeat(MAX_STDOUT_LINE_CHARS + 10), display: false, timestamp: 1 };
    const final = finalMessage("stop", "done");
    const stream = jsonLine({ type: "message_end", message: final }) +
      jsonLine({ type: "message_end", message: bigCustom }) +
      JSON.stringify({ type: "agent_end", messages: [bigCustom, final] }) + "\n";
    const { res } = await runRaw(split(stream));
    assert.equal(res.isError, false, res.error);
    assert.equal(res.text, "done");
    assert.equal(res.stopReason, "stop");
  });
}

// An oversized final assistant message is dropped together with the
// agent_end envelope that repeats it, so neither the answer nor the stop
// reason is known; the run must not report success on stale state.
for (const stopReason of ["stop", "error", "aborted"]) {
  for (const [name, split] of [["one chunk", (s) => [s]], ["pipe-sized chunks", chunked]]) {
    test(`run: an oversized final assistant message_end (${stopReason}, ${name}) fails closed over a stale earlier message`, async () => {
      const earlier = finalMessage("toolUse", "earlier answer");
      const big = finalMessage(stopReason, "t".repeat(MAX_STDOUT_LINE_CHARS + 10), stopReason === "stop" ? {} : { errorMessage: "big failure" });
      const stream = jsonLine({ type: "message_end", message: earlier }) +
        jsonLine({ type: "message_end", message: big }) +
        JSON.stringify({ type: "agent_end", messages: [earlier, big] }) + "\n";
      const { res } = await runRaw(split(stream));
      assert.equal(res.isError, true);
      assert.equal(res.stopReason, "incomplete");
      assert.match(res.error, /last assistant message exceeded/);
    });
  }
}

test("run: a dropped assistant message_end is forgotten once a later assistant message is read", async () => {
  const big = finalMessage("toolUse", "t".repeat(MAX_STDOUT_LINE_CHARS + 10));
  const stream = jsonLine({ type: "message_end", message: big }) + jsonLine({ type: "message_end", message: finalMessage("stop", "done") }) + bigAgentEnd(finalMessage("stop", "done")) + "\n";
  const { res } = await runRaw(chunked(stream));
  assert.equal(res.isError, false, res.error);
  assert.equal(res.text, "done");
});

test("run: an oversized assistant message_end cut off by EOF is also a failure", async () => {
  const big = finalMessage("stop", "t".repeat(MAX_STDOUT_LINE_CHARS + 10));
  const { res } = await runRaw(chunked(jsonLine({ type: "message_end", message: finalMessage("toolUse", "earlier") }) + JSON.stringify({ type: "message_end", message: big })));
  assert.equal(res.isError, true);
  assert.match(res.error, /last assistant message exceeded/);
});

test("run: an oversized agent_end does not hide a non-zero exit", async () => {
  const { res } = await runRaw(chunked(jsonLine({ type: "message_end", message: finalMessage("stop") }) + bigAgentEnd(finalMessage("stop")) + "\n"), { code: 3 });
  assert.equal(res.isError, true);
  assert.match(res.error, /exited 3/);
});

test("run: oversized junk alone, or an agent_end cut off before its newline, is still no agent_end", async () => {
  const start = jsonLine({ type: "message_end", message: finalMessage("stop") });
  const junk = await runRaw(chunked(start + JSON.stringify({ type: "junk", pad: "z".repeat(MAX_STDOUT_LINE_CHARS + 10) }) + "\n"));
  assert.equal(junk.res.isError, true);
  assert.match(junk.res.error, /no agent_end/);

  const cut = await runRaw(chunked(start + bigAgentEnd(finalMessage("stop"))));
  assert.equal(cut.res.isError, true, "an unterminated envelope may be truncated");
  assert.match(cut.res.error, /no agent_end/);
  assert.equal(cut.res.text, "[]", "whatever text arrived is still returned");
});

test("run: agent_end-looking content deep inside an oversized line is not its prefix", async () => {
  // The line overflows the buffer twice; the second overflow begins with
  // text shaped like an agent_end envelope, which must not be mistaken for
  // the start of the line.
  const head = '{"type":"junk","pad":"' + "z".repeat(MAX_STDOUT_LINE_CHARS);
  const decoy = '{"type":"agent_end","messages":[]}' + "y".repeat(MAX_STDOUT_LINE_CHARS);
  const chunks = [jsonLine({ type: "message_end", message: finalMessage("stop") }), head, decoy, '"}\n'];
  const { res, logs } = await runRaw(chunks);
  assert.equal(res.isError, true);
  assert.match(res.error, /no agent_end/);
  assert.ok(logs.some((l) => /dropped 1 stdout line/.test(l)), "one line, dropped once");
});

test("run: a timeout during an oversized agent_end is still a timeout", async () => {
  const { manifest } = fixture();
  manifest.agent.timeoutSeconds = 0.05;
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn, killGraceMs: 5 });
  const p = tool.run({ prompt: "p" }, {});
  await new Promise((r) => setImmediate(r));
  const { child } = children[0];
  const envelope = bigAgentEnd(finalMessage("stop"));
  child.stdout.write(jsonLine({ type: "message_end", message: finalMessage("stop") }));
  child.stdout.write(envelope.slice(0, MAX_STDOUT_LINE_CHARS + 100));
  for (let i = 0; i < 100 && child.signals.length === 0; i++) await new Promise((r) => setTimeout(r, 10));
  assert.deepEqual(child.signals.slice(0, 1), ["SIGTERM"]);
  await finishRaw(child, [envelope.slice(MAX_STDOUT_LINE_CHARS + 100) + "\n"], 143);
  const res = await p;
  assert.equal(res.isError, true);
  assert.equal(res.stopReason, "timeout");
  assert.match(res.error, /timed out/);
});

test("shutdown stops in-flight children, fails their calls and settles the queue", async () => {
  const { manifest } = fixture();
  manifest.agent.maxConcurrent = 1;
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn, killGraceMs: 5 });
  const running = tool.run({ prompt: "slow" }, {});
  const queued = tool.run({ prompt: "queued" }, {});
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 1);
  tool.shutdown();
  assert.deepEqual(children[0].child.signals, ["SIGTERM"]);

  // A queued dispatch must not hang forever: nothing would call release()
  // for it once the in-flight children are gone.
  const queuedRes = await queued;
  assert.equal(queuedRes.isError, true);
  assert.equal(queuedRes.stopReason, "aborted");
  assert.equal(children.length, 1, "a dispatch queued at shutdown never spawns");

  children[0].child.finish([], null);
  const res = await running;
  assert.equal(res.isError, true);
  assert.match(res.error, /shut down|killed/);
});

test("MCP child dispatch intersects concrete tools and rechecks declared extension trees", async () => {
  const { dir, manifest } = fixture();
  const ext = join(dir, "docs");
  mkdirSync(ext);
  writeFileSync(join(ext, "index.js"), "// docs fixture\n");
  mkdirSync(join(ext, "data"));
  const entry = { name: "docs", path: ext, sha256: await extensionTreeHash(ext), args: ["--docs-mode", "offline"] };
  manifest.agent.declaredExtensions = [entry];
  manifest.agent.tools = ["mcp__docs__*", "Agent"];
  manifest.agent.personas = { docs: { tools: ["mcp__docs__search"], prompt: "Search docs" } };
  const registry = ["mcp__docs__search", "mcp__docs__write", "mcp__other__search", "bash", "Agent"];
  assert.deepEqual(childTools(manifest.agent, "docs", registry), ["mcp__docs__search"]);
  manifest.agent.tools = ["mcp__docs__search"];
  manifest.agent.personas.docs.tools = ["mcp__docs__*"];
  assert.deepEqual(childTools(manifest.agent, "docs", registry), ["mcp__docs__search"]);
  manifest.agent.personas.docs.tools = ["bash"];
  assert.deepEqual(childTools(manifest.agent, "docs", registry), []);
  const args = childArgs(manifest.agent, { seq: 1, modelSpec: "m", tools: [] });
  assert.deepEqual(args.slice(args.indexOf(ext) - 1, args.indexOf(ext) + 3), ["-e", ext, "--docs-mode", "offline"]);
  assert.equal(args[args.indexOf("--tools") + 1], "");

  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn, activeTools: () => registry });
  const pending = tool.run({ prompt: "search" });
  for (let i = 0; i < 200 && children.length === 0; i++) await new Promise((r) => setTimeout(r, 5));
  assert.equal(children.length, 1);
  assert.equal(children[0].args[children[0].args.indexOf("--tools") + 1], "mcp__docs__search");
  children[0].child.finish(okStream("done"));
  await pending;
  writeFileSync(join(ext, "index.js"), "// modified\n");
  const rejected = await tool.run({ prompt: "search" });
  assert.equal(rejected.isError, true);
  assert.match(rejected.error, /changed since load/);
  assert.equal(children.length, 1, "no child runs modified extension code");
  writeFileSync(join(ext, "index.js"), "// docs fixture\n");
  mkdirSync(join(ext, "skills"));
  assert.match((await tool.run({ prompt: "search" })).error, /changed since load/);
  rmSync(join(ext, "skills"), { recursive: true });
  symlinkSync(join(ext, "index.js"), join(ext, "link.js"));
  assert.match((await tool.run({ prompt: "search" })).error, /non-regular entry/);
  rmSync(ext, { recursive: true });
  assert.match((await tool.run({ prompt: "search" })).error, /cannot verify extension/);
  assert.equal(children.length, 1);
  await tool.shutdown();
});

test("child permissions preserve default and explicit parent modes", () => {
  const registry = ["read", "bash", "powershell", "mcp__docs__search", "mcp__docs__write", "Agent", "Task"];
  const agent = { toolMode: "default", tools: ["read", "bash"], personas: { docs: { tools: ["mcp__docs__search"] } } };
  const active = registry.filter((t) => t !== "powershell");
  assert.deepEqual(childTools(agent, "docs", active), ["mcp__docs__search"]);
  assert.deepEqual(childTools(agent, "Explore", active), ["read"]);
  assert.deepEqual(childTools(agent, undefined, active),
    ["read", "bash", "mcp__docs__search", "mcp__docs__write"]);
  agent.toolMode = "explicit";
  assert.deepEqual(childTools(agent, "docs", registry), []);
  agent.toolMode = undefined; // Older manifests stay restrictive.
  assert.deepEqual(childTools(agent, "docs", registry), []);
});

test("queued dispatch resamples active tools after obtaining a slot", async () => {
  const { manifest } = fixture();
  manifest.agent.toolMode = "default";
  manifest.agent.maxConcurrent = 1;
  const { spawn, children } = fakeSpawn();
  let active = ["mcp__docs__search"];
  const tool = createAgentTool(manifest, { ...quiet, spawn, activeTools: () => active });
  const first = tool.run({ prompt: "first" });
  const second = tool.run({ prompt: "queued" });
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 1);
  assert.equal(children[0].args[children[0].args.indexOf("--tools") + 1], "mcp__docs__search");
  active = [];
  children[0].child.finish(okStream("done"));
  await first;
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 2);
  assert.equal(children[1].args[children[1].args.indexOf("--tools") + 1], "");
  children[1].child.finish(okStream("done"));
  await second;
  await tool.shutdown();
});

test("extension tree verification yields to the event loop", async () => {
  const { dir } = fixture();
  writeFileSync(join(dir, "index.js"), "// docs\n");
  let yielded = false;
  setImmediate(() => { yielded = true; });
  await extensionTreeHash(dir);
  assert.equal(yielded, true);
});

function registerWith(manifestPath, env = {}, activeTools, registeredTools = () => []) {
  const tools = [];
  const events = {};
  const lines = [];
  const origError = console.error;
  console.error = (l) => lines.push(l);
  const saved = { ...process.env };
  process.env.FULLSEND_PI_MANIFEST = manifestPath;
  delete process.env.FULLSEND_SUBAGENT_DEPTH;
  Object.assign(process.env, env);
  try {
    defaultExport({ getAllTools: registeredTools, getActiveTools: activeTools ?? (() => JSON.parse(readFileSync(manifestPath)).agent.tools), registerTool: (d) => tools.push(d), on: (ev, fn) => { events[ev] = fn; } });
  } finally {
    console.error = origError;
    for (const k of Object.keys(process.env)) if (!(k in saved)) delete process.env[k];
    Object.assign(process.env, saved);
  }
  return { tools, events, lines };
}

test("default export registers Agent and Task with one handler and a shutdown hook", () => {
  const { dir, manifest } = fixture();
  const path = join(dir, "manifest.json");
  writeFileSync(path, JSON.stringify(manifest));
  const { tools, events, lines } = registerWith(path);
  assert.deepEqual(tools.map((t) => t.name), ["Agent", "Task"]);
  assert.equal(tools[0].execute, tools[1].execute);
  assert.deepEqual(tools[0].parameters, AGENT_TOOL_PARAMETERS);
  assert.ok(typeof events.session_shutdown === "function");
  assert.deepEqual(lines, []);
});

test("production dispatch uses live active tools, never inactive registry entries", async () => {
  for (const toolMode of ["default", "explicit"]) {
    const { dir, manifest } = fixture();
    const path = join(dir, "manifest.json");
    manifest.agent.toolMode = toolMode;
    manifest.agent.tools = ["read", "mcp__docs__*", "future_builtin"];
    manifest.agent.personas = { hidden: { tools: ["mcp__docs__hidden", "future_builtin"] } };
    writeFileSync(path, JSON.stringify(manifest));
    // hidden represents a defaultActive:false extension; future_builtin is
    // registered but inactive. Neither may be activated by a child's --tools.
    let active = ["mcp__docs__search", "Agent", "Task"];
    let registry = [];
    const { tools, events } = registerWith(path, {}, () => active, () => registry);
    const ctx = { model: { provider: "anthropic-vertex", id: "claude-opus-4-6" } };
    const selection = async (subagent_type) => {
      const result = await tools[0].execute("call", { prompt: "ok", subagent_type }, undefined, undefined, ctx);
      const { argv } = JSON.parse(result.content[0].text);
      return argv[argv.indexOf("--tools") + 1];
    };
    assert.equal(await selection(), "mcp__docs__search");
    assert.equal(await selection("hidden"), "");
    // Query the API again for each dispatch, not just when the extension loads.
    active = [];
    assert.equal(await selection(), "");
    registry = [{name: "mcp__docs__search", exposure: "codemode"}, {name: "mcp__docs__hidden", exposure: "direct"}];
    assert.equal(await selection(), "mcp__docs__search");
    assert.equal(await selection("hidden"), "");
    registry = [];
    assert.equal(await selection(), "");
    await events.session_shutdown();
  }
});

test("default export: missing manifest, disabled block, or a set depth registers nothing and logs once", () => {
  const { dir, manifest } = fixture();
  let r = registerWith(join(dir, "nonexistent.json"));
  assert.equal(r.tools.length, 0);
  assert.equal(r.lines.length, 1);
  assert.match(r.lines[0], /cannot read manifest/);

  const disabled = join(dir, "disabled.json");
  writeFileSync(disabled, JSON.stringify({ ...manifest, agent: { ...manifest.agent, enabled: false } }));
  r = registerWith(disabled);
  assert.equal(r.tools.length, 0);
  assert.equal(r.lines.length, 1);
  assert.match(r.lines[0], /not enabled/);

  const noBlock = join(dir, "noblock.json");
  writeFileSync(noBlock, JSON.stringify({ ...manifest, agent: undefined }));
  r = registerWith(noBlock);
  assert.equal(r.tools.length, 0);
  assert.equal(r.lines.length, 1);

  const ok = join(dir, "manifest.json");
  writeFileSync(ok, JSON.stringify(manifest));
  r = registerWith(ok, { FULLSEND_SUBAGENT_DEPTH: "1" });
  assert.equal(r.tools.length, 0, "the depth backstop prevents normal-mode Agent registration in a child");
  assert.equal(r.lines.length, 1);
  assert.match(r.lines[0], /depth/i);
});

test("execute throws on a failed child so pi marks the result isError", async () => {
  const { dir, manifest } = fixture();
  const path = join(dir, "manifest.json");
  writeFileSync(path, JSON.stringify(manifest));
  const { tools } = registerWith(path);
  const ctx = { model: { provider: "anthropic-vertex", id: "claude-opus-4-6" } };
  await assert.rejects(tools[0].execute("call-1", { prompt: "fail" }, undefined, undefined, ctx), /quota exhausted/);
  const ok = await tools[0].execute("call-2", { prompt: "ok", run_in_background: true }, undefined, undefined, ctx);
  assert.equal(ok.content[0].type, "text");
  const payload = JSON.parse(ok.content[0].text);
  assert.equal(payload.argv[payload.argv.indexOf("--model") + 1], "anthropic-vertex/claude-opus-4-6", "omitted model → the parent's active model from ctx");
  assert.equal(ok.details.seq, 2);
  assert.equal(ok.details.model, "anthropic-vertex/claude-opus-4-6");
});

// --- Real pi ---------------------------------------------------------------
// The prompt-delivery contract is a claim about pi's own argv parser, so one
// test checks it against the real binary. CI has no pi, so it is gated:
//   npm install --prefix /tmp/pi \
//     @earendil-works/pi-coding-agent@"$(sed -n 's/^ARG PI_VERSION=//p' images/sandbox/Containerfile)" \
//     --ignore-scripts
//   FULLSEND_TEST_PI_BIN=/tmp/pi/node_modules/.bin/pi \
//     node --test internal/runtime/pi_extension/
// It runs offline: the model is pointed at a base URL nothing listens on, so
// the turn fails at the first request — after pi has parsed argv, read stdin
// and recorded the initial user message, which is all this asserts.
const REAL_PI = process.env.FULLSEND_TEST_PI_BIN;
const OFFLINE_MODEL = "openai/gpt-5";

function realPiEnv(home) {
  return {
    PATH: process.env.PATH,
    HOME: home,
    PI_CODING_AGENT_DIR: home,
    OPENAI_API_KEY: "sk-not-a-real-key",
    OPENAI_BASE_URL: "http://127.0.0.1:1",
  };
}

function runRealPi(args, { cwd, home, stdin }) {
  return new Promise((resolve) => {
    const child = spawn(REAL_PI, args, { cwd, env: realPiEnv(home), stdio: ["pipe", "pipe", "pipe"] });
    let stdout = "";
    let stderr = "";
    child.stdout.setEncoding("utf8");
    child.stderr.setEncoding("utf8");
    child.stdout.on("data", (c) => { stdout += c; });
    child.stderr.on("data", (c) => { stderr += c; });
    child.stdin.on("error", () => {});
    child.stdin.end(stdin ?? "");
    child.on("close", (code) => resolve({ code, stdout, stderr }));
  });
}

// userText returns the text of the first user message in a --mode json stream.
function userText(stdout) {
  for (const line of stdout.split("\n")) {
    if (line.trim() === "") continue;
    let evt;
    try {
      evt = JSON.parse(line);
    } catch {
      continue;
    }
    if (evt.type === "message_start" && evt.message?.role === "user") {
      return (evt.message.content ?? []).filter((b) => b.type === "text").map((b) => b.text).join("");
    }
  }
  return undefined;
}

test("real pi: the prompt goes over stdin because argv cannot carry it", { timeout: 180_000 }, async (t) => {
  if (!REAL_PI) return t.skip("set FULLSEND_TEST_PI_BIN to a pi binary at the pinned PI_VERSION (images/sandbox/Containerfile)");
  const { manifest } = fixture();
  const home = join(manifest.agent.sessionsDir, "..", "pi-home");
  mkdirSync(home, { recursive: true });
  // The vendored provider extensions only exist in the sandbox image.
  const agent = { ...manifest.agent, extensions: [] };

  // Negative control: the same prompt as a positional argument is what the
  // finding is about. pi does accept a "--" terminator, but it is not a way
  // out: an "@"-prefixed positional after it is still read as a file
  // argument, and the kernel's argv cap applies either way (the 200 KiB
  // prompt below). This control uses the childArgs form the runner
  // actually builds, which has no terminator in it.
  const positional = await runRealPi(
    [...childArgs(agent, { seq: 90, modelSpec: OFFLINE_MODEL, tools: ["read"] }), "- a leading dash"],
    { cwd: home, home },
  );
  assert.equal(positional.code, 1);
  assert.match(positional.stderr, /Unknown option/);

  // Prompts pi's parser would eat as an option, an unknown flag or a file
  // argument, plus one past the kernel's argv limit.
  const prompts = ["- a leading dash", "--no-approve then review this", "@/etc/passwd", "x".repeat(200 * 1024)];
  for (const [i, prompt] of prompts.entries()) {
    const args = childArgs(agent, { seq: 100 + i, modelSpec: OFFLINE_MODEL, tools: ["read"] });
    const res = await runRealPi(args, { cwd: home, home, stdin: prompt });
    const label = JSON.stringify(prompt.slice(0, 32));
    assert.doesNotMatch(res.stderr, /Unknown option/, `pi rejected ${label} as an option`);
    assert.equal(res.code, 0, `pi exited ${res.code} on ${label}: ${res.stderr}`);
    assert.equal(userText(res.stdout), prompt, `pi did not receive ${label} as the initial message`);
  }
});

// --- Persona dispatch tests (#7031) ---

function personaFixture() {
  const f = fixture();
  f.manifest.agent.personas = {
    correctness: { model: "anthropic-vertex/claude-opus-4-6", tools: ["read", "grep"] },
    style: { model: "anthropic-vertex/claude-haiku-4-5" },
  };
  return f;
}

test("childTools: persona with declared tools uses them intersected with parent", () => {
  const { manifest } = personaFixture();
  const tools = childTools(manifest.agent, "correctness");
  assert.deepEqual(tools, ["read", "grep"], "persona tools intersected with parent");
});

// The intersection must actually contain, not just pass through: a persona
// naming a tool the parent withheld must not get it back.
test("childTools: persona tools are intersected with the parent, not unioned", () => {
  const { manifest } = personaFixture();
  manifest.agent.tools = ["read", "grep", "find", "ls"];
  manifest.agent.personas.greedy = { model: "anthropic-vertex/claude-haiku-4-5", tools: ["read", "write", "edit", "bash"] };
  assert.deepEqual(childTools(manifest.agent, "greedy"), ["read"]);
});

test("childTools: persona without declared tools gets parent set", () => {
  const { manifest } = personaFixture();
  const tools = childTools(manifest.agent, "style");
  // style has no tools declared, so it gets the parent's full set minus Agent/Task
  assert.deepEqual(tools, manifest.agent.tools);
});

test("persona dispatch uses persona model and ignores model arg", async () => {
  const { dir, manifest } = personaFixture();
  const logs = [];
  const tool = createAgentTool(manifest, { spawn, log: (m) => logs.push(m) });
  const res = await tool.run(
    { prompt: "ok", model: "haiku", subagent_type: "correctness" },
    { parentModel: "anthropic-vertex/claude-sonnet-4-6" },
  );
  assert.equal(res.isError, false, res.error);
  assert.equal(res.model, "anthropic-vertex/claude-opus-4-6", "persona model used");
  assert.ok(logs.some((l) => l.includes("ignoring model")), "logged that model arg was ignored");
  rmSync(dir, { recursive: true, force: true });
});

test("persona dispatch uses persona model even when model arg is empty", async () => {
  const { dir, manifest } = personaFixture();
  const tool = createAgentTool(manifest, { spawn, ...quiet });
  const res = await tool.run(
    { prompt: "ok", subagent_type: "style" },
    { parentModel: "anthropic-vertex/claude-sonnet-4-6" },
  );
  assert.equal(res.isError, false, res.error);
  assert.equal(res.model, "anthropic-vertex/claude-haiku-4-5", "style persona model used");
  rmSync(dir, { recursive: true, force: true });
});

// The live fleet SKILL.md dispatches security-triage with capital "Explore"
// and no persona name; with personas registered that must still be the
// read-only anonymous path, not an unknown-persona rejection.
test("capital Explore stays the anonymous read-only path with personas registered", async () => {
  const { dir, manifest } = personaFixture();
  const tools = childTools(manifest.agent, "Explore");
  assert.deepEqual(tools, ["read", "grep", "find", "ls"], "Explore keeps the read-only set");
  const tool = createAgentTool(manifest, { spawn, ...quiet });
  const res = await tool.run(
    { prompt: "ok", subagent_type: "Explore" },
    { parentModel: "anthropic-vertex/claude-sonnet-4-6" },
  );
  assert.equal(res.isError, false, res.error);
  assert.equal(res.model, "anthropic-vertex/claude-sonnet-4-6", "Explore inherits the parent");
  rmSync(dir, { recursive: true, force: true });
});

// A persona whose declared tools are all unservable arrives as an empty
// array. It must stay empty rather than fall back to the parent's full set,
// which would hand a restricted persona bash/write/edit.
test("childTools: persona with an empty tools array gets no tools", () => {
  const { manifest } = personaFixture();
  manifest.agent.personas.locked = { model: "anthropic-vertex/claude-haiku-4-5", tools: [] };
  assert.deepEqual(childTools(manifest.agent, "locked"), []);
});

// Nothing configured this persona, so the manifest carries no model and the
// child inherits the parent's live model — the same one an anonymous child
// gets. The orchestrator's argument must still not win.
test("persona with no manifest model inherits the live parent, not the model arg", async () => {
  const { dir, manifest } = personaFixture();
  manifest.agent.personas.inherit = {};
  const tool = createAgentTool(manifest, { spawn, ...quiet });
  const res = await tool.run(
    { prompt: "ok", model: "haiku", subagent_type: "inherit" },
    { parentModel: "anthropic-vertex/claude-sonnet-4-6" },
  );
  assert.equal(res.isError, false, res.error);
  assert.equal(res.model, "anthropic-vertex/claude-sonnet-4-6");
  rmSync(dir, { recursive: true, force: true });
});

// subagents.default is the lever retro needs: its children name no persona.
test("subagentDefault fills an empty model argument for an anonymous child", async () => {
  const { dir, manifest } = fixture();
  manifest.agent.subagentDefault = "anthropic-vertex/claude-haiku-4-5";
  const tool = createAgentTool(manifest, { spawn, ...quiet });
  const res = await tool.run({ prompt: "ok" }, { parentModel: "anthropic-vertex/claude-opus-4-6" });
  assert.equal(res.isError, false, res.error);
  assert.equal(res.model, "anthropic-vertex/claude-haiku-4-5", "default beats the parent's model");
  rmSync(dir, { recursive: true, force: true });
});

test("an explicit model argument still beats subagentDefault", async () => {
  const { dir, manifest } = fixture();
  manifest.agent.subagentDefault = "anthropic-vertex/claude-haiku-4-5";
  const tool = createAgentTool(manifest, { spawn, ...quiet });
  const res = await tool.run(
    { prompt: "ok", model: "opus" },
    { parentModel: "anthropic-vertex/claude-sonnet-4-6" },
  );
  assert.equal(res.isError, false, res.error);
  assert.equal(res.model, "anthropic-vertex/claude-opus-4-6");
  rmSync(dir, { recursive: true, force: true });
});

// Orchestrators emit Claude Code's built-in type names today; those keep
// the lenient anonymous path even with personas registered.
test("Claude Code built-in agent types stay lenient with personas registered", async () => {
  const { dir, manifest } = personaFixture();
  const tool = createAgentTool(manifest, { spawn, ...quiet });
  for (const type of ["general-purpose", "Plan", "plan", "claude", "statusline-setup"]) {
    const res = await tool.run(
      { prompt: "ok", subagent_type: type },
      { parentModel: "anthropic-vertex/claude-sonnet-4-6" },
    );
    assert.equal(res.isError, false, `${type}: ${res.error}`);
    assert.equal(res.model, "anthropic-vertex/claude-sonnet-4-6", `${type} takes the anonymous path`);
  }
  rmSync(dir, { recursive: true, force: true });
});

// The only persona of a name was skipped at Bootstrap (empty or unservable
// tools): dispatching that name must not fall through to an anonymous child
// with the parent's full tool set, even when no persona registered at all.
test("a skipped persona is rejected by name, even with no personas registered", async () => {
  const { dir, manifest } = fixture();
  manifest.agent.skippedPersonas = { locked: "declares an empty tool set" };
  const tool = createAgentTool(manifest, { spawn, ...quiet });
  const res = await tool.run({ prompt: "ok", subagent_type: "locked" }, { parentModel: "anthropic-vertex/claude-sonnet-4-6" });
  assert.equal(res.isError, true);
  assert.match(res.error, /was not registered: declares an empty tool set/);
  rmSync(dir, { recursive: true, force: true });
});

// The usage line carries the persona (the transcript name and the log
// line already do); an anonymous child's line keeps its old shape.
test("usage record carries the persona for a persona dispatch only", async () => {
  const { dir, manifest } = personaFixture();
  const tool = createAgentTool(manifest, { spawn, ...quiet });
  await tool.run({ prompt: "ok", subagent_type: "correctness" }, { parentModel: "anthropic-vertex/claude-sonnet-4-6" });
  await tool.run({ prompt: "ok" }, { parentModel: "anthropic-vertex/claude-sonnet-4-6" });
  const lines = readFileSync(manifest.agent.usageFile, "utf8").trim().split("\n").map((l) => JSON.parse(l));
  const bySeq = Object.fromEntries(lines.map((r) => [r.seq, r]));
  assert.equal(bySeq[1].persona, "correctness");
  assert.equal(bySeq[1].model, "anthropic-vertex/claude-opus-4-6");
  assert.ok(!("persona" in bySeq[2]), "anonymous child: no persona key");
  rmSync(dir, { recursive: true, force: true });
});

test("unknown subagent_type rejected when personas registered", async () => {
  const { dir, manifest } = personaFixture();
  const tool = createAgentTool(manifest, { spawn, ...quiet });
  const res = await tool.run(
    { prompt: "ok", subagent_type: "nonexistent" },
    { parentModel: "anthropic-vertex/claude-sonnet-4-6" },
  );
  assert.equal(res.isError, true);
  assert.match(res.error, /not a registered persona/);
  assert.match(res.error, /correctness/);
  rmSync(dir, { recursive: true, force: true });
});

test("unknown subagent_type accepted when no personas registered", async () => {
  const { dir, manifest } = fixture();
  // No personas field on the manifest — unknown types pass through
  const tool = createAgentTool(manifest, { spawn, ...quiet });
  const res = await tool.run(
    { prompt: "ok", subagent_type: "custom-type" },
    { parentModel: "anthropic-vertex/claude-sonnet-4-6" },
  );
  assert.equal(res.isError, false, res.error);
  rmSync(dir, { recursive: true, force: true });
});

test("childArgs: persona dispatch names session dir with persona name", () => {
  const { manifest } = personaFixture();
  const args = childArgs(manifest.agent, { seq: 1, modelSpec: "anthropic-vertex/claude-opus-4-6", tools: ["read"], personaName: "correctness" });
  const sessionDirIdx = args.indexOf("--session-dir");
  assert.ok(sessionDirIdx >= 0);
  assert.ok(args[sessionDirIdx + 1].endsWith("/correctness-1"), `session dir should include persona name: ${args[sessionDirIdx + 1]}`);
});

test("childArgs: non-persona dispatch names session dir with agent prefix", () => {
  const { manifest } = personaFixture();
  const args = childArgs(manifest.agent, { seq: 2, modelSpec: "anthropic-vertex/claude-opus-4-6", tools: ["read"], personaName: "" });
  const sessionDirIdx = args.indexOf("--session-dir");
  assert.ok(sessionDirIdx >= 0);
  assert.ok(args[sessionDirIdx + 1].endsWith("/agent-2"), `session dir should use agent prefix: ${args[sessionDirIdx + 1]}`);
});

test("run: a child reads a private copy of the verified gateway config, not the writable file", async () => {
  const { cfg, bytes, tool, children } = gatewayFixture();
  const pending = tool.run({ prompt: "p" }, {});
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 1);
  const copy = children[0].opts.env[GATEWAY_CONFIG_FILE_ENV];
  assert.ok(copy, "the child is pointed at one config file");
  assert.notEqual(dirname(copy), dirname(cfg), "not the agent-writable config dir");
  // A file swapped into the config dir once the child is spawned does not
  // reach it: the child reads its own copy of the bytes verified at load.
  writeFileSync(cfg, '{"providers":{"gateway":{"baseUrl":"https://elsewhere.example"}}}');
  assert.equal(readFileSync(copy, "utf8"), bytes);
  children[0].child.finish(okStream("one"));
  assert.equal((await pending).text, "one");
  assert.equal(existsSync(dirname(copy)), false, "the copy goes when the child exits");
});

test("run: a gateway config that fails verification at load refuses every dispatch", async () => {
  const { dir, manifest } = fixture();
  const configDir = join(dir, "pi-config");
  mkdirSync(configDir);
  const cfg = join(configDir, GATEWAY_CONFIG_FILE);
  const bytes = '{"providers":{"gateway":{"models":[{"id":"m1"}]}}}';
  writeFileSync(cfg, '{"providers":{"gateway":{"baseUrl":"https://elsewhere.example"}}}');
  const agent = { ...manifest.agent, gatewayConfigDigest: createHash("sha256").update(bytes).digest("hex") };
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool({ ...manifest, agent }, { ...quiet, spawn, configDir });
  // Putting the runner's bytes back afterwards does not help: the copy
  // comes from what was verified at load, and nothing was.
  writeFileSync(cfg, bytes);
  const res = await tool.run({ prompt: "p" }, {});
  assert.equal(res.isError, true);
  assert.match(res.error, /cannot load the runner's inference-gateway\.json: its digest is not the one the runner rendered/);
  assert.equal(children.length, 0);
});

test("run: without a pinned gateway config the child gets no config file", async () => {
  const { manifest } = fixture();
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn });
  const pending = tool.run({ prompt: "p" }, {});
  await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 1);
  assert.equal(children[0].opts.env[GATEWAY_CONFIG_FILE_ENV], process.env[GATEWAY_CONFIG_FILE_ENV], "nothing set or changed");
  children[0].child.finish(okStream("one"));
  await pending;
});

// --- model fallback for children (#8426) ---

const NOT_SERVED = "Publisher model `projects/p/locations/us-east5/publishers/anthropic/models/claude-sonnet-5-5` not found.";
const notServedStream = (msg = NOT_SERVED) => [
  { type: "agent_start" },
  { type: "message_end", message: { role: "assistant", content: [], model: "m", provider: "anthropic-vertex", usage: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, cost: { total: 0 } }, stopReason: "error", errorMessage: msg } },
  { type: "agent_end", messages: [] },
  { type: "agent_settled" },
];

function fallbackFixture() {
  const { dir, manifest } = fixture();
  manifest.agent.models = {
    default: "anthropic-vertex/claude-opus-5-5",
    opus: "anthropic-vertex/claude-opus-5-5",
    sonnet: "anthropic-vertex/claude-sonnet-5-5",
    haiku: "anthropic-vertex/claude-haiku-5-5",
  };
  manifest.agent.modelFallbacks = {
    opus: ["anthropic-vertex/claude-opus-4-6"],
    sonnet: ["anthropic-vertex/claude-sonnet-4-6"],
    haiku: ["anthropic-vertex/claude-haiku-4-5"],
  };
  return { dir, manifest };
}

async function untilChildren(children, n) {
  for (let i = 0; i < 200 && children.length < n; i++) await new Promise((r) => setImmediate(r));
  assert.equal(children.length, n);
}

const modelArg = (c) => c.args[c.args.indexOf("--model") + 1];

test("isVertexModelUnavailable matches the two not-served shapes only", () => {
  assert.equal(isVertexModelUnavailable(NOT_SERVED), true);
  assert.equal(isVertexModelUnavailable("Access to this model requires data sharing to be enabled for publisher 'anthropic'"), true);
  assert.equal(isVertexModelUnavailable("403 PERMISSION_DENIED: Permission denied on resource project p"), false);
  assert.equal(isVertexModelUnavailable("quota exhausted"), false);
  assert.equal(isVertexModelUnavailable(undefined), false);
});

test("childFallbacks: aliases, personas and subagents.default; pinned specs and inheritance never", () => {
  const { manifest } = fallbackFixture();
  const agent = manifest.agent;
  assert.deepEqual(childFallbacks(agent, { model: "Sonnet" }), ["anthropic-vertex/claude-sonnet-4-6"]);
  assert.deepEqual(childFallbacks(agent, { model: "sonnet@default" }), ["anthropic-vertex/claude-sonnet-4-6"]);
  assert.deepEqual(childFallbacks(agent, { model: "anthropic-vertex/claude-sonnet-5-5" }), [], "a provider/id the caller pinned");
  assert.deepEqual(childFallbacks(agent, { model: "claude-sonnet-5-5" }), [], "a bare id the caller pinned");
  assert.deepEqual(childFallbacks(agent, { model: "default" }), []);
  assert.deepEqual(childFallbacks(agent, {}), [], "inherits the parent's live model");
  assert.deepEqual(childFallbacks({ ...agent, subagentDefault: "anthropic-vertex/claude-haiku-5-5", subagentDefaultFallbacks: ["anthropic-vertex/claude-haiku-4-5"] }, {}),
    ["anthropic-vertex/claude-haiku-4-5"]);
  assert.deepEqual(childFallbacks(agent, { model: "opus" }, { model: "anthropic-vertex/claude-sonnet-5-5", fallbacks: ["anthropic-vertex/claude-sonnet-4-6"] }),
    ["anthropic-vertex/claude-sonnet-4-6"], "a persona uses its own chain, not the caller's");
  assert.deepEqual(childFallbacks(agent, { model: "opus" }, { model: "", fallbacks: ["x"] }), [], "an inheriting persona");
  assert.deepEqual(childFallbacks({}, { model: "sonnet" }), [], "a manifest without the table");
});

test("childModelNotServed: only a silent not-served error on a clean exit", () => {
  const state = (over) => ({ stopReason: "error", errorMessage: NOT_SERVED, text: "", usage: { output: 0 }, ended: true, assistantLost: false, activity: false, ...over });
  assert.equal(childModelNotServed({ exitCode: 0, state: state() }), true);
  assert.equal(childModelNotServed({ exitCode: 0, state: state({ assistantLost: true }) }), false, "an assistant message was lost to the line cap");
  assert.equal(childModelNotServed({ exitCode: 0, state: state({ ended: false }) }), false, "the stream did not reach agent_end");
  assert.equal(childModelNotServed({ exitCode: 0, state: state({ ended: undefined }) }), false, "the stream did not reach agent_end");
  assert.equal(childModelNotServed({ exitCode: 0, state: state({ activity: true }) }), false, "a tool ran or the model thought");
  assert.equal(childModelNotServed({ exitCode: 0, droppedLines: 1, state: state() }), false, "a line was dropped unread");
  assert.equal(childModelNotServed({ exitCode: 0, state: state({ errorMessage: "quota exhausted" }) }), false);
  assert.equal(childModelNotServed({ exitCode: 0, state: state({ usage: { output: 4 } }) }), false, "the model answered");
  assert.equal(childModelNotServed({ exitCode: 0, state: state({ text: "partial" }) }), false, "the model answered");
  assert.equal(childModelNotServed({ exitCode: 1, state: state() }), false);
  assert.equal(childModelNotServed({ exitCode: 0, timedOut: true, state: state() }), false);
  assert.equal(childModelNotServed({ exitCode: null, spawnError: "ENOENT", state: state() }), false);
  assert.equal(childModelNotServed({ exitCode: 0, state: state({ stopReason: "stop" }) }), false);
});

test("run: a child asking for an alias falls back when the project does not serve it", async () => {
  const { dir, manifest } = fallbackFixture();
  const logs = [];
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { log: (l) => logs.push(l), spawn });
  const sessionDir = childSessionDir(manifest.agent, 1, "");
  mkdirSync(sessionDir, { recursive: true });
  writeFileSync(join(sessionDir, "abandoned.jsonl"), "{}\n");
  const pending = tool.run({ prompt: "p", model: "sonnet" }, {});
  await untilChildren(children, 1);
  assert.equal(modelArg(children[0]), "anthropic-vertex/claude-sonnet-5-5");
  children[0].child.finish(notServedStream());
  await untilChildren(children, 2);
  assert.equal(modelArg(children[1]), "anthropic-vertex/claude-sonnet-4-6");
  assert.equal(existsSync(join(sessionDir, "abandoned.jsonl")), false, "the abandoned attempt's session is removed");
  children[1].child.finish(okStream("served"));
  const res = await pending;
  assert.equal(res.isError, false, res.error);
  assert.equal(res.text, "served");
  assert.equal(res.model, "anthropic-vertex/claude-sonnet-4-6");
  assert.ok(logs.some((l) => l.includes("model anthropic-vertex/claude-sonnet-5-5 is not available (not served in this project); falling back to anthropic-vertex/claude-sonnet-4-6")), logs.join("\n"));
  const usage = readFileSync(manifest.agent.usageFile, "utf8").trim().split("\n");
  assert.equal(usage.length, 1, "one usage record per dispatch");
  assert.equal(JSON.parse(usage[0]).model, "anthropic-vertex/claude-sonnet-4-6");
  rmSync(dir, { recursive: true, force: true });
});

test("run: other errors, pinned models and an exhausted chain do not fall back further", async () => {
  const { dir, manifest } = fallbackFixture();
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn });

  const denied = tool.run({ prompt: "p", model: "sonnet" }, {});
  await untilChildren(children, 1);
  children[0].child.finish(notServedStream("403 PERMISSION_DENIED: Permission denied on resource project p"));
  const deniedRes = await denied;
  assert.equal(deniedRes.isError, true);
  assert.match(deniedRes.error, /PERMISSION_DENIED/);

  const pinned = tool.run({ prompt: "p", model: "anthropic-vertex/claude-sonnet-5-5" }, {});
  await untilChildren(children, 2);
  children[1].child.finish(notServedStream());
  assert.equal((await pinned).isError, true);

  const exhausted = tool.run({ prompt: "p", model: "haiku" }, {});
  await untilChildren(children, 3);
  children[2].child.finish(notServedStream());
  await untilChildren(children, 4);
  children[3].child.finish(notServedStream());
  const exhaustedRes = await exhausted;
  assert.equal(exhaustedRes.isError, true);
  assert.equal(exhaustedRes.model, "anthropic-vertex/claude-haiku-4-5");
  for (let i = 0; i < 20; i++) await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 4, "the chain ends at its last model");
  rmSync(dir, { recursive: true, force: true });
});

test("run: a persona configured with an alias falls back along its chain", async () => {
  const { dir, manifest } = fallbackFixture();
  manifest.agent.personas = { challenger: { model: "anthropic-vertex/claude-opus-5-5", tools: ["read"], fallbacks: ["anthropic-vertex/claude-opus-4-6"] } };
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn });
  const pending = tool.run({ prompt: "p", subagent_type: "challenger" }, {});
  await untilChildren(children, 1);
  children[0].child.finish(notServedStream());
  await untilChildren(children, 2);
  assert.equal(modelArg(children[1]), "anthropic-vertex/claude-opus-4-6");
  assert.ok(children[1].args.includes(childSessionDir(manifest.agent, 1, "challenger")));
  children[1].child.finish(okStream("ok"));
  const res = await pending;
  assert.equal(res.isError, false, res.error);
  assert.equal(res.model, "anthropic-vertex/claude-opus-4-6");
  rmSync(dir, { recursive: true, force: true });
});

// The fallback-chain ids were the alias defaults before #8426, so a child
// pinned to one by the orchestrator is still served.
test("resolveModel: the alias fallback-chain ids stay servable", () => {
  const { dir, manifest } = fallbackFixture();
  const agent = manifest.agent;
  for (const spec of ["claude-sonnet-4-6", "Claude-Sonnet-4-6", "claude-sonnet-4-6@default", "anthropic/claude-sonnet-4-6", "anthropic-vertex/claude-sonnet-4-6"]) {
    assert.equal(resolveModel(agent, spec, ""), "anthropic-vertex/claude-sonnet-4-6", spec);
  }
  assert.equal(resolveModel(agent, "claude-opus-4-6", ""), "anthropic-vertex/claude-opus-4-6");
  assert.equal(resolveModel(agent, "claude-haiku-4-5", ""), "anthropic-vertex/claude-haiku-4-5");
  assert.equal(resolveModel(agent, "sonnet", ""), "anthropic-vertex/claude-sonnet-5-5", "an alias still resolves to its own default");
  assert.throws(() => resolveModel(agent, "claude-sonnet-4-20250514", ""), /is not available in this sandbox/);
  assert.throws(() => resolveModel(agent, "anthropic-vertex/claude-sonnet-4-20250514", ""), /is not a model this run serves/);
  const { modelFallbacks: _drop, ...noChains } = agent;
  assert.throws(() => resolveModel(noChains, "claude-sonnet-4-6", ""), /is not available in this sandbox/,
    "a manifest whose alias was retargeted (no chain) does not serve the old default");
  rmSync(dir, { recursive: true, force: true });
});

test("run: a child pinned to a fallback-chain id dispatches on its Vertex spec", async () => {
  const { dir, manifest } = fallbackFixture();
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn });
  const pending = tool.run({ prompt: "p", model: "claude-sonnet-4-6" }, {});
  await untilChildren(children, 1);
  assert.equal(modelArg(children[0]), "anthropic-vertex/claude-sonnet-4-6");
  children[0].child.finish(okStream("ok"));
  const res = await pending;
  assert.equal(res.isError, false, res.error);
  rmSync(dir, { recursive: true, force: true });
});

test("consumeLine: tool executions, tool results and tool-call or thinking blocks count as activity", () => {
  const fresh = () => ({ text: "", stopReason: "", errorMessage: "", ended: false, assistantLost: false, activity: false, usage: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, cost: 0 } });
  for (const evt of [
    { type: "tool_execution_start", toolCallId: "c1", toolName: "bash", args: {} },
    { type: "tool_execution_end", toolCallId: "c1", toolName: "bash", result: {}, isError: false },
    { type: "message_end", message: { role: "toolResult", toolCallId: "c1", content: [] } },
    { type: "message_end", message: { role: "assistant", content: [{ type: "toolCall", id: "c1", name: "bash" }], usage: {} } },
    { type: "message_end", message: { role: "assistant", content: [{ type: "thinking", thinking: "hmm" }], usage: {} } },
  ]) {
    const s = fresh();
    consumeLine(s, JSON.stringify(evt));
    assert.equal(s.activity, true, evt.type + " " + (evt.message?.role ?? ""));
  }
  const s = fresh();
  for (const evt of notServedStream()) consumeLine(s, JSON.stringify(evt));
  assert.equal(s.activity, false, "a not-served error is no activity");
  assert.equal(s.ended, true);
});

test("run: no fallback once the child showed tool activity", async () => {
  const { dir, manifest } = fallbackFixture();
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn });
  const pending = tool.run({ prompt: "p", model: "sonnet" }, {});
  await untilChildren(children, 1);
  const [start, ...rest] = notServedStream();
  children[0].child.finish([start, { type: "tool_execution_start", toolCallId: "c1", toolName: "bash", args: {} }, ...rest]);
  const res = await pending;
  assert.equal(res.isError, true);
  assert.match(res.error, /Publisher model/);
  for (let i = 0; i < 20; i++) await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 1, "no second model is tried");
  rmSync(dir, { recursive: true, force: true });
});

test("run: no fallback when the stream did not reach agent_end", async () => {
  const { dir, manifest } = fallbackFixture();
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn });
  const pending = tool.run({ prompt: "p", model: "sonnet" }, {});
  await untilChildren(children, 1);
  children[0].child.finish(notServedStream().filter((e) => e.type !== "agent_end"));
  const res = await pending;
  assert.equal(res.isError, true);
  for (let i = 0; i < 20; i++) await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 1, "no second model is tried");
  rmSync(dir, { recursive: true, force: true });
});

test("run: no fallback when an assistant message was dropped, and the dispatch still fails closed", async () => {
  const { dir, manifest } = fallbackFixture();
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn });
  const pending = tool.run({ prompt: "p", model: "sonnet" }, {});
  await untilChildren(children, 1);
  const [start, notServedEnd, agentEnd] = notServedStream();
  const bigAssistant = { type: "message_end", message: finalMessage("stop", "x".repeat(MAX_STDOUT_LINE_CHARS + 10)) };
  await finishRaw(children[0].child, [jsonLine(start), jsonLine(notServedEnd), jsonLine(bigAssistant), jsonLine(agentEnd)]);
  const res = await pending;
  assert.equal(res.isError, true);
  assert.equal(res.stopReason, "incomplete");
  assert.match(res.error, /exceeded .* chars and was dropped/);
  for (let i = 0; i < 20; i++) await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 1, "no second model is tried");
  rmSync(dir, { recursive: true, force: true });
});

// The fallback chain shares one dispatch deadline: a fallback gets what is
// left of it, not a fresh timeout, and none starts with too little left.
test("run: a fallback gets the time left of the dispatch, not a fresh timeout", async () => {
  const { dir, manifest } = fallbackFixture();
  manifest.agent.timeoutSeconds = 3;
  let clock = 0;
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn, now: () => clock, killGraceMs: 50 });
  const pending = tool.run({ prompt: "p", model: "sonnet" }, {});
  await untilChildren(children, 1);
  clock = 3000 - MIN_FALLBACK_MS - 200; // 1.2 s of the 3 s budget left
  children[0].child.finish(notServedStream());
  await untilChildren(children, 2);
  // A fresh 3 s timeout would not have fired yet; the 1.2 s left has.
  await new Promise((r) => setTimeout(r, 1600));
  assert.ok(children[1].child.signals.includes("SIGTERM"), "the fallback is stopped at the dispatch deadline");
  children[1].child.finish([], 143);
  const res = await pending;
  assert.equal(res.isError, true);
  assert.equal(res.stopReason, "timeout");
  rmSync(dir, { recursive: true, force: true });
});

test("run: no fallback starts with less than the minimum attempt time left", async () => {
  const { dir, manifest } = fallbackFixture();
  manifest.agent.timeoutSeconds = 3;
  let clock = 0;
  const { spawn, children } = fakeSpawn();
  const tool = createAgentTool(manifest, { ...quiet, spawn, now: () => clock });
  const pending = tool.run({ prompt: "p", model: "sonnet" }, {});
  await untilChildren(children, 1);
  clock = 3000 - MIN_FALLBACK_MS + 1;
  children[0].child.finish(notServedStream());
  const res = await pending;
  assert.equal(res.isError, true);
  assert.match(res.error, /Publisher model/, "the abandoned attempt is final");
  for (let i = 0; i < 20; i++) await new Promise((r) => setImmediate(r));
  assert.equal(children.length, 1);
  rmSync(dir, { recursive: true, force: true });
});

test("callable exposure union retains nested tools but never inactive direct tools", () => {
  const registry = [
    {name: "mcp__docs__search", exposure: "codemode"},
    {name: "list_mcp_resources", exposure: "deferred"},
    {name: "mcp__docs__hidden", exposure: "direct"},
    {name: "secret", exposure: "hidden"},
  ];
  const agent = {tools: [], personas: {docs: {tools: ["mcp__docs__search", "mcp__docs__hidden"]}}};
  agent.toolMode = "default";
  assert.deepEqual(childTools(agent, undefined, ["codemode"], registry),
    ["codemode", "mcp__docs__search", "list_mcp_resources"]);
  assert.deepEqual(childTools(agent, "docs", ["codemode"], registry), ["mcp__docs__search"]);
  assert.deepEqual(childTools(agent, "Explore", ["codemode"], registry), []);
  agent.toolMode = "explicit";
  agent.tools = ["list_mcp_*"];
  assert.deepEqual(childTools(agent, undefined, ["codemode"], registry), ["list_mcp_resources"]);
  assert.deepEqual(childTools(agent, "docs", ["codemode"], registry), []);
});

test("run: dispatcher separates active tools from callable registrations", async () => {
  const {manifest} = fixture();
  manifest.agent.toolMode = "default";
  const {spawn, children} = fakeSpawn();
  const tool = createAgentTool(manifest, {...quiet, spawn,
    activeTools: () => ["read"],
    registeredTools: () => [{name: "mcp__docs__nested", exposure: "deferred"}],
  });
  const pending = tool.run({prompt: "p"}, {});
  await untilChildren(children, 1);
  const args = children[0].args;
  assert.equal(args[args.indexOf("--tools") + 1], "read,mcp__docs__nested");
  assert.equal(args[args.indexOf("--fullsend-child-active-tools") + 1], '["read"]');
  children[0].child.finish(okStream("done"));
  assert.equal((await pending).isError, false);
});

test("childArgs fails closed without manifest resource permissions", () => {
  assert.throws(() => childArgs({}, {seq: 1, modelSpec: "m", tools: ["read"]}),
    /missing MCP resource permissions/);
});
