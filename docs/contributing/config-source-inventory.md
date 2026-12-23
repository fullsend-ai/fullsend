# Configuration source inventory

Working inventory for aligning layered configuration with
[ADR 0069](../ADRs/0069-ready-made-configuration-presets.md). A central
baseline belongs in `.fullsend/config.base.yaml`. A repository override
belongs in `.fullsend/config.yaml`. This list records, for each value a
person can set, where it can be set today, which source wins, and whether
the base file should be allowed to carry it.

The target order, from the configuration alignment work, is:

1. CLI flag for one run
2. `.fullsend/config.yaml`
3. `.fullsend/config.base.yaml`
4. Environment or repository variable, kept so older workflows and binaries still run
5. Compiled default

This order does not apply to `runtime`, `agents[].model`, and
`agents[].effort`: Accepted [ADR 0091](../ADRs/0091-per-agent-runtime-model-effort.md)
already decided flag > `FULLSEND_*` env > the agent's `agents:` entry >
repo-wide `runtime:`/harness > default for exactly those three fields —
environment stays above the file. The "Wins today" cells for those rows
describe that accepted order, not a bug. Moving them under the order
above would need an ADR amendment, not a code change.

File merge rules for values that already have a YAML field are in the
[layered config reference](../guides/infrastructure/layered-config-reference.md).
This page does not repeat those rules. It records which source wins before
the accessor runs.

## How a workflow run gets a value

Two paths run side by side.

**The binary reads the layered files.** `fullsend run` loads
`config.yaml` over `config.base.yaml` through accessors. For runtime,
model, and effort it consults that result only after the CLI flag and the
`FULLSEND_*` environment variables are empty
(`resolveRunOverrides` in `internal/cli/run_overrides.go`).

**The workflow injects a copy.** `github setup` writes mint URL, inference
region, project id, WIF provider, and the review client id into the
layered files and also into repository variables and secrets, because
current workflow templates still read the variables
(`internal/cli/github.go`). Caller workflows pass `vars.FULLSEND_MINT_URL`
and `vars.FULLSEND_GCP_REGION` into the reusable workflow. Runtime, model,
and effort do not come from `github setup`: `setup-agent-env.sh` copies
its own separate allowlist of `FULLSEND_*` repository variables into the
job environment. The OpenAI Workload Identity variables come from a
separate opt-in step, `fullsend inference openai import --variables`.
Dispatch steps in `reusable-dispatch.yml` also `yq` `.fullsend/config.yaml`
directly and do not read `config.base.yaml`.

A value set only in the base file is invisible to a reader that looks at
the repository variable or at `config.yaml` alone.

## Decision words

| Decision | Meaning |
|---|---|
| Already layered | The Go accessor uses overlay, then base, then the compiled default. No workflow variable overrides it. |
| File should win | A file field exists. Change the binary so the file beats the variable. Keep the variable as a fallback when the file leaves the field unset. Stop passing the workflow flag only after released binaries read the file. |
| Layer the direct read | The Go accessor is layered, and a workflow script still reads `config.yaml` alone. Teach that script the merged value before a base-file setting can take effect. |
| Add a file field | The value is configuration and has no YAML field. Add one, then apply "file should win". |
| Leave as a variable or secret | A file must not carry it. The reason is on the row. |

"Base file?" is yes when a central admin should be able to push the same value to every repository through `config.base.yaml`.

## File fields the Go accessor already layers

These fields live on `perRepoConfig` in `internal/config/config.go`. Unset means fall through to the base file, then to the compiled default. No `setup-agent-env.sh` allowlist entry and no reusable-workflow input overrides them.

