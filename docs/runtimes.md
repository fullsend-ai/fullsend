# Agent runtimes

A **runtime** is the agent program fullsend runs inside the sandbox — the thing that talks to the
model and executes tool calls. `fullsend run` delegates to it and owns everything around it: the
sandbox, the credentials, and the verdict.

| Runtime | Use it for | Status |
|---|---|---|
| **[`claude`](runtimes/claude.md)** | Production agent runs (Claude Code) | Default |
| **[`pi`](runtimes/pi.md)** | Second runtime, opt-in per repo — Claude, Grok and Gemini on Vertex; GPT via OpenAI WIF (wired, not yet exercised live) | Supported for all roles |
| **[`codex`](runtimes/codex.md)** | Third runtime, opt-in per repo or agent — OpenAI models via the same secretless credential path (wired, not yet exercised live), or Responses-capable models through an inference gateway (`gateway/<model>`) | Opt-in |
| **[`opencode`](runtimes/opencode.md)** | Fourth runtime, opt-in per repo or agent — reads `AGENTS.md` natively | OpenCode 1.19.1; shared sandbox hooks and write-capable agents; security must remain enabled |
| `dummy` | Behaviour tests — scripted ops, no inference | Internal |
| `dummy-playback` | Behaviour tests — replays canned agent results from a playlist, no inference | Internal |

Pick one with `runtime:` in `.fullsend/config.yaml`, or per run with `--runtime`.

```bash
fullsend run triage --runtime pi --model xai-vertex/xai/grok-4.6
```

## How a run uses the runtime

The runner owns the sandbox, credentials and verdict; the runtime owns what happens between "start"
and "event stream".

```mermaid
sequenceDiagram
  autonumber
  participant R as Runner
  participant S as Sandbox
  participant A as Runtime
  participant M as Model
  R->>R: pick runtime (config.yaml)
  R->>S: .env, host files
  R->>S: Bootstrap
  R->>S: OIDC token (4-min refresh)
  R->>S: clean up stray processes (between iterations)
  R->>S: Run (per iteration)
  S->>A: start + hook wiring
  loop tool-use loop
    A->>M: request (WIF)
    M-->>A: response
    A->>A: Pre → tool → Post hooks
  end
  A-->>R: event stream
  R->>S: extract artifacts
  R->>R: verdict, metrics.json
```

## Choosing a runtime

<a id="choosing-between-claude-and-pi"></a>

