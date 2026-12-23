---
title: "182. Let labels set at issue creation start agents on Jira"
status: Accepted
relates_to:
  - agent-architecture
  - security-threat-model
topics:
  - authorization
  - jira
  - polling
  - dispatch
---

# 182. Let labels set at issue creation start agents on Jira

Date: 2026-12-22

## Status

Accepted

## Context

On Jira, a person asks for an agent by adding a label
([ADR 0096](0096-request-agents-on-jira-by-label-only.md)), and the
`jira-poll` driver finds label additions in the issue's changelog. Jira writes
no entry there for a label set while creating an issue, and a request for such
entries was closed as Won't Fix
([JRACLOUD-34198](https://jira.atlassian.com/browse/JRACLOUD-34198)). So an
issue created with `fs:code:ready` does not start the code agent, and neither
the issue nor the poll log says why. Someone has to take the label off and add
it again ([#10655](https://github.com/fullsend-ai/fullsend/issues/10655)).

On GitHub, an issue created with that label does start the code agent. GitHub
reports each label on a new issue as added, and its API drops labels set by
anyone without push access
([GitHub docs](https://docs.github.com/en/rest/issues/issues#create-an-issue)).
We found no Atlassian page that says Jira drops a label set by someone who may
create an issue but not edit it. The default rule for a `jira` entry,
`labels: jira_editors`, accepts a label that a person adds because Jira asks
for the Edit Issues permission first
([ADR 0153](0153-authorize-jira-poll-actors-without-project-administration.md)).
Creating an issue takes a different permission, Create Issues
([Atlassian docs](https://support.atlassian.com/jira-cloud-administration/docs/work-item-permissions/)).

This ADR aims to let a label set at creation start an agent without letting
everyone who can file an issue start one.

## Options

- **Start nothing, and document that as intended.** A request made at creation
  would still be lost, and asking would still take a second edit. A repository
  can already name who may start agents, so refusing those people here adds no
  protection.
- **Accept the label as `jira_editors` accepts one added later.** Someone who
  can file an issue but not edit it might then start an agent that writes code.
  The poller cannot check for Edit Issues itself, because Jira answers that
  question about another account only for administrators (ADR 0153).
- **Let each trigger read the labels of an opened issue.** Every trigger,
  custom ones included, would have to change, and the label would stay on the
  issue, because a run takes off only a label whose addition started it.
- **Count the label as added by the issue's creator, and check that account
  against the repository's lists or Jira project roles** (chosen).

## Decision

We count a label set at issue creation as added by the issue's creator, so that
a Jira issue can be filed with its request already on it. The label starts an
agent only when the creator has the role that agent needs, from the `jira`
entry's lists or from a Jira project role.

1. **Which labels.** The poller looks for these labels on the first poll of an
   issue created inside the backfill window (the last 24 hours by default,
   [ADR 0085](0085-serve-every-changed-jira-issue.md)), which is also when it
   reports the issue as opened. It reads the issue's labels before its
   changelog, and a label counts when no changelog entry has added or removed
   it. A label taken off before that poll starts nothing. The changelog entry
   for its removal still shows that it was set, but counting it from there would
   repeat an answered request each time the issue's checkpoint (`lastCheck`) is
   reset inside the window. A label taken off and added again is an ordinary
   addition by whoever added it. When reading the changelog fails, nothing
   starts, the poll log has a warning, and the next poll reads the issue again,
   as today. When the changelog is longer than the poller reads (10,000
   entries), no label counts, and the poll log says so. The window does not
   change, so enabling polling on an existing project does not turn the labels
   its older issues were created with into requests.
2. **Whose permission.** The creator's, not the reporter's, because the creator
   is the account that made the issue
   ([Atlassian docs](https://support.atlassian.com/jira-software-cloud/docs/jql-fields/)).
   A label copied to a cloned issue counts the same way, for the account that
   made the clone. When Jira returns no ID for the creator, there is no account
   to check, so the label starts nothing and stays on, and the poll log has a
   warning. Otherwise the creator needs the role that each matched harness
   requires, and the repository's `jira` entry decides where the role comes
   from:
   - `jira_editors` (the default) and `allowlist`: the `write` and `triage`
     lists decide. Without lists, no one is authorized.
   - `project_roles`, or no `jira` entry: the creator's Jira project role
     decides.
3. **Bots.** A bot's label counts only when the bot is the poller's own account
   or is listed by account ID, as
   [ADR 0172](0172-let-bot-added-labels-start-agents-on-jira.md) decides for
   labels that bots add later. It also needs the role above, so under
   `jira_editors` and `allowlist` even the poller's own account must be listed.
   ADR 0172's per-issue limit does not count these labels, because it stops
   loops on one issue and an issue is created only once. Its rule that hand-offs
   must be acyclic does apply to agents that file labelled issues, and no limit
   stops a chain that breaks it.
4. **What triggers and the gate see.** The poller emits a label-added event, so
   triggers do not change. Its `source.raw_type` is `issue`, where an addition
   from the changelog has `changelog`. It carries the issue's creation time and
   no changelog entry ID. The dispatch gate applies the Edit Issues rule of
   `jira_editors` only to additions marked `changelog`. The implementation
   updates
   [Authorization Contract v1](../normative/authorization/v1/README.md) and the
   [`jira-poll` adapter](../normative/normalized-event/v1/jira-poll-adapter.md)
   page to match.
5. **How the request is answered.** As ADR 0096 decides, the label comes off
   when the run starts or when a person's request is refused, and it no longer
   counts after that. While the label is still on, because the run has not
   started yet or removing it failed, it counts again whenever the first poll
   repeats inside the window. One request can then start an agent more than
   once, as a label added later can today, and
   [ADR 0063](0063-polling-based-work-discovery.md) leaves such repeats to the
   agent's concurrency group. The first poll repeats when someone resets the
   checkpoint, which anyone with Edit Issues can do, or when the poller could
   not send one of the issue's runs or save the checkpoint. When a bot may not
   start the agent, its label stays on, as a label it adds later does.
6. **The opened event.** The poller still emits it. When it and the label start
   the same agent, one run starts, for the label. When they start different
   agents, both run. The label's run is sent first, so that if sending it fails,
   the label is still on for the next poll. Triage, for example, takes
   `fs:code:ready` off when it starts.

## Forge scope

Applies to issues that the `jira-poll` driver reads, the same under GitHub
Actions and GitLab CI. Nothing changes for issues on GitHub and GitLab, where a
request label set at creation already counts as added. GitHub sends a label
event for it, and the GitLab poller compares an issue's labels with the ones it
last saved, of which a new issue has none. Forgejo is not affected, as fullsend
does not read Jira for it.

## Consequences

- A script can file an issue that is ready for work in one step, once its
  account is authorized. As ADR 0172 notes, the issue's text stays untrusted,
  and if a listed account runs automation rules, anyone who can fire them can
  start agents.
- Under `jira_editors`, when the creator is a person who is not on a list, a
  request label set at creation still starts nothing, but it now comes off, with
  a warning in the poll log. Adding it again starts the agent, as today.
- The change applies at upgrade and has no setting of its own. The
  implementation must be marked breaking (`!`), ship with a release note, and
  document the opt-out: a harness override trigger that accepts a Jira label
  addition only when its `source.raw_type` is `changelog`.
- With the default agents, an issue created with `fs:code:ready` can start
  triage and the code agent together. If triage then promotes the issue, it can
  ask for the code agent a second time, which on a GitHub target cancels the
  first run until
  [ADR 0106](0106-serialize-agent-runs-and-coalesce-subsequent-events.md) is
  implemented there. An issue created with `fs:triage:skip` as well asks for the
  code agent alone.
- When several repositories poll one issue, the first to start or refuse the
  request takes the label off, and a repository that polls later never sees it.
  So a repository that does not authorize the creator can cancel a request meant
  for another. The Jira guide asks for separate poll queries when each request
  belongs to one repository.
