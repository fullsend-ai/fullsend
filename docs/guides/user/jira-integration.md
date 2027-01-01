# Jira Integration

> **Pre-alpha.** This feature is under active development and not ready for general use. If you're reading this, you're probably helping build it — thank you. Expect rough edges, breaking changes, and missing pieces.

Connect fullsend to a Jira project so that Jira issue activity, such as an
added label, starts the same agents that run on GitHub and GitLab. On Jira, a
person asks for an agent by adding a label, not by commenting. See [Ask for an
agent with a label](#ask-for-an-agent-with-a-label).

> [!WARNING]
> **Connect a private Jira project to a private repository.** A public
> repository can expose private Jira data through its workflow artifacts,
> pull requests, commits, and logs.
>
> An agent run that starts from a Jira issue reads the issue's title,
> description, comments, and other fields, including custom fields. By
> default, the run artifact holds files that record what the agent read: the
> raw conversation stream (`output.jsonl`), the agent transcripts
> (`transcripts/*.jsonl`), the agent CLI's stderr (`agent-stderr.log`, plain
> text, written only at progress level `quiet`), and, when content capture is on,
> `run-telemetry.jsonl`.
>
> - On a public GitHub repository, any signed-in GitHub user can download the
>   artifact until it expires.
> - A public GitLab project can expose its job artifacts in the same way.
> - The output scan masks secret values. It does not remove customer names,
>   personal data, or other private text.
> - Agents can also quote Jira text in pull requests, commits, and workflow
>   logs on the code host. No artifact setting covers these.
>
> To keep the conversation out of the artifact, set
> `artifacts.by_source.jira: metadata` or `none`. See [Public repos and
> private data](#public-repos-and-private-data) and [Run artifacts and
> private data](run-artifacts-and-private-data.md). For the wider risk, see
> [Private Jira projects need a private
> repository](../infrastructure/private-repositories.md#private-jira-projects-need-a-private-repository).

## Ask for an agent with a label

On Jira, a person asks for an agent by adding a label to an issue, for
example `fs:triage:ready` for the triage agent or `fs:code:ready` for the
code agent. Triage also starts by itself when a person with triage access
or above opens or edits an issue. See
[ADR 0096](../../ADRs/0096-request-agents-on-jira-by-label-only.md).

Comments do not start agents on Jira, whether the code is hosted on GitHub or
GitLab. This holds for every comment, new or edited:

- A typed command such as `/fs-code` or `/fs-triage` starts nothing.
- A custom agent's `trigger:` rule that reads comment text starts nothing.

A comment stays part of the issue. An agent reads the issue's comments when
it runs, so a comment can still give the agent context.

GitHub and GitLab issues, pull requests and merge requests keep both ways to
ask: typed commands such as `/fs-code` and labels start agents there.

On Jira, a run removes the label that started it (see
[The label that asks for a run comes off](#the-label-that-asks-for-a-run-comes-off)),
so to ask again, add the label again. The person who adds the label must be
allowed to ask for that agent. See
[Actor role resolution](#actor-role-resolution).

> **Upgrading:** typed commands no longer start agents from Jira issues.
>
> - A repository or custom agent that relies on typed commands on Jira needs
>   a label trigger before it upgrades. The built-in triage and code agents
>   match `fs:triage:ready` and `fs:code:ready` (see step 6 of the
>   [Setup overview](#setup-overview)). A custom agent needs a harness
>   `trigger:` that matches an added label. For an example, see
>   [Letting the assignee start Code](#letting-the-assignee-start-code).
> - `/fs-code --force` is not available from a Jira issue. When the code
>   agent skips a run because a person's pull request is open, close that
>   pull request and ask again. When it skips because the issue has child
>   issues, ask for the code agent on the child issues instead. See
>   [If the code agent skips the run](#if-the-code-agent-skips-the-run).
> - `/fs-triage` no longer overrides a skip label such as `skip-triage` on
>   Jira. To triage such an issue, remove every skip label from it, then add
>   `fs:triage:ready`, removing it first if it is still on the issue.
> - A comment an agent posts on a Jira issue can still say to type
>   `/fs-code`, `/fs-code --force` or `/fs-triage`, for example one posted
>   before the upgrade. On Jira, add the label instead. A harness registered
>   with `source:` or composed with `base:` pins a fullsend-ai/agents commit
>   and posts that commit's texts until you re-pin it with
>   `fullsend agent update <name>`.
> - When triage promotes an issue, it adds `fs:code:ready` from the poller's
>   own account, and that label can start the code agent (see
>   [Labels that bots add](#labels-that-bots-add)). If other repositories
>   poll the issue, see [Multi-repo polling](#multi-repo-polling).

## Setup overview

1. **Create a dedicated Jira account** for fullsend and choose an API token
   or an OAuth 2.0 client credential. Store it as a GitHub Actions secret or
   GitLab CI/CD variable. `repos install` manages these credentials on either
   forge. See [Credential setup](#credential-setup), [Use a dedicated account
   for the poller](#use-a-dedicated-account-for-the-poller), and [Use OAuth
   2.0 client credentials](#use-oauth-20-client-credentials-for-a-service-account).
2. **Grant it the minimum Jira permissions** in the target project, usually
   through the **Developers** project role. The poller needs Browse
   Projects, Edit Issues, Add Comments, and Edit Own Comments to operate on
   issues and write the entity properties it uses for its write-access
   check and checkpoint. Then choose how Jira users are authorized:
   - **Recommended:** list who may trigger agents under a `jira` provider in
     `.fullsend/config.yaml`. The poller account then also needs the
     Browse users and groups global permission, but only if the lists name
     groups.
   - **Project roles:** with no `jira` entry, every Jira event but a comment is
     authorized by the actor's Jira project role. Reading project roles needs
     the **Administrators** project role (Administer Projects). A `jira` entry
     that does not select `labels: project_roles` never reads them. With
     `labels: project_roles`, label-added events go through project roles,
     and with no lists every event but a comment does. See
     [Keeping project roles](#keeping-project-roles-as-today).

   With no `jira` entry, label-added events also go through project roles, so
   the poller needs Administer Projects. A `jira` entry (default
   `labels: jira_editors`) authorizes them by Edit Issues instead. See
   [Actor role resolution](#actor-role-resolution).
3. **Install fullsend** in the GitHub repository that will run the agents (`fullsend github setup`). See [Configuring GitHub](../getting-started/configuring-github.md) and [Prerequisites](#prerequisites).
4. **Configure the Jira site and project** under `tracker.jira` in
   `.fullsend/config.yaml`: set `base_url`, `project`, and
   `poll.enabled: true`, plus `poll.query` if you want a narrower candidate
   set. The poller reads these settings only from the config. See
   [Custom JQL](#custom-jql). Fullsend translates this block in memory into
   `connections.jira` and the `jira` entity source. Do not add
   [`entity_sources`](../../reference/config-reference.md#entity_sources) or
   entity connections alongside `tracker`: a configuration that combines
   them fails validation. You can instead declare `connections.jira` and a
   Jira entity source directly, without `tracker`. The poller uses the job's
   default Jira credentials for `connections.jira`, whether it is declared or
   translated, and refuses sources on Jira connections with any other name.
   `fullsend repos install` manages the scheduled workflow from effective Jira
   discovery: `tracker.jira.poll.enabled`, or a Jira entity source with
   `discovery` enabled (the default). The poller is an event poller, so a
   Jira source does not need an `agents[].entities` binding; set
   `discovery: false` on a source it must not poll. Install rejects discovery through
   a Jira connection other than `connections.jira` before any write.
5. **Run `fullsend repos install`** with either `--jira-token` (and optional
   `--jira-email`) or `--jira-client-id` and `--jira-client-secret`. On GitHub,
   install writes the scheduled workflow; on GitLab, it creates the pipeline
   schedule. See [Scheduled workflow](#scheduled-workflow) and
   [GitLab runtime](#gitlab-runtime).
6. **Check which agents handle Jira events.** A fresh install needs no
   `agents:` entries. Each poll run considers the following agents:

   - The built-in triage and code agents, unless `agents:` in
     `.fullsend/config.yaml` disables one with `enabled: false`. Review, fix,
     retro and prioritize are never dispatched from Jira, so the poller does
     not fetch them and one that is unavailable cannot fail a poll run. When
     the config sets `roles:` (or setup ran with `--agents`), only the
     built-in agents those roles select are considered: for example
     `roles: [triage]` leaves out code, `coder` selects code, and an explicit
     `roles: []` selects no built-in agent. An agent a role does not select is
     never fetched.
     The poller resolves it the same way
     `fullsend run` does: from the `fullsend-ai/agents` release tag that
     matches the fullsend release you run, or from `main` for a development
     build. It reads the commit that ref points to at the start of the run.
     Authentication uses the same token sources as `fullsend run`, in order:
     `GH_TOKEN`, `GITHUB_TOKEN`, then `gh auth`. The shipped GitHub workflow
     passes its read-only job token to the poll step as `GH_TOKEN`. On GitLab,
     supply `GITHUB_TOKEN` as a CI/CD variable (see
     [GitLab requirements](#requirements)). With no token, the ref is resolved
     through git's smart-HTTP protocol (the ref advertisement `git ls-remote`
     reads), which is not subject to GitHub's unauthenticated API rate limit
     shared with other jobs using the same public IP address; the REST API is
     tried only if that fails. With a token, the REST API is tried first and
     git's protocol is the fallback, for example when the rate limit is
     exhausted. Both lookups share a 30-second budget and never wait for a
     rate limit to reset. If neither resolves the ref in that time, the poll
     fails before checkpoints advance.
   - Every agent registered under `agents:` with a `source:` harness. An
     entry with a `source:` that has a built-in agent's name replaces that
     built-in.

   An `agents:` entry without a `source:` only tunes a built-in agent. Two
   examples are `- name: triage` with `runtime: claude`, and an entry with a
   `harness:` block. The built-in agent still dispatches from Jira, and the
   entry's settings apply. Each agent is considered once.

   The poller dispatches an agent only when its harness `trigger:` CEL
   expression matches the Jira event, and produces zero dispatches for a
   harness with no trigger, its own or inherited. The built-in triage and
   code harnesses ship triggers that match Jira events, so they need no
   extra configuration:

   | Built-in agent | Jira events its trigger matches | From |
   |---|---|---|
   | triage | The `fs:triage:ready` label being added, or a human opening or editing an issue | The agents release that follows v0.49.0 |
   | code | The `fs:code:ready` label being added | The agents release that follows v0.52.0 ([agents#1842](https://github.com/fullsend-ai/agents/pull/1842)) |

   The versions above introduced the routes with the legacy names
   `ready-for-triage` and `ready-to-code`. Canonical `fs:*` names require
   the compatibility readers described in [Migrating agent labels](migrating-agent-labels.md).
   Both names remain accepted after that upgrade.

   A comment starts no agent on Jira, typed command or not. See
   [Ask for an agent with a label](#ask-for-an-agent-with-a-label).
   The actor still needs the role the agent requires. See
   [Actor role resolution](#actor-role-resolution). The built-in prioritize
   agent is not dispatched from Jira, because prioritize has no Jira support
   yet ([#2266](https://github.com/fullsend-ai/fullsend/issues/2266)). Review,
   fix and retro do not run from Jira events either: see
   [How it works](#how-it-works). An agent you register with a `source:` is
   considered whatever its name, so a custom harness with a valid Jira
   `trigger:` still dispatches.

   To stop a built-in agent from dispatching, add an `agents:` entry with
   its name and `enabled: false`. This disables the agent on the code host
   as well, not only for Jira. If the poller cannot fetch the triage or code
   built-in harness, for example because `allowed_remote_resources` leaves out
   the agents repository or the lookup is refused, it logs an error for that
   agent and the poll run fails. To poll with no access to the agents
   repository, register triage and code with a `source:` (a custom source
   replaces the built-in, which is then not fetched). The
   same holds when it cannot resolve or load any other selected, enabled
   agent. The failure happens before any checkpoint advances, so the next
   run tries again. When a cycle serves issues and dispatches nothing, and
   no agent matches a label that a person added to them, it logs a
   `jira-poll: served N issue(s) but no agent matched` warning, unless
   [`kill_switch`](../../reference/config-reference.md#kill_switch) is
   `true`. Label removals, labels that bots add and comments, typed commands
   included, never trigger it. That warning names each event and the agents
   considered. See [Troubleshooting](#troubleshooting).

   If your built-in agents are pinned to an earlier agents release, or for a
   custom agent, add a `trigger:` to a harness YAML file registered via
   `config.yaml`'s `agents[].source` (see [Configuring agent
   behavior](customizing-agents.md#configuration-with-base-composition)). To
   use the built-in triggers instead, move to the release listed above. Re-pin
   a harness registered with `source:` or composed with `base:` with
   `fullsend agent update <name>`. The
   poller reads only the harness `trigger:`. For a custom agent, that includes
   a `trigger` in the `harness:` block of its `agents:` entry. On a built-in
   agent the block's trigger is not evaluated. A `trigger` set directly on an
   `agents:` entry in `config.yaml` does not affect the poller: that field
   decides routing for the
   built-in review, retro, triage and prioritize agents on GitHub only
   ([Choosing when review runs](customizing-agents.md#choosing-when-review-runs),
   [Choosing when retro runs](customizing-agents.md#choosing-when-retro-runs),
   [Choosing when triage and prioritize
   run](customizing-agents.md#choosing-when-triage-and-prioritize-run)).
   See [CEL Triggers Reference](cel-triggers-reference.md).

   > [!WARNING]
   > A harness you registered with `source:` that points at a default
   > harness, or composes it with `base:`, and sets no trigger of its own
   > inherits the default trigger when you re-pin its ref to a release that
   > ships one. For code (from the agents release that follows v0.52.0), an
   > added `fs:code:ready` label on a Jira issue then dispatches it. For
   > triage (from the agents release that follows v0.49.0), every Jira issue
   > that a person with triage access or above opens or edits dispatches
   > triage, not only an added `fs:triage:ready` label, and on GitHub an
   > entry registered under another name, such
   > as `my-triage`, is dispatched on every issue a person opens or edits.
   > Set your own trigger to keep a narrower one.
   > On Jira, an issue opener or editor gets triage access or above from the
   > project roles when there is no `jira` entry (or `labels: project_roles`
   > with no lists), or from the `jira` authorization lists when there is
   > one. Any other `jira` entry that sets no `write` or `triage` list leaves
   > opened and edited events unresolved, so they do not dispatch. See [Actor role resolution](#actor-role-resolution).

## How it works

A scheduled GitHub Actions workflow runs `fullsend poll --input-driver jira-poll` on a cron. For a GitLab project, a scheduled GitLab CI job runs it with `--target-forge gitlab` instead (see [GitLab runtime](#gitlab-runtime)). Each cycle:

1. Queries Jira for recently updated issues in your project.
2. Detects new comments and label changes since the last poll.
3. Drops the comments, since on Jira a comment starts no agent, and converts
   each other change to a [NormalizedEvent](../../normative/normalized-event/v1/) — the forge-neutral event struct that all input drivers (GitHub, GitLab, Jira) produce.
4. Routes through the standard agent routing rules. One poll cycle starts at most
   one run per agent for an issue, even when several changes match that agent.
5. On GitHub, sends each dispatch record as a `workflow_dispatch` event.
   The run it starts checks the record and starts the agent. On the
   [matrix path](#scheduled-workflow), the poll writes the records for the
   workflow's dispatch job. For a GitLab target, the poll starts the
   agent pipelines directly.

For architectural details on the polling protocol, see [Architecture](../../architecture.md#agent-dispatch-and-coordination-layer).

On Jira, these actions start the built-in agents (see
[Ask for an agent with a label](#ask-for-an-agent-with-a-label)):

| Jira action | Agent triggered |
|---|---|
| Label `fs:triage:ready` added | triage |
| A person with triage access or above opens or edits an issue | triage |
| Label `fs:code:ready` added | code |

After the code agent has opened a pull request or merge request, see
[Changing direction after a pull request
exists](#changing-direction-after-a-pull-request-exists) before you ask for
the code agent again.

The built-in triage and code agents read the Jira issue and its comments
through the read-only [`jira` provider](#read-only-jira-access-from-the-sandbox-jira-provider) when they run. So every
comment on the issue reaches them as part of the issue context, even though
no comment starts a run.

`review`, `fix`, and `retro` do not run from Jira events: per the
[jira-poll adapter spec](../../normative/normalized-event/v1/jira-poll-adapter.md#state),
those stages are change-proposal-scoped (they act on an existing PR) and
harness CEL triggers for them MUST require
`entity.kind == 'change_proposal'`, which a Jira issue event never has.

### How the poller recognizes bots

Comments and changelog entries from the **authenticated poller account** are
classified as `actor.kind: bot`. The poller learns that identity from Jira's
`/myself` endpoint during the auth preflight, so a dedicated regular
Atlassian account (plain display name, `accountType: atlassian`) is
recognized without renaming it or adding display-name heuristics. Of that
account's changes, only a label it adds can start an agent (see
[Labels that bots add](#labels-that-bots-add)). When that account posts a
triage comment, removes a label or updates a run's status, the poller
ignores the change and advances the issue's checkpoint past it.

The poller also classifies an actor as a bot, and drops its events, when
either of these holds:

- The actor's Jira account type is `app`.
- The actor's display name, compared case-insensitively, ends in `bot` or
  `automation` as a separate word, or starts with `Automation for `. A
  separate word follows a space, hyphen, underscore or `[`, and may be
  followed by a closing `]`. `Release Bot`, `ci-bot`, `[automation]` and
  Atlassian's `Automation for Jira` match. `Dependabot` and `Marbot` do not.
  A person whose display name matches is treated as a bot too, so their
  label changes, and the issues they open or edit, do not dispatch.

A label that such an actor adds can still start an agent when the `jira`
entry lists the actor's account ID. See
[Labels that bots add](#labels-that-bots-add).

### Labels that bots add

A label that a bot adds can start an agent only when the poller's own account
added it, or an account that the repository's `jira` entry lists by account ID
([ADR 0172](../../ADRs/0172-let-bot-added-labels-start-agents-on-jira.md)).
This is how one agent hands work to another. When triage promotes an issue,
it adds `fs:code:ready` from the poller's account, and the next poll starts
the code agent if the rules below allow it. A bot's other changes, such as a
comment, an edit or a label removal, start nothing.

The `labels:` rule of the `jira` entry decides which agents such a label may
start, as it does for a person (see
[Actor role resolution](#actor-role-resolution)):

- `labels: jira_editors`, the default for an entry: the label can start any
  agent whose trigger matches it. The list that names the account does not
  matter, so an account listed under `triage` can start the code agent too.
- `labels: allowlist`: an account entry must give the account the role that
  the agent requires. A listed group that holds the account does not count.
  To let triage start the code agent, list the poller's account ID under
  `write`.
- `labels: project_roles`, or no `jira` entry: the account needs a project
  role that the agent accepts, as a person does. A listed account still takes
  its role from the project.

The label starts only the agents that the account may start. When the
account may start none of the agents whose triggers match the label, nothing
starts and the label stays on the issue. Unlike a person's request, fullsend
does not remove the label or log a warning.

To let another bot start agents, such as the actor of a Jira Automation rule
or an installed app, list its account ID under `write` or `triage`. A listed
group that holds it does not count. Jira records the rule's actor, not the
person whose action ran the rule, as the author of the rule's changes. So
once you list the actor, anyone who can make the rule run, for example by
creating, commenting on or moving an issue, can start agents through it.
Every rule that runs as Jira's default actor, Automation for Jira, writes as
that one account. Listing it lets every such rule start agents, including
rules that someone adds or edits later. Do not run a rule as the poller's own
account. The poller takes that rule's labels as its own, so anyone who can
make the rule run can start the agents that the poller's labels may start.

Listing an account does not make the poller treat it as a bot. The poller
treats an account that matches none of the
[bot rules](#how-the-poller-recognizes-bots) as a person, listed or not. One
example is an ordinary user account that a Jira Automation rule runs as. A
listed group can give such an account a role. A label from it that asks
only for agents it may not start comes off with a warning. Its labels do not
count toward the limit below. Under `labels: jira_editors`, its labels start
agents without being listed. For a firm boundary, use `labels: allowlist` or
`labels: project_roles`.

Adding a list for a bot also changes what decides people's events. With no
`jira` entry, or with `labels: project_roles`, the lists then decide every
event except label additions and comments, such as an issue being opened or
edited, so list everyone who should still start agents that way (see
[Keeping project roles as today](#keeping-project-roles-as-today)). A new
entry also applies `labels: jira_editors` to label additions unless it sets
another `labels:` value.

At most 10 labels that bots add to one issue in 24 hours can start agents.
The limit counts every label that the poller's account adds, and every label
that a listed account the poller treats as a bot adds, even one that no
trigger matches, such as `fs:triage:needs-info` or the
[run label](#tracking-runs-with-an-optional-label). So an issue that triage
runs on many times in a day can reach the limit without a loop. The poller
counts them from the issue's history. Past the limit, a label that a bot adds
starts no agent and stays on the issue, and the poll log shows
`WARNING: <KEY>: label "<label>" that a bot added starts no agent: <N> bot label additions on the issue in the 24 hours up to it, over the limit of 10; the label stays on the issue`.
Only time restores the limit: each addition stops counting 24 hours after it
was made. Labels that a bot adds in one change count together, so a change
that would cross the limit starts nothing. A person's labels do not count
toward the limit and still start agents.

**Avoid loops.** Fullsend removes the label that asks for a run as the run
starts (see
[The label that asks for a run comes off](#the-label-that-asks-for-a-run-comes-off)).
So an agent that adds its own trigger label starts itself again, and two
agents that add each other's trigger labels start each other in turn. Write
each harness `trigger:` so that it matches no label that its own agent adds,
and no label that an agent it hands work to adds. The limit above stops a
loop on one issue only after 10 additions. Removing the label does not stop a
loop. To stop one, remove the trigger or the agent from the configuration,
and cancel the runs that already started. The poller's account adds the run
label too, so keep it out of every trigger.

**Issue text is untrusted.** An agent that reads an issue and adds a label
gives the issue's author an indirect way to start the next agent. The label
asks only for the agents whose triggers match it, and the next agent treats
the issue's text as untrusted, as the first one did.

To start an agent only from a label that a person adds, override its harness
`trigger` and add `event.actor.kind == "human"` to the label clause. For the
code agent:

```yaml
base: https://raw.githubusercontent.com/fullsend-ai/agents/<sha>/harness/code.yaml#sha256=abc...

trigger: >
  event.entity.kind == "work_item"
    && !has(event.entity.linked_change_proposal)
    && event.source.system in ["github", "gitlab", "jira"]
    && ((event.transition.kind == "comment_added"
        && has(event.transition.comment.command)
        && event.transition.comment.command == "/fs-code"
        && event.actor.kind == "human")
      || (event.transition.kind == "label_changed"
        && event.transition.label.name in ["ready-to-code", "fs:code:ready"]
        && event.transition.label.action == "added"
        && event.actor.kind == "human"))
```

An override's `trigger` replaces the whole built-in trigger, so the example
repeats the built-in code trigger and adds `event.actor.kind == "human"` to
its label clause. Register the override as
[Letting the assignee start Code](#letting-the-assignee-start-code) shows.

> **Upgrading:** labels that the poller's own account adds now start agents.
>
> - **Who is affected:** repositories with no `jira` entry, or with
>   `labels: jira_editors` or `labels: project_roles`. With no entry or
>   `labels: project_roles`, the change applies when the poller's account
>   holds a project role that the agent accepts. Triage then starts the code
>   agent by itself when it promotes an issue. Under `labels: allowlist`, the
>   poller's labels start agents only once an account entry lists its account
>   ID, though the poll log can show the limit warning for them before that.
>   A `jira` entry that already lists a bot's account ID lets that bot's
>   labels start agents too.
> - **Before you upgrade:** check each harness `trigger:` that matches a label
>   on Jira. A trigger that matches a label its own agent adds starts its
>   agent again and again, and one that matches the run label starts its
>   agent once more. To keep the code agent waiting for a person, use the
>   override above.
> - **Triage's comments:** when triage promotes an issue, its comment on Jira
>   can still say to add `fs:code:ready`, and after a split, to add
>   `fs:triage:ready` to each new issue, though triage has added that label
>   itself. Where the poller's labels start agents, check the newest
>   run-status comment on the issue that would get the label before you add
>   it. On a new issue from a split, one that starts with
>   `🤖 Triage · Started` or `🤖 Finished Triage` means triage has already
>   started there. For `fs:code:ready`, see
>   [Check whether a code run has ended](#check-whether-a-code-run-has-ended).
> - **One Jira account for several repositories:** each repository that polls
>   an issue now starts agents from the labels that any of them adds. See
>   [Multi-repo polling](#multi-repo-polling).

### Route by issue type

Jira events include the issue's current type in `event.state.issue_type`,
with `id`, `name`, and `is_subtask` fields. Add a condition to an agent's harness
`trigger:` to route by type, for example:

```yaml
trigger: >-
  event.source.system == 'jira' &&
  event.transition.kind == 'opened' &&
  has(event.state.issue_type) &&
  event.state.issue_type.name == 'Bug'
```

Use `id` for an identifier that survives renames within your Jira instance,
or `name` for readable rules using your project's type names. `is_subtask` is a
boolean. The object is omitted when Jira does not return an issue type, so
guard access with `has()`. No additional configuration is required.

The type comes from the current issue snapshot for every emitted event;
it is not a historical type or an issue-type-change event. Changing only
an issue's type does not currently emit a routable event. Use
[`poll.query`](#custom-jql) instead when you want to filter which issue types
the entire poller considers.

### Use a dedicated account for the poller

Give the poller a Jira account of its own, rather than a person's API token.
Today that means a dedicated non-human account: a regular Atlassian user
account (often called a bot account) created for fullsend, with its own email
and API token. It is not an Atlassian-managed service account. Those
authenticate through `api.atlassian.com` with scoped API tokens. Fullsend's
shared Jira client supports scoped tokens through the API gateway. It uses
`FULLSEND_JIRA_TOKEN`, plus `FULLSEND_JIRA_EMAIL` for a bot user, or no email
for a service account (see the
[Config Reference](../../reference/config-reference.md#trackerjira-connection-and-polling-settings)).
The poller, `fullsend issues` commands, run-status notifications, and
`fullsend reconcile-status` use that shared client. They accept either
`FULLSEND_JIRA_TOKEN` and optional `FULLSEND_JIRA_EMAIL`, or
`FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET`. The built-in
triage and code agents accept the same two credential sets, both to write
agent results and for the sandbox's read-only Jira access. For how the
repository secrets reach Jira-consuming
agent runs, see [Jira repository secrets in agent
runs](#jira-repository-secrets-in-agent-runs).
The Jira-aware harness integration is tracked in
[agents#1900](https://github.com/fullsend-ai/agents/issues/1900).

### Use OAuth 2.0 client credentials for a service account

An Atlassian-managed service account can have an OAuth 2.0 credential (a
client ID and client secret) instead of an API token. Set them as the
`FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET` repository secrets
in place of `FULLSEND_JIRA_TOKEN`. Fullsend exchanges them with the
`client_credentials` grant at `https://auth.atlassian.com/oauth/token` for a
Bearer access token, which is valid for 60 minutes. The token is cached and
refreshed before it expires, or once when Jira answers 401. Requests still go
through the `tracker.jira.api_url` gateway
(`/ex/jira/{cloudId}/rest/api/3/...`). The poller, `fullsend issues`,
run-status notifications, and `fullsend reconcile-status` all accept them.

The two credential types are mutually exclusive:

- Setting `FULLSEND_JIRA_TOKEN` together with either client credential is an
  error. The error names the variables, never their values.
- The client ID and client secret must both be set.
- `FULLSEND_JIRA_EMAIL` applies only to a token and is rejected with client
  credentials.

`fullsend repos install --jira-client-id --jira-client-secret` writes them as
GitHub repository secrets or GitLab CI/CD variables and forwards them to the
Jira poller and Jira-originated status updates (see
[Jira polling](../../cli/repos.md#jira-polling)). GitLab requires the client
secret to meet its masking rules.

The built-in triage and code agents accept these client credentials. Their
harnesses map `FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET`, and
`fullsend run` mints the sandbox token for the `jira` provider
([fullsend-ai/agents#1926](https://github.com/fullsend-ai/agents/issues/1926)).
Grant the scopes below on the OAuth app. If issue search works but
`GET /myself` returns 401, check that the app has `read:jira-user`
or the corresponding granular scopes listed below.

#### Required OAuth 2.0 scopes

Grant the classic scope. Use a granular scope only when the app cannot take
the classic one. Jira project permissions still apply: Browse Projects and
Edit Issues are [required separately](#minimum-jira-permissions).

| Call | Classic scope | Granular scope |
|---|---|---|
| Poller preflight, `GET /rest/api/3/myself` | `read:jira-user` | `read:user:jira`, `read:application-role:jira`, `read:group:jira`, `read:avatar:jira` |
| Issue search and read | `read:jira-work` | Use the classic scope |
| Add a comment | `write:jira-work` | Use the classic scope |
| Transition an issue | `write:jira-work` | `write:issue:jira`, `write:issue.property:jira` |
| `GET /rest/api/3/issue/{issueIdOrKey}` before a label change | `read:jira-work` | `read:issue:jira`, plus the other read scopes [Atlassian lists for this call](https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-issues/#api-rest-api-3-issue-issueidorkey-get) |
| `PUT /rest/api/3/issue/{issueIdOrKey}` to add or remove a label | `write:jira-work` | `write:issue:jira` |

When a run starts, fullsend reads the issue and then edits it, to add the run
label and remove the request label. The poller sends the same two requests to
remove the label of a refused request. The poller's write-access check writes
an issue property, which `write:issue.property:jira` allows. Changing the
label needs `write:issue:jira`. A credential whose only write scope is
`write:issue.property:jira` passes the property check, leaves the refused
request's label in place, and the poll log shows a WARNING.

Scope lists: [Get current user](https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-myself/#api-rest-api-3-myself-get),
[Get issue](https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-issues/#api-rest-api-3-issue-issueidorkey-get),
[Edit issue](https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-issues/#api-rest-api-3-issue-issueidorkey-put).

Use the same Jira account for the poller, status notifications, and agent
result writes. A different account can trigger agents unless the poller
[recognizes it as a bot](#how-the-poller-recognizes-bots). If the token
belongs to a person:

- The issues that person opens or edits, and the labels they remove, never
  dispatch agents. A label they add counts as one that fullsend added, as
  [Labels that bots add](#labels-that-bots-add) describes.
- Jira history and comments cannot tell what the person did from what
  fullsend did, because both appear under the person's name.
- The poller runs with every Jira permission the person holds, not only the
  ones it needs, and stops working if the person leaves or loses access.

### The label that asks for a run comes off

When an added label starts an agent, fullsend removes that label from the
issue as the run starts, before the agent works
([ADR 0096](../../ADRs/0096-request-agents-on-jira-by-label-only.md)). This
holds whether a person or a bot added it (see
[Labels that bots add](#labels-that-bots-add)). To ask for the agent again,
add the label again, removing it first if the issue still has it.

When the person who adds the label may not start any of the agents it
matches (see [Actor role resolution](#actor-role-resolution)), fullsend
refuses the request: the poll step removes the label and logs
`WARNING: <account ID> may not start <agents>, so label "<label>" is not on <KEY>`.
Ask someone who may start that agent to add the label.

- Only that label comes off, and other labels stay. When a run starts, the
  [run label](#tracking-runs-with-an-optional-label) stays too, even when it
  has the same name.
- A run started by opening or editing an issue removes no label.
- If a harness trigger matches any added label, or any name that starts with
  a prefix, each label it matches comes off. Name each label exactly in a
  trigger, as `event.transition.label.name == "fs:code:ready"` does.
- The label comes off even when the run then stops without changes, for
  example when the code agent [skips the run](#if-the-code-agent-skips-the-run).
  Fix the cause, then add the label again.
- The poller ignores labels added by Jira apps and by accounts whose display
  names [match the bot rules](#how-the-poller-recognizes-bots), unless the
  account is the poller's own or the `jira` entry lists it by ID. Fullsend
  never refuses a label that a bot adds: when the bot may not start any agent
  that the label matches, or the per-issue limit stops it, the label stays on
  (see [Labels that bots add](#labels-that-bots-add)).
  Another repository's fullsend account can look like a person to this
  poller. See [Multi-repo polling](#multi-repo-polling).
- A label stays on when no agent's trigger matches it or when the kill
  switch is on as fullsend handles the request.
- fullsend answers only the last change of a label. If the label changes
  again after a refused request, fullsend leaves it as it is, and an add
  that comes later is a new request.
- The label of a refused request also stays on when the issue moves to a
  project the poll does not read, when the issue's history is too long to
  read in full, or when the trigger of an agent the person may start fails
  to evaluate. The poll log says why. If a trigger fails, fix it, then
  remove the label and add it again.
- If fullsend cannot remove the label, the run or the poll step logs a
  warning and carries on.
  A label left on the issue starts no second run: the poller reacts to a label
  being added, not to a label being present.

> **Upgrading:** Fullsend now removes the label that started a Jira run, and
> the label of a request it refuses.
>
> - **Who is affected:** repositories that start Jira agents by adding a
>   label.
> - **Before you upgrade fullsend:** if a harness registered with `source:`
>   or composed with `base:` pins a fullsend-ai/agents commit of the code
>   agent, re-pin it with `fullsend agent update <name>` to a version whose
>   code skill accepts a label-started Jira run without the `fs:code:ready`
>   label. Otherwise a code run can stop without changes.
> - **Shared projects.** If each issue belongs to one repository, [scope
>   each poll query](#multi-repo-polling) before upgrading. Otherwise one
>   repository can remove a label that another still needs to find the issue.
>   Upgrade all repositories that poll the same issues and
>   update any pinned code agents before any repository starts removing
>   labels. Pause polling during the upgrade if needed. The code skill in
>   `fullsend-ai/agents` v0.59.0 can stop without a commit if another repo
>   removes the legacy `ready-to-code` label and the skill sees no other
>   sign that triage finished.
>   Check that the harness sets `CODE_STARTED_BY_LABEL=true` for Jira label
>   requests and that the skill accepts that signal.
> - **Queries:** a poll query or JQL filter that selects issues by the label
>   that starts a run no longer finds an issue once its run starts or the
>   request is refused. To find issues an agent has worked on, use the
>   [run label](#tracking-runs-with-an-optional-label).

### Labels present when an issue is created

A label-added trigger, such as the code agent's `fs:code:ready`, does not fire
for an issue that was created with the label already applied. The poller
builds `label_changed` events from the issue's changelog, and Jira records no
changelog entry for labels set at creation. On an issue's first poll, the
poller instead emits a single `opened` event with the reporter as the actor
and the issue's current labels in `state.labels`. It does this only when the
issue was created within the backfill window, 24 hours by default (see
[Poll coordination](#poll-coordination)). The default triage trigger matches
that `opened` event. The default code trigger does not.

To start the code agent on such an issue, remove the `fs:code:ready` label,
then add it again. The person who re-adds the label must be allowed to ask
for the code agent, as for any other label. See
[Actor role resolution](#actor-role-resolution).

### Changing direction after a pull request exists

The code agent opened a pull request for your Jira issue, and then the plan
changed: new acceptance criteria, a narrower scope, or a different approach.
Pick the row that matches what you want. On a GitLab target, read "merge
request" for "pull request".

| You want to | Do this | Result |
|---|---|---|
| Adjust the pull request you have | Comment `/fs-fix <instruction>` on the pull request | The fix agent pushes new commits to the same pull request |
| Throw the work away and build from the edited Jira issue | Wait for the code run to end, close the pull request, then add the `fs:code:ready` label to the Jira issue again, removing it first if the issue still has it | The code agent opens one new pull request |
| Run the code agent after it skipped the run | Remove the cause of the skip, then ask again. See [If the code agent skips the run](#if-the-code-agent-skips-the-run) | The code agent runs on the issue, or on its child issues |

Do not ask for the code agent again while the pull request is still open. See
[If you rerun without closing the pull
request](#if-you-rerun-without-closing-the-pull-request) for what happens.
Editing the Jira issue can start triage again, and when triage promotes the
issue, the `fs:code:ready` label it adds asks for the code agent too (see
[Labels that bots add](#labels-that-bots-add)). To edit the issue while the
pull request is open, first make the code agent wait for a person's label,
as that section shows.

#### Adjust the pull request you have

1. Open the pull request. Its URL is in the comment the code agent posted on
   the Jira issue.
2. Comment on the pull request, not on the Jira issue:

   ```text
   /fs-fix Also reject empty names, as the updated acceptance criteria say.
   ```

3. Wait for the fix agent's new commits on the same pull request.

The fix agent reads the pull request and your comment. It does not read the
Jira issue, so it does not see an edit you made there. Restate the change in
the comment. The Jira issue shows no update for this step, because fix does
not write to Jira (see
[Where built-in agent results appear](#where-built-in-agent-results-appear)).

#### Check whether a code run has ended

On a GitHub target, a new code run for a Jira issue, including one that
triage starts by adding `fs:code:ready`, cancels an earlier code run for the
same issue, whether that run is queued or already working. The cancelled
run's work is lost. Runs of other agents, such as triage, do not
cancel it. On a GitLab target, the new run waits for the earlier one.

So before you re-add the `fs:code:ready` label, read the **newest**
run-status comment on the Jira issue. An older "Started" comment can stay on
the issue after its run has ended.

| Newest run-status comment starts with | Meaning |
|---|---|
| `🤖 Code · Started` | The run is in progress. A new code request cancels it |
| `🤖 Finished Code` | The run has ended, whatever the result |
| `🤖 Code · ⚠ Cancelled` or `🤖 Code · ❌ Terminated` | The run was stopped. It has ended |

The poller runs every five minutes, so a new run can take a few minutes to
post its first comment. A repository can also turn these comments off with
[`status_notifications`](../../reference/config-reference.md#status_notifications).
If you see no run-status comment, check the workflow run in GitHub Actions or
the pipeline in GitLab.

#### Start over with a new pull request

1. [Check that the earlier code run has
   ended](#check-whether-a-code-run-has-ended). The newest run-status comment
   on the Jira issue must not start with `🤖 Code · Started`.
2. Close the pull request.
3. On the Jira issue, add the `fs:code:ready` label. If the issue still has
   it, remove it first.
4. Wait for the code agent's comment on the Jira issue. It now carries the URL
   of the new pull request.

The new run builds from the default branch and reads the Jira issue as it is
now, including your edits. It does not carry over commits from the closed
pull request, whether the code agent, the fix agent, or you pushed them. If
the run picks the same branch name as before, it replaces the old branch.

#### If you rerun without closing the pull request

The code agent names its branch `agent/<KEY>-<short-description>`, for
example `agent/PROJ-123-reject-empty-names`. It writes the description again
on each run, so you cannot tell in advance whether a rerun reuses the branch.
With the earlier pull request still open, a rerun ends in one of three ways:

| What the rerun finds | What happens |
|---|---|
| A different branch name | The run opens a second pull request and the first stays open. The code agent's comment on the Jira issue then shows only the newer URL |
| The same branch name, and the pull request holds only the code agent's commits | The run replaces those commits with the new ones. The pull request stays open |
| The same branch name, and the pull request holds a commit by anyone else | The run fails when it pushes, and the pull request keeps its commits |

"Anyone else" covers a commit by you, a commit by the fix agent (`/fs-fix`),
a code agent commit you amended, and a merge commit that brings the pull
request up to date, such as the one GitHub's **Update branch** button adds.

When a run fails this way, the newest run-status comment on the Jira issue
starts with `🤖 Finished Code` and marks the run as failed. Neither that
comment nor the run log names the blocking commit yet
([agents#1953](https://github.com/fullsend-ai/agents/issues/1953)), so check
the pull request's commit list for a commit that is not the code agent's.

You cannot choose the outcome. To adjust the pull request, comment `/fs-fix`
on it. To start over, close the pull request, then add the `fs:code:ready` label to
the Jira issue again, removing it first if the issue still has it.

#### If the code agent skips the run

Before it starts, the code agent skips the run in two cases. Each one posts a
comment on the Jira issue:

| Comment on the Jira issue starts with | Why |
|---|---|
| `An open pull request already addresses <KEY> — skipping automated implementation.` | An open pull request written by a person names the issue key in its title or description. Pull requests written by bots, including the code agent's own, do not count |
| `<KEY> has child issues — skipping automated implementation.` | The issue has child issues, open or closed. Subtasks do not count, so an issue split into subtasks still runs |

`/fs-code --force` is not available from a Jira issue (see
[Ask for an agent with a label](#ask-for-an-agent-with-a-label)). Remove the
cause of the skip instead:

- **Open pull request by a person:** close it, or edit its title and
  description so they no longer name the issue key. Then add the
  `fs:code:ready` label to the Jira issue again, removing it first if the
  issue still has it.
- **Child issues:** ask for the code agent on the child issues instead, by
  adding `fs:code:ready` to each of them.

On GitLab, a merge request counts as bot-written when its author's username
starts with `fullsend`, or ends in `[bot]` or `_bot`.

## Event semantics — input only

The `event_type` field in dispatch records describes the Jira-side activity
that **triggered** the dispatch — it is an **input** event, not a description
of what the agent will do. It holds the event's `source.raw_type`:
`"changelog"` for a change in the issue's history, such as an added label, and
`"issue"` for a newly opened issue. When you see `event_type: "changelog"` in
`dispatches.json`, it means "the Jira issue's history recorded a change, and
that change matched a routing rule." It says nothing about the agent's output.

For a Jira-sourced run, `fullsend run` exports the tracker-independent `FULLSEND_WORK_ITEM_SOURCE` (`jira`), `FULLSEND_WORK_ITEM_KEY` (for example `PROJ-123`), and `FULLSEND_WORK_ITEM_URL` variables from the normalized event, replacing any inherited values, and clears `ISSUE_NUMBER` because a Jira key has no GitHub or GitLab issue number. The run fails closed, rather than guessing an identity, when the dispatch payload declares Jira but its key or URL is missing or malformed. Harness scripts that handle Jira work items should read the `FULLSEND_WORK_ITEM_*` variables instead of `ISSUE_NUMBER`.

### Tracking runs with an optional label

To find issues an agent has worked on using JQL, opt in to a run-start label:

```yaml
tracker:
  jira:
    base_url: https://example.atlassian.net
    project: PROJ
    run_label: fs-code-agent
```

With a [`connections.jira`](../../reference/config-reference.md#connections)
entry instead of `tracker.jira`, set the label as
`connections.jira.jira_agent_start_label`. It behaves the same way.

`tracker.jira.run_label` has no default. Omit it or set it to `""` to turn off
the run label; Jira-sourced runs log that it was skipped. A configured name
must not contain whitespace or control characters. Configuration validation
rejects invalid names. If an invalid name reaches runtime, the run label is
skipped with a warning; Jira runs and polling continue. The setting applies to
all Jira-sourced agents, so choose a role-appropriate name for your repository.

The runner adds the label alongside the start-status notification, before
sandbox setup, even when status comments are disabled. It remains on failed
or cancelled runs. Other labels stay, except the label that asked for the run
(see [The label that asks for a run comes
off](#the-label-that-asks-for-a-run-comes-off)). Adding the run label sends no
update when the issue already has it. A failed label read or write produces a
warning and does not fail the run. **Edit Issues**, already in the bot's
minimum permission set, covers the write.

Use `labels = "fs-code-agent"` in JQL to find these issues. Choose a label
that does not collide with your poll query's trigger or exclusion labels, and
that no harness `trigger:` matches. Writes use the same configured Jira
account as status comments, so the run label is a label that the poller's
own account adds. The first run on an issue adds it, so a trigger that
matches it starts its agent once more, and again whenever someone removes the
label and a later run adds it back. Each addition counts toward the
[limit on labels that bots add](#labels-that-bots-add).
The label marks that a run started, not that the agent created or merged a PR.

### Jira connection variables in agent runs

For a Jira-sourced run, `fullsend run` also sets two Jira URLs and the Jira account email before harness env expansion, so `${JIRA_BASE_URL}`, `${JIRA_API_URL}` and `${JIRA_USER_EMAIL}` in `env.runner`, `env.sandbox`, and `host_files` entries with `expand: true` resolve to them:

| Variable | Value |
|---|---|
| `JIRA_BASE_URL` | The `base_url` of `connections.jira` (or `tracker.jira.base_url`). It replaces any inherited value, such as the `JIRA_BASE_URL` repository variable or the `jira_base_url` dispatch input, so config is the only source. |
| `JIRA_API_URL` | The per-site API gateway base `{api_url}/ex/jira/{cloudId}`, with no trailing slash, where `api_url` is `connections.jira.api_url` (or `tracker.jira.api_url`; default `https://api.atlassian.com`). It is the same base fullsend's own Jira client uses, and the cloud ID is discovered the same way, from `{base_url}/_edge/tenant_info`. `fullsend` commands that the run's scripts start, such as `fullsend issues post-comment` in a post-script, reuse this cloud ID instead of looking it up again, but only when `JIRA_BASE_URL` and the gateway match the configured connection. |
| `JIRA_USER_EMAIL` | The trimmed `FULLSEND_JIRA_EMAIL`, or empty when that secret is unset or blank. A set value selects Basic auth for a bot account's token; an empty value selects Bearer auth for a service account's token. It replaces any inherited value. |

The built-in agents send Jira REST calls to `${JIRA_API_URL:-${JIRA_BASE_URL}}/rest/api/3/...`. Because `fullsend run` always sets `JIRA_API_URL` for a Jira-sourced run that starts, those calls go through the gateway, which accepts a service account's scoped token and an OAuth 2.0 access token; a bot user's classic token has been observed to work there too, though Atlassian does not promise it.

A Jira-sourced run fails closed. It stops before the sandbox starts, rather than letting agents fall back to the site URL, where a service account's credential is rejected:

| Case | Result |
|---|---|
| Discovery succeeds | The variables are set; the run continues |
| Discovery fails or times out | The run stops; the error names the site URL. A dropped connection, a timeout, a rate limit or a server error is first retried, up to five attempts within about a minute |
| `fullsend run --offline` | The run stops: the gateway address needs a network lookup |
| `connections.jira` (or `tracker.jira`) connection settings missing or invalid (for example `base_url` or `api_url` not `https`, or with credentials, a query, or a fragment) | The run stops; the URL is never printed |

Reference these variables only in a harness overlay that applies to Jira runs (`when: 'has(event.source) && event.source.system == "jira"'`). The one exception is a forge-originated overlay that files results in Jira, such as the [retro overlay](#retro-proposals-in-jira): it may reference `${JIRA_BASE_URL}`, which dispatch supplies from the repository variable or the `jira_base_url` input when either holds a non-empty value (see [Retro proposals in Jira](#retro-proposals-in-jira) for the resolve step), and may map `JIRA_USER_EMAIL` from `FULLSEND_JIRA_EMAIL` for a bot user. On that run fullsend does not set `JIRA_API_URL` or `JIRA_USER_EMAIL` itself, so an unmapped `${JIRA_API_URL}` or `${JIRA_USER_EMAIL}` stays unset. On a GitHub- or GitLab-sourced run, fullsend leaves these variables as they are, and an unset reference fails the run. The URLs and the email identify the site and the account; they are not authentication secrets. A [runner secret](../../cli/run.md#runner-secrets) (a key in `FULLSEND_GITHUB_RUNNER_SECRETS`) cannot override `JIRA_API_URL`, `JIRA_BASE_URL` or `JIRA_USER_EMAIL`.

For sandboxed use, the network profile must allow the gateway host. The built-in agents' [`jira` provider](#read-only-jira-access-from-the-sandbox-jira-provider) profile allows `api.atlassian.com`. The legacy `atlassian-cloud` profile below allows only `*.atlassian.net`, so it serves bot-user calls to the site URL only.

### Where built-in agent results appear

Starting with the agents release that follows v0.52.0
([agents#1843](https://github.com/fullsend-ai/agents/pull/1843)), the built-in
triage and code agents write their results to the Jira issue that started the
run. This works for both GitHub and GitLab code-host targets. Run-status
notifications (start, completion, and orphan reconciliation) are routed through
`tracker.Client` to the originating tracker, so the Jira issue also receives
run-status updates.

| Stage | Written to the Jira issue | Stays on the code host |
|---|---|---|
| triage | The triage comment, label and component updates, and close actions as Jira transitions | No code artifacts |
| code | A short code-stage update with the URL of the created or updated PR (GitHub target) or MR (GitLab target) | Branch, commits, PR or MR, review, and merge |

Review and fix act on pull or merge request events on the code host and do
not write to Jira. Retro also starts from a code-host event, but it can file
its proposals in Jira when the repository opts in with `FULLSEND_TRACKER=jira`;
see [Retro proposals in Jira](#retro-proposals-in-jira).

The post-scripts write to the issue at `FULLSEND_WORK_ITEM_URL`. Triage stops
before any write if `FULLSEND_WORK_ITEM_KEY` does not match that URL, or if an
explicit `FULLSEND_TRACKER` or `ISSUE_URL` points somewhere else. Code stops if
`FULLSEND_TRACKER` and `FULLSEND_WORK_ITEM_SOURCE` are both set and disagree.

- **Transitions:** triage closes issues with the Jira transition names set by
  `JIRA_DUPLICATE_TRANSITION`, `JIRA_NOT_PLANNED_TRANSITION`, and
  `JIRA_SPLIT_TRANSITION` in the triage harness's Jira overlay (by default
  `Duplicate`, `Won't Do`, and `Obsolete`). Override them in a harness if your
  Jira workflow uses different names. Custom agents can use the shared
  [`fullsend issues transition`](issues-commands.md#fullsend-issues-transition)
  command to discover and apply Jira transitions. Pass `--if-issue-type Bug,Story`
  to limit a transition to those issue types. Other issue types produce a
  successful skip without a status change or comment.
- **Updates Jira cannot apply:** triage lists them under **Not applied in
  Jira** in its comment instead of dropping them. This covers a label add for
  a label not used anywhere on the Jira site (triage does not create new
  labels), and component changes skipped because the issue's current
  components could not be read.
- **Retries:** on GitHub and Jira a re-run posts a new comment at the end of
  the thread instead of editing the earlier one (sticky comments were
  removed), so a retried job posts a second copy of the comments its first
  attempt already posted. The code-stage update and the triage comments use
  fixed or run-scoped markers (`GITHUB_RUN_ID` or `CI_PIPELINE_ID`); the
  run-scoped ones exist so a retried run can recognize its own earlier
  comment, which find-and-edit turned into an update instead of a
  duplicate. On GitLab, the triage scripts from the agents repo keep their
  find-and-edit behaviour on a re-run of the same pipeline.
- **Write failures:** a failed Jira write fails the step, so it is never
  reported as a success. For triage this covers label adds and removals,
  component updates, comments, and transitions. For code the step fails even
  though the PR or MR already exists.
- **Bot loops:** the writes authenticate with `FULLSEND_JIRA_TOKEN` and
  optional `FULLSEND_JIRA_EMAIL`, the same account the poller classifies as
  `actor.kind: bot`, so their comments, edits and label removals do not
  dispatch agents again. A label they add, such as `fs:code:ready` when
  triage promotes an issue, can start the agents whose triggers match it. See
  [Labels that bots add](#labels-that-bots-add).
- **Credentials:** the triage and code harnesses map `JIRA_TOKEN` and
  `JIRA_USER_EMAIL` in `env.runner` for runner-side scripts only, expanding
  from `FULLSEND_JIRA_TOKEN` and `FULLSEND_JIRA_EMAIL`. They also map
  `FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET`. The sandbox
  uses the built-in `jira` provider, which gives it a placeholder, not the
  real credential.

When the code agent makes no PR or MR, or the run fails, no code-stage result
is written to Jira. Run-status updates and a configured run label may already
have been applied, and the label that asked for the run may already be gone.

Custom agents can use `fullsend issues post-comment --tracker jira` to post
results back to Jira, and `fullsend issues create --tracker jira` to create
Jira issues and sub-tasks. These commands use the `tracker.Client` Jira
implementation
([#5989](https://github.com/fullsend-ai/fullsend/issues/5989)). See
[Issue commands](issues-commands.md) for usage.

## Prerequisites

- A GitHub repo with fullsend installed (`fullsend github setup` completed).
  If the Jira project is private, use a private repo. If the repo is public,
  also set `artifacts.by_source.jira`. See the
  [warning at the top of this guide](#jira-integration) and
  [Public repos and private data](#public-repos-and-private-data).
- A Jira Cloud instance. **Jira Data Center is not currently supported** — the client is hard-wired to Cloud-only APIs (REST v3, cursor-based search pagination, `groupId`-based group lookup), so requests against a Data Center instance will fail. Tracked as future work.
- A Jira API token ([Create API token](https://id.atlassian.com/manage-profile/security/api-tokens))
  for a [dedicated non-human account](#use-a-dedicated-account-for-the-poller)
  with the [minimum Jira permissions](#minimum-jira-permissions). That is
  usually the **Developers** project role. The **Administrators** role is
  needed only when project roles are used: with no `jira` entry, or with
  `labels: project_roles`.

## Credential setup

1. Open your GitHub repo's **Settings > Secrets and variables > Actions**.
2. Add the following secrets and variables:

| Secret / variable | Value |
|---|---|
| `FULLSEND_JIRA_TOKEN` | Scoped Jira API token for the poller and agent run-status updates; use instead of the client credentials below |
| `FULLSEND_JIRA_EMAIL` | Bot account's email. Set it when the token belongs to a bot account; omit it for a service account's token. It selects Basic auth (email set) or Bearer auth (unset) everywhere, including the agents' sandbox Jira reads |
| `FULLSEND_JIRA_CLIENT_ID`, `FULLSEND_JIRA_CLIENT_SECRET` | Alternative to `FULLSEND_JIRA_TOKEN`: a service account's OAuth 2.0 credential (see [Use OAuth 2.0 client credentials](#use-oauth-20-client-credentials-for-a-service-account)). The poller, the sandbox `jira` provider, and the built-in triage and code agents accept it ([fullsend-ai/agents#1926](https://github.com/fullsend-ai/agents/issues/1926)). Grant the [required OAuth scopes](#required-oauth-20-scopes) |
| `JIRA_BASE_URL` | Jira site URL used by built-in agent result-write scripts. For Jira-sourced runs, `fullsend run` replaces it with `connections.jira.base_url` (or `tracker.jira.base_url`) and also sets `JIRA_API_URL` (see [Jira connection variables in agent runs](#jira-connection-variables-in-agent-runs)) |

> **Upgrading:** Fullsend and the built-in agents no longer read the
> `JIRA_TOKEN` and `JIRA_USER_EMAIL` repository secrets.
>
> - **Who is affected:** repositories that run the built-in Jira agents, and
>   harnesses that map `${JIRA_TOKEN}` or `${JIRA_USER_EMAIL}` in
>   `env.runner`.
> - **Before you upgrade fullsend:**
>   1. Make sure `FULLSEND_JIRA_TOKEN` holds the Jira token.
>   2. If the token belongs to a bot account, set `FULLSEND_JIRA_EMAIL` to the
>      value of your `JIRA_USER_EMAIL` secret. If you skip this, the email is
>      empty, the sandbox uses Bearer auth with a bot account's token, and its
>      Jira reads fail with 401.
>   3. If a harness registered with `source:` or composed with `base:` pins a
>      fullsend-ai/agents commit, re-pin it with `fullsend agent update <name>`
>      to a version whose `jira-ro` provider reads `FULLSEND_JIRA_TOKEN`. If
>      you skip this, the old provider reads `JIRA_TOKEN`, gets an empty
>      value, and its Jira reads fail.
>   4. In your own harnesses, replace `${JIRA_TOKEN}` and `${JIRA_USER_EMAIL}`
>      in `env.runner` with `${FULLSEND_JIRA_TOKEN}` and
>      `${FULLSEND_JIRA_EMAIL}`, for example
>      `JIRA_TOKEN: "${FULLSEND_JIRA_TOKEN}"`.
> - **After you upgrade:** once a Jira-sourced run succeeds, delete the
>   `JIRA_TOKEN` and `JIRA_USER_EMAIL` secrets.
> - **OAuth repositories:** if your repository uses `FULLSEND_JIRA_CLIENT_ID`
>   and `FULLSEND_JIRA_CLIENT_SECRET`, keep them and do not add
>   `FULLSEND_JIRA_TOKEN`: the two cannot be set together. The poller, the
>   sandbox `jira` provider, and the built-in triage and code agents accept
>   this pair
>   ([fullsend-ai/agents#1926](https://github.com/fullsend-ai/agents/issues/1926)).

The poller and Jira-originated agent workflows use either the token and
optional email or the OAuth client ID and secret. They take the Jira site and
API gateway from `tracker.jira` in `.fullsend/config.yaml`. `fullsend repos
install --jira-token --jira-email` or `--jira-client-id --jira-client-secret`
writes the selected credentials for repositories whose effective Jira
discovery is enabled (`tracker.jira.poll.enabled` is `true`, or a Jira
entity source has `discovery` enabled).

`fullsend run` uses the `FULLSEND_JIRA_*` credentials for Jira status updates.
It does not pass them to host-side pre/post/validation scripts by default. A
harness whose scripts call Jira must declare their credentials under
`env.runner` under the names the scripts read: `JIRA_TOKEN`, which expands from
`FULLSEND_JIRA_TOKEN`, and optionally `JIRA_USER_EMAIL`, which expands from
`FULLSEND_JIRA_EMAIL` (for example `JIRA_TOKEN: "${FULLSEND_JIRA_TOKEN}"`).
Mapping the `FULLSEND_` name alone does not authenticate a script, because the
host-side scripts pass only `JIRA_TOKEN` to their auth selector. The built-in
triage and code harnesses map `JIRA_TOKEN` in their Jira overlays, so their
post-scripts can write results to the Jira issue. See
[Harness reference § `env.runner`](../../reference/harness-reference.md#field-details).

### Jira repository secrets in agent runs

`fullsend repos install` writes one Jira credential set as repository secrets
or CI/CD variables (see [Jira polling](../../cli/repos.md#jira-polling)).
They reach the poller and Jira-originated agent runs through their own path,
not through `FULLSEND_GITHUB_RUNNER_SECRETS`, because that bundle refuses
every `FULLSEND_*` name. The runtime mapping is:

| Hop | API token | OAuth 2.0 client credentials |
|---|---|---|
| Fullsend composite action input | `jira-token`, `jira-email` | `jira-client-id`, `jira-client-secret` |
| `fullsend run` process environment | `FULLSEND_JIRA_TOKEN`, optional `FULLSEND_JIRA_EMAIL` | `FULLSEND_JIRA_CLIENT_ID`, `FULLSEND_JIRA_CLIENT_SECRET` |
| Host-side scripts (pre, post, validation) | Only when the harness declares the variables in `env.runner` | Only when the harness declares both variables in `env.runner` |
| Provider credential values | `${FULLSEND_JIRA_TOKEN}` expands, so the provider proxy holds the token; `${FULLSEND_JIRA_EMAIL}` resolves empty | References resolve empty |
| Sandbox-bound sites and provider config values | Not inherited; references resolve empty. The sandbox gets the token through the built-in `jira` provider, not a reference. For the email on Jira-sourced runs, reference `${JIRA_USER_EMAIL}` (see [Jira connection variables in agent runs](#jira-connection-variables-in-agent-runs)) | Not inherited; references resolve empty |

OAuth 2.0 client credentials follow the same path. The action inputs
`jira-client-id` and `jira-client-secret` reach `fullsend run` as
`FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET`, only when set.
Host-side scripts receive them only when the harness declares them in
`env.runner`. Sandbox-bound and provider expansion sites refuse them.

- **Absent secrets are absent, not empty.** The action's Run fullsend step
  unsets empty inputs. A token without an email selects scoped-token Bearer
  auth; a token with an email selects bot-user Basic auth. The client ID and
  secret select OAuth 2.0 client-credentials auth.
- **Declaring them in a harness.** Host-side scripts do not inherit either
  credential from the `fullsend run` environment. A harness whose scripts call
  Jira declares both under the names the scripts read:

  ```yaml
  env:
    runner:
      JIRA_TOKEN: "${FULLSEND_JIRA_TOKEN}"
      JIRA_USER_EMAIL: "${FULLSEND_JIRA_EMAIL}"
  ```

  The email reference does not fail validation when the secret is absent.
  The entry is dropped instead, so the script sees no `JIRA_USER_EMAIL`.
  `FULLSEND_JIRA_TOKEN`, and so the `JIRA_TOKEN` mapping that expands from it,
  is required on a Jira-originated run and on a retro run whose
  `ORIGINATING_URL` is a Jira issue URL, because retro posts its summary back
  to that issue. A Jira issue URL alone does not require credentials for
  other roles. If neither condition applies and the harness does not opt in
  to Jira filing, the repository can run the agent without the credential
  (#9860). The mapping then expands empty and is dropped. A harness that sets
  `FULLSEND_TRACKER: jira` asks to file results in Jira and makes the token
  required again, so a missing credential fails validation before the
  pre-script instead of starting a run that cannot post. A harness may also
  declare `FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET`. These
  are optional in the same way, and with the complete client-credential pair
  mapped, `FULLSEND_JIRA_TOKEN` is optional on every run; one half of the pair
  cannot mint an access token and does not make the token optional. One
  harness can therefore declare both credential types. A
  `FULLSEND_TRACKER: jira` opt-in must carry a complete credential set the
  scripts can read — a non-empty `JIRA_TOKEN` mapping, or both
  `FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET` — so an
  OAuth-only overlay with neither configured, or an overlay that relies on a
  credential present only in the `fullsend run` process environment, fails
  before the pre-script instead of starting and then exiting. The opt-in is
  either a `FULLSEND_TRACKER: jira` declared in `env.runner` (or the
  deprecated top-level `runner_env`), which always counts, or one inherited
  from the environment the scripts receive, such as a GitLab project CI/CD
  variable. An inherited opt-in counts only when the harness also maps a Jira
  credential under `env.runner`: an entry for `JIRA_TOKEN`,
  `FULLSEND_JIRA_CLIENT_ID`, or `FULLSEND_JIRA_CLIENT_SECRET`. A harness that
  maps no Jira credential is not gated by an inherited
  `FULLSEND_TRACKER=jira`, so a workflow- or GitLab-project-level variable
  does not make the token required for an unrelated agent. A
  `FULLSEND_JIRA_TOKEN` entry on its own does not satisfy it: the host-side
  scripts pass only `JIRA_TOKEN` to their auth selector, so an overlay must map
  `JIRA_TOKEN: "${FULLSEND_JIRA_TOKEN}"`. The one exception is
  `RETRO_MODE: summary_only` on a run that originates from the forge: it files
  no issue and skips every Jira requirement, so it needs no credential. The
  exemption is scoped to the retro harness role (`role: retro`, the field
  dispatch keys its Jira credential forwarding on), so a custom retro harness
  under another name gets it and an agent named `retro` under another role
  does not. A run that started from a Jira issue — a Jira-originated run, or
  one whose
  `ORIGINATING_URL` is a Jira issue URL — still posts its summary back to that
  issue, so the credential stays required even in `summary_only`.
- **Breaking change: sandbox-bound expansion.** On every forge:
  - **What changed:** `${FULLSEND_JIRA_TOKEN}` and `${FULLSEND_JIRA_EMAIL}`
    references in `env.sandbox`, expanded `host_files` content,
    `FULLSEND_OUTPUT_FILE`, and provider config values now resolve empty
    without a validation error, and so does `${FULLSEND_JIRA_EMAIL}` in
    provider credential values. These sites used to expand the values from
    the `fullsend run` process environment.
  - **What to do:** remove those references. Where a trusted host-side
    script needs Jira access, declare the credential under `env.runner` as
    described above. Host-side scripts already need that mapping on both
    GitHub and GitLab.
  - **Token in provider credentials:** a provider credential value can
    reference `${FULLSEND_JIRA_TOKEN}`, for example
    `credentials: {JIRA_TOKEN: "${FULLSEND_JIRA_TOKEN}"}`. Credential values
    reach only the provider proxy; the sandbox gets the provider's
    placeholder.
  - **Email:** reference `${JIRA_USER_EMAIL}` instead. Jira-sourced runs set
    it from `FULLSEND_JIRA_EMAIL`, and it resolves in `env.runner`,
    `env.sandbox`, and `host_files` entries with `expand: true`.
- **`JIRA_USER_EMAIL` on Jira-sourced runs.** `fullsend run` sets
  `JIRA_USER_EMAIL` from `FULLSEND_JIRA_EMAIL`; no repository secret is a
  source. For the upgrade steps, see the **Upgrading** note under
  [Credential setup](#credential-setup).
- **Residual exposure in the `fullsend run` process.** The action sets both
  values in the initial environment of the process that runs `fullsend run`,
  because the Jira client reads them from the process environment. Other
  same-user processes on the runner can read them from
  `/proc/<pid>/environ` for the whole run, even when no harness declares them.
  Unlike [runner secrets](../../cli/run.md#runner-secrets), they are not staged
  through a file. Deploy these secrets only on runners you trust.
- **No Jira settings as workflow inputs.** The site URL, API gateway URL,
  project, and query stay in the effective
  [`tracker.jira` config](../../reference/config-reference.md#trackerjira-connection-and-polling-settings).

In their Jira overlays, the built-in triage and code harnesses set
`JIRA_TOKEN: "${FULLSEND_JIRA_TOKEN}"` and
`JIRA_USER_EMAIL: "${FULLSEND_JIRA_EMAIL}"` under `env.runner`, and also map
`FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET`. Their
post-scripts read those names. The sandbox uses the built-in `jira` provider
(see [Sandbox credentials and network access](#sandbox-credentials-and-network-access)).

### Retro proposals in Jira

Retro starts from a code-host event (a closed PR/MR or `/fs-retro`) but can
file its validated proposals in Jira instead of the forge. The destination is
a harness configuration, not a dispatch trigger: add a `base:` overlay to the
retro harness with `FULLSEND_TRACKER: jira`, `RETRO_JIRA_PROJECT`, and the
Jira credential mapping. Set `FULLSEND_TRACKER: jira` only when the
repository has a complete Jira credential: that opt-in makes `fullsend run`
require a `JIRA_TOKEN` mapping, or both `FULLSEND_JIRA_CLIENT_ID` and
`FULLSEND_JIRA_CLIENT_SECRET`, and refuse a run without them before the
pre-script starts. A repository without the overlay runs retro exactly as
before. `RETRO_MODE: summary_only` is the exception, and only on a run that
originates from the forge: that mode files no issue and the retro scripts
skip every Jira requirement, so `fullsend run` does not require a credential
for it, and the overlay's `${JIRA_BASE_URL}` reference resolves empty there
instead of failing validation (see the `JIRA_BASE_URL` row below). The
exemption follows the harness `role:` — the field dispatch keys its Jira
credential forwarding on, so a custom retro harness under `role: retro` is
exempt whatever its name, and an agent named `retro` registered under
another role is not. A run that started from a Jira issue (a
Jira-originated run, or a manually
dispatched one whose `ORIGINATING_URL` is a Jira issue URL) still needs a
credential in `summary_only`, because its summary is posted back to the
Jira issue.

The overlay maps the credentials under the names the retro scripts read:

```yaml
env:
  runner:
    FULLSEND_TRACKER: jira
    RETRO_MODE: all
    RETRO_JIRA_PROJECT: PROJ
    JIRA_BASE_URL: "${JIRA_BASE_URL}"
    JIRA_TOKEN: "${FULLSEND_JIRA_TOKEN}"
    # Bot user only. Omit for a service-account token (Bearer auth).
    JIRA_USER_EMAIL: "${FULLSEND_JIRA_EMAIL}"
    # The retro scripts read tracker.jira (site, project, gateway) from here.
    FULLSEND_DIR: "${FULLSEND_DIR}"
    # Instead of the token, map both client credentials under their
    # FULLSEND_ names — jira_auth_select reads those, not a JIRA_CLIENT_ID
    # alias:
    # FULLSEND_JIRA_CLIENT_ID: "${FULLSEND_JIRA_CLIENT_ID}"
    # FULLSEND_JIRA_CLIENT_SECRET: "${FULLSEND_JIRA_CLIENT_SECRET}"
```

A mapping of `FULLSEND_JIRA_TOKEN` on its own does not authenticate the
pre-script, because the scripts pass only `JIRA_TOKEN` to their auth
selector. A repository without the credential that keeps the overlay can set
`RETRO_MODE: summary_only` to post the forge summary without filing issues:
on a forge-originated run in that mode, both the credential mapping and the
`${JIRA_BASE_URL}` reference resolve empty instead of failing validation.

**GitHub Actions upgrade note:** The reusable dispatch workflow previously
forwarded Jira secrets to matrix jobs only for Jira-originated events. It
now also forwards the four optional `FULLSEND_JIRA_*` secrets below as
action inputs to every `role: retro` matrix run, regardless of event source
or Jira filing opt-in. Other matrix roles still receive them only for
Jira-originated events. Review which custom harnesses use `role: retro`.
To keep the credentials out of a harness's scripts, omit its `env.runner`
credential mappings. To prevent the caller from forwarding credentials at
all, leave the corresponding secrets unset or do not pass them to the
reusable workflow.

| Name | Where | Required for retro Jira filing |
|---|---|---|
| `FULLSEND_JIRA_TOKEN` | Repository secret, forwarded as the `jira-token` action input | Yes, unless the OAuth client credentials are used |
| `FULLSEND_JIRA_EMAIL` | Repository secret, forwarded as `jira-email` | Only for a bot user's token; map it as `JIRA_USER_EMAIL: "${FULLSEND_JIRA_EMAIL}"`, because the scripts inherit no `FULLSEND_` email. Omit it for a service account |
| `FULLSEND_JIRA_CLIENT_ID`, `FULLSEND_JIRA_CLIENT_SECRET` | Repository secrets, forwarded as `jira-client-id` and `jira-client-secret` | Alternative to the token; set both |
| `JIRA_BASE_URL` | Repository variable (or the `jira_base_url` dispatch input), exported only when non-empty | Yes when the overlay references `${JIRA_BASE_URL}`; otherwise set the site URL literally in the overlay. Not required on a forge-originated `summary_only` retro: the reference resolves empty there |
| `RETRO_JIRA_PROJECT` | Retro harness `env.runner` | Yes; it must match `tracker.jira.project` or an allowed target |
| `FULLSEND_DIR` | Retro harness `env.runner` | Yes; the scripts read `tracker.jira` from it. `fullsend run` expands `${FULLSEND_DIR}` but does not pass it to the scripts unless the overlay maps it |
| `tracker.jira.base_url`, `tracker.jira.project` | `.fullsend/config.yaml` | Yes, even when polling is disabled; the CLI reads the site, project, allowed targets and API gateway from this block |
| `connections.jira` (alternative) | `.fullsend/config.yaml` | The explicit-connection equivalent when you declare `connections.jira` instead of `tracker.jira` |

Dispatch now exports `JIRA_BASE_URL` to the job environment for every
matrix role, including non-retro roles, when a site URL is configured.
The `jira_base_url` dispatch input takes precedence over the repository
variable `JIRA_BASE_URL`. Use a single-line site URL and remove any carriage
return or line feed, including a trailing newline from a pasted value.
Either character fails the matrix job or dedicated retro job before the
agent starts, even if the harness does not use Jira. The steps trim other
surrounding whitespace and skip the export with a notice if the result is
empty. If a matrix harness references
`${JIRA_BASE_URL}`, configure the input or variable: an empty value no
longer satisfies that reference, except for the forge-originated
`summary_only` retro case above. That exception allows an absent URL, not
a value containing a carriage return or line feed.

`JIRA_BASE_URL` and the `tracker.jira` block serve different consumers. The
variable is the REST base the retro harness scripts use; the CLI creates Jira
issues from `tracker.jira.base_url` (or `connections.jira.base_url`) and
`project`, and never from `JIRA_BASE_URL`. A retro-only repository must set
both, because omitting the config lets the agent run and then fail at issue
creation.

`fullsend repos install` writes the Jira secret set when the repository has
Jira discovery enabled (see [Jira polling](../../cli/repos.md#jira-polling)).
A repository that only files retro proposals in Jira without polling must
provision the same secrets, variables and `tracker.jira` config itself.

On a GitLab-originated run the project's CI/CD variables already reach the
agent job, so the same overlay works without a dispatch change. GitLab has
no dispatch input or repository variable for the site URL: define
`JIRA_BASE_URL` as a project CI/CD variable (or a group one), or set the
site URL literally in the overlay — the only Jira value the overlay may
hold literally. The credential must never be written into the overlay:
define `FULLSEND_JIRA_TOKEN` (or the `FULLSEND_JIRA_CLIENT_ID` /
`FULLSEND_JIRA_CLIENT_SECRET` pair) as a project CI/CD variable under the
name the overlay maps. Note that `fullsend repos install` stores the Jira
secrets as protected, masked variables, and a protected variable reaches
only pipelines on protected refs (branches or tags), so a retro triggered
from an unprotected branch cannot see them. Prefer running such a retro
from a protected ref, or provisioning a separate, scoped and rotatable
credential for that branch, over unprotecting the shared Jira secret,
which would expose it to pipelines on every branch. Jira-originated runs
are unchanged: they require the credential, and retro is not dispatched
from Jira.

### Sandbox credentials and network access

To give a sandbox Jira access, use the built-in
[`jira` provider](#read-only-jira-access-from-the-sandbox-jira-provider).
The built-in triage and code agents use it. It reads `FULLSEND_JIRA_TOKEN`
on the host, or mints a token from the OAuth client credentials, and gives
the sandbox only a placeholder. Its profile allows the `api.atlassian.com`
gateway.

The fullsend binary also ships a legacy OpenShell credential provider (`atlassian-cloud`) and network profile (`fullsend-atlassian-cloud`) that grant sandboxed agents access to Jira Cloud. List the bare name `atlassian-cloud` under a harness's `providers:` and `fullsend run` uses the built-in definition and imports its profile; nothing is written to the `.fullsend` directory:

- **Provider** (`atlassian-cloud`) — declares the `atlassian-cloud` credential provider using the `fullsend-atlassian-cloud` profile type. Jira Cloud Basic auth requires a base64-encoded `email:api-token` string; because OpenShell does not yet support composite credential injection, provide a single pre-encoded token (generate with `printf 'you@example.com:your-api-token' | base64`).
- **Profile** (`fullsend-atlassian-cloud`) — allows outbound HTTPS to `*.atlassian.net:443` with read-write access and endpoint enforcement. Permitted binaries are `curl` and `node`.

The wildcard host (`*.atlassian.net`) permits egress to any Atlassian Cloud tenant. Per-tenant scoping is not yet supported by OpenShell; this is an accepted risk for now.

### Read-only Jira access from the sandbox (`jira` provider)

The fullsend binary also ships a read-only Jira provider, `jira`, with the
profile `fullsend-jira`. To use it, list the bare name in the harness:

```yaml
providers:
  - jira
```

The profile allows read-only HTTPS to `*.atlassian.net` and the Atlassian
API gateway (`api.atlassian.com`), from `curl` only. The sandbox sees `JIRA_TOKEN` as a placeholder, never the real value, and the
proxy swaps the real value in for either Basic (`--user email:token`) or
Bearer (`--oauth2-bearer token`) auth.

A service account's credential can be valid on more than one site, for
example a staging and a production site in one organization, and the
gateway serves every site at `/ex/jira/{cloudId}/...`. In the OAuth 2.0
client credentials mode below, the run can reach only its own site through
the gateway: `fullsend run` imports a copy of the profile limited to the
path `/ex/jira/{cloudId}/**` for the site in `tracker.jira.base_url`. A
static token still reaches every site it is valid on, because the profile
does not limit the gateway path in that mode. There the credential gives no
site separation, and the profile's read-only enforcement is what keeps the
sandbox from writing on any site, so keep that profile read-only.

Where the value comes from depends on the deployment's credential:

- **Token or bot user.** The provider's `JIRA_TOKEN` expands from
  `FULLSEND_JIRA_TOKEN`, like the `jira-ro` provider. Nothing else changes.
- **OAuth 2.0 client credentials only.** Set `FULLSEND_JIRA_CLIENT_ID` and
  `FULLSEND_JIRA_CLIENT_SECRET`, and leave `FULLSEND_JIRA_TOKEN` unset or empty.
  - `fullsend run` mints the access token itself and gives it to a provider
    created for this run only. It mints a new token about five minutes
    before each one expires.
  - The client secret never reaches a provider value, the sandbox, or a log.
    Every minted token is redacted from output and masked in GitHub Actions
    logs.
  - Setting only one of the two client variables fails the run. The run also
    fails if you list any other provider with a `JIRA_TOKEN` credential (such
    as `jira-ro`) alongside the minted one: both share `JIRA_TOKEN` and the
    single token file described below.
  - The minted token works only through the Atlassian API gateway, so
    sandboxed tools must call `JIRA_API_URL`, not the site URL.
  - Before it mints, `fullsend run` looks up the site's cloud ID from
    `tracker.jira.base_url` (a Jira-triggered run reuses the lookup behind
    `JIRA_API_URL`) and limits the provider to that site's gateway path.
    So set `base_url` and `project` under `tracker.jira` in
    `.fullsend/config.yaml`. The run fails before minting if either is
    missing or invalid, if `--offline` is set, if the lookup fails, or if
    `tracker.jira.api_url` is set to anything other than
    `https://api.atlassian.com`.

A running process keeps the placeholder it started with, and OpenShell keeps
resolving that one to the token it was issued for, which expires after 60
minutes. So in the OAuth 2.0 mode `fullsend run` also keeps the current
placeholder in `/sandbox/fullsend-jira/token`, rewriting it after every
refresh. Tools in the sandbox should read the token from that file on every
call and fall back to `$JIRA_TOKEN` when the file is absent, as it is with a
static token:

```sh
JIRA_TOKEN=$(cat /sandbox/fullsend-jira/token 2>/dev/null || printf %s "$JIRA_TOKEN")
```

The file holds only the placeholder. When minting fails:

- **First mint:** the run fails straight away.
- **A later mint, temporary error** (network, 429, 5xx): `fullsend run` keeps
  retrying. Jira access from the sandbox stops when the held token expires
  and resumes once a retry succeeds.
- **A later mint, permanent error:** the refresh stops for the rest of the
  run, and access ends when the held token expires. This happens when the
  token endpoint rejects the client credentials (for example
  `invalid_client` or `access_denied`), when a minted token cannot be safely
  redacted or masked, or when the sandbox never picks up new tokens.

A harness cannot supply its own `fullsend-jira` profile for a minted token:
when the run mints, `fullsend run` refuses a profile with that id. The token is
governed only by the per-site copy `fullsend run` renders from the profile
built into the binary. In static-token mode, a harness copy under that id gets a
warning and is used for now, like other reserved ids. The ids of the per-site
copies (`fullsend-jira-` followed by 12 hex digits) are reserved in every
mode: `fullsend run` refuses a harness profile with such an id.

Where a deployment runs the separate fullsend Jira gateway — a secretless
proxy, distinct from the Atlassian API gateway (`api.atlassian.com`)
described above, that authorizes repositories against a Jira project — a
Jira project manager connects the two with the
[`fullsend jira grant`](../../cli/jira.md) and
[`fullsend jira service-account`](../../cli/jira.md) commands: they add,
show, and remove repositories' grants in the project's
`fullsend.grants` entity property and manage the gateway service
account's membership in a project role (Developers by default) that
grants it Browse Projects — and, for write grants, the write
permissions the gateway needs.

## Repo configuration

The Jira poller produces the same
[NormalizedEvents](../../normative/normalized-event/v1/) that GitHub and GitLab
do, so routing works the same way. From the agents release that follows
v0.52.0, the built-in triage and code harnesses ship `trigger` expressions
that match Jira events. A custom agent, or a built-in agent pinned to an
earlier release, needs its own matching `trigger`. See
[Setup overview](#setup-overview) step 6 for which events each built-in
trigger matches. For Jira-triggered runs,
`fullsend run` exports `FULLSEND_WORK_ITEM_SOURCE`, `FULLSEND_WORK_ITEM_KEY`,
and `FULLSEND_WORK_ITEM_URL`, clears `ISSUE_NUMBER`, and fails closed on a
malformed Jira identity. It also sets `JIRA_BASE_URL` and `JIRA_API_URL` from
`tracker.jira` (see
[Jira connection variables in agent runs](#jira-connection-variables-in-agent-runs)). The built-in triage and code agents write their results
to the Jira issue, while branches, commits, PRs or MRs, review, and merge stay
on the code host. See
[Where built-in agent results appear](#where-built-in-agent-results-appear) for
details.

If your repo already has a `.fullsend/config.yaml` from `fullsend github setup`
and uses the built-in triage and code agents from the agents release that
follows v0.52.0 or later, you need no harness changes to receive dispatches.
Otherwise, add a harness override with a Jira `trigger` expression for each
agent that should handle Jira events (see step 6 and
[Configuring agent behavior](customizing-agents.md#configuration-with-base-composition)).

### Public repos and private data

On a public repository, the run artifact of a Jira-started run publishes what
the agent read from the Jira issue. Any signed-in user can download it. To
stop that, add this to `.fullsend/config.yaml`:

```yaml
artifacts:
  by_source:
    jira: metadata      # keeps metrics and traces, removes the conversation
```

Use `none` if issue keys and branch names must stay private too. To check
that it worked, and to see what each level keeps, follow
[Run artifacts and private data](run-artifacts-and-private-data.md).

To keep Jira issue text out of the job log, set `progress` for Jira-started
runs. The job log is separate from the artifact: by default it prints the
model's reasoning and replies, tool lines and error messages, and anyone can
read the job log of a public repository. Add:

```yaml
progress:
  by_source:
    jira: quiet         # heartbeat, counts, error types and the result only
```

With `quiet`, monitor runs through OTLP export to a backend you control, such
as MLflow (see [Distributed tracing](../infrastructure/distributed-tracing.md)).
Level 3 content capture (the tracing level that adds conversation content to
spans, see [Content capture](../infrastructure/distributed-tracing.md#content-capture-level-3))
sends reasoning and tool content only to that backend.
See [`progress`](../../reference/config-reference.md#progress) for what each
level prints.

The poll job's log is public on a public repository too. When fullsend
refuses a label request, that log names the account ID of the person who
added the label (see
[The label that asks for a run comes off](#the-label-that-asks-for-a-run-comes-off)).

### Letting the assignee start Code

The developer who works a Jira issue is usually its **assignee**, while a
product manager, QE engineer or partner is often the **reporter**. By default
anyone allowed to add the `fs:code:ready` label can start Code with it. To
accept the label only from the reporter or the assignee, override the code
harness's `trigger` and test `event.actor.is_entity_author` (the reporter)
and `event.actor.is_entity_assignee` (the current assignee). On a label
event, both compare the person who added the label with the issue.

**`harness/code.yaml`:**

```yaml
base: https://raw.githubusercontent.com/fullsend-ai/agents/<sha>/harness/code.yaml#sha256=abc...

trigger: >
  event.entity.kind == "work_item"
    && !has(event.entity.linked_change_proposal)
    && event.source.system in ["github", "gitlab", "jira"]
    && event.transition.kind == "label_changed"
    && event.transition.label.name in ["ready-to-code", "fs:code:ready"]
    && event.transition.label.action == "added"
    && (event.actor.is_entity_author || event.actor.is_entity_assignee)
```

Register it with `name: code` and `source: harness/code.yaml` under `agents:`
in `.fullsend/config.yaml`. The override changes Jira runs only: on GitHub, a
harness `trigger` on the built-in `code` agent does not change how GitHub
starts it. A child `trigger` replaces the base trigger, so the expression
above keeps the default code trigger's `fs:code:ready` label arm (and the
legacy `ready-to-code` spelling) and adds the author-or-assignee clause to
it. It leaves out the default trigger's `/fs-code` arm, which never matches
on Jira (see [Ask for an agent with a label](#ask-for-an-agent-with-a-label)).

The clause only narrows who the trigger accepts. The person must still be
allowed to add the label (see
[Actor role resolution](#actor-role-resolution)), and anyone with permission
to assign issues can assign themselves. The poller reads the assignee when it
polls, so a reassignment between the poll and the run does not change a run
that was already dispatched.

The clause applies to the `fs:code:ready` label that triage adds when it
promotes an issue too (see [Labels that bots add](#labels-that-bots-add)).
That label then starts Code only when the poller's account is the issue's
reporter or assignee, for example on an issue that fullsend created.

To check it works, add `fs:code:ready` to an issue assigned to someone else,
as a user who is neither its reporter nor its assignee: after the next poll,
no Code run starts. Then, as the assignee, remove the label and add it again:
the next poll starts a Code run.

## Scheduled workflow

`fullsend repos install` manages the scheduled Jira poll workflow for you.

1. Set `tracker.jira.base_url`, `tracker.jira.project`, and
   `tracker.jira.poll.enabled: true` in the repository's configuration (its
   `config:` block in `repos.yaml`, or a `config_base` preset; see
   [Custom JQL](#custom-jql)).
2. If your GitHub Actions policy allowlists individual reusable workflows,
   allow `fullsend-ai/fullsend/.github/workflows/reusable-poll-jira-direct.yml`
   at the selected Fullsend ref before installing or upgrading to direct
   dispatch. The matrix caller needs only its existing allowlist entries.
   See [GitHub Actions policy settings](https://docs.github.com/en/repositories/managing-your-repositorys-settings-and-features/enabling-features-for-your-repository/managing-github-actions-settings-for-a-repository#allowing-select-actions-and-reusable-workflows-to-run).
3. Run `fullsend repos install` with one credential set:

   - API token: `--jira-token "$FULLSEND_JIRA_TOKEN"`, with optional
     `--jira-email "$FULLSEND_JIRA_EMAIL"` for a bot user's token.
   - OAuth: `--jira-client-id "$FULLSEND_JIRA_CLIENT_ID"` and
     `--jira-client-secret "$FULLSEND_JIRA_CLIENT_SECRET"`.

   One credential set is required only on the first Jira-enabled install.
   Later installs keep the existing secrets unless you supply new values. See
   [Jira polling](../../cli/repos.md#jira-polling).

Install writes `.github/workflows/fullsend-poll-jira.yml` in the same scaffold
commit or pull request as the rest of the installation. The workflow:

- runs every five minutes and on manual dispatch (`workflow_dispatch`).
  For a manual direct poll, select a branch in the workflow picker and leave
  `record` and `signature` blank. The upstream workflow's `fullsend_ref`
  can still be a release tag;
- calls Fullsend's `reusable-poll-jira-direct.yml`, which runs
  `fullsend poll --input-driver jira-poll` against the repository's
  `.fullsend/config.yaml`;
- sends each dispatch record back to itself as a `workflow_dispatch` event,
  and in the run that the record starts, checks it with
  `reusable-poll-jira.yml` and hands it to `reusable-dispatch.yml`;
- passes the selected Jira credential set to the poll job. For Jira-originated
  runs, it passes the same set to Fullsend's status writer; the values do not
  enter the runner-secret bundle or sandbox. The built-in agents' harnesses
  map the same set in `env.runner` for their post-scripts' own Jira writes;
- passes the poll job the authorization list secrets that the `jira` entry
  reads, if any (see
  [Keeping the lists out of the repository](#keeping-the-lists-out-of-the-repository)).

The workflow has no Jira URL, project, or query inputs. The poller reads them
from the configuration. All reusable workflows are pinned to the scaffold's
`fullsend_ref`, so that ref must be a Fullsend release that ships
`reusable-poll-jira.yml`. When install manages the caller, it checks that the
selected ref includes the reusable workflow before writing credentials or
workflow files. If the ref is too old, install fails for that repo; upgrade
`fullsend_ref` and run install again.

Install keeps the workflow current. When `poll.enabled` is `false` or
omitted, it removes the workflow. `repos uninstall` removes it too. Install
changes the file only when it carries the `# fullsend-component: jira-poll`
marker line that Fullsend writes. If you copied the poll workflow from an
earlier version of this guide, it has no marker: install reports it and
leaves it untouched. Delete that file and re-run `repos install` to switch to
the managed workflow.

If you maintain your own direct caller, supply the same
`FULLSEND_DISPATCH_SECRET` to its poll and record-check jobs. Set the secret
again when reinstalling after `repos uninstall` removes it.

**How this works:** In a scheduled run, the poll job queries Jira and sends
each dispatch record to this workflow as a `workflow_dispatch` event, with the
record and its signature as the `record` and `signature` inputs. The job's
`GITHUB_TOKEN` sends them, so the poll job is granted `actions: write`. The
signature carries the time it expires, 25 hours after the poll signs the
record, and an HMAC-SHA256 of the repository name, that time and the record
under `FULLSEND_DISPATCH_SECRET`, a random key that install writes as a
repository secret when the repository has none. The poller moves an issue's
`lastCheck` only after GitHub has accepted every record for the issue. If a
record exceeds the input budget, the poller holds the whole issue (see
[Poll coordination](#poll-coordination)). When GitHub refuses a record, or a
rate limit or the 10-minute limit on sending stops the poll part way through
an issue, the issue keeps its `lastCheck`, and its records go out again from
the first in each later cycle until GitHub accepts all that are sent, or until
the requests are older than the backfill window and are lost. Each record that
GitHub accepted before the refusal or the stop therefore starts another run in
each of those cycles. A new run of an agent on an issue cancels that agent's
earlier run on the same issue while it is queued or running, and record runs
reach their agent in no fixed order, so a record sent again can cancel the run
of a newer request for the same agent on the same issue. An earlier run that
has already finished is not cancelled, so the agent can act on the same
request twice. After a failed cycle, look for cancelled agent runs, and for an
agent that acted twice, on each issue that the poll log names in a
`WARNING: dispatching <agent> for <KEY>: ... (lastCheck not advanced; ...)`
line. In the run that a record starts, the poll job is skipped, and the check
job verifies the signature for this repository and turns the record into a
one-record dispatch matrix in the format `reusable-dispatch.yml` expects. A
record with a wrong or expired signature fails that run and starts no agent.
The check job receives only `FULLSEND_DISPATCH_SECRET`. When the `matrix`
input is provided, `reusable-dispatch.yml` skips its routing and dispatch
steps and goes directly to running harness agents with the pre-computed
matrix. All reusable workflows are pinned to the same ref, so within one run
the check, dispatch and the agents come from one fullsend version. A record's
run uses this workflow as it is when GitHub accepts the record, so after an
upgrade it can run a later version than the poll that sent the record.

> **Security note: a signed record can be replayed.** The signature covers
> the repository, the record and the time it expires, 25 hours after the
> poll signs it. It names no branch, so until then any job in the repository
> whose `GITHUB_TOKEN` has `actions: write`, an agent job included, can start
> this workflow with a record and signature copied from the log of an earlier
> record run, on any branch. That runs the request again, as it was
> authorized when it was polled. A record changed in any way fails the check.
> To make every earlier record fail the check before it expires, delete the
> `FULLSEND_DISPATCH_SECRET` repository secret and run
> `fullsend repos install` again, which writes a new key. A record run whose
> check job has not started when you delete the secret fails too, and its
> request is lost.

**The matrix path.** Install writes the direct caller when `fullsend_ref`
contains `reusable-poll-jira-direct.yml` and a `reusable-poll-jira.yml` with
the record check. Older pins and CLI releases use the matrix caller. Re-run
install with a current CLI and ref to switch. In the matrix workflow, the
poll job saves the cycle's dispatch records. A second job receives no secrets
and turns the records into one matrix, which the dispatch job hands to
`reusable-dispatch.yml`. The poller moves the checkpoints before that dispatch
job runs, so a batch that does not reach it is lost (see **A lost batch** in
[Upgrading the Jira poller](#upgrading-the-jira-poller)). Custom pollers can
reuse fullsend's harness infrastructure the same way. See
[Custom Poller Example](custom-poller-example.md) for more details on this
pattern.

**The poll job's concurrency group (`cancel-in-progress: false`)** makes a new
poll cycle wait for the running one instead of cancelling it, so only one poll
cycle for this workflow runs at a time, including manually triggered runs.
GitHub keeps only the newest waiting run per group; a waiting run it drops
loses nothing, because the next cycle reads the same checkpoints. The poller
relies on the group: it keeps no per-issue lock, so two overlapping cycles for
one repository dispatch the same requests twice. The group covers this
workflow file only, so do not poll the same repository from a second workflow:
nothing queues the two against each other. A scheduler other than the managed
workflow or the managed GitLab schedule must itself keep cycles for one
repository from overlapping. A run that a dispatch record starts skips the
poll job and stays out of its group, so record runs run side by side and never
take the place of a waiting cycle.

### Custom JQL

By default the poller searches for all non-done issues in the project that changed within the last 24 hours, oldest change first.

The poller reads the Jira site, project, and query only from
[`tracker.jira`](../../reference/config-reference.md#trackerjira-connection-and-polling-settings)
in `.fullsend/config.yaml` or in the repository's `config:` block in
`repos.yaml`:

```yaml
tracker:
  jira:
    base_url: https://myteam.atlassian.net
    project: PROJ
    poll:
      enabled: true
      query: 'labels = "fullsend" AND statusCategory != Done'
```

`base_url` and `project` are required. `api_url` defaults to
`https://api.atlassian.com`. The poller always scopes the query as
`project = "<project>" AND (<query>)`, limits it to the issues whose
`updated` time falls within the backfill window (24 hours by default), and keeps a trailing
`ORDER BY` at the end, so the example above runs as
`(project = "PROJ" AND (labels = "fullsend" AND statusCategory != Done)) AND updated >= "-24h" ORDER BY updated ASC`.
The parentheses in `poll.query` must be balanced. When `poll.query` is
omitted, the poller uses the default filter above. Unless `poll.enabled` is
`true`, the poller skips the cycle without contacting Jira.

Leave `ORDER BY` out of `poll.query` unless you need a particular order:
without one the poller sorts oldest change first (`ORDER BY updated ASC`),
which is the recommended order. A query with its own `ORDER BY` is served
in that order. The order decides who waits when a cycle cannot serve every
issue (see [Poll coordination](#poll-coordination)): under a sustained
backlog an order other than oldest change first can leave older requests
waiting until they leave the window, where they are lost. A query that
sorts newest change first (`ORDER BY updated DESC`, or `ORDER BY updated`
with no direction, which Jira sorts the same way) logs a WARNING every
cycle that recommends oldest change first. Oldest change first has a cost
of its own: any change to a waiting issue, including a comment from anyone
allowed to comment, moves it to the back of the line.

The `--jira-url`, `--jira-project`, and `--jql` flags were removed and are
rejected, and `JIRA_BASE_URL` is not read. Because the query is always
scoped to `project`, the poller can always resolve Jira project roles for the
events that use them.

## GitLab runtime

Jira work items can also dispatch agents in a GitLab project. When
Jira discovery is enabled (`tracker.jira.poll.enabled` is true, or a Jira
entity source has `discovery` enabled), `repos install` provisions the
`fullsend jira poll` schedule, and the managed poll job runs the poller with
`--target-forge gitlab`. The poller does
not write a matrix for a downstream step. It starts each matched agent
directly, through the same protected pipeline route the GitLab poller uses
for issues and merge requests.

### Requirements

- The project is installed with `fullsend repos install` from a release that
  includes Jira dispatch. Older scaffolds limit the `resource_key` pipeline
  input to GitLab issue and merge request keys. The poller reads the committed
  `.gitlab/ci/fullsend-pipeline.yml` before each dispatch and fails with
  `does not accept Jira work items; rerun repos install` when the installed
  scaffold predates Jira dispatch.
- The poll job runs in a scheduled pipeline on the protected default branch,
  so the protected `FULLSEND_GITLAB_POLLER_TOKEN` and
  `FULLSEND_DISPATCH_SECRET` variables that `repos install` provisions are
  available to it. The poller refuses to dispatch without
  `FULLSEND_DISPATCH_SECRET`, because the agent pipeline rejects unsigned
  dispatches.
- The effective config sets `tracker.jira.base_url`, `tracker.jira.project`,
  and `tracker.jira.poll.enabled: true` (see [Custom JQL](#custom-jql)).
- When using built-in agents, the poll job needs HTTPS access to github.com,
  including `api.github.com` and `raw.githubusercontent.com`, to resolve and
  fetch `fullsend-ai/agents`. Set a GitHub token as a **masked, protected
  `GITHUB_TOKEN` CI/CD variable** in the GitLab project. This is the same
  variable `install-fullsend-cli.sh` accepts; the poll job inherits it and
  the CLI uses it for the ref lookup. GitLab does not supply a GitHub token
  automatically. `GH_TOKEN`, if also set, takes precedence for the poller.
  GitLab job/role tokens and Jira credentials cannot replace this token.
  Without a GitHub token or `gh auth`, the lookup is anonymous. It tries
  git's smart-HTTP protocol first, which is not subject to the
  [60 unauthenticated API requests per hour](https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api#primary-rate-limit-for-unauthenticated-users)
  per public IP address that GitHub applies to the REST API, shared by every
  repository polling from that address. The REST API is tried only if the git
  protocol lookup fails, so a token is still recommended. If both lookups
  fail, the poll fails without advancing checkpoints.
- The poll job receives `FULLSEND_JIRA_TOKEN` and, for a bot user,
  `FULLSEND_JIRA_EMAIL`. A service account can use
  `FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET` instead (see
  [Use OAuth 2.0 client credentials](#use-oauth-20-client-credentials-for-a-service-account)).
  Only the Jira poll mode keeps these variables. The events poller and the
  dispatcher unset them.
- `FULLSEND_JIRA_TOKEN` and, for a bot user, `FULLSEND_JIRA_EMAIL` (or the
  client ID and the masked client secret) are set as protected CI/CD
  variables for poller and run-status calls. The triage and code
  result-write scripts use the same token and email.
- `JIRA_BASE_URL` is set as a protected CI/CD variable for the triage and
  code result-write scripts.

For projects whose effective Jira discovery is enabled
(`tracker.jira.poll.enabled` is `true`, or a Jira entity source has
`discovery` enabled), `repos install` writes the `FULLSEND_JIRA_TOKEN` and `FULLSEND_JIRA_EMAIL`
variables from `--jira-token` and `--jira-email`, or
`FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET` from
`--jira-client-id` and `--jira-client-secret`. It also creates the
`fullsend jira poll` pipeline schedule. The scaffolded poll job runs the
command below for that schedule, so you do not need to write your own job. The
schedule is created only after the scaffold that contains the Jira poll job is
on the default branch, so after a first install or upgrade, merge the
scaffold MR and run `repos install` again. Setting `poll.enabled: false`, or
omitting it, removes the schedule. See
[Jira polling](../../cli/repos.md#jira-polling).

`fullsend` does not yet create the `JIRA_BASE_URL` variable above for you. That
setup is tracked in
[#8906](https://github.com/fullsend-ai/fullsend/issues/8906).

### Running the poller

Use the identity the scaffold's `pin-ci-job-identity.sh` pins from the job
record, as `run-poll-job.sh` does for the GitLab poller, rather than
`CI_PROJECT_PATH` and `CI_SERVER_URL`. Pipeline variables can override those
two.

```bash
export CI_COMMIT_REF_NAME="${FULLSEND_PINNED_REF}"
fullsend poll \
  --input-driver jira-poll \
  --target-forge gitlab \
  --project "${FULLSEND_PINNED_PROJECT_PATH}" \
  --gitlab-url "${FULLSEND_PINNED_GITLAB_URL}" \
  --fullsend-dir .fullsend
```

| Flag | GitLab target behavior |
|---|---|
| `--target-forge gitlab` | Dispatch to a GitLab project. The default, `github`, keeps the GitHub Actions flow above |
| `--project` | Full project path, including every nested group (for example `group/subgroup/project`). Defaults to `CI_PROJECT_PATH` |
| `--gitlab-url` | Instance URL. Must be `https`. A self-managed instance served under a path prefix keeps the prefix |
| `--output` | Optional. When set, the dispatch records are also written to the file |
| `--target-repo` | Rejected, because it names a GitHub repository |

The command uses the Poller role credential and the dispatch route the
scaffold selected in `FULLSEND_GITLAB_DISPATCH_ROUTE`: the Poller API route,
or the `CI_JOB_TOKEN` child-pipeline route.

### What the agent pipeline receives

Each dispatch is an agent pipeline on the pinned default branch, with these
typed pipeline inputs signed by the `FULLSEND_DISPATCH_SECRET` HMAC:

| Input | Value |
|---|---|
| `stage` | The matched agent |
| `event_type` | `jira_` plus the event's `source.raw_type`, for example `jira_changelog` for a label change |
| `resource_key` | `jira-` plus the Jira key, for example `jira-PROJ-123` |
| `originating_url` | The Jira browse URL |
| `repo_full_name` | The full GitLab project path |
| `is_fork` | `false` |
| event payload | `{"type": ..., "_normalized_event": ...}`. The event carries no comment, because a comment starts no agent on Jira. On this transport the carried event's `state.labels` is bounded to a 1024-byte JSON prefix (on overflow, one copy of each exact control label — both spellings of stop (`fullsend-no-fix`, `fs:fix:no-fix`), opt-in (`fullsend-fix`, `fs:fix:opt-in`), and skip (`skip-triage`, `fs:triage:skip`) — and the smallest valid fix budget across `fullsend-fix-budget/N` and `fs:fix:budget/N` are kept, then other valid budgets and an ordinary-label prefix fill any remaining space, and the rest are dropped), like on the GitLab transport, so an overlay keyed on a user label past the bound does not match |

`actor_id` and `status_iid` are empty: a Jira actor has no GitLab user ID, and
a Jira issue has no GitLab IID.

The agent job runs the same checks as for any other dispatch: identity pin,
pipeline creator, HMAC, protected default branch, kill switch, and role
credential selection. For a `jira_*` event type it then:

- Skips the GitLab Developer-access check on the actor, because the poller
  already authorized the actor against its Jira project role. See
  [Jira membership is not GitHub membership](#jira-membership-is-not-github-membership).
- Passes the normalized event to `fullsend run --event-file`, so the run gets
  the `FULLSEND_WORK_ITEM_*` variables and posts run status to the Jira issue.
  A payload without a Jira normalized event fails the job.
- Refuses the `review` and `fix` stages, which need a merge request.

### Failures

The poller fails closed. An invalid `--project` or `--gitlab-url` stops the
command before any Jira call. A dispatch also fails, and creates no pipeline,
when:

- the event targets a different project
- the Jira URL is malformed. A malformed Jira work item key never gets this
  far: the poller skips such an event before dispatch, before matching (see
  the `WARNING: skipping event …` row in the troubleshooting table); the
  GitLab dispatch driver's own key check remains as defence in depth
- the project has no fullsend pipeline wrapper, or its scaffold predates Jira
  dispatch
- GitLab rejects the pipeline, for example because the Poller credential
  cannot create pipelines in the project

When any dispatch for a Jira issue fails, that issue's `lastCheck` is not
advanced and the cycle exits non-zero. The next cycle retries the issue, which
can dispatch again any of its records that already succeeded. The exception is
a transport-budget refusal (`dispatch transport budget exceeded`, logged as a
WARNING): the refusal is deterministic — the same record re-marshals to the
same oversized payload — so the refused record never holds the checkpoint
back; the checkpoint advances past it once the issue's other records have
dispatched. That event's activity is lost, not repeated, and leaves only the
WARNING log line.

**Dispatch time limit.** The poller starts GitLab pipelines one at a time.
After five minutes of dispatching it starts no new issue. Once a pipeline
has succeeded for an issue, the poller can start the rest of that issue's
pipelines until ten minutes from the start of dispatching. These limits
also bound preflight reads and retry waits for general API throttling
(HTTP 429 with `Retry-After`). They are separate from the issue reading limit.

A create request already sent can finish under the caller's cancellation
and the HTTP client's 30-second timeout. A late success still counts.
Completed issues advance their `lastCheck`. An unfinished issue keeps its
checkpoint, so the next cycle can repeat pipelines that already started
if only some succeeded or GitLab's response was lost. The log reports
`WARNING: the 5m0s dispatch time limit was reached with the records of <N> issue(s) not dispatched; ...`.
If no issue finished dispatching before the cutoff, the run fails with
`the 5m0s dispatch time limit was reached before any issue had all its records dispatched; ...`.
A create in flight at the cutoff may still have started a pipeline for an
issue that was only partly dispatched, so the next cycle can start it again.

In the worst case a cycle runs for the issue reading limit, plus twice the
dispatch time limit, plus one create request in flight: about 15.5 minutes
with the defaults (5 + 10 minutes, plus the 30-second HTTP timeout), before
it commits checkpoints. Give the poll job a timeout above that. A job that
GitLab stops earlier commits nothing, so the next cycle repeats its
pipelines.

GitLab also enforces a [pipeline creation limit](https://docs.gitlab.com/administration/cicd/limits/#pipeline-creation-rate-limits):
on GitLab.com, 25 pipelines a minute per project, user and commit
([GitLab.com settings](https://docs.gitlab.com/user/gitlab_com/)). A cycle
can hold more records than that. When GitLab returns HTTP 400 saying too
many pipelines were created (`Too many pipelines created ...`), the poller
waits a minute for the limit to reset and creates the same pipeline again,
so an issue with more records than the limit still finishes in one cycle.
It does so only while the wait ends within the issue's dispatch time limit
above. Otherwise it stops sending and reports a dispatch failure; the
affected issue and later issues with pending pipelines keep their
checkpoints for the next cycle. GitLab sends no error code for this limit,
so the poller recognizes it by the start of the message. A 400 it does not
recognize, like any other validation error, fails only that record and
does not stop the batch.

GitLab targets keep their checkpoint and write-check properties in their own
namespace, `fullsend.poll.gitlab.{instance}.{group path}.{project}.*`, where
`{instance}` is the host and any path prefix of `--gitlab-url`. A GitLab
project never shares Jira coordination state with a GitHub repository of the
same name, or with a project of the same path on another GitLab instance.

## Local testing

You can run `fullsend poll` locally to verify your Jira connection and inspect dispatch output before deploying the scheduled workflow.

### Required environment variables

Set the same poller credentials you would configure as GitHub Actions
secrets. Omit `FULLSEND_JIRA_EMAIL` for a service-account token:

```bash
export FULLSEND_JIRA_TOKEN="your-scoped-jira-api-token"
export FULLSEND_JIRA_EMAIL="bot@example.com"
```

For a service account's OAuth 2.0 credential, set
`FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET` instead of both.

The Jira site and project come from `tracker.jira` in
`.fullsend/config.yaml` (see [Custom JQL](#custom-jql)), with
`poll.enabled: true`.

### Running the poller

From the repo root, use `go run` (per [AGENTS.md](../../../AGENTS.md) convention — do not use a `fullsend` binary from `$PATH` or another checkout):

```bash
go run ./cmd/fullsend poll \
  --input-driver jira-poll \
  --target-repo owner/repo \
  --output dispatches.json \
  --fullsend-dir .fullsend
```

Replace `owner/repo` with the GitHub repository slug where agent workflows run.

### Inspecting output

The poller writes dispatch records to the `--output` path. Inspect them with `jq`:

```bash
# Pretty-print all dispatch records
jq '.' dispatches.json

# Count dispatches
jq 'length' dispatches.json

# Show agent and event type for each dispatch
jq '.[] | {agent, event_type, status_number}' dispatches.json
```

Key fields in each dispatch record:

| Field | Description |
|---|---|
| `agent` | Agent to dispatch (e.g., `triage`, `code`) |
| `event_type` | What triggered the dispatch: the event's `source.raw_type`, such as `changelog` for an added label |
| `event_payload` | Wrapped execution payload object — inspect NormalizedEvent with `jq '.[].event_payload._normalized_event' dispatches.json` |
| `source_repo` | GitHub repo slug where the agent runs |
| `status_repo` | GitHub repo slug for status tracking |
| `status_number` | Entity identifier as a string (Jira numeric issue ID) |

### Dry-run tip

To inspect what the poller would dispatch without starting any agent run,
run the `fullsend poll` command above with `--output`. It writes the records
to `dispatches.json`. The [scheduled workflow](#scheduled-workflow) uses
`--dispatch-workflow` to send each record as a `workflow_dispatch` event.

Even with `--output`, the poller advances Jira checkpoints and removes
request labels on refusal. The scheduled workflow skips requests that the
command has already checkpointed.

To keep these changes off real issues, use a dedicated test project or set
`tracker.jira.poll.query` to select only test issues.

## Dispatch record format

> **Implementation detail.** Once Jira support is stabilized, users will not need to know this dispatch format — it will be an internal detail between the poll job and the `fullsend run` workflows. This section is documented now because the integration is pre-alpha and operators may need to debug or inspect dispatch records directly.

The poll step writes an array of dispatch records to `dispatches.json`. Each record is an execution ref compatible with the `workflow_call` shim (`reusable-dispatch.yml`). Fields:

| Field | Type | Description |
|---|---|---|
| `agent` | string | Agent to run (e.g., `"triage"`, `"code"`). Determined by CEL trigger evaluation. |
| `role` | string | Harness role for this agent. |
| `event_type` | string | The `source.raw_type` of the Jira event that triggered the dispatch: `"changelog"` for a label change, an edit to the summary or description, or a status change, and `"issue"` for an opened issue. |
| `event_payload` | object | Wrapped execution payload object (`{issue, _normalized_event}`). Example below. |
| `source_repo` | string | GitHub repo slug where the agent workflow runs. |
| `trigger_source` | string | (Optional) Trigger source identifier. |
| `status_repo` | string | GitHub repo slug for status tracking. |
| `status_number` | string | Entity identifier as a string (Jira's numeric issue ID). |

### `event_payload` example

The `event_payload` field is a structured execution payload object wrapping
the issue details and the full forge-neutral
[NormalizedEvent](../../normative/normalized-event/v1/) under
`_normalized_event`. An example for the `fs:triage:ready` label added to
`PROJ-101`:

```json
{
  "issue": {
    "number": 10042,
    "html_url": "https://myteam.atlassian.net/browse/PROJ-101"
  },
  "_normalized_event": {
    "repo": "acme/platform",
    "entity": {
      "kind": "work_item",
      "id": 10042,
      "key": "PROJ-101",
      "url": "https://myteam.atlassian.net/browse/PROJ-101"
    },
    "transition": {
      "kind": "label_changed",
      "label": {
        "name": "fs:triage:ready",
        "action": "added"
      }
    },
    "actor": {
      "id": "712020:00000000-0000-0000-0000-000000000000",
      "kind": "human",
      "role": "write",
      "is_entity_author": false,
      "is_entity_assignee": false
    },
    "state": {
      "labels": ["bug", "fullsend", "fs:triage:ready"]
    },
    "source": {
      "system": "jira",
      "raw_type": "changelog",
      "raw_action": "updated"
    }
  }
}
```

The `_normalized_event.entity.key` field is required when `source.system` is `"jira"` — it carries the human-readable Jira key (e.g., `PROJ-101`). Inspect the embedded normalized event with `jq '.[].event_payload._normalized_event' dispatches.json`. See the [NormalizedEvent spec](../../normative/normalized-event/v1/) for the full schema.

## Actor role resolution

The `jira` provider under `authorization:` in `.fullsend/config.yaml` is
opt-in
([ADR 0153](../../ADRs/0153-authorize-jira-poll-actors-without-project-administration.md)).
With no `jira` entry, the poller resolves every event but a comment,
label-added events included, through the Jira project roles (see
[Project role mapping](#project-role-mapping)), which needs Administer
Projects. To authorize actors without that permission, add a `jira` entry:

```yaml
authorization:
  - provider: jira
    write:            # Fullsend role write
      groups: [example-team-developers]
      accounts: ["712020:00000000-0000-0000-0000-000000000000"]   # Jira account IDs
    triage:           # Fullsend role triage
      groups: [example-team]
      accounts: []
    labels: jira_editors  # jira_editors (default) | allowlist | project_roles
```

- **Label added.** When a `jira` entry exists, by default
  (`labels: jira_editors`), any human who adds a label can trigger the agents
  whose trigger matches it. With no `jira` entry, a label-added event takes
  the project-role rule described below instead. Jira only lets users with the Edit Issues
  permission change labels, so this works like GitHub, where applying a
  label needs triage access. Edit Issues is often granted more widely than
  the Developers role. Set `labels: allowlist` to check label authors
  against the lists below, or `labels: project_roles` to keep the
  project-role rule described below.
- **Other activity, with lists.** When the `jira` entry sets a `write` or
  `triage` list, the lists decide every event other than a label addition or
  a comment, such as an issue being opened or edited. Jira project roles are
  not read for those events. A list left empty (for example after removing
  its last entry) still counts as set, so everyone is denied; remove the `write` and
  `triage` keys entirely to stop using the lists (see the next bullet for
  what then decides). An actor listed under `write` (by account ID,
  or through a listed group) can run every agent. An actor listed only under
  `triage` can run the triage agent and custom agents whose harness
  sets `role: triage` or `role: review`. Everyone else is denied.
- **Other activity, without lists.** When a `jira` entry exists but sets no
  lists and does not set `labels: project_roles`, every event other than a
  label addition is left unresolved. Issues being opened, edited, closed, or
  reopened, and label removals, are then not authorized for any agent. With
  no `jira` entry, or with `labels: project_roles` and no lists, every event
  but a comment takes the project-role rule (see
  [Project role mapping](#project-role-mapping)).
- **Labels that bots add.** When the poller's own account, or an account that
  a list names by account ID, adds a label, the same `labels:` rule decides
  it, except that under `labels: allowlist` only an account entry gives a bot
  a role. A group entry never does. See
  [Labels that bots add](#labels-that-bots-add).

A `jira` entry that does not select `labels: project_roles` never reads the
project roles, so the poller account needs no Administer Projects.
Whatever the rule, a comment starts no agent on Jira, so it needs no role:
the poller reads no project roles and looks up no groups for a comment. See
[Ask for an agent with a label](#ask-for-an-agent-with-a-label).

### Keeping project roles as today

To keep authorizing Jira events through project roles, as with no
`jira` entry, write the two-line entry:

```yaml
authorization:
  - provider: jira
    labels: project_roles
```

It needs no lists. If you add a `write` or `triage` list to it, the lists
decide every event except label-added ones and comments.

Group entries match a Jira group's name or group ID and are checked with
Jira's user-groups API, once per actor per poll cycle. Account entries are
compared with the actor's account ID directly. A bot matches account entries
only. To find an account ID, open the user's Jira profile: the ID is the last
part of its URL.

### Keeping the lists out of the repository

On a public repository, anyone can read `.fullsend/config.yaml`, and so the
`jira` lists:

- An account ID identifies a person on your Atlassian site.
- A group name often describes the team.
- Together, the lists show which accounts can make the agents change the
  repository.

List groups by group ID, not by name, and use groups rather than `accounts`,
except for a bot that should start agents: a group entry never admits a bot,
so list it by account ID. The poller's own account needs an entry only under
`labels: allowlist` (see [Labels that bots add](#labels-that-bots-add)).
Jira returns a group's name or members only to a caller with the *Browse
users and groups* global permission
([Get users from group](https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-groups/#api-rest-api-3-group-member-get)).
A site does not grant it to people who are not signed in unless an admin
chose to
([Prevent or remove public access](https://confluence.atlassian.com/servicedeskcloud/prevent-or-remove-public-access-1097175896.html)).
To keep the IDs private whatever the site's settings, read a list from an
environment variable with `groups_from` or `accounts_from`:

```yaml
authorization:
  - provider: jira
    write:
      groups_from: FULLSEND_JIRA_WRITE_GROUPS    # value: "<group-id-1>,<group-id-2>"
    triage:
      groups_from: FULLSEND_JIRA_TRIAGE_GROUPS
    labels: allowlist
```

- The variable holds a comma-separated list. One entry per line also works.
  The poller trims spaces around each entry and drops empty entries. Write
  the entries bare, with no quotes or brackets. Entries match like the
  inline list: a group name or group ID for `groups_from`, an account ID
  for `accounts_from`.
- The poller reads the variable on every poll, so a new value applies from
  the next poll, with no change to the repository.
- An unset or empty variable grants no one, like an empty inline list. The
  list still counts as set, so Jira project roles do not decide instead. The
  poller logs a warning that names the variable on every poll.
- A role sets either `groups` or `groups_from`, and either `accounts` or
  `accounts_from`. Config loading fails when a role sets both forms of one
  field. Mixing fields is fine, for example `groups_from` with inline
  `accounts`.
- The poller never prints the values or the groups it resolves.
- The lists stay out of the repository, but the account that acts is not
  hidden. On GitHub, when an account triggers an agent, its account ID is in
  that run's dispatch record. The record is in the inputs, log and artifact of
  the run that the poll starts for it (in the poll run's artifact on the
  matrix path), and in the agent job's log, as it is with inline lists. Groups
  are never in it. GitHub also sends those inputs in its `workflow_dispatch`
  webhook event, which any GitHub App with read access to the repository's
  contents can receive.
- Every job runs the CLI at the repository's `fullsend_ref`, and a release
  that predates `groups_from` and `accounts_from` can't load the config. When
  the `jira` entry uses them and `fullsend_ref` pins such a release,
  `fullsend repos install` fails before it changes anything. Upgrade
  `fullsend_ref` and run install again.

The poll job checks the roles, so the variable must be in the poll job's
environment.

#### GitHub: repository secrets

The managed poll workflow can pass four repository secrets to the poller:
`FULLSEND_JIRA_WRITE_GROUPS`, `FULLSEND_JIRA_WRITE_ACCOUNTS`,
`FULLSEND_JIRA_TRIAGE_GROUPS`, and `FULLSEND_JIRA_TRIAGE_ACCOUNTS`.

1. Store each list as a repository secret:

   ```bash
   gh secret set FULLSEND_JIRA_WRITE_GROUPS --repo <owner>/<repo> --body "<group-id-1>,<group-id-2>"
   ```

2. Name the secret in the `jira` entry, as in the example above.
3. Run `fullsend repos install`. Install adds the secrets that the `jira`
   entry names to `.github/workflows/fullsend-poll-jira.yml`, which passes
   them to the poll job only. GitHub masks secret values in logs.

To change who is authorized, update the secret. Install never writes or
deletes these secrets, and `repos uninstall` leaves them in place.

When the `jira` entry names any other variable, install warns: the managed
workflow cannot pass it, so that list grants no one unless the runner's own
environment sets the variable.

#### GitHub: Vault or another secret store

Fullsend does not read Vault or any other store itself. Choose one route:

- Keep the managed workflow, and let the store keep the repository secret
  above up to date. For example, Vault Enterprise secrets sync can write
  GitHub repository secrets.
- Maintain your own poll workflow (see [Scheduled workflow](#scheduled-workflow)
  for how install treats a workflow without the marker line). Add a step
  before the step that runs `fullsend poll --input-driver jira-poll`, and
  give the variable any name.

In your own workflow, `hashicorp/vault-action` can read Vault with GitHub's
OIDC token, so GitHub stores no Vault token. The job needs
`id-token: write`, and Vault needs a JWT role bound to the repository and
workflow. The action exports each value as an environment variable and masks
it in logs:

```yaml
      - name: Read the Jira lists from Vault
        uses: hashicorp/vault-action@<commit-sha>   # pin to a release
        with:
          url: https://vault.example.com
          method: jwt
          role: fullsend-jira-poll
          secrets: |
            secret/data/fullsend/jira write_groups | FULLSEND_JIRA_WRITE_GROUPS ;
            secret/data/fullsend/jira triage_groups | FULLSEND_JIRA_TRIAGE_GROUPS
```

Your workflow must install a fullsend release that supports `groups_from`
and `accounts_from`. An older release rejects them as unknown fields.

For a store with no GitHub Action:

1. Fetch the value in a script step, as one line:

   ```bash
   VALUE="$(<command that prints the list> | tr -s '\r\n' ',')"
   ```

   `tr` joins a list stored one entry per line. Without it, step 2 masks
   only the first line and prints the others.
2. Mask it before anything else prints it:

   ```bash
   echo "::add-mask::$VALUE"
   ```

   GitHub then replaces the value with `***` in logs.
3. Append `NAME=value` to `$GITHUB_ENV`:

   ```bash
   echo "FULLSEND_JIRA_WRITE_GROUPS=$VALUE" >> "$GITHUB_ENV"
   ```

   Later steps in the job, including the poll step, then see the variable.

Set the dispatch matrix output in a job that does not receive the list
secrets. GitHub drops a job output that contains a value of a secret the job
has, and the matrix contains the ID of the account that acted, which can equal
a list value. For example, save the dispatch file as an artifact in the poll
job, and set the output from a second job that reads it.
`reusable-poll-jira.yml` does it this way.

#### GitLab: CI/CD variables

The Jira poll job receives the project's CI/CD variables, so any variable
name works. Use a name without the `FULLSEND_` prefix, for example
`JIRA_WRITE_GROUPS`: `fullsend repos status` reports a `FULLSEND_` variable
it does not manage as an orphan and exits with an error. Add one CI/CD
variable per list, under the name the `jira` entry uses, set up like
fullsend's own secrets:

- **Type:** Variable, not File.
- **Environments:** All (default).
- **Visibility:** Masked and hidden (GitLab 17.4 or later), or Masked.
- **Flags:** select **Protect variable** and clear **Expand variable
  reference**. GitLab masks a value that contains a comma only when
  expansion is off, and only in GitLab 15.9 or later. See
  [Mask a CI/CD variable](https://docs.gitlab.com/ci/variables/#mask-a-cicd-variable).
- **Value:** at least 8 characters, with no spaces, for example
  `<group-id-1>,<group-id-2>`. A group name that contains a space can't be
  masked, so use the group ID.

GitLab gives the variable to every job in pipelines on protected branches or
tags, not only the Jira poll job: agent jobs and the project's own jobs get it
too. The poller never prints the value, and if another job does, the log
shows `[MASKED]`.

GitLab refuses to save a masked variable whose value breaks its masking
rules. Before GitLab 15.9 a masked value can't contain a comma, so only a
list with one entry can be masked there: upgrade GitLab to store a longer
list. Do not save the list unmasked.

A pipeline variable with the same name, such as one set on a pipeline
schedule, replaces the project variable
([CI/CD variable precedence](https://docs.gitlab.com/ci/variables/#cicd-variable-precedence)).
Keep `ci_pipeline_variables_minimum_override_role` at `no_one_allowed`, which
`fullsend repos install` requires
([Prerequisites](../getting-started/configuring-gitlab.md#prerequisites)):
GitLab then refuses new schedule variables. A variable added to a schedule
earlier still applies, so run `fullsend repos install` after you apply the
setting: it replaces a Jira poll schedule that has variables.

### Minimum Jira permissions

| Permission | When the poller account needs it |
|---|---|
| Browse Projects, Edit Issues, Add Comments, Edit Own Comments | Always |
| Browse users and groups (global permission) | When the `jira` lists name groups, or when project-role resolution finds a project role granted to a group (the poller then calls `GET /user/groups` for the actor) |
| Administer Projects (the **Administrators** project role) | Only when project roles are used: no `jira` entry, or `labels: project_roles` |

The poller reads the project role list only in a cycle that has an event
needing it. A setup whose `jira` entry does not select
`labels: project_roles` never reads it, so it never needs Administer
Projects. With no `jira` entry,
or with `labels: project_roles` and no lists, every event but a comment needs the role list.

### Project role mapping

> **Known limitation.** Roles are resolved by Jira project **role name**, not by actual granted permissions. This is intentional for the MVP — see below.

When project roles are used, the poller maps each event actor to a dispatch authorization role (`read`, `write`, `admin`) by looking up their Jira project role membership and matching on the role's **name**:

| Jira project role name (case-insensitive) | Dispatch role |
|---|---|
| `Administrators` | `admin` |
| `Developers` | `write` |
| anything else (including custom role names) | `read` |

This does **not** check the project's permission scheme, so it can be wrong in both directions:

- An org with a custom role literally named `Developers` that has *not* been
  granted edit permissions will be over-privileged for write-gated dispatch
  (for example the code agent's `fs:code:ready` label).
- An org using differently-named roles (e.g. `Contributors`, `Engineering`)
  for people who *do* have edit access will be silently downgraded to
  `read`, and their requests will be refused: nothing starts, and a label
  they add comes off.

If your project uses Jira's default role names ("Administrators"/"Developers") with their default permissions, this works as expected. If you use custom role names, expect actors to resolve to `read` regardless of their real permissions until real permission-scheme resolution is implemented (tracked as future work, not planned for the MVP).

### Jira membership is not GitHub membership

> **Known limitation.** No cross-system identity check is performed between Jira and GitHub. The Jira project is the entire authorization boundary for Jira-sourced events.

The role resolved above feeds directly into the dispatch authorization gate
(see [Architecture](../../architecture.md#agent-dispatch-and-coordination-layer)):
there is no separate check against the target GitHub repo's actual
collaborators. This means anyone holding a Jira project role that maps to
`write` (Jira's default "Developers" role, by default) can start write-gated
agents, such as the code agent through its `fs:code:ready` label, against
your repo, **even if that person has no GitHub access to it at all**.

The same holds for a [GitLab target](#gitlab-runtime): the agent job skips its GitLab Developer-access check for Jira dispatches, so project membership in GitLab is not checked either.

If your Jira project's membership is broader than your GitHub repo's collaborator list — which is common, since the two are usually administered separately — treat that gap as real: anyone in that gap can use their Jira membership alone to induce agent-proposed changes to your repository. Before enabling this driver, check who holds `write`-mapped roles in the target Jira project and make sure you're comfortable with each of them being able to do that.

The same applies to the `jira` lists and to label triggers. Under a `jira`
entry's default `labels: jira_editors`, anyone with Edit Issues on the project can
add a label such as `fs:code:ready` and dispatch the agent whose trigger
matches it. Use `labels: allowlist` if that group is broader than you want.
Listing a bot's account ID extends this to anyone who can make the bot add a
label, such as by running a Jira Automation rule. And an agent that adds a
label from what an issue says lets the issue's author steer the next agent.
See [Labels that bots add](#labels-that-bots-add).

## Upgrading the Jira poller

Releases after fullsend v0.58.0 change which issues the poller serves in a
cycle and how two cycles are kept apart
([ADR 0085](../../ADRs/0085-serve-every-changed-jira-issue.md)). The change affects every repository that polls
Jira, on GitHub and on GitLab. The Jira credential and the permissions the
poller needs do not change.

Two more changes affect how a person asks for an agent on Jira, each with
its own upgrade note: comments no longer start agents (see
[Ask for an agent with a label](#ask-for-an-agent-with-a-label)), and the
label that asks for a run comes off when the run starts or the request is
refused (see
[The label that asks for a run comes off](#the-label-that-asks-for-a-run-comes-off)).
Labels that the poller's own account adds now start agents too, with an
upgrade note in [Labels that bots add](#labels-that-bots-add).

| | Up to v0.58.0 | After v0.58.0 |
|---|---|---|
| Issues served in a cycle | Five, picked at random from the first 50 the query returned | Every issue with new activity, in the query's order, until the cycle holds 100 dispatch records |
| What the search covers | The first 50 issues of the query, newest change first by default | Every issue that matches the query and changed within the backfill window, 24 hours (a setting after v0.59.0), oldest change first by default |
| Default `poll.query` | `statusCategory != Done ORDER BY updated DESC` | `statusCategory != Done` |
| Two cycles at the same time | Kept apart by a lock on each issue | Not kept apart: the scheduler runs one cycle at a time |
| Time a cycle may take | Limited only by the job's timeout | Reading stops after five minutes, and after two minutes on one issue; what is left waits for the next cycle |
| Dispatch records from one issue | No limit beyond 100 events per look | Also at most 250 records and, on the [matrix path](#scheduled-workflow), 768 KB; the oldest are kept |

A repository on the managed poll workflow or the managed GitLab schedule
needs no change before the upgrade: both already run one cycle at a time.

**Before you upgrade:**

- **Your own scheduler.** If anything other than the managed workflow or the
  managed GitLab schedule runs `fullsend poll --input-driver jira-poll`, make
  sure it never runs two cycles for one repository at the same time, and that
  only one workflow or job polls a repository. On GitHub Actions, give the
  poll job a concurrency group with `cancel-in-progress: false`, as the
  [custom poller example](custom-poller-example.md) does. The workflow that
  earlier versions of this guide had you copy has one. Without the lock,
  overlapping cycles dispatch the same requests twice.
- **The new settings.** Upgrade `fullsend_ref`, and any CLI your own
  scheduler installs, before you set
  `tracker.jira.poll.max_dispatches_per_cycle` or
  `tracker.jira.poll.backfill_window_hours` (see
  [Rolling out a new fullsend version](../getting-started/repo-management.md#rolling-out-a-new-fullsend-version)).
  Fullsend v0.58.0 and older can't load a configuration that sets either,
  and v0.59.0 can't load one that sets `backfill_window_hours`, so polling
  and every other command that reads the configuration stop. For the same
  reason, remove each setting before you go back to a version that can't
  load it.
  A configuration that declares `connections.jira` directly sets them under
  `connections.jira.poll` instead. Fullsend v0.59.0 ignores them in
  `.fullsend/config.yaml` and polls with the defaults, and its
  `fullsend repos` rejects a `repos.yaml` that sets them.
- **`poll` keys under a connection.** Fullsend v0.59.0 ignores a `poll` key
  under a connection in `.fullsend/config.yaml` and
  `.fullsend/config.base.yaml`, and later releases check it. Before you
  upgrade past v0.59.0, look for `poll` under each entry of `connections` in
  every repository and every `config_base` preset. Remove it from a
  connection that is not `kind: jira`. Under a Jira connection, keep only
  `max_dispatches_per_cycle`, a whole number from 1 to 250, and
  `backfill_window_hours`, a whole number from 1 to 2,562,047 (see
  [`connections`](../../reference/config-reference.md#connections)).
  Otherwise agent runs and polling stop for that repository, `fullsend repos`
  refuses the preset, and `fullsend repos install` stops without writing
  anything.

**After you upgrade:**

- **More agent runs per cycle.** A cycle starts up to 100 agent runs where it
  used to read five issues, and more than 100 when a single issue produces
  more. The first cycles also serve the requests from the last 24 hours
  that were still waiting to be picked. To start fewer runs per cycle, set
  `tracker.jira.poll.max_dispatches_per_cycle` to a lower number, from 1 to
  250. Requests then wait longer, and one that waits longer than the
  backfill window is lost. A configuration that declares `connections.jira`
  directly sets `connections.jira.poll.max_dispatches_per_cycle` instead, on
  a release after v0.59.0.
- **A lost batch.** On the matrix path (see
  [Scheduled workflow](#scheduled-workflow)), the poller moves each issue's
  `lastCheck` before the dispatch jobs start. A batch that does not reach
  them fails the run. "Re-run failed jobs" can still deliver it for a day,
  while the poll job's saved copy is kept. A batch the poll job cannot save,
  for example one that holds a Jira credential, is lost. With more runs per
  cycle, one such failure loses more requests. The managed workflow that
  sends each record as a `workflow_dispatch` event has no batch: re-run
  install with a ref that has it
  ([#9746](https://github.com/fullsend-ai/fullsend/issues/9746)). A record
  run of that workflow that fails can be re-run within 25 hours of the poll
  that sent it: its record is in the run's inputs. After that, ask for the
  agent again: add its label to the Jira issue, removing the label first if
  the issue still has it.
- **The kill switch.** While
  [`kill_switch`](../../reference/config-reference.md#kill_switch) is
  `true`, a cycle still drops the requests it reads and moves each issue's
  `lastCheck`, as before. It now does that for every active issue it reads,
  where it read five.
- **A longer window.** On a release after v0.59.0, set
  `tracker.jira.poll.backfill_window_hours` to let requests wait longer, or
  to survive a longer stop of the poller; [Poll coordination](#poll-coordination)
  says what a longer window costs. A configuration that declares
  `connections.jira` directly sets `connections.jira.poll.backfill_window_hours`
  instead.
- **`ORDER BY updated DESC`.** If `poll.query` ends in that clause, or in
  `ORDER BY updated` with no direction, which Jira sorts the same way, remove
  it. The query still runs, and the poller logs a WARNING every cycle: under
  a sustained backlog, newest change first can leave the older requests
  waiting until they leave the backfill window. Fullsend v0.59.0 logs no
  WARNING for `ORDER BY updated` with no direction. See
  [Custom JQL](#custom-jql).
- **Log lines.** If you search the run logs for the poller's lines, the
  summary now reads
  `poll complete: <N> candidates, <N> active, <N> served, <N> dispatches`,
  where it reported `unlocked` and `selected`. A cycle in which every issue
  failed ends with `all <N> active issues failed to process`, where it said
  `selected`. On a release after v0.59.0, the no-match warning reads
  `jira-poll: served <N> issue(s) but no agent matched`, where v0.59.0 said
  `selected`.
- **Issue properties.** The poller no longer reads or removes a lock
  property that an earlier version left on an issue
  (`fullsend.poll.{owner}.{repo}.lock`, or its `fullsend.poll.gitlab.*`
  counterpart). Delete it or leave it. The poller writes a new property,
  `writeCheck`, beside `lastCheck` on each issue it reads.
- **After a long stop.** Requests more than 24 hours old were already lost
  when polling stopped for that long. They now leave no WARNING in the run
  log unless the issue changed again within the backfill window.

[Poll coordination](#poll-coordination) describes each of these in full.

## Poll coordination

The poller uses Jira entity properties for checkpoint tracking. It keeps no per-issue lock: it relies on one poll cycle at a time per target repository (see [Scheduled workflow](#scheduled-workflow)). Each cycle searches for every issue that matches the query and changed within the backfill window (24 hours by default), with no row limit, drops the candidates with no new activity, then serves the rest in the search's order, oldest change first by default, until the cycle is full (see **Per-cycle limit** below). A candidate has new activity when its `updated` time is after its `lastCheck`, which the search returns with each row, clamped as described below; a candidate with no usable `lastCheck` (missing, unreadable, not a timestamp, or more than two minutes in the future) or no usable `updated` time counts as new. Two properties are stored on each processed issue:

- **Write check** (`fullsend.poll.{owner}.{repo}.writeCheck`) — written before the poller reads an issue's comments and history, to confirm the credential can write to the issue and so commit its `lastCheck`; nothing reads it. It stays on the issue and is overwritten on the next look: the poller does not delete it, because a delete would cost a second call per issue every cycle. An issue that fails the check is skipped with `WARNING: processing <KEY>: check write access to <KEY>: ...`, and a cycle in which every issue it reads fails ends in an error, so a credential that cannot write shows as a failed run. Earlier versions kept a lock at `fullsend.poll.{owner}.{repo}.lock`; the poller no longer reads, writes or removes it.
- **Last check** (`fullsend.poll.{owner}.{repo}.lastCheck`) — tracks the timestamp of the most recent processed change. Only changes newer than this timestamp trigger agent dispatch. After each look at an issue it also advances to the issue's `updated` time when that is later, so an issue with nothing new since is skipped the next cycle.
  If `updated` is less than 10 seconds before the look, the checkpoint stops
  10 seconds before the look (the safety margin), so the issue stays active.
  The first look that starts 10 or more seconds after `updated`, normally the
  next one, can dispatch a change inside the margin again and then moves the
  checkpoint to `updated`; after that the issue is skipped.

Each target repo has its own property keys, so one repo cannot overwrite another repo's checkpoint. Repos that poll the same issue still [share its request labels](#multi-repo-polling). GitLab targets use a separate `fullsend.poll.gitlab.*` namespace that also includes the GitLab instance (see [GitLab runtime](#gitlab-runtime)). The properties are visible in Jira's issue properties API but do not appear in the issue UI.

**Time limits.** A cycle stops reading from Jira five minutes after it starts:
the authentication check, the search and the issues it reads all count. Reading
one issue stops after two minutes. An issue that takes longer is skipped with
`WARNING: reading <KEY> took longer than 2m0s; ...`: none of its records are
dispatched and its `lastCheck` stays where it was, so a later cycle tries it
again. An issue that is over the limit every time is never served, and its
requests are lost once they are older than the backfill window. When the five
minutes run out, the poller dispatches what it finished, commits those
checkpoints and exits normally; the issue it was reading and any it had not
reached wait for the next cycle, and the run log names them or says how many.
Dispatching and committing are not counted against the five minutes. Running
into the five minutes is not a failure by itself, so a cycle whose search used
them up reads no issue and still exits normally, with a WARNING. The
authentication check is the exception: if it has not answered when the five
minutes run out, the run fails, as it does for any failed authentication check.
A cycle in which every issue it read failed or took longer than two minutes does
fail, so a poller blocked by slow issues shows as a failed run. When the cycle
read every active issue, the error is `all N active issues failed to process`.
A cycle stopped by the five-minute limit still fails when every issue read
before the cut-off failed or took longer than two minutes. The issue the
cut-off interrupted is not counted as failed. The error is
`all N issues read before the 5m0s cycle time limit failed or timed out; the other M active issues wait for the next cycle`,
where N counts the issues that failed and M counts the rest, including the
interrupted issue. The limits are not configurable.

**Per-issue limits.** One look at an issue handles at most 100 events, and the
dispatch records they produce (one for each agent an event matches) are limited
to 250 per issue and, on the matrix path (see
[Scheduled workflow](#scheduled-workflow)), to 768 KB of the poll job's
`matrix` output. The size is counted the way GitHub counts job outputs, at two
bytes for each byte of the output's UTF-8 text, so 768 KB is about 384 KB of
JSON. Over a limit the poller keeps the oldest records, drops the rest, logs
`WARNING: <KEY> produced <N> dispatch records this cycle; ...`, and still
advances `lastCheck`, so the dropped requests are not retried. The limits bound
the agent runs that a rewound `lastCheck` or a bulk change can start from one
issue: 250 is GitHub's limit of 256 jobs in a matrix less a small margin, and
768 KB is three quarters of GitHub's 1 MB limit on a job's outputs. The size
limit does not apply on GitLab, which starts each pipeline separately.
Labels that bots add have a limit of their own, 10 per issue in 24 hours (see
[Labels that bots add](#labels-that-bots-add)).

**Per-cycle limit.** The poller reads the issues with new activity one by one,
in the search's order, and stops when the cycle holds the number of dispatch
records that `connections.jira.poll.max_dispatches_per_cycle` or
`tracker.jira.poll.max_dispatches_per_cycle` sets (default 100, from 1 to
250). All of an issue's records go out in the same cycle: an issue whose
records do not fit in the room left waits for the next cycle, and so do the
issues behind it, because the poller does not skip ahead to a smaller one. An
issue is always taken when the cycle holds no records yet, so an issue with more
records than the limit is dispatched alone and the cycle exceeds the limit by
that one issue. On the matrix path the cycle also stops before the issue whose
records would take the `matrix` output past 768 KB. An issue that waits keeps
its `lastCheck`, so nothing is lost by waiting unless its request leaves the
backfill window first. The run log says how many issues wait:
`the cycle holds <N> dispatch records, at its limit of <M>; <K> active issue(s) wait for the next cycle`.
The limit sets how fast a backlog drains: raise it if requests wait too long,
and lower it to start fewer agent runs per cycle.

**Records sent one by one (GitHub).** The managed workflow sends each record
in its own `workflow_dispatch` event (see
[Scheduled workflow](#scheduled-workflow)). The limits above apply, except the
768 KB limit: the poll job's `matrix` output does not hold these records, so
the records of one issue or one cycle can take more than 768 KB. GitHub
accepts at most 65,535 characters of inputs in one event, so the record and
its signature, JSON-encoded together, may take at most 65,535 bytes (text
never has fewer bytes than characters). Before sending any records for an
issue, the poller checks each record against that limit. If any record is too
large, the poller sends none of the issue's records and keeps its
`lastCheck`. Other issues can still dispatch and advance. The poll fails
and reports the held issue's key and the size of its encoded inputs.
A record carries no comment text, because a comment starts no agent on Jira
(see [Ask for an agent with a label](#ask-for-an-agent-with-a-label)). A record
with a few short labels takes about 1 KB of inputs, but every record of an
issue carries all of the issue's labels, and the encoding counts characters
such as `<`, `>` and `&` at 7 bytes each. For example, 250 labels of 255 letters
can put an issue over the limit. Remove unnecessary labels while keeping the
agent's trigger label. The poller rebuilds the original request from the
updated issue on a later cycle while the trigger addition is still in the
configured backfill window (see **Backfill window** below). Once it ages
out, remove the trigger label if it is still present and add it again to
make a fresh request.

Before an issue's records are sent, the poller looks in them for the values
of `FULLSEND_JIRA_TOKEN`, `FULLSEND_JIRA_EMAIL`, `FULLSEND_JIRA_CLIENT_ID` and
`FULLSEND_JIRA_CLIENT_SECRET`. An issue with a hit is held: none of its
records are sent, it takes no room in the cycle, its `lastCheck` stays, and
the run fails with
`held <N> issue(s) whose dispatch records contain a Jira credential: <KEY> (<name>); ...`,
naming the secret, never its value. The other issues are sent. A held issue
is read again every cycle. A value in a label holds it until the label is
removed. If adding or removing that label matches an agent's trigger, the hold
also lasts until that change is older than the backfill window. A held issue's
requests are lost once they are older than the backfill window.

When GitHub refuses a record, the issue's later records are not sent, it keeps
its `lastCheck`, and the run fails. When GitHub answers with a rate limit, the
poller waits and sends the record again, up to five attempts, but never waits
past 10 minutes from the start of the poll. It waits the number of seconds
that a `Retry-After` header gives, when that is 300 or fewer. Without that
header, when GitHub says no requests are left, it waits for the reset time
that GitHub gives, or stops at once when that time is past the 10 minutes. In
other cases, a longer `Retry-After` included, it waits 30 to 70 seconds
between attempts after a 403 answer, and at most 15 seconds in all after a 429
answer. When it stops at once, uses up its attempts, or reaches 10 minutes
from the start of the poll, the poller sends nothing more in that cycle: every
issue it did not finish keeps its `lastCheck`, and the run fails. The next
cycle sends the issue it stopped in again from its first record (see
[Scheduled workflow](#scheduled-workflow)). An issue that meets such a limit
in every cycle never has its `lastCheck` advanced, the issues behind it are
not sent in those cycles, and its requests are lost once they are older than
the backfill window. The poller also sends a record again after a server
error or a timeout, so one record can start more than one run.

Each record costs at least one request against the `GITHUB_TOKEN` limit of
1,000 requests an hour per repository (15,000 on GitHub Enterprise Cloud),
which the repository's other jobs use too. The run that a record starts uses
it as well: unless the CLI is vendored, its check job installs the CLI again,
which takes several requests. A cycle that sends 100 records, the default
per-cycle limit, can use several hundred requests, so a backlog that fills
cycle after cycle can use up the hour's requests, and later cycles meet the
rate limit until it resets. To send fewer records a cycle, lower the per-cycle
limit (see **Per-cycle limit** above).

**Backfill window.** The window is 24 hours long unless
`connections.jira.poll.backfill_window_hours` or
`tracker.jira.poll.backfill_window_hours` sets another length (whole hours,
1 to 2,562,047). One length serves three purposes: the search reads the issues
that changed within the window, the first poll of an issue reads only the
activity within it, and a `lastCheck` older than the window is clamped to its
start. So it is also how long a request can wait, and how long polling can stay
stopped, before requests are lost. Set it to the longest stop your deployment
must survive and no longer, because a longer window costs more. A missing or
rewound `lastCheck` replays requests as old as the window. An issue the poller
cannot write to, or cannot read in time, is retried every cycle for as long as
the window. And every cycle lists every issue that changed within the window
(see **Every cycle lists the whole backfill window** below), so a window that
holds more issues than a cycle can list makes the poller fall behind while its
runs still succeed.

> **Security note — coordination state is tamperable by any project editor.** Writing an issue entity property requires only Jira's **Edit Issues** permission, which is typically far broader than the project roles this driver maps to `write`. That means anyone who can edit a polled issue can write its `lastCheck` property. The driver treats it as untrusted: a `lastCheck` dated more than two minutes in the future is ignored (it would otherwise suppress all detection on the issue), one that is not a timestamp is ignored too (logged as `WARNING: lastCheck for <KEY> is not a timestamp; treating as unset`, without the stored value), and in both cases the issue gets one look bounded by the backfill window, which saves a valid `lastCheck`; one rewound before the backfill window is clamped to the window's start, so a rewind can replay at most one backfill window of history rather than the whole issue — but within that window it can still re-surface old label changes. Per-issue dispatch is capped, and so is the number of dispatch records in one cycle, to bound the blast radius. A rewind does not move an issue in the line, so an editor who keeps rewinding issues near the front can hold back the requests behind them. Even so, **treat Edit-Issues on a polled project as part of the trust boundary**: prefer scoping the poll to a project whose editors you trust, and remember that a replayed event is authorized as the account that made the original change (for a label that fullsend added, the poller's own account), not as the person who rewound the checkpoint, so who can edit issues matters as much as who holds `write`.

Three edge cases of checkpoint tracking are worth knowing:

- **First enable on an existing backlog.** Every issue starts with an unset `lastCheck`, so on the first poll of an issue the poller has no checkpoint to filter by. Activity is instead bounded by the backfill window (24 hours unless `connections.jira.poll.backfill_window_hours` or `tracker.jira.poll.backfill_window_hours` sets another length): an `opened` event is emitted only for issues created within the window, and only comments and changelog entries from within the window produce events. Backlog issues with no activity (including comment edits) inside the window are not returned by the search, so nothing is dispatched for them. If you want the initial rollout scoped even tighter, narrow `tracker.jira.poll.query` or the Jira entity source's `query`.
- **Resuming after a gap longer than the backfill window permanently drops
  events in the gap.** The same window that bounds a first poll also bounds
  resumption. When the poller reads a stored `lastCheck` older than the
  window's start (`now − 24h` by default), it clamps the checkpoint forward to
  the window's start — the clamping
  is a security control (it prevents a rewound `lastCheck` from replaying an
  issue's entire history), but it cannot distinguish a malicious rewind from a
  legitimate long stop. Any Jira activity between the true checkpoint and the
  clamped value is silently skipped. The cycle succeeds, and the only evidence
  is in the run log, and only for an issue that changed again within the
  window: when it is processed it logs
  `WARNING: lastCheck for <KEY> ("<timestamp>") predates the backfill window; clamping to <floor>`.
  An issue whose last change is older than the window is not returned by the
  search, so activity on it that fell out of the window leaves no line in the
  log. The `WARNING: activity filter: …` line that contains the same phrase
  `predates the backfill window` now appears only for an issue at the very
  edge of the window. Treat either line as an alert, not noise. Because detection
  is checkpoint-based, ordinary cron jitter and occasional skipped ticks are
  harmless (schedule accuracy affects latency, not correctness); the guarantee
  simply ends at the window's length. A realistic trigger: **GitHub disables scheduled
  workflows after 60 days of repository inactivity**, which stops the poller
  with no error anywhere. After a long gap many issues may have new activity
  at once; the poller serves them oldest change first, up to the per-cycle
  limit, so the newest requests wait for later cycles. If
  your deployment cannot tolerate the 24-hour default, set a longer
  `tracker.jira.poll.backfill_window_hours` on a release after v0.59.0. A
  configuration that declares `connections.jira` directly sets
  `connections.jira.poll.backfill_window_hours` instead. The
  scheduler is also pluggable: an external cron or Kubernetes CronJob that runs
  independently of GitHub Actions avoids the auto-disable risk.
- **Comment edits count as new activity.** The poller filters comments on the
  later of their created and updated timestamps, so editing a comment is
  detected on the next cycle. Jira bumps a comment's updated timestamp on
  modifications other than body edits too (such as visibility changes), and
  any such bump counts as activity. An edited comment, like a new one, starts
  no agent on Jira: the poller processes the issue and advances its
  checkpoint, and dispatches nothing for the comment.

Because each cron run is a fresh process, per-cycle Jira API cost is worth sizing for: a cycle loads the project's role structure (a role-list call plus one detail call per role) only when some issue it reads has an event that needs project-role resolution (no `jira` entry, or `labels: project_roles`), then, in such a cycle, makes one additional call for each distinct actor of those events below the highest role priority the first time they're seen that cycle, to check their group memberships (cached per actor for the rest of the cycle, but not across cron runs). A comment adds none of these calls. Cost scales with the number of distinct actors of those events per cycle rather than the size of the groups backing a role. The search returns each candidate's `lastCheck` with its row, so the activity filter makes no call of its own; a candidate with nothing new costs no property read or write and no comment or changelog listing. An issue's `lastCheck` is still read from the issue before it is processed. Each issue the poller reads costs one property write for the write-access check.

Two more scaling limits:

- **Every cycle lists the whole backfill window.** The search reads every issue
  that matches the query and changed within the window (the last 24 hours by
  default), 50 rows per call, including issues already handled. A longer
  window lists more issues. A project where
  many issues change each day pays for that listing every cycle, and it counts
  against the cycle's five-minute time limit. The search stops after 200 calls
  (10,000 issues at 50 per call) and logs
  `WARNING: the search stopped after <N> issues with more remaining; ...`; the
  issues beyond them are not examined that cycle. Narrow
  `tracker.jira.poll.query` (for example to a label or a subset of issue types)
  if this applies to you.
- **Comments are re-listed in full, oldest-first, every cycle.** The Jira REST API has no way to filter comments server-side by date, so `ListComments` always paginates from the start of an issue's comment history; the poller then filters client-side by timestamp. For issues with very long comment histories, this means re-fetching (and re-decoding) old comments every cycle just to discard them. Listings are capped at 10,000 entries per issue; an issue beyond that cap has its newest activity invisible to the poller (a WARNING is logged when the cap is hit). Each API response is bounded to 10MB, but the accumulated per-issue comment history is bounded only by the page cap — a per-issue byte budget is a tracked follow-up; against real Jira Cloud (which caps individual comments) the realistic worst case is tens of MB per issue.
- **Sustained Jira errors slow a cycle down.** Each Jira call retries up to 5
  times with exponential backoff, honoring `Retry-After` (capped at 5 minutes).
  While the poller is reading, those waits count against the time limits above,
  so retries cannot hold one issue for more than two minutes or the reading for
  more than five. Committing checkpoints is not limited and can still run long
  under a sustained 429 or outage; the workflow's concurrency group queues
  subsequent cron runs rather than stacking them, and a failed cycle simply
  retries from its checkpoints on the next run.

## Multi-repo polling

Multiple GitHub repos can poll the same Jira project. Each repo keeps its
own checkpoint, but all repos see the same labels. To let the repos share the
project's issues instead of each acting on all of them, turn on
[shared Jira projects](#shared-jira-projects). If each request belongs
to one repo, give each repo a poll query that selects only its own issues.
Use a Jira component or a repo-specific label to identify the repo.

These queries select one component per repo and accept both the canonical
and legacy request labels during [label migration](migrating-agent-labels.md).

| Repo | Poll query |
|---|---|
| `acme/frontend` | `component = "Frontend" AND labels in ("fs:triage:ready", "fs:code:ready", "ready-for-triage", "ready-to-code")` |
| `acme/backend` | `component = "Backend" AND labels in ("fs:triage:ready", "fs:code:ready", "ready-for-triage", "ready-to-code")` |

Set exactly one of these components before adding the request label.
With both components, both repos can pick up the request. With neither,
both skip it. Fullsend removes the request label when it starts a run or
refuses the request. The component stays on the issue.

If repos poll overlapping issues, give each repo its own fullsend account,
with a display name that
[every poller recognizes as a bot](#how-the-poller-recognizes-bots), such as
`Frontend Bot`, and do not list one repo's account in another repo's `jira`
entry. Of the labels that the repos' fullsend accounts add, each poller then
starts agents only from those that its own account adds (see
[Labels that bots add](#labels-that-bots-add)). With one shared account,
every repo that polls an issue starts agents from the labels that any of them
adds, such as the `fs:code:ready` label that one repo's triage agent adds.
With an ordinary display name, another repo treats such a label as a person's
request: it can start a run, or refuse the request and remove the label.

### Should each repo have its own poll workflow?

Yes. Each repo should contain its own `.github/workflows/fullsend-poll-jira.yml`.
The `--target-repo` flag passed to `fullsend poll` (defaulting to
`${{ github.repository }}`; an `owner/repo` slug, and one that contains `..`
is refused) controls two things:

1. **Entity property namespace.** Checkpoint and write-check properties are keyed as `fullsend.poll.{owner}.{repo}.*`, so repos `acme/frontend` and `acme/backend` polling the same Jira project write to separate property keys on each issue.
2. **GHA concurrency group.** The workflow's `concurrency.group` is scoped to the workflow file, which lives in the repo — so each repo's poll cycles queue independently.

Each repo polls on its own schedule. When one repo removes a request label
at run start or on refusal, it removes it for every repo. The original add
stays in Jira's history, but a query that requires the label can miss the
issue. A trigger that checks `event.state.labels` can also miss the request.
Even if another repo starts the code agent, an older skill can stop when
the label is missing. See the
[upgrade steps](#the-label-that-asks-for-a-run-comes-off).

### How entity properties namespace across repos

The poller stores two properties per issue, both namespaced by the target repo's `{owner}/{repo}` slug:

| Property | Key pattern |
|---|---|
| Write check | `fullsend.poll.{owner}.{repo}.writeCheck` |
| Checkpoint | `fullsend.poll.{owner}.{repo}.lastCheck` |

When `acme/frontend` and `acme/backend` both poll issue `PROJ-42`:

- `acme/frontend` writes `fullsend.poll.acme.frontend.writeCheck` and reads and writes `fullsend.poll.acme.frontend.lastCheck`.
- `acme/backend` writes `fullsend.poll.acme.backend.writeCheck` and reads and writes `fullsend.poll.acme.backend.lastCheck`.

Each checkpoint tracks what one repo has read. If two queries select the
same issue, both repos can act on the same `fs:triage:ready` label. One repo
can also remove the label before the other finds the issue.

### Candidate search with multiple repos

Each repo's poller runs its own JQL query and lists every matching issue that changed within the backfill window. Three repos polling the same project each run the whole search, and each has its own per-cycle limit.

However, more pollers against the same Jira project means more API calls per cycle. Each poller independently runs its search, fetches changelogs, and paginates comments. For large multi-repo deployments, consider:

- **Narrowing `tracker.jira.poll.query` per repo** to reduce candidate overlap. Use Jira Components or labels to segment the project (see the recommendation above), then scope each repo's query — e.g., `component = Frontend` or `labels = frontend` — so it skips issues that belong to other repos.
- **Staggering cron schedules** so pollers from different repos don't hit the Jira API simultaneously. For example, offset each repo's schedule by one or two minutes.
- **Monitoring Jira rate limits.** Jira Cloud uses points-based quotas, and multiple pollers multiply the cost. Watch for `429` responses in workflow logs — the poller retries with backoff, but sustained rate limiting slows all repos' cycles.

## Shared Jira projects

When several repositories poll the same Jira project, each one triages
every issue it sees, and one code request can start the code agent in every
repository. Set `poll.shared_jira: true` in every repository that shares the
project, and the repositories coordinate through labels on the issue (ADR
0186):

- One repository, the **lead**, runs triage for each request.
- If no repository is named as the code target, the lead runs the
  `repo-finder` agent, which reads the candidate repositories and chooses
  the targets.
- The code agent runs only in the target repositories, and one code request
  serves every target.

```yaml
tracker:
  jira:
    base_url: https://example.atlassian.net
    project: PROJ
    poll:
      enabled: true
      shared_jira: true
      # Optional: the Jira URL field that names an issue's repository (ADR 0176).
      repository_url_field: customfield_10100
```

A config that declares `connections.jira` sets the same keys under
`connections.jira.poll`. See the
[config reference](../../reference/config-reference.md#trackerjira-connection-and-polling-settings).

### Requirements

Every repository that shares the project must:

- run a fullsend release that supports `shared_jira`. An older release
  rejects the key, so its poll fails with a config error instead of
  triaging every issue;
- turn `shared_jira` on. A repository without it still triages every issue
  it sees, and logs a WARNING when it sees a coordination label;
- use the same Jira account, through the same `FULLSEND_JIRA_*`
  credentials. A coordination label added by any other account is ignored;
- use the same request labels, such as `ready-for-triage` and
  `ready-to-code`, and the same `repository_url_field`, if one is set;
- poll at least every 10 minutes, so it registers within the 15 minutes
  after a request. Polling less often is not supported;
- use a poll query that finds the issue without the request label. The
  first repository to act may remove that label, and a repository whose
  query requires it then never registers. With `shared_jira` on, the poll
  logs a WARNING when its query reads `labels`;
- keep `backfill_window_hours` at 24 or more. The default is 24;
- if it is a private GitHub repository, let the other private candidates
  read it, so that `repo-finder` can compare them (see
  [Private repositories](#private-repositories)).

This differs from the advice in [Multi-repo polling](#multi-repo-polling)
to give each repository its own account: with `shared_jira`, the labels one
repository adds are meant for the others.

### The labels

Fullsend's host code writes these labels with the shared Jira account. An
agent's output never sets them, and `fullsend issues add-label` refuses
them. Each one names a repository as `<host>/<path>` in lowercase, such as
`github.com/acme/platform` or `gitlab.example.com/group/project`.

| Label | Written by | Meaning |
|---|---|---|
| `candidate:<repo>` | each poller | This repository polls the issue and takes part in its steps. It comes off once the repository has nothing left to do. |
| `lead:<repo>` | the poller that leads | This repository holds the lead for 75 minutes. The lead's run removes it when the step is done. |
| `retry:<n>` | the poller that leads | Display only: how many lead turns failed. |
| `target:<repo>` | `repo-finder` | The code agent runs in this repository. It counts once the lead that wrote it releases its lease, and stays until a person removes it. |
| `force-target:<repo>` | a person | The code agent runs in this repository, whatever else is set. |
| `fs:<agent>:needs-human` | fullsend or a person | The step stopped for a person. |

### How a request is handled

1. A request label is added. Every repository whose poll query sees the
   issue adds its `candidate:` label within 15 minutes. A repository that
   cannot add it does not move its checkpoint, so it reads the request
   again on its next cycle.
2. After those 15 minutes, a candidate adds its `lead:` label. The earliest
   `lead:` added while no other lead is live wins. On a later cycle, the
   lead dispatches the step's agent once, if the rest of its lease covers
   the run.
3. The dispatch names the lead turn it was made for: the step's request
   and when the `lead:` label was added. Before the agent's post-script
   writes anything, the run checks that this turn is still the live lease.
   If it is not, the run writes nothing, so a run that starts late, or a
   rerun, leaves a newer turn alone. Once the post-script succeeds, the run
   removes its `lead:` label, and that ends the step.
4. A lead turn whose lease runs out without that removal has failed, and
   another candidate takes the next turn. After 5 failed turns, or when no
   eligible repository takes the lead within one lease, fullsend adds
   `fs:<agent>:needs-human` and posts a comment that says why. A step that
   is not done within the backfill window stops the same way. The comment
   is posted before the label, and is not posted twice.
5. A run that fails in a way another turn cannot fix stops the step at
   once, with the same label and comment: the agent's harness or
   configuration cannot be resolved, Jira or the forge refuses the run's
   credentials, or `repo-finder`'s output fails validation in every
   iteration. Any other failure is a failed turn.

A person can stop a step too, by adding `fs:<agent>:needs-human`.

One step runs at a time on an issue, because a `lead:` label does not name
its step. Steps open in the order of their requests in the changelog, so
every candidate opens the same step, whenever it polls. A code request with
no target waits for an open triage step, and a triage request waits for an
open `repo-finder` step. The waiting step starts when the other one ends.

### Code targets

The code agent runs only in the repositories that the first of these
names:

1. `force-target:` labels that a person added;
2. the repository in `repository_url_field`, if it is set and holds a
   valid https URL;
3. `target:` labels.

If none of these names a target, the code request waits and the lead runs
`repo-finder`. It reads the candidates, makes the `target:` labels match
the repositories it chooses, removing any others, and comments on the
issue. The targets count only once its run releases the lead, so no
repository acts on part of a choice. Each target then dispatches the code
agent from the original code request, so a slow target still runs after a
faster one removed the request label.

`target:` labels stay on the issue, so a later code request goes to the same
targets without running `repo-finder` again. To change them, remove the
`target:` labels, or add `force-target:`, which takes effect at once.

If `repo-finder` finds no target, it adds `fs:repo-finder:needs-human`. To
recover, add `force-target:<host>/<path>`. The held code request then runs
in that repository, if it is still within the backfill window; after that,
add the code request label again.

An invalid value in `repository_url_field` blocks code until a person
corrects it or adds `force-target:`.

A code request label that the issue was created with cannot wait for a
target: only a label added later is in the changelog to be read again. The
poll logs a WARNING and drops it; add the label again once a target is
set.

### Private repositories

A repository counts as public only when that is confirmed: its own forge
client reads it as public, or an anonymous read of the repository on its
host succeeds and shows it public. Any other visibility counts as private,
so a public GitHub repository and a public GitLab project can confirm each
other. The visibility `repo-finder` sees when it starts is kept: a private
candidate that leaves the issue later still keeps the reason out of the
comment.

- When any candidate is private, only a private repository may lead
  `repo-finder`, and a private repository that registers after the
  15 minutes cannot join that step.
- A repository not known to be private does not pass other repositories'
  names to its agents, and `repo-finder` names only public repositories in
  its comments.

`repo-finder` uses only credentials the run already has:

- this repository's own checkout;
- an anonymous fetch of a public candidate;
- for a private candidate, and only when this repository is private, a
  read token from the fullsend token mint (GitHub only). The candidate must
  allow each repository that may read it, in the same organization or
  another one, in its repository-level `FULLSEND_FOREIGN_TRIAGE_REPOS`
  variable:

  ```bash
  fullsend admin foreign allow --repo acme/backend --role triage \
    --caller acme/frontend
  ```

  A grant lets that repository's runs read the candidate's code whenever it
  leads `repo-finder`. Without a grant, the candidate is unreadable.

A candidate that cannot be read is named as unreadable in the comment, and
is never a target. The triage agent still reads the issue from Jira, with
all its labels, including `candidate:` labels that name private
repositories.

### Migrating to shared Jira projects

Repositories that leave `shared_jira` off are unchanged. Turning it on keeps
each repository's checkpoint, so requests the repository already handled
are not replayed.

1. **Upgrade first.** Move every repository on the project to a fullsend
   release that supports `shared_jira`.
2. **Check the requirements** in each repository: the same Jira account, the
   same request labels, and a backfill window of at least 24 hours.
3. **Turn on `shared_jira` in every repository of the project in one change
   window.** Keep the existing per-repository poll queries, such as one
   component each, at first, but remove any part that requires the request
   label, such as `labels in (...)`. A repository takes part only in issues
   its own query sees, so routing stays as it was. One thing changes: code now needs
   a target, so `repo-finder` (or a person's `force-target:`) runs before
   the code agent starts.
4. **Widen the queries** to the shared default one repository at a time.
   Each repository you widen becomes a candidate for more issues, and the
   lead and `repo-finder` take over the routing.

At the moment you turn it on:

- requests older than a repository's checkpoint are not replayed;
- requests added while a poller was stopped are handled under the shared
  rules;
- runs already in progress finish under the old rules;
- issues that several repositories already triaged keep their labels and
  comments.

While some repositories on the project still have `shared_jira` off, each of
them logs a WARNING for every issue where it sees a coordination label
added. To those repositories the label is an ordinary one, so a custom
trigger that matches any added label can match it.

### Turning shared Jira projects off

Turn `shared_jira` off in every repository of the project together.

- A code request that waits for a target is held in an issue property, not
  replayed from the checkpoint. The first cycle with `shared_jira` off
  clears the held requests of every issue it reads, so turning it on again
  later replays none of them. Before you turn it off, wait until no
  repository has open work: the search
  `labels = "candidate:<host>/<path>"` returns no issue for each
  repository. Otherwise, add the request labels again afterwards.
- `repository_url_field` may stay set. With `shared_jira` off it is
  ignored, and the poll logs a WARNING.
- The coordination labels become ordinary labels. Custom triggers can match
  them. JQL cannot match a label prefix, so remove them with exact queries,
  such as `labels in ("candidate:github.com/acme/frontend",
  "lead:github.com/acme/frontend")`, for each repository.
- Issues with `fs:<agent>:needs-human` stay for a person to handle.

## Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| 401 on Jira API calls | Invalid Jira credential | Regenerate the API token and update `FULLSEND_JIRA_TOKEN`, or create a new OAuth credential and update `FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET`. The Jira API calls use `tracker.jira.api_url`; set `FULLSEND_JIRA_EMAIL` only for a bot user's token |
| `jira: OAuth token request to "https://auth.atlassian.com/oauth/token" with FULLSEND_JIRA_CLIENT_ID and FULLSEND_JIRA_CLIENT_SECRET: unexpected status 401 (invalid_client)` | The service account's OAuth 2.0 client ID or secret is wrong, expired, or revoked | Create a new OAuth 2.0 credential for the service account and update `FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET` with `repos install --jira-client-id --jira-client-secret` |
| `authentication preflight failed: get myself: jira api: 401 Unauthorized` | The access token is missing `read:jira-user`, or the client secret is wrong. A 401 from the token endpoint is the row above | Add `read:jira-user` to the OAuth app. See [Required OAuth 2.0 scopes](#required-oauth-20-scopes) |
| `jira: set either FULLSEND_JIRA_TOKEN or FULLSEND_JIRA_CLIENT_ID and FULLSEND_JIRA_CLIENT_SECRET, not both` | Both credential types are set | Keep one. `repos install` removes the other set when you supply new credentials |
| 200 on `/myself` but 403 on issue search | Org restricts personal API tokens for project data | Ask your Atlassian org admin to allow API token access for project data |
| `::warning::jira-poll: served N issue(s) but no agent matched any of their events` | The poller evaluated labels that people added to the served issues, but no agent matched them. Only labels that people add count toward this warning: it leaves out label removals, labels that bots add and comments, typed commands included. Comments start no agent on Jira. The warning lists each issue key and event, for example `PROJ-1 (label_changed fs:code:ready added)`, and the agents considered | If the agent is missing from the list, check that it is not disabled under `agents:`. Otherwise, compare the event with the agent's harness `trigger:`, and check that the actor has the role the agent requires. See [Actor role resolution](#actor-role-resolution) |
| `list triggered harnesses: no agents could be loaded` or `list triggered harnesses: some agents could not be loaded` | The poller could not fetch or load the harness of every agent it considers (`no agents`) or of at least one of them (`some agents`). The poller fails in both cases, so an event only the unavailable agent could match is not dropped. One cause is a network failure reaching the `fullsend-ai/agents` repository. Another is an `allowed_remote_resources` list that leaves it out | Check the `::error::harness dispatch: skipping` lines for each agent. No checkpoint advances, so the next poll run retries the same events |
| No dispatches produced | No changes since last poll | Check the `lastCheck` entity property on the issue — the poller only dispatches for changes newer than this timestamp |
| Agent label changes or issue edits re-dispatch in a loop | A different Jira account made the agent's changes than the one the poller authenticates as | The poller classifies its own `/myself` account as `actor.kind: bot` and filters those events, apart from the labels it adds. The built-in agents write with the poller's own `FULLSEND_JIRA_TOKEN` and `FULLSEND_JIRA_EMAIL`. Confirm that a custom agent which adds labels or edits issues uses the same credential, not another account's token. A person's follow-up, such as adding a label, still dispatches |
| An agent starts again each time it runs on one issue | A harness trigger matches a label that its own agent adds, or a label that an agent it hands work to adds | Change the trigger so that it matches neither. Removing the label does not stop a loop: remove the trigger or the agent, and cancel the runs that already started. Past 10 labels that bots add to the issue in 24 hours, the limit stops the loop. See [Labels that bots add](#labels-that-bots-add) |
| The poll log shows `WARNING: <KEY>: label "<label>" that a bot added starts no agent: ...` | More than 10 labels that the poller's account or listed bots added landed on the issue in the 24 hours up to that label. Every such label counts, including status labels that no trigger matches, so repeated triage runs can reach the limit without a loop | Check for a loop as in the row above. The label does not start its agent later. To start the agent, a person who may start it removes the label and adds it again. Labels that bots add after that can start agents again once older additions age past 24 hours. See [Labels that bots add](#labels-that-bots-add) |
| The issues you open or edit, and the labels you remove, never dispatch | The poller's `FULLSEND_JIRA_TOKEN` belongs to your own Jira account | The poller classifies its own `/myself` account as `actor.kind: bot`, so the issues that account opens or edits, and the labels it removes, are filtered with no error. A label it adds counts as fullsend's (see [Labels that bots add](#labels-that-bots-add)). Give the poller a dedicated account; see [Use a dedicated account for the poller](#use-a-dedicated-account-for-the-poller) |
| `load project roles for PROJ: ... 401 You cannot edit the configuration of this project` | The poller read Jira project roles without Administer Projects. That happens with no `jira` entry in `.fullsend/config.yaml`, or with `labels: project_roles` | Add a `jira` entry with `write`/`triage` lists and without `labels: project_roles`, so project roles are not read, or grant the poller account the **Administrators** project role. See [Minimum Jira permissions](#minimum-jira-permissions) |
| `resolve jira list groups: ... get user groups` errors | The `jira` lists name groups, or project-role resolution found a role granted to a group, but the poller account lacks the Browse users and groups global permission | Grant Browse users and groups, or list account IDs instead of groups |
| A typed command such as `/fs-code` on a Jira issue starts nothing | Comments do not start agents on Jira, whoever writes them | Add the agent's label instead, for example `fs:code:ready`. See [Ask for an agent with a label](#ask-for-an-agent-with-a-label) |
| Request refused (with `jira` lists): nothing starts, and a label the actor added comes off | Actor is not in the `write` list (or the `triage` list for triage-level agents). The lists decide an issue being opened or edited, and a label being added under `labels: allowlist` | Add the actor's account ID or one of their groups to the right list — see [Actor role resolution](#actor-role-resolution) |
| Everyone is denied after a list moves to `groups_from` or `accounts_from`, a label they add comes off under `labels: allowlist`, and the poll log shows `<NAME> is unset or empty, so it grants no one` | The variable is unset or empty in the poll job: the secret is missing, or the managed GitHub workflow cannot pass its name (install warns) | Set the variable. On GitHub with the managed workflow, use one of the four `FULLSEND_JIRA_*` secret names and run `fullsend repos install` — see [Keeping the lists out of the repository](#keeping-the-lists-out-of-the-repository) |
| `pinned fullsend_ref "..." does not support` or `the installed scaffold's ref "..." does not support` from `repos install` | The repository's jobs run a release that predates `groups_from` and `accounts_from` | Set `fullsend_ref` to a release that includes them and run install again |
| `set groups or groups_from, not both` (or `accounts`) | One role sets both the inline list and its `*_from` form | Keep one form for that field |
| Request refused (project roles: no `jira` entry, or `labels: project_roles`): nothing starts, and a label the actor added comes off | Actor lacks `write` role in Jira project | The actor must be a member of a Jira project role named exactly "Developers" or "Administrators" — see [Project role mapping](#project-role-mapping) if you use custom role names |
| Issue opened or edited on Jira never dispatches triage | A `jira` entry is present but sets no `write` or `triage` list and not `labels: project_roles`, so opened and edited events are unresolved (with no `jira` entry, or with `labels: project_roles` and no lists, they resolve through project roles) | Add `write`/`triage` lists to the entry, or set `labels: project_roles`. See [Actor role resolution](#actor-role-resolution) |
| A label comes off and nothing is dispatched, and the poll log shows `WARNING: <account ID> may not start <agents>` | There is no `jira` entry, or it sets `labels: allowlist` or `labels: project_roles`, and the label author is not authorized by it | Add the author to the lists, or add a `jira` entry with the default `labels: jira_editors` |
| A label that triage or another bot adds starts nothing and stays on the issue, with no warning | The bot may not start the agent. Under `labels: allowlist`, no account entry names it in the list the agent needs (a group entry does not count). With no `jira` entry or `labels: project_roles`, its account holds no project role that the agent accepts. Or the bot is not the poller's account and no list names its account ID, or the agent's trigger accepts only a person's label | See [Labels that bots add](#labels-that-bots-add). To start the agent now, a person who may start it removes the label and adds it again |
| `--jira-url, --jira-project no longer supported` | The workflow still passes the removed poller flags | Remove them and set `tracker.jira.base_url`, `tracker.jira.project`, and `tracker.jira.poll.query` in `.fullsend/config.yaml` — see [Custom JQL](#custom-jql) |
| `the jira-poll driver requires tracker.jira in config.yaml` | The effective config has no `tracker.jira` site and project | Set `tracker.jira.base_url` and `tracker.jira.project` — see [Custom JQL](#custom-jql) |
| `Jira polling is disabled` and no dispatches | `tracker.jira.poll.enabled` is not `true`, or every Jira entity source sets `discovery: false` | Set `tracker.jira.poll.enabled: true`, or remove `discovery: false` from the Jira entity source to poll |
| Duplicate dispatches | `lastCheck` was cleared or missing | The poller treats a missing `lastCheck` as "never polled" and processes all recent changes. This is self-correcting — the next cycle advances `lastCheck` past the duplicates |
| Duplicate dispatches that keep happening | Two poll cycles for the same repository ran at the same time: a second workflow or job polls the repository, or a scheduler other than the managed one lets cycles overlap | The poller keeps no per-issue lock, so overlapping cycles dispatch the same requests twice. Run one poller per repository and keep its cycles from overlapping; on GitHub Actions the poll job needs a concurrency group with `cancel-in-progress: false`. See [Scheduled workflow](#scheduled-workflow) |
| `WARNING: holding <KEY>: its inputs take <N> bytes, over GitHub's limit` | A dispatch record exceeds the input budget. The poller holds the issue's records and keeps its `lastCheck` | Remove unnecessary labels so the original request can be retried. After the backfill window, add the agent's trigger label again as a new request. See [Poll coordination](#poll-coordination) |
| Duplicate dispatches every cycle for one issue, and the poll run fails (GitHub) | In every cycle, GitHub refuses one of the issue's records, or a rate limit or the 10-minute limit on sending stops the poll part way through the issue. The issue keeps its `lastCheck`, and the records sent before the refusal or the stop go out again each time; after a stop, the issues behind it are not sent either. The poll log shows `WARNING: dispatching <agent> for <KEY>: ... (lastCheck not advanced; the issue is retried next cycle)`, which says `dispatching stopped for this cycle` after a stop | Fix the cause the warning names; for a rate limit, see [Poll coordination](#poll-coordination). The repeats stop once GitHub accepts every record of the issue that the poller sends, or once its requests are older than the backfill window, when they are lost. Each repeat starts another run, so the agent can act on the same request more than once |
| Duplicate dispatches every cycle for one issue, and the poll run fails (GitLab) | The issue has more records than GitLab's pipeline creation limit allows in a minute (25 on GitLab.com), and waiting for the limit to reset would run past the issue's dispatch time limit, or another dispatch failure stops the poll part way through the issue. The issue keeps its `lastCheck`, and the pipelines created before the stop are created again each cycle. The poll log shows `WARNING: dispatching <agent> for <KEY>: dispatching stopped for this cycle: GitLab's pipeline creation limit would not reset before the dispatch deadline: ...` | See [Failures](#failures). Fewer records per issue, or a higher pipeline creation limit on a self-managed instance, let the issue finish. The repeats stop once every record of the issue is created in one cycle, or once its requests are older than the backfill window, when they are lost |
| `WARNING: processing <KEY>: check write access to <KEY>: ...` in the poll log, alone or above the error `all N active issues failed to process` or `all N issues read before the 5m0s cycle time limit failed or timed out; ...` | The Jira credential cannot write to the issue. Before it reads an issue the poller writes a property on it, which needs **Edit Issues** and, with an OAuth or scoped token, the `write:jira-work` scope (granular: `write:issue.property:jira`) | Grant the poller account Edit Issues on the project — see [Minimum Jira permissions](#minimum-jira-permissions) — or add the scope to the token. An issue that fails the check is skipped: nothing is dispatched for it and its `lastCheck` does not move, so it is read again on the next cycle. The run fails only when every issue the cycle read failed or took longer than its time limit. A cycle stopped by the five-minute limit fails with the second error when every issue read before the cut-off failed or took longer than two minutes; the issue the cut-off interrupted is not counted as failed (see **Time limits** in [Poll coordination](#poll-coordination)). The `WARNING` lines above the error give each issue's cause, which can be other than write access |
| Old label change on a newly polled issue never dispatches | Activity predates the first-poll backfill window | On an issue's first poll, activity older than the backfill window (24 hours by default) is permanently skipped (the checkpoint advances past it). To pick up older activity, scope the initial `tracker.jira.poll.query` to recently updated issues and widen it gradually, or have someone ask again by removing the label and adding it back |
| Activity during a long outage or disabled workflow is missing after resume | Poller gap exceeded the backfill window | The same window that bounds a first poll also bounds resumption — any `lastCheck` older than the window (24 hours by default) is clamped forward. Check the run log for `predates the backfill window` — if present, events in the gap may have been permanently lost. An issue with no change inside the window is not returned by the search and leaves no log line, so its lost events are not reported. Have affected users ask again by removing the label and adding it back. If stops that long can happen again, set a longer `tracker.jira.poll.backfill_window_hours` on a release after v0.59.0. A configuration that declares `connections.jira` directly sets `connections.jira.poll.backfill_window_hours` instead. See [Poll coordination](#poll-coordination) |
| GitLab Jira dispatch fails with `does not accept Jira work items` | The project's scaffold predates Jira dispatch | Rerun `fullsend repos install` for the project and merge the scaffold update. See [GitLab runtime](#gitlab-runtime) |
| `WARNING: skipping event … for issue …: normalized event: …` in the poll log | The poller could not map the Jira event to a valid normalized event (for example a non-numeric issue id, or an author with neither an `accountId` nor a `name`) | The event is never dispatched: the checkpoint advances past it (for a GitLab target, once the issue's other dispatches succeed; until then each retry logs the warning again, see [Failures](#failures)) — unless *every* event of the cycle was dropped (failed validation or failed matching), in which case the poll fails and no checkpoint advances (see the next two rows). For an author with neither `accountId` nor `name`, have another account remove the label and add it back: that change maps cleanly. A non-numeric issue id belongs to the issue, so no new activity on it maps; report it to fullsend with the log line, which names the raw id Jira sent (an id the Jira UI does not show). An issue served without a `labels` field is treated as unlabeled, not skipped |
| The poll fails with `all N events this cycle failed normalized-event validation` | Every event of the cycle was dropped for failing normalized-event validation — either a systemic cause (a Jira response-shape change, or an adapter gap) or the cycle's one event being bad: the guard counts events, not issues, so a single bad event in a one-event cycle is "every event" | No checkpoint was advanced, so the events are retried next cycle — and, while the dropped events are the cycle's only activity, every cycle: the red runs repeat until the events age past the first-poll backfill floor (24h by default) or another issue produces a valid event. Read the per-event `WARNING: skipping event …` lines above the error for the cause; if they name one cause for every issue, the Jira response shape may have changed — report it to fullsend with the log lines |
| The poll fails with `all N events this cycle were dropped before dispatch (… failed matching)` | Comments do not count as events here. Every remaining event was dropped before dispatch and at least one failed trigger matching — either the matcher errored on each event, or a mixed cycle where the remaining events failed validation; the error's counts say how many of each | No checkpoint was advanced, even for an issue with only comments. The events are retried next cycle — with the same bound as failed validation: the red runs repeat until the events age past the first-poll backfill floor (24h by default) or another issue produces a valid event. Read the per-event `WARNING: skipping event …` and `WARNING: matching event …` lines above the error for the cause — when the error lists both counts, inspect both kinds of warning. A matcher that errors on every event is a harness trigger or execution-ref problem, not a Jira problem |
| The poll fails with `all N events this cycle failed normalized-event validation` and the per-event warnings name `entity.key "P-1" is not a Jira work item key` (every cycle) | The Jira project's key is a single character, which exists only on legacy Server/Data Center deployments: the config gate accepts it (`jiraProjectKeyRe`), but a Jira work item key requires a two-or-more-character project part, so every event of the project fails validation | Such a project cannot be polled by this driver. No checkpoint advances, so the failure repeats every cycle; report it to fullsend with the log lines |
| Triage or code results do not appear on the Jira issue | The built-in agents are pinned to a release that predates Jira result writes | Use built-in agents from the agents release that follows v0.52.0, or later. Re-pin a harness registered with `source:` or composed with `base:` with `fullsend agent update <name>`. See [Where built-in agent results appear](#where-built-in-agent-results-appear) |
| Code run skipped; the Jira issue has a comment starting `An open pull request already addresses <KEY> — skipping automated implementation.` | An open pull request written by a person names the issue key in its title or description. Bot pull requests do not count | Close the pull request, or edit its title and description so they no longer name the issue key. Then add the `fs:code:ready` label to the Jira issue again, removing it first if the issue still has it. See [If the code agent skips the run](#if-the-code-agent-skips-the-run) |
| Code run skipped; the Jira issue has a comment starting `<KEY> has child issues — skipping automated implementation.` | The issue has child issues, open or closed. Subtasks do not count | Ask for the code agent on the child issues instead. `/fs-code --force` is not available from a Jira issue. See [If the code agent skips the run](#if-the-code-agent-skips-the-run) |
| Code step fails after the PR or MR was created | The Jira write of the code-stage update failed | Check the step log for the Jira error, and confirm the Jira credentials reach the agent job, that `tracker.jira.base_url` is set (a missing or invalid setting stops a Jira-sourced run before the sandbox, with a `jira-sourced run:` error in the run log), and that the account can comment on the issue. A re-run posts a new update comment rather than editing the earlier one |

## See also

- [CEL Triggers Reference](cel-triggers-reference.md) — NormalizedEvent fields and routing rules
- [Bring Your Own Agent](bring-your-own-agent.md) — adding custom agents
- [Configuring agent behavior](customizing-agents.md) — harness configuration
- [Issue commands](issues-commands.md) — `fullsend issues get`, `find-duplicates`, `create`, `post-comment`, `transition`, `add-label`, `remove-label`, `list-components`, `add-component`, `remove-component`, `get-fields`, and `set-fields`, including Jira
- [Enabling fullsend on private repositories](../infrastructure/private-repositories.md#private-jira-projects-need-a-private-repository) — why a private Jira project needs a private repository
