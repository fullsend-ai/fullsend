# Codex

[Codex](https://github.com/openai/codex) is fullsend's third agent runtime. It runs **OpenAI models**,
through the same sandbox, egress policy and secretless credential path pi uses for GPT — the runner
holds the credential, the sandbox never sees it. Through an
[inference gateway](#models-through-an-inference-gateway-experimental) it also runs any
Responses-capable model (`gateway/<model>`). Turn it on for one repo, for one agent, or
as a `repos.yaml` default.

```bash
fullsend run triage --runtime codex --model openai/gpt-5.6-luna
```

Selecting it, and how it compares to the other runtimes, is in [Agent runtimes](../runtimes.md).
This page is what changes once you are on it.

## Models

**Codex takes an OpenAI model id** — `openai/<id>` or the bare id — or a `gateway/<model>` id when an
inference gateway is configured ([below](#models-through-an-inference-gateway-experimental)). It
speaks the Responses API only, so there is no Claude, Gemini or Grok on codex's direct route.

**The Claude aliases do not apply.** `opus`, `sonnet`, `haiku` and `fable` name Anthropic models, so
codex refuses them rather than picking a GPT model on your behalf:

```
codex takes OpenAI model ids or gateway/<model> only, and the Claude model aliases do not apply to
it: "opus" is one of them. To run this agent on codex, set FULLSEND_CODEX_MODEL=openai/<id> for
the repo, or model: openai/<id> on the agent's agents: entry or the harness (or gateway/<model>
with an inference.gateway block)
```

A model carrying another provider's prefix, and a run with no model named at all, fail the same way
and name the same two fixes. Nothing is remapped: the per-repo `models.aliases` overrides are not
consulted on codex either, so a Claude alias can never resolve to a GPT model behind your back.

That matters because the fleet harnesses ship `model: opus`. You do not need to edit them — there
are two places to name a model for a repo on codex.

**A default for every agent in the repo,** set on the runner:

```bash
FULLSEND_CODEX_MODEL=openai/gpt-5.6-luna
```

It is read only when codex is the runtime actually selected, and it sits below `--model` and
`FULLSEND_MODEL` in the [usual precedence](../runtimes.md#selecting-a-runtime-and-model) — so it is a
default, not an override. When it decides the model, `metrics.json` records
`override_source: FULLSEND_CODEX_MODEL` and the plan block names it, the same way
`FULLSEND_PI_MODEL` does on pi.

**A model for one agent,** on its `agents:` entry in `.fullsend/config.yaml`, which also outranks the
harness:

```yaml
agents:
  - name: triage
    runtime: codex
    model: openai/gpt-5.6-luna
```

Effort maps onto codex's own reasoning levels:

| `--effort` | Codex `model_reasoning_effort` |
|---|---|
| `low` | `low` |
| `medium` | `medium` |
| `high` | `high` |
| `xhigh` | `xhigh` |
| `max` | `max` |

Codex has no equivalent of a fallback model chain: `FULLSEND_FALLBACK_MODELS` is ignored with a
warning.

### Models through an inference gateway (experimental)

A `gateway/<model>` spec sends codex's model calls to a Responses-capable inference gateway (Praxis,
LiteLLM, agentgateway, ...) instead of `api.openai.com`
([ADR 0137](../ADRs/0137-inference-gateway-credential-route.md)). Everything after `gateway/` is the
model id the gateway receives, slashes included: `gateway/vendor/org/model` reaches it as
`vendor/org/model`.

```yaml
inference:
  gateway:
    url: https://gateway.example.com
    audience: my-gateway
agents:
  - name: triage
    runtime: codex
    model: gateway/vendor/org/model
```

**It needs an `inference.gateway` block** in `.fullsend/config.yaml` — see the
[config reference](../reference/config-reference.md). The block applies with `auth: oidc` (the
default) on a run with a forge OIDC endpoint, and with `auth: api-key` on every run, local runs
included
([ADR 0138](../ADRs/0138-inference-gateway-api-key-credential-mode.md)). A `gateway/` model on a
run where no block applies fails before the agent starts:

```
gateway/ models on codex need an inference.gateway block that applies to this run: add one to
.fullsend/config.yaml (with auth: oidc it applies on a run with a forge OIDC endpoint, with auth:
api-key on every run)
```

**The runner owns the route.** It renders a second model provider, `fullsend-gateway`, into the
digest-guarded `config.toml`, with `base_url = <url>/v1`, `wire_api = "responses"` and its own
runner-written `auth.command`, and selects it with `-c` overrides. It puts the gateway credential
behind a run-scoped provider: the job's OIDC token (refreshed and re-seeded into the token file
`auth.command` reads, so a running iteration follows each refresh), or the
`FULLSEND_INFERENCE_GATEWAY_API_KEY` key. The sandbox holds only a placeholder. OpenAI variables in
`.env` (`OPENAI_BASE_URL`, `OPENAI_API_KEY`, `CODEX_API_KEY`) are still unset before codex starts,
as on the direct route, so the gateway cannot be pointed anywhere from `.env`: its URL comes only
from the block. The direct `openai/` route is unchanged, and the harness needs no
`providers:` entry for a gateway run: the runner attaches the gateway provider and its egress profile
itself.

**Pin the model.** fullsend renders no model catalog for codex, so the block's `models` list is not
used on codex, and codex's own `GET /v1/models` probe is denied by the gateway profile: the id after
`gateway/` is what codex sends. The gateway must serve
it on `POST /v1/responses` with Bearer auth (`POST <prefix>/v1/responses` when the gateway `url`
has a path prefix).

**Token counts can read 0.** Codex takes usage from the gateway's final Responses event. On the E2E
test gateway, `gpt-oss-120b`'s usage arrives after the finish chunk, and `metrics.json` records 0
tokens for runs that did answer. If you see this with your gateway, read usage from the gateway's
own log.

**Check the effort level against the model.** Effort is passed to the gateway as is, and some models
refuse some levels with an upstream 400. Check the levels your model accepts before you set `effort`.

**No native sub-agents.** A `gateway/` parent keeps Codex's multi-agent tools off and runs in one
context, whatever its id (see [Sub-agents](#sub-agents)).

### Child models

A native child (see [Sub-agents](#sub-agents)) runs on the first of these that is set:

1. `subagents.<persona>` on the agent's `agents:` entry — that persona's role file carries the model;
2. `FULLSEND_CODEX_SUBAGENT_MODEL` on the runner — the run-level default for every other child;
3. `subagents.default` on the agent's `agents:` entry;
4. `gpt-5.6-luna`.

Positions 2 to 4 set Codex's `agents.default_subagent_model`, which every child without its own
entry takes — the personas without an entry and the unnamed children of `retro` alike. A
persona's frontmatter `model:` is never applied on codex. Only OpenAI ids are accepted
(`openai/<id>` or the bare id): a Claude alias, another provider's prefix, a `gateway/` spec (a
delegating run is always on the direct route; see [Sub-agents](#sub-agents)) or `inherit` fails
Bootstrap and names the key:

```
subagents.correctness: "xai-vertex/xai/grok-4.6" is not an OpenAI model id (openai/<id> or the bare
id); set an OpenAI id (openai/<id>) or tombstone the entry (`correctness: ~` under subagents:) so the
run-level default applies
```

A tombstone (`correctness: ~`) removes an inherited entry, as on pi, so a `subagents` map written
for pi can stay in a parent layer. Bootstrap also checks every resolved model, the floor included,
against the catalog bundled with the pinned Codex CLI (`codex debug models --bundled`, read offline
in the sandbox) and fails naming the position that supplied an unlisted id: Codex itself checks a
run-level default only at each spawn and a role-file model not at all. A listed model the provider
does not serve still fails that child at its first request: it ends `errored`, no other model is
substituted, and the parent treats that role as failed. The floor is `gpt-5.6-luna`, the cheap
gpt-5.6 tier #6970 chose; it must be listed in the bundled catalog. Under a V1 parent a child
model's collaboration version does not matter, because a child runs under its parent's; under a V2
parent, a child model that selects V2 makes the parent run in one context (see
[Sub-agents](#sub-agents)). The runner reads `FULLSEND_CODEX_SUBAGENT_MODEL` from its own
environment: you set it for a local `fullsend run`, and on GitLab a project or group CI/CD variable
reaches it, since the job runs `fullsend run` in its own environment. The GitHub fleet workflows do
not pass it, and unlike `FULLSEND_CODEX_MODEL` it is not read from repository variables, so on that
path set `subagents.default` instead.

Every child runs at the run's effort (`effort:`, an `agents:` entry or `--effort`) when one is set:
Bootstrap writes it as `agents.default_subagent_reasoning_effort`. Codex checks a child's effort
against its model at every spawn and refuses the spawn when the model lacks it, so Bootstrap checks
the effort against the run-level child model and every persona model in the bundled catalog and
fails naming the effort, the model and the position that chose it; at the pin only `max` on
`gpt-5.5` fails. With no run effort, codex resets every child to the run-level child model's
catalog default (`medium` for `gpt-5.6-luna`, `low` for `gpt-5.6-sol`), a persona with its own
model included, and Bootstrap checks that level against the persona models. pi children run at
`medium` unless `FULLSEND_PI_SUBAGENT_THINKING` says otherwise. Bootstrap prints what it resolved:

```
subagents: default → gpt-5.6-luna (from built-in default; children that name no persona and personas without an entry)
subagents: correctness → gpt-5.6-sol (from subagents.correctness)
subagents: effort → high (from the run's effort; every child)
```

## Sub-agents

An agent whose `tools:` frontmatter includes `Agent` (or its alias `Task`), or declares no `tools:`
at all, runs its sub-agents as native Codex children when harness security is enabled and Codex
resolves its parent model to collaboration V1 or V2 on the direct route (see the end of this
section). Bootstrap registers one role per persona it discovers under the uploaded skills'
`sub-agents/*.md`, plus a generic
`default` role for a task that names no persona and an instruction-only `explore` role for a
skill's `Explore` pass (nothing enforces read-only on a child). The roster is not a fixed list:
the runtime note at the end of the agent's instructions names it (`Registered sub-agent roles:
...`), and `config.toml` in a kept sandbox declares it. An agent whose `tools:` list leaves
`Agent` out, and any run with harness security disabled, keeps Codex's multi-agent tools off and
runs in one context, as before.

A child gets no copy of the parent's conversation (`fork_context: false` on V1, `fork_turns:
"none"` on V2): it starts from its role's instructions and the message its parent sends. At most
four are open at once on V1, where a finished child holds its slot until it is closed, and four
run at once on V2; the depth is one. A runner-owned hook admits a spawn only for a registered
role with that fresh context and no model or effort override; it denies resume, V2's message and
follow-up calls, Codex's built-in `explorer` and `worker`, and any spawn from a child. A denied
spawn is final for that role: the parent runs that
sub-agent definition itself. In a fleet-shaped V1 `review` run on
[#6970](https://github.com/fullsend-ai/fullsend/issues/6970) the parent dropped the denied persona
instead, and its result did not say so ([#9073](https://github.com/fullsend-ai/fullsend/issues/9073)).
Unlike a denied spawn, a refused wait is not final. On V2 Codex refuses a `wait_agent` whose
`timeout_ms` is over 120000, a max the runner sets in Codex's own config, and the parent waits
again with a shorter timeout; on V1 Codex has no such setting, and the runtime note asks for the
same cap. The deny reason for an `agent_type` that names no registered role lists the
registered roles and the closest one (`did you mean 'intent-coherence'?` for `intent`). After each
iteration the runner prints each denied multi-agent call, not only a spawn, in the run's output
(`Multi-agent call denied by the runner's spawn guard: ...`), without its reason at the quiet
progress level. The runner reads at most 1 MiB of the log, and warns when that read is cut. The lines come from the
hook's `codex_spawn_guard_block` entries in `/sandbox/workspace/.security/findings.jsonl`, which
the agent can write, so they are a report, not a check.
A spawn the hook did not admit fails the run after the fact, within
the limits named in [Troubleshooting](#troubleshooting): per iteration the runner counts the
spawns seen in the event stream or in the children's rollouts on disk, each child once, and
compares the run's total with the admissions the hook recorded. Every child's rollout is saved and redacted like the
parent's, and its tokens are in `metrics.json` (see [At a glance](#at-a-glance)).

Delegation needs a parent model Codex resolves to collaboration V1 or V2: its
entry in the pinned CLI's bundled catalog selects V1 or V2, or carries no
version and Codex's `multi_agent` feature, on by default, supplies V1. On the
current pin `gpt-5.6-luna`, `gpt-5.5` and a hidden catalog entry are V1, and
`gpt-5.6-sol`, `gpt-6.1-sol` and the rest are V2. Bootstrap reads that
catalog ([ADR 0159](../ADRs/0159-codex-subagents-on-collaboration-v2.md)).

On V2 a child's result reaches the parent as a message rather than as a tool
result, so a `SubagentStop` hook runs the PostToolUse chain on the child's
final message, as an `Agent` result, before Codex delivers it. When the chain
blocks, the child does not finish: it continues with a fixed prompt to reply
with exactly `RESULT WITHHELD BY FULLSEND`, which does not say what was
flagged (the reason goes to the findings log), and for the rest of that turn
only that exact notice passes, so the child cannot reword a flagged result
until one gets through. The V2 parent's runtime note treats that notice as a
coverage gap for that role. Three limits remain:

- The gate fails open when the hook process itself fails (an exit other than 0
  or 2, a timeout, or a failure to start), like every Codex hook, and a child
  started by a spawn the spawn hook did not screen may run without it. A
  script that fails inside the gate is a block, not a pass.
- An errored child's result is the provider's error text, and no hook runs on
  it.
- A child that never replies with the notice keeps running, and spending
  tokens, until the parent interrupts it or the run ends.

Codex applies no `agents.max_depth` on V2, and gives a child of a V2 parent
the multi-agent tools only when the child's own model selects V2. So a V2
parent delegates only when neither the run-level child model nor any persona
model selects V2; otherwise it runs in one context with a line that names the
model (`sub-agents: child model "gpt-6.1-terra" (the run-level child model)
selects collaboration "v2", so under a V2 parent its children would keep
codex's spawn tool, running in one context`). The floor, `gpt-5.6-luna`,
selects V1. A child the runner starts on a model off V2 holds no
`spawn_agent`. A spawn the hook did not screen could still name a V2 model or
use a rewritten role file; for such a spawn, depth one rests on the hook, as
ADR 0159 accepts, and the admission check above finds a breach only after the
fact.

A parent model the catalog does not list runs
in one context the same way (`sub-agents: parent model "gpt-5.6-nova" is not
in the bundled catalog of the pinned codex, running in one context`), and so
does an entry whose `multi_agent_version` is `disabled`, with a line that says
so. An entry with any other collaboration value runs in one context the same
way, with a line that names the value.
A `gateway/` parent runs in one context the same way, whatever its id
(`sub-agents: parent model "gateway/gpt-5.6-luna" takes the inference gateway
route, where native sub-agents are not supported, running in one context`):
children would inherit the gateway provider with bare OpenAI ids it may not
serve, and native children have not been run on that route.

## At a glance

| | |
|---|---|
| Credentials | A runner-exchanged OpenAI WIF token in CI, or your `OPENAI_API_KEY` on the runner locally — never in the sandbox. Codex reads a placeholder from a runner-owned token file and re-reads it when the credential is refreshed ([ADR 0092](../ADRs/0092-openai-wif-credential-delivery.md)). A `gateway/` model uses the inference gateway's credential the same way ([Models through an inference gateway](#models-through-an-inference-gateway-experimental)) |
| Unattended | Approvals off; codex's own sandbox off, because OpenShell is the boundary. A missing credential exits before the agent starts |
| Artifacts | `output.jsonl` (the `codex exec --json` stream), `transcripts/<agent>-<rollout>.jsonl` for the root thread and `transcripts/<agent>-sub<seq>-<role>.jsonl` for each native child (`generic` for the `default` role, which codex records as no role when the spawn names no `agent_type`; `explore` keeps its name), `metrics.json` with `runtime: codex` (and `per_model_usage` for a delegating agent), plus `codex-debug.log` with `--debug`. Only uncompressed rollouts are extracted — codex compresses older sessions, so a `.jsonl.zst` is never the run's own transcript. The agent's final message is in the stream |
| Sub-agents | Native Codex children for an agent whose tools include `Agent` (or that declares no `tools:`), with harness security on, on a parent model Codex resolves to collaboration V1 or V2 on the direct route, under a runner-owned policy: registered roles only, fresh context, depth one, four at once, and on V2 each child's result checked before the parent receives it; see [Sub-agents](#sub-agents) |
| Extra knobs | `FULLSEND_CODEX_MODEL` (the runner-side model default for codex runs; see [Models](#models)), `FULLSEND_CODEX_SUBAGENT_MODEL` (the run-level child model; the GitHub fleet workflows do not pass it; see [Child models](#child-models)) |
| Not supported | `plugins:`, fallback chains, non-OpenAI providers (other than through a Responses-capable inference gateway), Chat Completions or Messages on a gateway, delegation from a `gateway/` parent, or from a V2 parent with a V2 child model (see [Sub-agents](#sub-agents)) |

Cost is recorded as **zero** in `metrics.json` on codex: the
`codex exec --json` stream carries no cost field, so the value stays `0`
and `cost_status` is `not_reported` (`fullsend.cost_status` on spans).
Token counts are recorded normally on the direct route and include native children; through a gateway
they can read 0 (see [Models through an inference gateway](#models-through-an-inference-gateway-experimental)).
See [Computing dollar cost from token telemetry](../guides/infrastructure/distributed-tracing.md#computing-dollar-cost-from-token-telemetry)
for a list-price estimate from `run-telemetry.jsonl`, including Codex reasoning tokens.

## Running it locally

Complete [Running agents locally](../guides/user/running-agents-locally.md) first — the CLI,
OpenShell, credentials and the fleet clone are the same. Add `OPENAI_API_KEY` to an env file as that
guide's [OpenAI section](../guides/user/running-agents-locally.md#get-an-openai-key-gpt-on-pi-or-codex)
describes, then add `--runtime codex` to any example on it:

```bash
fullsend run triage \
  --fullsend-dir /tmp/fullsend-agents/ \
  --target-repo /tmp/target-repo/ \
  --env-file fullsend-gcp.env \
  --env-file fullsend-openai.env \
  --env-file fullsend-triage.env \
  --forge github \
  --runtime codex \
  --model openai/gpt-5.6-luna
```

The plan block confirms the selection — overridden values carry their source, harness defaults print
bare — and `metrics.json` records the same (`runtime`, `runtime_source`, `requested_model`,
`override_source`):

```
    Model: openai/gpt-5.6-luna
    Effort: high
    Runtime: codex (from --runtime flag)
...
runtime: selected "codex" from --runtime flag
...
→ Agent: gpt-5.6-luna (v0.170.0)
  ✓ Agent exited with code 0
```

The version on the `Agent:` line is the codex CLI the sandbox image carries, captured by
Bootstrap's `codex --version` preflight — not the model's.

To keep an agent on codex (or off it) without passing flags every time, set `runtime:`/`model:` on
its `agents:` entry in `config.yaml` — see [per-agent
settings](../runtimes.md#per-agent-runtime-model-and-effort).

What a local codex run needs, beyond the guide:

- **fullsend from the release that carries `CODEX_VERSION`** — the first one cut after the codex
  runtime lands. The release download and the container image both work as-is.
- **A sandbox image that includes codex** — `ghcr.io/fullsend-ai/fullsend-sandbox` built with
  `CODEX_VERSION` (0.170.0 today). A stale image fails Bootstrap's preflight before the agent
  starts, with ``codex preflight: `codex --version` exited 127``; `podman pull
  ghcr.io/fullsend-ai/fullsend-sandbox:latest` fixes it.
- **A harness that declares the provider and a policy** — `providers: [openai]` and
  `policy: policies/base.yaml`. The fleet's agents carry both from the first fullsend release after
  v0.43.0; up to v0.43.0 they carry only the policy. `fullsend run` materializes the credential only
  when the harness lists the provider, so on those releases add it on a
  [child harness](../guides/user/customizing-agents.md#configuration-with-base-composition) (a
  child's providers are appended to its base's). Runs that do not call OpenAI skip the provider. A
  custom harness also needs the policy: it is required, and the fleet base policy is the one that
  does not leave an uninspected route to `api.openai.com`, which the gateway refuses to carry the
  credential over.
- **Debugging** — `--debug='*'` (the `=` is required); sandbox-side failures land in
  `codex-debug.log` inside the run directory, next to the transcripts, not in the runner's output.

- **Platforms** — the runtime was brought up and smoke-tested locally on macOS Apple Silicon
  (podman machine, Homebrew `openshell`, arm64 image), and `review` and `retro` also ran with
  fullsend and OpenShell 0.1.4 (CI's pin) inside a Fedora CoreOS (aarch64) podman VM on the same
  Mac. The local guide's platform notes otherwise apply unchanged.

## Behaviour differences worth knowing

- **No permission prompts.** Codex, like pi, expects to run inside a container: the sandbox and its
  egress policy are what contain the agent, not a tool-approval dialog
  ([ADR 0027](../ADRs/0027-allowed-and-disallowed-tools-for-agents.md)).
- **Reads the repo's root `AGENTS.md` through `$CODEX_HOME`.** Codex skips a project's own
  `AGENTS.md` while the project is untrusted, so the runner copies the repo's root `AGENTS.md` (or
  the fallback one fullsend injects when the repo has none) to `$CODEX_HOME/AGENTS.md`, which codex
  loads as instructions. Only the root file is read, cut at 32 KiB: nested `AGENTS.md` files and
  `AGENTS.override.md` are not, and a symlinked `AGENTS.md` is skipped. No `CLAUDE.md` bridge is
  injected.
- **`.env` is read as data, not run.** The launch parses the sandbox `.env` with a `python3` resolved
  before anything the agent wrote (`-I -S`) and evals only the single-quoted `[export ]NAME='value'`
  lines that parser prints, so no line of `.env` executes as shell. Only `NAME=value`, `export NAME` and comments are taken;
  anything else is ignored with a warning naming the file and line. `LD_PRELOAD`,
  `LD_LIBRARY_PATH`, `LD_AUDIT`, every `PYTHON*` variable, `BASH_ENV`, `ENV`, `IFS`, the credential-printing debug
  switches `GOOGLE_SDK_NODE_LOGGING`, `NODE_DEBUG` and `BUN_CONFIG_VERBOSE_FETCH`, and the launch's own read-only
  pins are never taken from `.env` (#8498). The sandbox image needs `python3` for this, in a
  `PATH` directory the sandbox user neither owns nor can write; without one the launch fails with
  `python3 not found in a PATH directory the agent cannot write` (exit 127).
  It also needs `readlink` there as a regular file, not a symlink; without one the launch also
  prints `no readlink that is a regular file in a PATH directory the agent cannot write`.
  With sandbox hooks on, that `python3` must also be 3.11 or newer; an older one fails Bootstrap
  with `hook interpreter ... needs at least 3.11`.
  With sandbox hooks on and Tirith enabled (the default, which sets `TIRITH_REQUIRED=1`), the
  image also needs `tirith` in a `PATH` directory the sandbox user neither owns nor can write.
  The hooks run under `FULLSEND_TRUSTED_PATH`, which leaves out the agent-writable directories,
  so a `tirith` installed only in one of them is not found and every Bash call blocks with
  `tirith binary not found but TIRITH_REQUIRED=1 (expected in sandbox image)`. The fullsend
  sandbox image installs it in `/usr/local/bin`.
- **Sandbox hook settings come from the harness, not `.env`.** With sandbox
  hooks on, `TIRITH_FAIL_ON`, `TIRITH_REQUIRED`, `FULLSEND_EGRESS_ALLOWLIST`,
  `FULLSEND_CANARY_TOKEN` and `FULLSEND_TOOL_ALLOWLIST` are taken from the
  harness configuration at Bootstrap, before the first iteration. The launch
  sets them again after it reads `.env`, and unsets any of them the harness did
  not set. A value in `.env`, including one the agent wrote there, cannot change
  them.
- **`codex` and `node` come from directories the agent cannot write.** The
  launch pins the first `codex` in a `PATH` directory the sandbox user neither
  owns nor can write, judged by the file it resolves to and every directory
  above that file. `codex` on `PATH` is npm's `#!/usr/bin/env node` launcher,
  so the launch also pins `node` by the same rule and starts the launcher with
  it. It does not let `env` look `node` up on the `PATH` left after `.env` is
  read. A `codex` or `node` found only through an agent-writable directory, or
  a symlink into one, fails the launch with
  `codex not found in a PATH directory the agent cannot write` or
  `node not found in a PATH directory the agent cannot write` (exit 127). Any
  other first line that starts `codex` through `env` (`#!/usr/bin/env -S node`,
  say) fails it with
  `starts through env with a first line other than '#!/usr/bin/env node'`. The
  `PATH` that codex and its tools inherit does not change.
- **The repository's own `.codex/` config is never loaded.** fullsend pins the cloned repo's
  project trust to untrusted, so `.codex/config.toml` and `.codex/hooks.json` (model, instructions,
  MCP servers, hooks) never apply. A target repo cannot change how the agent runs. When the repo
  has a `.codex/` directory at its root, codex warns on stderr at every run that untrusted
  project-local configuration is disabled and suggests `codex exec --trust`; the warning is
  expected, and fullsend never passes `--trust`.
- **Two tools, not a menu.** Codex works through a shell and `apply_patch`, so a harness `tools:`
  list has no native allowlist to map onto. A `Bash(...)` allowlist is **recorded but not enforced**
  on codex, and the run says so:

  ```
  Agent Bash allowlist (gh, curl, jq) is recorded but not enforced on codex
  (see docs/contributing/runtime-implementation.md)
  ```

  Entries with no codex equivalent are dropped, each with its own note — `WebFetch`, for instance,
  because codex reaches the web through the shell.
- **A blocked tool call reads as *declined*, not failed.** A PreToolUse block reaches the model as
  `Command blocked by PreToolUse hook: <reason>`, so the agent understands it was refused rather
  than that the command broke — in a smoke run it summarised the block as "blocked by a safety hook"
  and moved on.
- **The security hooks can withhold a tool result, but cannot edit it.** Codex does not let a hook
  replace the output of a built-in tool, so a result containing a secret, unsafe hidden Unicode or
  a canary is withheld instead of reaching the model unredacted. Context-only suppression and
  ANSI cleanup are skipped because those results are safe to pass unchanged; suppressed output runs
  through the full security chain again with suppression disabled first. OSC and unclassified
  rewrites are withheld, and so is a result the hooks run out of time to check
  (`not enough of codex's hook budget is left to run posttool_chain.py`). Your run
  artifacts are redacted either way — `output.jsonl`, the transcripts and `codex-debug.log` are all
  scrubbed before they are written.
- **Skills** work as they do on Claude Code: the harness's skills, plus your repository's own
  `.agents/skills` (codex's documented location for repository skills), both scanned for injected
  content before the agent sees them. Codex 0.170.0 also picks up `.codex/skills` even though the
  project is untrusted; that is not documented upstream and may change, so keep repository skills
  in `.agents/skills`. Codex's bundled skills (`skill-installer`, `imagegen` and friends) are
  switched off, so an agent sees only yours.
- **Reported dollar cost is zero.** Token usage is recorded separately; see
  [At a glance](#at-a-glance).

## Not yet exercised

**Start on a disposable repo,** with `triage` or `prioritize` before `code` or `fix`. Codex has
been run end to end by hand, locally on macOS Apple Silicon. On `openai/gpt-5.6-luna`, a V1
parent, the fleet's own `triage`, `code`, `fix`, `review` and `retro` harnesses ran natively,
and `review` and `retro` also ran in a Fedora CoreOS (aarch64) podman VM. On an
`openai/gpt-6.1-sol` parent, a V2 one, `review` and `retro` ran natively. None of these runs
went through a full fleet lifecycle or the CI credential path: the Workload Identity route needs
an OpenAI organization mapped to the repositories, which does not exist yet, so local runs use
`OPENAI_API_KEY` on the runner. Until that mapping exists codex also has no default
behaviour-test coverage; its scenario is gated. What was run, and on which versions, is recorded
in [codex runtime internals](../contributing/runtime-implementation.md#codex-runtime-internals-6920),
in [#8836](https://github.com/fullsend-ai/fullsend/pull/8836) (`triage`, `code` and `fix`), on
[#6970](https://github.com/fullsend-ai/fullsend/issues/6970) (`review` and `retro` on V1) and on
[#9085](https://github.com/fullsend-ai/fullsend/issues/9085#issuecomment-6920231259) (`review`
and `retro` on V2).

**`review` and `retro` delegate.** On a V1 or V2 parent on the direct route with
harness security on, `review` runs its skill's personas and `retro` its
investigation tasks as native Codex children ([Sub-agents](#sub-agents));
otherwise, and on a V2 parent when a child model selects V2, they run in one
context. Both have run fleet-shaped that way on
`gpt-5.6-luna`, a V1 parent, locally on macOS Apple Silicon, natively and in a Fedora
CoreOS (aarch64) podman VM, not through the fleet workflows
([#6970](https://github.com/fullsend-ai/fullsend/issues/6970)). Every run
exited 0, but in two of the three `review` runs on #6970 a persona the skill
selects did not run, and neither result said so
([#9073](https://github.com/fullsend-ai/fullsend/issues/9073),
[#9657](https://github.com/fullsend-ai/fullsend/issues/9657)). On a `gpt-6.1-sol` parent, a V2
one, with `gpt-5.6-luna` children, `review` ran eight personas and `retro` four tasks natively on
macOS, and each child's result reached the parent once
([#9085](https://github.com/fullsend-ai/fullsend/issues/9085#issuecomment-6920231259)); the `review`
parent then dropped the challenger's kept findings after its own check of the repository
([#9657](https://github.com/fullsend-ai/fullsend/issues/9657)). To keep either agent on Claude Code,
set `runtime: claude` on its `agents:` entry ([per-agent
settings](../runtimes.md#per-agent-runtime-model-and-effort)).

**`code` and `fix` delegate too.** They declare no `tools:`, so under the same conditions they get
the `default` and `explore` roles, children with the parent's shell and `apply_patch`,
the spawn guard and the dispatch note, as `review` does. Both have run end to end that way on
`gpt-5.6-luna` and chose not to spawn, so neither has run a native child yet.

## Troubleshooting

**``codex preflight: `codex --version` exited 127``, or
`fullsend: codex not found in a PATH directory the agent cannot write` (exit
127) once the run starts.** The sandbox image predates the `CODEX_VERSION` pin,
so there is no codex to run. Pull a current
`ghcr.io/fullsend-ai/fullsend-sandbox` image. A custom image fails the same way
when its `codex` is found only through a directory the sandbox user owns or can
write. Install it, and `node`, outside such directories.

**Denied requests in the sandbox egress log.** Expected noise, not failures. Codex probes on
the way up and again during the run, and the policy refuses what the run does not need:

| Denied | Why it appears |
|---|---|
| `GET /v1/models` on `api.openai.com` | Codex refreshes its model catalog on a custom provider. The `fullsend-openai` profile allows only `POST /v1/responses`, so the probe is denied at L7: up to three times at startup, again every 4.5 minutes while the run lasts, and once before each sub-agent starts (0.170.0; codex logs that one as `failed to initialize model catalog`). The first allowed `POST` follows about 100 ms later. |
| `GET /v1/models` on the inference gateway host | The same catalog refresh on a `gateway/` run. The gateway profile allows only the model `POST`s, so it is denied at L7 and logged by codex as `failed to refresh available models: 403`. |
| `chatgpt.com:443` | A sign-in/account probe the agent run has no use for; denied at L4. |
| `api.github.com:443` | Denied at L4 from codex itself — the agent reaches GitHub through the `gh` CLI and its own provider, not from the model client. |

None of these stop the run. What *would* is a denial on `POST /v1/responses`, which means the
profile or the policy is wrong.

**`OPENAI_API_KEY in the sandbox is not a gateway placeholder`.** The harness does not declare the
OpenAI provider, so no credential was attached to the sandbox. Each iteration stops before codex
starts, and the run ends with `validation failed after 2 iteration(s)`:

```
fullsend: OPENAI_API_KEY in the sandbox is not a gateway placeholder (openai provider not attached, or a real key reached the sandbox); refusing to run codex
→ Result: ERROR (incomplete)
```

Add `- openai` under `providers:` in the harness you run. The fleet harnesses declare it from the
first fullsend release after v0.43.0; on an earlier release, or on a custom harness, add it yourself
(on a [child harness](../guides/user/customizing-agents.md#configuration-with-base-composition) in
a `.fullsend` repo).

**``provider auth command `...` ...``** — codex's own wording, one of `exited with status N`,
`failed to start`, `timed out after N ms`, `produced an empty token`, or `wrote non-UTF-8 data to
stdout`. Codex could not read the credential: the runner-owned token file is missing, or it does not
hold a gateway placeholder. Check that the harness declares `providers: [openai]` and that
`OPENAI_API_KEY` reached the **runner**, not the sandbox.

**The run stops before the agent starts, naming `api.openai.com`.** The effective sandbox policy
admits `api.openai.com:443` without protocol inspection, so the gateway refuses to carry the
credential over it. Add `policy: policies/base.yaml` to the harness.

**`codex takes OpenAI model ids or gateway/<model> only ...`.** The resolved model is a Claude alias (`opus` and
friends), carries another provider's prefix, or is missing entirely. The message names the fixes:
`FULLSEND_CODEX_MODEL=openai/<id>` for the repo, `model: openai/<id>` on the agent's `agents:`
entry or the harness, or `gateway/<model>` with an `inference.gateway` block. See [Models](#models).

**A guard refused the run.** The runner-written files under `CODEX_HOME` are checked before every
launch, and a mismatch stops the run rather than continuing unprotected. Each message names what
failed:

```
fullsend: codex config, hook adapter or auth script missing or modified; refusing to run
```
```
fullsend: the sandbox hook scripts are not the set fullsend installed (a file was changed,
replaced with another allowed file, or something was added); refusing to run
```
```
fullsend: codex config.toml or hooks.json is not the file fullsend wrote; refusing to run (a
rewritten config can trust the target repo, which loads its .codex/ layer and its hooks)
```

The first two exit 97 and mean the hook wiring cannot be trusted; the third exits 98 and is the
credential-and-trust guard. All three are fail-closed by design. Between iterations the agent runs
as the same user as those files, so "did the agent write there?" is the question to ask first.

**A spawn failed the admission check.** After every iteration of a delegating agent, and any
iteration whose stream shows a spawn, the runner counts that iteration's spawns from two sources,
each child once by its thread id: the `spawn_agent` items in the `exec --json` stream, completed or
failed (each passed the guard; a spawn the guard blocks emits none, and one codex refused before a
thread existed names no child), and the rollouts under `$CODEX_HOME/sessions` whose parent is the
run's thread or one of its children (a file whose first line is empty, cut before it names a
parent, or not a `session_meta` record counts too, under the thread id in its name,
`rollout-<time>-<thread id>.jsonl`, the run's own excepted). It compares the run's total with the
spawn guard's `codex_spawn_guard_admit` lines in `/sandbox/workspace/.security/findings.jsonl`, and
the run fails whatever codex's exit code. Each message says why:

```
codex_spawn_without_admission: 4 spawn(s) in this run (the stream's spawn items and the child rollouts on disk, each child counted once) but 3 recorded admission(s)
```
The guard admitted fewer spawns than codex handled or started: a hook handler that timed out or
failed let a spawn through, the findings log lost lines, or the sessions directory holds a file that
reads as a child. The count spans every iteration of the run, so a retry's spawns need admissions of
their own. Ask first whether the agent wrote to the findings log or under `$CODEX_HOME/sessions`; a
log over 1 MiB is read cut, and the message then ends with `the admissions read was cut at 1048576
bytes`.
```
codex_spawn_without_admission: a spawn was not sent by the primary thread
```
A spawn item without a sender, or sent by a thread other than the run's own. Codex 0.170.0 emits
neither; look for a malformed or planted stream line.
```
codex_spawn_without_admission: a spawn_agent item longer than 1048576 bytes could not be read
```
The parent spawned with a prompt over 1 MiB, so the runner cannot tell whether that spawn
completed. Shorten the prompt.
```
codex_spawn_without_admission: counting the child rollouts: ...
```
The sessions directory could not be read (the command failed, timed out, or listed over 1 MiB), or
the run's thread id is unknown while a rollout that could be a child exists, so the check could not
be made.
```
reading the spawn admissions: ...
```
The findings log could not be read (the command failed or timed out), so the check could not be
made.

The check cannot catch a forged admission (the findings log is agent-writable), a resume (it shows
as a wait item), a spawn hidden from both sides (its stream items lost and its rollout, or an
ancestor's, deleted, renamed or its `session_meta` edited), a child that never started a turn
(codex writes the rollout at the child's first recorded item), or an admission no spawn used
covering a later unadmitted spawn: admissions are compared by count, not id, and codex can reject
an admitted call before it emits an item (a spawn with no message, for one), or another hook can
block it after the guard admitted it.

**`codex dropped N stream notification(s) under backpressure; the progress log is incomplete`.**
A warning: codex's in-process channel filled and it dropped a notification, of any thread, children
included, and the line does not say which; it says so on stderr, and the runner reads codex's stderr
for that line on every run (under `--debug` the sandbox log instead, where a log it cannot read is
its own warning and a missing one counts zero). A dropped completed item comes back when the turn
completes if exec saw it start and its read of the turn's items succeeds; when that read fails codex
says so too, and the warning adds `and its backfill of the turn's items failed`. The admission check
does not rest on the stream alone: a child's rollout counts it even when its spawn item was lost.
The lines are matched as text, so a tool line that quotes them also counts. The launch sets
`RUST_LOG` itself, codex's default filter with `codex_exec` and `codex_app_server::in_process` at warn (`info`
under `--debug`), replacing any value from the environment or `.env`.

**`--debug "..."` fails with `accepts 1 arg(s)`.** `--debug` takes an optional value: write
`--debug='*'` (with `=`).

**The model answers, then the run fails anyway.** A model your account cannot serve on the Responses
API surfaces as several `error` reconnect events and a `turn.failed` carrying the 404 — not as a
startup error. Whatever `codex exec` exits there, fullsend takes the verdict from the stream too,
so the run fails as it should.

**`Run-scoped provider ... expired in place instead of deleted`.** The run finished and deleted its
sandbox, but OpenShell still reported the provider attached to it, so fullsend expired the
credential rather than leaving a live one behind and printed the `openshell provider delete` command
to finish the job. The credential is dead either way; run that command to tidy up. Under
`--keep-sandbox` the same expire-in-place is deliberate, because the sandbox you kept still
references the provider.

**The agent fails with nothing in the terminal.** Codex has no debug flag of its own, so
`--debug='*'` makes the runner set `RUST_LOG=info` and capture codex's stderr to `codex-debug.log` in
the run directory, next to the transcripts. Kept sandboxes must be removed manually
(`openshell sandbox delete <name>`).

**The run used Claude instead of codex.** The runtime falls back to `claude` when neither the
config's `runtime:` (repo-wide or on the agent's `agents:` entry) nor `--runtime`/`FULLSEND_RUNTIME`
selects codex; the plan block's `Runtime:` line and stderr's `runtime: selected ...` show which one
ran and why.

## See also

- [Agent runtimes](../runtimes.md) — choosing and selecting a runtime
- [Running agents locally](../guides/user/running-agents-locally.md) — the local-run flow that [Running it locally](#running-it-locally) builds on
- [OpenAI Workload Identity](../guides/infrastructure/openai-workload-identity.md) — the CI credential path
- [codex runtime internals](../contributing/runtime-implementation.md#codex-runtime-internals-6920) — config layers, the hook adapter contract, and what to re-check on a `CODEX_VERSION` bump
- [ADR 0099](../ADRs/0099-codex-agent-runtime.md) — why codex uses a custom model provider, a runner-seeded token file and a translating hook adapter
- [Sandbox environment contract](../normative/sandbox-env/v1/README.md) — the generated list of what the runner exports into a codex sandbox (`runtime_codex`) and the keys it reserves
