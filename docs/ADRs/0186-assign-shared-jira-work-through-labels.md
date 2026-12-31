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
explicit target repositories. A new `poll.shared_jira` setting enables it for
every project that the repository's Jira connection polls. Without the
setting, dispatch does not change; a poller that sees a coordination label
added only logs a warning, so a project where some repositories lag behind is
visible.

| Label | Written by | Meaning |
|---|---|---|
| `candidate:` | Poller | The repository polls the project and can be chosen; removed once it has nothing left to do |
| `lead:` | Poller | The repository is running the current step; a lock |
| `retry:` | Poller | Shows how many turns failed; for display only |
| `fs:<agent>:needs-human` | fullsend | The step stopped and waits for a person |
| `target:` | `fullsend repo-finder apply`, from the `repo-finder` post-script | The repository chosen for the code; can be several |
| `force-target:` | A person | The repository a person chose; overrides every `target:` |

1. **Labels have fixed writers.** Only deterministic host code writes the first
   five, and an agent's output can never add or remove any of the six. The
   poller counts them only when Jira's changelog shows that the shared fullsend
   account added them, and counts failed turns from the changelog, not from
   `retry:`. `force-target:` counts only when a person added it.
   With the setting on, `fullsend issues add-label` and `remove-label`
   refuse the five prefixed labels.
2. **One lead per step.** Triage and `repo-finder`, a new built-in agent, run
   only in the lead repository. The earliest valid `lead:` label added while
   no other lead is live wins, and the lead dispatches its run on a later
   cycle. A run starts only if the rest of the lease covers its budget plus a
   setup margin. Before the post-script writes, the run's host code confirms
   that it still leads, and writes nothing if it does not. Once the
   post-script succeeds, the run removes its own `lead:` label, which ends the
   step; a lead turn whose lease runs out without that removal has failed.
   While another repository leads, a repository dispatches nothing for that
   issue.
   One step is open on an issue at a time, because a `lead:` label does not
   name its step. A waiting step starts when the open one ends, at a time
   every candidate reads the same way from the changelog, with its own
   registration window.
   Unfinished steps do not depend on Jira changes or on the backfill window.
   Each cycle, every poller also searches for issues that carry its own
   `candidate:` label, with no `updated` restriction, so it finds every open
   step, including on the first cycle after an outage; the ordinary search of
   [ADR 0085](0085-serve-every-changed-jira-issue.md) keeps its window. For
   these issues the poller reads the changelog from the request on, not from
   its clamped checkpoint, and checks the registration and lease deadlines.
   Each poller records the requests it still has to serve in an issue
   property of its own, so its checkpoint advances as before and it replays
   only those requests.
   So a lead that crashes without writing to Jira is still replaced. A step is
   done when the lead's run removes its `lead:` label or `needs-human` stops
   it. A
   step not done within the backfill window stops with `needs-human`. Each
   candidate removes its own `candidate:` label once it has nothing left to do
   for the request: the step stopped with `needs-human`, or targets are set and
   it is not one, or it saved its checkpoint past the request as a target. A
   new request registers candidates again.
3. **Lead failures are bounded.** The next elected lead retries a temporary
   failure. A fatal failure, or five failed turns, stops the step with
   `needs-human` and a comment. A new request starts fresh. If no eligible
   repository has taken the lead one lease after registration closes, or after
   the last lease expired, any candidate's poller stops the step the same way,
   with a comment that no eligible lead is available; every poller also logs
   a warning. The comment is posted only while the label is absent, with the
   same best effort as the lock. A `needs-human` label left from an earlier
   stop is removed and added again, so the changelog records the new stop.
4. **Code needs a target.** The code agent runs only in target repositories:
   those in `force-target:`, else the repository in the ADR 0176 field, else
   those in `target:`. The poller reads the ADR 0176 field only when the
   `poll.repository_url_field` setting names it; an invalid value there blocks
   code until a person corrects it or sets `force-target:`. Other agents are
   unaffected. Code failures are not retried automatically and do not affect
   other targets.
