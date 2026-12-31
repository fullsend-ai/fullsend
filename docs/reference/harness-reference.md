# Harness Field Reference

Complete reference for all fields available in a fullsend harness YAML file. For a guide-oriented introduction to harnesses, see [Bring Your Own Agent](../guides/user/bring-your-own-agent.md).

```yaml
# ── Required ──────────────────────────────────────────────────
agent: agents/my-agent.md           # Path to agent definition
role: triage                        # A role the mint serves (built-in on the hosted mint); not the agent's name. Format: lowercase letter first, then a-z, 0-9, _, -; no double hyphens
policy: policies/base.yaml          # Sandbox policy; required

# ── Identity & metadata ──────────────────────────────────────
schema_version: 1                   # Schema contract version (ADR 0127); defaults to `1`
slug: my-org-my-role                # Install-time App discovery (convention: <org>-<role>); not read by the mint
description: One-line summary       # Human-readable description
doc: docs/agents/my-agent.md        # Source-repo-only; not resolved at runtime
trigger: "event.entity.kind == 'work_item'"  # Optional CEL expression over NormalizedEvent (see CEL Triggers Reference)

# ── Entity slots (entity-source configuration v1) ─────────────
# entity_kinds:                     # Absent = event-only harness; {} = default source/target work_item slots
#   source: work_item               # work_item or change_proposal; missing source = work_item
#   target: change_proposal         # missing target = the effective source kind
#   related_work: work_item         # additional slots must name their kind
# entity_filters:                   # Per slot, per provider (github, gitlab, jira) native query
#   source:
#     github: 'is:open label:"needs-code" no:assignee'
#     gitlab: open
#     jira: 'statusCategory != Done'

# ── Input source ──────────────────────────────────────────────
input_source: external              # Who wrote the text the agent reads: external or maintainer; absent = FULLSEND_INPUT_SOURCE, else maintainer
# allow_forge_write: true           # Let an external-input run attach a forge-write provider (type fullsend-github, fullsend-gitlab-rw or fullsend-gitlab-forge)

# ── Composition ───────────────────────────────────────────────
base: harness/common-base.yaml      # Inherit from another harness (local or URL)

# ── Sandbox ───────────────────────────────────────────────────
image: ghcr.io/fullsend-ai/fullsend-sandbox:latest
model: opus                         # LLM model override
effort: high                        # Reasoning effort (low, medium, high, xhigh, max); claude runtime only
# readonly_repo: true               # make the checkout read-only (chmod a-w, .git/ excluded); absent = inherit from base; false overrides a base true
# allow_ci_variable_credential: true # GitLab: print the CI/CD-variable credential notice as info, not a warning (default false; not inherited)
providers:                           # Network access via provider profiles
  - vertex-ai                       # Bare builtin name: resolves to fullsend's embedded definition
  - github                          # Same; or a providers/<name>.yaml path for a local/custom definition

# ── Skills & plugins ──────────────────────────────────────────
skills:
  - skills/my-skill                  # Local path or URL with #sha256=...
  - skills/pr-review:                # Map form: per-file overrides (staged per run)
      sub-agents/security.md: overrides/security.md   # Replace (or add) from a local file
      sub-agents/extra.md: https://example.com/extra.md#sha256=abc...  # Or a pinned URL
      sub-agents/user-experience.md: null             # Remove from this run's copy
plugins:                             # Directories a runtime loads (ADR 0094)
  - plugins/gopls-lsp                # Claude plugin (plugin.json); Claude Code loads it
  - extensions/go-diagnostics        # pi extension (index.* or package.json entry point)
  - path: extensions/pi-fff          # Object form only when env or runtime options are needed
    env:
      FFF_MULTIGREP: "1"             # Exported before the runtime starts (code-loaded entries)
    pi:
      args: ["--fff-mode", "override"] # Flags the extension registers with pi.registerFlag
openshell:                           # OpenShell sandbox profiles
  profiles:
    - https://example.com/profile.yaml#sha256=abc...

# ── Preflight (host-dependency gate, ADR 0129) ────────────────
preflight_check: 'python3 -c "import jsonschema"'  # Literal sh -c command (NOT a script path); host-dependency gate, runs once before pre_script and sandbox creation

# ── Scripts (local paths only) ────────────────────────────────
pre_script: scripts/pre-my-agent.sh
post_script: scripts/post-my-agent.sh
agent_input: inputs/my-agent/        # Local directory of files passed as agent input

# ── Mint privilege per run-stage (ADR 0073) ───────────────────
privilege_levels:
  pre_script: write                 # host-side deterministic automation
  runtime: read                     # LLM sandbox / validation_loop inherit this
  post_script: write
  # default: write                  # used for unlisted stages; omitted field = write everywhere

# ── Validation ────────────────────────────────────────────────
validation_loop:
  script: scripts/validate-output-schema.sh
  preflight_check: 'python3 -c "import jsonschema"'  # ⚠ Deprecated: use the top-level preflight_check. Literal sh -c command (NOT a script path); runs before sandbox creation in the allowlisted preflight environment
  max_iterations: 2
  feedback_mode: append              # "none" (default) or "append" — append the
                                     # previous validation feedback to the agent
                                     # prompt on retry

# ── Host files ────────────────────────────────────────────────
host_files:
  - src: env/my-agent.env            # Runner path (supports ${VAR})
    dest: /sandbox/workspace/.env.d/my-agent.env
    expand: true                     # Resolve ${VAR} in contents
  - src: ${SOME_CREDENTIAL}
    dest: /tmp/.cred.json
    optional: true                   # Skip if missing
    # allow_durable: true            # Only for a key the run cannot revoke

# ── Environment ───────────────────────────────────────────────
env:
  runner:                            # Available to pre/post scripts
    MY_VAR: "${MY_VAR}"
  sandbox:                           # Available inside sandbox; reserved names are dropped
    MY_SETTING: "value"
runner_env:                          # ⚠ Deprecated: use env.runner instead
  MY_VAR: "${MY_VAR}"

# ── Timeouts ──────────────────────────────────────────────────
timeout_minutes: 20                  # Per-iteration budget (default 30); exported to
                                     # the sandbox as FULLSEND_TIMEOUT_MINUTES
sandbox_timeout_seconds: 300         # 30-600

# ── Remote resources ──────────────────────────────────────────
allowed_remote_resources:
  - https://github.com/my-org/agent-library/
allow_runtime_fetch: true
max_runtime_fetches: 10

# ── API servers ───────────────────────────────────────────────
api_servers:                         # Host-side REST proxies exposed to sandbox
  - name: my-api
    script: scripts/api-server.sh    # Local script that runs the server
    port: 8080                       # Port the sandbox connects to
    env:                             # Env vars for the server process
      API_KEY: "${API_KEY}"

# ── Conditional overrides (CEL-guarded, merge-all-matching) ──
overlays:
- when: 'event.source.system == "jira" && runtime.forge == "github"'
  pre_script: scripts/pre-jira-on-gh.sh
  skills: [skills/jira-read]          # Merged with top-level
  env:
    runner:
      GH_TOKEN: "${GH_TOKEN}"
      JIRA_TOKEN: "${FULLSEND_JIRA_TOKEN}"
      JIRA_USER_EMAIL: "${FULLSEND_JIRA_EMAIL}"
- when: 'runtime.forge == "github"'
  pre_script: scripts/pre-gh.sh
  post_script: scripts/post-gh.sh
  skills: [skills/github-specific]    # Merged with top-level
  providers: [providers/myorg-github.yaml]  # Concatenated with top-level
  openshell:
    profiles: [profiles/myorg-github.yaml]  # Concatenated with top-level
  host_files:                         # Overlay-specific host files
    - src: env/github.env
      dest: /sandbox/workspace/.env.d/forge.env
  env:
    runner:
      GH_TOKEN: "${GH_TOKEN}"
- when: 'event.source.system == "jira"'
  pre_script: scripts/pre-jira.sh

# ── Security ──────────────────────────────────────────────────
security:
  enabled: true                     # false disables sandbox security hooks
  fail_mode: closed                  # "closed" (default) or "open"
```

> **Naming convention:** Prefix settings that tune one agent's behavior with
> that agent's role in caps, e.g. `REVIEW_SEVERITY_THRESHOLD` — this avoids
> collisions when multiple agents share a sandbox or env file.
>
> A setting meant to apply the same way across every agent (like
> `roles` or `tracker.<provider>.allowed_targets`) belongs in `config.yaml`
> instead, not as an env var.

## Field details

Most fields are self-explanatory from the inline comments above. This section expands on fields where additional context helps.

