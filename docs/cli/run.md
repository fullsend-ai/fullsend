---
sidebar_label: fullsend run
---

# fullsend run

Execute an agent locally in a sandbox. `fullsend run` resolves the agent harness, provisions a sandbox container, and runs the agent to completion.

## Usage

```bash
fullsend run <agent-name> [flags]
```

A harness whose runtime fetch service can start (`allow_runtime_fetch: true`, URL-sourced skill or plugin directories, or a bare, deprecated `allowed_remote_resources` declaration) must have every harness-level `allowed_remote_resources` prefix covered by the config-level allowlist — `config.yaml`'s `allowed_remote_resources` plus the built-in default prefixes (the defaults are included when the list is omitted or non-empty; an explicit `allowed_remote_resources: []` stays deny-all and excludes them); `fullsend run` fails naming an uncovered prefix, and fails closed when no repository config (`config.yaml` or `config.base.yaml`) exists. See the [`allow_runtime_fetch` entry](../reference/harness-reference.md) in the harness reference.

When the agent's `agents:` entry in `config.yaml` carries a `harness:` block,
`fullsend run` composes the block on the agent's harness as a child layer
([Config Reference — `agents`](../reference/config-reference.md#agents)). The
block does not inherit the runtime fetch fields of the harness below it, so the
rule above then applies to the `allowed_remote_resources` list that the block
sets. A change to the block makes the agent's `lock.yaml` entry stale, like a
change to the harness file. The block is read from the `config.yaml` at the
root of `--fullsend-dir`. A run that finds it only in a sibling
`.fullsend/config.yaml` fails and names the directory to pass.

## Flags

| Flag | Description |
|------|-------------|
| `--fullsend-dir` | Path to the `.fullsend` configuration directory (default `.fullsend`; when omitted and `.fullsend` does not exist in the current directory, the command stops and names the flag) |
| `--runtime` | Override the agent runtime from `config.yaml` for this run (`claude`, `pi`, `codex`, `opencode`, `dummy` or `dummy-playback`); also `FULLSEND_RUNTIME` |
| `--model` | Override the harness/agent model for this run (alias, model id, or `provider/id` on pi, codex, and opencode — codex takes OpenAI ids and `gateway/<model>` only); also `FULLSEND_MODEL` |
| `--effort` | Override the harness effort level for this run (`low`…`max`); also `FULLSEND_EFFORT` |
| `--output-dir` | Base directory for run output (default: `/tmp/fullsend`) |
| `--artifact-policy-file` | Write the resolved artifact policy before sandbox startup. Use `policy.json` inside a mode-0700 `fullsend-artifact-policy.*` directory under `RUNNER_TEMP` (the OS temporary directory outside CI). The mode-0600 file is replaced atomically; symlinks and paths outside this root are rejected. CI uses a fresh host-only file outside the target repository and output directory, then passes it to `prepare-artifacts --run-policy-file`. Missing, empty or invalid policy files withhold uploads, including when the run fails before it records the policy. An invalid `artifacts.content` or `artifacts.by_source` setting prints a warning and records content `none` instead of stopping the run; failing to write the file still stops it. |
| `--target-repo` | Path to the target repository; see the layout and setting restrictions below |
| `--fullsend-binary` | Path to a Linux fullsend binary to copy into the sandbox |
| `--env-file` | Load environment variables from a dotenv file (repeatable) |
| `--no-post-script` | Skip post-script execution |
| `--keep-sandbox` | Skip sandbox deletion after the run |
| `--debug [filter]` | Enable agent runtime debug logging with optional category filter (e.g. `"api,hooks"`) |
| `--forge` | Forge platform to use (`github`, `gitlab`, `forgejo`). When omitted, resolved from `forge:` in the `config.yaml` at the root of `--fullsend-dir`, then `FORGEJO_ACTIONS`/`GITEA_ACTIONS`, `GITHUB_ACTIONS`, `GITLAB_CI`. Forgejo runners also set `GITHUB_ACTIONS`, so they are detected first. See [Forgejo runs](#forgejo-runs) |
| `--offline` | Reject network fetches; only use cached remote resources. A Jira-sourced run, or a run that mints a Jira token, stops, because resolving the Jira API gateway address needs a network lookup |
| `--check-default-branch-kill-switch` | GitHub only. Also stop when `kill_switch` is on in `.fullsend/` at the head of the default branch of `GITHUB_REPOSITORY`, or when it cannot be read there; see [Kill switch](#kill-switch). Fullsend's reusable workflows pass it on every agent job. Cannot be combined with `--offline` |
| `--max-depth` | Maximum dependency depth for transitive resolution (0 disables) |

`--target-repo` accepts a plain directory or a valid checkout with a real root
`.git` directory. A root `.git` file (for example a linked worktree), a
symlinked `.git` entry, a bare repository, and a checkout with registered
worktrees are unsupported; normal submodules inside the checkout are supported
through their in-tree gitfiles. A plain directory that already contains a
nested Git checkout is rejected. So is a checkout containing a nested `.git`
directory of its own (a vendored clone or an unabsorbed embedded repository),
and any Git-shaped subdirectory — one holding `HEAD` plus `objects` and
`refs`, such as a committed `testdata/x.git` fixture: absorb the clone as a
registered submodule, or keep the fixture outside the downloaded target
tree — a Git-shaped directory the target carries at upload is rejected
before the run, and a bare-shaped directory the sandbox creates is rejected
at download; a fixture extracted in the sandbox must be removed before the
repository is returned. Destinations naming the `ext` transport helper are
rejected, and so is a shallow submodule initialization inside the sandbox: a
module store that returns a shallow boundary the host never captured fails
the download. Fullsend validates the target after the
pre-script and before upload, and sanitizes and validates the returned tree
before publication; a plain directory may come back as a plain directory or a
valid checkout, while a checkout must come back as a checkout. Fullsend
discards downloaded Git configuration and restores selected settings from the
host checkout, including identity, remote destinations, submodule activation,
sparse-checkout settings, and the `http.<url>.sslCAInfo` and `.sslCAPath`
certificate authority paths CI runners write for private-CA instances.
Settings outside the restored list, including `filter.lfs.*` and
`core.sshCommand`, are discarded; an LFS checkout therefore comes back with
its filters unset. Partial clones are rejected in both their forms, as is a
relative local submodule destination in the target checkout that does not
resolve on the host (a relative destination in a module store's own config
is rejected regardless); re-apply dropped settings such as LFS filters in a
post-script if a workflow needs them. To migrate a rejected layout, replace a
linked-worktree
target with a fresh normal checkout of the same commit — commit or stash its
local changes first, since `git worktree remove` deletes a worktree rather
than converting it — use absolute submodule URLs, and replace a bare or
nested-checkout target with a normal `.git` checkout or a plain directory.
Reftable ref storage requires Git 2.53 or newer on the host running Fullsend.
Fullsend rejects a downloaded `.git/packed-refs` larger than 32 MiB and a
downloaded `.git/shallow` larger than 4 MiB.

A shallow clone records its shallow boundary — the oldest commits kept in the
clone, called cutoffs — in `.git/shallow`. You can deepen the checked-out
history inside the sandbox (in the root repo or a submodule) by running
`git fetch --deepen=<n> origin <branch>`. Name the branch rather than running a
bare `git fetch --deepen`: a bare fetch can pull other branches shallowly and
make the run fail. Fullsend accepts the change when it only moves cutoffs to
older commits the host could not already see and every exposed commit passes
hash verification. A shallow fetch of another branch or tag (such as
`git fetch origin <other> --depth=1`), or any other new cutoff that fails
these checks, makes the run fail. To avoid the shallow boundary check
altogether, fetch full history before upload: set `GIT_DEPTH: "0"` on your
GitLab job, or set `fetch-depth: 0` on `actions/checkout` in GitHub Actions.
See [SafeDownload](../guides/dev/cli-internals.md#security-sanitizedownload).

## Plan block
At startup, `fullsend run` prints a plan block summarizing the resolved configuration:

```
Agent:     code
Role:      code
Model:     sonnet → claude-sonnet-5-5 (built-in default)
Effort:    high
Runtime:   claude (from /path/to/.fullsend/config.yaml)
Image:     fullsend-sandbox:latest
```

The **Runtime** line shows which runtime was selected and the config source it was read from. When no `config.yaml` exists, the source reads `default (config not found)`.

## Input source

Every run prints one line before the pre-script. It names the input source and the defaults it changed:

```
input_source: external (harness); dry run default: on; forge write: github-ro; durable host files: none
```

The value comes from the harness `input_source` field, then the `FULLSEND_INPUT_SOURCE` environment variable (`external` or `maintainer`; empty counts as unset), then `maintainer`. Any other value stops the run before the pre-script and before the sandbox is created.

The line has four parts:

- `(harness)`, `(env)` or `(default)`: where the value came from.
- `dry run default`: `on` when the run set `FULLSEND_DRY_RUN=1`, `off (FULLSEND_DRY_RUN is set)` when an external run found a non-empty value already set, and `off` otherwise.
- `forge write`: the names of the attached forge providers, read-only ones included, or `none`.
- `durable host files`: the `dest` of each attached durable credential, or `none`.

When the input source is `external`:

- **Dry run is the default.** Unless the host process environment or `env.runner` sets `FULLSEND_DRY_RUN` to a non-empty value, the run sets `FULLSEND_DRY_RUN=1` for the pre-script, post-script and validation script. Scripts that honour it print what they would write instead of writing. Set `FULLSEND_DRY_RUN=0` to write for real.
- **Forge write needs `allow_forge_write: true`.** Without it, the run stops before the pre-script when it attaches a provider that can write to the forge (type `fullsend-github`, `fullsend-gitlab-rw` or `fullsend-gitlab-forge`), or a declared provider with no definition, whose type cannot be checked.

See [Harness Field Reference § `input_source`](../reference/harness-reference.md#field-details).

## Runtime selection

OpenCode runs require `security.enabled: true` for every role. The former security-disabled
workaround is rejected before sandbox creation. See [OpenCode](../runtimes/opencode.md) for
the supported version and security controls.

The runtime for a run is resolved once, in this order: `--runtime` flag, `FULLSEND_RUNTIME`, `runtime:` on the agent's `agents:` entry in `config.yaml` / `.fullsend/config.yaml`, the repo-wide `runtime:` there, then the built-in `claude`. The same order applies to the model (`--model`, `FULLSEND_MODEL`, `model:` on the agent's `agents:` entry, harness `model:`, agent frontmatter; `FULLSEND_PI_MODEL` on pi and `FULLSEND_CODEX_MODEL` on codex are lower-precedence aliases, each read only when that runtime is the one selected) and to effort (`--effort`, `FULLSEND_EFFORT`, `effort:` on the agent's `agents:` entry, harness `effort:`). `<agent>` is the name given to `fullsend run` (`triage`, `code`, …); see [Runtimes — per-agent settings](../runtimes.md#per-agent-runtime-model-and-effort). `FULLSEND_FALLBACK_MODELS=a,b` becomes Claude Code's `--fallback-model`; pi uses it for aliased models on the top-level run when Vertex does not serve the model (two specific 404/403 messages, same provider only; sub-agent children get none); codex ignores it with a warning.

With `--runtime pi`, native extension tools in agent `tools:` frontmatter must
resolve to exact names from vetted harness extensions before inference. Unknown
names are no longer silently dropped. An extension tool name written with
arguments, such as `inspect_record(read_only)`, fails setup. An explicit empty
list excludes built-in and extension tools; the runner may still add `read` for
skills. See
[Pi tool selection and migration](../runtimes/pi.md#extension-tools-and-tools).


A `model` or `effort` set in the `harness:` block of the agent's `agents:`
entry is a harness value. It ranks where harness `model:` and `effort:` do in
the order above, and `override_source` reports the model as `harness`. Setting
either one both on the entry and in its block fails validation.

The plan block prints `Runtime: <name> (from <source>)` and, when an override applied, `Model: <value> (from <source>)`; stderr carries `runtime: selected "<name>" from <source>` (and `model: requested "<value>" from <source>`) for scripts. A value from the config file is labelled with the file path, suffixed ` agents.<name>` when the agent's entry decided. When `models.aliases` in `.fullsend/config.yaml` remaps the alias, the line keeps the alias and its source and adds the remap: `Model: sonnet (from <source>) → claude-sonnet-5 (from <config path> models.aliases)`, with `model: alias "sonnet" remapped to "claude-sonnet-5" from <config path> models.aliases` on stderr. An alias that is not remapped shows the id it resolves to through the runtime's built-in table instead: `Model: haiku (from FULLSEND_MODEL) → claude-haiku-5-5 (built-in default)` on `claude` (`opus`, `sonnet`, `haiku`) and `pi` (those three plus `fable`). Aliased entries in the `Fallback models` line show as `alias → id` (`sonnet → claude-sonnet-5, claude-opus-4-6 (from FULLSEND_FALLBACK_MODELS)`); literal ids print as written; Claude Code and pi use the chain for aliased models when Vertex does not serve the model and ignore it for pinned ids. With no `FULLSEND_FALLBACK_MODELS`, a `claude` or `pi` run on `opus`, `sonnet` or `haiku` (not retargeted) prints the alias's built-in chain instead: `Fallback models: claude-opus-4-6 (built-in for opus, when not served)`. An invalid override — unknown runtime, unknown effort level, an `agents:` entry that names no agent, or a `models.aliases` key or value the block does not accept — fails before the sandbox is created.

Each run then selects its inference provider from the resolved runtime and model, so different
agents in one repository can use different providers. On GitHub Actions, a Vertex run picks its
Google credentials before the harness pre-script:

- When `FULLSEND_GCP_PROJECT_ID` and `FULLSEND_GCP_WIF_PROVIDER` are both set, the run prepares
  Google WIF credentials and points `GOOGLE_APPLICATION_CREDENTIALS` at them. This replaces any
  credential file an earlier step prepared, including one that impersonates a service account.
- When neither is set, the run uses the credential file that `GOOGLE_APPLICATION_CREDENTIALS`
  already names. An `external_account` file must read its token from `credential_source.file`.
- When only one is set, the run fails.

The run prints which source it used. For local and GitLab Vertex runs, point
`GOOGLE_APPLICATION_CREDENTIALS` at a non-empty credential file when the harness mounts it.
An OpenAI run uses the [OpenAI credential path](#openai-credentials-on-pi-and-codex), and a pi or
codex or Claude Code run whose own model is `gateway/<id>` uses the
[inference gateway credential path](#inference-gateway-credentials-on-pi-codex-and-claude-code); neither runs the Vertex
setup above. When both GCP
inputs are set, an OpenAI run on GitHub Actions also prepares Google WIF credentials for Vertex
sub-agents; a failure there is a warning. The `dummy` and `dummy-playback` runtimes follow the
same rule and need no GCP inputs. On GitHub Actions, a run whose parent does not use Vertex clears a
`GOOGLE_APPLICATION_CREDENTIALS` file that fails these checks, so the pre-script, the sandbox and
the post-script do not get it.

```bash
# try a repo's triage on pi with Gemini Flash, without touching its config
fullsend run triage --fullsend-dir . --target-repo ../repo \
  --runtime pi --model google-vertex/gemini-2.5-flash --effort medium
```

On pi, and on Claude Code when the agent's `subagents` block has a live entry, when the agent's
skills ship sub-agent personas, Bootstrap prints the resolved
per-persona table just after this block — one line per persona with the model it resolved to
and which entry decided, plus the `default` line (on pi, also used by children that name no
persona; on Claude Code it covers only personas that name no model):

```console
subagents: challenger → xai-vertex/xai/grok-4.6 (from subagents.challenger)
subagents: correctness → anthropic-vertex/claude-opus-4-6 (from frontmatter)
subagents: docs-currency → google-vertex/gemini-3.8-flash (from subagents.docs-currency)
```

On codex a delegating agent prints the run-level default and one line per persona with its own
`subagents` entry; see [Codex › Child models](../runtimes/codex.md#child-models).

A malformed `subagents` key or model reference is rejected by config validation, before the
sandbox is created, like the other invalid overrides above. A key that names no discovered
persona, or a model this run cannot serve, is caught slightly later — at Bootstrap, once the
harness's skills have been read — so the sandbox exists but the agent has not started. Two
cases fail earlier:

- A `subagents` entry on `openai/` when the harness declares no `openai` provider stops the run
  before the sandbox is created
  ([pi § Route a persona to OpenAI](../runtimes/pi.md#route-a-persona-to-openai)).
- A `subagents` entry on a Vertex provider, under a parent off Vertex, stops the run before the
  pre-script when the harness mounts `${GOOGLE_APPLICATION_CREDENTIALS}` and the variable has no
  usable file
  ([pi § Vertex sub-agents under an OpenAI parent](../runtimes/pi.md#vertex-sub-agents-under-an-openai-parent)).

See
[pi § Per-persona model configuration](../runtimes/pi.md#per-persona-model-configuration) and
[Claude Code § Per-persona models](../runtimes/claude.md#per-persona-models).

## Live progress

Use `progress` in `.fullsend/config.yaml` to control how much the job log
shows while an agent runs. The default, `full`, prints everything. `tools`
hides the model's reasoning and replies. `quiet` prints only lines fullsend
writes from its own fields, and leaves out text from the agent or the source.
Set one level for every run with `progress.verbosity`. Set a level for one run
source with `progress.by_source` (for example `jira: quiet`). If both apply,
the stricter level wins. When the level isn't `full`, the run prints one line
near the top, such as
`Progress log: quiet (run source "jira" from the normalized event)`. See
[`progress`](../reference/config-reference.md#progress) for what each level
shows.

Progress display depends on the selected runtime. See
[Claude Workflow progress](../runtimes/claude.md#live-claude-workflow-progress)
for Claude background tasks, agent lifecycle metadata and display limits.

## Output artifacts

Each run produces artifacts in the output directory. Relative `--output-dir`
values are resolved to an absolute path before the run directory is created, so
`FULLSEND_VALIDATED_ITERATION_DIR` (injected into the post-script) does not
depend on the process cwd.

| File | Description |
|------|-------------|
| `metrics.json` | Behavioral metrics: tokens, cost, model, runtime, iterations |
| `transcripts/` | Agent conversation transcripts |
| `iteration-<n>/agent-stderr.log` | The agent CLI's stderr, written instead of the job log only at progress level `quiet` |
| `personas.json` | Persona manifest of the personas found in the staged skills (by the rules the `pi` and `codex` runtimes use to discover them), written every run; its path is exported as `FULLSEND_PERSONAS_FILE` to the pre-script, post-script and validation script (see [Configuring with Skills § The persona list file](../guides/user/customizing-with-skills.md#the-persona-list-file)) |
| `skills/<index>/<name>/` | Per-run copies of skills that have per-file overrides, with the overrides applied (see [Overriding single files in a skill](../guides/user/customizing-with-skills.md#overriding-single-files-in-a-skill)) |
| `claude-debug.log`, `pi-debug.log` or `codex-debug.log` | Debug log (when `--debug` is set) |

### metrics.json fields

| Field | Description |
|-------|-------------|
| `runtime` | Runtime that executed the run (e.g. `claude`, `pi`, `codex`, `opencode`) |
| `model` | Model the provider reported using |
| `requested_runtime` | Runtime selected for the run (config file, or a `--runtime`/`FULLSEND_RUNTIME` override) |
| `requested_model` | Model the harness/agent requested |
| `override_source` | Where `requested_model` came from (`--model flag`, `FULLSEND_MODEL`, `FULLSEND_PI_MODEL`, `FULLSEND_CODEX_MODEL`, `<config path> agents.<name>`, `harness`, `default`), suffixed `, remapped by <config path> models.aliases` when a per-repo alias override applied to it |
| `runtime_source` | Where `requested_runtime` came from (`--runtime flag`, `FULLSEND_RUNTIME`, the config file path — suffixed ` agents.<name>` when the agent's entry decided — or `default (config not found)`) |
| `total_cost_usd` | Total inference cost in USD, as reported by the runtime (raw floating-point aggregate across all iterations; no fullsend-side pricing-table fallback). See [Cost data contract](../guides/infrastructure/distributed-tracing.md#cost-data-contract) |
| `cost_status` | Whether the runtime reported the cost in `total_cost_usd`: `reported` when every iteration reported all of it, `partial` when only part was reported (the total covers that part: some iterations, or within an iteration some models, such as a pi sub-agent or fallback model with no price), or `not_reported` for none, when `total_cost_usd` is `0` because no cost was reported (Codex, a Claude iteration stopped before its result, or a pi or OpenCode model with no price, or one priced at $0). A Claude model with no price is `not_reported` too, but its cost in the total is Claude Code's guess at the default model's rate. Absent when no iteration ran. See [Cost data contract](../guides/infrastructure/distributed-tracing.md#cost-data-contract) |
| `token_usage` | Run-level token counts: `input`, `output`, `cache_creation`, `cache_read`, and `reasoning` (always serialized, `0` when none). `input` is uncached input; on the `agent` span, `gen_ai.usage.input_tokens` also includes the two cache counts. Reasoning is separate from output for Codex and the pinned OpenCode version, and included in output for Claude and the pinned pi version. The `agent` span differs: its `gen_ai.usage.output_tokens` includes reasoning on every runtime, as the GenAI convention defines it, and `gen_ai.usage.reasoning.output_tokens` is the breakdown (`gen_ai.usage.reasoning_tokens` is the deprecated key with the same value). Counts can survive interruption even when reported cost is zero. Prefer per-iteration `run-telemetry.jsonl` for pricing; see [Computing dollar cost from token telemetry](../guides/infrastructure/distributed-tracing.md#computing-dollar-cost-from-token-telemetry). |
| `num_turns` | Number of conversation turns |
| `iterations` | Number of agent iterations run; an iteration killed at the budget is not retried (see [Budget and deadline](#budget-and-deadline)) |
| `per_model_usage` | Per-model breakdown, present only when a runtime reports one (today: `pi` with the `Agent` tool enabled, `claude` when Claude Code's result carries `modelUsage`, and `codex` for an agent with registered sub-agent roles or a spawn in its stream). See below |
| `fallback_from` | Models the run moved off, in the order tried, before `model` took over: models the Vertex project did not serve, and on `claude` any model Claude Code's own `--fallback-model` handling left, for example on overload (`claude` and `pi`; see [Claude Code](../runtimes/claude.md#models)). Absent when the first model ran |
| `fallback_reasons` | Why the run moved off each `fallback_from` entry, at the same index: `not_served` when the runner retried because the Vertex project does not serve the model, `claude_code:<trigger>` when Claude Code switched models itself (its `model_fallback` trigger, for example `claude_code:last_resort`). Absent when the first model ran |

#### Per-model usage

A map from model spec to
`{requests, input_tokens, output_tokens, reasoning_tokens, cache_creation_input_tokens, cache_read_input_tokens, cost_usd}`.
`reasoning_tokens` is that model's reasoning share, kept out of `output_tokens` as in `token_usage`;
only `codex` fills it, and it is omitted when zero.
On `pi` the key is the pi model spec (`anthropic-vertex/claude-opus-4-6`); on `codex` it is the
model id codex ran (`gpt-5.6-luna`, or the id after `gateway/`). It exists because a sub-agent's tokens never appear in the parent's
stream: a pi sub-agent is a separate `pi` process, and a codex sub-agent is a separate thread whose
usage codex records only in that thread's rollout. Without it `total_cost_usd` would grow with no
way to attribute it on pi, and the child tokens the runner adds to the totals on codex could not be
attributed to a model.

On `claude` the key is the model id Claude Code reports (`claude-haiku-4-5@20251001`), with one
entry per model that ran, sub-agents included. The token totals come from the result event's
`modelUsage` rather than its `usage` block, because `usage` covers only the top-level loop while
`total_cost_usd` covers sub-agents too; the Claude token totals therefore include sub-agent usage.
Claude Code reports `modelUsage` as a session running total, so a steered or retried session
records its last value rather than adding each result's. `requests` has no counterpart in Claude
Code's result and stays `0`. A result without `modelUsage` keeps the parent-only `usage` totals and
records no breakdown, and an iteration that ends without a result (cancelled at the budget)
contributes to the totals but not to the breakdown, so the invariant below can fall short in those
two cases. The rest of this section describes the `pi` breakdown; `codex` follows it, with the
differences in the last bullet.

- **What folds.** Tokens and cost, from both the parent and every child, summed across retry
  iterations. Each iteration contributes one `requests` for the parent plus one per sub-agent call,
  so `requests` counts inference *episodes*, not HTTP requests.
- **The invariant.** The breakdown sums to the run totals for the five fields an entry has:
  `sum(cost_usd) == total_cost_usd`, and likewise for `input_tokens`, `output_tokens`,
  `cache_creation_input_tokens` and `cache_read_input_tokens`. `reasoning_tokens` is a run-level
  total with no per-model counterpart, so it is outside the invariant. The parent's entry is
  recorded on every iteration of an `Agent`-enabled run, including ones that dispatched no
  sub-agent, which is what keeps the invariant true across a retry.
- **What stays parent-only.** `num_turns` and `tool_calls` are read from the parent's stream and are
  not broken down or added to per model — a child's turns and tool calls are recorded in its own
  session transcript (`transcripts/<agent>-sub<seq>-*.jsonl`; on codex
  `transcripts/<agent>-sub<seq>-<role>.jsonl`, see [Codex › At a glance](../runtimes/codex.md#at-a-glance)) instead.
- A model spec of `unknown` is a pi usage record, or a codex child rollout, that carries no model
  at all; its usage is bucketed there rather than dropped. A dispatch rejected *before* a model was
  resolved writes no record, so it never reaches the breakdown.
- **On codex.** `cost_usd` is `0` in every entry: codex reports no dollar cost, so compare tokens
  there. `requests` counts one per child rollout that reported usage (codex writes one per thread);
  `wait`, `send_input` and `close_agent` calls add none, and a child that errored before its first
  response has no usage and adds no `requests`. A codex iteration that exits non-zero, after a
  failed or interrupted turn, a cancel or a timeout, still counts what its children had recorded
  when the runner read them: codex writes a child's usage as each response completes. After a
  cancel or a timeout the run warns that usage recorded after the read is not counted.
- **Traces.** When an iteration has more than one spec, the same breakdown is exported as
  `usage <model>` children of that iteration's `agent` span, one per entry, so mixed-vendor
  spend is not attributed to the parent in OTLP backends. Filter `fullsend.usage.component`
  to sum billable tokens and cost; the parent `agent` span is the rollup
  (`fullsend.usage.rollup`) and must not be added to the children. Single-model iterations and
  runtimes without `per_model_usage` keep the previous `agent` span. See
  [Per-model usage components](../guides/infrastructure/distributed-tracing.md#per-model-usage-components).

## Budget and deadline

Each agent iteration gets the harness's `timeout_minutes` (30 when it sets none). When the budget
is spent the runner ends the iteration and sweeps the processes the agent left running in the
sandbox, best effort. Before every iteration the runner rewrites `.fullsend/iteration.env` (sourced
last by the sandbox `.env`) with the budget, the kill time, and this iteration's W3C trace context,
on every runtime (claude, pi, codex, opencode):

| Variable | Value |
|---|---|
| `FULLSEND_TIMEOUT_MINUTES` | The budget: the harness's `timeout_minutes`, or `30` when it sets none |
| `FULLSEND_ITERATION_DEADLINE` | Unix time (seconds) at which the running iteration is killed |
| `TRACEPARENT` | W3C trace context of this iteration's **agent** span (not the run-root span that pre/post scripts receive). Runtimes use it to join fullsend traces. An inbound unsampled parent (`-00`) is preserved so runtime export stays suppressed. Empty when telemetry produced no valid span context. Reserved: an `env.sandbox` entry with this name is dropped. |

The full inventory of what the runner injects into the sandbox — these names
included — and of the keys it reserves from `env.sandbox` override is
published as the generated [sandbox environment
contract](../normative/sandbox-env/v1/README.md).

**Example.** A probe that shows both, and what a kill looks like. The agent prints the variables
with its own clock, then sleeps past the budget:

```markdown
# Budget probe (timeout)

Do exactly these two steps with the Bash tool, nothing else. Do not write any output file.

1. Run: `env | grep -E '^FULLSEND_(TIMEOUT_MINUTES|ITERATION_DEADLINE)=' | sort; date +%s`
2. Run: `sleep 600`

Say nothing before step 1. After step 2 finishes, reply with the single word DONE.
```

Its harness is a copy of the review harness with these fields changed. Keep `role` as it is:
the mint issues the agent's token by `role`, which must be one it serves, and never reads `slug`
(an install-time hint for `fullsend github setup`). The probe ran locally without a mint.

```yaml
agent: agents/probe-timeout.md
role: review            # unchanged
slug: probe-timeout
policy: policies/base.yaml
validation_loop:
  script: scripts/validate-output-schema.sh
  schema: schemas/review-result.schema.json
  max_iterations: 2
timeout_minutes: 1
```

```console
$ fullsend run probe-timeout --fullsend-dir "$PROBE" --target-repo "$TARGET" \
    --env-file "$PROBE_ENV" --forge github --no-post-script
```

**What you see.** The agent's first step printed:

```console
FULLSEND_ITERATION_DEADLINE=1788632648
FULLSEND_TIMEOUT_MINUTES=1
1788632601
```

The last line is the agent's `date +%s`: the deadline is 47 seconds ahead of it. The runner's
heartbeat counts down to the same instant. At the budget the runner ends the exec (it records exit
code `-1`), sweeps the processes the agent left running in the sandbox (best effort), extracts what
the agent wrote, and the loop stops after the first iteration:

```console
  ⏳ Agent running (30s elapsed, 30s remaining)
  ⏳ Agent running (1m0s elapsed, 0s remaining)
  ! Agent exited with code -1
    Agent exceeded its budget; terminating its processes in the sandbox
  Terminated 4 stray process(es) left running by the timed-out iteration (200ms)
  ...
  ✗ Validation failed: FAIL: output/agent-result.json not found
  ! Agent timed out (used 1m0s of 1m0s budget) — not retrying
  ...
    Agent runs: 1
    Validation: failed
  ...
Error: agent timed out after 1m0s without completing (timeout: 1m0s)
```

For comparison:

- **Before this rule**, the same harness ran `Iteration 2 of 2`, was killed again, and ended with
  `Agent runs: 2` and `Error: validation failed after 2 iteration(s)`.
- **On `--runtime pi`** the run ends the same way, including the sweep. The pi agent handed the
  probe's commands to a sub-agent, and that child printed both variables with a deadline 45 seconds
  ahead of its clock: children inherit the values.
- **On `--runtime codex`** (`--model openai/gpt-5.6-luna`) the same: both variables printed with the
  deadline 50 seconds ahead, `Terminated 5 stray process(es) left running by the timed-out iteration`,
  one iteration, the same error.
- **A validation failure still retries.** A control agent that exits at once without a usable result
  ran both iterations under `timeout_minutes: 5`; the deadline it printed moved from `1788630695`
  in the first iteration to `1788630719` in the second, five minutes after each start.
- **On the issue or pull request**, the completion status comment shows the run's error text as
  its failure detail, so the timeout is visible without a post-script. The post-script itself is
  skipped on a failed run, as for any other failure.

**Rules.**

- A retry (`validation_loop.max_iterations`) is for output the agent finished but validation
  rejected. An iteration the runner killed is not retried, because the next one would replay the
  same run with the same budget. The run ends with
  `agent timed out after <elapsed> without completing (timeout: <budget>)`.
- "Killed" means: the iteration failed — non-zero exit, or exit 0 with an error reported in its
  transcript — after 90 % or more of the budget. This is the same test the no-loop path has used
  since #5075. An agent that fails deliberately in the last tenth of its budget is reported as
  timed out too, and a late API error does not get a retry.
- A valid result wins. The killed iteration's output is still validated; if the agent wrote a
  result that passes before the kill, the run succeeds.
- An agent that exits early with invalid output is a validation failure and keeps its retry. When
  every iteration fails that way the run ends with `validation failed after N iteration(s)`.
- The kill lands at the deadline or a few seconds after it. Treat the deadline as the hard stop and
  write your result before it.
- The budget ends the agent's exec, not its processes: OpenShell has no per-exec kill by design (an
  exec's processes are not expected to exit with the caller,
  [NVIDIA/OpenShell#3159](https://github.com/NVIDIA/OpenShell/issues/3159)), so the
  runner sweeps the processes the agent left running before it extracts the output, under
  `--keep-sandbox` too. The sweep is best effort, like the one between iterations: a sweep that
  fails prints `Warning: could not terminate stray sandbox processes` and the run continues.
- Child processes inherit both variables. In a pi sub-agent read the deadline, not the budget: the
  deadline is the same wall-clock limit the parent has, while `FULLSEND_TIMEOUT_MINUTES` is the
  parent iteration's whole budget, not the time the child has left.
- Both names are reserved: an `env.sandbox` entry with either name is dropped
  (see [Reserved `env.sandbox` keys](#reserved-envsandbox-keys)). Pre-, post- and
  validation scripts run on the host and do not see them.

**Pacing from a skill.** Read the deadline, not the budget, and keep the arithmetic in two steps —
the sandbox's command scanner blocks a `$( )` substitution nested inside `$(( ))`:

```bash
now=$(date +%s)
remaining=$(( FULLSEND_ITERATION_DEADLINE - now ))
echo "remaining=$remaining"
```

Run under a three-minute budget by a probe agent, about twenty seconds after its start:

```console
remaining=161
```

Skills in the [agents repository](https://github.com/fullsend-ai/agents) that mirror the budget
through a harness `TIMEOUT_SECONDS` variable and their own start time can read
`FULLSEND_ITERATION_DEADLINE` instead; the mirror becomes redundant once a runner with these
variables is deployed.

**If it goes wrong.**

| You see | Meaning | Do |
|---|---|---|
| `agent timed out after 20m0s without completing (timeout: 20m0s)` | The agent was killed at the budget and no iteration produced a valid result. | Raise `timeout_minutes`, or make the agent write its result before `FULLSEND_ITERATION_DEADLINE`. |
| `validation failed after 2 iteration(s)` with `Agent exited with code 0` above it | The agent finished in time; its output failed validation on every iteration. | Read the `Validation failed:` lines and fix the output, not the budget. |
| `Could not export the iteration deadline: exit 1: ...` | The runner could not write the variables into the sandbox. The iteration runs without them; the runner still kills it at the budget. | Usually a non-writable sandbox workspace; a sandbox that died mid-run looks the same. Check the sandbox logs and the image. |
| `clearing stale iteration deadline (iteration N): ...` | The write failed and the previous iteration's file could not be removed either. The run stops rather than let the agent read a stale deadline. | Same as above. |
| `FULLSEND_ITERATION_DEADLINE` unset inside the agent | The agent's shell was started without sourcing `/sandbox/workspace/.env`. | Runtimes that fullsend ships always load it; a custom command must do the same. |

## Kill switch

`fullsend run` reads `kill_switch` from the layered config it loads
(`config.yaml` over `config.base.yaml`). It also reads the config that
runtime selection uses, which can be the sibling `.fullsend/` config when
`--fullsend-dir` has no `config.yaml`. If the switch is on in either, the
run stops before it resolves Vault-backed runner secrets or the harness, and
fails with
`kill switch active; set kill_switch: false in config.yaml to resume`.

Before it stops, the run tries to post that reason as a failure status
comment when `--status-repo` and `--status-number` are set. A Jira-sourced
run posts it on the Jira work item; other runs post it on the issue or pull
request. Like the run's other status comments, this one follows the config
in `--fullsend-dir`, including its `status_notifications`. On GitHub,
`fullsend run` mints the comment's token for the agent name. If that name is
not a mint role, as for a custom agent, the comment is not posted and the
reason stays in the job log.

The dispatch workflows and the Jira poller also check the switch before they
start a run. The check in `fullsend run` stops a run that a pipeline starts
without them.

On GitHub, a job reads the config from the checkout its run started with, so
a switch turned on after the run was dispatched is not in it. With
`--check-default-branch-kill-switch`, which fullsend's reusable workflows pass
on every agent job, the run also reads `kill_switch` from
`.fullsend/config.yaml` over `.fullsend/config.base.yaml` at the head of the
default branch of `GITHUB_REPOSITORY`, with the job's GitHub token
(`GH_TOKEN`, then `GITHUB_TOKEN`, then `gh auth token`). Only `kill_switch` is
read from those files. If the switch is on there, the run stops the same way.
A run already past this check when the switch is turned on keeps running:
cancel it in GitHub Actions.

If that read fails, the run stops too, before Vault and the harness, with an
error that starts `could not read kill_switch from the default branch`. Like
the stop above, it posts that error, with secret values redacted, as a
failure status comment, unless the run was cancelled during the read. The
read fails when:

- a GitHub API request still fails after the client's own retries. A 500 to
  504 response, a timeout or a rate limit gets up to five attempts, never past
  the read's 2-minute limit; any other connection error, such as a refused
  connection or an unknown host, fails at once;
- the token cannot read the repository's contents;
- neither file is on the default branch, which includes a `.fullsend` that is
  a symlink or a submodule there;
- either file is not valid YAML, or `kill_switch` is not a boolean;
- `GITHUB_REPOSITORY` is not `owner/repo`, or `GITHUB_SERVER_URL` names a
  GitHub instance whose API the CLI cannot use (it needs https and
  `GITHUB_API_URL` set to that instance's API).

A stopped run is not retried on its own: re-run it once the cause is fixed.
During a GitHub API outage every agent job that passes the flag stops, and
its failure comment may not post either, which leaves the reason in the job
log only. The flag needs the GitHub forge, and `--offline` cannot be combined
with it. It first ships in the release after v0.59.0, so an older CLI fails on
it with an unknown-flag error, whether that CLI comes from a
`fullsend_version` pin or from a vendored `.fullsend/bin/fullsend` without a
vendored `.defaults/`. Custom workflows and local runs that do not pass it
read only their own config.

## Preflight check

A harness can gate host dependencies before the run starts with a top-level
`preflight_check` field: a literal command that `fullsend run` executes once
per run, before `pre_script` and sandbox creation.

| Aspect | Behavior |
|---|---|
| Form | The value runs verbatim under `sh -c` on the host; it is never fetched or resolved like a script resource |
| When | Once per run, before the pre-script and sandbox creation |
| Timeout | 30 seconds |
| Failure | A non-zero exit or a timeout stops the run before the agent starts: `preflight_check failed: …` or `preflight_check timed out after 30s: …`, with the command text and output redacted |
| Environment | A minimal, credential-safe environment: the host `PATH`, `HOME`, and `TMPDIR`, plus `FULLSEND_DIR` and `PYTHONDONTWRITEBYTECODE`, and the harness's `env.runner` entries except credential-named values |
| Variables | `${VAR}` references expand against the credential-safe preflight environment from the Environment row; a reference that is not present fails the run before the command executes, naming the variable, never its value |

The older nested `validation_loop.preflight_check` runs after the top-level
gate during migration. It is deprecated: `fullsend lint` warns and names the
top-level replacement. See the
[harness reference](../reference/harness-reference.md) for the full contract.

## How a run ends

After the last iteration, `fullsend run` returns an error, and so exits non-zero, in these cases.

| Harness | Run fails when | Error |
|---|---|---|
| With `validation_loop` | No iteration validated and the last one was killed at the budget | `agent timed out after <elapsed> without completing (timeout: <budget>)` |
| With `validation_loop` | No iteration validated | `validation failed after N iteration(s)` |
| Without `validation_loop` | The iteration was killed at the budget | `agent timed out after <elapsed> without completing (timeout: <budget>)` |
| Without `validation_loop` | The agent exited non-zero, or exited 0 with an error reported in its transcript | `agent failed with exit code <code>` |

- With a `validation_loop`, validation is the success gate: an iteration that exits non-zero but
  writes output that validates still succeeds. A failed run skips the post-script.
- Without a loop, a failed agent that was not killed at the budget still gets its post-script when it left a result file of at most
  4 MiB that parses as a JSON object: `FULLSEND_OUTPUT_FILE` from the harness's runner env, or `agent-result.json`.
  The post-script runs with `FULLSEND_AGENT_EXIT_CODE` set, and the run still fails. With no such
  file, the post-script is skipped.
- Without a loop, a behavioral limit (`error_max_turns`, `error_max_budget_usd`) does not fail the
  run, even though the agent exits non-zero. The post-script runs with
  `FULLSEND_AGENT_EXIT_REASON` set so it can report the interruption.
- `<code>` is the `Agent exit code` value in the Results block. It is `1` when the agent exited 0
  but its transcript reported an error.

## Provider profiles in run output

Once the providers exist, the run prints one line per provider the harness uses; a provider the
run skips (for example `openai` when no model needs it) gets no line. Each line names the
profile the provider uses and where it came from: `embedded` for the copy built into fullsend, or
`harness` for a copy listed in `openshell.profiles`. It then lists what that profile permits: each
endpoint's host, protocol and `access` (or the methods its allow rules list), and the binaries
allowlist: a `**/` glob by its base name (`**/gh` as `gh`), an absolute path as written. A profile with more than three endpoints is summarised as
`<n> endpoints: <hosts> (<access values>)`.

```text
    provider github: profile fullsend-github (embedded) -> api.github.com rest read-write, github.com rest read-write; binaries gh, git, node, pre-commit
    provider github-ro: profile fullsend-github-ro (embedded) -> api.github.com rest read-only, api.github.com graphql read-only, github.com rest read-only; binaries gh, node
```

When the run cannot say what a profile permits, the line says so instead:

- `provider <name>: profile <id> (not imported by this run; what it permits is not known to the runner)`
  when the profile is neither built into fullsend nor listed by the harness.
- `provider <name>: profile <id> (harness) could not be read: <error>` when the listed file cannot
  be read or parsed.

A profile is a declaration of what the gateway should allow. Whether the gateway enforces it
depends on the deployment, and the run does not check that. If the harness also mounts a durable
credential file, the run may print a warning before the sandbox starts; see
[durable credentials next to write-capable providers](../reference/harness-reference.md#durable-credentials-next-to-write-capable-providers).

## OpenAI credentials on pi and codex

A `fullsend-openai` provider (`providers: [openai]` on the harness, `openai/<id>` models on pi or codex)
gets its credential from the runner, never from the harness or the sandbox:

| Runner environment | Effect |
|---|---|
| `FULLSEND_OPENAI_AUDIENCE`, `FULLSEND_OPENAI_IDENTITY_PROVIDER_ID`, `FULLSEND_OPENAI_SERVICE_ACCOUNT_ID` | Workload Identity Federation (GitHub Actions only): the run exchanges the job's OIDC token for a short-lived OpenAI token, refreshes it before expiry, and refuses a token whose mapping grants more than model access. All three must be set together; when unset, the `inference.openai` block of `config.yaml` (written by `fullsend github setup --openai-*`) supplies them — except on a machine without a GitHub OIDC endpoint where `OPENAI_API_KEY` is set, which then wins. |
| `OPENAI_API_KEY` | Static key for local runs, or CI when supplied by the `FULLSEND_OPENAI_API_KEY` repository secret (used only when the three above are unset). In harness YAML, `env.sandbox` and provider definitions `${OPENAI_API_KEY}` expands to the empty string (like the other runner-only variables), and it is never passed to pre/post scripts; the sandbox sees only the gateway placeholder. On GitHub Actions the runner warns about the static key and recommends WIF. In a GitLab CI job it reports the key as a [CI/CD-variable credential](../contributing/gitlab-role-credentials.md#provider-credentials-from-cicd-variables). |

A bare provider name that fullsend ships (`openai`, `github-ro`, `vertex-ai`, and the others listed
in [`agent new`](agent.md#what-gets-written)) resolves to the
definition and profile built into fullsend, locally and in CI, with nothing on disk. These names
and their `fullsend-<name>` profile ids are reserved: a harness that still uses its own copy under
one gets a warning and keeps the copy for now, and a later release rejects it. `fullsend-openai` is
already rejected, and so is `fullsend-jira` when the run mints the Jira token. A profile id made of
`fullsend-jira-` and 12 hex digits is reserved for the per-site copy `fullsend run` renders, and is
rejected in every mode. Give repository-specific providers and profiles their own names.

Both paths create a provider named after the run and remove it when the run ends. Setup and
troubleshooting: [OpenAI Workload Identity](../guides/infrastructure/openai-workload-identity.md).

## Jira access token in the sandbox

The builtin `jira` provider (`providers: [jira]`, profile `fullsend-jira`) gives the sandbox
read-only Jira access as `JIRA_TOKEN`. The runner environment picks the mode:

| Runner environment | What `fullsend run` does |
|---|---|
| `FULLSEND_JIRA_TOKEN` set | Creates the provider from that static token, like any provider. No minting or refresh. |
| `FULLSEND_JIRA_TOKEN` unset or empty, `FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET` both set | Mints a service account's OAuth 2.0 access token, gives it to a provider named after the run, refreshes it before it expires, keeps the current placeholder in `/sandbox/fullsend-jira/token`, and deletes the provider when the run ends. Through the API gateway (`api.atlassian.com`), the provider reaches only the site in `connections.jira.base_url` (or legacy `tracker.jira.base_url`). The run fails before minting when it cannot resolve that site's cloud ID: no `connections.jira.base_url` (or `tracker.jira.base_url`), `--offline`, a failed lookup, or a custom `connections.jira.api_url` (or `tracker.jira.api_url`). The client secret never reaches a provider value or the sandbox. |
| Only one of the two client variables set | Fails the run. |

See
[Read-only Jira access from the sandbox](../guides/user/jira-integration.md#read-only-jira-access-from-the-sandbox-jira-provider).

## Jira origin in fix runs

For a `fix` run, selecting the built-in `jira` provider also requires a
valid Jira-origin record in the live PR/MR description. The gate applies to
the `fix` agent and to any harness derived from it under another name, which
Fullsend recognizes by its effective or inherited agent definition
(`agents/fix.md`). The
harness role is not used: code runs share the `coder` role and keep their
existing Jira-source behavior, as do triage runs.
Fullsend reads the record through the forge client before provider
creation, verifies its HMAC against the exact forge, repository and PR/MR
number, checks that the change is same-repository and the Jira site matches
the configured connection, and removes the Jira provider when the origin is
absent, unsigned, invalid, ambiguous, or unavailable. A description marker
without a valid signature is only an untrusted hint and cannot authorize Jira
access. On a forge that has no
origin lookup (for example Forgejo) the lookup never runs and the Jira
provider is always removed. Composition retains base-agent definitions even when a derived harness
replaces the prompt file. Unrelated custom agents keep their existing policy. The fix run's source and
status target remain on the code forge.

Jira-enabled fixes apply the stricter of the forge and Jira settings in
`progress.by_source` and `artifacts.by_source`. CI carries the artifact
decision from before sandbox startup in a host-only policy file; it does
not infer access from agent output or reread the PR marker afterward.
Required Jira metadata discovery and initial OAuth token failures stop
the run before the agent starts.

The managed GitHub fix workflow checks origin before forwarding Jira
secrets. The GitLab runner removes its inherited Jira credentials from a
fix launch without an available origin. Both use:

```bash
fullsend resolve-fix-jira-origin --repo acme/api --pr 42 \
  --forge github --fullsend-dir .fullsend
```

`--repo` must be `owner/repository` for GitHub; GitLab also accepts nested
group paths such as `group/subgroup/project`. Other shapes are argument errors.
Invalid repository arguments report the required format for the selected
forge. This command needs the forge read credential, not a Jira credential.
`--base-url` selects a trusted forge instance. It returns JSON with a
`status`, and only an `available` result includes `source`, `key`, and
`url`. Lookup or configuration failures return `unavailable`; they never
enable Jira access. Argument errors exit non-zero. The runtime rechecks the
live description, so the workflow result is not an authorization override.

The marker is the single signed `fullsend:work-item` HTML comment under the last
exposed `### Post-script verification` heading, as written by the code
agent's runner-side post-script. Its JSON contains `source`, `key`, `url`, and
`signature`. The signature binds the forge, repository, PR/MR number, source,
key and URL. The `url` ends in `/browse/<key>`; for a Jira site with a context path,
such as `https://jira.example.com/jira`, the path must be exactly the
configured base path followed by `/browse/<key>`. HTTPS URLs may include an
explicit port. An omitted port and `:443` identify the same site; other ports
must match the trusted connection exactly. Empty or out-of-range ports are
invalid. Examples in Markdown code are ignored. The canonical configuration
resolver supports legacy `tracker.jira` and explicit `connections.jira`,
including their base/overlay composition.

Inside the fix sandbox, the reserved `FULLSEND_JIRA_ORIGIN` environment
variable holds the lookup result as JSON. This release reserves the name,
including case variants; rename any custom use before upgrading. See the
[migration guidance](../reference/harness-reference.md#reserved-envsandbox-names)
for ordinary harnesses, configuration overrides, and runner-secret bundles.
An `available` result identifies
the issue the shared Jira skill should read. Other statuses describe why
Jira is not enabled. The variable contains identity metadata only; no Jira
description, comments, or real credentials are staged into it. The companion
fix-agent harness and procedure must consume this variable; the platform
change alone does not make older agents read Jira requirements.

Configure `FULLSEND_JIRA_ORIGIN_HMAC_KEY` as a secret for both GitHub Actions
and GitLab CI/CD. Use a random value with at least 32 bytes of entropy, and
keep the same value for the code-run signer and fix-run verifier. The managed
GitHub workflow passes it only to the code and fix actions; the GitLab runner
uses the protected CI/CD variable. Missing or mismatched keys disable Jira
access for fix runs. Rotate the key by coordinating the signer and verifier;
existing signatures stop validating after rotation.
Previously created Jira-origin PRs with unsigned markers remain ineligible
until a Jira-sourced code run with the updated post-script replaces the marker
with a signed record.

Use a Fullsend CLI containing `resolve-fix-jira-origin` when deploying the
updated workflows and companion fix harness. An explicitly enabled provider
still requires working Jira credentials; existing static-token and OAuth
setup applies.

<a id="inference-gateway-credentials-on-pi"></a>
<a id="inference-gateway-credentials-on-pi-and-codex"></a>

## Inference gateway credentials on pi, codex and Claude Code

A pi run that resolves a `gateway/<id>` model, for the parent or a configured sub-agent, uses the
`inference.gateway` block of `.fullsend/config.yaml`
([config reference](../reference/config-reference.md),
[ADR 0137](../ADRs/0137-inference-gateway-credential-route.md)). When the block is complete and the
run has a forge OIDC endpoint (a GitHub Actions job with `id-token: write`), the runner:

- fetches the job's OIDC assertion for the block's `audience` and puts it behind a provider named
  after the run, with a per-host egress profile for the gateway, in addition to every other
  provider;
- checks after sandbox creation that the sandbox policy reaches the gateway host only through an
  inspected route, and deletes the sandbox if it does not;
- seeds the provider's placeholder into a runner-owned token file before the agent-writable `.env`
  is loaded, and refreshes the assertion before each token's own `exp`, re-seeding the file;
- removes the provider when the run ends (or expires it in place under `--keep-sandbox`).

A failure at any step fails the run; the route never falls back to another credential. With no
block, or without an OIDC endpoint, the runner adds nothing, so a harness that loads the extension
as a plugin keeps working.

With `auth: api-key` in the block
([ADR 0138](../ADRs/0138-inference-gateway-api-key-credential-mode.md)), the runner reads the
gateway key from `FULLSEND_INFERENCE_GATEWAY_API_KEY` (a forge secret, or the local environment)
instead of fetching an assertion. It puts the key behind the same provider, egress profile and
guards, with no refresh and no re-seed. The block then applies on local runs too. A missing key
fails the run. The mode relies on a long-lived secret, so the run log warns about it; prefer
`oidc` when the gateway supports it. Check a block with
[`fullsend inference gateway status`](inference.md#inference-gateway-status).

A codex run whose model is `gateway/<model>` uses the same route, credential modes and guards. The
token file is codex's `gateway-token`, which the runner-owned `fullsend-gateway` provider's
`auth.command` re-reads. The run needs no `openai` provider. See
[Codex › Models through an inference gateway](../runtimes/codex.md#models-through-an-inference-gateway-experimental).

**Claude Code.** A claude runtime run whose own model is `gateway/<id>` uses the same block, provider
and refresh. The runner exports the gateway URL (the origin plus its path prefix, if `url` has one) as
`ANTHROPIC_BASE_URL`, passes `<id>` to
`--model`, and skips the Vertex credential checks. The credential reaches Claude Code through an
`apiKeyHelper` that re-reads the re-seeded token file in the `oidc` mode, or as an
`ANTHROPIC_AUTH_TOKEN` placeholder in the `api-key` mode. Both are sent as `Authorization: Bearer`,
as on pi. An `api-key` block that sets `messages_auth_header: x-api-key`
([ADR 0142](../ADRs/0142-inference-gateway-x-api-key-header-for-messages-models.md)) instead gets an
`ANTHROPIC_API_KEY` placeholder, sent as `x-api-key` only, and pi `anthropic-messages` models send
`x-api-key` too. The per-host egress profile is a Claude Code rendering that admits only
`POST <prefix>/v1/messages` and `POST <prefix>/v1/messages/count_tokens` (`<prefix>` is empty for a
bare origin). Claude Code has no plugin-carried
setup, so a `gateway/` model without a block that applies (no block, or an `oidc` block on a run
without an OIDC endpoint) is an error. Details:
[Claude Code § Inference gateway route](../runtimes/claude.md#inference-gateway-route).

## GitLab role identity

On `--forge gitlab` (or when `GITLAB_CI=true`), `fullsend run` does not mint a GitHub App token. It selects a registered GitLab role credential via `gitlabroles.SelectAgent` and exports `GITLAB_TOKEN` from that CI/CD variable. Poller/Analyst/Coder (or a registered custom role) is required unconditionally. A missing role secret fails closed; there is no shared-token fallback and no fallback to a directly-set `GITLAB_TOKEN`. Unregistered custom agents fail closed. Analyst jobs do not receive `PUSH_TOKEN`. A Coder identity cannot approve a merge request.

The GitLab URL is the first one set of `FULLSEND_GITLAB_URL`, `GITLAB_API_URL` and `CI_SERVER_URL`. A *provider profile* is an OpenShell file that names a credential and the hosts it may be sent to. The GitLab credential profile is bound only to the GitLab host and port: every imported provider profile that issues `GITLAB_TOKEN` is limited to the host and port of that URL. In scaffolded GitLab CI agent jobs, the job script sets `FULLSEND_GITLAB_URL` from `CI_API_V4_URL` before `fullsend run`, so a value you set there is not used.

**Upgrading.** These GitLab setups need a change:

| Who is affected | What you see | What to do |
|-----------------|--------------|------------|
| Local `--forge gitlab` runs that set none of `FULLSEND_GITLAB_URL`, `GITLAB_API_URL` or `CI_SERVER_URL` | The run stops: `cannot determine the GitLab forge host: ...` | `export FULLSEND_GITLAB_URL=https://gitlab.example.com`, or `https://gitlab.com` on gitlab.com |
| Runs whose GitLab URL is `http://` for a host other than `localhost`, `127.0.0.1` or `::1` | The run stops: `GitLab forge URL from <variable> must use https ...` | Use the https URL, for example `export FULLSEND_GITLAB_URL=https://gitlab.example.com` |
| Custom provider profiles with YAML merge keys (`<<`), alias keys, duplicate keys or more than one document | The run stops: `binding GitLab forge host to provider profiles: ...` | Write each key out once, with one document per file. |
| Agents that call GitLab under a host name other than the URL's | No stop. Calls to the other host no longer get `GITLAB_TOKEN`. The run log lists the hosts removed: `GitLab credential profile "<id>" narrowed to gitlab.example.com:443; removed: ...` | Call GitLab at the URL's host and port. |

The run stops before setup when:

- the GitLab URL has no host, or is not https (other schemes only for `localhost`, `127.0.0.1` or `::1`);
- no GitLab URL is set and an imported provider profile issues `GITLAB_TOKEN`;
- an imported provider profile uses YAML merge keys, alias keys, duplicate keys or more than one document.

For the exact errors and fixes, see [Self-Hosted GitLab Instances](../guides/getting-started/configuring-gitlab.md#self-hosted-gitlab-instances). For the credential contract, see [GitLab Role-Credential Contract](../contributing/gitlab-role-credentials.md).

## GitHub servers other than github.com

When `GITHUB_SERVER_URL` names a GitHub server other than github.com, such as GitHub Enterprise Server or a GitHub-compatible API, `fullsend run` points the sandbox's GitHub access at that server. The Actions runner sets `GITHUB_SERVER_URL` for every job, so no configuration is required. On github.com or when the variable is unset, nothing changes.

- **Provider profiles.** Every imported provider profile that issues `GH_TOKEN` also gets an endpoint for the server's host and port. Each one is cloned from one of the profile's `api.github.com` or `github.com` endpoints, keeping its protocol, access and enforcement. GraphQL moves to `/api/graphql`, where GitHub Enterprise Server serves it. The clones leave out the github.com endpoint's `ports` and `allowed_ips`. If `api.github.com` and `github.com` specify different access for the same protocol and path, the clone takes the read-only one. Endpoints the profile already names for the server are not added again, and source files are never modified. As with GitLab, the run stops if an imported provider profile uses YAML merge keys, alias keys, duplicate keys or more than one document.
- **Sandbox `.env`.** The runner writes `GH_HOST` (the server's host, plus `:port` when it is not 443) and `GH_ENTERPRISE_TOKEN="${GH_TOKEN}"`. On such a host, `gh` reads its token from `GH_ENTERPRISE_TOKEN`, not `GH_TOKEN`. `GH_ENTERPRISE_TOKEN` holds the same OpenShell placeholder as `GH_TOKEN`, so the real token still never enters the sandbox. Both are runner-owned, so `env.sandbox` cannot override them.
- **OIDC.** The gateway and OpenAI WIF routes also accept the server's own host and port as the Actions token service (`ACTIONS_ID_TOKEN_REQUEST_URL`). An inference gateway reached this way must trust that server's OIDC issuer.

The server URL follows the rule the GitHub API client uses: `https`, no userinfo, path, query or fragment. A URL that breaks this rule leaves the run on github.com. GHE.com (`*.ghe.com`) is not bound: `gh` calls `api.<host>` there and reads `GH_TOKEN`.

## Agent definitions from a Forgejo instance

By default a built-in agent that `config.yaml` does not register with a `source:` (triage, code, review, …) is fetched from `fullsend-ai/agents` on GitHub. A Forgejo installation can instead host these agent definitions in a repository on its own Forgejo instance. Set these environment variables:

| Variable | Meaning |
|----------|---------|
| `FULLSEND_FORGEJO_URL` | Base URL of the Forgejo instance. It may include a path prefix. Must use `https`; plain `http` is accepted only for a loopback host such as the local development stack. |
| `FULLSEND_FORGEJO_AGENTS_REPO` | `owner/repo` of the agent-definition repository on that instance. Default: `fullsend-ai/agents`. |
| `FULLSEND_FORGEJO_AGENTS_REF` | Full commit SHA (40 or 64 lowercase hex characters) the definitions are pinned to. Branches, tags and abbreviated SHAs are rejected. |
| `FORGEJO_TOKEN` | Optional API token for the instance. Without it, the repository is read anonymously, which is enough for a public repository. |

Once any of the first three variables is set, built-in agents resolve only from this source. If the configuration is incomplete or invalid, or the file cannot be read, the run fails with an error. It never falls back to GitHub. The harness, its relative companion files (agent prompt, policy, scripts) and its skill and plugin directories are all read at the pinned commit. Forgejo's git data API addresses them by object ID, so a branch named like the commit cannot stand in for it, and every file is checked against its git object ID. Symlinks and submodules are refused, and directories are bounded like git sparse checkout. The token is sent only to the configured instance, and the client does not follow redirects.

Source checks still apply. Files are recorded under Forgejo raw URLs: `<FULLSEND_FORGEJO_URL>/<owner>/<repo>/raw/commit/<sha>/<path>`. These URLs must be admitted by `allowed_remote_resources`. The Forgejo host is not one of the default prefixes, so add `<FULLSEND_FORGEJO_URL>/<owner>/<repo>/raw/` to `config.yaml`. Content is cached by SHA-256 and recorded in the fetch audit log. In offline mode, the pinned URLs resolve from the cache. `fullsend lint`, `fullsend dispatch --route` and the eval measurement manifest lookup use the same source.

## Forgejo runs

On `--forge forgejo` (or in a Forgejo Actions job, where the runner sets
`FORGEJO_ACTIONS` or `GITEA_ACTIONS`), `fullsend run` uses the job's own
Forgejo token and the configured Forgejo instance. It does not mint a token or
read a GitHub token:

| Variable | Meaning |
|----------|---------|
| `FORGEJO_TOKEN` | Required. The job's automatic run token. Pass it to `fullsend run` as `FORGEJO_TOKEN`. A provider whose credential references `${FORGEJO_TOKEN}` hands it to the sandbox as an OpenShell placeholder, like `GITLAB_TOKEN` on GitLab. |
| `FULLSEND_FORGEJO_URL` | Required. Base URL of the Forgejo instance, the same variable that [agent definitions from a Forgejo instance](#agent-definitions-from-a-forgejo-instance) read. Must use `https`; plain `http` is accepted only for a loopback host. |

Before `forgejo` existed, a Forgejo runner was detected as `github` because it
sets `GITHUB_ACTIONS`. To keep that behavior, pin it with `--forge github` or
`forge: github` in `config.yaml`.

On a Forgejo run:

- **No mint and no GitHub token.** `mint_url`, `--mint-url` and
  `FULLSEND_MINT_URL` are ignored, and the pre-script and post-script are not
  reminted. Remote resource fetches use no GitHub token unless `--git-token`
  is given. In a Forgejo job, `GITHUB_TOKEN` holds the Forgejo token, so it is
  not sent to GitHub.
- **Sandbox access.** The instance's host and port are added to the sandbox
  egress allowlist. A provider profile, `fullsend-forgejo-forge`, is generated
  for that host and port. It carries no credential.
- **Token binding.** Every imported provider profile that issues
  `FORGEJO_TOKEN` must name only the instance's host and port, as one
  endpoint. Unlike GitLab profiles, these profiles are not narrowed: a profile
  that names another host stops the run.
- **Operations Forgejo does not support yet.** Status comments are turned off
  with the warning `Status notifications disabled: status comments are not
  supported on the forgejo forge yet`. `fullsend reconcile-status --forge
  forgejo` exits with the same error. `reconcile-status` resolves its forge
  like `fullsend run`: `--forge`, then `forge:` in the `config.yaml` under
  `--fullsend-dir`, then the CI environment variables, so a `forge: forgejo`
  setting in `config.yaml` also makes it exit with that error. The
  `dummy-playback` runtime keeps its place in the playlist locally instead of
  in a tracking comment.

The run stops before any sandbox is created when:

- `FORGEJO_TOKEN` is unset or blank: `FORGEJO_TOKEN is not set: ...`;
- `FULLSEND_FORGEJO_URL` is unset: `FULLSEND_FORGEJO_URL is not set: ...`;
- the URL is not https (except for a loopback host), includes credentials, a
  query or a fragment, or its host is not a concrete hostname or IP address;
- an imported provider profile issues `FORGEJO_TOKEN` on another host or port:
  `binding FORGEJO_TOKEN to the Forgejo instance: ...`.

A harness with a `forge:` block must declare a `forgejo:` entry to run on
Forgejo. Otherwise the run stops with `forge platform "forgejo" not
configured`.

## GitHub Packages credentials

On GitHub Actions, `fullsend run` copies the pre-mint `GH_TOKEN` (the job's workflow token) to
`GH_WORKFLOW_TOKEN` before replacing `GH_TOKEN` with the minted App token. When `GH_TOKEN` is
unset or empty it copies the pre-mint `GITHUB_TOKEN` instead. Provider
credentials may expand `${GH_WORKFLOW_TOKEN}`; every other harness `${}` site refuses it, and
pre/post/validation child environments never receive it. Outside Actions the variable is not
derived from a local PAT — a caller may set it explicitly. `GH_TOKEN`,
`GITHUB_TOKEN`, `GH_ENTERPRISE_TOKEN`, `GITHUB_ENTERPRISE_TOKEN` and
`PUSH_TOKEN` still receive the minted App identity.

The runner itself also reads `GH_WORKFLOW_TOKEN` for one purpose besides provider credential
expansion: before it creates the sandbox, on GitHub Actions, when the harness `image:` is on
`ghcr.io`, it pulls the image with the token through Podman (a run-scoped auth file in a private
temporary directory, removed after the pull), so the image can be a private package. Only the
shipped code and fix workflows grant `packages: read`, so a private image works on code and fix
harnesses; on other agents a private image is denied and sandbox creation fails. The package must also
allow Actions access from the repository. If the pull fails, the runner logs a warning and the
OpenShell gateway attempts its own unauthenticated pull, so public images keep working. On GitLab CI
the runner pulls an image on the instance's container registry (`CI_REGISTRY`) the same way, with the
job's `CI_REGISTRY_USER` and `CI_REGISTRY_PASSWORD`. For images on other registries the runner adds
no credentials. See
[Extending the sandbox image](../guides/user/customizing-agents.md#extending-the-sandbox-image).

Every mint sets `GH_TOKEN`, `GITHUB_TOKEN`, `GH_ENTERPRISE_TOKEN` and
`GITHUB_ENTERPRISE_TOKEN` to the minted token, even when the caller workflow
did not export them. `gh` reads `GH_TOKEN` and `GITHUB_TOKEN` for `github.com`
and `*.ghe.com`, and `GH_ENTERPRISE_TOKEN` and `GITHUB_ENTERPRISE_TOKEN` for
any other host (GitHub Enterprise Server), so `gh` calls made after the mint
use the minted token on every host. When the mint is cleaned up, each one goes
back to the value it held before that mint, or is unset if it was unset. A
caller workflow that exports any of these variables for its own pre- or
post-script therefore gets the minted App token in that variable, not the job
token.

Host-side scripts (pre/post and validation) also no longer inherit `JIRA_TOKEN`,
`JIRA_USER_EMAIL`, `FULLSEND_JIRA_TOKEN`, `FULLSEND_JIRA_EMAIL`,
`FULLSEND_JIRA_CLIENT_ID`, `FULLSEND_JIRA_CLIENT_SECRET`, or the OTLP
collector headers (`OTEL_EXPORTER_OTLP_HEADERS` and
`OTEL_EXPORTER_OTLP_*_HEADERS`) from the `fullsend run` process environment. A script
receives one only when the harness declares it under `env.runner`; see
[`env.runner`](../reference/harness-reference.md#field-details) in the harness reference.
The bot-role helper settings `FULLSEND_BOT_ROLE_URL`,
`FULLSEND_BOT_ROLE_TOKEN` and `FULLSEND_ENTITY_ID` are denied the same way,
with one difference: `fullsend run` exports them directly to pre- and
post-scripts when the bot-role helper runs — a run with no mint URL or no
Actions OIDC environment exports none of the three, and a run with both but
no resolvable GitHub entity exports the URL and token without
`FULLSEND_ENTITY_ID` — and harness-supplied `env.runner` values for them
are dropped, so a script never receives a caller-chosen helper endpoint,
token or entity
(see [Resolving a comment's bot role](../guides/user/bring-your-own-agent.md#resolving-a-comments-bot-role)
and the delivery rules in the [harness field reference](../reference/harness-reference.md#field-details)).
`FULLSEND_JIRA_EMAIL` is optional: an `env.runner` reference to it does not fail when it is
unset, and the entry is omitted rather than passed empty. The OAuth client credentials
`FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET` are optional the same way, and
`FULLSEND_JIRA_TOKEN` is optional while the complete pair is mapped under `env.runner` — a pair
present only in the `fullsend run` process environment reaches no script and does not count —
or when all three conditions hold: the run's source is not Jira, the harness does not opt in
to Jira filing, and the run is not a retro run with a Jira issue `ORIGINATING_URL`. A Jira issue
URL alone does not require credentials for other roles. The filing opt-in is either a
`FULLSEND_TRACKER: jira` declared in `env.runner` (or the deprecated top-level `runner_env`),
which always counts, or one
inherited from the environment the scripts receive, such as a GitLab project CI/CD variable. An
inherited opt-in counts only when the harness also maps a Jira credential under `env.runner`: an
entry for `JIRA_TOKEN`, `FULLSEND_JIRA_CLIENT_ID`, or `FULLSEND_JIRA_CLIENT_SECRET`. A harness
that maps no Jira credential is not gated by an inherited `FULLSEND_TRACKER=jira`, so a
workflow- or GitLab-project-level variable does not make the token required for an unrelated
agent. The filing opt-in checks the script environment, so the credential must be mapped under
`env.runner` as `JIRA_TOKEN` (or as both `FULLSEND_JIRA_CLIENT_ID` and
`FULLSEND_JIRA_CLIENT_SECRET`); a `FULLSEND_JIRA_TOKEN` entry on its own does not satisfy it,
and a value present only in the `fullsend run` process environment never reaches the
pre-script. A harness with the retro role (`role: retro`, the field dispatch
keys its Jira credential forwarding on) that also sets `RETRO_MODE: summary_only` files no
issue on a run that originates from the forge and is not treated as a filing opt-in, so it needs
no credential there and its `${JIRA_BASE_URL}` reference resolves empty as well; a run that
started from a Jira issue (a Jira-originated run, or one whose
`ORIGINATING_URL` is a Jira issue URL) still posts its summary back to that issue and keeps the
credential required, in `summary_only` and every other mode alike. These retro rules — the
`summary_only` exemption, the `JIRA_TOKEN` script name and the Jira-issue `ORIGINATING_URL`
shape — mirror the host-side retro scripts in the
[fullsend-ai/agents](https://github.com/fullsend-ai/agents) repository, verified at
`fullsend-ai/agents@a2fd74b89d9965bd6b20471f7cc8c81015e64486` (`forge_parse_originating_url`,
`forge_require_token`, `jira_auth_select` and `scripts/pre-retro.src.sh`, 2026-12-09). The
agents repo releases on its own schedule, so a later change there to the URL shape, the auth
names or the guards `summary_only` skips must be mirrored in this validation; #10258 tracks a
contract test that runs the real scripts against the gate. See
[Jira repository secrets in agent runs](../guides/user/jira-integration.md#jira-repository-secrets-in-agent-runs).

Repo-level setup (provider, profile, `~/.npmrc`, code/fix overlays):
[Private registries and GitHub Packages](../guides/user/customizing-agents.md#private-registries-and-github-packages).

## Reserved `env.sandbox` keys

`fullsend run` drops reserved names from `env.sandbox` instead of exporting
them into the sandbox. Matching is case-insensitive. It warns twice:

- When the harness loads, one warning names every reserved key:
  `N env.sandbox key(s) are reserved and will be dropped instead of exported into the sandbox: ...`
- As it writes the sandbox environment, one stderr line per key:
  `WARNING: env.sandbox key "NAME" is reserved (runner infrastructure or security deny-list); skipping`

A reserved name in the `harness:` block of an `agents:` entry fails the run
instead, in `env.runner` as well as in `env.sandbox`.

`fullsend lint` also reports the load-time warning, and
`fullsend lint --strict` exits non-zero on it. `fullsend lock` prints the
load-time warning when it composes a harness. A current lock entry is not
composed; run `fullsend lock <agent> --update` to check its keys. `lock` composes
without event context, so a key added by an overlay
guarded on `event` is reported only by `fullsend run`. The reserved names are
listed in [Harness Field Reference § Reserved `env.sandbox`
names](../reference/harness-reference.md#reserved-envsandbox-names); where
blocked proxy and certificate settings go instead is in [Migrating proxy and
certificate
settings](../reference/harness-reference.md#migrating-proxy-and-certificate-settings).

## Runner secrets

`fullsend run` reads a JSON object of name → value for host-side scripts
([ADR 0136](../ADRs/0136-runner-secrets-through-one-stored-secret.md)) from one of two variables:

| Runner environment | Effect |
|---|---|
| `FULLSEND_GITHUB_RUNNER_SECRETS_FILE` | Path to a file holding the object. The composite action writes the `FULLSEND_GITHUB_RUNNER_SECRETS` secret to a mode 0600 file and passes only this path. `fullsend run` deletes the file as soon as it has read it, even when the content is invalid, so for a local run point it at a copy. An empty value means no bundle. |
| `FULLSEND_GITHUB_RUNNER_SECRETS` | The object inline. Use it for local runs only: in CI the value would stay readable in `/proc/<pid>/environ` for the life of the process. |

Set one or the other; both set is an error. `fullsend run` removes both variables from its environment before it starts any child process.

The bundle, and the standalone `JIRA_TOKEN` and OTLP header secrets, can instead be resolved from Vault when the layered config selects a Vault connection through `connections` and `secrets` ([ADR 0155](../ADRs/0155-configure-vault-backed-runner-secrets.md); see [config reference § `connections`](../reference/config-reference.md#connections)). A Vault-supplied bundle replaces the native one, so `fullsend run` does not require the native bundle to be valid then. An explicit Vault selection fails closed rather than falling back to the native value.

Rules and setup: [harness reference § `env.runner`](../reference/harness-reference.md#field-details).

## Related

- [Running Agents Locally](../guides/user/running-agents-locally.md) for a step-by-step walkthrough
- [Runtimes](../runtimes.md) for runtime selection and capabilities
- [CLI internals](../guides/dev/cli-internals.md) for the full command tree
