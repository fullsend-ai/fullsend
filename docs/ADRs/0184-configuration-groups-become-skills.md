---
title: "184. Configuration groups become skills"
status: Proposed
relates_to:
  - agent-architecture
topics:
  - skills
  - workloads
  - repositories
  - descriptors
---

# 184. Configuration groups become skills

Date: 2026-12-26 (rewritten; first draft 2026-12-24)

## Status

Proposed

## Context

[ADR 0176](0176-repository-driven-epic-creation.md) put a group's declared
sources in a consumer-side configuration file;
[ADR 0166](0166-descriptor-driven-planning-workloads.md) put workload
behaviour in a separate registry. A group's knowledge ended up in three
places, two of them accidental: its sources in the config, its tracker
settings split between the config's consumer section and the workload
descriptor, and — with no home at all — how to *read* its sources, which
leaked into the decomposition policies instead.

Onboarding a second group exposed the cost (verified in epic-creator at
`97e04b0`). The rhai decomposition policy carries a rule about how one group
stores its knowledge — *"a component is 'in platform' if an architecture
context file exists for it"* — and that rule is wrong for a group that keeps
one ownership file rather than a document per component. The loader caps the
architecture role at exactly one source, so a group whose knowledge spans
several repositories cannot be declared. And a source that is itself a skill
pointing at further repositories cannot be followed: the loader snapshots
declared paths, not instructions.

[ADR 0176](0176-repository-driven-epic-creation.md) anticipated exactly this
in its open questions on architecture context skills, naming the Konflux
team's skills as the motivating case.

The first draft of this ADR, and its implementation, stopped short. The
implementation moved a group's declaration into a skill file but kept the
resolver engine's input contract rhai-shaped: a mandatory `repository_data`
table mapping repository *keys* to `org`/`name`/`lineage`, fork-level
selection by `preferred_org`, canonical-URL expansion, and publication
through a Jira URL field. Onboarding konflux — a group whose knowledge is a
GitHub org and an ownership file, with no forks and no URL field — required
synthesizing 109 key aliases and a no-op `preferred_org` just to be loadable.
A contract that only groups shaped like rhai can satisfy is a group
coupling, whichever file it lives in.

This gives the rule the rewrite applies: **deterministic code may contain
only concepts that no group owns.** Of any concept in the engine, ask which
group brought it here; if there is an answer, the concept belongs in that
group's declaration, not in the engine.

## Options

- **Keep the configuration file and make `group:` load-bearing.** The
  smallest change, but the scattering and the single-architecture-source cap
  remain, and reading knowledge still has no home.
- **One skill per source** (draft [ADR-0177](https://github.com/fullsend-ai/fullsend/pull/10071)). Pairs
  each source's declaration with its reading manual, but group-level
  knowledge — several sources, target projects, routing — still has no unit.
- **One skill per group.** Declaration and manual travel together, shared by
  both consumers, with no cap on how many sources a group declares.
- **Keep the key-based resolver contract** (`repository_data`, keys, URL
  expansion) inside the group skill. The declaration moves, but the engine
  still demands one group's data shape of every group — the coupling
  survives in a new home.

## Decision

We adopt a **group skill** — one skill per configuration group, read by both
the resolver and the decomposer — to replace the resolver configuration file
and give a group's reading knowledge a home. And we redefine the resolver's
contract so the engine holds nothing any group owns.

### The resolver's contract

The resolver reads the group's declared sources and answers two questions:
which repository, and why. Its result is:

```
repo:     {server, org, name}    # complete repository coordinates
evidence: [cited quotes from declared sources]
```

Nothing else. There are no repository keys, no namespace/name/url fields
derived from a table, no fork selection. The coordinates are complete: any
downstream consumer derives what it needs — a URL is `<server>/<org>/<name>`
— without group-specific data or logic.

### Deterministic verification

The engine checks exactly two things:

1. **Evidence is real** — each cited quote exists in a declared source.
2. **Repo is real** — the emitted coordinates appear in the group's
   declared universe, when the group declares one.

No other verification exists. Group conventions — rhai's *"the repository
we mean is the community fork"* — live in the skill body's reading rules and
are followed by the resolver's judgment, not checked by code. A group that
wants a convention enforced declares its universe so the repo-real check
enforces it, with the engine knowing nothing about the convention.

### What a group declares

Frontmatter: `version`, `group`, `sources` (`id`, `url`, `ref`, `paths`,
`role` — several architecture sources allowed), an optional universe (the
group's real repositories — rhai's list, konflux's ownership file), an
optional publication section (a tracker field), and — once
[ADR 0181](https://github.com/fullsend-ai/fullsend/pull/10687) lands — the
repository-to-project routing map. Body: reading rules — what each source
holds, what "in platform" means for this group, and any convention for which
repository the group means.

### What leaves the engine

`repository_data` (the key → org/name/lineage table), the key vocabulary,
fork-lineage selection (`preferred_org`), canonical-URL expansion, and the
mandatory URL-field publication. Publication becomes a generic write that
runs only when the group declares a field; a group without one publishes
nothing and fails nowhere.

### Unchanged from the first draft

The workload descriptor binds its group skill by path, and the skill is
digest-bound like a policy document, so both stages read the same pinned
snapshot and a run in flight cannot pick up a changed one. Decomposition
policies return to being about decomposition: source-shape rules move into
the group skill.

## Forge scope

Forge-neutral. A group skill names tracker projects, source repositories by
URL, and consumer settings; none of that depends on GitHub, GitLab or
Forgejo, and the resolver it feeds is itself forge-neutral per
[ADR 0176](0176-repository-driven-epic-creation.md).

## Consequences

- Onboarding a group means writing one skill: sources, reading rules, and
  optionally a universe and a publication field. Konflux's declaration is
  an ownership file and a sentence; no generated tables.
- The resolver result is the universal currency: downstream consumers
  (submission, routing, dashboards) derive what they need from the
  coordinates.
- A group may declare several architecture sources, and evidence may be
  cited from any of them.
- Source-shape rules leave the decomposition policies, so a policy family
  serves any group again.
- [ADR 0176](0176-repository-driven-epic-creation.md)'s inputs section is
  superseded on where a group's declaration lives, and the drafts
  [ADR-0177](https://github.com/fullsend-ai/fullsend/pull/10071) and
  ADR 0183 ([#10714](https://github.com/fullsend-ai/fullsend/pull/10714))
  are subsumed by this shape.
- The lookup [ADR 0181](https://github.com/fullsend-ai/fullsend/pull/10687)
  defines moves from the workload descriptor into the group skill; its
  resolution semantics are unchanged. Dependency order: 0181 merges first,
  then its implementation adds the routing-map key to the group skill's
  frontmatter — until then, no group skill carries one, and this ADR's
  implementation (one PR per group) is complete without it.
- The first implementation's `repository_data` contract is superseded by
  this rewrite before either merged; nothing in production depends on it.
