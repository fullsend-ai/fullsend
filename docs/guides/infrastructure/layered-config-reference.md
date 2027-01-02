# Layered Configuration Reference

This guide documents how fullsend resolves per-repo configuration fields
through the layered config system.

For initial setup instructions, see
[Configuring GitHub](../getting-started/configuring-github.md) or
[Configuring GitLab](../getting-started/configuring-gitlab.md). For advanced
installation variants, see [Advanced Setup](advanced-setup.md).

## Overview

Per-repo configuration is stored in two files inside the target repository's
`.fullsend/` directory:

| File | Role | Writable? |
|------|------|-----------|
| `config.yaml` | **Overlay** — repo-specific customization | Yes |
| `config.base.yaml` | **Base** — vendor preset or shared baseline | Read-through only |

When an accessor reads a config field, it checks the overlay first, then
the base layer, then compiled-in **code defaults**. Only the overlay
(`config.yaml`) is writable — the base layer and code defaults are
read-through layers that the overlay inherits from.

```
config.yaml (overlay)
    ↓ fallthrough when unset
config.base.yaml (base)
    ↓ fallthrough when unset
code defaults (compiled into fullsend)
```

Existing installations without `config.base.yaml` are unaffected — the
overlay falls through directly to code defaults.

`fullsend github setup --config` commits the preset as `config.base.yaml`
and writes only explicitly passed persistent setup flags into
`config.yaml`. Required values such as `inference.project` may come from
the preset alone; CLI flags override the same keys without rewriting the
preset file. Passing a persistent flag whose normalized value already
matches the inherited base or compiled default still writes the overlay
key and warns that the value is now pinned locally — it will not pick up
later changes from that lower layer. Delete the key from `config.yaml`
to inherit again. Omitted flags and per-run flags do not pin.

`fullsend repos install` uses the same preset implementation. Declare a
default source in `defaults.config_base.source` (optional
`defaults.config_base.sha256`) or override it per repository with
`config_base`. The `none` sentinel disables inheritance. Convergence writes the fetched bytes to
`config.base.yaml`; this preset-application step never edits the overlay
itself (see below for managed-configuration convergence, which does rewrite the
overlay on drift). With no resolved preset (none declared, or `none`), the
desired state is no `config.base.yaml`: an existing file, including a
zero-byte one, is drift, and `repos install` and convergence stop that
repository before any write until you declare a `config_base` source or
remove the file. With a declared preset, an existing base must be a valid
per-repo layer and is compared byte-for-byte; before it is replaced, the
current effective configuration (overlay over installed base) is compared
with the proposed one (proposed overlay over the declared preset), and an
implicit security relaxation is rejected — a preset source change alone is
not an explicit declaration. `repos status` checks both layers for every
manifest repository, including before first install. See
[Repo Management — Configuration presets](../getting-started/repo-management.md#configuration-presets).

Fleet manifests may also declare managed configuration via
`defaults.config`, `github.config`, `gitlab.config`, and per-repository
`config`, resolved in that order above `config_base` and code defaults; a forge
section's `config` applies only to that forge's repositories.
Those blocks are not `config_base` presets: `config` is a sparse overlay
written to `.fullsend/config.yaml`, while `config_base` copies a preset
byte-for-byte to `.fullsend/config.base.yaml`. Managed blocks use this
same schema (every field, including `runtime` and
`allowed_remote_resources`, except `trace_context`, which only a concrete
repository entry accepts) and the per-field merge rules below. The former
sibling `runtime` / `allowed_remote_resources` keys under `defaults` and
repository entries are rejected. Managed configuration is
not an opt-in: every repository selected from the manifest has a managed
`config.yaml`, with or without a `config` key. Every managed file carries an
ownership marker; a pre-existing `config.yaml` that lacks the marker requires
adoption — `repos status` reports "managed configuration (adoption
required)" with the proposed `repos.yaml` entry, the file difference and the
effective layered-configuration change instead of ordinary drift, and
install/convergence skip that repository before any write (including for a fresh install),
leave that file untouched until it is adopted, and converge the other repositories. Once a file carries
the marker, `repos install` writes the canonical sparse configuration,
`repos status` reports whole-file managed-configuration drift, and
convergence rewrites a drifted file unless the candidate would become less
restrictive than the current effective configuration without an explicit
manifest declaration. That comparison uses the overlay → base →
code-defaults accessor chain, including omitted-key fallthrough, and layers
the proposed overlay on the proposed (declared) preset rather than the
installed base; an absent base is an empty layer, so adding a preset is
compared too. A pristine first install (no installation, no overlay and no
base) has nothing to compare against and inherits the preset. See
[fullsend repos — Managed configuration](../../cli/repos.md#managed-configuration).

### Marshal behavior

`Marshal` (and any serialization path) emits only values explicitly set on
the local layer. Values resolved through a parent layer are never written
back. This means:

- Round-tripping a config through parse → marshal preserves only locally-set
  fields. For slice fields (`roles`, `allowed_remote_resources`), the
  nil-vs-empty distinction is also preserved: an explicitly empty list
  (e.g., `roles: []`) survives the roundtrip and does **not** collapse
  to nil, which would cause unwanted fallthrough to parent defaults.
- Upgrading a base layer (e.g., refreshing `config.base.yaml` from a new
  preset) does not require editing `config.yaml` — the overlay inherits new
  defaults automatically for any field it does not override.

## Unset detection

Each field type uses a zero-value convention to distinguish "unset (fall
through to parent)" from "explicitly set":

