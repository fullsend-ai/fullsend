---
title: '0177. Source skills: one skill per data source'
status: Draft
relates_to:
  - "0176-repository-driven-epic-creation"
topics:
  - workloads
  - skills
  - repositories
---

# ADR-0177: Source skills — one skill per data source

Date: 2026-12-03
Ticket: [AISDLC-547](https://redhat.atlassian.net/browse/AISDLC-547)
Implementation: epic-creator branch `sandbox/source-skills` (not yet on its PR #66 branch)

## Status

Draft

## Context

ADR-0176 (repository-driven epic creation) made the resolver a
standalone skill driven by a consumer-side configuration. Two problems
remain after living with it:

1. **A group's source knowledge is split across three places.** The
   mechanical declaration (URL, ref, paths, role) lives in the
   consumer's `config/resolver.yaml`. The reading guidance — what a
   repository key is, what `lineage` means, that `overlays/` are dated
   corrections — lives nowhere structured. And the resolver skill's
   SKILL.md carries only the generic procedure. A new group adopting
   the resolver must write a config and then re-derive, from scratch,
   how to read its own sources.

2. **Root-file copying was the improvised answer, and it is weak.**
   The loader copies the source repository's root-level files into the
   snapshot as "reading guidance": the loader recognizes nothing about
   them, which file is guidance is the reader's guess, they are not
   part of the declared paths (so never citable evidence), and the
   upstream repo may not keep such files at all.

The constraint that any redesign must keep: the resolver skill stays
**consumer- and group-agnostic**. It may not learn Jira, the RHAI
architecture context, or any particular group's vocabulary — that
boundary is what makes it reusable and what keeps the verification
contract meaningful.

Two alternatives were considered and rejected:

- **Keep declarations in the config, improve root-file handling.** The
  guidance stays unstructured and does not travel with the
  declaration; the loader must keep guessing.
- **Teach the resolver skill to resolve skill references itself.**
  Rejected on the sandbox branch (`dcc9bfc`): it pushes consumer glue
  into the generic skill and re-couples it to a repository layout.

## Decision

Package each data source as a **source skill**. One skill per source,
containing exactly the two things that were split:

- **Declaration** — the source's `id`, `url`, `ref`, `paths`, and
  `role` in the SKILL.md frontmatter, the same shape the configuration
  carried inline.
- **Description** — the manual, in prose: what the source holds, how
  to read it, the group's vocabulary (repository keys, fork lineage,
  overlays). This description supersedes root-file copying; the loader
  no longer copies root files.

Each source skill ships a thin `scripts/load.py` that loads its own
declaration through the resolver's loader. The loading rules are the
repository-resolution skill's; the source skill carries only the
declaration and the description.

The resolver skill changes only by becoming *more* generic: its loader
accepts a declaration read from any SKILL.md the consumer names. It
knows nothing about which source skills exist. Resolving `skill:`
references in a configuration to those declarations is consumer glue
(`repository_resolution.py`), not skill behavior.

The consumer configuration shrinks to naming source skills: instead
of declaring URLs, refs, and paths inline, it lists the source skills
and where repository data comes from; the declarations are read from
those skills' frontmatter at load time.

## Consequences

- A group's entire source knowledge — where the source lives and how
  to read it — is one reviewable, versionable unit that any consumer
  of the generic resolver can load. Onboarding a group means writing
  source skills, not editing a config and hoping the reading knowledge
  transfers.
- Root-file copying is removed: less loader code, no guessing, and the
  reading guidance is now maintained text with an owner instead of
  upstream files nobody wrote for this purpose.
- When a source moves or a path changes, the edit is in the source
  skill's frontmatter — one place, the same count as the config it
  replaces, but now beside the manual that explains it.
- Cost: one more skill per source, and a per-source `load.py` wrapper.
  The resolution contract itself — phases, evidence, verification,
  exit codes — is unchanged from ADR-0176; only where declarations and
  reading guidance live has moved.
- This refines, and partially supersedes the configuration section of,
  ADR-0176; ADR-0176's resolution semantics stand unchanged.
