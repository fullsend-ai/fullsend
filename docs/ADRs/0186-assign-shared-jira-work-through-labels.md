---
title: "186. Assign shared Jira work through labels"
status: Accepted
relates_to:
  - agent-architecture
  - security-threat-model
topics:
  - jira
  - dispatch
  - polling
  - repositories
---

# 186. Assign shared Jira work through labels

Date: 2026-12-27

## Status

Accepted

## Context

Several repositories can poll one Jira project, but each poller works alone
([ADR 0063](0063-polling-based-work-discovery.md)).
[ADR 0085](0085-serve-every-changed-jira-issue.md) removed the per-issue lock,
because each repository has one poller; nothing coordinates pollers of
different repositories. So every repository triages every issue, and one
`fs:code:ready` label can start the code agent in all of them. Today's
workaround is a separate poll query per repository, keyed on a component that a
person sets
([Multi-repo polling](../guides/user/jira-integration.md#multi-repo-polling)).

[ADR 0176](0176-repository-driven-epic-creation.md) assigns one repository per
epic from curated architecture context. It does not cover ordinary issues,
issues that need several repositories, or projects without that context.

This ADR aims to let repositories share a Jira project with identical
configuration, so that one repository at a time prepares an issue and code
starts only where the change belongs.

## Options

- **A poll query per repository.** Needs per-repository configuration, and one
  forgotten query starts code in the wrong place.
- **A fixed coordinating repository.** A single point of failure.
- **Only the URL field from ADR 0176.** Holds one repository; an issue can need
  several.
- **A check inside each agent run.** Starts a run, with status comments, in
  every repository.
- **The operation journal from
  [ADR 0165](0165-recover-work-through-repository-owned-operation-journals.md).**
  Stronger guarantees, but it needs a control repository and integration code,
  and people cannot see or change its state in Jira.
- **Labels enforced by the poller before dispatch.** Chosen.

## Decision

We coordinate shared Jira issues through labels that the poller enforces before
dispatch, to give each preparation step one lead repository and each issue
explicit target repositories. A new `shared_jira` setting enables it; without
the setting, nothing changes.

| Label | Written by | Meaning |
|---|---|---|
| `candidate:` | Poller | The repository polls the project and can be chosen |
| `lead:` | Poller | The repository is running the current step; a lock |
| `retry:` | fullsend | Shows how many turns failed; for display only |
| `fs:<agent>:needs-human` | fullsend | The step stopped and waits for a person |
| `target:` | `repo-finder` post-script | The repository chosen for the code; can be several |
| `force-target:` | A person | The repository a person chose; overrides every `target:` |

1. **Labels have fixed writers.** Only deterministic host code writes the first
   five, and an agent's output can never add or remove any of the six. The
   poller counts them only when Jira's changelog shows that the shared fullsend
   account added them, and counts failed turns from the changelog, not from
   `retry:`. `force-target:` counts only when a person added it.
2. **One lead per step.** Triage and `repo-finder`, a new built-in agent, run
   only in the lead repository. The earliest valid `lead:` label wins. The lead
   releases it once its labels and comment are on the issue, or it expires. A
   run starts only if the rest of the lease covers its longest duration, and
   confirms that it still leads before it writes. While another repository
   leads, a repository dispatches nothing for that issue.
3. **Lead failures are bounded.** The next elected lead retries a temporary
   failure. A fatal failure, or five failed turns, stops the step with
   `needs-human` and a comment. A new request starts fresh.
4. **Code needs a target.** The code agent runs only in target repositories:
   those in `force-target:`, else the repository in the ADR 0176 field, else
   those in `target:`. Other agents are unaffected. Code failures are not
   retried automatically and do not affect other targets.
5. **One request serves all targets.** `fs:code:ready` stays on the issue until
   code starts, and each target acts on that original event once. No agent
   repeats it, so the existing dispatch authorization applies unchanged and
   [ADR 0172](0172-let-bot-added-labels-start-agents-on-jira.md) needs no
   exception. On an issue without a target, it starts `repo-finder` first.
6. **Targets come from candidates.** `repo-finder` compares the issue with the
   current code of every live candidate and sets targets only when the code
   supports them; otherwise it asks a person. Repository content is untrusted
   input. It reads with operator-supplied read-only tokens, and names a
   candidate it cannot read.
7. **Private repositories stay private.** Only private repositories may lead.
   Pull requests, logs, artifacts and dispatch inputs of a public repository
   never name a private one or its code.

The labels carry a lowercase `<host>/<path>`, compared without regard to case.
That does not fit the `fs:` naming limits of
[ADR 0103](0103-default-agent-label-naming-convention.md), so they stay outside
that namespace. They do not count toward ADR 0172's limit on bot-added labels,
because none of them starts an agent.

## Forge scope

Applies to Jira issues with GitHub and GitLab target repositories, which can
share one project. GitHub and GitLab issues are unaffected. Forgejo is not
covered, because fullsend does not read Jira for it.

## Consequences

- All repositories on a project can use one configuration, and repositories not
  involved in an issue start no run and post no comment.
- A crashed lead is replaced after at most one lease, initially 75 minutes, so
  the setting requires a backfill window of at least 24 hours.
- The lock is best effort, because Jira has no conditional update. A rare double
  run wastes tokens and can add a second comment; the check before writing leaves
  only a brief window in which both could set targets.
- Repositories that poll less often than every 10 minutes, such as on GitLab.com
  Free, can miss the initial 15-minute registration wait and are supported only
  with a longer wait.
- All repositories on a project must run a supporting version and share one
  Jira account, and sharing a project means trusting its editors: they can
  redirect work with `force-target:`, although starting an agent still needs
  the existing authorization.
- Operators provide read-only tokens for the candidates, because the mint does
  not cover other repositories by default or other forges at all.
