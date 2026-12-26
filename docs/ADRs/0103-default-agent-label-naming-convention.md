---
title: "103. Default agent label naming convention"
status: Accepted
relates_to:
  - agent-architecture
  - governance
topics:
  - labels
  - namespace
  - agents
  - dispatch
---

# 103. Default agent label naming convention

Date: 2026-12-05

## Status

Accepted

Amends the illustrative label names in
[ADR 0002](0002-initial-fullsend-design.md) and the `risk/*` label spelling in
[ADR 0089](0089-pr-risk-assessment-scoring.md). The rest of both ADRs stands.

On Jira,
[ADR 0182](0182-let-labels-set-at-issue-creation-start-agents-on-jira.md) also
counts a label set at issue creation as a request, although the changelog has no
entry for it.

## Context

Fullsend's default agent suite coordinates handoffs, workflow states,
outcomes, and per-item controls through forge and tracker labels across
`fullsend-ai/fullsend` and `fullsend-ai/agents` (see
[agent-architecture.md](../problems/agent-architecture.md)). Those labels grew
organically without a single naming convention: queue triggers use
`ready-for-*` or `ready-to-*`, fix controls use `fullsend-*`, failure labels
use `*-agent-failed`, risk tiers use `risk/*`, and triage outcomes and
categories use bare generic words such as `bug`, `documentation`, `feature`,
`question`, `duplicate`, `blocked`, and `completed`.