| Setting | Controls | Set from | Wins today | Read by | Decision | Base file? |
|---|---|---|---|---|---|---|
| `version` | Config schema version | Overlay, base, compiled `"1"` | Overlay, then base, then `"1"` | Config loader | Already layered | No. It is the schema version, not an admin policy. |
| `forge` | Hosting platform (`github`, `gitlab`, or `forgejo`) | `--forge`, overlay, base, compiled empty (GitHub) | `--forge`, then overlay, then base. If still empty, CI detection (`FORGEJO_ACTIONS`/`GITEA_ACTIONS`, then `GITHUB_ACTIONS`, then `GITLAB_CI`) fills it; outside CI it can stay empty | CLI | Already layered. The flag is a one-shot override and stays first. | Yes, when a fleet is single-forge. |
| `allowed_remote_resources` | URL prefixes agents may fetch | Overlay, base, compiled fullsend and agents prefixes | Accessor-level: overlay union or deny-all, then base, then the compiled prefixes. Commands (`run`/`lint`/`lock`, harness dispatch, `dispatch --route`, Jira poll, agent set/add/update/remove) ensure fullsend's default prefixes on top of a non-empty result; `Validate()` callers (`github setup` re-runs, `repos install`) and managed `repos.yaml` validation admit the same shapes through `perRepoConfig.Validate`/`ValidateMergedManaged` (`config_base` preset validation parses the preset standalone — preset list plus the defaults, no overlay — so it is stricter than the read for overlay-only prefixes and for a preset `[]`, and looser over a runtime overlay `[]`; merged managed validation sees only the managed blocks plus the defaults, so a prefix declared only in `config.base.yaml` or a `config_base` preset makes it stricter than the read); a resolved `[]` stays deny-all | Resource fetch, agent-source validation | Already layered. Accessor-level and command-level resolution are two steps of one rule. | Yes. This is the shared fetch allowlist. |
| `tracker` | Issue tracker provider block (`github`, `gitlab`, or `jira`): the default for `fullsend issues --tracker` and the provider's `allowed_targets`, where agents may open issues | Overlay, base, compiled unset (flag required, no extra targets) | `--tracker`, then the layered file; the whole object replaces the parent when set | `fullsend issues`, issue creation | Already layered. The flag is a one-shot override and stays first. | Yes for a shared allowlist. A repository overlay replaces the whole object. |
| `status_notifications` | Start and completion comments and reactions | Overlay, base, compiled unset | Whole object replaces the parent when set | Status posting | Already layered | Yes, when a fleet wants one notification policy. |
| `models.aliases` | Remap of `opus`, `sonnet`, `haiku`, `fable` | Overlay, base, compiled alias table | Per-key merge, then the compiled table | Model resolution | Already layered | Yes. Fleet model pins belong here. |
| `artifacts` | What the CI run artifact publishes (`content`, `by_source`; ADR 0161) | Overlay, base, compiled `all` | `content` overrides, then base, then `all`; `by_source` merges per key | `fullsend prepare-artifacts` in `action.yml` and GitLab's `run-agent-job.sh` | Already layered | Yes. A fleet that takes work from private trackers can set it in the base file. |
| `progress` | What the live job log prints while an agent runs (`verbosity`, `by_source`; ADR 0163) | Overlay, base, compiled `full` | `verbosity` overrides, then base, then `full`; `by_source` merges per key; an unresolvable level is `quiet` | `fullsend run` (event renderer, agent CLI stderr, transcript-error annotations, output-file and transcript extraction lines, failed-step error text, validation lines, the audit log line, and the final run error) | Already layered | Yes. A fleet that takes work from private trackers can set it in the base file. |
| `inference.provider` | Inference backend id | Overlay, base, compiled `vertex` | Overlay, then base, then `vertex`. No workflow variable found | Accessor at install and run setup | Already layered | Yes. |
| `kill_switch` | Stop all agent dispatch | Overlay, base, compiled `false` | Overlay, then base, then `false`. Both direct reads — GitHub's "Check kill switch" bash step and GitLab's `run-agent-job.sh` — now consult `config.base.yaml` when `config.yaml` is silent on the key, matching the Go accessor | `internal/harnessdispatch`, the Jira poller (`fullsend poll`), `reusable-dispatch.yml`, GitLab's `run-agent-job.sh`, and `fullsend run` (before harness resolution; with `--check-default-branch-kill-switch`, also at the head of the default branch through the GitHub API, `kill_switch` only) | Already layered | Yes. A central stop belongs in the base file. |

`authorization` (extra permission sources, today `owners_file` and `jira`) is
overlay-only by design, not an accessor gap: a base-file value under this
key is ignored, and the bash check in `reusable-dispatch.yml` also reads
only `.fullsend/config.yaml`, so the two reads agree. It does not fit the
"already layered" table above, because that table's unset-falls-through
rule does not hold for this key. Decision: leave overlay-only. Each
repository opts in explicitly, and a base-file default would silently
enroll every repository. Base file: no.