**`image`** — The sandbox container image. On GitHub Actions a private `ghcr.io` package works on code and fix harnesses, whose shipped workflows grant `packages: read`; see [GitHub Packages credentials](../cli/run.md#github-packages-credentials). On GitLab CI, an image on the instance's container registry (`CI_REGISTRY`) is pulled with the job's `CI_REGISTRY_USER` and `CI_REGISTRY_PASSWORD`.

**`readonly_repo`** — When `true`, the runner makes the checkout read-only in the sandbox before the agent starts: it removes write permission (`chmod a-w`) from every file and directory in the checkout except `.git/`. A harness that leaves the field out inherits it from its `base:`, and gets a writable checkout when no base sets it. An explicit `false` keeps the checkout writable, even when the base sets `true`. **Top level only** — a `readonly_repo` key placed under `overlays:`/`forge:` is silently ignored. The step also runs `chown -R sandbox:sandbox` on `.git/`. If the step fails, for example on an image that has no `sandbox` user, the run stops with `read-only repo enforcement failed`. That applies to a harness that inherits `true` as well. To fix it, build the image on the fullsend sandbox image, which has that user (see [Extending the sandbox image](../guides/user/customizing-agents.md#extending-the-sandbox-image)), or set `readonly_repo: false` in the harness to keep a writable checkout.

**`role`** — The agent's identity within fullsend. Dispatch uses the role to match config-registered agents to built-in defaults (same-name config agents take precedence). The role also determines which GitHub App credentials **and permissions** the mint service issues. It must be a role the mint serves: on the hosted mint that is the fixed built-in set (`triage`, `coder`, `review`, `retro`, `prioritize`, `fullsend`); custom roles require your own mint. An unserved role returns `403`. See [Custom Agent Identity](../guides/user/custom-agent-identity.md).

**`privilege_levels`** — Maps run-stages to named mint privilege levels so the LLM sandbox can receive a narrower token than host-side scripts. Keys: `pre_script`, `runtime`, `post_script`, and `default` (covers unlisted stages). `validation_loop` is not a key — it inherits `runtime` because it shares that stage's security context. Level names are lowercase identifiers (`read` and `write` on every role; custom roles may define more). When the field is omitted, every stage gets `write`, matching pre-ADR-0073 behavior. The runner mints the `runtime` token **before** provider credential expansion and `host_files` with `expand: true`, remints around `pre_script` when that stage differs, and remints for `post_script` after sandbox teardown. A remint failure is fatal (aborts the run) whenever the configured stage level differs from the currently active token's level; it is non-fatal — falling back to the existing token — only when the levels match (a same-level expiry refresh). **Top level only** — a `privilege_levels` key placed under `overlays:`/`forge:` is silently ignored; only `base:` composition (see the merge table below) can override it. See [ADR 0073](../ADRs/0073-named-mint-privilege-levels.md).

**`slug`** — Install-time hint used by `fullsend github setup` to find or name the GitHub App. The `<org>-<role>` convention keeps slugs unique when multiple orgs share a mint. The **mint does not read `slug`** when issuing a token — identity and permissions come from `role`, so changing `slug` alone changes neither. For a custom GitHub App identity, see [Custom Agent Identity](../guides/user/custom-agent-identity.md).

**`doc`** — Path to a human-readable document describing the agent's purpose and design. Resolved in the source repo only; the runtime ignores it. Useful for documentation indexes and discoverability.

**`schema_version`** — Declares the schema contract version of the harness
document. A scalar integer; the maximum supported version is currently `1`,
and an absent field means version `1` — the implicit contract of every
harness written before the field existed — so existing harnesses remain
valid. `schema_version: null` and `schema_version: ~` count as absent too.
An invalid `schema_version` value fails at parse time as a load failure —
not a `Harness.Lint()` finding — in every raw composition layer, before
layers merge and before forge/overlay resolution. The error shapes:

- **Malformed** — a non-integer value (a string, any float — including
  `1.0` and `1.5` — or a mapping) fails with the YAML type error naming the
  offending line (`line N: cannot unmarshal ...`), wrapped under the
  loader's `parsing harness YAML:` prefix.
- **Zero or negative** — fails with
  `schema_version must be a positive integer, got N`.
- **Unsupported** — a version above the maximum supported fails naming the
  declared version, the maximum, and the remedy: upgrade fullsend to a
  release that supports it, or pin harness content declaring a supported
  version.

Compatibility also runs backward by construction: a build loads any declared
`schema_version` from `1` through its maximum supported version, and that
maximum only grows across releases, so newer binaries read older files.
Whether a future schema version may stop interpreting older-version field
semantics — and whether a deprecation floor can ever retire an older declared
version — is deliberately left to the cross-version policy that ADR 0127
does not set.

**Top level only** — it is not a `ForgeConfig` field, so a `schema_version`
key placed under `overlays:`/`forge:` is silently ignored; only `base:`
composition carries it. A `base:` layer whose effective version differs
from the harness composing it is rejected at load time with an error naming
both versions and the layer, so mixed-version layers never merge. The merged
harness keeps the child's own declaration — an absent child stays absent
(version `1`).
See [ADR 0127](../ADRs/0127-harness-schema-versioning-and-field-types.md).

**`preflight_check`** — A single eager host-dependency gate for `pre_script`,
`post_script`, and `validation_loop`
([ADR 0129](../ADRs/0129-extend-preflight-coverage-to-pre-and-post-scripts.md)).
The value is a literal command, executed verbatim via `sh -c` on the host
with no working directory set, so relative paths resolve against the
runner's working directory. It is never fetched or staged the way
`pre_script` is — a value like `scripts/check.sh` runs as command text, not
as a delivered file; inline a self-contained probe such as
`python3 -c "import jsonschema"` instead (lint flags a bare path-like
value; [ADR 0128](../ADRs/0128-preflight-check-literal-command.md)). The
check runs exactly once per run, before `pre_script` (when present), before
sandbox creation and repository checkout, and before any nested
`validation_loop.preflight_check`; a nonzero exit or a timeout (30 seconds)
stops the run before all of them — and before a pre-script skip decision,
so the gate intentionally probes post-script dependencies even on runs the
pre-script would skip. An absent, empty, or whitespace-only value means no
gate: run behavior is unchanged.

The command runs in the same minimal allowlisted environment as the nested
check: the host `PATH`, `HOME`, and `TMPDIR` (when set), the runner-forced
`FULLSEND_DIR` and `PYTHONDONTWRITEBYTECODE`, and non-credential variables
declared under `env.runner`/`runner_env` — nothing else is inherited from
the process environment, and credential names (forge, mint, and provider
tokens, runner secrets, and the OIDC/trigger names) are excluded even when
declared. Plain `${VAR}` references are validated and expanded before any
shell executes: a reference to a name outside that environment fails the
run beforehand, naming the variable (never its value); a runner-secret
name is refused at harness validation. On failure or timeout, diagnostics
carry only redacted command text and output. The brace-form, bare-`$VAR`,
and redaction semantics are those described under
`validation_loop.preflight_check` below; the two fields share one executor.

In `base:` composition the field merges as a scalar: a child's non-blank
value replaces the base's, an absent, empty, or whitespace-only child
inherits the base's, and values never append or combine. An overriding child check must therefore cover the
dependencies of any inherited `pre_script`, `post_script`, or validation
script still present in the composed harness, and of every script a
matching overlay may select — the single top-level check gates whichever
scripts the overlays selected. It is top level only — not a `ForgeConfig`
field, so a `preflight_check:` key under `overlays:` or `forge:` is
silently ignored.

`validation_loop.preflight_check` is deprecated in favor of this field: the
nested field still works, but lint emits a deprecation warning naming the
top-level replacement, and removal is separately gated
([ADR 0127](../ADRs/0127-harness-schema-versioning-and-field-types.md)).
During migration, when both fields are set both checks run before `pre_script`
and sandbox creation, sequentially: the top-level check first, then — only if
it passed — the nested check in its previous position. A failing top-level
check prevents the nested check from running at all. A harness that sets only
the nested field behaves exactly as before: the nested check still runs
immediately before sandbox creation, exactly where it ran before this field
existed.

**`validation_loop.feedback_mode`** — Controls how validation feedback reaches the agent for its next iteration. `none` (default): no feedback; `append`: the previous iteration's validation feedback is appended to the agent prompt on retry. See [Configuring agent behavior](../guides/user/customizing-agents.md) for examples.

**`validation_loop.max_iterations`** — The maximum number of agent runs in one invocation (default 1). An unsuccessful iteration may be retried; an iteration the runner killed at `timeout_minutes` is not retried. See [`fullsend run` § Budget and deadline](../cli/run.md#budget-and-deadline) and [ADR 0105](../ADRs/0105-timed-out-iteration-ends-the-run.md).

**`validation_loop.preflight_check`** — **Deprecated:** use the top-level `preflight_check` above instead (see its entry for the deprecation warning, migration ordering, and removal gate). A host-dependency probe run before sandbox creation as a literal `sh -c` command ([ADR 0128](../ADRs/0128-preflight-check-literal-command.md)). It uses the host process's working directory and is not resolved through the resource-fetch pipeline. Prefer a self-contained probe such as `python3 -c "import jsonschema"`; a relative script command works only if its file is present in that host working directory. The probe runs in a minimal allowlisted environment: the host `PATH`, `HOME`, and `TMPDIR` (when set), the runner-forced `FULLSEND_DIR` and `PYTHONDONTWRITEBYTECODE`, and non-credential variables declared under `env.runner`/`runner_env` — nothing else is inherited from the process environment. Credential names (`GH_TOKEN`, `GITHUB_TOKEN`, `GH_ENTERPRISE_TOKEN`, `GITHUB_ENTERPRISE_TOKEN`, `GITLAB_TOKEN`, the minted role tokens `PUSH_TOKEN` and `REVIEW_TOKEN`, `FULLSEND_FORGE_TOKEN`, `FULLSEND_FETCH_TOKEN`, `FULLSEND_GITLAB_*` role tokens, `OPENAI_API_KEY`, `GH_WORKFLOW_TOKEN`, and the OIDC/trigger/runner-secret names) are excluded even when declared under `env.runner`. The runner-owned bot-role helper names `FULLSEND_BOT_ROLE_URL`, `FULLSEND_BOT_ROLE_TOKEN` and `FULLSEND_ENTITY_ID` are excluded the same way even though they are not all credentials: a harness-declared value for them must not reach a preflight command (see [Bring your own agent](../guides/user/bring-your-own-agent.md#resolving-a-comments-bot-role)). Plain `${VAR}` references are validated and expanded before the command runs: a plain reference to a name outside the allowlisted environment fails the run before any shell executes, naming the variable (never its value) and pointing to the allowlist and the `env.runner` declaration channel. Non-plain brace forms such as `${VAR:-default}` are not validated and silently expand to empty rather than failing the run. On failure or timeout, diagnostics carry only redacted command text and output. When the command contains no `${...}` reference, bare `$VAR` references are left to the shell, where every non-allowlisted name is unset; once a brace reference is present, bare references are also resolved against the preflight environment before the shell runs, and a bare reference to a name outside it expands to empty, matching the shell's unset semantics.

**`env.runner`** — Variables passed to host-side scripts (`pre_script`, `post_script`,
and `validation_loop.script`), layered over the `fullsend run`
process environment. (The preflight checks — top-level `preflight_check` and
`validation_loop.preflight_check` — also read `env.runner` declarations, but
atop their own allowlisted environment; see above, not the process
environment.) These names are **not** inherited from that environment:

- the Jira repository secrets `FULLSEND_JIRA_TOKEN`, `FULLSEND_JIRA_EMAIL`,
  `FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET`;
- the reserved names `JIRA_TOKEN` and `JIRA_USER_EMAIL`;
- the OTLP collector headers `OTEL_EXPORTER_OTLP_HEADERS` and `OTEL_EXPORTER_OTLP_*_HEADERS`
  (for example `OTEL_EXPORTER_OTLP_TRACES_HEADERS`);
- the runner-owned bot-role helper names `FULLSEND_BOT_ROLE_URL`,
  `FULLSEND_BOT_ROLE_TOKEN` and `FULLSEND_ENTITY_ID`, which only `fullsend run`
  itself sets, when it starts the helper for a `pre_script`/`post_script` (see
  [Bring your own agent](../guides/user/bring-your-own-agent.md#resolving-a-comments-bot-role)):
  an inherited value — an outer run's helper, or a workflow-level environment
  variable — must not answer lookups for a run whose own helper did not start.

A script receives the Jira secrets, the reserved Jira names and the OTLP headers only when the
harness declares them under `env.runner`, for example
`JIRA_TOKEN: "${FULLSEND_JIRA_TOKEN}"`. The bot-role helper names are the exception: an
`env.runner` entry with a literal value for one is dropped, and `fullsend run` injects the names
itself when it starts the helper, so declaring one delivers nothing. A `${...}` reference to
`FULLSEND_BOT_ROLE_URL` or `FULLSEND_BOT_ROLE_TOKEN` also fails run validation (and
`fullsend lint`) instead of resolving, because the pair is denied at every harness expansion
site. A script that reads the `JIRA_*` names gets them
mapped from the Jira repository secrets: `JIRA_TOKEN: "${FULLSEND_JIRA_TOKEN}"`,
`JIRA_USER_EMAIL: "${FULLSEND_JIRA_EMAIL}"`. `fullsend run` itself still reads these names for its
own Jira client and trace export. Earlier releases passed them to every script. See
[Jira integration § Jira repository secrets in agent runs](../guides/user/jira-integration.md#jira-repository-secrets-in-agent-runs).
`FULLSEND_JIRA_EMAIL` is optional: a `${FULLSEND_JIRA_EMAIL}` reference does not fail validation
when the variable is unset, and an `env.runner` entry for it that resolves empty is omitted, so
the script sees no variable rather than an empty one. `FULLSEND_JIRA_CLIENT_ID` and
`FULLSEND_JIRA_CLIENT_SECRET` (a service account's OAuth 2.0 credential) are optional the same
way, and `FULLSEND_JIRA_TOKEN` is optional too while the complete client-credential pair is
mapped under `env.runner`: a pair present only in the `fullsend run` process environment never
reaches the pre-script and does not count. A harness can
therefore declare both credential types. On a run that did not originate from
Jira (GitHub, GitLab, Forgejo, or an unknown source), `FULLSEND_JIRA_TOKEN`
is optional even without client credentials unless the harness opts in to filing results in Jira
or the run is a retro run with a Jira issue `ORIGINATING_URL`. A Jira issue URL alone does not
require credentials for other roles. The opt-in is either a `FULLSEND_TRACKER: jira` declared in
`env.runner` (or the deprecated top-level `runner_env`), which always counts, or one inherited
from the environment the scripts receive, such as a GitLab project CI/CD variable. An inherited
opt-in counts only when the harness also maps a Jira credential under `env.runner`: an entry for
`JIRA_TOKEN`, `FULLSEND_JIRA_CLIENT_ID`, or `FULLSEND_JIRA_CLIENT_SECRET`. A harness that maps no
Jira credential is not gated by an inherited `FULLSEND_TRACKER=jira`, so a workflow- or
GitLab-project-level variable does not make the token required for an unrelated agent. Where
the token is optional, an absent reference resolves empty and the entry is dropped instead of
aborting the run (#9860). The opt-in is checked against the
script environment, so the credential must be mapped under `env.runner` — a `JIRA_TOKEN` entry,
or both `FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET`; a `FULLSEND_JIRA_TOKEN` entry
on its own does not satisfy it (the scripts pass only `JIRA_TOKEN` to their auth selector), and a
value that exists only in the `fullsend run` process environment does not reach the pre-script. A
harness with the retro role (`role: retro`, the field dispatch keys its Jira credential
forwarding on) that also sets `RETRO_MODE: summary_only` files no issue and skips every Jira
requirement on a run that originates from the forge, so it is not treated as a filing opt-in
there and its `${JIRA_BASE_URL}` reference resolves empty instead of failing validation; a run
that started from a Jira issue still posts its summary back to that issue and keeps the opt-in.
Scripts always run with `PYTHONDONTWRITEBYTECODE=1`,
overriding any `env.runner` value, so bytecode never breaks the hash-verified fetch cache.

Outside `env.runner`, the Jira repository secrets expand as follows:

- **Sandbox-bound sites** (`env.sandbox`, expanded `host_files` content, `FULLSEND_OUTPUT_FILE`
  and provider config values): all four expand empty.
- **Provider credential values:** `${FULLSEND_JIRA_TOKEN}` expands, because credential values
  reach only the provider proxy and never the sandbox. `FULLSEND_JIRA_EMAIL`,
  `FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET` expand empty.

The runner-owned bot-role helper names `FULLSEND_BOT_ROLE_URL` and
`FULLSEND_BOT_ROLE_TOKEN` expand empty at the same sandbox-bound sites
(`env.sandbox` values, expanded `host_files` content, `FULLSEND_OUTPUT_FILE`),
in provider values, and in `env.runner` and `runner_env` values: a nested
`fullsend run` started by a pre- or post-script inherits the outer run's
helper variables in its process environment, and the alias path — a different
`env.sandbox` key, staged host-file content, or an `env.runner`/`runner_env`
entry referencing them — must not carry the outer run's helper credential to
the inner agent. At the `env.runner` and `runner_env` sites the reference
fails run validation (and `fullsend lint`) instead of resolving to an empty
string, the same fail-closed refusal the OIDC credential names get.

For a Jira-sourced run, `fullsend run` sets three connection variables before env expansion,
replacing any inherited value:

- `JIRA_BASE_URL`: `base_url` of the resolved `connections.jira` (declared directly, or translated from legacy `tracker.jira`).
- `JIRA_API_URL`: the API gateway base `{api_url}/ex/jira/{cloudId}`, with `api_url` from the same connection.
- `JIRA_USER_EMAIL`: the trimmed `FULLSEND_JIRA_EMAIL`, or empty when that is unset or blank.

A `${JIRA_BASE_URL}`, `${JIRA_API_URL}` or `${JIRA_USER_EMAIL}` reference in `env.runner`,
`env.sandbox`, or a `host_files` entry with `expand: true` resolves to these values. A key in the
`FULLSEND_GITHUB_RUNNER_SECRETS` object (described below) cannot override any of these names.

A Jira-sourced run stops before the sandbox starts when it cannot build `JIRA_API_URL`, instead
of letting agents fall back to the site URL:

- cloud-ID discovery fails;
- the run is `--offline`;
- the Jira connection settings (`connections.jira`, or legacy `tracker.jira`) are missing or invalid.

Runs from other sources do not get these variables from `fullsend run`, so reference them only in an overlay guarded on `event.source.system == "jira"`: an unset reference
fails env validation on a GitHub or GitLab run. See
[Jira integration § Jira connection variables in agent runs](../guides/user/jira-integration.md#jira-connection-variables-in-agent-runs).

`env.runner` values never reach the sandbox. Each value is expanded with `${NAME}` after `base:` composition and overlays are resolved. Names come from the runner's environment and, on GitHub, from the `FULLSEND_GITHUB_RUNNER_SECRETS` object ([ADR 0136](../ADRs/0136-runner-secrets-through-one-stored-secret.md)). A name in that object wins over a runner variable of the same name. In CI the composite action stages the object in a mode 0600 file and `fullsend run` deletes it after reading, so the object is never in the environment of `fullsend run` or of any process it starts. Keys the harness does not reference reach no script. A referenced value reaches the script as an ordinary environment variable, and scripts run as the job user. With the object unset, expansion behaves as before.

These rules make a run fail before `pre_script` starts:

- **Refused names.** A key in the object may not be a runner-owned name. That
  covers `GH_WORKFLOW_TOKEN`, the OIDC request variables, provider-only keys
  such as `OPENAI_API_KEY`, the `FULLSEND_*`, `GITHUB_*`, `ACTIONS_*`,
  `RUNNER_*`, `CI_*`, `LD_*`, `DYLD_*`, `OTEL_*`, `GOOGLE_*` and `CLOUDSDK_*`
  families, the minted role tokens (`GH_TOKEN`, `GH_ENTERPRISE_TOKEN`,
  `GITHUB_ENTERPRISE_TOKEN`, `PUSH_TOKEN`, `PUSH_TOKEN_SOURCE`,
  `REVIEW_TOKEN`, `GITLAB_TOKEN`), `PATH`, the
  runner-infrastructure names (`HOME`, `SHELL`, `BASH_ENV`, `ENV`,
  `TRACEPARENT`), and every name the reusable workflow sets on the `fullsend
  run` step, such as `JIRA_BASE_URL` on `harness-run`, plus `JIRA_TOKEN` and
  `JIRA_USER_EMAIL`, which fullsend reserves for the Jira sandbox provider and
  email. An `env.runner` key with one of those names
  may not receive a value from the object either. `GH_ENTERPRISE_TOKEN` is
  refused because the mint now owns it; a repository that stores an enterprise
  credential under that name must store it under a different name and
  reference it from `env.runner` under a name the runner does not own.
  Credential-class names beyond
  the runner-infrastructure names, `PATH`, and the `LD_*`/`DYLD_*` families —
  proxy, TLS trust, Git, interpreter and shell-behavior variables such as
  `HTTPS_PROXY`, `SSL_CERT_FILE`, `GIT_SSH_COMMAND`, `NODE_OPTIONS` and
  `HOSTALIASES` — are **not** refused here: runner secrets reach host-side
  scripts (`pre_script`, `post_script`, `validation_loop`) only as `env.runner`
  values, and the sandbox gate independently blocks them from `env.sandbox`
  exports; see [Migrating proxy and certificate
  settings](#migrating-proxy-and-certificate-settings)
  for where the proxy and TLS-trust settings go instead. Names are matched
  case-insensitively, so `path` or `github_token` is refused like `PATH` or
  `GITHUB_TOKEN`.
- **Host side only.** The object's names may be referenced only from `env.runner` values. A reference from `env.sandbox`, `runner_env`, a provider's `credentials` or `config`, a `host_files` `src`, the content of a `host_files` entry with `expand: true`, or a `validation_loop` field is a validation error.
- **Overlays.** An overlay that references one of the object's names may be guarded only by `runtime.forge` and `config`. An overlay that reads `event` or any other `runtime` field is refused, even when it does not match. This rule is interim until [ADR 0112](../ADRs/0112-overlays-may-set-any-harness-field.md)'s guarded-field check is implemented; until then an event-guarded overlay can still swap `pre_script`, `post_script` or `validation_loop`, and so choose which script receives a referenced value.
- **Shape.** The value must be a JSON object whose values are strings, with no duplicate keys and no `null` values. Each value must be at least as long as the redactor's minimum (currently 8 characters), so it can be redacted. Errors name the offending key, never its value.

`fullsend run` masks each value, and each line of a multi-line value, in the GitHub Actions log. It also registers the value, its lines and its JSON-escaped form for redaction from pre-script failure detail and validation feedback. Both match exact strings: a value a script transforms (base64, URL-encoded, a substring) is not hidden, and a line shorter than that minimum is masked but not redacted.

These rules cover names in the GitHub object only. GitLab is unchanged: each secret is its own masked CI/CD variable, `${NAME}` reads it directly, and no name is refused there (keeping fullsend's own credentials out of GitLab host-side scripts is tracked in [#8146](https://github.com/fullsend-ai/fullsend/issues/8146)). For setup, see [Bring Your Own Agent § Pass secrets to host-side scripts](../guides/user/bring-your-own-agent.md#pass-secrets-to-host-side-scripts-github).

**`env.sandbox`** — Variables exported into the sandbox environment. Reserved
names are dropped instead of exported, matched case-insensitively: the
runner-infrastructure names (`PATH`, `HOME`, `SHELL`, `BASH_ENV`, `ENV`,
`LD_PRELOAD`, `LD_LIBRARY_PATH`, `TRACEPARENT` and the `FULLSEND_*` names the
runner reserves), the credentials it mints or receives and the runner-only
inputs that select them, and the credential deny-list (proxy, TLS-trust, Git,
interpreter, loader and shell-behavior names such as `HTTPS_PROXY`,
`SSL_CERT_FILE`, `GIT_SSH_COMMAND`, `NODE_OPTIONS` and `IFS`). `fullsend run`
warns once when the harness loads, naming every dropped key, and once per key on
stderr as it writes the sandbox environment; `fullsend lock` prints the
load-time warning when it composes a harness, and `fullsend lint` reports it
without changing config, forge state or `lock.yaml`. The full list is in
[Reserved `env.sandbox` names](#reserved-envsandbox-names), where blocked proxy
and certificate settings go instead is in [Migrating proxy and certificate
settings](#migrating-proxy-and-certificate-settings), and the warnings are
described in [`fullsend run` § Reserved `env.sandbox`
keys](../cli/run.md#reserved-envsandbox-keys).

**`agent_input`** — A local directory, not a file. When a URL `base:` harness declares it, the inherited value is cleared rather than fetched; supply the directory in the child harness if needed. See [Harness field semantic types](../contributing/harness-fields.md#semantic-types-adr-0127).

**`host_files[].dest`** — An absolute path under `/sandbox/` or `/tmp/`. Paths
the runner writes or puts on `PATH` ahead of the image are refused when the
harness loads: `/sandbox/workspace/.env`, the runner and runtime binaries in
`/sandbox/workspace/bin` (`claude`, `codex`, `pi`, `opencode`, `fullsend`,
`fullsend-check-output`), and anything under `/sandbox/claude-config`,
`/sandbox/codex-config`, `/sandbox/pi-config`, `/sandbox/opencode-config`,
`/sandbox/workspace/.fullsend`, `/sandbox/workspace/.security`,
`/sandbox/.venv` or `/sandbox/go/bin`. A `dest` containing a `..` path
component is refused as well. These reservations apply regardless of the selected
runtime. The same rule applies to `host_files` under
`overlays:`, `forge:` and inherited from `base:`. On Claude and pi runs
`/sandbox/workspace/bin` is last on the agent's `PATH`, so a file there adds a
command but does not replace one the image provides. Codex restores the `PATH`
from before `.env`, so workspace-bin and `.env.d` additions are not on the
Codex agent PATH. OpenCode Bash tool calls append `/sandbox/workspace/bin` to a
fixed trusted system PATH but do not inherit `.env.d` PATH additions. See
[Adding executables](../guides/user/customizing-agents.md#adding-executables).

**`host_files[].allow_durable`** — Allows the entry to mount a credential that
this run did not issue and cannot revoke. Once such a credential is in the
sandbox, only the network policy constrains it (credential delivery tier 4 in
[ADR 0025](../ADRs/0025-provider-credential-delivery-for-sandboxed-agents.md)).

`fullsend run` classifies each source it will copy, on the host: before the
pre-script, again before the sandbox is created, and once more just before
the upload, so a file the pre-script writes is checked too. An `expand: true`
source is checked as it will be uploaded, after `${VAR}` expansion. The check
reads only regular files. These sources are durable:

- a Google `service_account` key;
- an `authorized_user` or `external_account_authorized_user` file;
- an `impersonated_service_account` file whose source is not an
  `external_account`;
- a file with a PEM private key header (`-----BEGIN ... PRIVATE KEY-----`).

Without `allow_durable: true`, a durable source stops the run (the triage
harness with a service account key; host path shortened):

```text
  ✗ Host file credential validation failed
Error: 1 durable credential host file(s) without allow_durable:
    host_files[1]: host file .../key.json (src ${GOOGLE_APPLICATION_CREDENTIALS}, dest /tmp/.gcp-credentials.json): service_account key, whose lifetime this run does not control; set allow_durable: true on the entry to mount it
```

With it, the run continues and prints one warning per mount:

```text
  ! host file .../key.json (dest /tmp/.gcp-credentials.json): service_account key (lifetime not controlled by this run)
```

An `external_account` file is short-lived, so it is mounted with no output.
A file that is not a recognized credential is mounted the same way.

To opt in a mount that a `base:` harness declares, copy the whole entry into
your own harness and add `allow_durable: true`. The copy replaces the base
entry, so keep every field the base sets, such as `optional: true`:

```yaml
host_files:
  - src: ${GOOGLE_APPLICATION_CREDENTIALS}
    dest: /tmp/.gcp-credentials.json
    optional: true
    allow_durable: true
```

<a id="durable-credentials-next-to-write-capable-providers"></a>
**Durable credentials next to write-capable providers** — The run prints a
warning just before the sandbox is created when a durable credential mount
sits next to a provider whose profile may permit a write method, or whose
profile could not be checked (the run did not import it, or could not read
it). A profile may permit a write method when an endpoint has an `access`
other than `read-only`, an allow rule for a method other than `GET`, `HEAD`
or `OPTIONS`, or neither an `access` preset nor any allow rule. Inference
profiles (`category: inference`, such as `vertex-ai` and `openai`) are left
out, since their writes are model calls. The warning does not fail the run,
and it does not replace `allow_durable: true`. Shown wrapped here; the run
prints it on one line:

```text
  ! host file dest /tmp/.gcp-credentials.json is a durable credential, and
    provider github (profile fullsend-github) permits write methods. Prefer a
    short-lived credential that does not need allow_durable or a provider
    whose profile is access: read-only (for example github-ro instead of
    github). A profile is a declaration: whether the gateway enforces it
    depends on the deployment, and this run does not check that.
```

To clear it:

- Mount a short-lived credential instead, for example a Workload Identity
  Federation `external_account` file.
- Or switch to a read-only provider, such as `github-ro`, if the agent does
  not need to write.
- For a profile that could not be checked, list it in `openshell.profiles`
  so the run can read it.

Each provider's resolved profile is printed earlier in the run; see
[provider profiles in run output](../cli/run.md#provider-profiles-in-run-output).

**`.env.d` host files** — A `host_files` entry with a `dest` in
`/sandbox/workspace/.env.d/` ending in `.env` is read before the runtime starts.
Claude, codex, pi and OpenCode launches, and the runner's own in-sandbox probes
(the pre-agent context scan, the GitHub preflight and the runtime bootstrap
reads), read these files, like `.env` itself, as data: only `[export
]NAME=value` assignments, `export NAME` and comments are taken (values may be
quoted and may use `$NAME`, `${NAME}` and a leading `~`), and any other line is
ignored with a warning that names the file and line number. Shell forms that
these launches ignore include `${NAME:-default}` and every other `${...}` form
beyond `${NAME}`, `export A=1 B=2` (put one assignment on each line), `FOO=x;
export FOO` (write `export FOO=x`), and a value containing a NUL byte. As in a
shell, only exported names reach the agent: a plain `NAME=value` without
`export` is kept only as a shell variable for later `$NAME` expansion. When an
`.env.d` file assigns a name without `export` and no later `export` line in any
of these files exports it (and it was not already in the launch environment),
the launch prints a warning on stderr that names the file, line and variable,
never its value: `<file> line <n>: NAME is set without export, so it is not
exported to the agent`. Write `export NAME=value` if the agent needs it; a
helper used only for expansion can ignore the warning. An
`.env.d` directory or an included file that exists but cannot be read fails the
launch. `.env` itself stays valid shell, and a shell that sources it (such as an
agent running `. /sandbox/workspace/.env`) runs these files too, so still treat
them like `pre_script`. `host_files` can also place configuration that tools
load, such as git config or shell rc files; that is trusted like `pre_script`
too. After the `.env.d` files are read, on Claude and pi runs the runner puts
its own `PATH` back in front; OpenCode runs restore the `PATH` from before
`.env`. `LD_PRELOAD`, `LD_LIBRARY_PATH`, `LD_AUDIT`, every `PYTHON*` variable,
`BASH_ENV`, `ENV`, `IFS` and the debug switches `GOOGLE_SDK_NODE_LOGGING`,
`NODE_DEBUG` and `BUN_CONFIG_VERBOSE_FETCH` (they print credentials or request headers to stderr) are never
taken from `.env` or `.env.d` on Claude, codex, pi or OpenCode runs. Claude runs also unset `LD_PRELOAD`,
`LD_LIBRARY_PATH`, `LD_AUDIT`, `PYTHONPATH`, `PYTHONHOME`, `PYTHONSTARTUP`,
`NODE_OPTIONS`, `NODE_PATH` and `BUN_OPTIONS`, plus the Claude Code variables
`CLAUDE_CODE_SAFE_MODE`, `CLAUDE_CODE_SIMPLE`, `CLAUDE_CODE_SHELL_PREFIX` and
`CLAUDE_CODE_SUBPROCESS_ENV_SCRUB`; codex runs unset the same loader names
except `BUN_OPTIONS`. Setting those there has no effect on the agent of those
runtimes.


**`policy`** — Path or pinned URL of the sandbox policy. Required at `fullsend run`; fullsend ships no default. A child that omits `policy:` still passes if it inherits one from `base:`. A local file that unmarshals to no fields (comments only) is rejected with the path named. Commit a copy of the fleet policy from [fullsend-ai/agents](https://github.com/fullsend-ai/agents), or set `policy:` to its URL with a `#sha256=` hash under `allowed_remote_resources`; `fullsend agent new` writes both the file and the field for a new agent.

**`timeout_minutes`** — Wall-clock budget for one agent iteration, default 30. The runner ends the iteration and sweeps the processes the agent left running in the sandbox (best effort) when it is spent, and a killed iteration ends the run with `agent timed out after <elapsed> without completing (timeout: <budget>)` unless its output validates anyway. Before every iteration the runner writes the budget as `FULLSEND_TIMEOUT_MINUTES`, the kill time as `FULLSEND_ITERATION_DEADLINE` (Unix seconds), and the current agent span as `TRACEPARENT` into the agent's environment — see [`fullsend run` § Budget and deadline](../cli/run.md#budget-and-deadline). Those names are reserved: an `env.sandbox` entry with any of them is dropped. The full reserved set, and the inventory of what the runner injects, is the generated [sandbox environment contract](../normative/sandbox-env/v1/README.md).

**`security.enabled`** — Enables sandbox security hooks. It defaults to `true`; `false` disables the hooks for runtimes that permit it. OpenCode requires `true` for every role because its native hook adapter enforces the shared security controls. See [OpenCode](../runtimes/opencode.md#troubleshooting) for migration guidance.

**`security.fail_mode`** — Determines what happens when a pre-run security scan finds issues or fails to complete. `closed` (default): the run aborts on scan failure or critical findings. `open`: the run continues with a warning. Omitting the `security` block is equivalent to `fail_mode: closed`.

**`input_source`** — Records who wrote the text the agent reads. `external`
means someone outside the repository's maintainers wrote it, such as the body
of an issue, a pull request or a comment. `maintainer` means a maintainer
wrote it. Any other value fails harness validation with
`input_source "<value>" is not valid (allowed: external, maintainer)`.
`fullsend run` resolves the value in this order:

1. The harness field, when set.
2. The `FULLSEND_INPUT_SOURCE` environment variable (`external` or
   `maintainer`), so a workflow can pass a value it knows. An empty variable
   counts as unset. Any other value fails the run before the pre-script
   and before the sandbox is created, even when the harness sets the field.
3. Otherwise `maintainer`, which keeps the behaviour of a run without the
   field.

When the value is `external`, `fullsend run` changes two defaults.
`maintainer` changes nothing.

- **Dry run by default.** When neither the host process environment nor
  `env.runner` sets `FULLSEND_DRY_RUN` to a non-empty value, `fullsend run`
  sets `FULLSEND_DRY_RUN=1` for the host-side scripts: the pre-script, the
  post-script and the validation script. An empty value counts as unset, so
  a blank workflow input cannot turn the default off. A non-empty value,
  such as an explicit `FULLSEND_DRY_RUN=0`, is left as is. A post-script
  generated by `fullsend agent new` treats `FULLSEND_DRY_RUN=1` as a dry run
  when its own `POST_<AGENT>_DRY_RUN` variable is unset or empty. When the
  per-agent variable is set and not empty, it wins, even when it is `0`. A hand-written
  post-script opts in by reading `FULLSEND_DRY_RUN` itself: when it is `1`,
  print what the script would write and write nothing.
- **Forge write needs `allow_forge_write: true`.** When the run attaches a
  provider that can write to the forge, the run fails before the pre-script
  and before the sandbox is created. These provider types can write:

  | Type | Read-only alternative named in the error |
  |------|------------------------------------------|
  | `fullsend-github` | `github-ro` (type `fullsend-github-ro`) |
  | `fullsend-gitlab-rw` | `gitlab-ro` (type `fullsend-gitlab-ro`) |
  | `fullsend-gitlab-forge` | none: remove the provider |

  ```
  Error: input_source is external (harness), but these providers can write to the forge:
      provider "github" (type fullsend-github): switch to github-ro (type fullsend-github-ro), or set allow_forge_write: true in the harness
  ```

  A declared provider with no definition (a bare name that resolves to no
  file under `providers/` and no shipped definition) also fails the run,
  because its type cannot be checked. Add a definition, or set
  `allow_forge_write: true`. Other provider types are unaffected.

The `allow_durable` check for `host_files` applies the same way whether
`input_source` is `external` or `maintainer`.

Every run prints one line before the pre-script that records the result:

```
input_source: external (harness); dry run default: on; forge write: github-ro; durable host files: none
```

The parenthesis says where the value came from: `harness`, `env` or
`default`. `dry run default` is `on` when the run set `FULLSEND_DRY_RUN=1`,
`off (FULLSEND_DRY_RUN is set)` when an external run found it already set,
and `off` otherwise. `forge write` lists the names of the attached
forge providers, read-only ones included, so you can see them all: the
three write types above plus `fullsend-github-ro`,
`fullsend-github-public-ro`, `fullsend-github-code`, `fullsend-gitlab-ro`
and `fullsend-gitlab-code`. Only the write types need
`allow_forge_write: true`. It shows `none` when no such provider is
attached. `durable host files` lists the `dest` of each `host_files` entry
whose source is a durable credential (see `host_files[].allow_durable`), or
`none`.

**Top level only.** An `input_source` key under `overlays:`/`forge:` is
silently ignored. A child harness that leaves it out inherits `external`
from its `base:`. A base that declares `maintainer` is not inherited, so a
child without the field still reads `FULLSEND_INPUT_SOURCE`.

**`entity_kinds`** — Maps the harness's entity slot names to a normalized
kind, `work_item` or `change_proposal`, as defined by
[entity-source configuration v1](../normative/entity-source-configuration/v1/README.md).
`source` and `target` are reserved slots; any other slot must name its kind.
After `base:` and `harness:` block composition, a missing `source` is
`work_item` and a missing `target` is the effective source kind. A harness
that declares no `entity_kinds` in any layer stays on the event-only path;
`entity_kinds: {}` is an explicit declaration of the default slots. Slot
names must match `^[a-z][a-z0-9_]*$`. **Top level only** (a key under
`overlays:`/`forge:` is silently ignored).

**`entity_filters`** — Maps slot names to provider kinds (`github`,
`gitlab`, `jira`) and the provider-native query that narrows that slot's
sources of that provider. Queries use the same language and kind validation
as `entity_sources` queries. The composed harness fails validation when a
filter names a slot that its effective `entity_kinds` lacks (including when
it declares no `entity_kinds`), an unknown provider, a provider that does not
support the slot's kind (such as `jira` on a `change_proposal` slot), or an
invalid query. An omitted provider adds no restriction; use an empty query
(`all` for GitLab) to clear an inherited one. `target` filters never default
from `source` filters. **Top level only** (a key under
`overlays:`/`forge:` is silently ignored).

**`allow_forge_write`** — Lets a run whose input source is `external` attach
a provider that can write to the forge (see the table above), or a declared
provider with no definition. Set it only when an agent that reads external
text must write back to the forge, for example to push a branch or open a
pull request, or when it needs a provider that has no definition. It has no effect when the
input source is `maintainer`. **Top level only** (a key under
`overlays:`/`forge:` is silently ignored), and not inherited from a
`base:`, so a base cannot grant it to a child: the harness that runs
declares it.

**`allow_runtime_fetch`** — When `true`, the agent can fetch remote resources (skills, plugins, profiles) at runtime rather than only at harness resolution time. Fetched URLs must still be covered by `allowed_remote_resources`. The subset check runs for URL-referencing harnesses (as before) and whenever the runtime fetch service can start (`allow_runtime_fetch: true`, URL-sourced skill or plugin directories, or a bare, deprecated `allowed_remote_resources` declaration): every `allowed_remote_resources` prefix must be covered by the config-level allowlist — `config.yaml`'s `allowed_remote_resources` plus the built-in default prefixes (the defaults are included when the list is omitted or non-empty; an explicit `allowed_remote_resources: []` stays deny-all and excludes them) — and `fullsend run`, `fullsend lint` and `fullsend lock` fail naming the uncovered entry; without a repository config (`config.yaml` or `config.base.yaml`) they fail closed rather than fall back to the built-in defaults.

**`skills`** — Skill directories to upload. Each entry is a source string (a
local path or a forge tree URL pinned with `#sha256=`), or a single-key map
of that source to per-file overrides. An override key is a file path
relative to the skill root in clean form: no leading `/`, no `..` or `.`
segment, no `//` or trailing `/`, no null bytes, and never a directory. Its value is `null` (remove the file), a local path
resolved from the `.fullsend` directory, or an `https://` URL with
`#sha256=` covered by `allowed_remote_resources`; a string replaces the file
when it exists and adds it otherwise. For each entry with overrides, the
runner copies the resolved skill to
`<output-dir>/<sandbox-name>/skills/<index>/<skill-name>` right after
harness resolution, then applies the overrides to the copy; the source is
never written. A symlink inside an overridden skill, or on the path to an
override file, fails the run. Every run, with or without overrides, writes a
persona manifest of the personas found in the staged skills (by the rules the
`pi` and `codex` runtimes use to discover them) to `<output-dir>/<sandbox-name>/personas.json` and
`/sandbox/workspace/.fullsend/personas.json`, and exports its path as
`FULLSEND_PERSONAS_FILE` to the pre-script, post-script, validation script
and sandbox. Under `base:` composition, a map-form entry whose name matches a
base skill but whose path has no `SKILL.md` in the `.fullsend` directory
keeps the base skill's source and applies only its overrides, so a child can
override files in an inherited skill without copying it. When you list a
skill directly and another skill also pulls it in through its
`dependencies:`, only one copy is staged, and the direct entry's overrides
apply to that copy whatever the list order. Two entries for the same skill
may set the same file to the same value; setting it to different values is
an error. See
[Configuring with Skills § Overriding single files in a skill](../guides/user/customizing-with-skills.md#overriding-single-files-in-a-skill).

**`plugins`** — Directories a runtime loads. Which runtime loads an entry follows from the directory, not from the key: a directory with `plugin.json` at its root or `.claude-plugin/plugin.json` is a Claude plugin and Claude Code loads it; anything else must be a directory pi's `-e` loader resolves an entry point in, and pi loads it as an extension ([ADR 0094](../ADRs/0094-pi-extensions-are-harness-resources.md)). Each runtime names and skips the entries in the other format, so one list works whichever runtime the org configures.

Sourcing is the `skills:` rule: a path in the harness repository, or a forge tree URL pinned with `#sha256=`. `npm:`/`git:`/`ssh:` sources are rejected — pi would fetch them from the network at startup, which the sandbox cannot do.

Each entry is a path string, or `{path, env, pi}`. `env` (exported before the runtime starts) and the `pi:` block apply only to an entry a runtime loads as code; on a Claude plugin they are a validation error, not a silent drop.

Validation rejects an entry that breaks any of these rules:

- **Format** — the directory is a Claude plugin (`plugin.json` at its root or `.claude-plugin/plugin.json`, checked first) or one pi would load. A directory that is neither is rejected: Claude Code would ignore it and pi would exit 1 or load nothing.
- **Names** — `a-z`, `A-Z`, `0-9`, `_`, `-`; no duplicate paths, and no duplicate basenames across entries (the second upload would replace the first in the sandbox).
- **Sources** — `npm:`/`git:`/`ssh:` sources and `..` segments are rejected; a URL entry must carry `#sha256=` and point at a forge `/tree/` directory.
- **Tree contents** — regular files and directories only (no symlinks or special files), with names free of newlines, carriage returns and backslashes; the injection scan reads every text file, and a symlink would carry its target into the sandbox unscanned.

A pi-format entry must also satisfy pi's own loader rule:

- **Entry point** — `index.js`/`index.ts`/`index.mjs`/`index.cjs`, or a `package.json` `main` pointing at an existing file, or a `package.json` `"pi": {"extensions": [...]}` list.
- **A `pi` object wins outright** — pi then loads only what `pi.extensions` names, never `index.*` or `main`, so `{"pi": {}}` or an unresolvable `pi.extensions` loads *nothing*, silently, with pi exiting 0.
- **No package layout** — an `extensions/`, `prompts/`, `skills/` or `themes/` entry (a plain file of that name counts) makes pi read the directory as a package and ignore `index.js`; use `pi.extensions` instead.
- **Containment** — a `pi.extensions` or `main` entry that is absolute or climbs out with `..` is rejected, in a nested `package.json` as well as the top one; pi resolves both with no containment check.
- **Glob entries** (`*`, `?`) are matched against the tree, so a pattern selecting nothing is rejected; `**` and brace patterns are accepted unevaluated, `[...]` is a literal file name to pi, and a leading `!` is a *disable* pattern — a `pi.extensions` made only of `!` entries is rejected.
- **`package.json`** — a UTF-8 byte-order mark is stripped before parsing, as pi strips it.
- **Reserved names** — not `fullsend-hooks`, `fullsend-agent`, `fullsend-edit-repair`, `anthropic-vertex` or `xai-vertex`, which the runner owns. An entry also must not register a tool named `edit`: pi rejects two extensions that register the same tool name, and the runner's own `fullsend-edit-repair` extension already registers `edit` whenever the agent has the edit tool.
- **`pi.args`** — flags the extension registered with `pi.registerFlag`, each `--flag` or `--flag=value` (pi has no single-dash options), never one of pi's own option names, with no value starting with `-` or `@`. One bare word may follow a `--flag` written without `=`; any other bare word is prompt text pi would prepend to the agent's prompt.
- **`env` keys** match `^[A-Z_][A-Z0-9_]*$` and may not name the interpreter environment (`PATH`, `HOME`, `TMPDIR`, `ENV`, `BASH_ENV`, `SHELL`, `IFS`, `CDPATH`, `PROMPT_COMMAND`, `LD_*`, `DYLD_*`, `PYTHON*`, `NODE_*`, `SSL_*`, `JITI_*`, `GIT_*`, `JAVA_TOOL_OPTIONS`, `RUBYOPT`, `PERL5OPT`), a credential- or proxy-shaped name (`*_API_KEY`, `*_TOKEN`, `*_SECRET*`, `*_PROXY`), a trust-store or resolver name (`HOSTALIASES`, `OPENSSL_CONF`, `SSLKEYLOGFILE`, `REQUESTS_CA_BUNDLE`, `CURL_CA_BUNDLE`, `GOPROXY`, `GOFLAGS`), or a runner/provider family (`PI_*`, `FULLSEND_*`, `TIRITH_*`, `GOOGLE_*`, `GCLOUD_*`, `CLOUDSDK_*`, `ANTHROPIC_*`, `XAI_*`, `OPENAI_*`, `AZURE_*`, `AWS_*`, `CLOUD_ML_REGION`).

`plugins` is a top-level field only: a `plugins:` key under `forge:` or `overlays:` is silently ignored. Walkthrough for the pi side: [Pi § Plugins (pi extensions)](../runtimes/pi.md#plugins-pi-extensions). Rationale and run-time mechanics: [Runtime Implementation § Pi extensions](../contributing/runtime-implementation.md#pi-extensions-adr-0094).

**`max_runtime_fetches`** — Caps the number of runtime fetches per run. Only meaningful when `allow_runtime_fetch` is `true`.

**`allow_ci_variable_credential`** — Set to `true` (default `false`) to print the GitLab CI/CD-variable credential line as info instead of a warning. Use it when a credential has no keyless replacement yet. Other forges ignore it. **Top level only**: a key under `overlays:`/`forge:` is silently ignored. **Not inherited** from `base:`, so a base harness cannot silence the warning for its children. For a stock agent, set it in a local child harness; see [Configuration with `base:` composition](../guides/user/customizing-agents.md#configuration-with-base-composition). For the message text and what counts, see [GitLab Role Credentials](../contributing/gitlab-role-credentials.md#provider-credentials-from-cicd-variables).

**`api_servers`** — Planned host-side HTTP servers outside the sandbox, exposed to it via port forwarding; server startup is not yet implemented. The intended design would keep API credentials on the trusted runner rather than inside the sandbox. A relative `script` resolves like the other host-side scripts: a local harness's entry resolves against the `.fullsend` configuration root, and a `base:` harness fetched via URL has its entry fetched from the base's source — under the same `allowed_remote_resources` and integrity rules as the other base paths — with the composed harness naming the cached copy. A harness fetched directly from a URL, with no `base:`, also has its `script` entry fetched from its own source under the same rules. `fullsend lock` records the script as a dependency and lock replay restores it.

## Reserved `env.sandbox` names

`env.sandbox` cannot modify runner infrastructure or security settings through
the reserved names below. The runner drops these names before writing the
sandbox environment, case-insensitively:

- **Runner infrastructure and process-loading safeguards:** `PATH`, `HOME`,
  `SHELL`, `BASH_ENV`, `ENV`, `LD_PRELOAD`, `LD_LIBRARY_PATH`, `TRACEPARENT`,
  and every `FULLSEND_*` variable the runner itself exports into the sandbox
  (its output and fetch plumbing, the repository path, role and slug, the
  iteration budget and deadline, the persona manifest path
  `FULLSEND_PERSONAS_FILE`, and its own `PATH` entry). The set grows
  with the runner; the warnings described below name any such key a harness
  sets.
- **Credentials it mints or receives:** `FULLSEND_GCP_OIDC_AUTH_FILE`,
  `FULLSEND_TRIGGER_TOKEN`, `FULLSEND_GITLAB_TRIGGER_ACCOUNT_TOKEN`,
  `FULLSEND_WEBHOOK_SECRET`, the trace-context signing key
  `FULLSEND_TRACE_SIGNING_KEY`, `FULLSEND_INFERENCE_GATEWAY_API_KEY`,
  `FULLSEND_OPENAI_API_KEY`, `OPENAI_API_KEY`, `GH_WORKFLOW_TOKEN`, the
  bot-role helper's loopback address and bearer token
  (`FULLSEND_BOT_ROLE_URL`, `FULLSEND_BOT_ROLE_TOKEN`, which go to host-side
  scripts, never the sandbox), the
  runner-secret bundle and its staging path (`FULLSEND_GITHUB_RUNNER_SECRETS`,
  `FULLSEND_GITHUB_RUNNER_SECRETS_FILE`), the GitLab CI ID token a Vault
  connection authenticates with (`FULLSEND_VAULT_ID_TOKEN`), and the GitHub Actions OpenID Connect
  (OIDC) request pair `ACTIONS_ID_TOKEN_REQUEST_URL` /
  `ACTIONS_ID_TOKEN_REQUEST_TOKEN`. The runner uses this pair to request a
  token proving the job's identity.
- **Non-secret, runner-only inputs that select those credentials:**
  `FULLSEND_GCP_OIDC_URL`, `FULLSEND_GCP_PROJECT_ID`,
  `FULLSEND_GCP_WIF_PROVIDER`, `FULLSEND_OPENAI_AUDIENCE`,
  `FULLSEND_OPENAI_IDENTITY_PROVIDER_ID`,
  `FULLSEND_OPENAI_SERVICE_ACCOUNT_ID`.
- **Security-sensitive names also refused in URL-sourced provider credential
  definitions:** proxy settings (`HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY`,
  `ALL_PROXY`), Transport Layer Security (TLS) trust settings that select
  certificates for verifying encrypted connections (`SSL_CERT_FILE`,
  `SSL_CERT_DIR`, `CURL_CA_BUNDLE`, `NODE_EXTRA_CA_CERTS`), git configuration
  (`GIT_SSH_COMMAND`, `GIT_CONFIG_GLOBAL`, `GIT_EXEC_PATH`, `GIT_ASKPASS`,
  `GIT_TEMPLATE_DIR`), interpreter injection (`NODE_OPTIONS`, `PYTHONPATH`,
  `PYTHONSTARTUP`, `JAVA_TOOL_OPTIONS`, `RUBYOPT`, `PERL5OPT`),
  dynamic-linker hooks (`LD_AUDIT`, `DYLD_INSERT_LIBRARIES`), shell behavior
  (`IFS`, `CDPATH`, `PROMPT_COMMAND`) and the resolver alias file
  (`HOSTALIASES`).

The list is by name, not by namespace: harness-supplied hook inputs such as
`FULLSEND_CANARY_TOKEN` and `FULLSEND_TOOL_ALLOWLIST` are still delivered
through `env.sandbox` — see
[Runtime Implementation](../contributing/runtime-implementation.md).
Matching is case-insensitive, so `https_proxy` is dropped exactly as
`HTTPS_PROXY` is.

This deny-list covers selected names, not every variable that can affect
network routing, certificate trust, Git or interpreter behavior. An unlisted
name is not necessarily safe.

`fullsend run` warns when the harness loads, naming all reserved keys it will
drop, and warns again on stderr for each key as it writes the sandbox
environment. To check the harness without starting an agent:

1. Run `fullsend lint`. It reports the same warning, and
   `fullsend lint --strict` exits non-zero on it. Lint leaves config, forge
   state and `lock.yaml` unchanged, but it may fetch dependencies and update
   `.fullsend-cache` and its audit log; pass `--offline` to restrict it to
   cached remote resources. Lint checks the declared YAML, so a key added by
   an overlay guarded on `event` is reported only by `fullsend run`.
2. Run `fullsend lock <agent-name>`. It reports the same lint warning when it
   loads and composes the harness. Locking may fetch dependencies and write the
   lock file. If the entry is already current, it skips composition and does
   not check the keys. `lock` composes without event context, so a key added
   by an overlay guarded on `event` is reported only by `fullsend run`.
3. Run `fullsend lock <agent-name> --update` (or
   `fullsend lock --all --update`) to check the composed harness when the entry
   is current. This forces dependency re-resolution and may change the lock
   file; it is not a diagnostics-only operation.

No key-specific warning on a cache hit means the keys were not checked, not
that they are allowed.

A key must start with an ASCII letter or underscore, followed only by ASCII
letters, digits or underscores. `fullsend run` skips invalid names and warns
on stderr; this separate identifier check is not reported by `fullsend lock`.
Dropping a key removes that one `env.sandbox` export; it does not unset a value
that reaches the sandbox another way, as `host_files` `.env.d` does.

This gate covers `env.sandbox` only. `host_files` `.env.d` files are read
before the runtime starts: every launch and the runner's in-sandbox probes
read them as data and take only assignment lines, and never take the
dynamic-loader, interpreter and shell-startup variables that the `.env.d` host
files entry in [Field details](#field-details) lists. `.env` itself is still
valid shell that an agent may source, so keep treating these files like
`pre_script`. Either way, `.env.d` is not a general migration path for blocked
proxy or certificate settings; that entry has the per-runtime rules.

## Migrating proxy and certificate settings

Coordinate these changes with the operator of your OpenShell gateway:

- **Corporate proxies:** use the operator-managed outbound-network settings
  for the OpenShell version and compute driver you deploy; fullsend records
  the version it pins in
  [`.github/scripts/openshell-version.sh`](https://github.com/fullsend-ai/fullsend/blob/main/.github/scripts/openshell-version.sh)
  at your release tag.
  The [OpenShell gateway configuration reference](https://github.com/NVIDIA/OpenShell/blob/v0.1.4/docs/how-it-works/gateways/configuration.mdx)
  for that version describes proxy chaining for policy-approved TLS
  connections using the HTTP CONNECT method to establish a tunnel. Plain-HTTP
  destination traffic remains direct. These are not fullsend harness fields or
  a general replacement for every `HTTP_PROXY` or `ALL_PROXY` use. Do not
  reintroduce application proxy exports through `.env.d` as a workaround.
  **GitHub Action limitation:** fullsend's own GitHub Action writes
  `gateway.toml` with a fixed template and has no input for upstream proxy or
  CA settings. Self-hosted Actions runners behind a corporate proxy that relied
  on `HTTPS_PROXY` in `env.sandbox` have no configuration step available yet.
  This is tracked as a follow-up for an Action proxy input
  ([#8505](https://github.com/fullsend-ai/fullsend/issues/8505)).
- **Additional certificate authorities (CAs):** preserve the active sandbox's
  OpenShell CA certificate and other required roots in application trust.
  OpenShell's supervisor also verifies upstream TLS separately. Follow the
  selected driver's certificate-provisioning instructions in that reference,
  which documents `proxy_ca_bundle` for a corporate proxy. It requires
  `https_proxy`, and on Kubernetes it is a path in the gateway Pod mounted
  from a ConfigMap, not a host path. Do not assume that replacing a
  generated bundle with a custom-only file, or changing only the agent
  image's trust store, configures both trust paths. Have the gateway operator
  validate the required application and supervisor connections before
  deployment. The linked tag is what the pinned gateway supports; a setting
  documented only at a later OpenShell tag is not available until fullsend
  bumps the pin. If the linked tag does not document `additional_ca_bundle`
  (added in OpenShell 0.1.5, for Podman gateways), a private CA used without
  a corporate proxy has no gateway-level replacement for `SSL_CERT_FILE` or
  `NODE_EXTRA_CA_CERTS` at that version.
- **Git settings:** place git configuration with `host_files` (a git config
  file or shell rc file the tools load) or use the tool's own configuration,
  instead of `GIT_SSH_COMMAND`, `GIT_CONFIG_GLOBAL`, `GIT_ASKPASS` and the
  other blocked `GIT_*` names. `host_files` content is trusted like
  `pre_script`. Git and TLS equivalents the list does not yet cover, such as
  `GIT_SSH`, `GIT_CONFIG_*` and `REQUESTS_CA_BUNDLE`, are tracked in
  [#8503](https://github.com/fullsend-ai/fullsend/issues/8503).
- **Interpreter, loader and shell names:** `NODE_OPTIONS`, `PYTHONPATH`,
  `JAVA_TOOL_OPTIONS`, `LD_AUDIT`, `IFS` and the other blocked names of this
  class have no supported replacement route into the sandbox. They are
  blocked because they change how code is loaded or run. Which of them
  `host_files` `.env.d` still delivers differs by runtime; the `.env.d` host
  files entry in [Field details](#field-details) lists what each runtime drops
  or unsets. Whatever it delivers, it does so only because that file is
  trusted like `pre_script`, so it is not a sanctioned way to restore them.

## Deprecated fields

> **Deprecated:** `forge` is deprecated. Use `overlays` with CEL `when`
> expressions instead (see [ADR 0088](../ADRs/0088-cel-guarded-overlays.md)).
> The `forge` field still works but emits a deprecation warning at lint time.
> Migration: each forge key becomes an overlay entry -- e.g. `forge: github:`
> becomes `overlays: - when: 'runtime.forge == "github"'`. Note the conditioning
> axis: `runtime.forge` reflects the effective forge platform (from `--forge`
> flag, `config.forge`, or CI env vars), while `event.source.system` identifies
> the event origin. These diverge for cross-system events (e.g. a JIRA issue
> triggering work on GitHub). `forge` and `overlays` cannot coexist in the
> same harness.

> **Deprecated:** `runner_env` is deprecated. Use `env.runner`
> instead. The `runner_env` field still works but emits a deprecation warning
> at runtime. Migration: move `runner_env:` entries under `env: runner:` and
> delete the `runner_env:` block.

## Overlay `config` fields

Overlay `when` expressions can read `event`, `runtime` and `config`.
`config` holds non-sensitive fields of the repository's effective
`config.yaml`: `forge`, `runtime`, `roles`, `version`, `kill_switch`,
`agents` (`name`, `source`, `enabled`, `runtime`, `model`, `effort`),
`allowed_remote_resources`, `status_notifications` and the fields below.
`mint_url` and `inference` are never included.

- **`config.connections.<name>`** — Each effective connection, with only
  `kind` (`github`, `gitlab`, `jira`, `forgejo` or `vault`) and `origin`
  (`explicit`, or `translated` when the connection is normalized in memory
  from a legacy `tracker` block). Endpoints, credentials and secret
  references are not included.
- **`config.entity_sources.<name>`** — Each effective entity source, with
  only `connection`, `projects` (Jira), `repositories` (forge sources that
  declare them), `discovery` and `origin`. Queries and endpoints are not
  included. The native source that defaults from the clone is not listed.
- **`config.tracker.<provider>`** — The raw legacy `tracker` block, with the
  provider key and any `allowed_targets`. It exists only while the
  configuration declares `tracker`. It is not built from `connections`, so
  after `tracker` is migrated it is absent.

`config.connections` and `config.entity_sources` hold the same entries
whether the configuration declares them directly or through a legacy
`tracker` block. For an overlay that applies only while handling a Jira
event, such as one that adds Jira credentials, providers or scripts,
condition on the event instead of on how Jira is configured:

```yaml
overlays:
  # Before: true only while config.yaml uses the legacy tracker block.
  # - when: 'has(config.tracker) && has(config.tracker.jira)'
  - when: 'has(event.source) && event.source.system == "jira"'
    pre_script: scripts/pre-jira.sh
```

To check whether Jira is configured at all, use
`has(config.connections) && has(config.connections.jira)`, which matches both
forms. Fullsend does not rewrite custom harnesses. An overlay that still
checks `config.tracker` stops matching once the repository's `tracker` block
is migrated to `connections` and `entity_sources`, so update it before you
migrate. The harnesses Fullsend ships do not read `config.tracker`.

## Field merge rules (for `base` and `overlays`)

Overlays use merge-all-matching: every overlay whose `when` evaluates to true
is applied in declaration order, with later matches taking precedence over
earlier ones for scalar fields. Cross-concern scenarios (e.g. JIRA-specific
scripts *and* GitHub-specific runner env) can use separate overlay entries.
More-specific entries go last so they override broader defaults.

| Field type | Behavior |
|-----------|----------|
| Scalars (`model`, `pre_script`, `policy`, `image`, etc.) | Child wins if non-empty |
| `readonly_repo` | Child wins if set, including `false`; inherited when absent. Top-level only — a `readonly_repo` key under `overlays:`/`forge:` is silently ignored |
| `schema_version` | NOT inherited — the merged harness keeps the child's own declaration (absent stays absent, version `1`). Every composed `base:` layer must share one effective version, or the load fails naming both versions and the layer. Top-level only — a `schema_version` key under `overlays:`/`forge:` is silently ignored |
| `preflight_check` | Child wins if non-blank; an absent, empty, or whitespace-only child inherits the base value — never appended or combined. Top level only — not a `ForgeConfig` field, so this merge applies only to `base:` composition; an `overlays:`/`forge:` entry is silently ignored |
| `skills` | Merged with deduplication by skill identity (declared `SKILL.md` name when on disk, otherwise basename). Child overrides a matching base entry; sibling nested dirs that share a leaf name are kept; two entries with one identity in a single list are both kept and fail at bootstrap; when a child entry replaces a base entry, their per-file override maps merge (child keys win); a map-form child entry whose path has no `SKILL.md` keeps the base entry's source (and, with no other match, the one pinned-URL base entry of its name; two or more such entries are an error that asks for the full base URL as the map key) |
| `providers`, `openshell.profiles` | Concatenated (base + child); also applies per matched overlay |
| `plugins`, `api_servers` | Concatenated (base + child); each entry keeps its own `env`/`pi` |
| `host_files` | Concatenated; child overrides by `dest` |
| `env`, `runner_env` (deprecated) | Merged; child keys win |
| `privilege_levels` | Merged; child keys win. Omitted entirely defaults every stage to `write`. Top-level only — this merge applies only to `base:` composition; an `overlays:`/`forge:` entry is silently ignored |
| `validation_loop` | Field-level merge; child/overlay non-zero values win, omitted fields inherit |
| `security` | Child replaces entirely |
| `input_source` | Child wins if set; inherited when absent only if the base sets `external`. Top-level only — an `input_source` key under `overlays:`/`forge:` is silently ignored |
| `entity_kinds` | Merged by slot name; child slots win. Defaults apply after composition, so an inherited explicit `target` stays explicit. A declaration in any layer, including `{}`, is inherited. Top-level only — a key under `overlays:`/`forge:` is silently ignored |
| `entity_filters` | Merged by slot and provider; a child query, including an empty one, replaces that slot/provider's query. Top-level only — a key under `overlays:`/`forge:` is silently ignored |
| `allow_forge_write` | NOT inherited (the child must declare its own). Top-level only — a key under `overlays:`/`forge:` is silently ignored |
| `allow_ci_variable_credential` | NOT inherited (child must declare its own). Top-level only — a key under `overlays:`/`forge:` is silently ignored |
| `allowed_remote_resources`, `allow_runtime_fetch`, `max_runtime_fetches` | NOT inherited (child must declare its own); however, the config-level `allowed_remote_resources` from repository-local configuration acts as a fallback for URL resolution and as the ceiling every harness-level `allowed_remote_resources` is validated against (see `allow_runtime_fetch` above) |

## Referencing resources: local vs. remote

**Local paths** resolve relative to the harness file's base directory:
```yaml
agent: agents/triage.md              # → {base}/agents/triage.md
```

**Remote URLs** require a `#sha256=...` integrity hash:
```yaml
agent: https://raw.githubusercontent.com/org/repo/<sha>/agents/lint.md#sha256=abc...
```

**Scripts are local-only** — `pre_script`, `post_script`, `validation_loop.script`, and `api_servers[].script` must be local paths (they run on the trusted runner). Exception: scripts declared in a harness fetched via URL are allowed — the loader fetches them from the harness's source under the same allowlist and integrity rules, and the loaded harness names the cached copy.

**`preflight_check` (top level) and `validation_loop.preflight_check` are commands, not script resources** — The runner validates `${VAR}` references against the preflight allowlist environment (host `PATH`/`HOME`/`TMPDIR`, runner-forced `FULLSEND_DIR`/`PYTHONDONTWRITEBYTECODE`, and `env.runner` declarations), expands them, and passes the result to `sh -c` on the host; it does not fetch or stage a file named by the command. A reference outside that environment — including any credential name, whether inherited from the process environment or declared under `env.runner` — fails the run before the command executes. Do not interpolate untrusted values, even within shell quotes: on failure or timeout the diagnostics embed the command and output with declared secret values redacted.

## See also

- [Bring Your Own Agent](../guides/user/bring-your-own-agent.md) — end-to-end guide for building and registering agents
- [Configuring agent behavior](../guides/user/customizing-agents.md) — harness configurations and `base:` composition
- [CEL Triggers Reference](../guides/user/cel-triggers-reference.md) — dispatch flow and trigger patterns
