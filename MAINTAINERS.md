# Maintainers

Maintainers are the stewards of the project as a whole. They are
members of the [@fullsend-ai/maintainers](https://github.com/orgs/fullsend-ai/teams/maintainers)
team referenced in [CODEOWNERS](CODEOWNERS).

Maintainer is a role on the [contributor ladder](LADDER.md), above
Write. That document holds the criteria and the request process for
every role, including this one.

## What maintainers do

People with the Write role can approve and merge pull requests, so
day-to-day review does not depend on maintainers. Maintainers carry
these additional responsibilities:

- **Decide who holds each role.** Approve or object to role requests at
  every level above Vouched, with reasons. See
  [Requesting a role](LADDER.md#requesting-a-role).
- **Approve changes to how the project is governed.** That means the
  [files reserved for maintainers](LADDER.md#files-reserved-for-maintainers)
  in this repository, and every file in
  [fullsend-ai/org](https://github.com/fullsend-ai/org).
- **Steward the project's direction.** Take part in architecture
  decisions and roadmap discussions. Approve architecture decision
  records: each one needs two maintainers, as
  [Working with ADRs](CONTRIBUTING.md#working-with-adrs) describes.
- **Review work outside your own area.** Pick up cross-cutting changes
  and changes that no one else is placed to judge.
- **Uphold standards and handle disputes.** Enforce the project's
  [contributing guidelines](CONTRIBUTING.md),
  [commit conventions](COMMITS.md), and review etiquette. Contributors
  turn to maintainers when a review is stuck or a norm is in question.
- **Stay active.** See [Time commitment](#time-commitment) and
  [Inactivity and removal](#inactivity-and-removal).

## Becoming a maintainer

The criteria are in [LADDER.md § Maintainer](LADDER.md#maintainer).
The request process, including who approves and how objections work,
is in [LADDER.md § Requesting a role](LADDER.md#requesting-a-role).

## Time commitment

Maintainership is a commitment to ongoing participation, not a one-time
title. While there is no fixed hour-per-week requirement, maintainers
are expected to remain active — reviewing PRs, responding to issues, and
staying current with project direction. If you are unable to participate
for an extended period, let the team know so coverage can be adjusted.

## Inactivity and removal

Maintainer permissions are elevated access. Permissions held by people
who no longer take part in the project add security risk and leave the
list of code owners out of date. This section describes how inactive
maintainers are removed. Removal for inactivity is not punitive.

### Inactivity threshold

A maintainer is considered inactive after **6 months** with no
maintainer activity in any public repository of the
[fullsend-ai](https://github.com/fullsend-ai) organization. Maintainer
activity includes:

- Reviewing pull requests
- Authoring or driving merged changes
- Triaging issues (labeling, commenting, closing duplicates)
- Taking part in issue, pull request, or discussion threads about
  project direction

This matches the inactivity reason for revoking access in the
[contributor ladder](LADDER.md#revoking-access).

A planned leave announced to the team in advance does not count toward
the threshold. Tell the team when the leave starts and roughly when you
expect to return.

### Prior notification

A maintainer is never removed for inactivity without notice first. Any
maintainer who notices that another maintainer has passed the threshold
may start the process:

1. **Open a notification issue** in
   [fullsend-ai/org](https://github.com/fullsend-ai/org). Mention the
   inactive maintainer by GitHub username, state the date of their last
   maintainer activity, and link to this section.
2. **Contact the maintainer directly** as well, through any channel the
   team normally uses to reach them, and note in the issue that you did.

### Grace period

The maintainer has **30 days** from the date of the notification issue
to respond on it. During the grace period, the maintainer can:

- Confirm that they intend to stay active. The issue is closed and no
  change is made.
- Declare a planned leave, with an expected return date. The issue is
  closed and no change is made.
- Step down voluntarily, as described in [Stepping down](#stepping-down).

If the maintainer does not respond within the grace period, the
removal goes ahead.

### Removal

Removal follows the steps in
[LADDER.md § Revoking access](LADDER.md#revoking-access), with the
notification issue as the removal issue:

1. Two maintainers approve the removal by commenting on the
   notification issue. The maintainer who opened the issue may be one
   of them.
2. Once the grace period has passed with no response, a maintainer
   comments `/fs-code` on the issue. The code agent checks the
   approvals and the grace period, and opens a pull request against
   [peribolos.yaml](https://github.com/fullsend-ai/org/blob/main/peribolos.yaml)
   in [fullsend-ai/org](https://github.com/fullsend-ai/org). It removes
   the username from the maintainers team, from the Write and Triage
   teams, and from the admins team if they are on it. Inactivity
   removes every role above Vouched and the Admin role, because the
   6-month threshold applies to each of them.
3. A maintainer or an admin approves and merges the pull request. The
   notification issue is then closed.

Code ownership follows team membership. [CODEOWNERS](CODEOWNERS) names
the maintainers team and the Write team, not individual users, so
removing someone from those teams also removes their code owner
approval. No per-user CODEOWNERS edit is needed. If CODEOWNERS ever
lists individual users, the removal pull request must also remove the
username there.

### Returning

A former maintainer removed for inactivity is welcome to return. Open a
new request through the normal
[request process](LADDER.md#requesting-a-role).

## Team meetings and communication

Becoming a maintainer does not automatically include an invitation to
internal team meetings or private communication channels (such as
Slack). These spaces are managed separately. As the project's
maintainer community grows, we intend to establish public channels for
maintainer coordination — but that infrastructure is not yet in place.

## Stepping down

If you no longer wish to serve as a maintainer, open an issue in
[fullsend-ai/org](https://github.com/fullsend-ai/org) that says so, as
[Revoking access](LADDER.md#revoking-access) describes. A maintainer
can open it for you if you confirm in a comment on it. You will be
removed from the `@fullsend-ai/maintainers` team. Any other role you
are listed under stays as it is. If you are not on the Write teams and
want to keep approving pull requests, request the Write role as
[Requesting a role](LADDER.md#requesting-a-role) describes. Stepping
down is normal and carries no stigma. Contributions are always welcome
regardless of maintainer status.