## File fields a workflow reads too narrowly

The Go accessor layers these. The bash steps in `.github/workflows/reusable-dispatch.yml` read `.fullsend/config.yaml` and skip `config.base.yaml`. A baseline that exists only in the base file does not affect those steps.

| Setting | Controls | Set from | Wins today | Read by | Decision | Base file? |
|---|---|---|---|---|---|---|
| `agents` | Registered agents and per-agent `runtime`, `model`, `effort`, `subagents`, and a `harness:` block ([ADR 0162](../ADRs/0162-agent-entries-may-carry-harness-overrides.md)) | Overlay, base, compiled none | Go accessor: keyed merge by agent name. Bash validates the shape of `config.yaml`; its check for an entry without a source also reads the `config.base.yaml` entry of the same name | Go run path and `reusable-dispatch.yml` | Layer the direct read for enablement and role checks. Per-agent runtime, model, and effort still lose to flags and environment variables; those rows are below | Yes, for the shared agent baseline. |

## File fields that lose to a variable or a flag

`github setup` stores these in the layered files and copies them to repository variables or secrets so existing workflows keep working (`internal/cli/github.go`). On a live run the workflow reads the copy.

| Setting | Controls | Set from | Wins today | Read by | Decision | Base file? |
|---|---|---|---|---|---|---|
| `runtime`, and per-agent `agents[].runtime` | Which runtime runs (`claude`, `pi`, `codex`, `dummy`) | `--runtime`, `FULLSEND_RUNTIME` (repository variable copied by `setup-agent-env.sh`), agent entry, repo `runtime:`, compiled `claude` | Flag, then `FULLSEND_RUNTIME`, then the agent entry, then repo `runtime:`, then `claude` (`docs/cli/run.md`) | `fullsend run` | File should win. Flag stays first. `FULLSEND_RUNTIME` stays as the fallback | Yes, for the fleet default. |
| `agents[].model` | Model for one agent | `--model`, `FULLSEND_MODEL`, then `FULLSEND_PI_MODEL` or `FULLSEND_CODEX_MODEL` when that runtime is selected, agent entry, harness, frontmatter | Flag, then `FULLSEND_MODEL`, then the runtime-scoped alias, then the agent entry | `fullsend run` | File should win. Same fallback rule | The shared default can live on the base-file agent entry. |
| `agents[].effort` | Effort for one agent | `--effort`, `FULLSEND_EFFORT`, agent entry, harness | Flag, then `FULLSEND_EFFORT`, then the agent entry | `fullsend run` | File should win. Same fallback rule | Same as model. |
| `mint_url` | Token mint address | `--mint-url`, `FULLSEND_MINT_URL`, layered `mint_url`, compiled `https://mint.fullsend.sh` | `fullsend run` and `reconcile-status --fullsend-dir`: flag, then layered `mint_url`, then `FULLSEND_MINT_URL` (`resolveMintURL`, #8400). Only `runAgent`'s agent-token mint downgrades a file-sourced value to warn-and-skip (ambient `GH_TOKEN`) when GitHub Actions OIDC is unavailable; `reconcile-status` and the status-comment mint still attempt it and fail — fail-closed for `reconcile-status`, a per-call warning for status comments. `mint token` has no `--fullsend-dir`, so it stays flag then env | `fullsend run`, `reconcile-status`, `mint token`, `fullsend dispatch` (GitHub bot-role lookup, flag-less: layered `mint_url`, then `FULLSEND_MINT_URL`). GitLab never mints | File should win: done for `run` and `reconcile-status`. This has a live effect today, not only a future one: `action.yml` (`MINT_FLAGS`) omits `--mint-url` entirely when the composite action's `mint_url` input is empty, rather than passing an empty value, and the `prioritize` paths (`reusable-prioritize.yml` and the inlined `prioritize` job in `reusable-dispatch.yml`) have no upfront mint-token step gating on `FULLSEND_MINT_URL` the way triage/code/review/fix/retro/harness-run do. So when that repository variable is unset, those two paths (and any other composite-action caller that leaves `mint-url` empty) already mint — and notify — from a file-only `mint_url` inside real GitHub Actions runs with working OIDC. Every other dispatched stage still passes `mint-url` built from the possibly-stale variable, so the flag wins there until the `route` job computes the value from the file itself. `mint token` stays flag-then-env; it has no directory to layer from. The OIDC downgrade should extend to `reconcile-status` and status comments for consistency — tracked, not yet done. Confirming the mint endpoint serves the `prioritize` role wherever `mint_url` is file-only is tracked, not yet done (#8400 review) | Yes. |
| `inference.region` | GCP region for inference | Layered `inference.region`, compiled `global`. Workflows pass `vars.FULLSEND_GCP_REGION` as `gcp_region`, which becomes `CLOUD_ML_REGION`. GitLab `run-agent-job.sh` exports `CLOUD_ML_REGION` from `FULLSEND_GCP_REGION` | The job environment, not the file. Setup writes the file's effective region into `FULLSEND_GCP_REGION` at install time. A later edit to the file does not change the variable | Vertex client via `CLOUD_ML_REGION`. The accessor is used at install and converge | File should win for the binary. Keep `FULLSEND_GCP_REGION` as the fallback and as the value old workflows still pass | Yes. |
| `inference.project` | GCP project for inference | Layered `inference.project` (no compiled default), secret `FULLSEND_GCP_PROJECT_ID` | The secret. Workflows export it as `ANTHROPIC_VERTEX_PROJECT_ID`. `setup-gcp` uses the same secret to authenticate before the binary runs | Google auth action and the Vertex client | Leave the secret for the auth action. The file should be what the binary reads, with the secret as fallback. Do not put the secret value only in git if the auth action still needs it | Yes for the project id the binary uses. The secret remains for the auth action. |
| `inference.wif_provider` | Workload Identity provider resource name | Layered `inference.wif_provider` (no compiled default), secret `FULLSEND_GCP_WIF_PROVIDER` | The secret. `setup-gcp` reads it | Google auth action | Leave the secret for the auth action. The file should describe the provider the binary needs. Same split as the project id | Yes for the non-secret resource name. The credential material stays a secret. |
| `inference.service_account` | Service account the GitLab agent job impersonates through an existing WIF provider (GitLab `vertex-wif` only). Not a secret | Layered `inference.service_account` (no compiled default), CI/CD variable `FULLSEND_GCP_SERVICE_ACCOUNT` | The variable. Install and converge write the file's effective value into `FULLSEND_GCP_SERVICE_ACCOUNT` and remove the variable when the key is undeclared. A later edit to the file takes effect at the next converge | GitLab `run-agent-job.sh`, which reads only the variable. The accessor is used at install and converge | Leave the variable for the job script; the file stays the source install copies from | Yes. |
| `inference.openai.audience`, `identity_provider_id`, `service_account_id` | OpenAI Workload Identity identifiers. Not secrets | Layered `inference.openai`, or the three `FULLSEND_OPENAI_*` repository variables | If any `FULLSEND_OPENAI_*` variable is set, all three come from variables and the file is ignored (`resolveOpenAICredential` in `internal/cli/run_openai.go`, on the `fullsend run` path). Workflows inject `vars.FULLSEND_OPENAI_*` on every run. Static `OPENAI_API_KEY` / `FULLSEND_OPENAI_API_KEY` applies only when the trio is unset | `fullsend run` | File should win as a whole trio. A partial variable set must not hide a complete file block. The API key stays a secret | Yes for the three identifiers. |

`inference.wif_audience` (GitLab `vertex-wif` only) has no variable copy:
install renders it into the `FULLSEND_ID_TOKEN` audience in
`.gitlab/ci/fullsend-agent.yml`, so a later edit takes effect when converge
re-renders that template.

## Values with no file field

| Setting | Controls | Set from | Wins today | Read by | Decision | Base file? |
|---|---|---|---|---|---|---|
| `FULLSEND_FALLBACK_MODELS` | Extra models to try when the first alias is unavailable | Repository variable, copied by `setup-agent-env.sh` | The environment variable. No YAML field | `fullsend run` for Claude and pi | Add a file field if a fleet should share the chain. Until then the variable is the only source | Yes, once a field exists. |
| `FULLSEND_PI_PROVIDER` | pi backend (`anthropic-vertex`, `openai`, `xai-vertex`, …) | Repository variable, copied by `setup-agent-env.sh` | The environment variable. No YAML field | pi runtime | Add a file field. The variable stays as the fallback | Yes, once a field exists. |
| `FULLSEND_PI_MODEL`, `FULLSEND_CODEX_MODEL` | Runtime-scoped aliases of the model override | Repository variables, copied by `setup-agent-env.sh` | After `FULLSEND_MODEL`, before the agent entry, and only when that runtime is selected | `fullsend run` | No separate file field. They are compatibility names for `agents[].model` | No. |
| `FULLSEND_STALL_TIMEOUT` | Stall watchdog: how long the runtime output stream may stay silent before the agent is killed. Unset or `0` means no watchdog | Repository variable, copied by `setup-agent-env.sh` | The environment variable. No YAML field | `fullsend run` | Leave as a variable until a default is chosen from measured runs. Add a file field then if a fleet should share the value | Yes, once a field exists. |
| `REVIEW_FINDING_SEVERITY_THRESHOLD` | Lowest review finding severity to post | Agent environment variable (`docs/agents/review.md`) | The variable. No YAML field in this repo | Review agent | Stays a harness variable. Set it per repo through the agent entry's `harness:` block ([ADR 0162](../ADRs/0162-agent-entries-may-carry-harness-overrides.md)) | Yes, the block merges across both files. |
| `CODE_AUTO_MERGE`, `CODE_AUTO_MERGE_METHOD` | Whether the code agent enables GitHub auto-merge, and the method | Agent environment variables (`docs/guides/user/adoption.md`) | The variables. No YAML field | Code agent | Leave as variables. The code harness does not declare them, so a `harness:` block ([ADR 0162](../ADRs/0162-agent-entries-may-carry-harness-overrides.md)) rejects them; declaring them in the harness comes first | Same as the review threshold once declared. |
| `OTEL_EXPORTER_OTLP_*`, `OTEL_RESOURCE_ATTRIBUTES`, `OTEL_SDK_DISABLED`, `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT` | Trace export | Repository variables. Header values are secrets | The variables. Unset means export stays off | CLI tracer, from the workflow environment | Leave as variables. Endpoints differ per environment, and headers are secrets | No. |
| `FULLSEND_SANDBOX_IMAGE`, `FULLSEND_SANDBOX_ARCH` | Sandbox image and CPU architecture for a run | Process environment | The variables, when set | `fullsend run`, `fullsend prepare` | Leave as variables. They are per-machine or per-job overrides | No. |
| `FULLSEND_REVIEW_CLIENT_ID` | Review app client id, used to check prior review comments | Repository variable written by `github setup` | The variable | Review pre-fetch script | Leave as a variable. Setup derives it from the installed app. It is not a preset input | No. |

## Left out on purpose

These are credentials or CI plumbing. They do not belong in `config.base.yaml`.

- Tokens and API keys: `GH_TOKEN`, `GITHUB_TOKEN`, `GITLAB_TOKEN`, role PATs (`FULLSEND_GITLAB_POLLER_TOKEN` and the analyst and coder equivalents), `FULLSEND_GITLAB_TRIGGER_ACCOUNT_TOKEN`, `FULLSEND_FORGE_TOKEN`, `FULLSEND_OPENAI_API_KEY`, `OPENAI_API_KEY`, `FULLSEND_INFERENCE_GATEWAY_API_KEY`, `JIRA_TOKEN`.
- Dispatch signing on GitLab and for managed direct Jira polling on GitHub:
  `FULLSEND_DISPATCH_SECRET`. On GitHub install records a generated key's
  creation timestamp in `FULLSEND_DISPATCH_SECRET_CREATED_AT` for uninstall.
- GitLab install machinery: `FULLSEND_TRIGGER_TOKEN`, `FULLSEND_WEBHOOK_SECRET`, `FULLSEND_GITLAB_ROLE_MIGRATION`, `FULLSEND_GITLAB_ROLE_REGISTRY`, `FULLSEND_GITLAB_ROLE_ROTATION`, `FULLSEND_GITLAB_POLLER_GENERATIONS`, `FULLSEND_GITLAB_TRIGGER_ACCOUNT`, `FULLSEND_GITLAB_DISPATCH_ACTIVATION`, `FULLSEND_GITLAB_BOT_USER_IDS`.
- One-run context the workflow already knows: issue and PR numbers, `GITHUB_SHA`, `TRACEPARENT`, `FULLSEND_DIR`.
