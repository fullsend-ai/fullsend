# Config Reference

Complete reference for all fields available in `.fullsend/config.yaml`. For
how these fields resolve through layered configuration, see
[Layered Config Reference](../guides/infrastructure/layered-config-reference.md).
Fleet manifests can declare the same managed-configuration schema (every
field below, including `runtime` and `allowed_remote_resources`) as
`defaults.config`, `github.config`, `gitlab.config`, or per-repository
`config` in `repos.yaml` (this is not
`config_base`, which is the configuration-preset path written to
`.fullsend/config.base.yaml`); see
[Repo Management — Managed configuration](../guides/getting-started/repo-management.md#managed-configuration).
[`trace_context`](#trace_context) is the exception: only a concrete
repository entry may declare it.
For initial setup, see
[Configuring GitHub](../guides/getting-started/configuring-github.md) or
[Configuring GitLab](../guides/getting-started/configuring-gitlab.md).

```yaml
# ── Schema ───────────────────────────────────────────────────
version: "1"                         # Schema version (required)

# ── Platform ─────────────────────────────────────────────────
forge: github                        # Hosting platform: github, gitlab, forgejo (auto-detected if omitted)

# ── Operations ───────────────────────────────────────────────
kill_switch: false                   # Emergency stop — disables all agent dispatch when true

# ── Runtime ──────────────────────────────────────────────────
runtime: claude                      # Default agent runtime: claude, pi, codex, opencode

# ── Roles ────────────────────────────────────────────────────
roles:                               # Agent roles to install (determines which Apps and credentials are provisioned)
  - triage
  - coder
  - review
  - fix
  - retro
  - prioritize

# ── Agents ───────────────────────────────────────────────────
agents:                              # Registered agent sources and per-agent tuning
  - source: https://example.com/triage.yaml#sha256=abc...   # URL (requires #sha256=) or local path
    name: triage                     # Explicit name (derived from source filename if omitted)
    ref: main                        # Branch/tag resolved at adoption; used by `agent update`
    enabled: true                    # Toggle agent on/off without removing the entry
    runtime: claude                  # Per-agent runtime override
    model: opus                      # Per-agent model override (model id or provider/id)
    effort: high                     # Per-agent reasoning effort: low, medium, high, xhigh, max
    subagents:                       # Per-agent sub-agent model map (pi, codex and Claude Code)
      default: sonnet                # Fallback model for personas without an explicit entry
      code-reviewer: opus            # Model for a specific persona
    # trigger: <CEL expression>      # Routes review, retro, triage, and prioritize only
    # trigger_modes:                 # Turns existing GitHub routes on or off
    #   manual: true                 # Commands such as /fs-review. Default true
    #   human: true                  # Events from a human account. Default true
    #   bot: true                    # Events from a bot account. Default true
    # harness:                       # Changes harness settings without a base: harness
    #   timeout_minutes: 90

# ── Remote resources ─────────────────────────────────────────
allowed_remote_resources:            # URL prefixes allowed for remote resources (agents, policies, skills, plugins, profiles, providers, and base composition)
  - https://raw.githubusercontent.com/fullsend-ai/fullsend/
  - https://raw.githubusercontent.com/fullsend-ai/agents/

# ── Issue tracker ────────────────────────────────────────────
tracker:                             # Issue tracker. At most one provider block: github, gitlab, or jira
  github:
    allowed_targets:
      orgs:                          # GitHub orgs agents may create issues in
        - my-org
      repos:                         # Specific repos (owner/name) agents may create issues in
        - fullsend-ai/fullsend
        - fullsend-ai/agents
  # gitlab:
  #   allowed_targets:
  #     groups: [my-group]           # GitLab groups (projects in the group and its subgroups)
  #     repos: [my-group/sub/project] # Full project paths
  # jira:
  #   base_url: https://example.atlassian.net # Jira site URL (required with any Jira setting below)
  #   api_url: https://api.atlassian.com      # Jira API gateway URL (optional; this is the default)
  #   project: PROJ                  # This repository's Jira project key (required with base_url)
  #   allowed_targets:
  #     projects: [OTHER]            # Jira project keys for cross-project issue creation or moves
  #   poll:
  #     enabled: true                # Managed poll workflow switch (see the tracker.jira section)
  #     query: 'labels = "fullsend"'  # JQL; always scoped to project
  #     max_dispatches_per_cycle: 100 # Dispatch records at which a poll cycle stops reading issues (1-250)
  #     backfill_window_hours: 24    # Hours of changes the poller searches and can replay (1-2,562,047)

# ── Authorization ────────────────────────────────────────────
authorization:                       # Extra sources of permission for triggering agents
  - provider: owners_file            # GitHub: grant access from the repo-root Prow OWNERS file, checked before the collaborator API
  - provider: jira                   # Jira (jira-poll): who may trigger agents from Jira events
    write:                           # Fullsend role write
      groups: [example-team-developers]  # Jira group names (or group IDs)
      accounts: ["712020:00000000-0000-0000-0000-000000000000"]  # Jira account IDs
    triage:                          # Fullsend role triage
      groups_from: FULLSEND_JIRA_TRIAGE_GROUPS  # Or read a list from an environment variable (GitLab: use a name without the FULLSEND_ prefix)
      accounts: []
    labels: jira_editors             # Label-added events: jira_editors (default), allowlist, project_roles

# ── Status notifications ─────────────────────────────────────
status_notifications:
  comment:
    start: enabled                   # Post a comment when an agent starts: enabled (default), disabled
    completion: enabled              # Post a comment when an agent completes: enabled (default), on_failure, disabled
  reaction:
    start: disabled                  # Add an emoji reaction on start: enabled, disabled (default)
    completion: disabled             # Add an emoji reaction on completion: enabled, on_failure, disabled (default)

# ── Mint ─────────────────────────────────────────────────────
mint_url: https://mint.fullsend.sh   # Token mint URL for credential issuance

# ── Inference ────────────────────────────────────────────────
inference:
  provider: vertex                   # Inference backend: vertex
  project: my-gcp-project           # GCP project ID (must be provided by installer)
  region: global                     # GCP region for inference requests
  wif_provider: projects/123/locations/global/workloadIdentityPools/pool/providers/prov  # WIF provider resource name
  wif_audience: ""                   # GitLab: agent job ID token audience for an existing provider (default "fullsend")
  service_account: ""                # GitLab: service account email the agent job impersonates (default none)
  openai:                            # OpenAI Workload Identity Federation (ADR 0092)
    audience: ""                     # OpenAI WIF audience
    identity_provider_id: ""         # OpenAI WIF identity provider ID
    service_account_id: ""           # OpenAI WIF service account ID
  gateway:                           # Inference gateway credential route (ADR 0137)
    url: ""                          # Gateway URL, e.g. https://gateway.example.com or https://gateway.example.com/team-a (optional path prefix, no trailing /v1, port 443 only; plain http only for a loopback test host)
    audience: ""                     # OIDC audience the runner requests for the gateway (oidc mode)
    auth: ""                         # Credential mode: oidc (default) or api-key (ADR 0138)
    messages_auth_header: ""         # Messages-dialect credential header: authorization (default) or x-api-key (api-key mode only, ADR 0142)
    models: {}                       # Inline model list: id -> {api, compat, contextWindow, maxTokens}
    models_file: ""                  # Or: repository path to a pi-inference-gateway config file

# ── Model aliases ────────────────────────────────────────────
models:
  aliases:                           # Override fullsend's pinned model alias table per key
    opus: claude-opus-4-6            # Model id or provider/id spec
    sonnet: claude-sonnet-5
    haiku: claude-haiku-3-5
    fable: claude-fable-5-1

# ── Runner secret sources (ADR 0155) ─────────────────────────
connections:                         # Named connections to secret services
  vault:                             # Arbitrary alias; "native" is reserved
    kind: vault                      # Required; v1 supports only vault
    vault_address: https://vault.example.com  # Required, HTTPS Vault API base URL
    vault_namespace: ""              # Optional Vault Enterprise namespace
    vault_auth_path: jwt             # JWT auth mount path, without auth/ (default jwt)
    vault_role: fullsend-runner      # JWT role (default fullsend-runner)
    vault_audience: https://fullsend.sh/vault  # Job OIDC token audience (default)
secrets:                             # Source selection for eligible runner secrets
  JIRA_TOKEN:
    connection: vault                # A connections entry, or native (default when omitted)
    vault_secrets:                   # Ordered KV v2 read paths, relative to /v1/
      - kv/data/fullsend/repositories/{{repo.host}}/{{repo.full_name}}/jira
      - kv/data/fullsend/organizations/{{repo.host}}/{{org}}/shared/jira

# ── Entity sources (ADR 0079) ────────────────────────────────
# connections also holds entity provider connections:
#   jira1: {kind: jira, base_url: https://example.atlassian.net}
entity_sources:                      # Named entity scopes on entity connections
  jira_work:
    connection: jira1                # Defaults to the connection named like the source
    projects: [PROJ1, PROJ2]         # Jira: required, nonempty
    query: 'statusCategory != Done'  # Required; '' adds no filter (GitHub, Jira)
    discovery: true                  # Default true
# agents[].entities binds harness slots to source lists, for example
#   - name: triage
#     entities: {source: [native, jira_work]}

# ── Run artifacts ────────────────────────────────────────────
artifacts:
  content: all                       # Every run: all (default) | metadata | none
  by_source:                         # Per run source (event.source.system); stricter level wins
    jira: metadata                   # e.g. runs started from a Jira issue

# ── Live progress log ────────────────────────────────────────
progress:
  verbosity: full                    # Every run: full (default) | tools | quiet
  by_source:                         # Per run source (event.source.system); stricter level wins
    jira: quiet                      # e.g. runs started from a Jira issue

# ── Trace context ────────────────────────────────────────────
trace_context:                       # Trace-context keys of this repository (ADR 0154)
  installation_id: 0f1e2d3c4b5a69788796a5b4c3d2e1f0  # 32 lowercase hex characters, not all zero
  signing_key:
    secret: FULLSEND_TRACE_SIGNING_KEY # Secret holding the private key; the only accepted value
  verification_keys:
    active: <public key>             # Standard base64 of the 32-byte Ed25519 public key
    retained: [<public key>]         # Earlier public keys that still verify

# ── Role attestation (ADR 0168) ──────────────────────────────
role_attestation:
  signing: true                      # Writers sign host-side content writes (default)
  trusted_workflow_repositories:     # Workflow hosts besides fullsend-ai/fullsend
    - acme/fullsend-workflows
  allowed_workflow_files:            # Workflow basenames that may sign, or the scalar "*"
    - reusable-dispatch.yml
    - reusable-prioritize.yml
  sigstore:                          # Alternate Sigstore instance; omit for the public one
    oidc_issuer: https://ghes.example.com/_services/token
    oidc_audience: sigstore          # Default sigstore; never fullsend-mint
    server_url: https://ghes.example.com
    client_trust_config: https://config.example.com/client_trust_config.json#sha256=<64 lowercase hex>
```

## Field details

Most fields are self-explanatory from the inline comments above. This section
expands on fields where additional context helps.

### `version`

Schema version string. Must be `"1"`. Present in every config file.

### `forge`

Hosting platform for the repository (`github`, `gitlab` or `forgejo`). When
omitted, fullsend auto-detects the forge from CI environment variables. Most
installations do not need to set this explicitly. For what `forgejo` changes
in `fullsend run`, see [Forgejo runs](../cli/run.md#forgejo-runs).

### `kill_switch`

Emergency stop. When set to `true`, all agent dispatch is disabled for the
repository. Uses pointer semantics in the layered config system — `nil`
(omitted) falls through to parent; an explicit `false` is a local decision
that does not fall through. `fullsend run` checks it too and stops before
the agent starts. On GitHub, the agent jobs in fullsend's reusable workflows
also read the switch at the head of the default branch, so turning it on
there stops jobs that are already queued; see
[Kill switch](../cli/run.md#kill-switch).

**Migration from `keep_history`:** the top-level `keep_history` key is
removed. A repository's own `.fullsend/config.yaml` (and
`config.base.yaml`) still loads with the key present — the layered loader
ignores unknown keys — but managed `repos.yaml` `config:` blocks now reject
it through strict validation with an `unknown field "keep_history"` error:
delete the key from managed blocks. The key has had no effect since sticky
comments were removed (#9334); every result is posted as a new comment. The
`--keep-history` flag on the posting commands (`issues post-comment`,
`fullsend post-comment`, `fullsend post-review`) stays as a hidden no-op so
pre-cleanup post-scripts keep working; it is not listed in `--help` and no
removal release is scheduled yet.

### `runtime`

Default agent runtime for all agents in this repository. Valid values:
`claude`, `pi`, `codex`, `opencode`. `opencode` is opt-in, supports read-only and
write-capable agents on version 1.19.1, and requires `security.enabled: true` for every role.
Per-agent overrides in the `agents:` list take
precedence. Per-run overrides via `--runtime` flag or `FULLSEND_RUNTIME` env
var take precedence over both. See
[Choose a Runtime](../guides/getting-started/choosing-a-runtime.md) for
runtime comparison.

If an OpenCode harness still sets `security.enabled: false` as a workaround,
remove that setting or set it to `true`. See
[OpenCode troubleshooting](../runtimes/opencode.md#troubleshooting) for the
validation error and other migration checks.

### `roles`

Agent roles determine which GitHub Apps (and their associated credentials and
permissions) are provisioned for the repository. Valid roles: `fullsend`,
`triage`, `coder`, `review`, `fix`, `retro`, `prioritize`, `e2e`. The `fix`
role reuses the `coder` GitHub App and PEM, so no separate App or secret is
created for it. For each role's GitHub App and purpose, see
[Custom Agent Identity — Built-in roles](../guides/user/custom-agent-identity.md#built-in-roles).

Mint-only dogfood roles such as `scribe` can be registered with
`fullsend mint add-role` (and used via remote harness registration) but are
**not** valid values for `roles` until scaffold and workflow wiring lands.
Adding them under `roles` fails config validation rather than silently
no-oping.

In the layered config system, `roles` uses replace-if-set semantics — an
overlay that sets `roles` replaces the parent list entirely (no union).
Omitting the key inherits the parent's roles. See
[Layered Config Reference](../guides/infrastructure/layered-config-reference.md).

Roles also select which built-in agents the Jira poller considers (see
[Jira integration](../guides/user/jira-integration.md)). The poller considers
only the built-in triage and code agents: `triage` enables triage and `coder`
enables code. Review, fix, retro and prioritize are never fetched or
dispatched from Jira, whatever the roles. A built-in agent that no configured
role enables is never fetched or dispatched from Jira. Omitting `roles` falls
back to the parent's roles or the default roles, which select every built-in
agent, while an explicit empty list (`roles: []`) selects none, including over
a parent that lists roles. `roles: null` and a bare `roles:` behave like
omitting the key, as for other list settings that inherit from the parent.
Roles do not scope agents registered with a `source`.

### `agents`

Registered agent sources and per-agent tuning. Each entry identifies an agent
by source URL or local path, with optional overrides for runtime, model,
effort, sub-agent models, the trigger, harness settings and entity bindings.

- **`source`** — URL (must include `#sha256=<64-hex-char>` integrity hash) or
  local path. URL sources must be covered by `allowed_remote_resources`.
- **`name`** — Explicit name. When omitted, derived from the source filename
  (e.g., `triage.yaml` → `triage`). Must start with an alphanumeric character
  and contain only `[a-zA-Z0-9_-]`.
- **`ref`** — Branch or tag resolved when the agent was adopted via
  `fullsend agent add`, or last given to `fullsend agent update`. A branch
  uses its name (`ref: main`). A tag uses `tag:<name>` (`ref: tag:v1.0.0`).
  `fullsend agent update` without an argument resolves only that branch or
  tag. Empty for SHA-pinned or legacy entries.
- **`enabled`** — Toggle the agent without removing its entry. A
  suppression-only entry (`enabled: false`, no source) disables a built-in or
  parent-layer agent by name. The Jira poller evaluates the enabled,
  role-selected built-in triage and code agents without an `agents:`
  registration, so `- name: <agent>` with `enabled: false` is how you opt one
  of them out of Jira dispatch (see [`roles`](#roles) for role selection).
  On GitLab, the poller and the webhook dispatcher route every built-in agent
  unless an `agents:` entry sets `enabled: false`, whatever `roles:` says (the
  shared `config.RoutedAgentNames` rule). The managed project webhook's
  `issues_events` subscription is turned off only when both `triage` and
  `code` are explicitly disabled, and `repos install` re-syncs it. See
  [Which events the webhook subscribes to](../guides/getting-started/configuring-gitlab.md#which-events-the-webhook-subscribes-to).
- **`runtime`**, **`model`**, **`effort`** — Per-agent overrides. An
  override-only entry (no source, at least one setting) tunes a built-in
  agent by name.
- **`subagents`** — Map of persona names to model references. The `default`
  key sets the fallback for personas without an explicit entry. A `~` (null)
  value tombstones an inherited entry. Keys must be lowercase alphanumeric
  segments joined by hyphens (max 64 chars). On codex, for an agent that
  delegates, the values must be OpenAI ids and a key must name a registered
  persona or `default`; see
  [Codex › Child models](../runtimes/codex.md#child-models). On Claude Code,
  a block with a live entry registers each persona as a Claude Code agent
  with the runner-resolved model; see
  [Claude Code › Models](../runtimes/claude.md#models).
- **`trigger`** — A [CEL trigger](../guides/user/cel-triggers-reference.md)
  (a boolean over the normalized `event`). It decides routing for the
  built-in review, retro, triage and prioritize agents only: on one of those
  entries it opts the repository into CEL routing for that agent, so the
  trigger, not the dispatch workflow's built-in rules, decides when the
  agent's job starts (see
  [Choosing when review runs](../guides/user/customizing-agents.md#choosing-when-review-runs),
  [Choosing when retro runs](../guides/user/customizing-agents.md#choosing-when-retro-runs)
  and
  [Choosing when triage and prioritize run](../guides/user/customizing-agents.md#choosing-when-triage-and-prioritize-run)).
  It does not change CEL dispatch: the harness `trigger:` keeps deciding when
  custom agents run and what the Jira poller dispatches for each agent it
  considers (every enabled, role-selected built-in triage and code agent and
  every registered agent). A trigger alone
  makes a valid override-only entry for a built-in agent. Validated when the
  agent list is validated: it must compile and return a boolean. Like an
  invalid `model` or `effort`, an invalid `trigger` makes every agent run in
  the repository fail with `invalid agent config`, not only built-in routing, so
  check the expression before you merge the change.
- **`trigger_modes`** — Turns existing routes on or off without writing a
  CEL expression ([ADR 0110](../ADRs/0110-per-agent-trigger-modes.md)).
  `manual`, `human` and `bot` each inherit independently. Each switch defaults
  to on when no layer sets it. Unknown and duplicate keys are errors.
  On GitHub, dispatch
  checks the modes for built-in jobs and for custom harnesses. GitLab,
  Forgejo and Jira keep their existing routers. A command that asks that
  agent to run counts only as `manual`. `/fs-fix-stop`, a direct
  `fullsend run`, and a scheduled evaluation with no event stay outside
  these switches. A block that sets at least one switch makes a valid
  override-only entry.
  See [Turning routes on or off](../guides/user/customizing-agents.md#turning-routes-on-or-off).
- **`harness`** — A partial harness composed on the agent's harness as a
  child layer, as if it named that harness in `base:`, with nothing pinned
  ([ADR 0162](../ADRs/0162-agent-entries-may-carry-harness-overrides.md)).
  It changes harness settings without a `base:` harness, so the agent keeps
  getting agent updates. It merges by the `base:` composition rules of the
  [harness field reference](../contributing/harness-fields.md#merge-and-inheritance-rules).
  A scalar replaces the harness value. A list adds to it. Each `env`
  variable replaces the harness value, and `~` sets it empty.

  ```yaml
  agents:
    - name: review
      harness:
        env:
          runner: { REVIEW_FINDING_SEVERITY_THRESHOLD: medium }
          sandbox: { REVIEW_FINDING_SEVERITY_THRESHOLD: medium }
    - name: code
      harness:
        timeout_minutes: 90
        env:
          runner: { GITHUB_SIGNED_COMMITS: "true" }
          sandbox: { TIMEOUT_SECONDS: "5400" }
    - name: fix
      harness:
        env:
          runner: { GITHUB_SIGNED_COMMITS: "true" }
  ```

  `GITHUB_SIGNED_COMMITS: "true"` turns on signed commits for the code and
  fix agents on GitHub. The post-script publishes the agent's commits through
  the Git Data API, and GitHub signs them (see
  [Signed commits](https://github.com/fullsend-ai/agents/blob/main/docs/code.md#signed-commits)).

  `TIMEOUT_SECONDS` is `timeout_minutes` in seconds. The code, fix and review
  skills read their time limit from it, so change both together.

  - **Fields.** The block takes every harness field except `base`, `forge`
    and `runner_env`; an overlay in the block cannot set `runner_env`
    either. An unknown key fails. So does a value that no harness accepts,
    such as an unknown `effort`.
  - **`env` names.** The block cannot add a variable. A name that the
    agent's harness does not declare in that section fails. The error names
    the agent and the variable. A name counts as declared when any layer of
    the harness sets it at top level, in a `forge:` block or in an overlay. A name
    fullsend reserves in the sandbox fails in either section. Adding a
    variable still takes a `base:` harness.
  - **`schema_version`.** Absent means `1`. A block whose version differs
    from the agent's harness fails to load
    ([ADR 0127](../ADRs/0127-harness-schema-versioning-and-field-types.md)).
  - **Runtime fetch.** Like a `base:` child, the block does not inherit
    `allowed_remote_resources`, `allow_runtime_fetch` or
    `max_runtime_fetches`. `fullsend lint` warns when a block leaves out
    one that the harness or the `config.base.yaml` block sets. The warning
    names the field. To keep it, set it in the block. When both files have
    a block, set it in the `config.yaml` one. To drop the fields on purpose,
    set `allow_runtime_fetch: false` in the block; lint then does not warn.
  - **`allow_ci_variable_credential`.** The block does not inherit this
    field either. `fullsend lint` warns when a block leaves it out and the
    harness or the `config.base.yaml` block sets it to `true`. To keep it,
    set it in the block. When both files have a block, set it in the
    `config.yaml` one. To drop it on purpose, set it to `false` in the
    block; lint then does not warn. Only GitLab runs read the field, so
    lint does not warn when the forge is known and is not GitLab.
  - **Paths.** Relative paths in the block resolve against the `.fullsend`
    directory, like a local harness file's, and a path that escapes it is
    rejected.
  - **Layers.** The `config.base.yaml` block composes first, then the
    `config.yaml` block, so `config.yaml` can replace a value from
    `config.base.yaml` but not remove it. An entry in `config.yaml` with no
    block, an empty one or a null one keeps the `config.base.yaml` block.
    In `repos.yaml`, only one of the
    `defaults`, forge and repository `config` layers may set an agent's
    block, since they render into one `config.yaml`. A repository pinned to
    a `fullsend_ref` from before blocks cannot take one: `repos install`
    fails that repository and names the entry (see
    [Configuration schema of a pinned ref](../cli/repos.md#configuration-schema-of-a-pinned-ref)).
  - **Fields the entry already has.** Setting `model`, `effort` or
    `trigger` both on the entry and in the block fails, checked on the
    entry merged from both files. The built-in agents are `review`,
    `retro`, `triage`, `prioritize`, `code` and `fix`, whether or not the
    entry has a `source`. On a built-in agent, a `harness.trigger` is not
    evaluated. The configuration loads with a warning that names the agent.
    The entry's `trigger` keeps deciding routing as described above. This
    lasts until built-in agents are routed by CEL alone
    ([#2902](https://github.com/fullsend-ai/fullsend/issues/2902)).
  - **Who reads it.** `fullsend run`, `fullsend lint`, `fullsend lock` and
    dispatch, CEL dispatch and the Jira poller included, all compose the
    block. A change to it makes the agent's lock entry stale. `fullsend lock`
    composes the block on the entry's harness only. It locks a local
    `harness/<name>.yaml` that the entry does not name without the block,
    because `fullsend run` does not use that file for the entry. A non-empty
    block alone makes a valid override-only entry. On a disabled entry the
    block is not composed. It is still validated when the entry has a
    `source`.

In the layered config system, agents use keyed merge by `DerivedName()` — see
[Layered Config Reference](../guides/infrastructure/layered-config-reference.md).

For agent registration and management, see
[`fullsend agent`](../cli/agent.md) and
[Bring Your Own Agent](../guides/user/bring-your-own-agent.md).

### `allowed_remote_resources`

URL prefixes allowed for remote resources in harness files — agent sources
(`agents:` entries with URLs), policies, skills, plugins, profiles, providers,
and `base:` composition. The config-level list acts as a fallback for all URL
resolution: a URL is accepted if it matches either the harness-level or the
config-level list. Default prefixes cover the fullsend and agents repositories.
The same config-level list is also the ceiling for harness-level
`allowed_remote_resources`: whenever a harness's runtime fetch service can
start (`allow_runtime_fetch: true`, URL-sourced skill or plugin directories,
or a bare, deprecated `allowed_remote_resources` declaration), every
harness-level prefix must be covered by the config-level list (the built-in
default prefixes are included when the list is omitted or non-empty; an
explicit `allowed_remote_resources: []` stays deny-all and cannot cover a
harness prefix), and `fullsend run`, `fullsend lint` and `fullsend lock` fail
naming the uncovered entry, and fail closed when no repository config
(`config.yaml` or `config.base.yaml`) exists.

When the `GITHUB_SERVER_URL` environment variable names a GitHub host other
than `github.com` (for example a GitHub Enterprise Server), the defaults also
include the raw-content prefixes for the same two repositories on that host:
`https://<host>/fullsend-ai/fullsend/raw/` and
`https://<host>/fullsend-ai/agents/raw/`. GitHub Actions sets this variable on
every runner. No other path on that host is added.

A Forgejo agent-definition source (`FULLSEND_FORGEJO_URL`) is never added to
the defaults. To resolve built-in agents from it, list
`<FULLSEND_FORGEJO_URL>/<owner>/<repo>/raw/` here (see
[Agent definitions from a Forgejo instance](../cli/run.md#agent-definitions-from-a-forgejo-instance)).

In the layered config system, this field uses union-with-deny-all semantics:
omitted inherits from parent; explicit empty (`[]`) denies all remote
resources; a non-empty list is unioned with the parent's list. See
[Layered Config Reference](../guides/infrastructure/layered-config-reference.md).

That is the accessor-level value. Commands resolve one step further: the
`run`/`lint`/`lock` family, harness dispatch, `dispatch --route`, the
Jira poll and the agent-editing commands (`agent set/add/update/remove`)
all resolve the list through `EffectiveAllowedResources`, which
ensures fullsend's default prefixes on top of a non-empty result, so a
first-party agent source covered only by a default prefix resolves with no
configuration. `perRepoConfig.Validate` validates agents against the
same effective list, so `github setup` re-runs and `repos install`
admit the same shapes as the commands above; `config_base` preset
validation parses the preset standalone (preset list plus the
defaults, no overlay), so it is stricter than the read for
overlay-only prefixes and for a preset `[]`, and looser over a runtime
overlay `[]`; and managed `repos.yaml` validation
(`ValidateMergedManaged`) checks merged managed agents against it too.
A resolved empty list (an explicit `[]`) stays deny-all.
The rendered effective config (`EffectiveYAML`) shows the accessor-level
list, which may omit the ensured defaults.

### `tracker`

The target replacement is specified in
[ADR 0079](../ADRs/0079-bind-entity-execution-through-named-sources.md) and the
[entity-source configuration contract](../normative/entity-source-configuration/v1/):
named `connections`, `entity_sources`, and `agents[].entities` slot bindings,
with connection-scoped creation policy, in-memory legacy translation, and
deprecation warnings.
The configuration clone selects the native entity provider independently of the
execution platform. Provider-default connections (`github`, `gitlab`, `forgejo`)
can override its instance, including GitHub.com to GitHub Enterprise. Reserved
provider source names select queries and repository scopes and can be explicitly
bound; defining a source named `native` is forbidden.
The configuration model is implemented: see [`connections`](#connections),
[`entity_sources`](#entity_sources), and `agents[].entities` (under
`entity_sources`). Fullsend translates the effective
`tracker` setting in memory into the same canonical model (see
[Legacy `tracker` translation](#legacy-tracker-translation)), so `tracker`
keeps working. The Jira poller, Jira-sourced run setup (the Jira URL
variables and the agent start label), Jira status notifications,
`fullsend reconcile-status`, and the `fullsend issues` defaults read the
canonical model. They use `connections.jira`, declared explicitly or
translated from `tracker.jira`, with the `FULLSEND_JIRA_*` credentials. A Jira
connection under another name has no credential binding and is refused. The
`fullsend repos` lifecycle still reads `tracker` directly until it is
ported.

The issue tracker, as a single provider-discriminated mapping. `tracker` holds
at most one provider block — `github`, `gitlab`, or `jira` — and the block that
is present selects the provider. It is the default backend for the `--tracker`
flag of `fullsend issues` commands (distinct from `forge`: a repository hosted
on GitHub may track issues in Jira), and its `allowed_targets` restrict where
agents may create issues. Declare a provider with no extra targets as an empty
block (for example `tracker: {jira: {}}`). When omitted, no provider is
selected, `--tracker` is required on every `fullsend issues` invocation, and
agents cannot create issues outside the repository they run in. Validation
rejects a `tracker` mapping with more than one provider block. See
[Jira Integration](../guides/user/jira-integration.md) for cross-platform
setup.

- **`tracker.github.allowed_targets.orgs`** — GitHub organizations. All repos
  in these orgs are allowed.
- **`tracker.github.allowed_targets.repos`** — Specific repos in exactly
  `owner/name` format.
- **`tracker.gitlab.allowed_targets.groups`** — GitLab groups (full group
  path). Projects in the group and its subgroups are allowed.
- **`tracker.gitlab.allowed_targets.repos`** — Specific projects by full
  project path (for example `group/subgroup/project`).
- **`tracker.jira.allowed_targets.projects`** — Jira project keys (an
  uppercase letter followed by uppercase letters, digits, or underscores).

#### `tracker.jira` connection and polling settings

`tracker.jira` also holds the Jira site, project, and poller settings. The
mapping can be set in `.fullsend/config.yaml` or in a repository's managed
`config:` block in `repos.yaml`:

```yaml
tracker:
  jira:
    base_url: https://example.atlassian.net
    api_url: https://api.atlassian.com
    project: PROJ
    allowed_targets:
      projects: [OTHER]
    poll:
      enabled: true
      query: 'labels = "fullsend" AND statusCategory != Done'
      max_dispatches_per_cycle: 100
      backfill_window_hours: 24
```

- **`tracker.jira.base_url`** — The Jira site URL. It must be an `https` URL
  with no credentials, query, or fragment. It has no default. When
  `fullsend run` mints the sandbox's Jira token from OAuth 2.0 client
  credentials, set `base_url` and `project`: the run looks up this site's
  cloud ID and limits the `jira` provider to it, and fails before minting
  without them. See
  [Read-only Jira access from the sandbox](../guides/user/jira-integration.md#read-only-jira-access-from-the-sandbox-jira-provider).
- **`tracker.jira.api_url`** — The Jira API gateway URL. It is optional and
  defaults to `https://api.atlassian.com`. It is validated like `base_url`.
  Fullsend's shared Jira client sends REST requests to
  `{api_url}/ex/jira/{cloudId}/rest/api/3/...`. It discovers the cloud ID
  from `{base_url}/_edge/tenant_info` and keeps `base_url` for issue browse
  links. An override must serve the same gateway path layout. The Jira
  poller (`fullsend poll --input-driver jira-poll`), `fullsend issues`,
  run-status updates, and `fullsend reconcile-status` all use this client.
  `api_url` holds only the gateway host. It is not the same as the
  `JIRA_API_URL` variable that `fullsend run` sets for Jira-sourced agent
  runs. That variable is the full per-site base `{api_url}/ex/jira/{cloudId}`
  that agents append `/rest/api/3/...` to. For those runs `fullsend run` also
  sets `JIRA_BASE_URL` to `base_url`. See
  [Jira connection variables in agent runs](../guides/user/jira-integration.md#jira-connection-variables-in-agent-runs).
  When `fullsend run` mints the sandbox's Jira token, leave `api_url` unset
  or set it to `https://api.atlassian.com`. Any other value makes the run
  fail before minting, because the `jira` provider allows only that gateway.
- **`tracker.jira.project`** — The key of the single Jira project for this
  repository. It is not a fallback project, and it has no default.
- **`tracker.jira.run_label`** — Optional label added to the source Jira issue
  when any Jira-sourced agent run starts, before sandbox setup. Default: empty
  (disabled, with a skip log). Use a nonempty name without whitespace or control
  characters, for example `fs-code-agent`; no product-branded label is supplied.
  Configuration validation rejects invalid names. At runtime, an invalid name
  produces a warning and skips the run label without blocking Jira runs or
  polling. Other labels are preserved, except the label that asked for the run,
  which fullsend removes whether or not a run label is set, unless the run
  label has the same name (see
  [the Jira guide](../guides/user/jira-integration.md#the-label-that-asks-for-a-run-comes-off)).
  Adding the run label sends no update when the issue already has it. This
  runs independently of status-comment settings. API failures warn without
  failing the run. The label remains after cancellation or failure.
  Choose a name that does not collide with your poll query's trigger/exclusion
  labels, and that no harness `trigger:` matches: the poller's own account
  adds the run label, and a label it adds can start agents (see
  [Labels that bots add](../guides/user/jira-integration.md#labels-that-bots-add)).
  See [Tracking runs in Jira](../guides/user/jira-integration.md#tracking-runs-with-an-optional-label).
- **`tracker.jira.poll.enabled`** — Controls the managed poll workflow. `true`
  installs or enables it, `false` removes or disables it. When `poll` or
  `poll.enabled` is omitted, the workflow is not installed. `fullsend poll
  --input-driver jira-poll` also reads it: unless it is `true`, the poller
  skips the cycle without contacting Jira, and writes an empty dispatch
  list to `--output` when that flag is set. It does not affect
  `fullsend issues`. `fullsend repos install`
  converges it. When it is `true`, install writes the Jira credentials from
  `--jira-token` and `--jira-email`, or the OAuth client ID and secret, and
  ensures the managed poll resources.
  When it is `false` or omitted, install removes those resources and keeps
  the credentials. On GitHub, install manages
  `.github/workflows/fullsend-poll-jira.yml`. On GitLab, it manages the
  `fullsend jira poll` pipeline schedule. See
  [Jira polling](../cli/repos.md#jira-polling).
- **`tracker.jira.poll.query`** — The JQL the poller runs. It defaults to
  `statusCategory != Done`. The query is always scoped to `project` and to
  the backfill window, 24 hours by default: the poller runs
  `(project = "<project>" AND (<query>)) AND updated >= "-<hours>h"` and keeps a
  trailing `ORDER BY` at the end. The parentheses in the query must be
  balanced. For example, the query above runs as
  `(project = "PROJ" AND (labels = "fullsend" AND statusCategory != Done)) AND updated >= "-24h" ORDER BY updated ASC`.
  Without an `ORDER BY` the poller sorts oldest change first
  (`ORDER BY updated ASC`), which is recommended. A query with its own
  `ORDER BY` is searched in that order. A query that sorts newest change
  first logs a WARNING every cycle. That includes `ORDER BY updated DESC`,
  and `ORDER BY updated` with no direction, which Jira sorts the same way.
  Under a sustained backlog, newest change first can leave the older
  requests waiting until they leave the window. See
  [Custom JQL](../guides/user/jira-integration.md#custom-jql).
- **`tracker.jira.poll.max_dispatches_per_cycle`** — The number of dispatch
  records at which a poll cycle stops reading issues. A whole number from 1
  to 250; it defaults to 100. The poller serves issues in the query's order
  and takes all of an issue's records or none, so an issue that does not fit
  in the room left waits for the next cycle, and an issue with more records
  than the limit is dispatched alone. The limit sets how fast a backlog
  drains: a request that waits longer than the backfill window is
  lost. 250 is GitHub's limit of 256 jobs in a matrix less a small margin.
  New after fullsend v0.58.0: a CLI or reusable workflow of that release or
  an older one can't load a config that sets it, so polling and every other
  command that reads the config stop. Set it after the upgrade. A config
  that declares `connections.jira` directly sets it as
  [`connections.jira.poll.max_dispatches_per_cycle`](#connections), on a
  release after v0.59.0. See
  [Poll coordination](../guides/user/jira-integration.md#poll-coordination).
- **`tracker.jira.poll.backfill_window_hours`** — The length of the poller's
  backfill window in whole hours, from 1 to 2,562,047; it defaults to 24.
  The window is how far back the search reaches, how far back the first poll
  of an issue reads, and where a `lastCheck` older than the window is clamped
  to. A request that waits longer than the window is lost, and so is activity
  from a stop of the poller that lasts longer. Set it to the longest stop the
  deployment must survive. A longer window has three costs: a missing or
  rewound `lastCheck` replays requests as old as the window; an issue the
  poller cannot write to, or cannot read in time, is retried every cycle for
  as long as the window; and every cycle lists every issue that changed
  within the window, so a window that holds more issues than a cycle can
  list makes the poller fall behind while its runs still succeed, with only
  a WARNING in the run log. New after fullsend v0.59.0: a CLI or reusable
  workflow of that release or an older one can't load a config that sets it,
  so polling and every other command that reads the config stop. Set it after
  the upgrade. A config that declares `connections.jira` directly sets it as
  [`connections.jira.poll.backfill_window_hours`](#connections). See
  [Poll coordination](../guides/user/jira-integration.md#poll-coordination).

`base_url` and `project` are required once `base_url`, `api_url`, `project`,
a nonempty `run_label`, or `poll` is set. A mapping that only selects Jira (`jira: {}`) or only sets
`allowed_targets` stays valid. This includes a mapping migrated from the
legacy scalar `tracker: jira`.

Credentials are never part of this mapping. Keys such as `token`,
`api_token`, `email`, `password`, `client_id`, or `client_secret` are
rejected. Supply either a Jira token and optional account email as the
`FULLSEND_JIRA_TOKEN` and `FULLSEND_JIRA_EMAIL` repository secrets, or an
Atlassian service account's OAuth 2.0 client ID and secret as
`FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET`. These credential
sets are mutually exclusive. The shared Jira client treats the token as a
scoped API token. When `FULLSEND_JIRA_EMAIL` is set, the client uses Basic auth
with that email and a scoped user token (a bot user). When it is absent, the
client sends the token as a Bearer token from a scoped
service account. The token string does not show its type, so the email alone
selects the mode. An Atlassian service account can use an OAuth 2.0
credential instead of a token. Supply it as the `FULLSEND_JIRA_CLIENT_ID`
and `FULLSEND_JIRA_CLIENT_SECRET` repository secrets, and leave
`FULLSEND_JIRA_TOKEN` and `FULLSEND_JIRA_EMAIL` unset. Setting both
credential types, or only one of the client ID and secret, is an error. The
client exchanges the credential with the `client_credentials` grant at
`https://auth.atlassian.com/oauth/token`. It sends the resulting Bearer
access token to the same `api_url` gateway and refreshes it before it
expires. The OAuth app needs a scope for each call fullsend makes. Grant the
classic scope. Use a granular scope only when the app cannot take the classic
one. `write:issue.property:jira` passes the poller's property check and does
not authorize the label edit. See
[Required OAuth 2.0 scopes](../guides/user/jira-integration.md#required-oauth-20-scopes).

| Call | Classic scope | Granular scope |
|---|---|---|
| Poller preflight, `GET /rest/api/3/myself` | `read:jira-user` | `read:user:jira`, `read:application-role:jira`, `read:group:jira`, `read:avatar:jira` |
| Issue search and read | `read:jira-work` | Use the classic scope |
| Add a comment | `write:jira-work` | Use the classic scope |
| Transition an issue | `write:jira-work` | `write:issue:jira`, `write:issue.property:jira` |
| `GET /rest/api/3/issue/{issueIdOrKey}` before a label change | `read:jira-work` | `read:issue:jira`, plus the other read scopes [Atlassian lists for this call](https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-issues/#api-rest-api-3-issue-issueidorkey-get) |
| `PUT /rest/api/3/issue/{issueIdOrKey}` to add or remove a label | `write:jira-work` | `write:issue:jira` |

Other unknown keys under
`tracker.jira`, `tracker.jira.poll`, and `tracker.jira.allowed_targets` are
rejected too.

`fullsend poll --input-driver jira-poll` reads the Jira site, API gateway,
project set, and query only from the effective entity-source configuration.
A `tracker.jira` block with `base_url` and `project` becomes a one-project
scope, and its `poll.enabled` decides whether the poller runs. Alternatively,
the poller polls each Jira [entity source](#entity_sources) with `discovery`
enabled (the default), and passes the source's whole `projects` list to the
search. The poller is an event poller: it forwards each Jira event, except a
comment, which starts no agent on Jira
([ADR 0096](../ADRs/0096-request-agents-on-jira-by-label-only.md)), to the
enabled agents whose triggers accept it, so `agents[].entities` bindings
neither select nor exclude a source. Set `discovery: false` on a Jira source
the poller must not poll, such as a lookup-only scope. The selected sources
must share one Jira connection and one query, and their projects are
combined. Sources with different connections or queries fail as
unsupported. The poller uses the job's default
Jira credentials (`FULLSEND_JIRA_*`) only for the default connection,
`connections.jira`, whether it is declared explicitly or translated from
`tracker.jira`. A selected source on a Jira connection with any other name is
refused. Before reading the credentials, the poller checks that the
connection's `base_url` and `api_url` are https URLs without credentials. It
then looks up the site's cloud ID through the site's public `tenant_info`
endpoint, without credentials, and sends the credentials only to that
tenant's path on the `api_url` gateway. If the lookup fails, no credential is
sent. The translated source is named `jira`. The removed `--jira-url`,
`--jira-project`, and `--jql` flags are rejected, and environment variables
such as `JIRA_BASE_URL` are not read. The poller authenticates with the
shared Jira client: `FULLSEND_JIRA_TOKEN` is required and
`FULLSEND_JIRA_EMAIL` is optional, or `FULLSEND_JIRA_CLIENT_ID` and
`FULLSEND_JIRA_CLIENT_SECRET` replace both, as described above. The legacy
`JIRA_TOKEN` and `JIRA_USER_EMAIL` variables are not used by the poller.

The `fullsend issues` commands (`get`, `find-duplicates`, `create`, `post-comment`, `link`, `transition`,
`add-label`, `remove-label`, `list-components`, `add-component`,
`remove-component`, `get-fields`, `set-fields`),
`fullsend run` Jira status updates, and `fullsend reconcile-status` read the
Jira connection only from these settings, with no flag or environment
fallback: `base_url` and `project` must be set, and Jira API calls fail
without them. `project` is the default `--project` of the issues commands.
`fullsend issues create`, `fullsend issues transition`,
`fullsend issues post-comment`, `fullsend issues add-label`,
`fullsend issues remove-label`,
`fullsend issues add-component`, `fullsend issues remove-component`,
`fullsend issues set-fields`, and `fullsend issues link` refuse any other Jira
project unless it is listed in `allowed_targets.projects`. See
[Issue commands](../guides/user/issues-commands.md#jira-connection-settings).

For GitHub and GitLab the scopes are additive: a destination is allowed if it
matches a configured org or group, or a configured repo. Malformed entries
are rejected: an empty org or group, an org containing `/`, a GitHub repo not
in `owner/name` form, a GitLab path with empty segments or a repo without a
namespace, or an invalid Jira project key.

The repository agents run in is always allowed, so it does not need an
entry. The default GitHub per-repo configuration generated without a preset lists
both `fullsend-ai/fullsend` and `fullsend-ai/agents` in
`tracker.github.allowed_targets.repos`,
so retro proposals and triage prerequisites can reach the platform or agent
repository that owns the change. These are installation defaults, not an
automatic grant for every repository in `allowed_remote_resources`.
Fresh GitLab installations instead record an explicit empty
`tracker.gitlab.allowed_targets` policy: cross-project targets must be
configured for the GitLab host.
Explicit settings are preserved. Retro and triage post-scripts currently read
only the overlay (`.fullsend/config.yaml`), not the preset
(`.fullsend/config.base.yaml`). Until
[agents#1728](https://github.com/fullsend-ai/agents/issues/1728) is fixed,
preset users must declare the required
`config.tracker.<provider>.allowed_targets` in the
managed repository’s `repos.yaml` entry and rerun `fullsend repos install`,
or edit `.fullsend/config.yaml` for an unmanaged installation. Updating only
the preset does not enable these cross-repository operations. Include all
targets the post-scripts need in the overlay policy.
Existing installations retain their permissions on upgrade; on GitHub, to opt in, add
`fullsend-ai/agents` to the existing target list in the managed repository’s
`repos.yaml` configuration, or in `.fullsend/config.yaml` for an installation
not managed through `fullsend repos`. Preserve any other targets you need.

In the layered config system, `tracker` replaces the parent's whole object
when set, so layers never combine two providers. See
[Layered Config Reference](../guides/infrastructure/layered-config-reference.md).

**Breaking change — migration from the scalar `tracker`:** `tracker` used to be
a scalar (`tracker: jira`). A scalar value is no longer accepted: validation
(`fullsend lint` and CLI config writes) and config loading reject it with a
migration message. A `repos.yaml` managed `config:` block containing it is
converted by `fullsend repos install` (see below). Replace it with the provider
block:

```yaml
# before
tracker: jira
# after
tracker:
  jira: {}
```

**Migration from `create_issues`:** the top-level `create_issues` key is
removed. Runtime config loading fails with a migration error when either
`.fullsend/config.yaml` or `.fullsend/config.base.yaml` still contains
`create_issues`; the key is never silently ignored. Validation also rejects it.
Move `create_issues.allow_targets.orgs` and `repos`
to `tracker.github.allowed_targets.orgs` and `repos` on GitHub, to
`tracker.gitlab.allowed_targets.groups` and `repos` on GitLab, or to
`tracker.jira.allowed_targets.projects` on Jira, and keep only one provider
block.

**Automatic migration of managed configuration:** `fullsend repos install`
converts the legacy scalar `tracker` and `create_issues` keys in `repos.yaml`
managed `config:` blocks (`defaults.config`, the forge section's `config`, and
each repository entry's `config`) before the manifest is decoded, writes the
converted manifest, and re-renders each fullsend-managed `.fullsend/config.yaml`
from it. Each layer that set a legacy key gets the full `tracker` mapping that
was in effect there, because the legacy keys were inherited separately while a
`tracker` mapping replaces the parent's. The effective provider and targets of
every repository stay the same:

- A layer with no provider uses the repository's forge (`github` or `gitlab`).
  A `create_issues` block in `defaults.config` with no provider is moved to each
  forge section's `config`, because `defaults.config` applies to both forges.
- GitHub `orgs` and `repos` stay organization and repository grants under
  `tracker.github.allowed_targets`. GitLab `repos` move to
  `tracker.gitlab.allowed_targets.repos`.
- Install stops before any write, naming the manifest path and the edit to
  make, when a target has no unambiguous equivalent. That covers repository or
  organization targets under a Jira provider (Jira targets are project keys
  under `tracker.jira.allowed_targets.projects` and are never derived from
  repository paths), organization targets on GitLab (list the groups under
  `tracker.gitlab.allowed_targets.groups`), and a layer that combines a
  `tracker` mapping with `create_issues`.
- A scalar `tracker` with no `create_issues` in the manifest becomes a provider
  block with no `allowed_targets`. As a `tracker` mapping it replaces any
  `tracker` mapping in the preset (`.fullsend/config.base.yaml`).

Running install again changes nothing. A read-only or HTTPS manifest is
converted in memory for that run and install prints the edits to apply to its
source. `--dry-run` reports the conversion without writing. Markerless
`.fullsend/config.yaml` files and presets are not converted; edit them by hand.

### `authorization`

Lists extra sources of permission for triggering agents. There are two
providers: `owners_file` for GitHub events and `jira` for Jira events.

#### `owners_file`

The GitHub collaborator API always applies; this provider is checked first:

- An `approvers` entry in the repo-root `OWNERS` file gets write-level access
  (every slash command and custom agent). A `reviewers` entry gets
  triage-level access, which covers `/fs-triage`, `/fs-review`, and custom
  agents whose harness sets `role: triage` or `role: review`. Custom agents
  with any other `role:` still require write.
- An entry that names a key in `OWNERS_ALIASES` stands for that alias's
  members. A GitHub login equal to any alias key never matches, and nested
  aliases are not expanded.
- A user not found in `OWNERS` falls through to the collaborator API.
- If `OWNERS` or `OWNERS_ALIASES` cannot be parsed, or two alias keys differ
  only by case, the OWNERS check is skipped and only the collaborator API
  decides.
- Only the flat root `approvers`/`reviewers` lists are read. Prow `filters:`
  blocks and per-directory `OWNERS` files are ignored.

#### `jira`

Decides which Jira users may trigger agents through the `jira-poll` input
driver. It applies only to events from Jira and does not change GitHub or
GitLab authorization
([ADR 0153](../ADRs/0153-authorize-jira-poll-actors-without-project-administration.md)).

| Key | Meaning |
|---|---|
| `write.groups`, `write.accounts` | Jira groups (by name or group ID) and Jira account IDs granted the fullsend `write` role. A bot's account ID here also lets the labels it adds start agents |
| `triage.groups`, `triage.accounts` | Jira groups and account IDs granted the fullsend `triage` role. A bot's account ID here also lets the labels it adds start agents |
| `write.groups_from`, `write.accounts_from`, `triage.groups_from`, `triage.accounts_from` | The name of an environment variable that holds that list as comma-separated values, instead of the inline list |
| `labels` | How a label-added event is authorized: `jira_editors` (default once the entry is present), `allowlist`, or `project_roles` |

- **Comments:** on Jira, a person asks for an agent by adding a label, so a
  comment starts no agent, even one that holds a typed command such as
  `/fs-code` ([ADR 0096](../ADRs/0096-request-agents-on-jira-by-label-only.md)).
  A comment needs no role either: the poller reads no project roles and looks
  up no groups for it.
- **Other non-label events:** when the entry sets a
  `write` or `triage` list (an empty list counts as set, so it denies
  everyone), the lists decide. An actor listed
  under `write` gets `write`. An actor listed only under `triage` gets
  `triage`, which covers the built-in triage agent and custom agents whose
  harness sets `role: triage` or `role: review`. Anyone else is denied. The
  Jira project roles are not consulted. When neither list is set, these
  events, such as an issue being opened or edited, are not authorized for
  any agent, unless the entry sets `labels: project_roles`: with that value
  and no lists, every event but a comment (labels, opened, edited, closed,
  reopened, label removals) resolves through the project role lookup,
  exactly as with no `jira` entry. That lookup needs Administer Projects.
- **Label-added events**: `jira_editors` authorizes anyone who could add the
  label, which needs Jira's Edit Issues permission. `allowlist` checks the
  label author against the same `write` and `triage` lists. `project_roles`
  uses the Jira project role lookup.
- **Labels that bots add:** a label added by the poller's own account, or by
  an account that a list names by account ID, follows the same `labels` rule.
  Under `allowlist`, only an account entry gives such a bot its role. Other
  bots' labels start nothing. A listed account that the poller does not
  recognize as a bot follows the rules for a person. At most 10 labels that
  bots add to one issue in 24 hours start agents
  ([ADR 0172](../ADRs/0172-let-bot-added-labels-start-agents-on-jira.md); see
  [Labels that bots add](../guides/user/jira-integration.md#labels-that-bots-add)).
- Group entries are resolved with Jira's user-groups API, once per actor per
  poll cycle. That needs the poller account to hold the Browse users and
  groups global permission. Account entries need no Jira call. A group entry
  never admits a bot or gives it a role. Project-role resolution calls the
  same API for an actor when a project role is granted to a group.

- **Lists from the environment:** on a public repository, anyone can read
  `config.yaml`, including the lists. `groups_from` and `accounts_from` name
  an environment variable instead, such as a GitHub repository secret. The
  poller reads it on every poll, splits it on commas and newlines, trims each
  entry, and drops empty ones. It never prints the values. An unset or empty variable grants
  no one, the list still counts as set, and the poller logs a warning that
  names the variable. A role cannot set both `groups`
  and `groups_from`, or both `accounts` and `accounts_from`. The variable
  name must use letters, digits, and underscores, and must not start with a
  digit. The managed GitHub poll workflow passes only
  `FULLSEND_JIRA_WRITE_GROUPS`, `FULLSEND_JIRA_WRITE_ACCOUNTS`,
  `FULLSEND_JIRA_TRIAGE_GROUPS`, and `FULLSEND_JIRA_TRIAGE_ACCOUNTS`. On
  GitLab, use a name without the `FULLSEND_` prefix, such as
  `JIRA_TRIAGE_GROUPS`
  ([GitLab: CI/CD variables](../guides/user/jira-integration.md#gitlab-cicd-variables)). See
  [Keeping the lists out of the repository](../guides/user/jira-integration.md#keeping-the-lists-out-of-the-repository).

To keep today's behavior explicitly, use the two-line entry
`- provider: jira` with `labels: project_roles` and no lists.

The provider is opt-in. Without a `jira` entry, every Jira event but a
comment, including label-added events, resolves through the project role
lookup and takes the per-harness role threshold, which needs Administer Projects. Unknown keys in a `jira` entry, an
unknown `labels` value, empty group or account entries, and an empty or
invalid `*_from` variable name fail config loading. See
[Jira integration](../guides/user/jira-integration.md#actor-role-resolution)
for the permissions each setting needs.

Default: absent (`owners_file` off; Jira resolves every event but a comment
through the project role lookup). The field is
not inherited from `config.base.yaml`: each repo opts in in its own
`config.yaml`. Unknown or duplicate providers fail config validation, and also fail
`jira-poll` and harness dispatch at load time, and
`write`, `triage`, and `labels` are valid only on the `jira` provider. See
[OWNERS file authorization](../guides/user/owners-file-authorization.md)
for an `owners_file` setup walkthrough.

### `status_notifications`

Controls the comments and reactions fullsend posts on issues and PRs when
agents start and complete.

- **`comment.start`** — `enabled` (default) or `disabled`.
- **`comment.completion`** — `enabled` (default), `on_failure` (comment only
  on failure), or `disabled`.
- **`reaction.start`** — `enabled` or `disabled` (default). Reactions are
  an opt-in alternative that does not generate a GitHub notification.
- **`reaction.completion`** — `enabled`, `on_failure`, or `disabled`
  (default).

When `status_notifications` is omitted entirely, both start and completion
comments default to enabled.

**Completion comments.** `comment.completion` decides whether a comment is
posted when the run ends:

| Value | Behavior |
|-------|----------|
| `enabled` | Always post a completion comment (default) |
| `on_failure` | Post when the agent fails, is cancelled, or is skipped by a pre-script; the start comment is automatically suppressed to avoid notification noise |
| `disabled` | Never post a completion comment; silently remove the start comment |

`on_failure` reduces notification noise: successful runs leave no trace, but
failures still surface. With `on_failure`, the start comment is suppressed
regardless of `comment.start`, because posting and then deleting a start
comment would still trigger a GitHub notification pointing to a deleted
comment.

In `enabled` mode, a hard crash or cancellation that happens before the agent
could post anything at all is also surfaced after the fact: a post-job cleanup
step synthesizes an "Interrupted" comment so the run doesn't silently vanish.

If workflow setup fails before the agent process starts, the dispatch workflow
posts a separate "Fullsend agent did not run" comment with the failure category
and workflow-run link. This startup-failure comment is emitted only for
GitHub-originated events. Pre-agent failures from Jira- and GitLab-originated
events are currently not reported by this fallback; tracker-specific
startup-failure reporting is tracked in [#9256](https://github.com/fullsend-ai/fullsend/issues/9256).
Retries of the same workflow run update the existing startup-failure comment
instead of creating duplicates. A later workflow run normally posts a new
comment so the historical failure and its workflow-run link are preserved; a
later successful run does not remove that historical comment. Harness-dispatch
failures are the exception: because they can recur on every forwarded event
before any agent is selected, they update one stable comment per issue or PR
with neutral wording that agents may not have run.

The standalone prioritize workflow also supplies the status target and, for
GitHub-originated calls targeting a different repository, mints a
prioritize-scoped GitHub token only for the startup-failure reporter.
Same-repository calls use the workflow token and non-GitHub calls do not mint this
reporting token. The normal `github_token` input remains the workflow token for
installation, cloning, provider credentials, and `fullsend run`. This enables
the same startup-failure reporting for cross-repository prioritize calls; if
minting fails and the target is a different repository, the workflow emits an
explicit warning because the caller's `GITHUB_TOKEN` cannot write to that
repository.

Because this fallback runs specifically when the Fullsend CLI may not have been
installed, it uses the workflow's GitHub comment API directly and does not read
`status_notifications`. Therefore, a startup-failure comment can still be
posted when status comments are disabled; this is intentional because the
comment reports that the requested agent did not run at all.

When the startup-failure fallback has successfully posted, the action skips
orphaned-status reconciliation. No Fullsend run was started in that case, so
there is no start comment to reconcile; skipping it also prevents a second,
misleading "Interrupted" comment. Other status side effects are consequently
not run for that pre-agent failure.

**Reactions.** Emoji reactions don't generate a GitHub notification, so they
are a lower-noise way to show that an agent is working and how the run turned
out. Unlike comments, they default to `disabled`. When `reaction.start` is
enabled, a 👀 reaction is added when the agent begins. At completion, the start
reaction (if any) is removed and, depending on `reaction.completion`, replaced
with an outcome reaction:

| Value | Behavior |
|-------|----------|
| `enabled` | Always add a completion reaction: 👍 on success, 😕 on failure/cancelled/skipped |
| `on_failure` | Add a 😕 reaction only on failure/cancelled/skipped; leave no reaction on success |
| `disabled` | Never add a completion reaction (default) |

👎 is deliberately avoided for failures: it overloads GitHub's native
up/down-vote convention, so a routine agent failure could be misread as the bot
disliking the issue. Because reactions carry no notification cost,
`on_failure` here only means "leave no reaction on success", with no
start-suppression workaround.

For runs triggered by an issue or PR event, the reaction is added to the
issue or PR itself. For runs triggered by a slash command comment (for example
`/fs-fix`), it is added to the triggering comment instead, so it's clear which
command the reaction is responding to.

Known limitations:

- Reactions are currently GitHub-only. Enabling `reaction.*` on a
  GitLab-backed repo is silently a no-op today
  ([#5998](https://github.com/fullsend-ai/fullsend/issues/5998)).
- If a run is hard-killed before it can post its completion reaction, the
  start reaction (👀) can be left behind indefinitely. Unlike status comments,
  there's no out-of-process reconciler for orphaned reactions yet.

### `mint_url`

Token mint URL for credential issuance. The mint service issues short-lived
credentials to agents based on their role. Default:
`https://mint.fullsend.sh` (the hosted public mint). Custom mint deployments
set this to their own URL. See
[Standalone Mint](../guides/infrastructure/standalone-mint.md) and
[Mint Administration](../guides/infrastructure/mint-administration.md).

The URL must use `https`. Plain `http` is accepted only for `localhost` or
`127.0.0.1`, for a mint that runs on the same machine as the CLI or runner,
such as in a test. A URL with userinfo (`user:pass@`) is rejected.

For GitHub repositories managed with `fullsend repos install`, a `mint_url`
declared in the managed configuration (`config.mint_url` in `repos.yaml`) or
the `config_base` preset also sets the `FULLSEND_MINT_URL` repository
variable. Install, dry run and `repos status` report a conflict when it
differs from the manifest's own `mint_url`. See
[Effective infrastructure values](../cli/repos.md#effective-infrastructure-values).

### `inference`

Groups inference backend settings under a single key. Each subfield resolves
independently through the layered config system (an overlay can override
`project` without restating `provider`).

For repositories managed with `fullsend repos install`, `project`, `region`
and `wif_provider` in the managed configuration or `config_base` preset
feed the installed credentials: a declared `region` manages the
`FULLSEND_GCP_REGION` variable for `vertex-wif` and `openai-wif`
repositories (with none declared, an existing variable is kept and
`global` is written only where it is missing), and `project` / `wif_provider` are written to the
`FULLSEND_GCP_PROJECT_ID` / `FULLSEND_GCP_WIF_PROVIDER` secrets unless
`--vertex-project` / `--vertex-wif-provider` supply them (a disagreeing
flag is an error). See
[Effective infrastructure values](../cli/repos.md#effective-infrastructure-values).

- **`provider`** — Inference backend identifier. Currently only `vertex`.
  Default: `vertex`.
- **`project`** — GCP project ID for inference requests. No default — must be
  provided by the installer or an existing secret.
- **`region`** — GCP region for inference. Default: `global`.
- **`wif_provider`** — Full Workload Identity Federation provider resource
  name. No default — must be provided by the installer.
- **`wif_audience`** — GitLab `vertex-wif` only. The audience the GitLab
  agent job requests for its ID token (`FULLSEND_ID_TOKEN`), for an existing
  WIF provider that does not accept `fullsend`. `fullsend repos install`
  renders it into `.gitlab/ci/fullsend-agent.yml`. Default: unset, which
  keeps `aud: "fullsend"`. Must be a single line of printable ASCII with no
  surrounding spaces and no `$`.
- **`service_account`** — GitLab `vertex-wif` only. The email of a service
  account the agent job impersonates after the federated token exchange
  (`<name>@<project>.iam.gserviceaccount.com`, where `<name>` is 6-30
  lowercase letters, digits, and hyphens, starting with a letter and not
  ending with a hyphen). `fullsend repos install`
  writes it as the `FULLSEND_GCP_SERVICE_ACCOUNT` CI/CD variable. Default:
  unset, which keeps direct federated identity.

  Both keys require an explicitly supplied `wif_provider` (or
  `--vertex-wif-provider`) and are read only at install time. In `repos.yaml`,
  set them under `gitlab.config` or on `gitlab.repos` entries: `github.config`
  and `github.repos` entries reject them, and values inherited from
  `defaults.config` are ignored on GitHub repositories and on GitLab
  repositories that do not use `vertex-wif`. See
  [Using an existing WIF provider](../guides/getting-started/configuring-gitlab.md#using-an-existing-wif-provider).
- **`openai`** — OpenAI Workload Identity Federation identifiers
  ([ADR 0092](../ADRs/0092-openai-wif-credential-delivery.md)). The
  `FULLSEND_OPENAI_*` runner variables, when set, replace the resolved block
  entirely. All three fields must come from one source for a run.
  `fullsend repos install` checks the same sources for repositories whose
  `inference.auth` is `openai-wif`. See
  [OpenAI Workload Identity](../guides/infrastructure/openai-workload-identity.md).
- **`gateway`** — a self-hosted, OpenAI/Anthropic-compatible inference
  gateway that validates the job's forge OIDC token directly
  ([ADR 0137](../ADRs/0137-inference-gateway-credential-route.md)). Models
  with the `gateway/` prefix use this route. The block applies when it is
  complete and, in the default `oidc` mode, the run has a forge OIDC endpoint
  (a GitHub Actions job with `id-token: write`); the `api-key` mode (see
  `auth` below) has no such condition. In the `oidc` mode the runner then
  fetches the job's OIDC assertion for
  `audience` and puts it behind a run-scoped OpenShell provider with a
  per-host egress profile. It seeds the provider's placeholder into a
  runner-owned token file, and re-seeds it before each token's own `exp`.
  OpenShell's placeholders do not say which rotation they belong to. So if
  the runner does not see a refreshed token's placeholder in the sandbox
  (the 90-second settle wait runs out, or reading it fails), it does not
  rotate again. It moves the
  provider's expiry back to the token the agent holds and stops
  refreshing, and the run fails closed when that token expires. The
  re-seed runs only after the sandbox hands out the new placeholder, and
  it checks the file afterwards.
  This happens in addition to every other provider: `openai/` and Vertex
  models in the same run keep their own routes. If the gateway cannot be
  reached, or refuses the token, the run fails and does not fall back to
  another credential. With no block, or in the `oidc` mode on a local run
  without an OIDC endpoint, the runner adds nothing on pi, so a harness that
  loads the inference-gateway extension as a plugin keeps working. codex and
  Claude Code have no such setup, so there a `gateway/` model without a block
  that applies is an error. codex sends `gateway/` models to the gateway's
  `POST /v1/responses` through a runner-owned `fullsend-gateway` provider
  ([Codex › Models through an inference gateway](../runtimes/codex.md#models-through-an-inference-gateway-experimental)).
  On Claude Code the runner exports `url` as `ANTHROPIC_BASE_URL` and passes
  the id after `gateway/` to `--model`; the model list is not used
  ([details](../runtimes/claude.md#inference-gateway-route)). Fields:
  - `url` — the gateway origin, for example `https://gateway.example.com`,
    optionally followed by the path prefix the gateway serves its API
    under, for example `https://gateway.example.com/team-a` for a gateway
    behind a shared ingress. Must be `https` (plain `http` only for a
    loopback test host), with no credentials, query or fragment, and no
    port other than 443: the runner adds the `/v1/...` model API paths
    itself, and the egress profile allows the gateway host on port 443
    only. A path prefix must be a clean absolute path: no empty (`//`),
    `.` or `..` segment, no percent-encoding, only letters, digits, `-`,
    `.`, `_` and `~` in each segment, and no trailing `/v1` (write
    `https://gateway.example.com/team-a`, not `.../team-a/v1`). A trailing
    `/` is ignored. The prefix applies everywhere the runner builds a model
    API path: each runtime calls `<url>/v1/...`, the egress profile binds
    the credential to `<prefix>/v1/**` only (never the whole host) and
    allows only the model API paths under it, and
    [`fullsend inference gateway status`](../cli/inference.md#inference-gateway-status)
    probes `<url>/v1/models`. A bare origin works as before.
    The run route accepts a gateway on a private address, but
    [`fullsend inference gateway status`](../cli/inference.md#inference-gateway-status)
    refuses loopback, private and other internal addresses, so it cannot
    check one. For such a gateway, a run is the check: its first gateway
    model call fails if the gateway is unreachable or refuses the token.
  - `audience` — the OIDC audience the runner requests. The token is valid
    only at the gateway. Required in the `oidc` mode; not used in the
    `api-key` mode.
  - `auth` — the credential mode, `oidc` (the default) or `api-key`
    ([ADR 0138](../ADRs/0138-inference-gateway-api-key-credential-mode.md)).
    New in fullsend v0.47.0: an older CLI or reusable workflow rejects a
    config that sets it. There is no precedence and no fallback between them. `oidc` is the
    route described above. `api-key` is for gateways that cannot trust
    forge OIDC. It is supported, but it is not the primary or safest
    option, because it relies on a long-lived secret: use it with caution,
    and prefer `oidc` when the gateway supports it. In the `api-key` mode
    the runner reads the gateway key from the
    `FULLSEND_INFERENCE_GATEWAY_API_KEY` forge secret or local environment
    variable, and fails the run when it is not set. It puts the key behind
    the same run-scoped provider placeholder, egress profile and guards as
    the OIDC token. The key is not rotated, so nothing is re-seeded. The
    block applies on local runs too, so the runner owns the route there
    as well. For `fullsend repos install`, a complete block satisfies the
    `inference.auth` requirement. The `oidc` mode is rejected for a
    gateway-only GitLab repository, and the `api-key` mode needs
    `FULLSEND_INFERENCE_GATEWAY_API_KEY` set in advance (a masked,
    protected CI/CD variable on GitLab). See
    [Inference gateway route](../cli/repos.md#inference-gateway-route).
  - `messages_auth_header` — the header the gateway credential travels in
    on Messages-dialect requests: `authorization` (the default, used when
    the field is absent) or `x-api-key`
    ([ADR 0142](../ADRs/0142-inference-gateway-x-api-key-header-for-messages-models.md)).
    A CLI or reusable workflow from v0.48.0 or earlier ignores the field
    and sends `Authorization: Bearer`, so an `x-api-key` gateway answers
    401. Set `x-api-key` for a gateway that
    reads the caller's key from `x-api-key` on `/v1/messages`, the header
    Anthropic documents for API keys on that API. It is valid only with
    `auth: api-key`: a resolved block in the `oidc` mode that sets
    `x-api-key` is a config error, because an OIDC token is a bearer
    token. Only the Messages dialect moves: pi `anthropic-messages` models
    send the key as `x-api-key`, and Claude Code gets it as
    `ANTHROPIC_API_KEY` instead of `ANTHROPIC_AUTH_TOKEN`. pi
    `openai-responses` and `openai-completions` models, and codex, keep
    `Authorization: Bearer`. Each request carries the credential in one
    header only. The header is configured, never guessed: the runner does
    not retry in the other header after a 401. A gateway that reads
    `x-api-key` must remove the caller's key before it sets its own
    upstream key; see
    [Header custody for an x-api-key gateway](../guides/infrastructure/inference-gateway-operator.md#header-custody-for-an-x-api-key-gateway).
  - `models` — optional inline model list, a map of model id to settings:
    `api` (one of `openai-responses`, `anthropic-messages`,
    `openai-completions`), and optional `compat`, `contextWindow` and
    `maxTokens`. `compat` holds pi request-feature flags: each value is a
    boolean, string or number, a flag that pi-inference-gateway v0.1.1
    knows must have that flag's type for the model's `api`, list-valued
    flags such as `allowedFallbackModels` are refused, and an unknown flag
    whose name looks like a credential or header is refused.
  - `models_file` — optional repository path, for example
    `.fullsend/inference-gateway.json`, to a file in the
    [pi-inference-gateway config format](https://github.com/fullsend-ai/pi-inference-gateway/blob/v0.1.1/docs/configuration.md#config-file).
    It must hold exactly one entry, `providers.gateway`, carrying only
    `models`, `include`, `exclude` and `defaultApi`, and every model must
    set its own `api`: pi runs offline, and the extension offers a
    configured model only when its entry names an `api`. Per-model values
    follow the extension's types: `compat` as for inline models,
    `contextWindow` and `maxTokens` positive whole numbers, `cost` only
    `input`, `output`, `cacheRead` and `cacheWrite` as non-negative
    numbers, and `thinkingLevelMap` thinking levels mapped to a string or
    `null`. Duplicate JSON keys are refused. These checks validate the
    file's shape; they are not secret detection. `fullsend github setup`
    commits the file as written, so keep credentials out of free-text
    values such as model names. `include`,
    `exclude` and `defaultApi` only apply to models discovered from the
    gateway, so they have no effect on a pi run. A file that sets
    `baseUrl`, `baseUrlEnv`, a credential key (`apiKey*`, `tokenFile`,
    `username*`, `password*`), `headers`, `authHeader`, `modelsPath`,
    `discovery` or `fallbackModels` is refused: the runner owns those.
    The runner reads the file from the repository checkout that
    `config.yaml` came from, so it is read at the same ref (the base
    branch on pull-request events), even when an org or managed layer set
    the path.

  `url` is always required, and in the `oidc` mode `url` and `audience`
  are all or none: `fullsend github setup` refuses to leave a block
  without them, and the runner fails a run whose resolved block is
  partial. `models` and `models_file` are mutually exclusive. A pi run on
  a `gateway/` model needs one of them, because pi runs offline and cannot
  discover the gateway's models. On codex the list is not used: fullsend
  renders no catalog for codex, so the id after `gateway/` is the model it
  sends (a configured `models_file` must still be readable).
  `url`, `audience`, `auth` and `messages_auth_header` layer
  independently; the model list (either form) is one unit,
  and a layer that sets it replaces the inherited list. There is no
  runner-variable override for this block. `fullsend github setup
  --inference-gateway-*` writes it and changes only the keys you pass, so
  a repository can add its models under a `url` and `audience` inherited
  from `config.base.yaml`. For a walkthrough, see
  [Using an inference gateway](../guides/user/inference-gateway.md).

For setup instructions, see
[Getting Inference](../guides/getting-started/getting-inference.md).

### `models`

Model configuration, currently containing only `aliases`.

- **`aliases`** — Per-key overrides of fullsend's pinned model alias table
  (defaults: `opus` → `claude-opus-5-5`, `sonnet` → `claude-sonnet-5-5`,
  `haiku` → `claude-haiku-5-5`, each with a built-in fallback chain to the
  previous default when the Vertex project does not serve it; `fable` →
  `claude-fable-5-1` on pi). An overridden alias has no built-in fallback
  chain. See [Claude Code](../runtimes/claude.md#models) and
  [pi](../runtimes/pi.md#per-repo-alias-overrides).
  Keys are alias names (`opus`, `sonnet`, `haiku`, `fable`); values are model
  ids or `provider/id` specs (e.g., `claude-opus-4-6`,
  `google-vertex/gemini-3.8-flash`). An unknown key is a validation error. A
  value must not be another alias name — aliases resolve once, so `sonnet:
  opus` would reach the provider as the literal id "opus". In the layered
  config system, aliases merge per key across layers. See
  [Layered Config Reference](../guides/infrastructure/layered-config-reference.md).

### `connections`

Named connections to secret services that runner secrets can select
([ADR 0155](../ADRs/0155-configure-vault-backed-runner-secrets.md)), and to
entity providers that [`entity_sources`](#entity_sources) use
([ADR 0079](../ADRs/0079-bind-entity-execution-through-named-sources.md)).
Each key is an arbitrary alias of letters, digits, `_`, `.`, and `-`. `native`
is a reserved built-in name and cannot be declared.

- **`kind`** — Required. One of `vault`, `github`, `gitlab`, or `jira`. A
  missing or unknown kind is a validation error. The reserved
  provider-default names `github`, `gitlab`, and `forgejo` imply their kind,
  and an explicit `kind` must match. `forgejo` is reserved, but its entity
  adapter is not enabled. A secret cannot select an entity connection, and an
  entity source cannot use a `vault` connection.
- **`vault_address`** — Required for `kind: vault`. The Vault API base URL. It
  must use `https` and must not contain user information, a query, or a
  fragment.
- **`vault_namespace`** — Optional Vault Enterprise namespace, sent as
  `X-Vault-Namespace`.
- **`vault_auth_path`** — JWT auth method mount path, without the `auth/`
  prefix. Defaults to `jwt`.
- **`vault_role`** — JWT auth role. Defaults to `fullsend-runner`.
- **`vault_audience`** — Audience of the job OIDC token Fullsend submits to
  Vault. Defaults to `https://fullsend.sh/vault`. It must match a
  `bound_audiences` value on the Vault role.

The defaults do not grant access. The Vault role must bind the expected issuer
and the trusted repository and workflow identity, and its policy must limit the
short-lived token to the required paths. There is no static `VAULT_TOKEN` or
AppRole fallback.

Entity connections (`github`, `gitlab`, `jira`) accept these fields instead
of the `vault_*` fields:

- **`base_url`** — The provider instance URL, or the Jira site URL. It must
  use `https` and must not contain credentials, a query, or a fragment.
  Required for `kind: jira`. The configuration origin's provider-default
  connection uses the clone host when `base_url` is omitted.
- **`api_url`** — Jira only. The Jira API gateway. Defaults to
  `https://api.atlassian.com`.
- **`allowed_targets`** — The connection's work-item creation policy:
  `orgs` and `repos` for GitHub, `groups` and `repos` for GitLab, or
  `projects` for Jira. If you omit it, the connection grants no extra
  destinations. `fullsend issues create`, `fullsend issues move`,
  `fullsend issues transition`, `fullsend issues post-comment`,
  `fullsend issues add-label`, and
  `fullsend issues remove-label` enforce
  it for the selected connection (`--connection`, or the connection named
  after `--tracker`) before any request is sent. `fullsend issues
  set-fields --tracker github` enforces the `github` connection's `repos`
  and `orgs` the same way. `fullsend issues add-component`,
  `fullsend issues remove-component`, `fullsend issues set-fields`, and
  `fullsend issues link` enforce the `jira` connection's `projects` the same
  way. `fullsend
  issues set-fields --tracker gitlab` enforces the `gitlab` connection's
  `groups` and `repos`. See
  [Issue commands](../guides/user/issues-commands.md#allowed-destinations).
- **`jira_agent_start_label`** — Jira only. The label added at the start of
  Jira-sourced runs, the replacement for `tracker.jira.run_label`. It must not
  contain whitespace or control characters. Jira-sourced runs add it to
  the work item before sandbox setup, on a best-effort basis, from
  `connections.jira` (declared explicitly or translated from
  `tracker.jira.run_label`). Keep it out of every harness `trigger:` (see
  [Labels that bots add](../guides/user/jira-integration.md#labels-that-bots-add)).
- **`poll`** — Jira only. The `jira-poll` driver's limits, the replacement
  for the same keys under `tracker.jira.poll`, with the same bounds and
  defaults: `max_dispatches_per_cycle`, a whole number from 1 to 250 (default
  100), and `backfill_window_hours`, a whole number of hours from 1 to
  2,562,047 (default 24). [`tracker.jira`](#trackerjira-connection-and-polling-settings)
  says what each one does. Any other key is rejected. The driver reads them
  from `connections.jira` (declared explicitly or translated from
  `tracker.jira.poll`). New after fullsend v0.59.0: a CLI or reusable
  workflow of that release ignores `poll` and polls with the defaults, and
  `fullsend repos` of that release rejects a `repos.yaml` that sets it.

Each Jira connection has its own set of credential secret names. Credential
values are repository secrets and are never written to `config.yaml`:

- The default Jira connection, named `jira`, uses `FULLSEND_JIRA_TOKEN`,
  `FULLSEND_JIRA_EMAIL`, `FULLSEND_JIRA_CLIENT_ID`, and
  `FULLSEND_JIRA_CLIENT_SECRET`. This applies to both an explicit
  `connections.jira` and the connection translated from `tracker.jira`.
- Any other Jira connection uses `FULLSEND_JIRA_<CONNECTION>_TOKEN`,
  `FULLSEND_JIRA_<CONNECTION>_EMAIL`, `FULLSEND_JIRA_<CONNECTION>_CLIENT_ID`,
  and `FULLSEND_JIRA_<CONNECTION>_CLIENT_SECRET`. `<CONNECTION>` is the
  connection name in upper case, with `-` and `.` replaced by `_`. For
  example, `site-b` uses `FULLSEND_JIRA_SITE_B_TOKEN`.

Each set uses either a token, with an optional email, or OAuth 2.0 client
credentials, never both. Validation rejects Jira connections whose names map
to the same secret names, such as `site-b` and `site_b`. A connection never
falls back to another connection's secrets. `fullsend repos` does not yet
provision connection-scoped sets, and the Jira poller supports only the
default connection, `connections.jira`.

### `entity_sources`

Named entity scopes on entity connections, as defined by the
[entity-source configuration contract](../normative/entity-source-configuration/v1/).
Entries merge by name across layers, and a more-specific layer replaces the
whole entry. `native` cannot be defined. An entry must not declare `kind`,
because each consuming harness slot supplies the kind. Unknown fields are
rejected.

- **`connection`** — A `connections` entry with an entity kind. If you omit
  it, the source uses the connection with the source's own name. The reserved
  sources `github`, `gitlab`, and `forgejo` can use only their same-named
  connection.
- **`projects`** — Jira only. A required, nonempty list of distinct project
  keys.
- **`repositories`** — Forge sources only. Canonical repository paths. You
  can omit it only when the source resolves to the configuration origin's
  provider-default connection, in which case the scope is the clone's
  repository.
- **`query`** — Required. GitHub accepts the contract's issue/PR search subset
  (for example `is:open -label:blocked`), and `''` adds no filter. GitLab
  accepts `open`, `closed`, or `all`. Jira accepts JQL with balanced
  parentheses, which is always scoped to the source's projects.
- **`discovery`** — Defaults to `true`. For entity dispatch it permits
  polling only when an agent binds the source in its primary `source` slot.
  For a Jira source it also decides, whether or not any agent binds the
  source, whether the `jira-poll` event driver polls it and whether
  `fullsend repos install` provisions the Jira poll resources and
  credentials, as `tracker.jira.poll.enabled` does for the legacy block. Set
  `discovery: false` on a Jira source that only provides a lookup scope.
  The defaults differ: an omitted `tracker.jira.poll.enabled` means polling
  is disabled, but an omitted `discovery` means `true`. When migrating a
  `tracker.jira` block with polling disabled, set `discovery: false` on the
  migrated source. Install rejects an enabled Jira source on any connection other than
  `connections.jira`, because install provisions, and the `jira-poll` driver
  uses, only the default Jira credentials.

An unbound reserved entry for a provider other than the configuration
origin's is an inert preset. Unsupported providers or kinds are reported as
errors and are never treated as empty discovery.

#### `agents[].entities`

Binds an agent's harness entity slots to lists of scope names: an
`entity_sources` entry, a reserved provider name, or `native`, which resolves
to the configuration origin's provider source. Every value must be a list,
even for one name. Bindings compose by slot name across layers: an explicit
list replaces that slot's inherited list, and omitted slots inherit. After
composition, a missing `source` becomes `[native]` and a missing `target`
copies the effective source list. Additional slots need an explicit,
nonempty list. Every name must support the slot's kind, so a Jira source used
with a change-proposal target needs an explicit `target: [native]`. Only the
`source` slot schedules work.

A non-empty `entities` map alone makes a valid override-only entry for a
built-in agent, as a `runtime`, `model`, `effort`, `subagents`, `trigger` or
`harness` setting does. An empty (`entities: {}`) or null (`entities: ~`) map
sets nothing, so an entry with only a name and such a map is rejected.

#### Legacy `tracker` translation

The effective `tracker` block, after its whole-block layering, is translated
in memory into provider-named entries. Nothing is rewritten on disk:

- The provider block becomes the connection named after its provider
  (`github`, `gitlab`, or `jira`), carrying the block's `allowed_targets`.
  GitHub and GitLab blocks create no entity source. A Jira block also carries
  its `base_url` and `api_url`, its primary `project` stays an implicit
  creation grant, its `run_label` becomes `jira_agent_start_label`, and its
  `poll.max_dispatches_per_cycle` and `poll.backfill_window_hours` become the
  connection's `poll` keys of the same names. A
  Jira `base_url` or `api_url` that is not an https URL without credentials
  fails translation.
- A complete `tracker.jira` block also becomes the `jira` source on
  `connections.jira` with `projects: [<project>]`, the poll query (or its
  default), and `discovery` set from `poll.enabled`. A provider-only block
  creates no source, and an incomplete Jira block keeps its existing use-time
  error.
- Because a more-specific `tracker` block replaces the whole inherited block,
  switching provider in a layer leaves no grants from the replaced provider.
- An effective configuration that combines `tracker` with an entity
  connection (including `github`, `gitlab`, or `forgejo`) or any
  `entity_sources` entry fails validation, even when they are set in
  different layers. Move the `tracker` settings to provider-named connections
  and sources in every layer, or remove the entity configuration. Connections
  of kind `vault` can stay alongside `tracker`, but a non-entity connection
  must not share the name of the translated provider connection (`jira`,
  `github`, or `gitlab` for the configured provider). Rename any existing
  connection that does.
- Translation adds no agent bindings and does not change event-only
  behavior.
- The effective configuration view (`EffectiveYAML`) shows the translated
  entries under `normalized_tracker`, with the layer that set the effective
  `tracker` block (`0` is the most specific layer) and the compatibility-only
  command default. For explicit `connections` and `entity_sources` entries it
  lists, under `provenance`, the layer that sets each entry, including
  entries inherited from a base layer.
- Harness overlays see the same canonical entries for both forms as
  `config.connections` and `config.entity_sources` (see
  [Harness Reference](harness-reference.md#overlay-config-fields)).
  `config.tracker` is only the raw legacy block and is absent once `tracker`
  is migrated.

**Deprecation warnings.** Every `fullsend` command that loads configuration,
including read-only commands, warns on stderr about each layer that declares
a `tracker` block, including a block that a more specific layer replaces. Each
layer is reported once per process. The warning names the layer and the next
step. It never changes the configuration, `tracker` keeps working, and
machine-readable stdout (for example `fullsend lint --format json`) is
unaffected:

- A repository's `.fullsend/config.yaml` is reported by commands that read a
  local `.fullsend` directory and by `fullsend github setup` for the target
  repository. If `repos.yaml` manages the repository, run
  `fullsend repos migrate-tracker`, apply it with `--write`, and then run
  `fullsend repos install`. Otherwise, edit the file.
- A managed `config:` layer in `repos.yaml` is reported by every
  `fullsend repos` command that loads the manifest. The warning names the
  layer path, such as `defaults.config` or `github.repos["acme/api"].config`.
  Run `fullsend repos migrate-tracker -f <manifest>`. For a manifest loaded
  from a URL, run the command on a local copy and publish the result. The URL
  is shown without credentials, query, or fragment.
- A preset can be a `config_base` preset (named by its source), a
  `fullsend github setup --config` preset, or an installed
  `.fullsend/config.base.yaml`. `fullsend repos migrate-tracker` does not
  rewrite presets, so edit the preset source and update the hash that pins
  it.

Configuration generated by `fullsend github setup`, and by a first
`fullsend repos install` of a pristine repository, still records the upstream
issue-creation default as a `tracker` block, so later commands report it too.
`connections` and `entity_sources` produce no warning. Vault-only
connections next to `tracker` are not a conflict. A `tracker` block combined
with entity configuration still fails validation as described above, and the
error also points to `fullsend repos migrate-tracker`.

**Explicit migration of `repos.yaml`.**
[`fullsend repos migrate-tracker`](../cli/repos.md#repos-migrate-tracker)
moves the `tracker` blocks of the managed `config:` layers in `repos.yaml` to
the same provider-named `connections` entries and `entity_sources.jira`. By
default it only previews the changes; `--write` applies them atomically. It
refuses, and leaves the manifest unchanged, when any affected repository would
behave differently, when a harness overlay condition depends on
`config.tracker` or on a connection's `origin`, or when a `config_base` preset
declares `tracker`. Creation `allowed_targets` and enabled Jira polling migrate
without agent bindings. Before using `--write`, deploy a Fullsend build that
includes #10133, #10134, and #10135 and agent definitions that include
fullsend-ai/agents#2324, #2426, and #2459 (no release version is named; v0.59.0
does not contain all of them); see
[Prerequisites](../cli/repos.md#prerequisites).

**Compatibility.** `entity_sources`, entity connection kinds, and
`agents[].entities` need a Fullsend release that reads managed configuration
schema 4. `fullsend repos` refuses to render them for a repository whose
`fullsend_ref` reads an older schema.

### `secrets`

Selects the source of each eligible runner secret. Only these names are
accepted: `JIRA_TOKEN`, `OTEL_EXPORTER_OTLP_HEADERS`,
`OTEL_EXPORTER_OTLP_TRACES_HEADERS`, and `FULLSEND_GITHUB_RUNNER_SECRETS`.

- **`connection`** — A `connections` entry, or `native`. If you omit it, the
  secret uses its forge-native source as before. Referencing an undeclared
  connection is a validation error.
- **`vault_secrets`** — Required when the connection has `kind: vault`, and
  only valid then. A non-empty ordered list of KV v2 API read paths, relative
  to `/v1/` and including the mount's `/data/` segment.

Fullsend reads the latest version of each path in order and takes the field
named for the secret (for example `JIRA_TOKEN`) from `data.data`. A missing
path, a path the Vault policy denies, or a record without a non-empty string
field moves on to the next path. A Vault authentication, transport, or server
error fails the run immediately. If no path supplies a value, the run fails.
Fullsend never falls back to the native value for an explicit Vault selection.

Paths may use `{{forge}}`, `{{repo.host}}`, `{{repo.owner}}`, `{{repo.name}}`,
`{{repo.full_name}}`, and `{{org}}`. Values come from the CI job's own
identity (`GITHUB_REPOSITORY` and `GITHUB_SERVER_URL` on GitHub Actions; on
GitLab CI the pinned job identity the scaffolded job script records,
`FULLSEND_PINNED_PROJECT_PATH` and `FULLSEND_PINNED_GITLAB_URL`, not the
overridable `CI_PROJECT_PATH`, `CI_SERVER_HOST`, or
`CI_PROJECT_ROOT_NAMESPACE` pipeline variables), never from PR-head files or
event-supplied repository names. A GitLab run without the pinned identity
fails closed.
`{{repo.full_name}}` keeps every nested GitLab group. On GitHub, `{{org}}` is
available only when the repository owner is an organization. On GitLab it is
the project's top-level namespace, available only when the project belongs to
a group: Fullsend asks the GitLab Projects API with the job token, and a
personal-namespace project, or a lookup that fails, leaves it unavailable. Each value is validated (no empty, `.`, or
`..` component, and no `/`, `\`, or control characters) and path-segment
encoded. The expanded path must be relative and must not contain a scheme,
authority, query, fragment, or empty, `.`, or `..` component. An unknown or
unavailable variable fails the run before Fullsend contacts Vault. The `{{…}}`
syntax is not shell expansion.

`connections` merge by connection name and `secrets` merge by secret name
across layers. A more-specific layer replaces the whole entry, including the
`vault_secrets` list.

**Authorization and trust boundary.** Fullsend does not restrict Vault
resolution by event type, workflow type, pipeline source, or ref, and the CLI
does not compare the configuration against a Git revision. The trust boundary
is in two places:

- Fullsend's supported workflows load `.fullsend` config from the PR base
  commit for pull request and review events and from the default-branch event
  commit for issue and comment events, the same trust boundary used by other
  sensitive config. Connection definitions and secret selections come from
  that configuration. Callers control their own workflows and checkout
  choices.
- The Vault JWT role's bound claims and policy authorize which workflow
  identities may authenticate and read which paths, just as the token mint does
  for its own credentials. The role must admit only trusted Fullsend workflows.

The job's OIDC token is sent to the connection's `vault_address`, and
Vault-side bound claims cannot prevent that, so keep Vault connection settings
in reviewed base or default-branch configuration and allow-list the Vault
address in your deployment's egress policy.

**Compatibility.** The top-level `connections` and `secrets` keys need a
Fullsend CLI that supports them. An older CLI that decodes the managed
configuration strictly rejects a config that contains either key, so upgrade
the CLI before adding them. Configs that use neither key are unaffected.

**Forge support.** On GitHub Actions, Fullsend requests the job's OIDC token
for `vault_audience`, so the job needs `id-token: write`. On GitLab CI, the
agent job must declare an ID token named `FULLSEND_VAULT_ID_TOKEN` whose `aud`
is the connection's `vault_audience`. The scaffolded agent job
(`.gitlab/ci/fullsend-agent.yml`) declares it with the default audience
`https://fullsend.sh/vault`, so GitLab connections must keep the default
`vault_audience`. A hand-edited `aud` differs from the shipped job, so
`repos status` reports it as drift and `repos install` restores the default.
Fullsend cannot change the audience of a token GitLab has already issued.
Forgejo and local runs have no supported job OIDC integration, so an explicit
Vault selection fails there. Secrets that omit
`connection` or select `native` keep working on every forge.

**Trace correlation.** Every Vault request (login, read, and token revocation)
carries the run's inbound W3C trace context as `traceparent` and `tracestate`
headers, taken from `TRACEPARENT` and `TRACESTATE`. Nothing is sent when no
valid trace context is set. Vault resolution runs before the run's own tracer
starts, because the OTLP headers it resolves configure that tracer. To match
Vault requests to the run's trace, configure your Vault audit device to record
these headers, for example with
`vault write sys/config/auditing/request-headers/traceparent hmac=false`.

**Consumers.** Resolved OTLP header values are handed to the same consumer as
their native values: Fullsend's trace exporter. A resolved `JIRA_TOKEN` reaches
only host-side scripts that declare it in a harness `env.runner` entry.
Fullsend's own Jira client does not read `JIRA_TOKEN`; it keeps using
`FULLSEND_JIRA_TOKEN` or the OAuth client credentials. Host-side scripts
receive resolved values only through a harness `env.runner` declaration. A Vault-resolved `FULLSEND_GITHUB_RUNNER_SECRETS` bundle replaces
any native bundle and follows the same host-side-only rules. Values are masked
and registered for log redaction; each OTLP header entry value is registered
too, and an entry whose value is too short to redact is rejected unless its key
is a known routing label (`tenant` or `x-scope-orgid`). They are never written to config files or
placed in the agent sandbox.

### `artifacts`

Limits what the CI run artifact publishes: the `fullsend-<agent>` artifact on
GitHub Actions and the job artifact on GitLab CI. For a walkthrough, see
[Run artifacts and private data](../guides/user/run-artifacts-and-private-data.md).

```yaml
artifacts:
  content: all            # every run: all (default) | metadata | none
  by_source:              # per run source; the stricter level wins
    jira: metadata        # runs started from a Jira issue
```

The runner leaves `output/` untouched, so `fullsend eval-measure` and
post-scripts read the full run. `fullsend prepare-artifacts` then builds a
filtered copy, and CI uploads only that copy
([ADR 0161](../ADRs/0161-repo-config-limits-run-artifact-content.md)).

| Level | Artifact holds |
|---|---|
| `all` | Everything in `output/`, except temporary download files (names matching `.fullsend-download-*`, `.*.fullsend-staging` or `.*.redact-*`, at any depth). This is the default, so an unset block keeps the artifact as before. |
| `metadata` | Only `metrics.json`, `eval-measurements.jsonl` and `run-telemetry.jsonl` of each run directory, with content removed as listed below. |
| `none` | No artifact is uploaded. The job still succeeds. |

Under `metadata`:

- `metrics.json` is copied as written. It holds counts, costs, model fallback
  reasons and runner paths.
- The telemetry copy loses every attribute and event that content capture
  adds (`gen_ai.input.messages`, `gen_ai.output.messages`,
  `fullsend.content.*` and the other GenAI content attributes).
- The telemetry copy also loses span status messages, exception messages and
  stack traces, and the pre-script skip reason
  (`fullsend.prescript.skip_reason`; `fullsend.prescript.skipped` stays).
- In the measurements copy, every row labelled `skip` gets a fixed
  explanation, because skip explanations can quote pre-script output.
- If a record of the telemetry or measurements file can't be parsed, that
  file is left out.
- Every `iteration-<N>/` directory, `security/findings.jsonl` and any other
  file is left out.

- **`content`** — The level for every run. Unset means `all`.
- **`by_source`** — Levels for runs started from one source. Keys are the
  normalized event's `source.system`, the same value CEL triggers see as
  `event.source.system`. Today's adapters emit `github`, `gitlab`, `forgejo` and `jira`.
  `manual` and `schedule` are reserved source names that no adapter emits
  yet; an entry for them is accepted but matches no run. A later adapter's
  source name works as a key with no schema change: validation rejects
  unknown levels, not unknown keys. Keys must be lowercase with no
  surrounding spaces; `Jira: none` is rejected with a hint to use `jira`,
  both by config validation and by `fullsend prepare-artifacts`, which then
  prepares nothing.

**Resolution.** The runner picks one level per run: the stricter of
`content` and the `by_source` entry for the run's source. A source with no
entry gets `content`. `none` is stricter than `metadata`, which is stricter
than `all`, so a `by_source` entry can tighten a run's level but never loosen
`content`. With `content: none` and `by_source: {jira: metadata}`, a Jira run
uploads nothing.

**Run source.** `fullsend prepare-artifacts` finds the source in this order
and prints the rule it applied on stderr:

1. A run with a valid normalized event uses its `source.system`, trimmed and
   lowercased before the lookup.
2. A run with no normalized event in any payload, on GitHub Actions, started
   by a native GitHub event (`issues`, `issue_comment`, `pull_request`,
   `pull_request_target`, `pull_request_review` or
   `pull_request_review_comment`) is `github`. This covers the standard
   GitHub stage jobs, which receive no normalized event.
3. Everything else is unknown: manual and scheduled runs, a dispatch without
   a valid normalized event, a dispatch payload that names a source in
   `_normalized_event.source.system` whose event is invalid or names a
   different source, and a GitLab event too large for the dispatch payload.
   There is no other forge fallback. A run with an unknown source gets the
   strictest of `content` and every `by_source` entry; when that is stricter
   than `content`, the rule line is a warning (and a GitHub Actions warning
   annotation).

**Warning.** A run from an external tracker (a source other than `github`,
`gitlab`, `forgejo`, `manual` or `schedule`) that uploads at `all` logs a
warning, and a GitHub Actions warning annotation, unless the repository set
`content` explicitly in any layer, has a `by_source` entry for that source,
or is known to be private.

**Fails closed.** If the level cannot be resolved — an invalid level, a
config file that cannot be loaded, an unreadable event, or a CLI too old to
know `fullsend prepare-artifacts` — the artifact directory is empty and no
artifact is uploaded. The raw `output/` is never uploaded in its place.

**Layers.** Across `config.base.yaml` and `config.yaml`, an explicit
`content` overrides and `by_source` merges per key. When `fullsend repos`
writes managed configuration from the `repos.yaml` manifest, its safety gate
([ADR 0122](../ADRs/0122-declarative-repo-configuration.md)) treats lowering
an effective level toward `all` (for example by dropping a `by_source` entry
or a base's `content`) as a relaxation, so the proposed `config.yaml` must
declare that key explicitly. The gate does not check a direct commit to
`config.yaml` or `config.base.yaml`; that change goes through the
repository's normal review and CODEOWNERS.

`by_source` looks only at where the run started. For when to choose each
level, what `metadata` still publishes and what follow-up workflows lose, see
[Run artifacts and private data](../guides/user/run-artifacts-and-private-data.md).

### `progress`

Limits what `fullsend run` prints to the CI job log while an agent runs, and
the GitHub Actions annotations that come with it
([ADR 0163](../ADRs/0163-repo-config-limits-live-progress-log.md)). On a
public repository, anyone can read the job log until log retention expires.

```yaml
progress:
  verbosity: full         # every run: full (default) | tools | quiet
  by_source:              # per run source; the stricter level wins
    jira: quiet           # runs started from a Jira issue
```

| Level | The log shows |
|---|---|
| `full` | Everything, as before. This is the default, so an unset block leaves the log unchanged. |
| `tools` | Everything except the model's reasoning and replies: tool lines, task and status progress, token counts, errors, validation output and the result. Tool lines and task labels can still carry text from the source, so use `quiet` for a source that isn't public. |
| `quiet` | Only lines fullsend writes from its own fields. Text from the agent or the source is left out; see the lists below. |

At `quiet`:

- **Shown:** the heartbeat, the model, event kinds and states (`Task — running`,
  `Status: hook — running`; a value fullsend does not set itself prints as
  `other`), token counts, cost, error types and transcript error types
  (an unknown type prints as `other`), validation passed or failed, output file, transcript and scan finding
  counts, failed step names, and the result.
- **Left out:** reasoning, replies, tool lines, task labels, status details,
  error messages, plugin and retry messages, validation output, output file
  and transcript names, the error text of a failed extraction step and the
  agent CLI's stderr. No notice carries agent or source text: the notices that
  remain hold fullsend's own fields, such as `Agent completed (4m12s)`.
- **Errors:** transcript `::error::` annotations carry the error type only.
  Once the run has started (from sandbox setup on), its final error prints as
  this fixed message, and telemetry keeps the full text:

  ```text
  agent run failed (error details are not printed at progress level quiet; see telemetry or the run artifact)
  ```

  A setup error before that, such as a config or provider error, prints in
  full. The level covers the job log only: the status comment on the issue or
  pull request still carries the full run error
  ([#9627](https://github.com/fullsend-ai/fullsend/issues/9627)).

**Agent CLI stderr at `quiet`.** The agent CLI (Claude Code, pi, Codex or
OpenCode) writes its own diagnostics to stderr, and they can quote what the
agent read. At `quiet`, fullsend writes that stderr to `agent-stderr.log` in
the iteration directory, next to `output.jsonl`, instead of the job log. The
log gets one line with the count, never the text, even when the run fails:

```text
Agent CLI stderr: 3 line(s) kept out of the log at quiet, in agent-stderr.log
```

The file follows the same [`artifacts`](#artifacts) rule as the transcripts:
`all` uploads it, while `metadata` and `none` leave it out. At `full` and
`tools`, stderr goes to the job log as before.

Only the printed log changes. Telemetry spans, Level 3 content capture
([ADR 0050](../ADRs/0050-distributed-tracing-instrumentation.md)), the
validation feedback that the next iteration gets, and the run artifact still
receive everything. To keep reasoning and tool content under `quiet`, export
it over OTLP to a backend you control (see
[Distributed tracing](../guides/infrastructure/distributed-tracing.md)), and
set [`artifacts`](#artifacts) separately for the run artifact.

- **`verbosity`** — The level for every run. Unset means `full`.
- **`by_source`** — Levels for runs started from one source. Keys follow the
  same rules as [`artifacts.by_source`](#artifacts): the normalized event's
  `source.system`, lowercase with no surrounding spaces, and open strings, so
  a later adapter's source name works with no schema change.

**Resolution.** The stricter level wins: the runner uses the stricter of
`verbosity` and the `by_source` entry for the run's source, where `quiet` is
stricter than `tools`, which is stricter than `full`. A source with no entry
gets `verbosity`.

- `fullsend run` finds the run's source the same way as
  [`artifacts`](#artifacts): a valid normalized event, else a native GitHub
  event.
- A run whose source is unknown gets the strictest of `verbosity` and every
  `by_source` entry.
- When the level isn't `full`, the run prints one line naming the level and
  how it was chosen, for example:

```text
Progress log: quiet (run source "jira" from the normalized event)
```

**Fails closed.** If the level can't be resolved, for example because of an
invalid level or a `by_source` key that isn't lowercase, the run logs at
`quiet`. An event file that can't be read or parsed doesn't get that far: the
run stops before it starts the agent, with `reading event file ...` or
`parsing event file ...`.

**Layers.** Across `config.base.yaml` and `config.yaml`, an explicit
`verbosity` overrides and `by_source` merges per key. The `fullsend repos`
safety gate ([ADR 0122](../ADRs/0122-declarative-repo-configuration.md))
treats lowering an effective level toward `full` as a relaxation, as it does
for `artifacts`.

Logs written by pre-scripts and post-scripts aren't covered; those scripts are
the repository owner's own code.

### `trace_context`

The repository's trace-context keys
([ADR 0154](../ADRs/0154-correlate-work-item-and-behaviour-scenario-traces.md)):
its installation ID, the public keys that verify its trace-context envelopes,
and the name of the secret that holds its private signing key. Every value in
the block is public. `fullsend repos install` generates the keys of GitHub
repositories (see
[Trace Context Reference — Key lifecycle](trace-context.md#key-lifecycle)).
Nothing signs or verifies an envelope with them yet.

- **`installation_id`** — Identifies the repository's key set: exactly 32
  lowercase hex characters (128 bits), not all zero. Install keeps it through
  recovery, rotation and reinstall while the `repos.yaml` entry keeps its
  `trace_context`; a fully uninstalled repository declared again without it
  starts a new installation.
- **`signing_key.secret`** — The secret that holds the private signing key. It
  must be exactly `FULLSEND_TRACE_SIGNING_KEY`. The key itself never appears in
  configuration.
- **`verification_keys.active`** — The public key of the current signing key:
  standard base64, with padding, of a 32-byte Ed25519 public key.
- **`verification_keys.retained`** — Optional. Earlier public keys, in the same
  form, so that envelopes signed with their private keys still verify. Within
  an installation, install never removes one; enrolling a fully uninstalled
  repository again replaces the whole block.

On GitHub, `fullsend repos install` records the block in the repository's
concrete `repos.yaml` entry as `config.trace_context`. Install renders the
block into the managed `.fullsend/config.yaml`. Commit the `repos.yaml`
changes install makes. Only a concrete repository entry may declare it:
manifest validation rejects it in `defaults.config`, `github.config`,
`gitlab.config` and glob entries. `repos install` also rejects a configuration
preset or an existing `.fullsend/config.base.yaml` that contains it, and
`github setup` rejects a `--config` preset that contains it. `config.base.yaml`
never supplies the block.

A block must be complete: it needs `installation_id`, `signing_key.secret` and
`verification_keys.active`. No two keys may share a key ID (the first 8 bytes
of the SHA-256 hash of the public key), so a key cannot be both active and
retained or be listed twice. Validation errors name the field, for example
`trace_context.verification_keys.retained[1]`, and never show its value. A
value of the wrong YAML type, such as text where `signing_key` needs a
mapping, fails parsing before validation. The parse error can quote the
value's first characters, and `fullsend repos set` repeats the whole value
when it is not the mapping or list the path needs. `fullsend lint` reports a
malformed block in `.fullsend/config.yaml`, manifest validation refuses one in
`repos.yaml`, and `fullsend run` fails on one before it creates the sandbox.

### `role_attestation`

Trust configuration for role attestations
([ADR 0168](../ADRs/0168-authenticate-fullsend-contributions-with-role-signatures.md),
[Role attestation v1](../normative/role-attestation/v1/README.md#trust-configuration)).
Trusted host-side Fullsend code signs the content it writes with Sigstore
keyless signing. It uses the workflow's OIDC identity and never passes the
token to the agent sandbox. This block decides whether writers sign, which
workflows may sign, and which Sigstore instance they use. Fullsend reads it
from the target-branch configuration checkout, never from a pull-request head,
an event, or agent output.

- **`signing`** — Default `true`. When `false`, writers post without an
  attestation.
- **`trusted_workflow_repositories`** — Default empty. Repositories, as
  `owner/repo`, that may host the signing workflow. `fullsend-ai/fullsend` is
  always trusted, as in the token mint.
- **`allowed_workflow_files`** — Default `reusable-dispatch.yml` and
  `reusable-prioritize.yml`. Either a list of workflow file basenames, or the
  scalar `"*"`, which allows any basename. A `"*"` inside a list, or any other
  scalar, is invalid. `"*"` never relaxes the host or the
  `.github/workflows/` location rule.
- **`sigstore`** — Omit it to use the public Sigstore instance. An empty
  mapping (`sigstore: {}`) selects the public instance explicitly, which is how
  an overlay returns to it from an alternate instance that a parent layer or
  the installed base sets; `sigstore: null` is the same as omitting it and
  inherits. Its trusted
  root and signing configuration come through the TUF root that `sigstore-go`
  embeds, and the Fulcio audience is `sigstore`. The public instance publishes
  each signing certificate, so a writer signs with it only when the workflow
  token confirms that the repository is public. Private and internal
  repositories need an alternate instance, which this mapping selects:
  - **`client_trust_config`** — Required. An HTTPS URL of a Sigstore
    `ClientTrustConfig` document, with a `#sha256=<64 lowercase hex>` hash of
    its exact bytes. The document must contain both a `trustedRoot` and a
    `signingConfig`. Every Fulcio, Rekor, and timestamp-authority endpoint it
    names must use HTTPS.
  - **`oidc_issuer`** — Required. The HTTPS issuer that certificates carry.
  - **`oidc_audience`** — Optional, default `sigstore`. It must not be
    `fullsend-mint`, so a signing token can never be exchanged at the mint.
  - **`server_url`** — The HTTPS web base URL of the run platform. Required
    unless `oidc_issuer` is `https://token.actions.githubusercontent.com`, where
    it defaults to `https://github.com`.

  The alternate instance's services must be reachable at public addresses.
  The host-side signer fetches the `client_trust_config` document, and sends
  requests to the Fulcio, Rekor, and timestamp-authority endpoints it names,
  through a client that ignores environment proxies, refuses redirects to
  another host or to plain HTTP, and refuses to connect to loopback, private,
  link-local, and other reserved addresses. An instance that is reachable only
  on an internal network, such as a self-hosted GitHub Enterprise Server
  deployment with a Sigstore stack on a private network, fails with
  `all resolved addresses for ... are blocked` on the first fetch, and there
  is no opt-out in v1. Host those services, or a front end for them, at a
  public address.

Each field falls through to `config.base.yaml` and then to the default when
the overlay omits it. The `sigstore` mapping is replaced as a whole. Unknown
members are invalid, both in the block and in `sigstore`. Before it signs, the
writer applies the token mint's workflow rules to the token's claims. The
repository owner must be set, and the `job_workflow_ref` must name a trusted
host and an allowed file under `.github/workflows/`. Writers retry transient
signing failures at most three times within 60 seconds. The `fullsend repos`
safety gate ([ADR 0122](../ADRs/0122-declarative-repo-configuration.md))
treats turning `signing` off, widening `allowed_workflow_files` or
`trusted_workflow_repositories`, and replacing or removing `sigstore` as
relaxations that the manifest must declare in the overlay, as it does for
`artifacts`.

## Installation model

This reference documents the **per-repo** config format (stored in
`.fullsend/config.yaml` within the target repository). Per-repo is the only
supported installation model. Per-org installation was removed
([ADR 0044](../ADRs/0044-deprecate-per-org-installation-mode.md)). Fullsend
rejects a `config.yaml` that uses the old per-org format, which is any file
with top-level `dispatch`, `repos`, or `defaults` keys.

## Layered configuration

Per-repo config supports a two-file layered system:

| File | Role |
|------|------|
| `config.yaml` | Overlay — repo-specific customization (writable) |
| `config.base.yaml` | Base — vendor preset or shared baseline (read-through) |

Fields unset in the overlay fall through to the base layer, then to compiled-in
code defaults. For complete merge rules, see
[Layered Config Reference](../guides/infrastructure/layered-config-reference.md).

## See also

- [Layered Config Reference](../guides/infrastructure/layered-config-reference.md)
  — precedence, merge rules, and code defaults for every field
- [Harness Field Reference](harness-reference.md) — fields available in harness
  YAML files (per-agent configuration)
- [Configuring GitHub](../guides/getting-started/configuring-github.md) —
  initial per-repo setup
- [Configuring GitLab](../guides/getting-started/configuring-gitlab.md) —
  initial per-repo setup
- [Bring Your Own Agent](../guides/user/bring-your-own-agent.md) — agent
  registration and harness authoring
- [Configuring Agent Behavior](../guides/user/customizing-agents.md) — tuning
  agents via config and harness
- [`fullsend agent`](../cli/agent.md) — CLI commands for managing registered
  agents
