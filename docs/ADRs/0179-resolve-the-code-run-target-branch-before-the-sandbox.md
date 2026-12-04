---
title: "179. Resolve the code run's target branch before the sandbox starts"
status: Accepted
relates_to:
  - agent-architecture
  - governance
topics:
  - code-agent
  - branch-targeting
  - configuration
  - labels
---

# 179. Resolve the code run's target branch before the sandbox starts

Date: 2026-12-04

Supersedes [ADR 0053](0053-agent-driven-branch-targeting.md)

## Status

Accepted

## Context

[ADR 0053](0053-agent-driven-branch-targeting.md) lets the code agent pick
the branch its pull request targets: the agent reads the issue and writes
the branch to its output, and the post-script checks it against the
`CODE_ALLOWED_TARGET_BRANCHES` environment variable. That fails
repositories that keep release branches in three ways. The variable is hard
to set: the code harness does not declare it, so the `harness:` block of
[ADR 0162](0162-agent-entries-may-carry-harness-overrides.md) refuses it
(fullsend-ai/agents#2288, #6556). The branch is chosen too late: the run
checks out the default branch before the agent starts, so an agent that
picks a release branch has built its commits on the wrong tree (#5971). A
wrong choice is quiet: with no list set, the post-script replaces the
agent's branch with the default branch and only logs a warning, and with a
list, a branch outside it fails the run without telling the issue what to
configure (#8719).

Checking out the branch before the agent starts also changes where the
list belongs. The platform then reads it to decide how a run starts, which
[ADR 0080](0080-config-yaml-vs-agent-env-var-scope.md) places in
`config.yaml`, not in an agent's environment variable.

This ADR aims to make the branch a code run works on predictable: a person
names it on the work item, the repository says which branches are allowed,
and the run starts on that branch or does not start.

## Options

- **Declare the variable in the code harness** so a `harness:` block can set
  it. Rejected: it fixes where the list is set and nothing else. The agent
  still chooses after the checkout.
- **A field on the code agent's `agents:` entry.** Rejected: the checkout
  and the list are not specific to one agent's own logic.
- **Read the branch from the issue text on the runner.** Rejected: anyone
  who can write an issue could steer the checkout.
- **A section in `config.yaml` plus a signal a person sets on the work
  item.** Chosen.

## Decision

We resolve the target branch of each code run before the sandbox starts,
from a signal a person sets on the work item, and check it against a list
in `config.yaml`, so that a run never works on, or opens a pull request
against, a branch nobody chose.

1. **The allowed list is a `config.yaml` section.**

   ```yaml
   branches:
     allowed:
       - "release-*"
       - sustaining
   ```

   Entries are branch names or patterns, where `*` matches any run of
   characters, including `/`. The repository's default branch is always
   allowed, so the list only adds branches. When the section is absent or
   the list is empty, only the default branch is allowed, as today; a
   repository sets `allowed: []` to drop a list that a parent
   configuration layer sets. Adding an entry is a safety relaxation under
   [ADR 0122](0122-declarative-repo-configuration.md).

2. **The work item names the branch.** fullsend takes the first of these
   that is present:

   | Order | Signal | Example |
   |-------|--------|---------|
   | 1 | A `--branch` flag on the `/fs-code` command | `/fs-code --branch release-1.2` |
   | 2 | One `target-branch/<name>` label on the work item | `target-branch/release-1.2` |
   | 3 | Neither | The repository's default branch |

   The label is lasting state on the work item: it names the branch for
   every later run and does not start one. Its prefix is fixed, like
   `ready-to-code`. It is a control label: an agent's free-form label
   output cannot add or remove it. The flag applies to the one run its
   comment starts, and labels are not read for that run. A run with no
   triggering comment, such as a polled one, uses the label or the default
   branch.

3. **The run starts on that branch or does not start.** fullsend checks the
   resolved branch against the list and checks it out on the runner. A
   branch outside the list, a branch that does not exist, or two
   `target-branch/` labels stops the run before the sandbox and posts a
   comment on the work item that says what to change. fullsend never
   replaces a named branch with the default branch.

4. **The agent does not choose.** The agent is told the branch as an input,
   and the post-script opens the pull request against it. The agent's
   output file stays; its `target_branch` value no longer selects the
   branch.

5. **One work item has one target branch and gets one pull request.** A
   change needed on several branches is one work item per branch.

`CODE_ALLOWED_TARGET_BRANCHES` stops being a setting; fullsend passes the
resolved branch to the code harness's scripts. As a migration, a value a
repository sets through a derived harness is still honoured when `branches`
is absent, with a warning that names the new section. The implementation
issue for this ADR names the release that removes it.

This section does not depend on the named connections and entity sources of
[ADR 0079](0079-bind-entity-execution-through-named-sources.md), and does
not conflict with them. `branches.allowed` is a rule for this repository:
it limits the base branch of pull requests that a run opens here, which is
the `native` target in that model. It is separate from an agent's
`entities` bindings, which select where an agent looks and do not grant
authority to change anything, and from a connection's `allowed_targets`,
which lists where work items may be created. If that model later gains a
branch setting, fullsend reads `branches.allowed` into it in memory, as it
does for the `tracker` block, so no repository has to move the list.

## Forge scope

- **GitHub and GitLab:** the same section, flag, label and behaviour. GitHub
  limits a label name to 50 characters, so a branch name longer than 36
  characters uses the `--branch` flag there.
- **Jira-sourced work items:** the `target-branch/<name>` label on the Jira
  work item is the only signal, because comments do not start agents on
  Jira ([ADR 0096](0096-request-agents-on-jira-by-label-only.md)). The pull
  request is opened on the target forge as above.
- **Forgejo:** not covered. The code agent does not support Forgejo as a
  target forge.

## Consequences

- A repository owner allows release branches in the same file as every
  other repository setting, and a maintainer directs one issue to one
  branch with a label or a flag.
- A run that cannot use the branch it was given fails before it spends
  inference, with a comment that says why.
- The code agent can no longer infer a branch from the issue text; whether
  an earlier agent such as triage may propose the label is a separate
  decision.
- Repositories that set `CODE_ALLOWED_TARGET_BRANCHES` through a derived
  harness must move the list to `branches.allowed` before the
  migration ends.
- A request that spans several branches needs one work item per branch,
  created by a person or by tooling outside this decision.
