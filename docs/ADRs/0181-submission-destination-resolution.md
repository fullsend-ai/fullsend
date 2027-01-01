---
title: "181. Resolve each epic's project from its repository"
status: Accepted
relates_to:
  - agent-architecture
topics:
  - workloads
  - descriptors
  - jira
  - planning
---

# 181. Resolve each epic's project from its repository

Date: 2026-12-22

## Status

Accepted

## Context

A planning workload names one Jira project and every epic a run creates goes
there, which suits today's workloads because each submits to a single project.
[ADR 0176](0176-repository-driven-epic-creation.md) then made an epic one
planned pull request in one repository, but left the project a workload
constant — that held only because every repository in today's group is tracked
in the same project (verified in epic-creator at `97e04b0`).

Konflux is the first group where it does not. Its Features arrive in one
project while each team tracks its own epics in its own, about 25 of them, so
the project an epic belongs in follows its repository (`build-service` →
STONEBLD, `konflux-ui` → KFLUXUI, `release-service` → RELEASE) and one Feature
can produce epics in several. A workload cannot express that: it holds a
single project name, and one workload per project is unavailable because two
workloads may not claim the same intake project and issue type. That intake
rule keeps workload selection unambiguous and this ADR leaves it alone.

This ADR aims to decide how a workload chooses the project for each epic when
that project depends on the epic's repository rather than on the workload.

## Options

- **Put every epic in the intake project.** This works today. But no team
  watches that project, so a person has to move each epic to the right one
  afterwards — which is the work the pipeline is meant to save.
- **Write one workload per destination project.** Not possible, for the
  intake reason above. It would also repeat the same policy references once
  per project.
- **Pick the project in shared pipeline code.** Rejected for the reason
  [ADR 0166](0166-descriptor-driven-planning-workloads.md) gives: once shared
  code branches per group, every new group has to change every stage.

## Decision

We adopt a **lookup**: a workload may say that an epic's project comes from a
map of repository to project, rather than naming one project for all its
epics. Epics then land in the project the owning team already uses.

The field keeps both forms: a plain project name means what it means today,
and a lookup instead names group-supplied data holding the map. That data is a
declared source, fetched and pinned like the optional component map in
[ADR 0176](0176-repository-driven-epic-creation.md), so no group's team
structure is written into shared code.

The map is also bound to the run.
[ADR 0166](0166-descriptor-driven-planning-workloads.md)'s boundary check
covers the descriptor, the policies and the fetched source content, but no
declared resolver source — so a map moving between planning and submission
would go unnoticed, and a retry after a failed create could search a project
it no longer names. The commit the run resolved the map at is recorded in
pipeline state and re-checked at submission, alongside the digests already
there; a map that moved refuses the run.

The lookup fails closed: a resolved repository the map does not cover stops
the run before anything is written. The fallback project a workload may name
is **not** a catch-all for that — it covers only work items with no resolved
repository, and each use is recorded. The map is checked as input, not merely
for presence: keys and values must match the expected forms, and a project
the tracker does not have is rejected at load. Before the first epic is
created every destination is resolved and checked, write access included.
Links are made after the epics exist, so a failed link leaves them in place
and is reported rather than undone, fixed by retry through the journal.

Whatever the tracker scopes to a project follows the project. Components bite
first: they are defined per project, so an epic's vocabulary is the
destination's rather than the source's, and a destination defining none takes
an epic without one. The destination therefore has to be known before any
project-scoped field is chosen.

## Forge scope

Forge-neutral. The project is tracker configuration — projects, issue types
and links — and the repository it is looked up by comes from the
forge-neutral resolver in
[ADR 0176](0176-repository-driven-epic-creation.md). Nothing here depends on
GitHub, GitLab or Forgejo.

## Consequences

- A group whose repositories span several projects is onboarded by
  configuration, and its epics land on the owning teams' existing boards.
- The run's credential must write to every mapped project, which is wider than
  least privilege likes, bounded only by the map being reviewed and pinned.
- The group owning the repositories owns the map, and a repository it has not
  caught up with stops the run rather than defaulting to a wrong project.
- Everything that assumed one project per strategy becomes per-destination —
  cleanup, duplicate detection and the component vocabulary among them — and
  a failed link across projects leaves epics published but incompletely
  linked, fixed by retrying rather than undoing.
- A lookup requires repository mode, so a run without it must refuse; a plain
  project name stays right for groups with one destination.
