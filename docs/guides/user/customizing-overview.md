# Customizing Agents

Fullsend agents work out of the box, but most teams want to tailor them — add
coding conventions, domain knowledge, extra skills, or entirely new agent
roles. This page lists every customization approach from lightest to heaviest
so you can pick the right one.

## Quick decision guide

| Goal | Approach | Effort |
|------|----------|--------|
| Teach agents your coding style, test commands, or architecture rules | [AGENTS.md](#agentsmd) | Low |
| Give an agent domain-specific knowledge or a new capability | [Skills](#skills) | Low |
| Change a setting of an existing agent's harness, such as a timeout, the image or a variable it declares | [The `harness:` block](#harness-configuration) | Low |
| Add env vars to an existing agent, or keep its changes in a harness file | [Harness configuration](#harness-configuration) | Medium |
| Build a completely new agent with its own trigger, scripts, and schema | [Bring Your Own Agent](#bring-your-own-agent) | Medium with `fullsend agent new`, high by hand |

Start at the top and move down only when a lighter option doesn't cover your
needs. Most teams only need AGENTS.md and perhaps a skill or two.

## AGENTS.md

The simplest way to influence agent behavior. Commit an `AGENTS.md` file with
conventions that apply to all contributors, human and agent alike. Every agent
reads it automatically, with no fullsend configuration changes.

**Best for:** coding conventions, test commands, architecture rules, domain
context.

**Guide:** [Configuring with AGENTS.md](customizing-with-agents-md.md)

## Skills

Skills are self-contained markdown documents that teach an agent how to
perform a specific task, such as a linting rule, a deployment checklist, or a
customer data source. Commit them to your repo to extend what agents know
without changing any fullsend configuration.

**Best for:** agent-specific domain knowledge, helper scripts, extension
points, replacing built-in skills.

**Guide:** [Configuring with Skills](customizing-with-skills.md)

## Harness configuration

To change a setting of an existing agent's harness, such as its timeout,
sandbox image, skills or a variable it declares, set it in the `harness:`
block of the agent's entry in `config.yaml`. The agent keeps getting
upstream updates. See the
[config reference](../../reference/config-reference.md#agents).

```yaml
agents:
  - name: code
    harness:
      timeout_minutes: 90
      env:
        sandbox:
          TIMEOUT_SECONDS: "5400"
```

The code, fix and review skills read their time limit from
`TIMEOUT_SECONDS`, in seconds. Change it together with `timeout_minutes`.

The block cannot add an environment variable. For that, or to keep the
changes in a harness file, use `base:` harness composition. Create a thin
harness that inherits from the upstream agent and overrides only what
differs:

```yaml
# .fullsend/harness/code.yaml
base: https://raw.githubusercontent.com/fullsend-ai/agents/<sha>/harness/code.yaml#sha256=abc...

model: sonnet
timeout_minutes: 45
skills:
  - skills/my-custom-linting
env:
  sandbox:
    JIRA_PROJECT: "MYPROJ"
```

Most scalars follow "child wins", but `max_cost_usd` merges by presence, not
value: an absent field inherits the base's cap, while an explicit `0`
overrides it with *unlimited*. See [Configuring Agent Behavior](customizing-agents.md#what-you-can-override).

Register the agent in `.fullsend/config.yaml`:

```yaml
agents:
  - name: code
    source: harness/code.yaml
```

**Best for:** changing model or timeout, adding environment variables,
adding skills via harness, extending the sandbox image, disabling agents.

**Guides:**
- [Configuring Agent Behavior](customizing-agents.md) — harness
  composition, status notifications, disabling agents, [GitHub Packages](customizing-agents.md#private-registries-and-github-packages)
- [Harness Field Reference](../../reference/harness-reference.md) — complete field reference,
  merge rules, and advanced configuration

## Bring Your Own Agent

When you need a completely new agent — with its own trigger, scripts, and
output schema — start with the generator:

```bash
fullsend agent new my-agent --role triage
```

It writes the files below, registers the agent in `config.yaml`, and checks
that the result loads. You then edit `agents/my-agent.md`, the instructions the
agent follows; everything else is ready to run. See
[`fullsend agent new`](../../cli/agent.md#agent-new) for the flags and the role
table, and [Bring Your Own Agent](bring-your-own-agent.md) for a validated
walkthrough.

```
.fullsend/
  harness/my-agent.yaml         # Execution config, including the trigger
  agents/my-agent.md            # Agent prompt — the file you edit
  schemas/my-agent-result.schema.json  # What the agent must produce
  scripts/post-my-agent.sh      # Posts the result as a comment
  policies/base.yaml            # Sandbox policy (written when absent)
```

The harness's `providers:` list is bare builtin names (`vertex-ai`,
`github-ro` for `triage`) that resolve against fullsend's own embedded
provider definitions and profiles, so no `providers/` or `profiles/` files
are written. The provider pair depends on `--role`; see the [role
table](../../cli/agent.md#roles) for the others.

The agent runs automatically when matching events arrive. It runs on the
hosted mint as long as it keeps a built-in `role:`; a distinct GitHub App
identity requires your own mint (see
[Custom Agent Identity](custom-agent-identity.md)).

**Best for:** entirely new agent roles, custom triggers, specialized
output schemas.

**Guide:** [Bring Your Own Agent](bring-your-own-agent.md)

## See also

- [Default, derived, and custom agents](default-vs-custom.md) — when does configuration cross into custom agent territory?
- [Escalation ladder](escalation-ladder.md) — prove-it path before deriving or replacing a core agent
- [OWNERS file authorization](owners-file-authorization.md) — control who can trigger agents via Prow-style OWNERS files
- [Bugfix Workflow](bugfix-workflow.md) — how agents work together end to end