This inconsistency creates three problems. First, operators and contributors
cannot tell from a label's name whether fullsend or the target repository owns
it, or which agent reads, writes, or clears it. Second, bare generic names
collide with repository taxonomy labels, forcing triage to guard and clean
common words that humans may also manage. Third, an earlier meeting-notes
issue ([#937](https://github.com/fullsend-ai/fullsend/issues/937)) suggested
`FS: [agent-name]-[action]`, whose whitespace is rejected by Jira and whose
case and separator were never formalized across both repositories; meanwhile
slash commands adopted the lowercase `/fs-` prefix in
[ADR 0042](0042-fs-prefix-for-slash-commands.md).

This ADR aims to give every default-agent-owned label one explicit semantic
owner and one portable naming convention that default agents follow across
the transition from legacy names.

## Options

### Option A: Lowercase `fs:<agent>:<purpose>` with optional `/<value>`

Every default-agent-owned label starts with `fs:`, names its owning agent
slug, and describes its purpose, using `/<value>` for parameterized labels
(for example `fs:code:ready`, `fs:review:risk/high`, `fs:fix:budget/3`).

- Mirrors the short `fs` namespace established for slash commands in
  [ADR 0042](0042-fs-prefix-for-slash-commands.md).
- Avoids whitespace, commas, and `::` (GitLab's scoped-label delimiter),
  making every name valid on GitHub, GitLab, Forgejo, and Jira.
- Separates agent-owned labels cleanly from bare repository taxonomy while
  staying well below GitHub's 50-character label limit.

### Option B: `FS: <agent>-<action>` (from `#937`)

Retain the space-separated uppercase format recorded in
[#937](https://github.com/fullsend-ai/fullsend/issues/937).

- Rejected: Jira forbids whitespace in labels, mixed case adds avoidable
  cross-forge friction, and combining `<agent>` and `<action>` with `-`
  obscures boundaries when either segment is hyphenated.

### Option C: Unprefixed category prefixes (`agent/<name>`, `risk/<level>`)

Formalize the mixed slash-prefixed and flat labels currently in use without a
shared `fs:` root prefix.

- Rejected: collides with common repository prefixes (`type/`, `risk/`,
  `priority/`), leaves bare state labels indistinguishable from user taxonomy,
  and prevents a single deterministic reserved-prefix guard for LLM label
  mutations.

## Decision

We adopt the lowercase `fs:<agent>:<purpose>` (with optional `/<value>`
parameter) naming convention for default-agent-owned labels to establish
explicit semantic ownership and separate agent state from repository taxonomy.
This is a convention, not a platform contract: nothing in dispatch requires
third-party agents to use these names. This ADR records the grammar and
ownership rules; the adopting PR holds the initial inventory, and later
default-agent labels follow the same grammar rather than amending this ADR.

- **Canonical grammar and length cap.** Canonical default-agent labels use
  lowercase ASCII letters, digits, hyphens within segments, single colons
  (`:`) strictly to delimit `fs:<agent>:<purpose>`, and at most one slash
  (`/`) before a parameter value (`fs:<agent>:<purpose>/<value>`). They
  contain no whitespace, commas, uppercase characters, or double colons
  (`::`). Every canonical default-agent label must be at most 50 characters,
  matching GitHub's REST API label-name limit (the strictest across GitHub,
  GitLab, Forgejo, and Jira; the initial canonical set ranges from 13 to 32
  characters). This grammar governs `fs:` agent-owned labels only; it does not
  constrain ordinary repository taxonomy labels.
- **Single semantic owner and consumer-owned queues.** Each canonical label
  has exactly one owning default agent (`triage`, `code`, `review`, `fix`, or
  `scribe`; `prioritize` owns none and `retro` reuses `fs:triage:ready`),
  which defines the label's meaning and cleanup lifecycle. Queue triggers are
  consumer-owned (`fs:triage:ready`, `fs:code:ready`, `fs:review:ready`):
  multiple authorized producers may apply them, while the consuming agent owns
  their meaning. `fs:review:ready` denotes a review request and remains
  distinct from the head-SHA-scoped `fs:review:ready-for-merge` outcome.
  `fs:code:pr-open` is owned by `code` (with both `code` and `triage` as
  permitted writers).
- **Deterministic triage outcomes and categories.** Triage outcomes use
  `fs:triage:question` (leaving the issue open) and `fs:triage:duplicate`
  (closing the issue), preserving their distinct existing behaviors. Triage's
  deterministic category outputs move to `fs:triage:category/bug`,
  `fs:triage:category/documentation`, and `fs:triage:category/feature`.
  Namespacing those three is intentional, not a migration exception: they are
  agent-owned outputs, not repository taxonomy. Mutual-exclusion cleanup and
  host-side protection from discretionary LLM label edits stay in place, and
  remaining repository taxonomy labels stay distinct. Structured category
  fields continue to drive automatic Code promotion unchanged, and no new
  category labels are added for `performance`, `security`, or `other`.
- **Preserved control semantics and conflict precedence.** Existing control
  labels are namespaced without changing their behavior or authorization
  rules: `fs:triage:skip` (`skip-triage`), `fs:fix:no-fix`
  (`fullsend-no-fix`), `fs:fix:opt-in` (`fullsend-fix`), and
  `fs:fix:budget/<N>` (`fullsend-fix-budget/<N>`). During dual-name
  coexistence, either spelling of a stop label remains authoritative over
  either spelling of an opt-in label, human `/fs-triage` and `/fs-fix`
  exceptions retain their current per-forge behavior, and when multiple valid
  budget labels appear across old and canonical spellings, the smallest valid
  budget wins (subject to the configured bot cap; human runs stay unchanged).
  Broader trigger-configuration and per-entity override models remain separate
  decisions that must account for these existing control meanings.
- **Deterministic reserved-label filtering and bounded control transport.**
  Filtering belongs to deterministic host code—dispatch workflows, Go routers
  and pollers, and harness pre/post scripts—never to LLM prompt instructions
  alone. Post-scripts that apply LLM-proposed label actions must reject
  leading/trailing whitespace and `::`, and block both additions and removals
  of any `fs:`-prefixed label (case-insensitively) plus enumerated legacy
  control labels; deterministic provenance labels such as
  `fs:scribe:meeting-notes` are applied outside the untrusted LLM label path.
  Bounded event transports must preserve the meaning of semantics-critical
  stop and control labels (and legacy aliases during transition) through an
  explicit finite control representation under transport limits, never
  exempting arbitrary `fs:*` labels, leaving non-overflow label lists intact,
  and failing closed rather than silently dropping a stop control.
- **Scope boundaries for platform and custom labels.** Platform-owned labels
  (such as operator-configured Jira start labels or cross-agent work-item
  metadata) are outside this default-agent convention and do not receive an
  arbitrary agent owner. Custom and third-party agents are encouraged to adopt
  `fs:<custom-agent>:<purpose>` using the same grammar with a non-built-in
  slug; they should not use built-in agent owners (`triage`, `code`, `review`,
  `fix`, `prioritize`, `retro`, `scribe`).
- **Consumer-first transition and legacy ownership boundaries.**
  Implementation rolls out in two stages: supported readers accept both legacy
  and canonical names first while writers keep emitting legacy names; once
  readers are compatible, writers switch to canonical names while dual-read
  continues. Automated transition cleanup covers only labels already managed
  by the existing agent transition rules and does not automatically delete
  high-collision bare taxonomy names (`bug`, `documentation`, `feature`,
  `question`, `duplicate`) on existing items because authorship cannot be
  inferred from the name alone; those names remain protected from
  discretionary LLM edits during transition until an operator completes an
  explicit cleanup or ownership decision. Legacy stop labels remain effective
  until explicit retirement gates are satisfied.

## Forge scope

- **GitHub:** Full applicability across built-in workflow dispatch, CEL
  triggers, shim `/fs-fix-stop`, agent pre/post scripts, and helper tooling.
  GitHub's 50-character label cap sets the portable length limit; URL path
  encoding for removal handles `:` and `/` via percent-encoding.
- **GitLab:** Applies to all existing GitLab dispatch routes (`code` and
  `review` label routing, `no-fix` suppression, registered harnesses, and
  agent scripts). Single `:` and `/` are valid labels; forbidding `::` avoids
  GitLab Premium/Ultimate scoped-label conflicts. Existing GitLab routing
  differences (such as no built-in triage-label route and no router-level
  `opt-in` gate) are preserved rather than expanded by this decision.
- **Jira (tracker paired with GitHub or GitLab):** Applies to `jira-poll`
  harness triggers and Jira agent scripts. Avoiding whitespace ensures every
  canonical label is valid in Jira; JQL filters must quote labels containing
  `:` or `/`. Jira label-only invocation and label removal remain governed by
  [ADR 0096](0096-request-agents-on-jira-by-label-only.md), and label requests
  are discovered from changelog additions rather than static label presence.
- **Forgejo:** The naming convention applies to Forgejo (event normalization
  passes label names verbatim, Forgejo APIs mutate labels by numeric ID, and
  single `:` has no special semantics; `/` is neutral unless `exclusive` is
  enabled). End-to-end Forgejo dispatch and authorization remain unimplemented
  and are not added by this decision.

## Consequences

- Default agents published by the fullsend-ai org migrate their control labels
  to the `fs:<agent>:<purpose>` form over time.
- Third-party and custom agents are encouraged to use the same convention so
  users see one label language.
- The platform does not enforce the convention. Dispatch will not reject an
  agent that uses other label names.
- Every default-agent label explicitly identifies fullsend ownership and its
  owning agent, preventing accidental collisions with repository taxonomy and
  making cross-agent handoffs self-documenting.
- Existing installations require a consumer-first upgrade across
  `fullsend-ai/fullsend`, `fullsend-ai/agents`, repository shims, and custom
  CEL triggers or overlays before canonical emission is safe.
- Repositories that previously relied on triage to maintain bare `bug`,
  `documentation`, `feature`, `question`, or `duplicate` labels (or that share
  other bare state names with human workflows) must review and migrate
  existing items explicitly rather than relying on automatic deletion of
  ambiguous bare names.
- Dual-read compatibility and finite control-set transport preservation add
  bounded temporary complexity across routers, workflows, CEL triggers, and
  scripts until a future breaking release retires legacy aliases. Dual-read
  must treat both spellings as the same control, and the transport bound that
  keeps stop and opt-in labels must keep the canonical names too; otherwise a
  padded label list can drop a stop and fail open.
- Config allowlists that today only accept letters, digits, `.`, `_`, and `-`
  must allow `:` and `/` before writers emit canonical names. Otherwise a
  namespaced queue label never lands on Jira-backed installs.
- Extra operator skip labels remain outside `fs:` unless the operator
  namespaces them. `fs:triage:skip` replaces `skip-triage` only.
- Cross-forge differences remain visible: GitLab poller checkpoints key on
  label names (so in-place label renames require checkpoint care), Jira JQL
  requires quoting `:` and `/`, and Jira's label-only invocation model
  ([ADR 0096](0096-request-agents-on-jira-by-label-only.md)) differs from
  GitHub and GitLab slash commands.
- Platform-owned labels and future trigger or override policy work remain
  decoupled from default-agent label naming, avoiding premature coupling.
