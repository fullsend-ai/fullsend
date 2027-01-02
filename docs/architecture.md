---
description: The components of the fullsend agent execution stack and how they fit together — the current architectural truth, kept in sync with accepted ADRs.
---

# Architecture

What are the components of the agent execution stack?

> **This is a living document.** It must always reflect the current state of
> architectural decisions. When an ADR is accepted (or superseded), this
> document is updated to match. ADRs are point-in-time records that may receive minor annotations
> but are not substantially rewritten; this document is where the *current* truth lives.
> A reader should be able to understand the system's architecture from this
> document alone, without tracing a chain of ADRs.

This document names the parts of the system without deciding how they work. It establishes shared vocabulary that the [problem documents](problems/) can reference when discussing design choices. Each component gets a responsibility statement and open questions — implementation decisions live in the problem docs and will crystallize into [ADRs](ADRs/) as they mature.

This is not exhaustive. Not every problem doc maps to a component here, and not every component here has a corresponding problem doc yet.

## Execution Stack

Five components form the vertical execution path from event to agent action:

1. **Agent Dispatch and Coordination Layer** — translates events into agent tasks
2. **Agent Infrastructure** — provisions and runs agent workloads
3. **Agent Sandbox** — enforces isolation (network, filesystem)
4. **Agent Harness** — assembles configuration and context (skills, prompts, tools)
5. **Agent Runtime** — the LLM in execution

Control flows strictly downward through this stack. No layer may influence, configure, or depend on layers above it. This is the execution stack's primary structural invariant. (See [ADR 0016](ADRs/0016-unidirectional-control-flow.md).)

The remaining components described in this document (Policy Store, Intent Source, Identity Provider, Observability, Agent Registry) are cross-cutting concerns that feed into the stack from the side. They are not part of the vertical control flow, but they follow the same principle: no component within the stack can modify the cross-cutting systems that constrain it.

## Agent Infrastructure

The compute and orchestration layer that runs agent workloads. Responsible for provisioning, scheduling, scaling, and lifecycle management of agent execution environments.

This is the "where do agents physically run" question — whether that's a managed platform, internal Kubernetes, CI runners repurposed for agent work, or something purpose-built.

Forge-native infrastructure platform choice and configuration live in each
target repository's **`.fullsend/`** directory. Per-repo installation is the
sole supported installation model
([ADR 0033](ADRs/0033-per-repo-installation-mode.md)); the dedicated org-level
`<org>/.fullsend` config repo was removed with per-org installation
([ADR 0044](ADRs/0044-deprecate-per-org-installation-mode.md)).

**Decided:**

- Tenant configuration for a possible centrally managed service reuses the
  existing `repos.yaml` v1 format directly through `repos.Manifest`. Whether
  to offer the service, its source of truth, and its delivery mechanism remain
  open ([ADR 0123](ADRs/0123-tenant-configuration-from-repos-yaml.md)).