| | Claude Code | pi | codex |
|---|---|---|---|
| Models | Anthropic on Vertex; any Messages-capable model through an [inference gateway](runtimes/claude.md#inference-gateway-route) (`gateway/<model>`) | Claude, **Grok** and **Gemini** on Vertex; **GPT** via OpenAI WIF (opt-in, [not yet exercised live](runtimes/pi.md#models-and-providers)) | **GPT**, via OpenAI WIF ([not yet exercised live](runtimes/codex.md#not-yet-exercised)); any Responses-capable model through an [inference gateway](runtimes/codex.md#models-through-an-inference-gateway-experimental) (`gateway/<model>`, experimental) |
| Sub-agents | Native (`Agent` tool) | `Agent`/`Task` via a fullsend extension | Native Codex children under a runner-owned policy, for an agent whose tools include `Agent` (or that declares no `tools:`), with harness security on, on a parent model Codex resolves to collaboration V1 or V2 on the direct route ([Sub-agents](runtimes/codex.md#sub-agents)) |
| Default alias models | `opus`/`sonnet`/`haiku` → `claude-*-5-5`, passed as the id; `fable` by Claude Code's own table; sub-agent frontmatter resolved by Claude Code | `opus`/`sonnet`/`haiku` → `claude-*-5-5`, `fable` → `claude-fable-5-1`, children included | Not applicable — OpenAI models only |
| Fallback model chain | Alias requests retried by the runner when Vertex does not serve the model (Claude Code's own "model not available" result naming the model, or Vertex's [two 404/403 messages](runtimes/claude.md#models)): `FULLSEND_FALLBACK_MODELS`, else the alias's built-in chain (`opus` → `claude-opus-4-6`, `sonnet` → `claude-sonnet-4-6`, `haiku` → `claude-haiku-4-5`); only an explicit `FULLSEND_FALLBACK_MODELS` is also passed as `--fallback-model`, never the built-in chain; pinned ids, retargets and sub-agents fail loudly | The same chain, same provider only; sub-agent children asking for an alias use its built-in chain; pinned ids and retargets fail loudly | Ignored with a warning |
| Roles | All | All; `review`/`retro` at `--thinking medium` by default | All; some `review` runs have dropped a sub-agent the skill selects without saying so, or findings its challenger kept ([#9073](https://github.com/fullsend-ai/fullsend/issues/9073), [#9657](https://github.com/fullsend-ai/fullsend/issues/9657)) |
| Effort | `--effort low..max` | `--thinking`, same levels (`high` when unset) | `model_reasoning_effort`, same levels |
| Tools | Native Claude permission syntax | `--tools` (strict) + a first-token Bash allowlist | Shell + `apply_patch` only; `tools:` is recorded, not enforced (the allowlist hook is opt-in) |
| Security controls | Full matrix | Full matrix; stricter on failed-call sanitizing | Full matrix; post-tool hooks detect and block but cannot rewrite output |
| Inference gateway route (`gateway/<model>`, [ADR 0137](ADRs/0137-inference-gateway-credential-route.md)) | Runner-owned `ANTHROPIC_BASE_URL`, cleared and re-exported after `.env`; credential via an `apiKeyHelper` on a re-seeded token file (`oidc`) or an `ANTHROPIC_AUTH_TOKEN` placeholder (`api-key`), sent as `Authorization: Bearer` in both modes (`oidc` also copies it into `x-api-key`); an `api-key` block with `messages_auth_header: x-api-key` uses an `ANTHROPIC_API_KEY` placeholder sent as `x-api-key` only; no model list; needs a block ([details](runtimes/claude.md#inference-gateway-route)) | `gateway/<model>` through the runner-loaded inference-gateway extension; Responses, Messages or Chat Completions | `gateway/<model>` through a runner-owned `fullsend-gateway` provider in the digest-guarded `config.toml`; Responses only. On every runtime the sandbox holds only the run-scoped provider's placeholder |
| Cost in `metrics.json` | Reported | Reported | Not reported — codex sends none |
| Content capture (Level 3) | Text, reasoning, tool calls with their arguments, and tool results (correlating ids); the retry prompt under `feedback_mode: append` | Text, reasoning, tool calls with their arguments, and tool results (correlating ids), for the parent process only — sub-agents are separate pi processes; the retry prompt, as on Claude | Text, reasoning, tool calls with the arguments the record keeps (a command's `command`, a patched path's `file_path`; a search query and MCP arguments are not on the list, as on Claude) and tool results (correlating ids: the item id, suffixed `#<n>` per path of a multi-path patch), for the items on the `exec --json` stream. A result is the output codex reported before any `PostToolUse` hook ran: codex hooks can block output but not rewrite it, so output a hook withheld from the model is still recorded, redacted ([details](guides/infrastructure/distributed-tracing.md)); the retry prompt, as on Claude |
| Tool spans (`execute_tool`) | One per id-bearing tool call (server-side tools get none), up to 1,024 per iteration, a child of the iteration's `agent` span, timed at receipt | One per tool call in the parent process, same cap and parent, timed from when `tool_execution_start` was read | One per tool call on the `exec --json` stream (one per path of a patch), same cap and parent, timed from when `item.started` was read. At turn end codex completes still-open items from the turn snapshot: one still `in_progress` there ends `unanswered`, and one missing from the snapshot or mapping to nothing (an interrupted collab call), like one cut off by a kill, gets no `item.completed` and no span |
| Usage spans (`usage <model>`) | Mixed-model iterations when `modelUsage` is reported; request count is `0` | Mixed-model Agent iterations: one child per `per_model_usage` entry ([tracing reference](guides/infrastructure/distributed-tracing.md#per-model-usage-components)) | Mixed-model iterations when child rollouts report usage; dollar cost is `0` |

All four run unattended in the same sandbox, behind the same egress allowlist. Choose `pi` when you
want a non-Anthropic model, several vendors from one runtime, or its `Agent`/`Task` sub-agent roster.
Choose `codex` when you want OpenAI models specifically and codex's shell-centric way of working.
Choose `opencode` for an open-source runtime backed by configurable providers. Its native plugin
bridges the shared sandbox hooks on OpenCode 1.19.1; all roles require security enabled.

## Selecting a runtime and model

First non-empty wins — the usual **flag > env var > config > default**. `fullsend run` resolves this
once, validates it, prints the source, and records it in `metrics.json`; runtimes never read the
override variables themselves.

```mermaid
flowchart LR
  F["--runtime / --model<br/>(flag)"] --> E["FULLSEND_RUNTIME<br/>FULLSEND_MODEL"]
  E --> R["config.yaml<br/>agents: entry for the agent"]
  R --> C["config.yaml runtime:<br/>harness model:"]
  C --> A["agent frontmatter<br/>model:"]
  A --> D["default<br/>claude · opus"]
  classDef s fill:#e3e9fb,stroke:#2d5be3,color:#1b2230;
  classDef d fill:#eceee8,stroke:#a9afa4,color:#1b2230;
  class F,E,R,C,A s;
  class D d;
```

| Setting | Flag | Env | Config (per-agent) | Config (repo-wide) |
|---|---|---|---|---|
| Runtime | `--runtime` | `FULLSEND_RUNTIME` | `runtime:` on the agent's `agents:` entry | `runtime:` in `.fullsend/config.yaml` (repo default) |
| Model | `--model` | `FULLSEND_MODEL` (`FULLSEND_PI_MODEL` on pi and `FULLSEND_CODEX_MODEL` on codex are lower-precedence aliases) | `model:` on the agent's `agents:` entry | harness `model:`, then agent frontmatter `model:`; `models.aliases` in `.fullsend/config.yaml` remaps the alias any of these resolve to |
| Effort | `--effort` | `FULLSEND_EFFORT` | `effort:` on the agent's `agents:` entry | harness `effort:` |

In CI these are repository variables of the same name, plain or role-prefixed
(`TRIAGE_FULLSEND_MODEL`), so a repo can switch one role's model without a pull request. For
**durable** per-agent configuration that lives in the repository and is reviewable, use
the agent's `agents:` entry in `.fullsend/config.yaml` instead. Harness `env.runner` does **not** reach the
`fullsend` process.

### Per-agent runtime, model and effort

The `agents:` list is the per-agent place in `config.yaml`: an entry names an
agent and can set its `runtime`, `model`, `effort`, `subagents`, a `harness:`
block of harness settings and `trigger`
(on `review`, `retro`, `triage` and `prioritize`, decides routing for that
agent; see
[Choosing when review runs](guides/user/customizing-agents.md#choosing-when-review-runs),
[Choosing when retro runs](guides/user/customizing-agents.md#choosing-when-retro-runs)
and
[Choosing when triage and prioritize run](guides/user/customizing-agents.md#choosing-when-triage-and-prioritize-run)).
A built-in agent (`triage`, `code`, `review`, `fix`, `retro`, `prioritize`) is
tuned with a name-only entry; a custom agent carries the settings on its
`source:` entry.

```yaml
runtime: pi                    # repo default for agents that set none
agents:
  - name: triage
    model: xai-vertex/xai/grok-4.6
  - name: code
    runtime: claude
    model: sonnet
    effort: high
  - name: review
    subagents:
      default: haiku           # personas that name no model, and children that name no persona
      correctness: opus
  - source: https://raw.githubusercontent.com/acme/agents/<sha>/harness/lint.yaml#sha256=…
    model: haiku
```

Or from the CLI, which validates the entry before writing it:

1. `fullsend agent set code --runtime claude --model sonnet --effort high`
2. `fullsend agent list` shows the settings next to each agent —
   `code  (built-in)  [runtime=claude model=sonnet effort=high]`, or the `source:` path for a custom
   agent.
3. The next `fullsend run code` names the entry as the source —
   `Runtime: claude (from <config path> agents.code)` — and a `--runtime`/`--model` flag on that
   run still wins.

An invalid value is refused before the write — `invalid effort "turbo": must be one of low, medium,
high, xhigh, max` — and the same check runs on every `fullsend run`, so a hand-edited entry fails the
run before a sandbox starts rather than being skipped.

A `source:` entry needs no `name:` — the agent's name is derived from the source file
(`harness/lint.yaml` → `lint`, ADR 0058), and that is the name the settings, `fullsend run lint`
and `fullsend agent set lint` all use; add `name:` only to override it.

Names are agent names as passed to `fullsend run <agent>` — **not** harness `role:` values (`code`
and `fix` both carry `role: coder`) — matched case-insensitively. A name-only entry for anything
that is not a built-in agent fails validation (`coder` gets a "did you mean `code`" hint); a custom
agent gets its settings on its own entry.

Precedence: flag > env var > the agent's `agents:` entry > repo-wide `runtime:` / harness
`model:` `effort:` > default. Entries merge per field across the layered config (`config.yaml`
over `config.base.yaml`), so a preset base can tune agents too. The `harness:` block is the
exception: each file's block stays a layer of its own (see the
[layered config reference](guides/infrastructure/layered-config-reference.md)).
`fullsend run` validates the whole `agents:` list in every layer (names, runtime, model
syntax, effort) and fails the run with an error naming the file and entry rather than
silently skipping a mistyped entry or handing a bad value to the runtime.

A value that came from here shows up as `<config path> agents.<name>` wherever the selection is
surfaced (plan block, stderr, `metrics.json` — see below); the path is the effective config file.

`provider/id` is pi's model form. The syntax is accepted for every runtime (model ids are not a
closed set), but an entry that pairs `runtime: claude` with a `provider/id` model gets a warning
in the plan block — Claude Code expects an alias (`opus`, `sonnet`, …) or an Anthropic model id.

**Migrating from repository variables.** A repo that carries `<ROLE>_FULLSEND_MODEL` /
`<ROLE>_FULLSEND_RUNTIME` variables can move them onto `agents:` entries one-to-one: the variable
prefix is the agent name (`CODE_FULLSEND_RUNTIME=claude` → `- name: code` / `runtime: claude`).
Delete the variable afterwards — while it exists it still wins, so the config entry would be
silently shadowed. Bump the workflow's fullsend pin to a version that carries per-agent settings
*before* adding them: an older pinned CLI rejects an enabled `agents:` entry without a `source`,
whereas a current CLI validates the settings on every run.

Set the runtime per repo with `fullsend github setup <owner/repo> --runtime pi` (GitHub). For GitLab,
set `runtime:` in a `repos.yaml` config section (`defaults.config`, `gitlab.config`, or the entry's `config`) and run `fullsend repos install`; do not edit the managed `.fullsend/config.yaml` directly — see
[Choosing a runtime](guides/getting-started/choosing-a-runtime.md). Repos on pi need a
sandbox image that carries `PI_VERSION`; repos on codex need one that carries `CODEX_VERSION`.

## Models

On Claude Code, pass an alias (`opus`, `sonnet`, `haiku`, `fable`) or a model id.

On pi, a model is `provider/id` — aliases and bare ids still work, and the provider comes from
`FULLSEND_PI_PROVIDER` (default `anthropic-vertex`). pi reaches Claude, Gemini **and** Grok, each
through its own provider; see [Pi › Models and providers](runtimes/pi.md#models-and-providers).

On codex, a model is an OpenAI id — `openai/<id>` or the bare id — or `gateway/<model>` when an
`inference.gateway` block applies
([Codex › Models through an inference gateway](runtimes/codex.md#models-through-an-inference-gateway-experimental)). The Claude aliases above do
**not** apply: codex serves the OpenAI Responses API only, so `opus` and friends are refused rather
than remapped to a GPT model. Because the fleet harnesses say `model: opus`, a repo moving to codex
names its model either once on the runner with `FULLSEND_CODEX_MODEL=openai/gpt-5.6-luna` or per
agent with `model: openai/<id>` on the `agents:` entry — no harness needs editing either way. See
[Codex › Models](runtimes/codex.md#models).

Harness `model:` and `agents:` entry `model:` values accept provider-qualified `provider/id` syntax
(e.g. `google-vertex/gemini-3.8-flash`). On pi, a harness can also select a provider with a bare
`model:` plus `FULLSEND_PI_PROVIDER`.

### Per-repo alias overrides

Point an alias at a different model for one repo with `models.aliases` in `.fullsend/config.yaml`
— `sonnet: claude-sonnet-5` changes `sonnet` and leaves the other aliases alone. Works on both
runtimes; the override applies to the parent run and to sub-agent dispatch on pi (children
resolve aliases through the same merged table). On Claude Code it reaches sub-agents only when the
agent's `agents[].subagents` block has a live entry: the runner then resolves persona models
through `models.aliases`. Without that block, sub-agent `model:` frontmatter is not remapped. See
[Pi › Per-repo alias overrides](runtimes/pi.md#per-repo-alias-overrides) for the syntax and what
the plan block shows, and [Claude Code › Models](runtimes/claude.md#models) and
[Claude Code › Per-persona models](runtimes/claude.md#per-persona-models) for the Claude Code
limit.

## Where the selection appears

| Surface | What it shows |
|---|---|
| Run plan block | `Runtime: <name> (from <source>)` next to Model and Effort; `<source>` is the flag, the variable, or `<config path>` (suffixed ` agents.<name>` when the agent's entry decided) |
| stderr | `runtime: selected "<name>" from <source>` |
| Status comment / `::notice::` | `Runtime · Model: <requested → reported> · Effort · Cost` |
| OTel span | `fullsend.runtime` (harness), `gen_ai.system` / `gen_ai.provider.name` (serving endpoint of the model used), next to `gen_ai.request.model` |
| `metrics.json` | `runtime`, `requested_runtime`, `runtime_source`, `requested_model`, `override_source` |

`requested_model` is the model after the per-run overrides (an alias stays the alias name) and
`override_source` says where it came from, with `, remapped by <config path> models.aliases`
appended when a per-repo alias override applied — so a silent override is visible after the fact.
The reported model is the
provider-stripped id (`claude-opus-4-6`); for a provider whose ids are publisher-qualified it keeps
that segment (`xai/grok-4.6`), since that is the wire id.

## Harness config keys per runtime

Harness keys are runtime-neutral in YAML; each runtime owns the translation.
Test-only runtimes (`dummy`, `dummy-playback`) ignore all harness config keys
and are omitted from this table.

| Harness key | Claude Code | pi | codex | OpenCode |
|---|---|---|---|---|
| `model` | `--model` | alias table (merged with `models.aliases`), then `provider/id`; see [Models](#models) | `--model <id>`; OpenAI ids and `gateway/<model>` only | alias table, then `provider/model` (default provider `google-vertex-anthropic`); passthrough for `provider/model` |
| `effort` | `--effort` | `--thinking` (superset of the harness levels; `high` when unset) | `model_reasoning_effort` (same levels) | `--variant` (model reasoning variant) |
| `tools:` | Native Claude permission syntax | `--tools` (strict) + a first-token Bash allowlist | No native allowlist. `Bash(...)` lists are recorded but not enforced, entries with no codex tool are dropped with a warning, and the tool-allowlist hook is opt-in (`FULLSEND_TOOL_ALLOWLIST`) | Native agent permissions capped by trusted policy; `Bash(...)` command restrictions enforced by patterns and the hook adapter, including nested sessions |
| `skills` | `CLAUDE_CONFIG_DIR/skills/` | `PI_CODING_AGENT_DIR/skills/`, discovered natively | `CODEX_HOME/skills/`, discovered natively | `OPENCODE_CONFIG_DIR/skills/`, uploaded during bootstrap and discovered natively |
| `plugins` | Loads the `plugin.json` directories (marketplace layout) | Loads the extension directories: uploaded to `PI_CODING_AGENT_DIR/extensions/`, tree-hash preflight, `-e` ([Plugins](runtimes/pi.md#plugins-pi-extensions), ADR 0094) | Unsupported — warned and skipped | Unsupported — warned and skipped |
| `security.sandbox_hooks` | `hooks.json` via `--settings` | Hook scripts + manifest + adapter extension | `hooks.json` + adapter script under `CODEX_HOME` | Native plugin invoking shared scripts from `HookPlan`; policy is runner-held and files are digest-checked |
| `validation_loop.feedback_mode` | Replaces the prompt on retry | Same | Same | Same (`RunParams.Prompt` honored) |

On OpenCode the `OPENCODE_CONFIG_CONTENT` policy must allow every tool the agent needs: without a
TTY, OpenCode rejects any tool call the policy does not allow ([OpenCode](runtimes/opencode.md)).
The adapter and selected scripts are uploaded into `/sandbox/opencode-config`, following pi's
bootstrap pattern. Runner-held digests detect changes; this writable tree is not an OS-level
permission boundary. The runner restores instructions/config on retries and rejects additional
native plugins.

Full per-key detail, including the exact `--tools` mapping and allowlist parsing rules, is in
[Implementing an agent runtime](contributing/runtime-implementation.md).

## Related docs

- [Claude Code](runtimes/claude.md) — models, fallback chains, behaviour notes
- [Pi](runtimes/pi.md) — models and providers, behaviour differences, troubleshooting
- [Codex](runtimes/codex.md) — OpenAI models, behaviour differences, troubleshooting
- [OpenCode](runtimes/opencode.md) — local setup, models, limits, troubleshooting
- [Implementing an agent runtime](contributing/runtime-implementation.md) — security matrix, interfaces, hook contract, sandbox layout
- [Running agents locally](guides/user/running-agents-locally.md) — step-by-step local runs
- [architecture.md](architecture.md) — where the runtime sits
