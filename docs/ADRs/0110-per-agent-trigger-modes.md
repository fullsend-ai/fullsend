---
title: "110. Per-agent trigger modes"
status: Accepted
relates_to:
  - agent-architecture
topics:
  - agents
  - dispatch
  - configuration
---

# 110. Per-agent trigger modes

Date: 2026-12-21

## Status

Accepted

## Context

A team wants Review to run only when someone asks for `/fs-review`. If Review
requests changes, the team still wants Fix to pick them up automatically.

On GitHub the team can replace Review's routing rules with a CEL expression
([#8733](https://github.com/fullsend-ai/fullsend/pull/8733)). That means
writing a rule for the events they want to keep. The same `agents[].trigger`
setting has no effect on Code or Fix. GitLab uses its own routing rules
([ADR 0067](0067-gitlab-cron-polling-event-dispatch.md)).

We want teams to choose which requests reach each agent without writing CEL.

## Decision

We add `trigger_modes` to each agent entry so teams can control commands,
human activity and bot activity independently.

```yaml
agents:
  - name: review
    trigger_modes:
      manual: true
      human: false
      bot: false
```

A command that asks an agent to run counts only as `manual`. With
`manual: false`, a person's `/fs-review` stays blocked even if `human` is on.

For automatic events, each adapter uses the provider's record of the change
to identify who made it. Dispatch reads `actor.kind` (`human` or `bot`) from
the [normalized event](../normative/normalized-event/v1/README.md). Checking
whether a bot has a registered role is a separate authorization step.

> Suppose a person opens a pull request from a fork and a bot marks it
> ready for review. If the [GitHub adapter](../normative/normalized-event/v1/README.md#actor-role-mapping-github)
> verifies that the bot made that change, dispatch checks `bot`. CEL and
> authorization still use the PR author as `actor`.

When only one of `human` and `bot` is on, dispatch skips the run if the
adapter cannot verify who made that change or reliably classify the account.
The issue or PR author's identity alone is insufficient. With both modes on,
the existing routing and authorization rules apply unchanged. With both off,
dispatch skips all automatic events.

For example, when Triage adds [`fs:code:ready`](0103-default-agent-label-naming-convention.md)
to an issue a person opened, Code sees a bot event. If a maintainer adds the
same label, Code sees a human event.

Each boolean inherits independently across configuration layers. All three
default to `true`, which preserves the agent's existing routes. Setting a mode
to `false` blocks those requests. Setting it back to `true` lifts the block.
For example, `bot: true` on Prioritize leaves its command-only trigger intact.

Dispatch enforces the mode for built-in and custom agents, including fallback
routes. A [CEL trigger](0061-harness-cel-dispatch.md) must still match wherever
one applies. A match cannot override a disabled mode. Existing
[authorization checks](0054-require-authorization-on-all-agent-dispatch-paths.md),
[bot identity rules](0107-bot-identity-resolution-for-dispatch-authorization.md)
and agent-specific restrictions still apply. A stop command such as
`/fs-fix-stop` remains available even when manual runs are off.

## Forge scope

> This section describes the intended scope. See
> [Turning routes on or off](../guides/user/customizing-agents.md#turning-routes-on-or-off)
> for current platform support.

- GitHub applies the check to built-in jobs and custom harness dispatch.
- GitLab applies it to both polled events and webhooks.
- Forgejo follows the same rule wherever it dispatches a supported event.
- On trackers that accept requests only by label, the actor who adds the
  label determines the mode. Enabling `manual` adds no command support.

## Consequences

- A repository can change one mode without copying the other trigger rules.
- Disabling bot events on Code also blocks handoffs from Triage.
- Teams still need CEL to distinguish two events in the same mode.
- Direct CLI runs and [scheduled evaluations without an event](0098-entity-first-harness-evaluation.md)
  stay outside these controls.
