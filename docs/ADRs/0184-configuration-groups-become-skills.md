---
title: "184. Configuration groups become skills"
status: Accepted
relates_to:
  - agent-architecture
topics:
  - skills
  - workloads
  - repositories
  - descriptors
---

# 184. Configuration groups become skills

Date: 2026-12-24

## Status

Accepted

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

This ADR aims to give a configuration group one declaration that both the
resolver and the decomposer read, so a group is onboarded and maintained as
a unit instead of being scattered across a config file, a descriptor and a
policy fork.

## Options

- **Keep the configuration file and make `group:` load-bearing.** The
  smallest change, but the scattering and the single-architecture-source cap
  remain, and reading knowledge still has no home.
- **One skill per source** (draft [ADR-0177](https://github.com/fullsend-ai/fullsend/pull/10071)). Pairs
  each source's declaration with its reading manual, but group-level
  knowledge — several sources, target projects, routing — still has no unit.
- **One skill per group.** Declaration and manual travel together, shared by
  both consumers, with no cap on how many sources a group declares.

## Decision

We adopt a **group skill** — one skill per configuration group, read by both
the resolver and the decomposer — to replace the resolver configuration file
and give a group's reading knowledge a home.

The skill's frontmatter holds what deterministic code parses: the declared
sources (`id`, `url`, `ref`, `paths`, `role` — several architecture sources
allowed), the tracker settings such as the field that carries a repository
URL, and — once [ADR 0181](https://github.com/fullsend-ai/fullsend/pull/10687)
lands — the repository-to-project routing map. Its body holds what agents
read: what each source holds, what "in platform" means for this group, and
any other reading knowledge.

The workload descriptor binds its group skill by path, and the skill is
digest-bound like a policy document, so both stages read the same pinned
snapshot and a run in flight cannot pick up a changed one.

The resolver's procedure is unchanged — two-phase resolution, cited
evidence, deterministic verification — and its loader reads declarations
from the skill's frontmatter instead of a configuration file, with
verification accepting evidence from any declared architecture source.
Decomposition policies return to being about decomposition: source-shape
rules move into the group skill.

## Forge scope

Forge-neutral. A group skill names tracker projects, source repositories by
URL, and consumer settings; none of that depends on GitHub, GitLab or
Forgejo, and the resolver it feeds is itself forge-neutral per
[ADR 0176](0176-repository-driven-epic-creation.md).

## Consequences

- Onboarding a group means writing one skill, which its owner can maintain
  beside the data it describes.
- A group may declare several architecture sources, and evidence may be
  cited from any of them.
- Source-shape rules leave the decomposition policies, so a policy family
  serves any group again.
- [ADR 0176](0176-repository-driven-epic-creation.md)'s inputs section is
  superseded on where a group's declaration lives, and the drafts
  [ADR-0177](https://github.com/fullsend-ai/fullsend/pull/10071) and
  [ADR 0183](https://github.com/fullsend-ai/fullsend/pull/10714) are
  subsumed by this shape.
- The lookup [ADR 0181](https://github.com/fullsend-ai/fullsend/pull/10687)
  defines moves from the workload descriptor into the group skill; its
  resolution semantics are unchanged. Dependency order: 0181 merges first,
  then its implementation adds the routing-map key to the group skill's
  frontmatter — until then, no group skill carries one, and this ADR's
  implementation (one PR per group) is complete without it.