5. **One request serves all targets.** With `shared_jira`, each poller also
   selects issues that carry its own `candidate:` label, so removing
   `fs:code:ready` hides the issue from no target. A target acts on the
   original addition of `fs:code:ready` in Jira's changelog, not on the
   current labels. Until targets are set, `repo-finder` is the open step, and
   item 2's search finds the issue. Each target keeps the request in its issue
   property from item 2 until it acts on it. Delivery has the guarantees of
   Jira polling today, neither exactly once nor at least once. A target
   dispatches the same addition again if it saves the dispatch batch and then
   fails to save its checkpoint and that property; that cycle fails visibly,
   and
   [ADR 0106](0106-serialize-agent-runs-and-coalesce-subsequent-events.md)
   runs the second run after the first. A target loses the request in the
   hand-off cases that ADR 0085 accepts on GitHub: the dispatch step fails
   after checkpoints are committed, or GitHub discards the job output. No
   agent repeats the request, so the
   existing dispatch authorization applies unchanged and
   [ADR 0172](0172-let-bot-added-labels-start-agents-on-jira.md) needs no
   exception. On an issue without a target, the code request opens the
   `repo-finder` step, and the lead dispatches `repo-finder` from that
   request, leaving its label on the issue. That step ends when targets are
   set, when the ADR 0176 field is invalid, or when the request is no longer
   held.
