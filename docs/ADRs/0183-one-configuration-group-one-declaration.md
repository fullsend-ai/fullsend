---
title: "183. One configuration group, one declaration"
status: Accepted
relates_to:
  - agent-architecture
topics:
  - workloads
  - descriptors
  - repositories
  - planning
---

# 183. One configuration group, one declaration

Date: 2026-12-23

## Status

Accepted

## Context

[ADR 0176](0176-repository-driven-epic-creation.md) defines a configuration
group as a named set of sources, component mapping and settings, and places
it in a consumer-side `config/resolver.yaml`.
[ADR 0166](0166-descriptor-driven-planning-workloads.md) later put workload
behaviour in a separate `workloads/` registry. Neither reconciled the two, so
one group is now declared in two places that both carry tracker knowledge: in
epic-creator at `97e04b0`, `config/resolver.yaml` holds `group: rhai`,
`sources`, `repository_data` **and** `jira.repository_url_field`, while
`workloads/rhaistrat-strategy.yaml` holds the intake and submission contract.

The split is presented as consumer-agnostic resolver config versus
consumer-specific workload config, but it does not hold: the `jira` block is
epic-creator's alone, added by its own schema extension over the schema the
resolver skill ships. What the resolver actually reads is `sources` and
`repository_data`. Everything else in that file is consumer configuration
sitting in a file named for the resolver.

Onboarding a second group exposes the cost. A group's two halves are linked
only by a `group:` key that has no reader, so nothing detects a descriptor and
a resolver config that disagree, and a reviewer cannot see a group whole. This
ADR aims to decide where a configuration group is declared, so that the
resolver's contract stays narrow without the group being described twice.

## Options

- **Keep the split and make `group:` load-bearing.** The smallest change, but
  it keeps two files per group, keeps consumer settings in the resolver's
  file, and makes correctness depend on a cross-reference that only fails at
  runtime.
- **Move the sources into each workload descriptor.** Removes the second file,
  but duplicates a group's sources across every workload that shares them, so
  they drift.

## Decision

We adopt a **single declaration per configuration group**: a group is declared
once, and the resolver reads a named, consumer-agnostic subset of that
declaration rather than owning the file.

The group declaration carries the group's identity, its declared sources and
repository data, its consumer settings, and the workloads that belong to it,
with each workload keeping the contract
[ADR 0166](0166-descriptor-driven-planning-workloads.md) already defines for
it. The resolver is passed only the source and repository-data portion, so the
boundary that made the resolver reusable becomes an interface rather than a
file name, and the skill's shipped schema is unchanged.

Because the group is one object, a workload can no longer name a group that
does not exist or disagree with one that does, and loading rejects a group
whose declaration is internally inconsistent. One group remains the unit a
reviewer reads and a consumer loads, whether it has one workload or several.

## Forge scope

Forge-neutral. A configuration group names tracker projects, source
repositories by URL, and consumer settings; none of that depends on GitHub,
GitLab or Forgejo, and the resolver it feeds is itself forge-neutral per
[ADR 0176](0176-repository-driven-epic-creation.md).

## Consequences

- A group is reviewable as one object, so a reader sees its sources, settings
  and workloads together instead of inferring the link from a key.
- A workload cannot reference a missing or mismatched group, because the two
  are no longer separately loadable.
- The resolver's contract narrows to what it actually reads, and consumer
  settings stop living in a file named for it.
- Existing groups must be migrated, and both ADR 0176's inputs section and
  ADR 0166's registry shape are superseded on where configuration lives.
- Groups sharing sources across several workloads declare them once, removing
  the duplication the rejected alternative would have introduced.