| Go type | Unset (falls through) | Set (uses local value) |
|---------|----------------------|------------------------|
| `string` | `""` (empty string) | Any non-empty string |
| `[]T` (slice) | `nil` (key omitted from YAML) | Non-nil, including `[]` (empty slice) |
| `*T` (pointer) | `nil` | Non-nil (including pointer to zero value) |

This distinction matters most for slice and pointer fields, where the
difference between "not specified" and "explicitly empty" drives different
merge behavior.

## Per-field merge rules

The table below documents how each per-repo config field resolves through
the overlay → base → code defaults chain.

| Field | Type | Merge rule | Code default |
|-------|------|------------|--------------|
| `version` | `string` | Scalar override | `"1"` |
| `runtime` | `string` | Scalar override | `"claude"` |
| `kill_switch` | `*bool` | Scalar override | `false` (inactive) |
| `roles` | `[]string` | Replace if set | `PerRepoDefaultRoles()` |
| `agents` | `[]AgentEntry` | Keyed merge by `DerivedName()` | `nil` (none) |
| `allowed_remote_resources` | `[]string` | Union with deny-all | `DefaultAllowedRemoteResources()` |
| `forge` | `string` | Scalar override | `""` (GitHub) |
| `mint_url` | `string` | Scalar override | `DefaultPerRepoMintURL` (hosted public mint) |
| `inference.provider` | `string` (nested) | Scalar override | `"vertex"` |
| `inference.project` | `string` (nested) | Scalar override | `""` (empty) |
| `inference.region` | `string` (nested) | Scalar override | `"global"` |
| `inference.wif_provider` | `string` (nested) | Scalar override | `""` (empty) |
| `inference.wif_audience` | `string` (nested) | Scalar override | `""` (empty; GitLab agent job keeps `aud: "fullsend"`) |
| `inference.service_account` | `string` (nested) | Scalar override | `""` (empty; no impersonation) |
| `inference.openai.audience` | `string` (nested) | Scalar override | `""` (empty) |
| `inference.openai.identity_provider_id` | `string` (nested) | Scalar override | `""` (empty) |
| `inference.openai.service_account_id` | `string` (nested) | Scalar override | `""` (empty) |
| `inference.gateway.url` | `string` (nested) | Scalar override | `""` (empty) |
| `inference.gateway.audience` | `string` (nested) | Scalar override | `""` (empty) |
| `inference.gateway.auth` | `string` (nested) | Scalar override | `""` (empty; means `oidc`) |
| `inference.gateway.messages_auth_header` | `string` (nested) | Scalar override | `""` (empty; means `authorization`) |
| `inference.gateway.models` / `inference.gateway.models_file` | `map` / `string` (nested) | Model list replaced as one unit | `nil` (none) |
| `models.aliases` | `map[string]string` (nested) | Per-key merge | `nil` (fleet defaults) |
| `connections` | `map[string]SecretConnection` | Per-name merge; a layer replaces a whole entry ([details](../../reference/config-reference.md#connections)) | `nil` (none) |
| `secrets` | `map[string]SecretSource` | Per-name merge; a layer replaces a whole entry, including `vault_secrets` ([details](../../reference/config-reference.md#connections)) | `nil` (native sources) |
| `entity_sources` | `map[string]EntitySource` | Per-name merge; a layer replaces a whole entry | `nil` (none) |
| `artifacts.content` | `string` (nested) | Scalar override | `"all"` |
| `artifacts.by_source` | `map[string]string` (nested) | Per-key merge | `nil` (no per-source levels) |
| `progress.verbosity` | `string` (nested) | Scalar override | `"full"` |
| `progress.by_source` | `map[string]string` (nested) | Per-key merge | `nil` (no per-source levels) |
| `role_attestation.signing` | `*bool` (nested) | Scalar override | `true` |
| `role_attestation.trusted_workflow_repositories` | `[]string` (nested) | Replace list if set (`[]` clears it) | empty (only `fullsend-ai/fullsend`) |
| `role_attestation.allowed_workflow_files` | list or `"*"` (nested) | Replace if set | `reusable-dispatch.yml`, `reusable-prioritize.yml` |
| `role_attestation.sigstore` | `*SigstoreInstanceConfig` (nested) | Replace whole mapping if set (`{}` resets to the public instance) | `nil` (public Sigstore instance) |
| `tracker` | `*TrackingConfig` | Replace whole object if set | `nil` |
| `status_notifications` | `*StatusNotificationConfig` | Replace whole object if set | `nil` |
| `authorization` | `[]AuthorizationProvider` | Overlay only (not layered) | `nil` |
| `trace_context` | `*TraceContextConfig` | Overlay only (not layered) | `nil` |

`authorization` is overlay-only: setting it in `config.base.yaml` has no
effect, so each repo must opt in explicitly.

`trace_context` is overlay-only too: `config.base.yaml` never supplies it. The
repository's concrete `repos.yaml` entry is the only managed layer that may
declare it, and install renders the whole block into the managed overlay. See
[Config Reference — `trace_context`](../../reference/config-reference.md#trace_context).

### Per-agent `runtime`, `model`, `effort`, `subagents`, `trigger`, `trigger_modes`, `harness`, `entities` on `agents:` entries

An `agents:` entry may set `runtime`, `model`, `effort`, `subagents`,
`trigger`, a `trigger_modes:` block, a `harness:` block and `entities:` bindings
for that agent. The `ref` field records the branch or tag that was resolved
when the agent was adopted via `agent add` or last given to `agent update`.
`agent update` re-resolves against this ref instead of the default branch
when it is present (empty for SHA-pinned or legacy entries).

An enabled entry without `source:` is an *override-only* entry that tunes a
built-in agent by name (or, in an overlay, a custom agent registered in the
base layer). The keyed merge by `DerivedName()` combines the per-agent
settings across layers. For `runtime`, `model`, `effort` and `trigger` (a string)
the overlay's non-empty value wins and an empty or omitted value inherits the
parent's. `subagents` uses
per-key merge: overlay entries override or tombstone (`~`) individual
persona keys while unstated keys inherit from the parent. There is no way to
unset a parent's scalar value from the overlay short of restating the entry.

The `trigger_modes:` block (`AgentEntry.TriggerModes`,
[ADR 0110](../../ADRs/0110-per-agent-trigger-modes.md)) has three optional
booleans: `manual`, `human` and `bot`. Each boolean inherits on its own. An
overlay that sets `bot: false` replaces only the parent's `bot` value, and it
keeps the parent's `manual` and `human` values. An omitted or `null` switch
inherits the parent's value and defaults to on if no layer sets it. An empty
block or one containing only `null` values leaves GitHub routing unchanged.
Both the repository file and
the `repos.yaml` managed `config:` block reject unknown keys such as `humans`
and repeated keys, even if one value is null. A valid `trigger_modes:` block
needs configuration schema 5 or later only when it sets at least one switch
to `true` or `false`. See
[Turning routes on or off](../user/customizing-agents.md#turning-routes-on-or-off)
for what each switch does.

The `harness:` block does not merge field by field like the other settings.
Each layer's block stays a layer of the harness chain. The chain is the
agent's harness, then the `config.base.yaml` block, then the `config.yaml`
block, composed by the `base:` rules. The overlay can replace a base value
but not remove it. An overlay entry with no block, an empty one
(`harness: {}`) or a null one keeps the base block
([ADR 0162](../../ADRs/0162-agent-entries-may-carry-harness-overrides.md);
see the [`harness` field](../../reference/config-reference.md#agents)).
`repos.yaml` managed blocks render into one `config.yaml`, so only one of the
`defaults`, forge and repository `config` layers may set an agent's block.

```yaml
# config.base.yaml (preset)
agents:
  - source: harness/lint.yaml   # name derived from the file: lint
    model: opus
# config.yaml (overlay)
agents:
  - name: lint          # merges onto the base entry: source kept, effort added
    effort: medium
  - name: code          # built-in agent tuned by name
    runtime: claude
```

Precedence at run time: flag > env var > the agent's entry > repo-wide
`runtime:` / harness default.

An entry's `entities:` field (`AgentEntry.Entities`, an `EntityBindings` map
from slot name to a list of entity source names) composes by slot name. An
overlay that lists a slot replaces that slot's inherited list, including with
an explicitly empty list. Slots the overlay does not list inherit from the
parent, and an overlay entry with no `entities:` keeps the parent's bindings.
The names refer to `native`, a reserved provider name, or an effective
`entity_sources` entry.

### Scalar override fields

**`version`**, **`runtime`**, and **`kill_switch`** use simple scalar
override semantics: if the overlay sets the field, that value is used. If
unset, the accessor falls through to the base layer, then to code defaults.

- **`version`**: Schema version string. Unset (`""`) falls through to parent.
  Code default is `"1"`.
- **`runtime`**: Agent runtime identifier. Unset (`""`) falls through to
  parent. Code default is `"claude"`. Valid values: `claude`, `pi`, `codex`,
  `opencode`, `dummy`, `dummy-playback`.
- **`kill_switch`**: Pointer to bool (`*bool`). Using a pointer allows
  distinguishing between three states:
  - `nil` (key omitted) — unset, falls through to parent.
  - `*false` (explicit `kill_switch: false`) — locally set to inactive.
    Does **not** fall through.
  - `*true` (explicit `kill_switch: true`) — locally set to active.

### `mint_url` and `inference` — scalar override

**`mint_url`** stores the token mint URL. It is a flat string field on
`perRepoConfig` and follows the same scalar override semantics as `runtime`:
unset (`""`) falls through to parent, then to code default
`DefaultPerRepoMintURL` (the hosted public mint).

**`inference`** groups inference backend settings under a single YAML key
(`inference:`) using the `PerRepoInferenceConfig` struct. Each subfield
(`provider`, `project`, `region`, `wif_provider`, `wif_audience`,
`service_account`, and the three under `openai`) resolves independently
through scalar override semantics:

- **`inference.provider`**: Inference provider identifier (e.g. `"vertex"`).
  Unset (`""`) falls through to parent, then to code default `"vertex"`.
- **`inference.project`**: GCP project ID for inference. Unset (`""`) falls
  through to parent (no code default — must be provided by the installer).
- **`inference.region`**: GCP region for inference. Unset (`""`) falls
  through to parent, then to code default `"global"`.
- **`inference.wif_provider`**: Full WIF provider resource name. Unset (`""`)
  falls through to parent (no code default — must be provided by the installer).
- **`inference.wif_audience`** and **`inference.service_account`**: GitLab
  `vertex-wif` options for an existing WIF provider, read by
  `fullsend repos install`: the agent job's ID token audience and the service
  account it impersonates. Unset (`""`) falls through to parent; with no
  value the agent job keeps `aud: "fullsend"` and direct federation.
- **`inference.openai.{audience,identity_provider_id,service_account_id}`**:
  the OpenAI Workload Identity identifiers for GPT on pi or codex, written
  by `fullsend github setup --openai-*`; they can also come from configuration
  presets or managed config, and `fullsend repos install` validates them for
  `openai-wif` repos. Each resolves independently through
  the layers; a run needs all three from one source. The `FULLSEND_OPENAI_*`
  runner variables, when any is set, replace the resolved block entirely.
- **`inference.gateway.{url,audience,auth,messages_auth_header}`**: the inference gateway
  credential route, written by `fullsend github setup
  --inference-gateway-*`. `auth` selects the credential mode, `oidc` (the
  default) or `api-key`. In the `oidc` mode the runner owns the
  route when the resolved block is complete and the run has a forge OIDC
  endpoint. In the `api-key` mode it owns the route on every run, local
  runs included (see the
  [config reference](../../reference/config-reference.md)).
  Each resolves independently through the layers, so an org preset can carry
  `url` and `audience` while each repository opts in its own models or its
  own `auth`. The resolved block needs `url`, plus `audience` in the `oidc`
  mode. `messages_auth_header` selects the header the credential travels in
  on Messages-dialect requests: `authorization` (the default when empty) or
  `x-api-key`. The resolved block accepts `x-api-key` only with
  `auth: api-key`, and the two fields can come from different layers, so the
  check runs on the resolved block: an org preset that sets `x-api-key` while a
  repository resolves to the `oidc` mode is a config error. There is no
  runner-variable override.
- **`inference.gateway.models` / `inference.gateway.models_file`**: the
  gateway model list. The two forms are one unit: a layer that sets either
  replaces the inherited list, so the forms never combine across layers.

The `inference` pointer itself (`*PerRepoInferenceConfig`) uses nil to mean
"no local inference settings" — if the entire `inference:` key is omitted
from YAML, all subfields fall through to the parent layer. If the key
is present, each subfield is checked independently.

Example:

```yaml
# config.base.yaml (base layer)
mint_url: https://mint.example.com
inference:
  provider: vertex
  project: base-project
  region: us-central1
  wif_provider: projects/123/locations/global/workloadIdentityPools/pool/providers/base

# config.yaml (overlay) — override project only
inference:
  project: my-project
# Effective:
#   mint_url: https://mint.example.com (from base)
#   inference.provider: vertex (from base)
#   inference.project: my-project (from overlay)
#   inference.region: us-central1 (from base)
#   inference.wif_provider: ...base... (from base)
```

`fullsend repos install` resolves `mint_url`, `inference.project`,
`inference.region`, and `inference.wif_provider` the same way from the
managed configuration layered over the declared preset (the layers it
commits), and uses the declared values for the installed
`FULLSEND_MINT_URL` and `FULLSEND_GCP_REGION` variables and the
`FULLSEND_GCP_PROJECT_ID` / `FULLSEND_GCP_WIF_PROVIDER` secrets, so the
committed configuration and the repository variables agree. Install, dry
run and `repos status` use the same values. The code-default `global`
region is not treated as declared: without a declared `inference.region`,
install keeps an existing `FULLSEND_GCP_REGION`. See
[Effective infrastructure values](../../cli/repos.md#effective-infrastructure-values).

### `models.aliases` — per-key merge

`models.aliases` overrides fullsend's pinned model alias table per key
(#6882). Keys are the existing alias vocabulary (`opus`, `sonnet`,
`haiku`, `fable`); values are model ids or `provider/id` specs validated
with `ValidModelRef`, and never another alias name — bare or as the id
segment of a `provider/id` spec (aliases resolve once, so `sonnet: opus`
or `sonnet: anthropic-vertex/opus` would reach the provider as the
literal id `opus`). An unknown key is a config validation error.

Merge is per key across layers: an overlay that sets `fable` inherits
the base's `sonnet` entry without restating it. A `nil` Models block
(key omitted from YAML) falls through to the parent layer. Validation
runs on the merged map, so a bad key in `config.base.yaml` fails an
overlay write (and `fullsend run`) even when the overlay omits
`models:`.

```yaml
# config.base.yaml
models:
  aliases:
    sonnet: claude-sonnet-5

# config.yaml (overlay)
models:
  aliases:
    fable: claude-fable-5-1

# Effective: sonnet → claude-sonnet-5 (from base), fable → claude-fable-5-1 (from overlay),
# opus and haiku → fleet defaults (compiled-in).
```

### `roles` — replace if set

The `roles` field uses replace-if-set semantics with **no union**:

- `nil` (key omitted from YAML) — falls through to parent, then to
  code default `PerRepoDefaultRoles()`.
- Non-nil including `roles: []` (explicit empty list) — **replaces** the
  parent value entirely. There is no merge or union of role lists across
  layers. An explicit `roles: []` is preserved through marshal roundtrips
  (it will not be dropped or collapse to nil).

Example:

```yaml
# config.base.yaml (base layer)
roles:
  - triage
  - coder
  - review

# config.yaml (overlay) — replaces, does not union
roles:
  - triage
  - coder
# Effective: [triage, coder] — review is NOT inherited
```

### `agents` — keyed merge by `DerivedName()`

The `agents` field uses keyed merge semantics. Each agent is identified by
its `DerivedName()` — the explicit `name` field if set, otherwise derived
from the source filename (e.g., `triage.yaml` → `triage`).

**Merge behavior:**

- `nil` (key omitted) — parent agents are returned unchanged.
- `agents: []` (explicit empty list) — no overlay entries, but parent
  agents **remain visible**. This is not deny-all.
- Non-empty — overlay entries are merged with parent entries by name:
  - If an overlay entry matches a parent entry by `DerivedName()` (case-
    insensitive), the overlay fields are applied on top of the parent
    entry. Setting `source` in the overlay replaces the parent URL for
    that agent. Setting `enabled` toggles the agent without replacing its
    source.
  - Overlay entries that do not match any parent agent are appended to the
    result.
  - Parent agents with no matching overlay entry pass through unchanged.

Example:

```yaml
# config.base.yaml (base layer)
agents:
  - source: https://example.com/triage.yaml#sha256=abc...
  - source: https://example.com/review.yaml#sha256=def...

# config.yaml (overlay) — disable review, add custom agent
agents:
  - name: review
    enabled: false
  - source: agents/my-custom.yaml
# Effective:
#   - triage.yaml from base (unchanged)
#   - review.yaml from base (disabled by overlay)
#   - my-custom.yaml from overlay (new entry)
```

### `allowed_remote_resources` — union with deny-all

This field controls which URL prefixes are allowed for remote resources
(agents, policies, skills, plugins, profiles, providers, and base
composition). It uses special three-way semantics:

| Overlay value | Behavior |
|---------------|----------|
| `nil` (key omitted) | Falls through to parent → code defaults |
| `[]` (explicit empty) | **Deny-all** — no remote resources allowed, no fallthrough |
| Non-empty list | **Union** of overlay entries ∪ parent entries |

When the overlay provides a non-empty list and a parent exists, the
accessor-level value is the union of both lists (overlay entries first,
then any parent entries not already present). A Forgejo agent-definition
source (`FULLSEND_FORGEJO_URL`) is never added to the code defaults, so a
repository that resolves built-in agents from it must list
`<FULLSEND_FORGEJO_URL>/<owner>/<repo>/raw/` explicitly (see
[Agent definitions from a Forgejo instance](../../cli/run.md#agent-definitions-from-a-forgejo-instance)). Code defaults are provided
solely by the terminal `perRepoDefaults` parent — intermediate parents
may return whatever allowlist they want, including omitting the built-in
prefixes. The union does **not** force-append code defaults after the
parent union.

Command loaders then resolve the effective command-level list from that
accessor-level value: every command family ensures fullsend's default
prefixes on top of a non-empty result (see the rule paragraph in
[Harness Field Reference](../../contributing/harness-fields.md)). An
explicit `[]` as the resolved effective value stays deny-all, but a
non-empty overlay list over a base layer's `allowed_remote_resources: []`
(or over any parent whose list lacks the built-in prefixes, in which case
that parent's own entries are kept too) resolves to the overlay entries
plus the built-in prefixes. Managed `repos.yaml` layers are the one
exception: they reject a non-empty list declared below an explicit `[]`,
so that shape fails validation there instead of resolving (the error tells
you to declare the full list in a single layer).

Example:

```yaml
# config.base.yaml (base layer)
allowed_remote_resources:
  - https://raw.githubusercontent.com/fullsend-ai/fullsend/
  - https://raw.githubusercontent.com/fullsend-ai/agents/

# config.yaml (overlay) — adds a custom prefix
allowed_remote_resources:
  - https://raw.githubusercontent.com/my-org/agents/
# Effective (union):
#   - https://raw.githubusercontent.com/my-org/agents/
#   - https://raw.githubusercontent.com/fullsend-ai/fullsend/
#   - https://raw.githubusercontent.com/fullsend-ai/agents/
```

To deny all remote resources (local agents only):

```yaml
# config.yaml (overlay) — explicit empty list
allowed_remote_resources: []
# Effective: [] — no remote resources allowed
```

### `tracker` — replace whole object if set

The `tracker` field is the single, provider-discriminated issue-tracker
mapping (`github`, `gitlab`, or `jira`; at most one). It replaces the former
scalar `tracker` field, which is no longer accepted. The provider block that
is present is the default for `--tracker` on `fullsend issues get`,
`find-duplicates`, `create`, `move`, `post-comment`, `transition`,
`add-label`, `remove-label`, `link`, `list-components`, `add-component`,
`remove-component`, `get-fields`, and `set-fields` (`link` and the
component commands support only Jira, and the field commands support
Jira, GitHub, and GitLab, so a provider they do not support makes them
fail with a not-supported error unless a supported `--tracker` is
passed); an explicit `--tracker` flag overrides it. When
no provider block is set, `--tracker` is required on every `fullsend issues`
invocation. Distinct from `forge`: a repo's hosting forge does not imply its
issue tracker (e.g. a GitHub-hosted repo may track issues in Jira).

The field uses replace-if-set semantics for the entire object:

- `nil` (key omitted) — falls through to parent, then to code default
  `nil`.
- Non-nil — replaces the parent value entirely. There is no merge of
  `allowed_targets` lists across layers, and an overlay that selects a
  different provider (for example `jira` over a base `github`) replaces the
  base's provider, so layers never combine two providers.

### `status_notifications` — replace whole object if set

The `status_notifications` field uses the same replace-if-set semantics as
`tracker`:

- `nil` (key omitted) — falls through to parent, then to code default
  `nil`.
- Non-nil — replaces the parent value entirely, including nested
  `comment.start`/`comment.completion` settings.

### `authorization` — provider list

The `authorization` field is a list of authorization providers that
supplement the default collaborator-API permission check. Native GitHub
collaborator-API auth always runs implicitly; the list names additional
backends. Two providers are supported, `owners_file` and `jira`:

- `owners_file` — the dispatch routing logic checks the repo-root
  `OWNERS` file (and `OWNERS_ALIASES` if present) before falling back
  to the GitHub collaborator API. OWNERS approvers get write-equivalent
  access; reviewers get triage-equivalent. If the user is not listed in
  OWNERS, authorization falls through to the collaborator API — OWNERS
  never blocks a collaborator who isn't in the file. An entry that names
  an `OWNERS_ALIASES` key matches only that alias's members. A login
  equal to any alias key never matches, and nested aliases are not
  expanded.
- `jira` — decides which Jira users may trigger agents through the
  `jira-poll` input driver, from `write` and `triage` lists of Jira groups
  and account IDs and a `labels` rule (`jira_editors`, the default,
  `allowlist`, or `project_roles`) for label-added events. It is opt-in: with
  no `jira` entry, every Jira event but a comment resolves through the
  project role roster. It applies only to Jira events. Like `owners_file` it is overlay-only: it is never
  inherited from `config.base.yaml`, so there is no base fallback. See the
  [`authorization` field](../../reference/config-reference.md#authorization)
  for the keys and their effects.

Both the bash routing path (built-in stages) and the Go harness-dispatch
path (custom agents) consult OWNERS. The Go path keys the threshold on the
harness `role:`, so a reviewer's triage-level grant covers built-in
observation stages (`/fs-triage`, `/fs-review`) and custom agents with
`role: triage` or `role: review`; any other `role:` requires write. A missing or malformed `OWNERS`
file, or a malformed `OWNERS_ALIASES` file, fails closed: the OWNERS check is
skipped and authorization falls through to the collaborator API.

v1 limitation: only the repo-root flat `approvers`/`reviewers` lists
are read. Prow `filters:` blocks and nested per-directory OWNERS files
are not supported.

Example:

```yaml
authorization:
  - provider: owners_file
```

## Code defaults reference

When neither the overlay nor the base layer sets a field, the following
compiled-in defaults apply:

| Field | Default value |
|-------|---------------|
| `version` | `"1"` |
| `runtime` | `"claude"` |
| `kill_switch` | `false` (inactive) |
| `roles` | `["triage", "coder", "review", "fix", "retro", "prioritize"]` |
| `agents` | `nil` (none configured) |
| `allowed_remote_resources` | `["https://raw.githubusercontent.com/fullsend-ai/fullsend/", "https://raw.githubusercontent.com/fullsend-ai/agents/"]`, plus `https://<host>/fullsend-ai/fullsend/raw/` and `https://<host>/fullsend-ai/agents/raw/` when `GITHUB_SERVER_URL` names a host other than `github.com`. A Forgejo agent source (`FULLSEND_FORGEJO_URL`) is never added; list `<FULLSEND_FORGEJO_URL>/<owner>/<repo>/raw/` explicitly |
| `forge` | `""` (GitHub) |
| `mint_url` | `"https://mint.fullsend.sh"` (hosted public mint) |
| `inference.provider` | `"vertex"` |
| `inference.project` | `""` (empty — must be provided) |
| `inference.region` | `"global"` |
| `inference.wif_provider` | `""` (empty — must be provided) |
| `inference.wif_audience` | `""` (empty — `aud: "fullsend"`) |
| `inference.service_account` | `""` (empty — no impersonation) |
| `models.aliases` | `nil` (fleet alias table compiled into the runtimes) |
| `tracker` | `nil` (no provider — `--tracker` is required unless set) |
| `status_notifications` | `nil` |
| `authorization` | `nil` |
| `trace_context` | `nil` (no trace-context keys) |
| `role_attestation` | signing on, default workflow files, no extra workflow hosts, public Sigstore instance |

## Related

- [Config Reference](../../reference/config-reference.md) — canonical
  user-facing reference for every `.fullsend/config.yaml` field.
- [Configuration source inventory](../../contributing/config-source-inventory.md)
  — which source wins for each setting, including workflow variables that
  still override the files.
- [ADR 0069 — Ready-made configuration presets](../../ADRs/0069-ready-made-configuration-presets.md)
  — the architectural decision that introduced layered configuration.
- [ADR 0033 — Per-repo installation mode](../../ADRs/0033-per-repo-installation-mode.md)
  — per-repo config file location and format.
- [Configuring GitHub](../getting-started/configuring-github.md) — initial
  per-repo setup guide.
- [Configuring GitLab](../getting-started/configuring-gitlab.md) — initial
  per-repo setup guide.