6. **Targets come from candidates.** `repo-finder` compares the issue with the
   current code of every live candidate and sets targets only when the code
   supports them; otherwise it asks a person. Repository content is untrusted
   input. `fullsend run` reads the candidates on the host before the agent
   starts, and only while the run still leads, as
   [Reading candidates](#reading-candidates) describes. The snapshots are
   copied into the sandbox, not mounted, so the agent cannot change what the
   host checks when it writes `target:`. Before writing, the host also checks
   the targets against the live issue and the candidates' visibility.
   `repo-finder` names a candidate it cannot read and never makes it a target.
7. **Private repositories stay private.** A visibility that the forge does
   not report counts as private. Any candidate may lead triage, which needs
   only the issue. If any candidate is private, only private
   repositories may lead `repo-finder`, because it reads every candidate's
   code. Otherwise a public repository may lead it, because no private name is
   at stake; a private repository that registers later cannot join a step that
   has already started.
   The poller drops the coordination labels from every dispatched event and,
   for a repository not known to be private, removes the names of
   repositories not known to be public from comments and other agent
   context. `repo-finder` names only public repositories in its issue
   comment. Dispatch inputs of a public repository never name a private one,
   and its runs never read a private one's code. The triage agent still reads
   the issue live from Jira, with all its labels, so a public lead's triage
   run can see `candidate:` labels that name private repositories.
8. **Coordination labels are reserved.** `candidate:`, `lead:`, `retry:`,
   `target:` and `force-target:` never reach harness trigger matching: their
   additions and removals produce no harness event, and no trigger can match
   them.

The labels carry a lowercase `<host>/<path>`, compared without regard to case.
That does not fit the `fs:` naming limits of
[ADR 0103](0103-default-agent-label-naming-convention.md), so they stay outside
that namespace. Because item 8 keeps them from starting any agent, they do not
count toward ADR 0172's limit on bot-added labels.

### Reading candidates

Credentials never enter the sandbox
([ADR 0017](0017-credential-isolation-for-sandboxed-agents.md)). The lead's
host-side step fetches each candidate's code and gives `repo-finder` only the
snapshots. It takes them inside `fullsend run`, not in a pre-script, because
only `fullsend run` holds the OIDC credential that the mint needs
([ADR 0073](0073-named-mint-privilege-levels.md)). It uses only credentials
the run already has, and for each candidate the first route that works:

1. **The lead's own repository:** the run's own checkout.
2. **A public candidate:** no credential.
3. **A private GitHub candidate under the same mint, read by a private
   lead:** a mint token at the triage role's `read` level, scoped to that one
   candidate. The mint's existing grants apply: the candidate allows it by
   listing the other candidates in its repository-level
   `FULLSEND_FOREIGN_TRIAGE_REPOS` variable
   ([ADR 0083](0083-repo-level-foreign-allow-list.md)), which
   `fullsend admin foreign allow --repo` sets. The grant is configuration,
   not a secret.

A candidate that no route can read is unreadable, and so is any candidate
not known to be public when the lead is not known to be private. A missing
grant makes a candidate unreadable without failing the step. `repo-finder`
names it in its comment, within item 7's rules for private names. It sets
targets only among readable candidates, and otherwise stops with
`needs-human`, so a person can set `force-target:`.

No operator token or other new secret is used. GitLab has no equivalent of
the mint grant here, and project access tokens cannot read other projects, so
a GitLab lead reads only its own project and public candidates. A read-only
operator token, or reading through the GitLab CI job-token allowlist, may
follow later; this ADR does not decide it.

## Forge scope

Applies to Jira issues with GitHub and GitLab target repositories, which can
share one project. GitHub and GitLab issues are unaffected. Forgejo is not
covered, because fullsend does not read Jira for it. Reading a private
candidate works only between GitHub repositories under one mint, and only for
a private lead; elsewhere `repo-finder` reads only its own repository and
public candidates.

## Migration

Today each repository polls with its own checkpoint, some with one query per
repository keyed on a component, and each pins one fullsend version whose
config keys are checked strictly.

Some things need no migration. Repositories that leave `shared_jira` off,
which is the default, are unaffected. Checkpoints keep their property keys and
format, so a repository that turns the setting on continues from its existing
checkpoint, with no data migration and no replay. `shared_jira` and
`repository_url_field` are accepted in both the tracker and the connection
form of the poll configuration, and the legacy translation carries them over.

The rollout order, which the "Migrating to shared Jira projects" section of
the Jira integration guide describes:

1. **Upgrade first, enable second.** Move every repository on the project to a
   supporting version, which also pins an agents version with `repo-finder`
   and the label refusal. An older version rejects the unknown setting, so its
   poll fails visibly with a config error instead of triaging every issue.
2. **Check the prerequisites** in each repository: the same Jira account and
   credentials everywhere, the same request labels, a backfill window of at
   least 24 hours, and `FULLSEND_FOREIGN_TRIAGE_REPOS` grants between private
   GitHub candidates. The default window is 24
   hours, so only repositories that lowered it are affected; validation
   rejects less and points to the guide.
3. **Enable on all repositories in one change window, keeping today's
   per-component queries.** A repository registers as a candidate only for
   issues its query sees, so routing stays as it is today. One thing changes:
   code now needs a target, so `repo-finder` or a person's `force-target:` runs
   before code starts.
4. **Widen the queries one repository at a time** to the shared default. Each
   widened repository becomes a candidate for more issues, and lead election
   and `repo-finder` take over the routing.

Issues in flight at the switch:

- Requests older than a repository's checkpoint are not dispatched again.
- Requests it had not yet seen, such as those added while its poller was down,
  are new requests under the shared rules: registration, then the lead, then a
  target.
- Runs already started finish under the old rules; removing the request label
  when a run starts is unchanged.
- Issues that several repositories already triaged keep their duplicate labels
  and comments; nothing is cleaned up retroactively.

To roll back, turn the setting off in every repository of the project
together. Requests a repository still holds in its issue property are dropped,
not replayed, so the guide says to wait until no repository has open work, or
to add the request labels again afterwards. The coordination labels then
become ordinary labels, which custom triggers can match.

## Consequences

- All repositories on a project can use one configuration, and repositories not
  involved in an issue start no run and post no comment.
- A crashed lead is replaced after at most one lease, initially 75 minutes, so
  the setting requires a backfill window of at least 24 hours.
- The lock is best effort, because Jira has no conditional update. A rare double
  run wastes tokens and can add a second comment; the check before writing leaves
  only a brief window in which both could set targets.
- Delivery is neither exactly once nor at least once. A failed checkpoint write
  can start a second code run in the same target, so code runs must stay safe
  to repeat, as ADR 0063 already expects. A lost request shows as a target
  with no run. A person recovers it by adding `fs:code:ready` again with
  `force-target:` naming only that repository; otherwise every target runs the
  request again.
- Steps on one issue run one at a time, so a triage request made while
  `repo-finder` runs, or a code request made during triage, waits for the open
  step to end.
- Triage never waits for a particular kind of repository. If any candidate is
  private, `repo-finder` needs a private candidate that keeps polling. When
  none takes the lead, `repo-finder` waits for a person with `needs-human`,
  rather than falling back to a public repository, and the person can set
  `force-target:` instead.
- Repositories that poll less often than every 10 minutes, such as on GitLab.com
  Free, can miss the initial 15-minute registration wait and are supported only
  with a longer wait.
- All repositories on a project must run a supporting version, share one Jira
  account and use the same request labels, and sharing a project means
  trusting its editors: they can
  redirect work with `force-target:`, although starting an agent still needs
  the existing authorization.
- Each candidate runs a second search each cycle, for issues that carry its
  `candidate:` label, and re-reads their changelogs, which adds Jira API calls
  per poll cycle. Removing the label once a candidate is done keeps that search
  to open work.
- Private GitHub candidates must grant each other triage `read` access with a
  repository variable. A missing grant does not fail anything, but it narrows
  what `repo-finder` can compare. A grant lets the lead of any listed
  repository read the granting repository's code.
- Candidates on another forge or host, and private GitLab projects, are
  unreadable, because `repo-finder` adds no secret; it names them as
  unreadable, and a person routes the work with `force-target:`.
- A public lead's triage run can see the names of private candidates in the
  issue's labels, which anyone who can read the issue also sees; keeping them
  out of that run's logs and artifacts is left open.
