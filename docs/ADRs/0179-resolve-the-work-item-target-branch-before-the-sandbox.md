---
title: "179. Resolve a work item's target branch before the sandbox starts"
status: Accepted
relates_to:
  - agent-architecture
  - governance
topics:
  - branch-targeting
  - configuration
  - labels
  - code-agent
  - triage-agent
---

# 179. Resolve a work item's target branch before the sandbox starts

Date: 2026-12-04

## Status

Accepted

Supersedes [ADR 0053](0053-agent-driven-branch-targeting.md)

## Context

A run that starts from a pull request already knows its target branch from
the pull request's base. A run that starts from a work item,
such as an issue, has no branch, so it checks out the repository's default
branch. For a repository that keeps release branches, that is wrong for
every agent that reads or changes the repository's files, not only the
code agent. Triage and other read-only agents assess the
default branch, so their verdict is about the wrong tree (#5971).
[ADR 0053](0053-agent-driven-branch-targeting.md) lets the code agent pick
a branch from the issue text after the checkout, so its commits are built
on the wrong tree as well.

ADR 0053 also gates the code agent's choice with an environment variable,
`CODE_ALLOWED_TARGET_BRANCHES`. A repository cannot set it from
`config.yaml`, because the code harness does not declare it
(fullsend-ai/agents#2288, #6556). With no list set, the post-script
replaces the agent's branch with the default branch and only logs a
warning; with a list, a branch outside it fails the run without telling the
issue what to configure (#8719). The branch is a fact about the work item
that must hold for every agent, and
[ADR 0080](0080-config-yaml-vs-agent-env-var-scope.md) puts a setting that
applies the same way across agents in `config.yaml`, not in one agent's
environment variable.

This ADR aims to make the branch a run works on predictable: a person names
it on the work item, the repository says which branches are allowed, and
every run that starts from that work item starts on that branch or does not
start.

## Options

- **Declare the variable in the code harness** so a `harness:` block can set
  it. Rejected: it serves the code agent only, and the agent still chooses
  after the checkout.
- **Resolve the branch in each agent's pre-script.** A pre-script runs
  before the sandbox and can check out a branch. Rejected: even with a
  shared helper script, each agent, including a repository's own, would
  wire it in separately and hold its own copy of the list in its own
  environment variable
  ([ADR 0049](0049-agent-configuration-env-var-convention.md)).
- **A field on each `agents:` entry.** Rejected for the same reason: the
  list is repeated, and two agents can disagree about one work item.
- **Read the branch from the issue text on the runner.** Rejected: anyone
  who can write an issue could steer the checkout.
- **A section in `config.yaml` plus a signal a person sets on the work
  item.** Chosen.

## Decision

We resolve the target branch of every run that starts from a work item
before the sandbox starts, from a signal a person sets on the work item,
and check it against a list in `config.yaml`, so that no agent works on, or
opens a pull request against, a branch nobody chose.

The *target branch* is the branch a run checks out and the branch any pull
request it opens merges into. GitLab calls it the target branch of a merge
request; GitHub calls it the base branch. It is not the branch an agent
pushes to. fullsend never pushes directly to a target branch. A working
branch, such as `agent/<key>-<summary>`, is created in the same repository
from the target branch on both forges, and this decision does not govern
it.

1. **The allowed list is a `config.yaml` section.**

   ```yaml
   target_branches:
     allowed:
       - "release-*"
       - sustaining
   ```

   Entries are branch names or patterns, where `*` matches any run of
   characters, including `/`. The repository's default branch is always
   allowed, so the list only adds branches. When the section is absent or
   the list is empty, only the default branch is allowed, as today; a
   repository sets `allowed: []` to drop a list that a parent
   configuration layer sets. Widening the list is a safety relaxation under
   [ADR 0122](0122-declarative-repo-configuration.md).

   fullsend reads the list from the default branch's `config.yaml`, where
   a run reads its other settings today, so a target branch needs no
   `config.yaml` of its own and its `.fullsend/` is never read. On GitLab,
   where most agent jobs use the default branch's working tree, the run
   checks the target branch out into its own folder, as the fix stage does
   for a merge request's source branch, so the settings stay on the
   default branch.

2. **The work item names the branch.** fullsend takes the first of these
   that is present:

   | Order | Signal | Example |
   |-------|--------|---------|
   | 1 | A `--target-branch` flag on the command that starts the run | `/fs-code --target-branch release-1.2` |
   | 2 | One `target-branch/<name>` label on the work item | `target-branch/release-1.2` |
   | 3 | Neither | The repository's default branch |

   The label is lasting state on the work item: it names the branch for
   every later run of every agent and does not start one. Its prefix is
   fixed, like `ready-to-code`. It is a control label: an agent's free-form
   label output cannot add or remove it. The flag applies to the one run
   its comment starts, and labels are not read for that run. A run with no
   triggering comment, such as a polled one, uses the label or the default
   branch.

3. **The run starts on that branch or does not start.** fullsend checks the
   resolved branch against the list and checks it out on the runner. A
   branch outside the list, a branch that does not exist, or, when no
   flag is given, more than one `target-branch/` label stops the run before the sandbox and posts a
   comment on the work item that says what to change. fullsend never
   replaces a named branch with the default branch.

4. **Agents are told the branch; they do not choose it.** The code agent's
   post-script opens the pull request against the resolved branch. The
   agent's output file stays; its `target_branch` value no longer selects
   the branch.

5. **One work item has one target branch.** A change needed on several
   branches is one work item per branch.

Runs that start from a pull request are unchanged. They use the pull
request's base branch and are not checked against the list.

`CODE_ALLOWED_TARGET_BRANCHES` stops being a setting; fullsend passes the
resolved branch to each harness's scripts. As a migration, a non-empty
value a repository sets in a derived code harness is still honoured for
code runs when `target_branches` is absent, with a warning that names
`target_branches.allowed`. The implementation issue for this ADR names the release
that removes it.

`target_branches.allowed` applies to this repository, the `native` scope of
[ADR 0079](0079-bind-entity-execution-through-named-sources.md), and does
not depend on that model. "Target" here is the forges' word for the branch
a merge request merges into, not that model's `target` slot. The two agree
where they meet: for an agent that opens pull requests, the slot binds the
destination scope, such as `[native]`, and the target branch names the
branch in this repository. For a read-only run, the target branch still
sets the branch checked out here, whatever the agent's `target` slot
binds. The list is
separate from an agent's `entities` bindings and from a connection's
`allowed_targets`. If that model later
adds branch rules, `target_branches.allowed` can be read into it in memory, as the
`tracker` block is, so no repository has to move the list.

## Forge scope

- **GitHub and GitLab:** the same section, flag, label and behaviour. GitHub
  limits a label name to 50 characters, so a branch name longer than 36
  characters uses the `--target-branch` flag there.
- **Jira-sourced work items:** the `target-branch/<name>` label on the Jira
  work item is the only signal, because comments do not start agents on
  Jira ([ADR 0096](0096-request-agents-on-jira-by-label-only.md)). The
  checkout and any pull request happen on the target forge as above.
- **Forgejo:** not covered yet. Forgejo support for agent runs is still in
  progress (#9642).

## Consequences

- A repository owner allows release branches once, in the same file as
  every other repository setting, and it holds for every agent.
- Triage, code and a repository's own agents all work on the branch a
  maintainer named on the issue, so a verdict and its fix describe the
  same tree.
- A run that cannot use the branch it was given fails before it spends
  inference, with a comment that says why.
- The code agent can no longer infer a branch from the issue text; whether
  an earlier agent such as triage may propose the label is a separate
  decision.
- Repositories that set `CODE_ALLOWED_TARGET_BRANCHES` through a derived
  harness must move the list to `target_branches.allowed` before the migration
  ends.