- Forge abstraction: all forge operations go through the `forge.Client` interface, keeping the rest of the codebase forge-agnostic ([ADR 0005](ADRs/0005-forge-abstraction-layer.md)).
- Conversation surface: agents participate in GitHub Discussions and later other chat systems through a narrow `conversation.Client` (parallel to `tracker.Client` for issue content), not by extending `forge.Client` ([ADR 0086](ADRs/0086-conversation-surface-for-agent-participation.md)). A **conversation** is the container (Discussion / Slack channel) with exactly one category and optional M:M labels; a **thread** is the top-level message plus replies that share its `parent_id` (`parent_id == id` on the root message).
- Event-source routing for status notifications: the notification destination for run-status comments and reactions is dynamically determined by event provenance — a Jira-triggered run posts status to Jira, a GitHub-triggered run posts to GitHub — rather than being hardwired to the code-output forge. Status notifications route through `tracker.Client`; reactions are an optional `tracker.Reactor` capability (Jira Cloud supports comment reactions but not issue reactions, so `Reactor` is not implemented for Jira currently) ([ADR 0093](ADRs/0093-tracker-routed-status-notifications.md)).
- Installation model: the CLI installs per repository only (`fullsend github setup <owner/repo>`, `fullsend admin install <owner/repo>` (deprecated), `fullsend repos install`); per-org CLI installation was removed ([ADR 0044](ADRs/0044-deprecate-per-org-installation-mode.md)). The concrete layers of the ordered layer stack (vendor-binary, secrets, inference, and the per-org workflows layer) were removed along with per-org mode; `internal/layers` keeps only the `Layer` interface and shared helpers, and the CLI no longer orchestrates a layer stack ([ADR 0006](ADRs/0006-ordered-layer-model.md)).
- Dispatch: each repository's `.github/workflows/fullsend.yaml` shim calls the upstream `reusable-dispatch.yml` via `workflow_call`; that workflow mints OIDC tokens exchanged at a central token mint (GCP Cloud Function or Cloudflare Worker) for scoped GitHub App installation tokens per agent role. App PEM secrets are stored in Secret Manager (GCF mint), Worker secrets (CF mint), or the local filesystem (standalone mint), not the config repo ([ADR 0008](ADRs/0008-workflow-dispatch-for-cross-repo-dispatch.md)).
- Shim workflow security: the shim's PR events run on `pull_request`, so the shim runs from the PR's own copy and forwards the repository's secrets. Its dispatch job therefore runs only for same-repo PRs (head repository id equals the base repository id), whose authors already have write access; Dependabot PRs get no automatic run, and someone authorized for `/fs-review` (triage access or higher, or an OWNERS approver or reviewer) comments it. `reusable-dispatch.yml` refuses fork and Dependabot PRs on `pull_request` again (a fork cannot edit the upstream copy; a vendored copy runs from the PR, so vendored installs rely on GitHub not sending secrets to fork PR runs), takes the base side for every checkout (base SHA, or the default branch where a checkout used the event default), runs no PR code, and still accepts `pull_request_target` from shims that have not upgraded, with a warning. The mint accepts only OIDC tokens whose `job_workflow_ref` names an allowed workflow host repository ([ADR 0164](ADRs/0164-run-the-shim-on-pull-request-for-same-repo-prs.md), superseding the `pull_request_target` shim of [ADR 0009](ADRs/0009-pull-request-target-in-shim-workflows.md)).
- Fork PRs (GitHub): a fork PR's events run the managed `fullsend-fork-pr.yaml` workflow, which has no permissions and does nothing. Its completed run starts the shim through `workflow_run` from the default branch, with the repository's secrets. The fields of that run (head repository, branch, SHA, path, creation time) are only used to look the PR up through the API; the dispatch re-checks the PR's head repository id and head SHA, then authorizes the PR author (triage access or higher) for review or the closer (write access) for retro. The `fs:review:ready` label does not start a fork PR review; for other fork PRs a maintainer comments `/fs-review`. It never reads the fork run's output or runs PR code.
- Installer scaffold: per-repo installs deploy content from an embedded scaffold (`internal/scaffold/`), keeping deployable files as real files under version control rather than Go string constants. The per-org dispatch, repo-maintenance, and enrollment-reconciliation scaffolds were removed with the rest of per-org mode ([ADR 0044](ADRs/0044-deprecate-per-org-installation-mode.md)).
- Reusable workflows: each repository's `fullsend.yaml` shim calls the upstream `reusable-dispatch.yml` (`fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml`), which runs every agent stage as an inline job; the only standalone stage workflow is `reusable-prioritize.yml`, called by the explicit prioritize thin caller. The per-org thin stage callers and `reusable-{code,fix,review,retro,triage}.yml` were removed with per-org mode (the per-org architecture described in the linked ADRs is historical and deprecated). Infrastructure patches ship once upstream and propagate to all repositories without re-install ([ADR 0031](ADRs/0031-reusable-workflows-for-action-installed-distribution.md)). **Vendoring** (`vendor: true` in `repos.yaml` for `repos install`, `--vendor` for `github setup`; [ADR 0047](ADRs/0047-vendored-installs-with-vendor-flag.md)) commits workflows and agent content at install time; layered installs (default) fetch upstream at runtime.
- Event-driven stage dispatch: eliminate `workflow_dispatch` + `gh workflow run` fan-out from the (now removed per-org) `dispatch.yml` in favor of synchronous `workflow_call` so the dispatched run stays linked to the caller ([ADR 0041](ADRs/0041-synchronous-workflow-call-event-dispatch.md)).
- Multi-repo management: a `fullsend repos` subcommand group with a declarative `repos.yaml` manifest for managing per-repo installations at scale — install, convergence (provision, sync, upgrade), status, and uninstall across repos and orgs ([ADR 0057](ADRs/0057-repos-management.md), [ADR 0074](ADRs/0074-repos-command-consolidation.md)).
- Apply of `repos.yaml` on merge (GitHub): `repos install` adds a managed workflow that calls a reusable workflow at the `fullsend_ref` of the repository, which must resolve to an immutable reviewed commit. The workflow writes a dry run on pull requests that change `repos.yaml`. On a default-branch push, it runs `repos install` with a token from a mint `installer` role. The mint gives `write` only to that upstream workflow, for the calling repository only; before it requests the token, that workflow verifies that the managed caller started the run and that the push changed `repos.yaml`, and it applies the exact triggering commit ([ADR 0184](ADRs/0184-bind-installer-write-to-the-caller-and-the-manifest-push.md)). The CLI that apply runs must come from the immutable upstream commit of that reusable workflow, not from the triggering commit: a release asset only when it is verified to be built from that commit, otherwise a build from source at that commit, and otherwise apply stops before any write, with no fallback to the latest release, to another commit or to a vendored binary ([ADR 0185](ADRs/0185-require-a-verified-cli-for-managed-apply.md)). Privileged apply requires an enforcing branch protection rule or ruleset with code-owner review and stale-approval dismissal, and a trusted verifier outside the installer job confirms the effective bypass state before every write issuance; apply fails closed without either. The mint is that verifier for rulesets: before it releases `installer`/`write`, it uses a short-lived `installer`/`read` token for the calling repository, which it never returns, to read whether the `installer` App itself can bypass each applicable ruleset, inherited ones included. It withholds `write` when the result is unknown, when the `installer` App can bypass, or when the effective rules do not enforce the required reviews; a repository with a ruleset can pass. The mint repeats this check on every `write` request, re-runs included. No installer token has Administration. For other bypass actors, the repository admin checks the bypass lists at bootstrap, before the `installer` App gets access, and later changes to their bypass access are an accepted risk that does not extend to the `installer` App. A separate `verifier` credential for classic branch protection is not decided. Checks under installer tokens only report what those tokens can read, and an admin-run `repos install` checks with the admin's own credential ([ADR 0113](ADRs/0113-verify-installer-prerequisites-with-the-installers-own-bypass-status.md)). A scheduled `repos status` shows drift. Install sends its own `repos.yaml` changes as a pull request, and secrets are not in git. GitLab token rotation and Forgejo are open. Decided, not yet implemented ([ADR 0101](ADRs/0101-apply-repos-yaml-on-merge-under-a-mint-installer-role.md)).
- Declarative managed repository configuration: every repository in `repos.yaml` has a canonical managed `.fullsend/config.yaml` (no `config` key is needed), resolved from `defaults.config`, then `github.config` or `gitlab.config`, then the repository entry's `config` (each accepts every per-repo field, including `runtime` and `allowed_remote_resources`, except `trace_context`, which only a concrete repository entry accepts), and `.fullsend/config.base.yaml` is managed too: it must match the declared `config_base` preset, or not exist when none resolves. An undeclared base stops the run before any write; a markerless overlay stops only that repository (reported as failed, nothing written to it) while the other repositories converge. Every managed write compares the current effective configuration with the proposed overlay over the proposed preset through the runtime accessor chain and rejects an implicit relaxation ([ADR 0122](ADRs/0122-declarative-repo-configuration.md)).
- Dispatch version-skew resolution: per-repo `reusable-dispatch.yml` inlines stage workflow jobs directly, eliminating `@v0` references to `reusable-{stage}.yml` ([ADR 0062](ADRs/0062-dispatch-version-skew.md)).
- Ready-made configuration presets: `fullsend github setup --config <path-or-url>` commits the preset unchanged as `.fullsend/config.base.yaml` and writes any explicitly-passed persistent setup flags (`--runtime`, `--agents`, `--mint-url`, `--inference-*`) into `.fullsend/config.yaml`, overriding matching preset values; a stub overlay is written only when no persistent flags are passed. Setup warns when an explicit flag restates the inherited base or compiled default, because that overlay pin will not receive later lower-layer updates. `fullsend repos install` converges the same preset through `defaults.config_base` / per-repo `config_base` in `repos.yaml` (optional `sha256`, `none` to disable inheritance), replacing `.fullsend/config.base.yaml` wholesale without clobbering `.fullsend/config.yaml`; install separately converges `.fullsend/config.yaml` from the manifest for every manifest repository (ADR 0122). Shared-infrastructure presets will reduce per-adopter enrollment (target state): mint via `job_workflow_ref` trust per [ADR 0059](ADRs/0059-public-mint-mode-with-wildcard-allowlists.md); inference authorization model undecided ([ADR 0069](ADRs/0069-ready-made-configuration-presets.md); a preset can carry an inference gateway's `url` and `audience`, with per-repository enrollment enforced by the gateway, per [ADR 0137](ADRs/0137-inference-gateway-credential-route.md)); enrollment remains required until follow-on ADRs land.
- GitLab event dispatch: hybrid native webhook fast-path (GitLab "use a webhook"
  pipeline trigger pinned to the protected default branch) plus the cron-poller
  as reconciliation backstop ([ADR
  0125](ADRs/0125-gitlab-hybrid-webhook-poller-dispatch.md));
  `fullsend repos install` provisions the fast-path (trigger token, webhook
  secret, and project webhook) once its readiness gates hold — dispatcher
  template and scripts on the default branch, protected default branch, and
  `no_one_allowed` — and defers it until then, while the cron-poller stays in
  place as the reconciliation backstop; the fast path has shipped, and the
  [normative event specification's GitLab adapter
  notes](normative/normalized-event/v1/README.md#gitlab-adapter-notes) record
  ship-gate status. Native `merge_request_event` dispatch stays removed
  ([#7322](https://github.com/fullsend-ai/fullsend/issues/7322)); protected
  CI/CD variables are unavailable on unprotected MR refs. No external
  webhook-bridge infrastructure. The bot PAT is Developer-level — the current
  poller credential per [ADR
  0067](ADRs/0067-gitlab-cron-polling-event-dispatch.md) — and stored as a
  protected CI/CD variable; dispatch carries its fields via typed GitLab CI/CD
  pipeline inputs rather than user-defined pipeline variables, so the
  variable-restriction control
  (`ci_pipeline_variables_minimum_override_role=no_one_allowed`) needs no
  Owner-role credential ([ADR
  0131](ADRs/0131-gitlab-dispatch-pipeline-inputs-no-owner-role.md), resolving
  #7769); runnable typed templates are not delivered until that restriction is
  already verified, even when automatic enforcement is requested.
  `no_one_allowed` stays the default and the recommendation; adopters who cannot
  apply it may give an explicit opt-in that fullsend saves, so install and
  converge go ahead with a weaker setting and warn that anyone at the relaxed
  role who can run a default-branch pipeline can read the Poller and role
  credentials ([ADR
  0175](ADRs/0175-allow-insecure-gitlab-pipeline-variable-restriction-opt-in.md),
  amending ADR 0131). The opt-in is `allow_insecure_pipeline_variables` on a
  concrete GitLab manifest entry, and it also lets the webhook fast path and
  trigger account provision ([Opting in to a relaxed
  setting](guides/getting-started/configuring-gitlab.md#opting-in-to-a-relaxed-setting)).
  Managed schedules carry no
  pipeline variables; job rules select poll mode from the schedule description,
  and typed activation only reads managed schedules and fails while any still
  sets a pipeline variable (including an obsolete `FULLSEND_POLL_MODE` override,
  which must be removed manually). Install and converge refuse legacy
  variable-based wrappers (for example a `fullsend_ref` pinned before v0.46.0);
  see [Typed-input dispatch
  migration](guides/getting-started/configuring-gitlab.md#typed-input-dispatch-migration).
  Webhook and poller share occurrence-aware dispatch state ([ADR
  0132](ADRs/0132-occurrence-aware-shared-poller-state.md)). Poller state lives
  on dedicated HMAC-signed branches. Per-repo only ([ADR
  0067](ADRs/0067-gitlab-cron-polling-event-dispatch.md)).

**Open questions:**

- Do we adopt a 3rd party platform, use existing internal infrastructure, or build our own? The tenant manifest format is decided in [ADR 0123](ADRs/0123-tenant-configuration-from-repos-yaml.md), and the poll/run process lifecycle is decided in [ADR 0144](ADRs/0144-reuse-poll-and-entity-bound-run-processes.md); the source of truth, service, infrastructure, and invocation backend remain open (see [agent-infrastructure.md](problems/agent-infrastructure.md)).
- Can different agent types (short-lived review vs. long-running code) run on different infrastructure?
- Who in the org owns and operates this, and how does it relate to existing platform or CI ownership?
- Should model and MCP (or other tool-protocol) traffic from agent runtimes go through a **shared gateway** for authentication, spend limits, allowlists, and telemetry? (See [landscape.md](landscape.md#agent-gateway). Authenticating model traffic to an inference gateway with the job's OIDC token is decided in [ADR 0137](ADRs/0137-inference-gateway-credential-route.md); spend limits, allowlists, telemetry and MCP traffic remain open.)

## Agent Sandbox

The isolation boundary around a running agent. Responsible for filesystem access control and network regulation — ensuring an agent can only reach what it's authorized to reach and cannot affect other agents or systems outside its boundary.

The sandbox is a security primitive. Its job is containment: if an agent is compromised or misbehaves, the blast radius is limited to what the sandbox permits.

Ecosystem projects reuse the word *sandbox* for different workload shapes. For example, [Kubernetes SIG Agent Sandbox](https://github.com/kubernetes-sigs/agent-sandbox) targets **stateful, singleton** agent runtimes (long-lived sessions), whereas many fullsend-style workflows emphasize **short-lived, task-scoped** runs with tight isolation and observability. How those patterns compare is discussed in [agent-infrastructure.md](problems/agent-infrastructure.md#kubernetes-sig-agent-sandbox).

Sandbox defaults (network policy, filesystem restrictions) are configured in
each target repository's **`.fullsend/`** directory
([ADR 0033](ADRs/0033-per-repo-installation-mode.md)).

**Open questions:**

- What is the right isolation level — process, container, microVM, or separate cluster? (See [agent-infrastructure.md](problems/agent-infrastructure.md) and [security-threat-model.md](problems/security-threat-model.md).)
- ~~How granular is network regulation? Allowlist of endpoints, or coarser controls?~~ Decided in [ADR 0065](ADRs/0065-provider-backed-policy-composition.md): network access is granted through provider profiles with per-endpoint allowlists.
- Does the sandbox provide a pre-built environment (tools, language
  runtimes, repo clones), or does the agent set up its own workspace
  within the sandbox? (The environment-variable dimension is now a
  published, generated contract —
  [ADR 0146](ADRs/0146-sandbox-environment-contract-manifest.md),
  [contract](normative/sandbox-env/v1/README.md); tools, runtimes,
  and workspace setup remain open.)
- ~~Is the sandbox the same for all agent roles, or does each role get a differently-scoped sandbox?~~ Decided in [ADR 0020](ADRs/0020-composable-single-responsibility-agents-with-individual-sandboxes.md): each agent gets its own sandbox with policies designed for its responsibility.

**Decided:**

- Provider-backed policy composition: network access is granted through provider profiles declared in harness files. Policy files define only non-composable sandbox restrictions (filesystem, landlock, process). A single `base.yaml` replaces per-agent policy files in the scaffold. Inline `network_policies` continue to work but providers are the recommended approach ([ADR 0065](ADRs/0065-provider-backed-policy-composition.md)).

## Agent Harness

The configuration and context layer that prepares an agent for its task. Responsible for providing skills, system prompts, codebase context, tool definitions, and behavioral instructions to the agent runtime.

The harness is what makes a generic LLM into a specific agent with a specific role. It assembles what the agent needs to know and what it's allowed to do before the agent starts working.

The harness draws its configuration from each target repository's
**`.fullsend/`** directory — skills, workflow definitions, and agent behavioral
instructions are assembled from the layered config (fullsend defaults, then
repo baseline and overrides)
([ADR 0033](ADRs/0033-per-repo-installation-mode.md)).

**Decided:**

- Static peer context: harnesses may declare concise guidance about their
  capabilities and limits for recipients whose effective entity slots match.
  Fullsend selects notes after harness composition and repository bindings are
  resolved. These notes do not affect authorization or dispatch
  ([ADR 0178](ADRs/0178-give-agents-context-about-enabled-peers.md)).
- Output schema enforcement: a harness post-script validates every agent's
  output against a declared JSON schema on the host. Non-compliant output
  triggers a retry (capped); exhaustion is a hard failure — no unvalidated
  output is emitted
  ([ADR 0022](ADRs/0022-harness-level-output-schema-enforcement.md)).
  An iteration killed at `timeout_minutes` is not retried: the run ends with a
  distinct timeout error unless an iteration's output already validated, and
  the budget reaches the sandbox as `FULLSEND_TIMEOUT_MINUTES` plus a
  per-iteration `FULLSEND_ITERATION_DEADLINE`
  ([ADR 0105](ADRs/0105-timed-out-iteration-ends-the-run.md)).
- Forge-portable harness schema: `role` and `slug` move into the harness
  YAML (eliminating the config.yaml `agents:` block dependency), and a
  `forge:` section separates platform-specific config from platform-neutral
  fields (see [Harness Field Reference](contributing/harness-fields.md)
  for the current field classifications and merge rules). Forge blocks
  inherit from top-level defaults and override only deltas
  ([ADR 0045](ADRs/0045-forge-portable-harness-schema.md), superseded by
  [ADR 0088](ADRs/0088-cel-guarded-overlays.md)). `validation_loop` fields
  merge independently during `base:` composition and forge/overlay
  resolution: child/forge non-zero values win, omitted fields inherit.
- Unified env var delivery: a single `env:` key with `runner` and `sandbox`
  sub-maps replaces `runner_env` and manual `.env` files. The runner generates
  the sandbox `.env` file from `env.sandbox` at bootstrap. `runner_env` is
  deprecated ([ADR 0055](ADRs/0055-unified-env-var-delivery.md), amending
  [ADR 0024](ADRs/0024-harness-definitions.md)). What the runner itself
  injects — which env vars every sandbox receives, which arrive per runtime
  via `EnvExports()`, and which keys are reserved from harness override — is
  published as generated, tag-pinned JSON Schemas enforced by an always-on
  golden test ([ADR 0146](ADRs/0146-sandbox-environment-contract-manifest.md);
  [contract](normative/sandbox-env/v1/README.md)).
- Runner secrets on GitHub: the user-managed bundle is the native source
  for custom host-side scripts; Vault-backed resolution under ADR 0155 is
  implemented and can supply the bundle instead.
  Native remains the default when no Vault connection is selected, including
  workflows without GitHub OIDC/WIF. Fullsend-owned integrations keep their own
  named secrets, and the broader BYOA custom-secret question remains tracked in
  #6359. User secrets reach host-side scripts through one optional stored
  secret, `FULLSEND_GITHUB_RUNNER_SECRETS` (a JSON object of name → value),
  staged by the composite action in a mode 0600 file that `fullsend run`
  deletes after reading, and filtered by the resolved `env.runner`. The bundle
  is never in the environment of `fullsend run` or its children. `fullsend run`
  refuses runner-owned names, values too short to redact, and references from
  `env.sandbox`, provider credentials, expanded `host_files`, and overlays
  guarded by anything other than `runtime.forge` or `config` (interim until
  ADR 0112's guarded-field check). GitLab is unchanged: one masked CI/CD
  variable per secret, none of these rules
  ([ADR 0136](ADRs/0136-runner-secrets-through-one-stored-secret.md)). The
  refusal does not consult the credential deny-list that the `env.sandbox`
  gate also checks
  ([ADR 0145](ADRs/0145-keep-credential-deny-list-out-of-runner-secret-refusal.md)).
- External source selection for user-managed runner secrets (implemented under
  ADR 0155): named connections under `connections` define service kinds
  and settings, while `secrets` entries select a connection (native when
  omitted). A Vault connection has an address and JWT role/audience, defaulting
  to `fullsend-runner` and `https://fullsend.sh/vault`; secret paths are ordered
  and templated from trusted repository context. Only trusted
  configuration defines connections and secret sources: Fullsend's supported
  workflows load `.fullsend` config from the PR base commit for pull request
  and review events and from the default-branch event commit for issue and
  comment events, the same trust boundary used by other sensitive config. The
  CLI does not compare config against a Git revision or restrict resolution
  client-side by event or workflow type; the Vault role's WIF bound claims and
  policy authorize which workflow identities may authenticate. Fullsend
  validates
  and encodes every path component and validates the completed relative KV API
  path before access. Vault access uses job OIDC/WIF. Native remains the
  default only when no Vault connection is selected;
  an explicit Vault selection fails closed when WIF or Vault resolution is
  unavailable. Installer-managed GitLab credentials remain native until Vault
  write and rotation behavior is decided
  ([ADR 0155](ADRs/0155-configure-vault-backed-runner-secrets.md)).
- Agent configuration env vars: behavioral knobs use `{AGENT}_{SETTING_NAME}`
  naming (e.g., `REVIEW_SEVERITY_THRESHOLD`), delivered via `env.runner` and
  `env.sandbox` in the harness YAML. Each agent documents its config vars in
  `docs/agents/<agent>.md`
  ([ADR 0049](ADRs/0049-agent-configuration-env-var-convention.md)).
- Config surface boundary: a knob that applies to one agent is an
  `{AGENT}_`-prefixed harness env var (never a `config.yaml` field); a
  knob that applies across agents or governs dispatch/policy is a
  `config.yaml` field (never also an env var)
  ([ADR 0080](ADRs/0080-config-yaml-vs-agent-env-var-scope.md)).
- CI workflow `env:` scope: the workflow `env:` block is reserved for
  infrastructure plumbing (credentials, project IDs, regions) and values
  computable only at CI runtime; agent behavior defaults are set via
  harness `env.runner`/`env.sandbox` and overridden through `base:`
  composition or an entry's `harness:` block (below), never the workflow
  file
  ([ADR 0081](ADRs/0081-reserve-workflow-env-for-infra-plumbing.md)).
- Harness overrides from config: an `agents:` entry may carry a `harness:`
  block that works as a harness built on the agent's harness, without
  pinning it, so a repo can change most harness settings without writing a
  harness file. It cannot add `env` variables the harness does not declare,
  and run, lint, lock and dispatch all compose it
  ([ADR 0162](ADRs/0162-agent-entries-may-carry-harness-overrides.md)).
- Agent-driven branch targeting: the code agent writes its chosen target
  branch to structured output. The post-script validates the choice against
  an allowlist and falls back to the repo's auto-detected default branch.
  Branch-targeting logic lives in the portable post-script, not in workflow
  YAML ([ADR 0053](ADRs/0053-agent-driven-branch-targeting.md)).
- Harness trigger expressions: each harness may declare an optional CEL
  `trigger` boolean evaluated against a required forge-neutral normalized
  entity and an optional prompting `NormalizedEvent`. `fullsend dispatch`
  resolves each event's entity before matching; scheduled discovery evaluates
  resolved entities with no prompting event. Harnesses without entity sources
  remain event-triggered only and may rely on the event being present
  ([ADR 0061](ADRs/0061-harness-cel-dispatch.md), partially superseded by
  [ADR 0098](ADRs/0098-entity-first-harness-evaluation.md); entity contract:
  [`docs/normative/normalized-entity/v1`](normative/normalized-entity/v1/README.md)).
- Portable provider and profile resolution: provider and profile definitions
  can be URL-referenced (sha256-pinned) or specified as local file paths in
  the harness, enabling portable base harnesses that carry their own
  provider/profile dependencies. URL-resolved providers are validated against
  `allowed_remote_resources` and merged with local definitions at resolution
  time ([ADR 0075](ADRs/0075-local-path-profiles-providers.md)).
- Run-stage-scoped privilege levels: a `privilege_levels` field in harness config
  maps run-stages (`pre_script`, `runtime`, `post_script`) to named mint
  privilege levels. A `default` key covers unspecified run-stages. When omitted,
  the harness defaults to `write` for all run-stages, preserving backward
  compatibility ([ADR 0073](ADRs/0073-named-mint-privilege-levels.md)).
- Pre-script skip signalling: the harness `pre_script` runs exactly once,
  inside `fullsend run`; a pre-script stops the run before sandbox creation by
  writing `skipped=true` to the CLI-provided `FULLSEND_PRESCRIPT_OUTPUT` file
  or by exiting with code 78 (neutral skip)
  (contract: [`docs/normative/prescript-output/v1`](normative/prescript-output/v1/README.md)),
  replacing the inline workflow pre-checks and their scaffold script copies
  ([ADR 0072](ADRs/0072-pre-script-output-protocol.md)).
- Deterministic forge entity-context-snapshot (v1): before the pre-script, the
  runner fetches one
  bounded entity snapshot through `forge.Client`, filters untrusted content,
  and stages a versioned per-record file tree with relationship, projection,
  and immutable agent-run lineage metadata outside the repository. Repository
  diffs and commit history remain derived from the separately provisioned Git
  checkout; the entity-context-snapshot carries Git object IDs only as
  relationship anchors.
  Scripts and the sandbox use `FULLSEND_CONTEXT_DIR` with the same relative
  paths; runtimes may inject ordered records as separate cacheable input blocks
  ([ADR 0141](ADRs/0141-deterministic-filtered-entity-context-staging.md),
  constrained by [ADR 0133](ADRs/0133-actor-attributed-data-security-boundary.md)).
- Entity-context-snapshot v2 is the target model-facing field gate for every
  normalized-entity provider/kind pair, including Jira issues and GitHub
  Discussions. It uses normalized-entity names for shared identity, source,
  actor, state, timestamp, and label fields, keys records by the canonical
  entity ID, and reports a status for every applicable scope so an
  uncollected source is never mistaken for a complete empty one
  ([ADR 0170](ADRs/0170-align-entity-context-snapshot-with-normalized-entity.md);
  contract: [`docs/normative/entity-context-snapshot/v2`](normative/entity-context-snapshot/v2/README.md)).
- CEL-guarded overlays: an `overlays:` list of CEL-guarded config
  overlays generalizes the `forge:` block, letting harness authors
  condition scripts, skills, env vars, and other fields on any event
  property (source system, event type, etc.) rather than only the forge
  platform. `forge:` is deprecated but remains functional
  ([ADR 0088](ADRs/0088-cel-guarded-overlays.md)).
- Harness schema versioning and field types: a `schema_version` field (absent
  = version `1`) makes the harness a versioned contract, and every field is
  classified by semantic type — inline command (`sh -c`), local file path,
  resource reference, scalar value, or structural container — published in the
  [Harness Field Reference](contributing/harness-fields.md). Type-flagging in
  `Harness.Lint()` is implemented for path-typed fields
  ([#8723](https://github.com/fullsend-ai/fullsend/issues/8723)): values that
  are not path-shaped are flagged at error severity, so `fullsend lint` fails
  on them, while `fullsend lock` and `fullsend run` print the diagnostic and
  continue (fail-fast remains a tracked follow-up). Findings declared in a
  URL `base:` harness are warnings, since consumers cannot edit them. Incompatible field-type
  changes require a version bump;
  compatible additions do not require one. Version-aware loaders reject
  malformed, zero, negative, and unsupported versions at parse time as load
  failures, and mixed-version `base:` layers are rejected before any merge
  runs; older pinned consumers must be upgraded before receiving newer-version
  harnesses ([ADR 0127](ADRs/0127-harness-schema-versioning-and-field-types.md)).
- `preflight_check` is a literal host command, not a script resource: it runs
  via `sh -c` without setting a working directory and is not resource-resolved;
  `Harness.Lint()` fails on path-like values at error severity, while
  `fullsend lock` and `run` stay non-fatal (print and continue)
  ([ADR 0128](ADRs/0128-preflight-check-literal-command.md)). The nested
  `validation_loop.preflight_check` runs in a minimal allowlisted environment —
  host `PATH`, `HOME`, and `TMPDIR`, runner-forced `FULLSEND_DIR` and
  `PYTHONDONTWRITEBYTECODE`, and non-credential `env.runner` declarations —
  with `${VAR}` references validated and expanded before execution; credential
  names are excluded under their own names, whether they arrive from the
  process environment or a harness declaration, and failure/timeout
  diagnostics carry only redacted command text and output.
- Preflight coverage for all scripts: a top-level `preflight_check` field is a
  single host-dependency gate for `pre_script`, `post_script`, and
  `validation_loop`, running exactly once per run — before `pre_script` and
  before sandbox creation — with the same literal-command semantics,
  path-like lint guard, and credential-safe environment as the nested check.
  In `base:` composition the field merges as a scalar: a child's non-blank
  value replaces the base's, an absent, empty, or whitespace-only child
  inherits the base's, and values never append or combine. The nested `validation_loop.preflight_check` is
  deprecated — `Harness.Lint()` warns and names the top-level replacement, and
  removal is separately gated — but existing nested checks continue to run
  after the top-level check during migration. A separately named
  resource-delivered preflight script for complex probes remains future work
  ([ADR 0129](ADRs/0129-extend-preflight-coverage-to-pre-and-post-scripts.md)).

**Open questions:**

- Does the harness live inside the sandbox (configuring the agent from within its isolation boundary) or outside it (preparing the environment before the agent starts)? (Security hooks are injected as a runner-owned `hooks.json` loaded via `--settings`; see [ADR 0027](ADRs/0027-allowed-and-disallowed-tools-for-agents.md). General harness placement remains open.)
- How is codebase context assembled? (Static peer context is selected by
  effective entity slots in
  [ADR 0178](ADRs/0178-give-agents-context-about-enabled-peers.md); broader
  repository and organization context remains open; see
  [codebase-context.md](problems/codebase-context.md).)
- How do we version and test harness configurations? (See [testing-agents.md](problems/testing-agents.md).) (Functional tests in fullsend-ai/agents test the full pipeline including harness-assembled configuration — [ADR 0052](ADRs/0052-functional-tests-for-agent-pipelines.md), [ADR 0139](ADRs/0139-agent-functional-test-suite-lives-in-agents-repo.md). Harness versioning is decided in [ADR 0127](ADRs/0127-harness-schema-versioning-and-field-types.md); per-version field-value schemas remain open.)

## Agent Runtime

The agent itself in execution — the LLM, its tool-use loop, and the interface to the model provider. Responsible for performing the assigned task within the boundaries set by the sandbox and the configuration provided by the harness.

This is the thing that actually reasons and acts. Everything else in this document exists to support, constrain, or coordinate it.

The runner talks to every runtime through one contract, so the harness, sandbox, hook scripts and credentials are shared; only the in-sandbox config directory and the way hooks are wired differ per runtime:

```mermaid
flowchart TB
  subgraph RUNNER["fullsend run — runner host"]
    direction LR
    CFG[".fullsend/config.yaml\nruntime: claude | pi | codex | opencode | dummy | dummy-playback"]
    RT["runtime.Runtime\nBootstrap · Run (+ TranscriptHandler)"]
    HOOKS["security.HookPlan\nruntime-neutral scripts (ADR 0090)"]
    CFG --> RT
  end
  subgraph SANDBOX["OpenShell sandbox — same image, policy and egress"]
    direction LR
    CC["Claude Code\nclaude -p --agent\nhooks via --settings"]
    PI["pi\npi --print --mode json\nhooks via fullsend-hooks.js"]
    CX["codex\ncodex exec --json\nhooks via hooks.json + adapter"]
    OC["opencode\nopencode run --format json\nnative security-hook plugin"]
    DM["dummy\nscripted ops\n(behaviour tests)"]
    DP["dummy-playback\nplaylist replay\n(behaviour tests)"]
  end
  RT -->|"/sandbox/claude-config"| CC
  RT -->|"/sandbox/pi-config"| PI
  RT -->|"/sandbox/codex-config"| CX
  RT -->|"/sandbox/opencode-config"| OC
  RT --> DM
  RT --> DP
  HOOKS -.-> CC
  HOOKS -.-> PI
  HOOKS -.-> CX
  HOOKS -.-> OC
  VX["Vertex AI — *.googleapis.com\nWIF: OIDC token → STS"]
  OA["OpenAI — api.openai.com\nWIF: OIDC token → run-scoped provider"]
  CC --> VX
  PI -->|"same credential path"| VX
  OC -->|"same credential path"| VX
  CX -->|"POST /v1/responses only"| OA
  classDef opt fill:#e3e9fb,stroke:#2d5be3,color:#1b2230;
  classDef def fill:#eceee8,stroke:#a9afa4,color:#1b2230;
  class PI,CX,OC opt;
  class CC,DM,DP def;
```

**Decided (implementation):**

- The `fullsend run` runner delegates in-sandbox agent execution to a
  `runtime.Runtime` interface; production orgs default to Claude Code, with
  [pi](https://github.com/earendil-works/pi) available as an opt-in second
  runtime (`runtime: pi`, Claude-on-Vertex through the same WIF credential
  path), [codex](https://github.com/openai/codex) as a third (`runtime: codex`,
  OpenAI models through a custom model provider whose bearer token comes from a
  runner-seeded file, or `gateway/` models through a runner-owned gateway
  provider ([ADR 0137](ADRs/0137-inference-gateway-credential-route.md)), with
  the sandbox tool hooks behind a translating adapter — [ADR 0099](ADRs/0099-codex-agent-runtime.md)
  and [ADR 0100](ADRs/0100-codex-sandbox-hooks.md)), and
  [OpenCode](https://github.com/anomalyco/opencode) as a fourth
  (`runtime: opencode`, Claude-on-Vertex through the same WIF credential path;
  native security-hook plugin on version 1.19.1, with security enabled for
  every role). Runtime selection is configured per repo with `runtime:` in
  `.fullsend/config.yaml` (per-agent `runtime`/`model`/`effort`/`subagents` on
  the agent's `agents:` entry sit above it and below the
  `--runtime`/`--model`/`--effort` flags and `FULLSEND_*` variables,
  [ADR 0091](ADRs/0091-per-agent-runtime-model-effort.md)) and resolved via
  `runtime.ResolveForAgent()`. Test-only runtimes — **dummy** (scripted
  operations) and **dummy-playback** (playlist-based replay of canned
  results) — execute in the real OpenShell sandbox for behaviour tests without
  inference. Bootstrap uses a portable `BootstrapInput` interface with optional
  extensions such as `SandboxHooksBootstrap` for the runtime-neutral sandbox
  tool hooks ([ADR 0090](ADRs/0090-runtime-neutral-sandbox-hooks-contract.md));
  runtimes declare further capabilities through small optional interfaces
  (`DebugLogNamer`, `ContextBridger`) rather than `Name()` checks in the runner.
  Transcript and debug artifact handling use a separate `TranscriptHandler`
  interface. See [runtimes.md](runtimes.md) for the per-runtime security feature
  matrix required when adding a new backend.
- Harness `overlays:` ([ADR 0088](ADRs/0088-cel-guarded-overlays.md)) will be
  able to set any harness field except `base`, `trigger`, `overlays`, `slug`,
  `role`, and `forge`. An overlay that sets a guarded field (any field except
  `model`, `effort`, `description`, and `doc`) may read only trusted event and
  entity fields, `runtime.forge`, and `config`; every run will record an
  overlay resolution trace in the plan output and a dedicated span
  ([ADR 0112](ADRs/0112-overlays-may-set-any-harness-field.md)).
  `human_min_role` is a guarded field whose overlay must resolve from verified
  pre-admission facts before the harness actor gate, with its selected value
  pinned through the run
  ([ADR 0151](ADRs/0151-harness-human-role-minimums.md)). Per-task model
  routing is overlays setting `model` and `effort`; when a routed model is not
  served, the runner retries once with the model and effort it would use
  without overlays, and `FULLSEND_FALLBACK_MODELS` applies as each runtime
  allows. A matching overlay will also be able to grant runtime fetch, with
  every prefix it adds, and the whole merged list once it sets
  `allow_runtime_fetch`, inside the config-level allowlist
  ([ADR 0158](ADRs/0158-overlays-may-grant-runtime-fetch-within-the-config-allowlist.md)).
  Decided, not yet implemented.
- Plugins are runtime-scoped harness resources: a harness declares `plugins:` as one list of directories in its own repository (same trust and fetch path as skills), and each entry's format decides which runtime loads it — a `plugin.json` bundle is Claude Code's, a directory pi's `-e` loader resolves is uploaded and loaded after a tree-hash preflight computed from the host copy. Each runtime names and skips the entries in the other format, so the list survives a runtime switch. Because `--no-extensions` plus explicit `-e` closes the set of code that can register tools, no per-tool declaration is needed ([ADR 0094](ADRs/0094-pi-extensions-are-harness-resources.md)).
- Pi agents select native extension tools by exact registered name from vetted
  harness extensions. Missing or ambiguous selections fail before inference;
  empty selections exclude all extension tools. Child runs retain the parent's
  permission intersection. See [Pi tool selection](runtimes/pi.md#extension-tools-and-tools).
- The runner-owned native Codex child policy covers collaboration V1 and V2.
  Bootstrap requires the `Agent` tool, harness security and a direct-route
  parent selecting V1 or V2 in the bundled model catalog (absent means V1);
  other parents keep delegation off. The runner binds child models and effort,
  registers roles and admits only fresh-context spawns after checking
  runner-held digests. V2 configuration removes direct messaging, with hook
  denial as a backstop, and hides model overrides from the spawn schema, which
  only the hook enforces; spawn and permitted control calls map to `Agent`.
  Codex gives a child of a V2 parent the V2 tools only when the child's own
  model selects V2, so a V2 parent delegates only when no child model does; a
  spawn the hook did not screen can still name a model or use a rewritten role
  file, and for it depth one rests on the hook. A V2 child's final message
  passes the ADR 0100 PostToolUse chain at `SubagentStop`, before Codex
  delivers it; a block makes the child continue, told only to reply with a
  fixed withheld notice, and nothing else passes for the rest of its turn.
  That gate fails open when its hook process fails, an errored child's error
  text is not screened, and a child that never replies with the notice runs,
  and spends tokens, until the parent interrupts it or the run ends.
  Aggregate spawn/admission reconciliation remains after-the-fact
  detection: unused admissions or missing/altered child session logs can hide
  unauthorized spawns
  ([ADR 0126](ADRs/0126-fullsend-owned-codex-subagents.md),
  [ADR 0159](ADRs/0159-codex-subagents-on-collaboration-v2.md),
  [#6970](https://github.com/fullsend-ai/fullsend/issues/6970)).

### Behaviour testing

End-to-end **behaviour tests** use the shared framework in `pkg/behaviourtest/` (with live-test infrastructure in `internal/e2etest/`); the in-repo runner and Gherkin features live under `e2e/behaviour/`. They validate deterministic platform code — dispatch routing, harness loading, sandbox policy, SCM mutations — with the LLM layer removed via the dummy and dummy-playback runtimes. Tests exercise real GitHub (and GitLab) SCM and GitHub Actions CI through pluggable drivers; Gherkin scenarios stay install-mode agnostic while runner env vars select backends. This coverage is **orthogonal** to LLM and instruction testing in [testing-agents.md](problems/testing-agents.md). See [ADR 0066](ADRs/0066-behaviour-tests-with-gherkin-and-drivers.md). The dummy runtime handles single-agent sandbox verification; the dummy-playback runtime replays canned results from an ordered playlist to enable multi-agent sequential scenarios (triage → code → review → fix) without inference ([ADR 0116](ADRs/0116-dummy-playback-runtime.md)).

**Open questions:**

- Is the runtime a single model call, a loop (plan-act-observe), or something more structured?
- How does the runtime interact with the sandbox boundaries — does it know what it can't do, or does it just hit walls? (For tool access: both — prose instructions inform the runtime, and `permissions.deny` hard-blocks execution; see [ADR 0027](ADRs/0027-allowed-and-disallowed-tools-for-agents.md). Broader sandbox interaction remains open.)
- How do we swap model providers or versions without changing the rest of the stack?
- What is the interface between the harness and the runtime? (A system prompt? A
  configuration file? An API contract?) (Decided: the runner-side contract is
  `runtime.Runtime` + `BootstrapInput`, the runtime-neutral sandbox tool-hook
  contract in [ADR 0090](ADRs/0090-runtime-neutral-sandbox-hooks-contract.md), and
  optional capability interfaces.
  Each runtime translates the harness prompt into its own instruction slot — pi's
  `APPEND_SYSTEM.md`, codex's `developer_instructions` ([ADR
  0099](ADRs/0099-codex-agent-runtime.md)) — rather than a shared format.
  Hook scripts on every runtime resolve their interpreter and `PATH` from
  agent-unwritable directories — Claude Code bakes them into the digest-checked
  `hooks.json` at Bootstrap, while Codex and pi export trusted values and deny
  each hook call when they are absent ([ADR
  0152](ADRs/0152-hook-interpreter-trust.md)).)

## Agent Identity Provider

The system that gives agents credentials to act on external services. Responsible for issuing, scoping, rotating, and revoking the identities agents use to interact with GitHub, container registries, and other APIs.

Identity is not the same as trust. An agent's identity lets it authenticate to external services; the trust model is defined by repository permissions and CODEOWNERS, not by which credentials the agent holds. (See [agent-architecture.md](problems/agent-architecture.md) — "trust derives from repository permissions, not agent identity.")

**Decided:**

- Shared GitHub reads: optional ghproxy routing through the usual layered
  configuration will let agents and processes reuse HTTP responses, backed
  by a mint cache of tokens whose granted permissions are exclusively
  read-only. Cache keys use the effective permission set within an exact host,
  target organization, repository scope, and mint trust domain; equivalent
  roles may share a token
  after independent authorization, with the actual issuer recorded separately
  from the requesting role. Write tokens stay unshared
  ([ADR 0071](ADRs/0071-share-github-api-cache-with-read-only-mint-tokens.md)).
  Decided, not yet implemented.

- Credential delivery model: four tiers — (1) prefetch + post-process for agents with enumerable inputs (zero credential access), (2) OpenShell providers + L7 egress policies for static token auth (credentials never enter sandbox), (3) host-side REST server for operations providers cannot handle — long-running operations, sandbox capability gaps, credentials in request bodies, response transformation, and multi-step atomic operations (see [ADR 0046](ADRs/0046-host-side-api-server-design.md)), (4) host files + L7 policies for complex auth requiring in-sandbox credential files. L7 policies enforce both method + path and binary-level restrictions. Providers are preferred over REST servers when viable ([ADR 0017](ADRs/0017-credential-isolation-for-sandboxed-agents.md), extended by [ADR 0025](ADRs/0025-provider-credential-delivery-for-sandboxed-agents.md)). OpenAI inference on the pi runtime is the first tier-2 use: the runner exchanges the job's GitHub OIDC token for a short-lived OpenAI access token and hands it to a run-scoped OpenShell provider, so no OpenAI credential enters the sandbox ([ADR 0092](ADRs/0092-openai-wif-credential-delivery.md)); the codex runtime reuses that provider and follows its refreshes by re-reading a runner-seeded token file through codex's `auth.command`, since its process environment cannot carry a placeholder that survives a refresh ([ADR 0099](ADRs/0099-codex-agent-runtime.md)).
- Inference gateway route: a committed `inference.gateway` block in `.fullsend/config.yaml` names an LLM gateway (`url` and `audience`) that trusts the forge's OIDC issuer directly. The route is runtime-neutral: the credential is re-seeded through a route-aware seeder (the OpenAI seeder generalised, with independent handoffs when a run uses both routes), and each runtime keeps the gateway URL runner-owned. pi, codex and Claude Code use it, and on each the `gateway/` model prefix opts a model in: pi through the pi-inference-gateway extension, codex through a runner-owned `fullsend-gateway` provider in its digest-guarded `config.toml`, on the Responses API only, and Claude Code through a runner-owned `ANTHROPIC_BASE_URL`, cleared and re-exported after `.env`, with its credential from an `apiKeyHelper` that re-reads the re-seeded token file. The runner seeds the job's OIDC token, fetched with the gateway's audience, into a run-scoped OpenShell provider as an endpoint-bound placeholder and re-seeds it before `exp`, scheduled from each token's own `exp` and `iat`. The gateway holds the upstream provider key, so the forge stores no reusable provider key. The route is selected per model by provider prefix, with no precedence order against WIF or the static key: `openai/` and other providers keep their routes, one run can mix them, and a gateway that fails never falls back. The runner owns the route only when a complete block applies; without one, the plugin-carried setup for local runs is unchanged. On pi the route is a separate `gateway` provider served by pi-inference-gateway, with a runner-rendered, digest-guarded model list taken from inline `models` or a validated `models_file` ([ADR 0137](ADRs/0137-inference-gateway-credential-route.md)). The block's `auth` field selects the credential: `oidc` (the default, as above) or `api-key`, a supported mode for gateways that cannot trust forge OIDC. In `api-key` mode the runner reads a gateway key from `FULLSEND_INFERENCE_GATEWAY_API_KEY` and puts it behind the same placeholder, egress profile and guards, with no re-seed loop. The block then applies on local runs too. There is no fallback between modes, and because the mode relies on a long-lived secret, setup and status warn about it ([ADR 0138](ADRs/0138-inference-gateway-api-key-credential-mode.md)). An opt-in setting on the block, `messages_auth_header: x-api-key`, sends the gateway credential as `x-api-key` instead of `Authorization: Bearer` for Messages-dialect models (pi `anthropic-messages` models and Claude Code), for gateways that read the key where Anthropic documents it for that API. It is valid only with `auth: api-key`; an `oidc` block that sets it is a config error. The default stays `authorization`, the other dialects and codex keep Bearer, and an `x-api-key` gateway must replace the caller's key with its own on the upstream hop ([ADR 0142](ADRs/0142-inference-gateway-x-api-key-header-for-messages-models.md); implementation in [#8370](https://github.com/fullsend-ai/fullsend/issues/8370)).
- GitHub Packages for sandboxed installs: the job's Actions workflow token is preserved as `GH_WORKFLOW_TOKEN`, refused at every harness `${}` site and in child environments and read by provider credential expansion, and a repo-level provider binds it to `npm.pkg.github.com` (read-only, enforced) and the tarball CDN (which serves pre-signed URLs); forge identity stays the minted App token, which cannot read public packages owned by another org ([ADR 0114](ADRs/0114-github-packages-via-host-bound-workflow-token-provider.md)). On GitHub Actions the runner also reads the token itself to pull a private `ghcr.io` sandbox image before sandbox creation ([#9019](https://github.com/fullsend-ai/fullsend/issues/9019)); on GitLab CI it pulls an image on the instance's container registry with the job's `CI_REGISTRY_USER` and `CI_REGISTRY_PASSWORD`, and `fullsend prepare` uses the same pull before parallel runs, and its preflight sandbox makes the gateway pull the image.
- Host-side API server design: Credential delivery tier 3 servers follow a uniform process contract (`--port`, `--token`, `--bind-address`, `/healthz`, `/tools.json`, `SIGTERM`). Network access is controlled via composable provider profiles — atomic capability profiles composed per-harness. Per-run UUID bearer tokens are delivered through OpenShell provider placeholders. File transfer uses `openshell sandbox upload/download` ([ADR 0046](ADRs/0046-host-side-api-server-design.md)).
- Per-role GitHub Apps with manifest-based creation. Each agent role gets its own app with scoped permissions. PEMs stored in Secret Manager as `fullsend-{role}-app-pem` — one secret per role, shared across orgs on a mint. `ROLE_APP_IDS` uses the same shared-per-role model (`coder` → app ID). Caller authorization is per-repo enrollment (`PER_REPO_WIF_REPOS`); org isolation is enforced via WIF conditions and installation verification ([ADR 0007](ADRs/0007-per-role-github-apps.md), [ADR 0033](ADRs/0033-per-repo-installation-mode.md)). Public multi-tenant mint (`PER_REPO_WIF_REPOS=*`) with workflow provenance limited to the shared host allowlist (upstream plus `WORKFLOW_HOST_REPOS`) is defined in [ADR 0059](ADRs/0059-public-mint-mode-with-wildcard-allowlists.md); upstream-only provenance limits which workflows can call the mint, complementing [ADR 0029](ADRs/0029-central-token-mint-secretless-fullsend.md) multi-tenant blast-radius concerns.
- Cross-org mint authorization: workflows may request tokens for a different org via optional `target_org` when the target org installs the role App and sets `FULLSEND_FOREIGN_<role>_REPOS` ([ADR 0060](ADRs/0060-cross-org-mint-authorization-via-org-variables.md)). Repo-level `FULLSEND_FOREIGN_<role>_REPOS` variables enable per-repo foreign grants (scoped to the specific target repo) and intra-org cross-repo access for per-repo callers, with disjoint authorization boundaries from org-level grants — repo-level for repo-scoped requests, org-level for installation-wide requests ([ADR 0083](ADRs/0083-repo-level-foreign-allow-list.md)).
- Mint `repos` scope: foreign mints with `repos: ["*"]` require an org-level FOREIGN grant; foreign mints with specific repos require per-repo FOREIGN grants on each requested repo (org-level grants are not consulted for repo-scoped requests). Per-repo callers (repo in `PER_REPO_WIF_REPOS`) must list exactly the requesting repository unless authorized by repo-level FOREIGN grants for other repos. Repositories not in `PER_REPO_WIF_REPOS` are denied outright; there are no org-mode repos shapes. Same-org installation-wide tokens are denied ([ADR 0077](ADRs/0077-mint-repos-scope-hardening.md), simplified in [ADR 0078](ADRs/0078-simplified-mint-authorization-policy.md)).
- Workflow-host allow-list: `WORKFLOW_HOST_REPOS` controls which repos may host workflows calling the mint for every admitted caller (default: `fullsend-ai/fullsend`; the upstream is always accepted, and there is no implicit `{org}/.fullsend` trust). Public mode is not special-cased — it uses the same per-repo validation path with `WORKFLOW_HOST_REPOS` and the basename allowlist. This separates caller enrollment from workflow-host trust ([ADR 0082](ADRs/0082-workflow-host-allow-list.md)).
- Standalone mint deployment: `cmd/mint/` provides a self-contained HTTP server that uses direct JWKS verification and filesystem PEM storage instead of GCP infrastructure. It shares the `internal/mintcore/` library with the GCF mint and adds support for custom role permissions and a fallback proxy to an upstream mint. Custom role permissions live in mintcore (not `cmd/mint/`) so that `HasRole`, `RolePermissionsForLevel`, and `CreateInstallationToken` return a unified view without callers needing to distinguish built-in from custom roles. Both the standalone and GCF mints call `ParseCustomRolePermissions` + `RegisterCustomRoleLevels` when `CUSTOM_ROLE_PERMISSIONS` is set. See the [standalone mint guide](guides/infrastructure/standalone-mint.md). For mintcore internals (platform accessors, load-site construction, WASM constraints), see the [mintcore contributor guide](contributing/mintcore.md).
- Hosted public community mint: steady-state deployment on Cloudflare Workers (JWKS + WAF + single ops console), with interim GCP Cloud Function acceptable until the Worker port is production-ready. Trust policy (`PER_REPO_WIF_REPOS=*`, shared workflow-host allowlist) is in [ADR 0059](ADRs/0059-public-mint-mode-with-wildcard-allowlists.md); deployment, edge security, monitoring, and phasing are in [ADR 0068](ADRs/0068-public-community-mint-architecture.md). Enrollment is installing the shared Apps—no per-org mint env registration ([#1145](https://github.com/fullsend-ai/fullsend/issues/1145)).
- Named privilege levels: each role defines named levels as keys — `read` and `write` are mandatory, extra named levels are allowed on custom roles. The mint looks up the requested level on the role and returns the stored permission map, or fails if the level is missing. Built-in roles statically define both `read` (all values `"read"`) and `write` (the canonical ceiling) in the permission table. The mint API accepts an optional `level` field (default `write` — temporary compatibility default; a future release will change to `read`). Flat-format `CUSTOM_ROLE_PERMISSIONS` entries are stored as both `read` and `write` (same permissions for either level). Multi-level format uses a `levels` key for distinct per-level maps; extra named levels beyond read/write are permitted. The harness `privilege_levels` flag maps run-stages to levels; omitting it defaults to `write`, preserving backward compatibility for existing harness configurations ([ADR 0073](ADRs/0073-named-mint-privilege-levels.md)).
- Installer role: the built-in `installer` role serves the managed `repos.yaml` workflows ([ADR 0101](ADRs/0101-apply-repos-yaml-on-merge-under-a-mint-installer-role.md)). Both levels are limited to the calling repository; the mint refuses other repositories, `target_org` and `["*"]` before it consults any FOREIGN grant. `installer`/`read` (contents, pull requests, variables and secrets, all read) goes only to `reusable-repos-plan.yml` on `pull_request` and `reusable-repos-drift.yml` on `schedule` from a trusted workflow host; fork pull requests get no token: `pull_request_target` is refused, and for a `pull_request` preview the mint reads the pull request with the installer App and refuses unless its head repository is the calling repository, because a fork run can hold an OIDC token when the repository grants write permissions to fork workflows. `installer`/`write` goes only to `reusable-repos-apply.yml` on `push`, pinned to a full commit SHA equal to `job_workflow_sha`, with a `ref` that names the default branch the mint reads with the installer App on every request. Issuance of `installer`/`write` is withheld (fail closed) until the protection check of [ADR 0113](ADRs/0113-verify-installer-prerequisites-with-the-installers-own-bypass-status.md) is validated ([#10343](https://github.com/fullsend-ai/fullsend/issues/10343)). The caller and manifest-change checks of [ADR 0184](ADRs/0184-bind-installer-write-to-the-caller-and-the-manifest-push.md) belong to the reusable apply workflow, not the mint.
- Adding a built-in agent role: a request must pass six tests — no path
  without a role (the user's own workflow with the job token, or an existing
  role), the agent's output needs the scope (no write access on control-plane
  scopes such as `actions` or `workflows`), the App's name shows on the issue
  or pull request where it acts, one purpose with named endpoints, every write
  group justified in combination with the others, and a need beyond one
  agent. Roles with two or more write groups get the closest review. A need
  specific to one agent goes to a custom role on its author's standalone mint
  ([ADR 0124](ADRs/0124-criteria-for-adding-a-built-in-agent-role.md)).

One concrete implementation option is [`oidcx`](https://github.com/oxidecomputer/oidcx): a service that accepts OIDC identity tokens and exchanges them for short-lived access tokens. It can mint tokens scoped to selected GitHub repositories and permissions, or to selected Oxide silos and permissions, and it also ships with a GitHub Action wrapper. In a fullsend deployment, this can be used by the sandbox entrypoint to narrow a broad GitHub App identity down to only the specific permissions an agent needs for the current run.

**Open questions:**

- ~~What identity model fits best — separate bot accounts per agent role, a single bot account with role metadata, GitHub App installations, or something else?~~ Decided in [ADR 0007](ADRs/0007-per-role-github-apps.md).
- How are credentials rotated and revoked, and who has authority to do that?
- Does the identity provider integrate with existing secrets management, or is it a new system?
- How will per-role identity work on GitLab and Forgejo, which lack GitHub's app manifest flow? GitLab uses per-role Developer-level bot PATs (Poller/Analyst/Coder) stored as protected CI/CD variables; poller state lives on dedicated HMAC-signed branches rather than Maintainer-only CI/CD variables — see [ADR 0067](ADRs/0067-gitlab-cron-polling-event-dispatch.md). The registered-role credential contract (built-in Poller/Analyst/Coder plus administrator-registered custom roles) is specified in [gitlab-role-credentials.md](contributing/gitlab-role-credentials.md); job routing (#7499, and #7782 for runtime authentication) has landed for `fullsend poll`, `fullsend run`, and `fullsend post-review`, selecting the registered role credential unconditionally and failing closed if that secret is missing — there is no shared `FULLSEND_FORGE_TOKEN` fallback.
- Which agent roles need Discussions (or other chat) write scopes, and how do those scopes map onto named mint privilege levels? Conversation participation requires least-privilege identity deltas per [ADR 0086](ADRs/0086-conversation-surface-for-agent-participation.md).
- ~~Is the inference gateway's opt-in `x-api-key` header allowed with `auth: oidc`, or only with `auth: api-key`? And what is the setting's name and shape in `inference.gateway`?~~ Decided in [ADR 0142](ADRs/0142-inference-gateway-x-api-key-header-for-messages-models.md#decision): `api-key` only, set by `messages_auth_header`.

## Agent Dispatch and Coordination Layer

The mechanism that assigns work to agents and prevents conflicts. Responsible for translating triggers (GitHub events, schedules, manual requests) into agent tasks and ensuring two agents don't work the same problem simultaneously.

The existing design principle is that [the repo is the coordinator](problems/agent-architecture.md#interaction-model-the-repo-as-coordinator) — branch protection, CODEOWNERS, status checks, and GitHub events provide coordination without a central orchestrator. The agent dispatch and coordination layer may be nothing more than the glue that connects GitHub webhooks to agent infrastructure. Or it may need to be more.

**Decided:**

- Event-driven stage dispatch runs synchronously via `workflow_call` to preserve run correlation in the GitHub Actions UI (see [ADR 0041](ADRs/0041-synchronous-workflow-call-event-dispatch.md)).
- Routing moves from workflow bash to harness CEL `trigger` expressions
  evaluated by `fullsend dispatch` with pluggable input/output drivers
  operating on a `NormalizedEvent` struct
  ([ADR 0061](ADRs/0061-harness-cel-dispatch.md), partially superseded by
  [ADR 0098](ADRs/0098-entity-first-harness-evaluation.md)).
- Per-agent trigger modes let a repository control commands, human events
  and bot events independently for built-in and custom agents. GitHub
  dispatch checks the mode alongside the agent's existing routing rules.
  GitLab, Forgejo and Jira still use their existing routers
  ([ADR 0110](ADRs/0110-per-agent-trigger-modes.md)).
- Automatic runs are serialized per harness, repository, and canonical entity. Later events do
  not cancel an active run. Each event still passes through authorization and
  CEL routing; the execution platform coalesces matching events into one
  pending follow-up, and each sandbox attempt reconciles the subject's current
  state. A resident bound process may handle that follow-up without a new
  platform execution. Authority over other comments and content discovered
  during reconciliation remains a separate decision
  ([ADR 0106](ADRs/0106-serialize-agent-runs-and-coalesce-subsequent-events.md),
  partially superseded by [ADR 0144](ADRs/0144-reuse-poll-and-entity-bound-run-processes.md)).
- Dispatch runs no follow-up stage after an agent. Every unique agent job
  publishes the `fullsend-<agent>` artifact. When a dispatch matrix repeats an
  agent, its first job keeps that name and later jobs use
  `fullsend-<agent>.matrix-<job-index>`; other agents keep their usual names.
  The composite action also accepts an optional `artifact-name` input for
  caller-defined names. Users who want to act on a result chain their own
  workflow on the shim's
  `workflow_run` event
  ([guide](guides/user/chaining-follow-up-workflows.md),
  [ADR 0124](ADRs/0124-criteria-for-adding-a-built-in-agent-role.md)).
- Per-repo **polling** complements webhook dispatch: `fullsend poll` uses poll
  input drivers to discover work from remote systems (Jira first), coordinates
  via source-native write-then-verify locks, and feeds the same dispatch pipeline
  as webhooks ([ADR 0063](ADRs/0063-polling-based-work-discovery.md)). Initial
  scope is per-repo mode only. The `jira-poll` driver no longer uses those
  locks (see the next item).
- Jira poll candidate selection: one poller per repository reads every issue
  that changed within the backfill window (`poll.backfill_window_hours` on
  `connections.jira` or `tracker.jira`, default 24), oldest change
  first unless the configured query sets its own order, skips issues whose
  Jira `updated` is not newer than their
  per-repository checkpoint, and dispatches up to
  `poll.max_dispatches_per_cycle` records per cycle (default 100,
  at most 250) within a five-minute cycle limit, with no row limit on the
  candidate pool, no random pick, and no per-issue lock
  ([ADR 0085](ADRs/0085-serve-every-changed-jira-issue.md), partially
  superseding [ADR 0063](ADRs/0063-polling-based-work-discovery.md) and
  [ADR 0160](ADRs/0160-spend-jira-poll-slots-only-on-candidates-with-new-activity.md)).
- On Jira, a person asks for an agent by label only: comments, typed
  commands such as `/fs-code` included, do not start agents there for now.
  Triage still starts by itself when a person opens or edits an issue.
  Fullsend removes the label when it starts the run or refuses the request,
  so asking again is adding the label again
  ([ADR 0096](ADRs/0096-request-agents-on-jira-by-label-only.md)).
- Jira poll actor authorization does not require the poller to administer the
  Jira project once a repository adds a `jira` provider under
  `authorization:`. With no `jira` entry, every Jira event but a comment, which
  needs no role, resolves through the admin-only project role roster. The entry
  lists Jira groups and account IDs for the `write` and `triage` roles, which
  are authoritative for the other non-label events, and Jira label-added events
  are authorized by Jira's Edit Issues permission by default. With an entry,
  the roster is loaded only under `labels: project_roles` (which, with no
  lists, resolves every event but a comment through the roster, as with no
  entry)
  ([ADR 0153](ADRs/0153-authorize-jira-poll-actors-without-project-administration.md)).
  Running the `jira-poll` driver with no `jira` entry is deprecated: the
  poller warns at start, and a later release requires the entry, with the
  two-line `labels: project_roles` entry as the migration
  ([ADR 0157](ADRs/0157-require-jira-authorization-entry-for-jira-poll.md),
  rollout in [#9005](https://github.com/fullsend-ai/fullsend/issues/9005)
  and [#9006](https://github.com/fullsend-ai/fullsend/issues/9006)).
- Jira bot label hand-off: the Jira poller does not drop label-added events
  from its own account or from accounts the `jira` entry lists by account ID.
  They are ADR 0107's bot label grant under the repository's `labels:` rule.
  Label additions from other bot accounts, such as Jira Automation, and all
  other bot events stay dropped. Harness authors keep hand-off chains
  acyclic, and a Jira-only limit of 10 such additions per issue in 24 hours
  backstops them
  ([ADR 0172](ADRs/0172-let-bot-added-labels-start-agents-on-jira.md)).
- Labels set when a Jira issue is created (target state): the poller counts
  such a label as added by the issue's creator, who needs the role the agent
  requires, from the `jira` entry's lists or from a Jira project role. The
  entry's default Edit Issues rule, which authorizes labels that people add
  later, does not cover it
  ([ADR 0182](ADRs/0182-let-labels-set-at-issue-creation-start-agents-on-jira.md)).
- Shared Jira projects (target state): when repositories share a project and
  opt in with `shared_jira`, their pollers coordinate through labels on the
  issue. One lead repository at a time runs triage and `repo-finder`, one
  step at a time per issue in changelog order, and the code agent runs only in
  target repositories once target selection is complete. The `lead:` label is
  a lock between repositories, and each run carries the identity of the lead
  turn it was dispatched for; each repository still has one poller and no lock
  of its own. Sharing repositories poll at least every 10 minutes, with the same
  Jira account, request labels and repository field, and with queries that do
  not require the request label
  ([ADR 0186](ADRs/0186-assign-shared-jira-work-through-labels.md)).
- The Jira site URL is kept for links and cloud-ID discovery, and API calls
  go through the Atlassian API gateway for the site, whose host can be
  overridden. A token with the account's email is sent with Basic auth (bot
  account) and one without an email as a Bearer token (service account), and
  a service account's OAuth 2.0 client credentials are exchanged for a
  Bearer token, so Fullsend does not ask which kind of account it holds
  ([ADR 0156](ADRs/0156-separate-jira-api-url-from-site-url.md)).
- Process lifecycle (target state): bound `fullsend run` and `fullsend poll`
  support once, resident polling, and deadline-bounded polling. Bare
  `fullsend poll` and non-CI bound runs default to once; a CI bound run with
  entity sources, eventless eligibility, a usable job deadline, and recurring
  repository-scoped poll coverage defaults to timed. Its internal timer checks
  only its bound entity, independently of optional private fullsend-to-fullsend
  wake delivery; the broad `fullsend poll` scan normally runs less often. Bound
  `run` exits after an idle period in either resident lifecycle, while a
  repository-wide `fullsend poll` may stay resident until stopped. Eventless
  work deferred at a bound run's deadline awaits `fullsend poll` rediscovery;
  event-backed work retains its pending platform execution. Each sandbox
  attempt is fresh, while one `fullsend run` call publishes only its latest
  selected cycle's validated result through the existing artifact shape and
  joins all sandbox traces under a run-level parent. A long-lived poll lifecycle
  may update that result at idle or within a response window. Current CLI and
  workflows remain one-shot
  ([ADR 0144](ADRs/0144-reuse-poll-and-entity-bound-run-processes.md)).
- Harness routing uses one CEL predicate over a required normalized entity and
  an optional prompting event. Webhooks provide low-latency candidates;
  `fullsend poll` and its input drivers enumerate and resolve scheduled
  candidates without reconstructing a complete event stream. Entity activity
  retains actor and authorization provenance; harness CEL can use entity state
  or explicit receipts to decide whether work has already been handled
  ([ADR 0098](ADRs/0098-entity-first-harness-evaluation.md), partially
  superseding [ADR 0063](ADRs/0063-polling-based-work-discovery.md)).
- Entity binding and CI integration (target state): harness `entity_kinds` maps
  named slots to kinds, with source defaulting to work item and target to the
  source kind. Repository `agents[].entities` maps those slots to lists of
  scopes. Source defaults to `[native]`; omitted target copies the effective
  source list, while additional slots require explicit bindings.
  The configuration clone selects the native provider independently of the
  runtime or CI platform. Its host and repository path supply defaults;
  provider-default connections (`github`, `gitlab`, `forgejo`) can override the
  instance, including GitHub.com to GitHub Enterprise. Reserved source names
  default to those connections and can override queries and repository scopes.
  The matching provider source and `native` resolve identically. Other provider names
  require explicit external connections and scopes when bound. A source named
  `native` is forbidden. Only source schedules work.
  Harness `entity_filters` narrows each slot's source queries
  by provider; primary selections combine for discovery and are checked before
  full CEL admission. Other slot filters apply to explicit searches only.
  GitHub source queries and harness filters share a bounded subset of native
  UI metadata filters and Boolean combinations; unsupported syntax is rejected.
  GitHub prefers GraphQL discovery with selective projections derived from
  compiled CEL dependencies, progressively acquiring further decision and actor
  evidence under ADR 0147.
  The same resolved plan drives event
  dispatch, broad polling, and bound-run checks, with CI providing trusted
  invocation and execution rather than separate agent-routing decisions.
  Installation verifies recurring discovery coverage for the effective plan
  before resident eventless cycles can run. The target
  [entity discovery contract](normative/entity-discovery/v1/) defines poll-pass
  outcomes, coverage evidence, in-memory retry, and older-candidate backfill.
  Target and additional slots make
  typed scopes available to the run without implicit joins or broadcast writes.
  Creation policy stays on connections independently of discovery; standalone
  commands without context require explicit scope selection. Deprecated
  `tracker` mappings translate in memory with warnings and preserved legacy
  command defaults
  ([ADR 0079](ADRs/0079-bind-entity-execution-through-named-sources.md),
  [configuration contract](normative/entity-source-configuration/v1/)).
- GitLab dispatch uses a native webhook fast-path for low-latency candidates and the cron-poller as the authoritative reconciliation backstop ([ADR 0125](ADRs/0125-gitlab-hybrid-webhook-poller-dispatch.md)). Native `merge_request_event` dispatch stays removed ([#7322](https://github.com/fullsend-ai/fullsend/issues/7322)). No external webhook bridge (see [ADR 0067](ADRs/0067-gitlab-cron-polling-event-dispatch.md) for the poller, credentials, and in-job gate).
- Conversation participation: GitHub Discussions (and future chat systems) enter
  dispatch as resolved entities with `entity.kind: conversation`; when a
  prompting event is available, it expresses threading on
  `transition.comment.id` / `parent_id` (`parent_id` always names the thread
  root). They reuse CEL harness triggers and ADR 0054 authorization, and write
  back through host/post-script or host-side API servers via
  `conversation.Client` — not a separate always-on chat bot and not an extension
  of `forge.Client`
  ([ADR 0086](ADRs/0086-conversation-surface-for-agent-participation.md)).
- Event-backed dispatch authorization: event-triggered paths authorize the
  prompting actor before dispatch. This includes schedule/manual dispatch
  represented as a `NormalizedEvent`, whose actor is the configured service
  identity. For ordinary human events, the target CEL path checks the actor's
  verified effective normalized role against the platform `triage` floor and
  the selected harness's `human_min_role` before CEL. The harness `role` selects
  its run identity (a mint role on GitHub or registered role credentials on
  GitLab); it defaults this human minimum to `triage` for `triage`
  and `review`, and `write` for all other roles, including custom roles. A
  top-level or trusted-fact-guarded overlay `human_min_role` may set `triage`,
  `write`, `maintain`, or `admin` without lowering the platform floor. The
  overlay is selected from verified metadata before the actor gate and its
  result is pinned through the run. Token `privilege_levels` remain a
  separate capability setting. The effective human role comes from the source
  provider or a trusted configured permission source such as `OWNERS`; harness
  CEL may narrow actor, target, or action conditions. Current GitHub bash
  guards use `triage` for observation stages and `write` for mutation stages,
  including retro on pull-request close. Go CEL dispatch applies the v1
  role-derived default per harness before CEL for ordinary
  human events; explicit or overlay minima remain target behavior. Non-GitHub
  event paths map source-native roles to normalized roles without cross-system
  identity verification. Bot actors are migrating to provider-backed exact role
  resolution: adapters classify actors from source-native metadata; recognized
  bots receive a canonical `actor.bot_role` such as `review`, and bot actors
  retain `actor.role: none` with `actor.role_verified` reflecting completion of
  the bot-role lookup; unknown or unresolved bots fail closed on non-label
  paths ([ADR 0107](ADRs/0107-bot-identity-resolution-for-dispatch-authorization.md)).
  Under ADR 0168's target state, Fullsend-authored non-label contributions use
  repository-scoped Sigstore keyless attestations based on workflow OIDC in
  preference to provider lookup. Implementations must continue to follow the
  current Authorization v1 and NormalizedEvent v1 contracts until a versioned
  contract update defines how verified attestations populate normalized actor
  fields and how each source transitions to signed identity. During migration,
  provider lookup remains a fallback for legacy objects and sources without a
  carrier; a present but invalid attestation fails closed. Under this target
  behavior, the writer signs the original create request and binds it to the
  parent entity or container that exists before the platform assigns the new
  object's ID; it makes no extra platform write solely to attach that ID, and
  the protocol accepts the documented replay limits. The target protocol's
  initial carriers cover comments, reviews, and issue or pull-request content
  across forges and Jira where the platform OIDC issuer and metadata carrier
  are supported
  ([ADR 0180](ADRs/0180-bind-role-attestations-to-the-parent-identity-on-create.md)
  decides the create-event binding). Signatures bind role and run context to
  source content, but do not make that content trustworthy or grant platform
  permissions.
  The [role attestation v1 specification](normative/role-attestation/v1/README.md)
  defines the protocol for this target state.
  Cross-repo verification remains open ([ADR 0168](ADRs/0168-authenticate-fullsend-contributions-with-role-signatures.md)).
  A verified human label addition separately grants `triage`-equivalent
  authority for its exact accepted transition and proven projection without
  synthesizing a verified actor role; a higher harness minimum also requires
  the labeler's verified effective role. Provider-verified bot label
  handoffs use a separate grant for the exact transition and its proven
  projection; label-to-agent mapping remains harness/CEL routing. At the time
  of ADR 0107, GitHub is the only production implementation; Jira is the
  second for the label grant
  ([ADR 0172](ADRs/0172-let-bot-added-labels-start-agents-on-jira.md)). CEL may
  further restrict recognized bot roles but cannot authorize an unknown bot on
  non-label paths ([ADR 0107](ADRs/0107-bot-identity-resolution-for-dispatch-authorization.md);
  [Authorization Contract v1](normative/authorization/v1/) for current dispatch;
  [Authorization Contract v2](normative/authorization/v2/) for target CEL;
  [ADR 0054](ADRs/0054-require-authorization-on-all-agent-dispatch-paths.md);
  [ADR 0151](ADRs/0151-harness-human-role-minimums.md)).
- Data security boundary (target state): each source-system record that
  fullsend controls is admitted to model input only after its exact current
  revision's actor and current authorization are verified. An ordinary human
  actor must meet the platform `triage` floor and the selected harness's
  effective `human_min_role`; registered bots use a separate provider-backed
  exact-role check. Authorization is refreshed at model-bound checkpoints,
  and a prompting event's CEL result does not authorize separate records.
  Unrecognized, unauthorized, or unattributed content is redacted.
  Host-side filtering removes hidden characters, redacts sensitive data, scans
  for prompt injection, and applies size limits before filtered,
  provenance-labelled content reaches the model. This ADR does not govern
  model-initiated direct source-system calls; future ADRs may encourage use of
  platform-originated checked data or add filtering for model-originated
  retrievals ([ADR 0133](ADRs/0133-actor-attributed-data-security-boundary.md),
  partially superseded by
  [ADR 0151](ADRs/0151-harness-human-role-minimums.md)).
- Fullsend-originated entity evaluation (target state): `fullsend poll`
  enumerates candidates, while a bound `fullsend run` may recheck only its
  canonical entity with `event == null`. Both require verified,
  non-user-assertable fullsend invocation provenance and effective platform
  eligibility; the actor of an earlier event does not authorize an eventless
  cycle. The platform classifies action-indicating categories, but acquires
  only entity data that can affect each harness's CEL predicate. The target
  CEL view admits ordinary human-originated facts that could make the
  predicate actionable only after their actors' verified effective roles meet
  the platform `triage` floor and that harness's effective `human_min_role`.
  Registered bot facts require their exact roles. The narrow label grants
  above may instead satisfy a `triage` human minimum, or the separate bot
  gate, only for exact accepted transitions and proven projections. A
  harness may narrow conditions further in CEL. A below-threshold fact is
  excluded, and unresolved authority for a potentially decisive fact cannot
  prove a false or empty result. Raw service-clock state used only to defer
  eligibility may be evaluated without unrelated history.
  With an explicit versioned platform age policy, a host-owned cache may share
  provider-verified actor roles, but not harness-specific authorization
  decisions, across checks and `poll` and bound `run` processes for no more
  than five minutes from the authoritative lookup's start. Without that policy,
  cross-check reuse is disabled. Every harness reapplies its own minimum to a
  reused role. A cache-dependent false CEL result must be rechecked after
  expiry or known invalidation within a bounded reconciliation interval. Event
  admission and model-bound content checks retain separate fresh gates.
  Partial data yields a definitive result only with proven coverage; otherwise
  `poll` or bound `run` fetches more relevant data or leaves the check
  unresolved, without launching a sandbox. Later input selection and injection
  filtering govern prompt construction. Entity-first execution remains
  disabled until the versioned normalized-entity contract defines partial
  data and coverage; [Normalized entity v1](normative/normalized-entity/v1/README.md)
  defines that field-level contract. Every run uses the harness's configured
  identity
  ([ADR 0098](ADRs/0098-entity-first-harness-evaluation.md),
  [ADR 0144](ADRs/0144-reuse-poll-and-entity-bound-run-processes.md),
  [ADR 0147](ADRs/0147-evaluate-entity-cel-over-selectively-acquired-data.md),
  [ADR 0148](ADRs/0148-reuse-verified-actor-roles-for-entity-cel.md),
  [ADR 0151](ADRs/0151-harness-human-role-minimums.md),
  [Authorization Contract v2](normative/authorization/v2/)).

- Entity-source discovery (target state): `fullsend poll` combines source
  queries into one logical candidate search per source scope. Source membership
  follows native provider semantics, with exact checks over already-fetched
  data or batched provider checks; Jira accepts native JQL, GitHub accepts a
  bounded subset of UI metadata filters and Boolean combinations, and GitLab
  starts with open/closed/all state selections. A bound `run` rechecks current
  membership before event-backed or eventless sandbox cycles. Provider-native
  selection can reflect changes excluded from the actor-filtered CEL view; it
  grants no authority and does not admit content to the model
  ([ADR 0149](ADRs/0149-coalesce-entity-source-discovery-queries.md), partially
  superseded by [ADR 0079](ADRs/0079-bind-entity-execution-through-named-sources.md)).
  Implementation and the normative query protocol are tracked in
  [#8418](https://github.com/fullsend-ai/fullsend/issues/8418) and
  [#8421](https://github.com/fullsend-ai/fullsend/issues/8421).

- Decided, partly implemented: a saga journal stores versioned JSON in the
  control repository, initially on GitLab, independently of the source forge
  and tracker. Workflow-supplied trusted host adapters claim work and reconcile
  it on subsequent invocations. They retain separate dispatch, execution and
  publication receipts for each target.
  Conditional updates and ownership generations support cross-host recovery;
  CI finalization provides only a best-effort checkpoint. Domain adapters
  retain operation, completion and compensation semantics
  ([ADR 0165](ADRs/0165-recover-work-through-repository-owned-operation-journals.md)).
  Implemented so far: the storage and host-operation primitives, as the
  experimental [`fullsend journal`](cli/journal.md) command. No existing agent
  run, poller or dispatch uses them yet; workflow integration and hosted
  conformance are tracked in
  [#9253](https://github.com/fullsend-ai/fullsend/issues/9253).
- Repository resolution for implementation epics: a two-phase resolution
  skill (optional component-mapping hints, then LLM-verified resolution
  against architecture context with cited evidence) resolves the set of
  repositories a strategy touches; a decomposition pipeline assigns
  each epic exactly one repository (one epic per planned PR). Results
  are written to a
  group-configured Jira URL field, which polling agents use as a
  discovery signal
  ([ADR 0176](ADRs/0176-repository-driven-epic-creation.md)).
- Descriptor-driven planning workloads: a decomposition pipeline's stages
  (fetch, decompose, review, revise, submit) resolve workload behavior from
  a validated, versioned descriptor selected once at entry, instead of
  hard-coding one workload's planning policy in shared code. Adding a
  workload means adding a descriptor and its policies; the legacy
  single-workload behavior is preserved as a compatibility path, and
  each workload is to own its own discovery query (decided; the caller
  supplies it today)
  ([ADR 0166](ADRs/0166-descriptor-driven-planning-workloads.md)).
- Default-agent label naming convention: default-agent-owned
  labels use lowercase `fs:<agent>:<purpose>` (with optional `/<value>`
  parameter, up to 50 characters, no whitespace, commas, or `::`) with one
  semantic owner per label and consumer-owned queue triggers
  (`fs:triage:ready`, `fs:code:ready`, `fs:review:ready`). Deterministic host
  code enforces reserved-label filtering and preserves a finite control set
  under transport limits without exempting arbitrary `fs:*` labels. Existing
  control semantics stay unchanged, rollout is consumer-first with dual-read
  compatibility, and platform-owned labels remain outside this convention
  ([ADR 0103](ADRs/0103-default-agent-label-naming-convention.md)).

**Open questions:**

- What provider query plans can support entity-first evaluation over the
  [Normalized entity v1](normative/normalized-entity/v1/README.md) contract,
  using its fields and partial-history coverage for handled-state checks? See
  [ADR 0147](ADRs/0147-evaluate-entity-cel-over-selectively-acquired-data.md)
  for selective acquisition and its authorization rules, and
  [ADR 0149](ADRs/0149-coalesce-entity-source-discovery-queries.md)
  for query combination and local routing. Named source bindings and provider
  query configuration are decided in
  [ADR 0079](ADRs/0079-bind-entity-execution-through-named-sources.md) and the
  [Entity-source configuration v1 contract](normative/entity-source-configuration/v1/README.md).
  Provider-adapter mappings, pagination and consistency proofs, and coverage
  evidence needed to establish complete discovery remain open for the discovery
  protocol.
- Is GitHub's event system sufficient for forge-native duplicate protection, or
  do we need additional coordination beyond label/state conventions and agent
  idempotency? (Jira polling per ADR 0063 used entity-property locks and runner
  lock refresh, which ADR 0085 removed for the `jira-poll` driver in favor of
  one poller per repository; ADR 0165 chooses an operation journal for
  recoverable effects, while adapter implementation and external-system
  guarantees remain open.)
- How does work assignment interact with the backlog/priority agent described in [agent-architecture.md](problems/agent-architecture.md)?
- How should a public repository's triage run in a shared Jira project keep
  the private candidates' names it reads from the issue's labels out of its
  logs and artifacts
  ([ADR 0186](ADRs/0186-assign-shared-jira-work-through-labels.md))?
- How should explicit cancellation, retry, and reassignment interact with the
  automatic event-coalescing policy in
  [ADR 0106](ADRs/0106-serialize-agent-runs-and-coalesce-subsequent-events.md)?
- Does the coordinator need state (a queue, a lock, a claim system), or can it
  be stateless and event-driven? (ADR 0165 requires durable claims for workflows
  that opt in. Adapter implementation and packaging remain open in
  [#9253](https://github.com/fullsend-ai/fullsend/issues/9253) and the
  tracker-first integration in
  [#9260](https://github.com/fullsend-ai/fullsend/issues/9260).)
- When should a conversation or thread be linked to a work item (e.g. Discussion
  → issue) so a conversation-native agent can hand off to `/fs-code` without
  violating entity-context separation ([ADR 0076](ADRs/0076-slash-command-entity-context-separation.md),
  [ADR 0086](ADRs/0086-conversation-surface-for-agent-participation.md))?
- How should concurrent agent runs that touch the same conversation thread be
  coordinated ([ADR 0086](ADRs/0086-conversation-surface-for-agent-participation.md))?
- Where do repository-resolution component mappings live long-term — with the
  consumer, or in the architecture-context repository
  ([ADR 0176](ADRs/0176-repository-driven-epic-creation.md))?
- Is the Jira component signal or noise for repository resolution — does
  maintaining a component mapping pay off, or should resolution run from the
  description and architecture context alone? The group owner decides,
  informed by the backtest's with-and-without-mapping comparison
  ([ADR 0176](ADRs/0176-repository-driven-epic-creation.md)).

## Policy Store

Where agent behavioral rules live. Responsible for holding autonomy levels, review requirements, allowed operations, and escalation rules — the configuration that governs what agents may do.

Policy is distinct from the harness (which configures *how* an agent works) and from intent (which defines *what* work is authorized). Policy defines the *boundaries* of agent behavior — what an agent is allowed to do regardless of what it's asked to do.

Each target repository's **`.fullsend/`** directory holds policy
configuration — guardrails, autonomy levels, and escalation rules governed by
the repo's CODEOWNERS and review process
([ADR 0033](ADRs/0033-per-repo-installation-mode.md)).

**Open questions:**

- How is policy versioned, and how do we ensure agents run under the correct policy version?
- Who can change policy, and what approval process governs policy changes? (See [governance.md](problems/governance.md).)
- How does policy interact with the autonomy spectrum — is the auto-merge vs. escalate decision a policy setting? (See [autonomy-spectrum.md](problems/autonomy-spectrum.md).)

## Intent Source

The system that provides authorized intent for agent work. Responsible for representing what changes are wanted, who authorized them, and at what intent authorization tier of approval.

Intent answers the question "should this change exist?" before anyone asks "is this change correct?" Without authorized intent, an agent has no basis for deciding what to work on or whether its output matches what was asked for.

Each target repository's **`.fullsend/`** directory holds the pointer to the
intent source (for example, `intent_repo: your-org/features`), so tooling
discovers where intent lives without hardcoding
([ADR 0033](ADRs/0033-per-repo-installation-mode.md)).

**Open questions:**

- What is the right representation — forge issues, a dedicated intent repo, RFCs, or tiered combinations? (See [intent-representation.md](problems/intent-representation.md).)
- How do agents verify that intent is authentic and hasn't been tampered with?
- How do different intent authorization tiers (standing rules, tactical issues, strategic features) map to different authorization requirements?
- How does intent interact with the "try it" phase — agents building exploratory drafts before authorization? (See [intent-representation.md](problems/intent-representation.md).)

## Observability

The logging, tracing, and audit layer for agent actions. Responsible for making every agent action attributable, traceable, and reviewable — both for debugging failures and for security auditability.

Observability is a cross-cutting concern that touches every other component. Each component produces signals; this component is responsible for collecting, storing, and making them useful.

**Decided:**

- JSONL reasoning trace exposure: raw JSONL conversation transcripts are extracted from sandboxes and stored with owner-scoped access. Credential scanning acts as an invariant check on [ADR 0017](ADRs/0017-credential-isolation-for-sandboxed-agents.md)'s isolation model. Agents handling data from protected sources beyond the target repo can opt in to JSONL suppression via configuration ([ADR 0021](ADRs/0021-jsonl-reasoning-trace-exposure.md)). A repo-level `artifacts` setting in `config.yaml` replaces that per-agent opt-out and can leave out transcripts or the whole artifact, for every run or per run source ([ADR 0161](ADRs/0161-repo-config-limits-run-artifact-content.md)). A repo-level `progress` setting limits what the live job log shows in the same way, down to fullsend's own status lines ([ADR 0163](ADRs/0163-repo-config-limits-live-progress-log.md)).
- Event-driven stage dispatch remains traceable end-to-end in the GitHub Actions UI by using synchronous `workflow_call` dispatch (see [ADR 0041](ADRs/0041-synchronous-workflow-call-event-dispatch.md)).
- Scheduled entity-discovery runs are attributable to the verified fullsend
  invocation identity, target repository, effective policy, harness revision,
  and resolved entity. Their CEL checks record decision and coverage evidence;
  identifiable positive witnesses retain actor provenance, while collection
  results use bounded summaries rather than a full actor-history roster.
  State-only predicates trace to the configured service identity and versioned
  policy/harness configuration. When a shared actor-role result contributes to
  CEL, the audit records its lookup time, age, and effective maximum age
  ([ADR 0098](ADRs/0098-entity-first-harness-evaluation.md),
  [ADR 0147](ADRs/0147-evaluate-entity-cel-over-selectively-acquired-data.md),
  [ADR 0148](ADRs/0148-reuse-verified-actor-roles-for-entity-cel.md)).
- Distributed tracing: framework-native OpenTelemetry instrumentation with zero-configuration baseline. Every run produces `run-telemetry.jsonl` locally; optional live OTLP export to any compatible backend. W3C trace context propagation links multi-agent pipelines into unified traces. OTEL GenAI semantic conventions enable LLM-aware backends ([ADR 0050](ADRs/0050-distributed-tracing-instrumentation.md)).
- Work-item trace continuity: the chosen topology gives each issue or change
  proposal a stable context to parent fullsend launches, with explicit span
  links for fullsend-created child entities. Behaviour-test scenarios will
  parent their own operations and created entities in one TraceID
  ([ADR 0154](ADRs/0154-correlate-work-item-and-behaviour-scenario-traces.md);
  implementation pending). Fullsend accepts stored context only when its
  signature verifies with the configured public key and its installation,
  repository, and destination entity match. Missing or invalid context uses
  the stable entity-derived context. Standard installs generate a signing key
  stored in repository secrets; BT supplies a protected signing-key source and
  verification key through install flags. GitHub, GitLab, and Forgejo use
  hidden entity-body metadata; Jira uses issue properties for fullsend- or
  BT-created issues and comment properties for issues created elsewhere.
- Eval measurements: the concept of scoring traces ([fail-open](glossary.md#fail-open)). [OTEL primary facts](glossary.md#otel-primary-facts) stay on the run trace (`run-telemetry.jsonl`); [OTEL derived products](glossary.md#otel-derived-products) are the scores (`eval-measurements.jsonl`) ([ADR 0087](ADRs/0087-eval-measurements-online-trace-scoring.md)). See [Eval Measurements](guides/infrastructure/eval-measurements.md). When `OTEL_EXPORTER_OTLP_*` is set, scores also export as `gen_ai.evaluation.result` span events on the same TraceID (same OTLP path as agent traces; fail-open).

- Tool-call span topology: every id-bearing tool call the runtime reports — Claude Code and pi; codex emits no call ids — becomes an `execute_tool` child span of its iteration's `agent` span, up to 1,024 per iteration. The spans carry semantic-convention metadata only, timed on the runner (pi spans start when `tool_execution_start` was read, others at receipt); tool content stays on the `agent` span's message record ([ADR 0108](ADRs/0108-tool-call-span-topology.md)). Mixed-model iterations additionally emit one `usage <model>` child per `per_model_usage` entry so child-provider tokens and cost are not attributed to the parent ([ADR 0050](ADRs/0050-distributed-tracing-instrumentation.md) annotation, #7550).

**Open questions:**

- What signals matter most — cost, latency, token usage, action logs, decision traces, or something else?
- ~~How do we balance detailed tracing (useful for debugging) with the volume of data agents will produce?~~ Decided in [ADR 0050](ADRs/0050-distributed-tracing-instrumentation.md): instrument all lifecycle steps comprehensively; volume is managed by backends not by suppressing data at the source.
- ~~How do we score wild agent traces for trends without a second export stack?~~ Decided in [ADR 0087](ADRs/0087-eval-measurements-online-trace-scoring.md): eval measurements write local JSONL beside telemetry when at least one new score row is produced (including `label: skip`); portable remote export uses the same OTLP config as traces (`gen_ai.evaluation.result` events). The JSONL is absent (not empty) when telemetry/manifest is missing, no traces match, or every candidate is already in the ledger.
- What is the retention and access model for agent logs? Who can see what? (JSONL trace access model decided in [ADR 0021](ADRs/0021-jsonl-reasoning-trace-exposure.md); repo-level limits on what a run artifact publishes, per run source, decided in [ADR 0161](ADRs/0161-repo-config-limits-run-artifact-content.md); repo-level limits on what the live job log shows, per run source, decided in [ADR 0163](ADRs/0163-repo-config-limits-live-progress-log.md); retention policy and broader log access remain open.)
- How does observability interact with the security requirement that "every
  action is logged, attributable, and reviewable"? Scheduled entity-discovery
  attribution is decided in
  [ADR 0098](ADRs/0098-entity-first-harness-evaluation.md); broader audit-log
  requirements remain open. (See
  [security-threat-model.md](problems/security-threat-model.md).)
- Is there a real-time monitoring requirement (agent is stuck, agent is behaving anomalously), or is observability primarily forensic?

## Agent Registry

The catalog of available agent roles and their configurations. Responsible for defining what agent types exist, what capabilities each has, and how they are instantiated.

The registry is the bridge between the abstract roles defined in [agent-architecture.md](problems/agent-architecture.md) (correctness sub-agent, intent & coherence sub-agent, security sub-agent, etc.) and the concrete runtime configurations that the harness uses to set up each agent.

Fullsend provides a base set of agent definitions. Each target repository's
**`.fullsend/`** directory extends this with repo-specific agents, following
the inheritance model: fullsend defaults, then repo baseline (`config.base.yaml`
/ harness `base:` references), then repo overrides
([ADR 0033](ADRs/0033-per-repo-installation-mode.md),
[ADR 0058](ADRs/0058-agent-registration.md)).

**Decided:**

- Config-level agent registration: an `agents` list in the per-repo config declares agent harness sources as pinned URLs or local paths, replacing compiled-in agent discovery ([ADR 0058](ADRs/0058-agent-registration.md)).
- Runtime resolution: `fullsend run <name>` resolves agents in two tiers: (1) entries from the config's `agents` list (highest priority), (2) runtime fallback to the `fullsend-ai/agents` repository for known first-party agents not in config. The agents-repo fallback is a transitional mechanism for the agent extraction; it will be removed once all users have migrated to config-driven registration (ADR 0058 Phase 5). On a GitHub host other than github.com (`GITHUB_SERVER_URL`, with `GITHUB_API_URL` set to that instance's API), the fallback resolves the ref and reads the harness through that host's API, recording it under `https://<host>/fullsend-ai/agents/raw/<sha>/…`, which must be covered by `allowed_remote_resources`; that host is also added to the run's fetch policy, which otherwise admits only `github.com` and `raw.githubusercontent.com`. The relative companion files that harness references (agent, policy, scripts) are read the same way, pinned to the same commit and subject to the same allowlist. Directory resources (a relative skill or plugin directory, or the helper files next to a script) are read the same way: the directory is listed and its files are read through that host's API at the same commit, with the same token and allowlist check, instead of by git sparse checkout from `raw.githubusercontent.com`, and are bounded by the same file-count and size limits. The offline cache lookup does not yet resolve on such a host: it still uses the `raw.githubusercontent.com` prefix. When a Forgejo agent source is configured (`FULLSEND_FORGEJO_URL`, `FULLSEND_FORGEJO_AGENTS_REPO`, `FULLSEND_FORGEJO_AGENTS_REF`), it replaces the GitHub fallback: definitions are read from that Forgejo instance, pinned to a full commit SHA, and recorded under Forgejo raw URLs that `allowed_remote_resources` must cover. A failure to resolve or read from the Forgejo source is an error; there is no fallback to GitHub (see [`fullsend run`](cli/run.md)).
- Config lookup: config entries are looked up directly via `findConfigAgentEntry`; the agents-repo fallback operates independently when the agent is not found in config. Builds on [ADR 0045](ADRs/0045-forge-portable-harness-schema.md) harness identity model.
- CLI management: `fullsend agent add|list|set|update|remove` manages config entries and auto-pins URLs to a commit SHA with an integrity hash.
- Agent generation: `fullsend agent new <name>` writes a complete custom agent — harness, agent definition, result schema, post-script, and the base policy a per-repo install does not vendor; its built-in providers are bare names whose definitions and profiles come from the `fullsend` binary — validates it with the loader dispatch uses, and registers it through the `agent add` path above. A `trigger:` is mandatory, because a trigger-less harness registers and validates and is then silently never dispatched; `--role` is a closed table of the roles the hosted mint serves, so an unservable role fails locally rather than as a `403` at first dispatch ([ADR 0102](ADRs/0102-generate-custom-agents-from-the-cli.md)).
- Functional tests: agent functional tests live in fullsend-ai/agents, not in this repo. The fullsend release gate runs the release tier (each agent's `release: true` case), and the full tier runs nightly in the agents repo against fullsend `main` ([ADR 0139](ADRs/0139-agent-functional-test-suite-lives-in-agents-repo.md), superseding [ADR 0052](ADRs/0052-functional-tests-for-agent-pipelines.md)'s `eval/` layout).

**Open questions:**

- How are new agent roles added, tested, and promoted to production? (See [testing-agents.md](problems/testing-agents.md).) (Functional tests provide a framework for testing agent roles against controlled fixtures — [ADR 0052](ADRs/0052-functional-tests-for-agent-pipelines.md); the suite lives in fullsend-ai/agents — [ADR 0139](ADRs/0139-agent-functional-test-suite-lives-in-agents-repo.md). Admission criteria for a new built-in role are in [ADR 0124](ADRs/0124-criteria-for-adding-a-built-in-agent-role.md). Promotion workflow remains open.)
- Does the registry include version information, so we can roll back to a previous agent configuration?
- How does the registry relate to the policy store — does policy reference registry entries, or are they independent?

## Reference workflow components (ADR 0002)

The [Initial Fullsend Design](ADRs/0002-initial-fullsend-design.md) describes a concrete GitHub-centric issue→merge workflow. Its **building blocks** are named below so this document and the ADR stay aligned. Descriptions are brief; the ADR is normative for behavior.

### 1. Webhook + dispatch service

Normalizes GitHub events (issue/PR/label/comment/check/merge), deduplicates flapping events, and dispatches work to agent runtimes.
ADR 0002: [Building block 1](ADRs/0002-initial-fullsend-design.md#1-webhook--dispatch-service).

### 2. Slash-command parser + ACL

Parses `/fs-triage`, `/fs-code`, `/fs-review`, and related commands and enforces who is allowed to invoke each. Commands are restricted to the entity context where their agent's inputs exist — `/fs-code` dispatches only from issues (no associated PR), `/fs-fix` and `/fs-review` only from PRs ([ADR 0076](ADRs/0076-slash-command-entity-context-separation.md)). Conversation surfaces (GitHub Discussions and future chat systems) are a separate entity context: conversation-native agents may listen on conversations/threads there, but code-mutating slash commands do not ([ADR 0086](ADRs/0086-conversation-surface-for-agent-participation.md)).
ADR 0002: [Building block 2](ADRs/0002-initial-fullsend-design.md#2-slash-command-parser--acl).

### 3. Label state machine guard

Validates legal label transitions and enforces mutual exclusion and run-start reset semantics (triage start clears **`fs:triage:duplicate`** and downstream labels; **`fs:triage:blocked`** is cleared by the post-script when a non-blocked outcome is reached; PR/review strips per ADR).
ADR 0002: [Building block 3](ADRs/0002-initial-fullsend-design.md#3-label-state-machine-guard).

### 4. triage agent runtime

Runs triage from issue `title`/`body` + GitHub-native attachments only; each run starts with **`fs:triage:duplicate`** and other reset labels cleared; duplicate detection, prerequisite detection (cross-repo), readiness, reproducibility, test handoff; can close as duplicate again if still a match, label **`fs:triage:blocked`** when progress depends on another open issue or PR, or create upstream prerequisite issues when no tracking issue exists (controlled by the `tracker.<provider>.allowed_targets` config).
ADR 0002: [Building block 4](ADRs/0002-initial-fullsend-design.md#4-triage-agent-runtime).

### 5. Duplicate / similarity search

Provides candidate duplicate retrieval and confidence scoring for triage duplicate decisions.
ADR 0002: [Building block 5](ADRs/0002-initial-fullsend-design.md#5-duplicate--similarity-search).

### 6. Repro sandbox template

Isolated environment used by triage for reproducibility checks.
ADR 0002: [Building block 6](ADRs/0002-initial-fullsend-design.md#6-repro-sandbox-template).

### 7. Test artifact formatter

Formats triage test artifacts in repo-native conventions for PR handoff.
ADR 0002: [Building block 7](ADRs/0002-initial-fullsend-design.md#7-test-artifact-formatter).

### 8. code agent runtime

Implements changes, runs local/CI-equivalent tests, handles check failures, and opens or updates a PR. Review dispatch is triggered automatically by `pull_request` events on same-repo PRs ([ADR 0164](ADRs/0164-run-the-shim-on-pull-request-for-same-repo-prs.md)).
ADR 0002: [Building block 8](ADRs/0002-initial-fullsend-design.md#8-implementation-agent-runtime).

### 9. PR sandbox / CI mirror

Execution environment for **Code** and test loops, aligned to contributor/CI toolchains.
ADR 0002: [Building block 9](ADRs/0002-initial-fullsend-design.md#9-pr-sandbox--ci-mirror).

### 10. Check failure triage

Fetches and classifies failing check logs to guide **code agent** remediation loops.
ADR 0002: [Building block 10](ADRs/0002-initial-fullsend-design.md#10-check-failure-triage).

### 11. review agent runtime

Runs N parallel **review agent** invocations and produces structured review verdicts/comments.
ADR 0002: [Building block 11](ADRs/0002-initial-fullsend-design.md#11-review-agent-runtime).

**Decided:**

- PR-level risk assessment scoring: pre-pass sub-agent computes a composite 1–5
  risk score from metadata, git history, and linked-issue signals
  ([ADR 0089](ADRs/0089-pr-risk-assessment-scoring.md)).

### 12. Coordinator merge algorithm

Aggregates review verdicts and applies labels:

- unanimous approve-merge → `fs:review:ready-for-merge` (for the **current** PR head at the end of that round only)
- unanimous rework → triggers [fix agent](agents/fix.md)
- split/conflicting (including conflicting security severities) → `fs:review:manual-review`
- each **review run start** (including push-triggered re-review) clears **`fs:review:ready-for-merge`** and its legacy alias so merge approval is never stale after new commits; the request label `fs:review:ready` is a distinct queue signal
ADR 0002: [Building block 12](ADRs/0002-initial-fullsend-design.md#12-coordinator-merge-algorithm).

### 13. Observability

Traceability layer across issue, **Triage**, **Code**, **Review**, checks, and merge for incident response and correlation across automation runs.
ADR 0002: [Building block 13](ADRs/0002-initial-fullsend-design.md#13-observability).

### 14. retro agent runtime

Retrospective analyst — examines completed or in-progress agent workflows,
identifies improvement opportunities, and files proposals as GitHub issues.
Runs automatically on same-repo PR close (merged or rejected) when the event actor has
write access, including for merge-queue events. GitLab MR close and merge use
the same threshold, expressed as Developer access. Users with write access can
also start it with `/fs-retro`; a custom retro harness role cannot lower this
write threshold.
Analyzes the full workflow graph (triage, code, review, fix agent interactions
and human interventions) and posts a summary comment on the originating PR or
issue linking to all filed proposals.

## Configuration layering

Fullsend uses a three-tier configuration inheritance model for all configuration: agent definitions, skills, plugins, policies, harness definitions, and guardrails. Each configuration tier can extend or override the one below it. Guardrails can only be tightened, never weakened.

```


  ┌──────────────────────────────────────────────────────────────────┐
  │  fullsend-ai/fullsend                    (upstream open source)  │
  │                                                                  │
  │  Framework defaults:                                             │
  │    base agents, skills, plugins, policies                         │
  │    fullsend CLI (fullsend run, fullsend install, ...)            │
  │    scaffold templates, security scanners                         │
  │                                                                  │
  │  Owned by: fullsend project maintainers                          │
  ├──────────────────────────────────────────────────────────────────┤
  │  <org>/<repo>/.fullsend/config.base.yaml          (file in repo) │
  │                                                                  │
  │  Shared baseline (read-through):                                 │
  │    vendor preset or baseline shared across repos                 │
  │                                                                  │
  │  Committed by: fullsend github setup --config                    │
  ├──────────────────────────────────────────────────────────────────┤
  │  <org>/<repo>                               (directory in repo)  │
  │                                                                  │
  │  Repo-specific overrides:                                        │
  │    AGENTS.md          per-repo agent instructions                │
  │    skills/            repo-specific skills (domain knowledge)    │
  │    .fullsend/config.yaml  overlay - adjust timeouts, agents      │
  │                                                                  │
  │  Owned by: repo maintainers (CODEOWNERS)                         │
  └──────────────────────────────────────────────────────────────────┘

  Inheritance:  fullsend defaults  <  config.base.yaml  <  config.yaml + repo files
                (base)                (preset/baseline)    (extend/tighten)
```

Per-repo installation is the only supported model. The dedicated
`<org>/.fullsend` config repo tier from the original design was removed with
per-org installation
([ADR 0044](ADRs/0044-deprecate-per-org-installation-mode.md),
[ADR 0069](ADRs/0069-ready-made-configuration-presets.md)).

Skills flow downward through this stack. A repo-level skill might encode domain knowledge ("this repo uses a custom ORM — here's how queries work"). Upstream fullsend provides foundational skills (code implementation, triage coordination, testing conventions).

AGENTS.md files follow the same layering. A repo's `.fullsend/AGENTS.md` gives agents repo-specific instructions (build commands, test patterns, architectural constraints). Role-specific agent definitions come from upstream unless the repo registers custom agents in the `agents:` list of `.fullsend/config.yaml`.

See [ADR 0003](ADRs/0003-org-config-repo-convention.md) for the historical org config repo convention and [ADR 0024](ADRs/0024-harness-definitions.md) for harness definitions.

**Decided:**

- Agent configuration: upstream defaults (agents, skills, plugins, schemas,
  harness, policies, scripts) are resolved at runtime from
  `fullsend-ai/agents`, or from vendored files when the install vendored them (`vendor: true` in
  `repos.yaml`, or `--vendor` with `github setup`; detected via `.defaults/action.yml` — see
  [ADR 0047](ADRs/0047-vendored-installs-with-vendor-flag.md)).
  Customization uses `base:` harness composition, URL resource
  references, and config-based agent registration
  ([ADR 0045](ADRs/0045-forge-portable-harness-schema.md),
  [ADR 0064](ADRs/0064-deprecate-customized-directory-overlay.md)).
- Scaffold delivery on GitHub: a commit made only of regular inline files is
  created with the `createCommitOnBranch` GraphQL mutation, so GitHub signs
  it for any credential and rulesets that require verified signatures accept
  it; the vendored bundle (streamed binary, executable mode) keeps the Git
  Data REST path, which is unsigned with user tokens
  ([ADR 0140](ADRs/0140-sign-github-scaffold-commits-via-createcommitonbranch.md)).

## Multi-org deployment model

In the self-managed per-repository deployment model, each installation
operates independently, with no shared control plane between installations.
If fullsend offers a centrally managed service, each tenant's repository
configuration will use the existing `repos.yaml` v1 manifest. The source of
truth and how service components consume it, along with the service's runtime
and deployment model, remain open ([ADR 0123](ADRs/0123-tenant-configuration-from-repos-yaml.md)).

```
  Org A                                      Org B
  ┌─────────────────────────────┐            ┌─────────────────────────────┐
  │ repo-a1                     │            │ repo-b1                     │
  │ ├── .fullsend/config.yaml    │            │ ├── .fullsend/config.yaml    │
  │ ├── .fullsend/agents/        │            │ ├── .fullsend/agents/        │
  │ └── .fullsend/skills/        │            │ └── .fullsend/skills/        │
  │                             │            │                             │
  │ repo-a2                     │            │ repo-b2                     │
  │ └── .fullsend/              │            │ └── .fullsend/              │
  └─────────────────────────────┘            └─────────────────────────────┘
                    │                                        │
                    └──────── independent installations ────┘
                                       │
                            ┌──────────┴───────────┐
                            │  fullsend-ai/fullsend│
                            │  CLI, base agents,   │
                            │  skills, scaffold    │
                            │  Releases are pulled │
                            │  independently       │
                            └──────────────────────┘
```

Each self-managed org is a fully independent instance. They choose when to
upgrade. They configure their own agents, skills, plugins, and policies. They
use their own model providers and API keys. The only shared element is the
upstream fullsend project they all pull from.

## Downstream/upstream federation

Independent orgs can optionally collaborate across the forge boundary. A downstream org — a vendor, contributor, or consumer — runs its own fullsend instance for internal work. An agent in that downstream instance can push feature proposals upstream to a project that has its own full SDLC.

```
  ┌─── Upstream Project ───────────────────────────────────────────┐
  │                                                                │
  │       Refinement ──► Prioritization ──► Execution              │
  │      ╱                                           ╲             │
  │  Discovery                                        Verification │
  │      ╲                                           ╱             │
  │       Feedback ◄─────── Monitor ◄──────── Release              │
  │          ▲                                   │                 │
  └──────────│───────────────────────────────────│─────────────────┘
             │                                   └─────────┐
             │      upstreaming agent                      │
             │     proposes enhancement                    │ release
             └────────────────────────────────┐            │
                                              │            │
  ┌─── Downstream Org (vendor/consumer) ──────│────────────│───────┐
  │                                           │            │       │
  │       Refinement ──► Prioritization ──► Execution      │       │
  │      ╱                                                 ▼       │
  │  Discovery                                        Verification │
  │      ╲                                           ╱             │
  │       Feedback ◄──── Monitor ◄──────── Delivery                │
  │                                                                │
  └────────────────────────────────────────────────────────────────┘
```

Both orgs run the full [SDLC loop](vision.md#the-agentic-sdlc). The two cross-org handoff points are:

1. **Downstream Prioritization → Upstreaming agent → Upstream Refinement.** When the downstream org's SDLC prioritizes work that belongs upstream, the handoff at Prioritization → Execution goes to an *upstreaming agent* instead of a coding agent. This agent drafts proposals (issues or PRs) and ferries them into the upstream project's Refinement or Prioritization process via the forge.

2. **Upstream Delivery → Downstream Verification.** When the upstream project delivers a release, the downstream org consumes it. The new release enters the downstream SDLC at Verification — the downstream validates against its own integration tests, compatibility requirements, and deployment constraints.

The forge (GitHub) is the interface between the two orgs. The upstream project doesn't need to know or care that the proposal was generated by an agent in a downstream fullsend instance — it evaluates contributions through its own SDLC the same way it evaluates any human or agent contribution.

This connects to the [downstream/upstream problem doc](problems/downstream-upstream.md), which explores how competing sources of strategic intent get reconciled when multiple downstream contributors propose features into the same upstream project.

## Runtime execution flow

The diagrams below show the runtime path from event to completed agent task. The installer, admin CLI, and enrollment machinery are not shown — only what happens when an agent actually runs.

The architecture is a set of concentric layers, each wrapping the next:

```
Dispatcher → Agent Runner → Sandbox → Agent Runtime → LLM
```

Each outer layer configures and constrains the layer inside it. No inner layer can modify an outer layer. Credentials exist only in the outermost layers and never cross the sandbox boundary inward.

### Abstract model

This diagram is platform-agnostic. It uses a nested-box layout to show the concentric wrapping structure: each layer wraps the one inside it, and control flows inward (setup), then outward (teardown and delivery). No specific SCM, CI system, sandbox runtime, or LLM is named.

```
event ──► DISPATCHER
          Filters event, selects agent role, dispatches run
                │
                ▼
          ╔═══════════════════════════════════════════════════════╗
          ║ AGENT RUNNER                                          ║
          ║                                                       ║
          ║ Loads harness definition for agent role:              ║
          ║   agent prompt, sandbox image, network policy,        ║
          ║   skills, pre/post scripts, validation config,        ║
          ║   output schema, host files, env vars                 ║
          ║                                                       ║
          ║ Runs pre-script on host:                              ║
          ║   validate inputs, prefetch data                      ║
          ║   may request skip, exiting before sandbox creation   ║
          ║                                                       ║
          ║ ┌───────────────────────────────────────────────────┐ ║
          ║ │ SANDBOX (ephemeral, per-run)                      │ ║
          ║ │                                                   │ ║
          ║ │ Created with image + network policy.              │ ║
          ║ │ Bootstrapped with agent def, skills, repo code,   │ ║
          ║ │ env vars, host files, security hooks.             │ ║
          ║ │ No credentials present inside this boundary.      │ ║
          ║ │                                                   │ ║
          ║ │ Pre-agent security scan (context injection).      │ ║
          ║ │                                                   │ ║
          ║ │ ┌───────────────────────────────────────────────┐ │ ║
          ║ │ │ AGENT RUNTIME                                 │ │ ║
          ║ │ │                                               │ │ ║
          ║ │ │ LLM tool-use loop:                            │ │ ║
          ║ │ │   read code, edit files, run tests, iterate   │ │ ║
          ║ │ │                                               │ │ ║
          ║ │ │ Boundaries enforced by enclosing sandbox:     │ │ ║
          ║ │ │   network policy, security hooks,             │ │ ║
          ║ │ │   no credentials, filesystem restrictions     │ │ ║
          ║ │ │                                               │ │ ║
          ║ │ │ Produces: modified repo, output artifacts     │ │ ║
          ║ │ └───────────────────────────────────────────────┘ │ ║
          ║ │                                                   │ ║
          ║ └───────────────────────────────────────────────────┘ ║
          ║                                                       ║
          ║ Extracts from destroyed sandbox:                      ║
          ║   output files, reasoning transcripts, modified repo  ║
          ║                                                       ║
          ║ Post-agent security scan (redact secrets from output) ║
          ║                                                       ║
          ║ Validation loop (if configured):                      ║
          ║   schema check on host                                ║
          ║   ├─ pass: continue                                   ║
          ║   ├─ fail + agent killed at timeout: HARD FAILURE     ║
          ║   │   (no retry; "agent timed out" error, unless an   ║
          ║   │   earlier or this iteration's output validated)   ║
          ║   ├─ fail + retries remain: re-run agent w/ feedback  ║
          ║   └─ fail + retries exhausted: HARD FAILURE           ║
          ║     (no unvalidated output emitted)                   ║
          ║                                                       ║
          ║ Runs post-script on host (outside sandbox):           ║
          ║   push code, create PR, post comments, apply labels   ║
          ║                                                       ║
          ╚═══════════════════════════════════════════════════════╝
                │
                ▼
          Results applied to external system
```

**Key invariants visible in this layout:**

- **Credentials never cross the sandbox boundary.** They exist in the agent runner layer; the sandbox and everything inside it operate without them.
- **Control flows inward (setup) then outward (teardown).** The harness configures the sandbox; the sandbox constrains the runtime. No inner layer can modify an outer layer.
- **Validation gates output.** When configured, no unvalidated output crosses from runner to external system. Exhausted retries are a hard failure, not a fallback.
- **The sandbox is ephemeral.** Created per-run, destroyed after extraction. No state carries between runs.

### MVP embodiment: GitHub + GitHub Actions + OpenShell + Claude Code

The same wrapping structure, with each layer mapped to its concrete technology.

```
GitHub event ──► SHIM WORKFLOW (.github/workflows/fullsend.yaml in the repo)
                 Evaluates dispatch conditions (event type, labels, /slash commands).
                 Calls workflow_call to upstream reusable-dispatch.yml.
                       │
                       ▼
                 ╔═══════════════════════════════════════════════════════════════╗
                 ║ DISPATCH WORKFLOW (upstream reusable-dispatch.yml)            ║
                 ║                                                               ║
                 ║ Routes the event to an agent stage and runs that stage as     ║
                 ║ an inline job (route → triage / code / review / fix / ...).   ║
                 ╚═══════════════════════════════════════════════════════════════╝
                       │
                       ▼
                 ╔═══════════════════════════════════════════════════════════════╗
                 ║ AGENT JOB (reusable-dispatch.yml, e.g. the code job)          ║
                 ║                                                               ║
                 ║ Mints OIDC token → token mint → scoped GitHub App             ║
                 ║ installation token per agent role.                            ║
                 ║ Uses scoped GitHub App tokens:                                ║
                 ║   read-only token → enters sandbox (clone, read issues)       ║
                 ║   read-write token → stays on runner (push, create PR)        ║
                 ║ Checks out caller repo, upstream defaults + target repo.      ║
                 ║                                                               ║
                 ║ ┌───────────────────────────────────────────────────────────┐ ║
                 ║ │ FULLSEND CLI (fullsend run code)                          │ ║
                 ║ │                                                           │ ║
                 ║ │ Loads harness/code.yaml:                                  │ ║
                 ║ │   agent: agents/code.md                                   │ ║
                 ║ │   image: ghcr.io/fullsend-ai/fullsend-code:latest         │ ║
                 ║ │   policy: policies/base.yaml                              │ ║
                 ║ │   providers: [vertex-ai, github, package-registries]      │ ║
                 ║ │   skills: [skills/code-implementation]                    │ ║
                 ║ │   pre_script: scripts/pre-code.sh                         │ ║
                 ║ │   post_script: scripts/post-code.sh                       │ ║
                 ║ │                                                           │ ║
                 ║ │ Pre-script: validates ISSUE_NUMBER, REPO_FULL_NAME,       │ ║
                 ║ │ URL consistency.                                          │ ║
                 ║ │                                                           │ ║
                 ║ │ ┌───────────────────────────────────────────────────────┐ │ ║
                 ║ │ │ OPENSHELL SANDBOX                                     │ │ ║
                 ║ │ │                                                       │ │ ║
                 ║ │ │ Created with --from image, --policy base.yaml.        │ │ ║
                 ║ │ │ Bootstrapped via openshell upload/exec:               │ │ ║
                 ║ │ │   agent def    → /sandbox/claude-config/agents/       │ │ ║
                 ║ │ │   skills       → /sandbox/claude-config/skills/       │ │ ║
                 ║ │ │   .env, host files (GCP creds), security hooks        │ │ ║
                 ║ │ │   target repo  → /sandbox/workspace/target-repo/      │ │ ║
                 ║ │ │                                                       │ │ ║
                 ║ │ │ Network policy enforced (L7, per-binary):             │ │ ║
                 ║ │ │   Vertex AI     → claude, node only                   │ │ ║
                 ║ │ │   GitHub API    → gh, git only                        │ │ ║
                 ║ │ │   Pkg registries → npm, pip, go                       │ │ ║
                 ║ │ │                                                       │ │ ║
                 ║ │ │ Pre-agent scan: fullsend scan context                 │ │ ║
                 ║ │ │ (injection detection on CLAUDE.md, AGENTS.md, etc.)   │ │ ║
                 ║ │ │                                                       │ │ ║
                 ║ │ │ ┌───────────────────────────────────────────────────┐ │ │ ║
                 ║ │ │ │ CLAUDE CODE (claude --agent code)                 │ │ │ ║
                 ║ │ │ │                                                   │ │ │ ║
                 ║ │ │ │ Tool-use loop:                                    │ │ │ ║
                 ║ │ │ │   read files, edit code, run tests, iterate       │ │ │ ║
                 ║ │ │ │                                                   │ │ │ ║
                 ║ │ │ │ Model: Opus (via Vertex AI)                       │ │ │ ║
                 ║ │ │ │ Security hooks active: Tirith, SSRF, secret scan  │ │ │ ║
                 ║ │ │ │ No credentials in environment.                    │ │ │ ║
                 ║ │ │ │                                                   │ │ │ ║
                 ║ │ │ │ Produces: modified repo, output artifacts         │ │ │ ║
                 ║ │ │ └───────────────────────────────────────────────────┘ │ │ ║
                 ║ │ │                                                       │ │ ║
                 ║ │ └───────────────────────────────────────────────────────┘ │ ║
                 ║ │                                                           │ ║
                 ║ │ Extracts from destroyed sandbox:                          │ ║
                 ║ │   /sandbox/workspace/output/, JSONL transcripts,          │ ║
                 ║ │   SafeDownload repo: sanitized, host settings restored    │ ║
                 ║ │   hooks, symlinks and ancestry overrides removed          │ ║
                 ║ │   downloaded Git config rebuilt from declared format      │ ║
                 ║ │   shallow state restored, or verified deepen kept         │ ║
                 ║ │ Post-agent secret scan (redact from extracted output).    │ ║
                 ║ │                                                           │ ║
                 ║ │ Post-script (scripts/post-code.sh, with PUSH_TOKEN):      │ ║
                 ║ │   1. Verify feature branch (not main/master)              │ ║
                 ║ │   2. gitleaks secret scan                                 │ ║
                 ║ │   3. pre-commit hooks                                     │ ║
                 ║ │   4. git push --force-with-lease                          │ ║
                 ║ │   5. Create/update PR with fs:review:ready label         │ ║
                 ║ │                                                           │ ║
                 ║ └───────────────────────────────────────────────────────────┘ ║
                 ║                                                               ║
                 ║ Upload artifacts (fullsend-code)                              ║
                 ╚═══════════════════════════════════════════════════════════════╝
                       │
                       ▼
                 Branch pushed, PR created with fs:review:ready label
```

**Layer mapping (abstract → MVP):**

| Abstract layer | MVP technology | ADR |
|---|---|---|
| Dispatcher | Shim workflow (`.github/workflows/fullsend.yaml`) in the repo → `workflow_call` to upstream `reusable-dispatch.yml` → inline agent job per stage → OIDC mint | [ADR 0031](ADRs/0031-reusable-workflows-for-action-installed-distribution.md), [ADR 0041](ADRs/0041-synchronous-workflow-call-event-dispatch.md) |
| Agent runner | GitHub Actions job → `fullsend run` CLI (via `fullsend-ai/fullsend@<version>` composite action) | |
| Harness store | YAML files in `.fullsend/harness/` (e.g. `code.yaml`, `triage.yaml`) | |
| Sandbox | OpenShell with per-agent L7 network policies (endpoint + binary restrictions) | |
| Agent runtime | Claude Code (`claude --agent --dangerously-skip-permissions`); pi (`pi --print --mode json`) and Codex (`codex exec --json`) as opt-in runtimes | [runtimes.md](runtimes.md) |
| Sandbox image | `ghcr.io/fullsend-ai/fullsend-code:latest` (pre-built with tools, runtimes, security scanners) | |
| Credential isolation | Read-only GitHub App token inside sandbox; write token only in post-script | [ADR 0017](ADRs/0017-credential-isolation-for-sandboxed-agents.md) |
| Validation | Host-side schema validation script with retry loop | [ADR 0022](ADRs/0022-harness-level-output-schema-enforcement.md) |
| Post-script | `post-code.sh` (in `fullsend-ai/agents`): gitleaks scan, pre-commit, push, PR creation. `post-review.sh` enforces protected paths at review time | |
| Observability | JSONL transcript extraction, security findings, trace ID correlation | [ADR 0021](ADRs/0021-jsonl-reasoning-trace-exposure.md) |

### Two runtimes inside the same sandbox

The OpenShell box above is drawn for Claude Code. With `runtime: pi` the outer layers are identical — same dispatch, same sandbox creation, same policy, same scans, same extraction — and only the innermost box changes. The diagram shows the two side by side; the amber steps are the pre-launch integrity checks — hooks.json and the hook scripts for Claude Code, the hook adapter for pi. Claude loads hooks from a runner-owned `--settings` file, but that file and the scripts it names sit in an agent-writable directory, so Claude Code verifies them against runner-held digests before each launch.

```mermaid
flowchart TB
  subgraph SB["OpenShell sandbox (per run — only a short-lived OIDC token + WIF config enter, ADR 0017/0025)"]
    direction LR
    subgraph CL["runtime: claude"]
      direction TB
      C1["/sandbox/claude-config\nagents/ · skills/ · hooks/ · hooks.json"]
      C0{"shell guard, before and after .env:\nhooks.json and hook scripts match the\nrunner-held SHA-256 digests?"}
      C2["claude -p --agent code\n--settings hooks.json\n--dangerously-skip-permissions"]
      CX["exit 97 — refuses to start on edited hooks"]
      C1 --> C0
      C0 -- yes --> C2
      C0 -- no --> CX
    end
    subgraph PL["runtime: pi"]
      direction TB
      P1["/sandbox/pi-config\nAPPEND_SYSTEM.md · settings.json · skills/\nhooks/ · fullsend-hooks.js · fullsend-edit-repair.js · fullsend-manifest.json"]
      P0{"shell guard, before .env:\nadapter present and SHA-256 = embedded copy?\nmanifest present?"}
      P2["pi --print --mode json --no-approve\n--no-extensions [-e anthropic-vertex, on Vertex] -e fullsend-hooks.js\n[-e fullsend-edit-repair.js, with edit] --tools … --model anthropic-vertex/… #lt;/dev/null"]
      PX["exit 97 — never runs unhooked\n(Run refuses earlier, exit -1, if the manifest has no hook plan)"]
      P1 --> P0
      P0 -- yes --> P2
      P0 -- no --> PX
    end
  end
  OUT["extracted: output/ · transcripts/ · debug log\nhost-written: metrics.json (runtime: …)"]
  C2 --> OUT
  P2 --> OUT
  classDef guard fill:#fbf0d6,stroke:#d98e04,color:#1b2230;
  classDef bad fill:#f8e1de,stroke:#c0392b,color:#1b2230;
  classDef opt fill:#e3e9fb,stroke:#2d5be3,color:#1b2230;
  class C0,P0 guard;
  class CX,PX bad;
  class P1,P2 opt;
```

See [runtimes.md](runtimes.md) for the control-by-control security matrix, the config-key mapping and how to select a runtime per repo.

## Repository layout (design workspace vs. web delivery)

The repository combines design documents, Go CLI code, and a small **public web** surface. **Decided:** Browser-oriented static source lives under **`web/`** (the landing page is `web/public/index.html` at `/` and the custom 404 page is `web/public/404.html`). The user-facing documentation site is built from **`docs/`** by VitePress (`npm run docs:build`) and served under `/docs/`. Cloudflare Wrangler configuration and deploy-time static assets live under **`cloudflare_site/`** (single `wrangler.toml` with `not_found_handling = "404-page"`; CI stages **`_bundle/`** on the deploy runner and copies only **`public/`** and **`worker/`** from the artifact into that tree so **`wrangler.toml` is never taken from the PR-built zip**). See [ADR 0019](ADRs/0019-web-source-and-cloudflare-site-layout.md).

The **admin installation SPA** that formerly lived under `web/admin/` was removed on
2026-08-20, together with the OAuth BFF it required in the site Worker. The site Worker
(`cloudflare_site/worker/`) is now a static-asset passthrough that needs no vars or secrets.
Installation is driven entirely by the `fullsend` CLI (`fullsend github setup`,
`fullsend repos`). This is unrelated to the **public mint** Worker, which is a separate
deployment provisioned from `internal/dispatch/cf/` and served at `mint.fullsend.sh`
([ADR 0068](ADRs/0068-public-community-mint-architecture.md)).
