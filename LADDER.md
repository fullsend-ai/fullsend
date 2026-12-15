# Contributor Ladder

This document defines the contributor roles in the fullsend-ai
organization and how to request each one. Vouched, Triage, Write, and
Maintainer form a ladder. Each role grants additional capabilities and
carries additional expectations. Admin is a separate role that sits
beside the ladder (see [Admin](#admin)). No role is granted
automatically. Each one requires a request, a track record, and
approval.

The ladder is organization-wide. Merged PRs and substantive reviews in
any public repository under the
[fullsend-ai](https://github.com/fullsend-ai) organization count toward
the track record for each role — not only contributions to this
repository. Vouched is org-wide as well: one vouch, requested through
this repository's
[Vouch Request](https://github.com/fullsend-ai/fullsend/discussions/new?category=vouch-request)
discussion, admits you to every fullsend-ai repository that runs the
vouch gate. See [CONTRIBUTING.md](CONTRIBUTING.md) for the request
process.

This document holds the criteria and the request process for every
role. [MAINTAINERS.md](MAINTAINERS.md) describes what maintainers do,
the time commitment, and how inactive maintainers are removed.

**A good place to start is reviewing existing pull requests.** Reviewing
teaches you the codebase, the project's direction, and its conventions,
and it gives contributors and agents useful feedback. Substantive
reviews count toward the Triage role on equal footing with merged PRs,
so you do not need a merged PR of your own to advance. See
[Demonstrating readiness](#demonstrating-readiness) for what reviews
and other contribution evidence should look like.

## Roles

### Vouched

**What it means:** You have been approved to submit pull requests from
your own fork, including work produced manually or with tools outside
Fullsend.

**What it unlocks:**

- PRs are no longer auto-closed by the vouch gate
- You can contribute code, docs, and tests

**Criteria:**

- Describe what you want to work on and why
- Write the request yourself (not AI-generated)

**How to check:** Your GitHub username is listed in
[`.github/VOUCHED.td`](https://github.com/fullsend-ai/fullsend/blob/vouched/.github/VOUCHED.td)
on the `vouched` branch.

**How to request:** Open a
[Vouch Request](https://github.com/fullsend-ai/fullsend/discussions/new?category=vouch-request)
discussion. A writer or a maintainer will review and comment `/vouch`
if approved. The `vouch-command` workflow then adds you to
[`VOUCHED.td`](https://github.com/fullsend-ai/fullsend/blob/vouched/.github/VOUCHED.td)
and closes the request discussion automatically.

**Who approves:** Any single writer or maintainer.

### Triage

**What it means:** You have GitHub `triage` collaborator access on the
repository.

**What it unlocks:**

- `/fs-triage` and `/fs-review` slash commands (observation agents)
- Ability to label, close, and reopen issues. A triage user can apply
  labels such as `ready-to-code`, but that label only dispatches the code
  agent when applied by a user with `write` access or by an agent bot.
  A `/ok-to-test <sha>` comment from a triage user does not authorize the
  optional Forgejo behaviour suite in this repository. Ask someone with
  the Write role to comment it.
- Pull requests from any author, forks included, run the behaviour and
  playback scenarios on the GitHub emulator automatically (the required
  `behaviour-github-emulator` check).
  `/ok-to-test <sha>`, from someone with the Write role, authorizes the
  optional Forgejo behaviour suite on your PRs; `/ok-to-test <sha> live`
  also runs the live behaviour and playback suites.

**Criteria:**

- Already vouched
- At least 2 [substantive reviews](#substantive-reviews) or merged PRs,
  in any combination, that are high quality. For example, two substantive
  reviews, one review and one merged PR, or two merged PRs all meet
  the minimum. Merged PRs include
  [agent-authored PRs you drove](#agent-authored-prs-and-assignment).
- Responsive to feedback on your contributions — on changes you drove
  and in review discussions you took part in

**How to check:** Your GitHub username is listed under `triagers` or
`fullsend-triagers` (a new grant adds you to both) in the `teams:`
section of
[peribolos.yaml](https://github.com/fullsend-ai/org/blob/main/peribolos.yaml)
in the [fullsend-ai/org](https://github.com/fullsend-ai/org) repository.

**How to request:** Read [Making your case](#making-your-case) for
what your request should include, then open a
[Triage Request](https://github.com/fullsend-ai/org/issues/new?template=triage-request.yml)
issue in [fullsend-ai/org](https://github.com/fullsend-ai/org). See
[Requesting a role](#requesting-a-role) for what happens next.

You do not need to be an expert in the codebase or community conventions
to request Triage. If you think your contributions demonstrate
readiness, open a request and describe what you did. Maintainers will
assess the evidence and explain any additional experience needed.

**Who approves:** Any single maintainer.

### Write

**What it means:** You have GitHub `write` collaborator access on the
repository. You can do everything needed to land a change, including
approving and merging other people's pull requests. This document calls
people with the Write role writers.

**What it unlocks:**

- Approving pull requests. Your approval counts as the code owner
  approval that a merge requires, except on the
  [files reserved for maintainers](#files-reserved-for-maintainers).
  You do not approve [changes you drove](#changes-you-drove).
- Merging approved pull requests
- Vouching for new contributors by commenting `/vouch`
- `/fs-code` and `/fs-fix` slash commands (mutation agents)
- `/fs-retro` and `/fs-prioritize` slash commands (analysis agents
  that require write-level trust)
- Push access to non-protected branches
- Authorizing the optional Forgejo behaviour suite on fork PRs, and on
  PRs from authors without write access, by commenting
  `/ok-to-test <sha>` after reviewing the latest push, where `<sha>` is
  the PR's latest commit (Commits tab, or
  `gh pr view N --json headRefOid`). Your own PRs from a fork also need
  a `/ok-to-test <sha>` comment for it, which you may post yourself.
  The required `behaviour-github-emulator` check needs no
  authorization: every PR, forks included, runs it
- Running the live behaviour and playback suites on a PR, by commenting
  `/ok-to-test <sha> live` (reported as `behaviour-live` and
  `playback-live`)

**Criteria:**

- Already at the Triage role
- A contribution history that meets one of the two paths below. A
  contribution is a merged change you authored or
  [drove](#agent-authored-prs-and-assignment), or a
  [substantive review](#substantive-reviews).
  - **Breadth:** at least 12 contributions across at least 3
    [subsystems](#subsystems), with at least 2 in each of those three.
  - **Depth:** [deep expertise in one subsystem](#subsystem-expertise),
    plus at least 4 contributions outside it. Those contributions cover
    at least 2 other subsystems, with at least 2 in each.
- On either path, at least 4 of your contributions are substantive
  reviews of changes you did not drive. Writers approve other people's
  work, so your request must show how you review.
- Demonstrated understanding of project conventions (commit messages,
  PR workflow, review etiquette)
- Trusted not to push directly to protected branches or bypass review

**How to check:** Your GitHub username is listed under both `writers`
and `fullsend-writers` in the `teams:` section of
[peribolos.yaml](https://github.com/fullsend-ai/org/blob/main/peribolos.yaml)
in the [fullsend-ai/org](https://github.com/fullsend-ai/org) repository.

**How to request:** Read [Making your case](#making-your-case) for
what your request should include, then open a
[Write Request](https://github.com/fullsend-ai/org/issues/new?template=write-request.yml)
issue in [fullsend-ai/org](https://github.com/fullsend-ai/org). See
[Requesting a role](#requesting-a-role) for what happens next.

**Who approves:** Two maintainers, after the request has been open for
at least 48 hours. A maintainer's objection blocks the request unless a
majority of the maintainers approve it. See
[Objections](#objections).

### Maintainer

**What it means:** You are a member of the
[@fullsend-ai/maintainers](https://github.com/orgs/fullsend-ai/teams/maintainers)
team. Maintainers are the stewards of the project as a whole. Together
they decide who holds each role, including who the admins are, and they
approve changes to how the project is governed. See
[MAINTAINERS.md](MAINTAINERS.md) for the full list of responsibilities
and the time commitment.

**What it unlocks:**

- Approving and objecting to role requests for every role above
  Vouched
- Approving changes to the
  [files reserved for maintainers](#files-reserved-for-maintainers)
- Approving and merging pull requests in
  [fullsend-ai/org](https://github.com/fullsend-ai/org), including the
  `peribolos.yaml` pull requests that grant or remove roles
- All capabilities of the Write role

**Criteria:**

- You have held the Write role for at least 1 month
- At least one of your merged changes or substantive reviews is in
  [the fullsend platform repository](https://github.com/fullsend-ai/fullsend)
- **Review across the project.** You have given at least 12
  [substantive reviews](#substantive-reviews) since you became a
  writer, across at least 3 [subsystems](#subsystems), with at least 2
  in each of those three. They include changes outside the area you
  know best.
- **Sound approvals.** Your approvals show that you check whether a
  change fits the project's direction and conventions, and not only
  whether it works. You have requested changes when a change needed it.
- **Part in the project's direction.** You have taken a substantive
  part in at least 1 architecture decision or design discussion: as an
  [ADR](docs/ADRs/) author, as an ADR reviewer, or in a problem
  document or design thread.
- **Helping others contribute.** You have helped other contributors
  land their work. Examples: reviewing newcomers' pull requests,
  answering questions, and unblocking stuck reviews.
- **Reliability.** You respond to review requests and mentions in
  reasonable time, and you follow things through.

**How to check:** Your GitHub username is listed in the `maintainers`
team in
[peribolos.yaml](https://github.com/fullsend-ai/org/blob/main/peribolos.yaml)
in the [fullsend-ai/org](https://github.com/fullsend-ai/org) repository.

**How to request:** Read [Making your case](#making-your-case) for
what your request should include, then open a
[Maintainer Request](https://github.com/fullsend-ai/org/issues/new?template=maintainer-request.yml)
issue in [fullsend-ai/org](https://github.com/fullsend-ai/org). See
[Requesting a role](#requesting-a-role) for what happens next.

**Who approves:** Three maintainers, after the request has been open
for at least 48 hours. A maintainer's objection blocks the request
until that maintainer withdraws it. See [Objections](#objections).

### Admin

**What it means:** You have repository administration rights and are a
member of the
[@fullsend-ai/admins](https://github.com/orgs/fullsend-ai/teams/admins)
team. Admins are typically also owners of the fullsend-ai GitHub
organization. You perform administrative tasks for the project, such as
changing repository and organization settings.

Admin is a separate role, not a step above Maintainer. Some people hold
both roles and some hold only one. An admin who is not a maintainer
does not approve or object to role requests.

**What it unlocks:**

- GitHub `admin` access on the fullsend-ai repositories
- Approving and merging pull requests in
  [fullsend-ai/org](https://github.com/fullsend-ai/org)

**Criteria:**

- You hold the Write role or the Maintainer role
- **A stated purpose.** Your request says which administrative tasks
  you intend to take on. Admin rights are broad. The project grants
  them for a reason, not as recognition.
- **Demonstrated capability.** You have done administrative work that
  did not need admin rights, with at least 3 merged changes of this
  kind. Examples: changes to the configuration in
  [fullsend-ai/org](https://github.com/fullsend-ai/org), CI and
  workflow changes, onboarding a repository, and writing or following
  operational runbooks.
- **Reliability.** You have followed operational tasks through
  promptly, including routine ones.
- **Care with access.** Your work shows sound handling of secrets,
  tokens, and permissions.

**How to check:** Your GitHub username is listed in the `admins` team
in
[peribolos.yaml](https://github.com/fullsend-ai/org/blob/main/peribolos.yaml)
in the [fullsend-ai/org](https://github.com/fullsend-ai/org) repository.

**How to request:** Read [Making your case](#making-your-case) for
what your request should include, then open an
[Admin Request](https://github.com/fullsend-ai/org/issues/new?template=admin-request.yml)
issue in [fullsend-ai/org](https://github.com/fullsend-ai/org). See
[Requesting a role](#requesting-a-role) for what happens next.

**Who approves:** Three maintainers, after the request has been open
for at least 48 hours. A maintainer's objection blocks the request
until that maintainer withdraws it. See [Objections](#objections).
Maintainers decide admin requests, and admins do not, because
maintainers are the stewards of the project as a whole.

## Approving pull requests

The Write and Maintainer roles both carry approval rights. Three rules
apply to them.

### Changes you drove

The approval that allows a merge comes from someone who did not author
or drive the change. For an agent-authored pull request, the person who
triggered or steered the agent counts as its author. See
[Agent-authored PRs and assignment](#agent-authored-prs-and-assignment)
for what driving a change means.

GitHub blocks you from approving a pull request that you opened. It
cannot tell who drove a pull request that an agent opened, so this rule
is a project norm that writers and maintainers follow.

One exception: the `peribolos.yaml` pull requests in
[fullsend-ai/org](https://github.com/fullsend-ai/org) that grant or
remove a role. The independent approvals for those happen on the
request issue or the removal issue, so the maintainer who commented
`/fs-code` may also approve the pull request.

### Files reserved for maintainers

A writer's approval allows a merge on every file except a short list:
the files that set out the roles and the code owners, and the
architecture decision records. These need a maintainer's approval:

- In this repository: `CODEOWNERS` (in each location GitHub reads it
  from), the test that guards these entries
  (`internal/owners/codeowners_repo_test.go`), `LADDER.md`,
  `MAINTAINERS.md`, `.gitmodules` (which sets where submodules are
  fetched from), and every file under `docs/ADRs/`
- In [fullsend-ai/org](https://github.com/fullsend-ai/org): every file.
  There, an admin's approval also allows a merge.

An ADR needs approval from two maintainers, as
[Working with ADRs](CONTRIBUTING.md#working-with-adrs) says. GitHub
requires one of them. The second is a project norm, and a writer's
approval does not count toward the two.

Workflow files under `.github/` and the agent configuration under
`.fullsend/` are not on the list, so a writer's approval allows a merge
on them. They change often, and reserving them would make routine work
wait for a maintainer.

### Dismissing a blocking review

A reviewer blocks a pull request by submitting a "Request changes"
review, and clears the block by approving. If that reviewer is
unavailable, only a maintainer dismisses the review, with the reason in
the dismissal comment. A writer does not dismiss another person's
blocking review. This is a project norm.
[Review etiquette](CONTRIBUTING.md#review-etiquette) describes how
blocking reviews work.

## Demonstrating readiness

Advancement is a human assessment of demonstrated trust and readiness.
The minimums above are a starting point for that assessment, not a
threshold that grants access automatically. Maintainers look at what
your contributions show about your judgment, not only at how many there
are.

### Substantive reviews

A substantive review shows that you examined a change and formed your
own judgment about it. Examples of what a substantive review can
include:

- Checking whether the change fits the project's direction, existing
  design decisions, and ADRs
- Identifying correctness problems, edge cases, or security issues
- Validating behavior — running the change, reproducing the original
  problem, or confirming the fix works
- Assessing whether the tests cover the change and would catch a
  regression
- Following your findings through to resolution — responding to the
  author, re-checking the updated change, and confirming the problem is
  addressed

A review does not need to find problems to be substantive; a careful
approval that explains what you checked also counts. A bare approval
with no evidence of examination, or an agent-generated review posted
without your own scrutiny, does not demonstrate the same judgment.

### Agent-authored PRs and assignment

Many changes in this project are opened by agents rather than by a
person. The bot identity on a PR does not determine whose contribution
it is. When you link an agent-authored PR, describe your role in it —
for example, how you shaped the issue or the solution, validated the
behavior, reviewed the changes, or resolved review feedback.

GitHub assignment helps coordinate work, but it does not determine
whether your contribution counts. If you contributed to a PR or issue
you were not assigned to, link it and describe what you did.

Distinguish between driving a change and independently reviewing it:

- **Driving a change** means you were responsible for getting it done —
  for example, you filed or refined the issue, steered the
  implementation, and iterated on feedback. A change you
  drove counts like a PR you authored, whether the commits came from
  you or from an agent.
- **Independently reviewing a change** means you evaluated work you did
  not drive. Your review of a change you drove is not an independent
  review.

### Subsystems

The Write and Maintainer criteria count contributions by subsystem. A
subsystem is a part of the system with its own responsibilities and
design, large enough that one person could be its usual reviewer.
Examples:

- The token mint
- Jira polling
- The sandbox and the runtimes
- The forge integrations (GitHub, GitLab, Forgejo)
- Installation and scaffolding
- Telemetry
- The agent definitions in
  [fullsend-ai/agents](https://github.com/fullsend-ai/agents)
- The eval harness in
  [fullsend-ai/agent-eval-harness](https://github.com/fullsend-ai/agent-eval-harness)

This list is not complete, and the project keeps no fixed list. A
separate repository usually counts as its own subsystem. In your
request, name the subsystems your contributions belong to. Maintainers
judge whether the subsystems you name are distinct.

### Subsystem expertise

Deep expertise in a specific subsystem means that you understand its
responsibilities, design, interactions with other parts of the system,
tradeoffs, and security boundaries. You understand them well enough to
evaluate changes to the subsystem and to explain why it works the way
it does. Evidence can include:

- Substantive reviews of changes to that subsystem
- Design discussions in issues, PRs, or problem documents
- [ADR](docs/ADRs/) contributions, as an author or a substantive
  reviewer
- Changes you drove in that subsystem

### Making your case

A role request should make it easy for maintainers to see what you did.
Include the role you are requesting, links to the relevant
contributions, and a brief explanation, in your own words, of the work
and judgment each one shows. For example:

```text
Requested role: Triage

Contributions:
- Review of https://github.com/fullsend-ai/fullsend/pull/NNN: I ran
  the changed command against a test repository, found that it
  ignored the --dry-run flag, and confirmed the fix in the follow-up
  commit.
- https://github.com/fullsend-ai/fullsend/pull/NNN (opened by the code
  agent, assigned to someone else): I refined the issue, pointed out
  that the first attempt changed a config field without updating the
  reference docs, and verified the final behavior before it merged.

Summary: These show that I can validate behavior, catch gaps between
code and documentation, and follow feedback through to resolution.
```

## Requesting a role

Maintainers decide every role request above Vouched. A writer or a
maintainer can vouch. The table shows how you request
each role and what an approval needs.

| Role | Request | Maintainer approvals | A maintainer's objection | Minimum time open |
|------|---------|----------------------|--------------------------|-------------------|
| Vouched | [Vouch Request](https://github.com/fullsend-ai/fullsend/discussions/new?category=vouch-request) discussion | 1, from a writer or a maintainer | No formal objection step | None |
| Triage | [Triage Request](https://github.com/fullsend-ai/org/issues/new?template=triage-request.yml) issue in [fullsend-ai/org](https://github.com/fullsend-ai/org) | 1 | No formal objection step | None |
| Write | [Write Request](https://github.com/fullsend-ai/org/issues/new?template=write-request.yml) issue in [fullsend-ai/org](https://github.com/fullsend-ai/org) | 2 | Blocks the request unless a majority of the maintainers approve | 48 hours |
| Maintainer | [Maintainer Request](https://github.com/fullsend-ai/org/issues/new?template=maintainer-request.yml) issue in [fullsend-ai/org](https://github.com/fullsend-ai/org) | 3 | Blocks the request until withdrawn | 48 hours |
| Admin | [Admin Request](https://github.com/fullsend-ai/org/issues/new?template=admin-request.yml) issue in [fullsend-ai/org](https://github.com/fullsend-ai/org) | 3 | Blocks the request until withdrawn | 48 hours |

You request a role for yourself. Anyone is welcome to encourage someone
else to apply.

### The request process

Write, Maintainer, and Admin requests follow the same steps:

1. You open the request issue from its template. The 48 hours start
   when you open the issue.
2. Maintainers approve or object by commenting on the issue. An
   approval posted during the 48 hours counts. The wait gives every
   maintainer time to object.
3. The request is ready when three things are true: it has the number
   of approvals in the table, no objection blocks it (a Write request
   can pass over one, as [Objections](#objections) describes), and it
   has been open for 48 hours.
4. A maintainer comments `/fs-code` on the issue. The request is
   approved at that moment, if the three conditions hold then: the
   approvals and the 48 hours are judged as of that comment. An
   objection that its maintainer has withdrawn does not block the
   request, whether the withdrawal comes before that comment, in it, or
   after it. The code agent checks the conditions and opens a pull
   request against
   [peribolos.yaml](https://github.com/fullsend-ai/org/blob/main/peribolos.yaml)
   in [fullsend-ai/org](https://github.com/fullsend-ai/org) that adds
   you to the role's teams.
5. A maintainer or an admin confirms the three conditions on the issue,
   then approves and merges the pull request.

An objection counts when a maintainer posts it before the `/fs-code`
comment. A withdrawal counts whenever the objecting maintainer posts
it: before the `/fs-code` comment, in it, or after it. After the
withdrawal, neither the agents nor the maintainer or admin who merges
the pull request treat the objection as blocking. Once a request is
approved, it is finished. A concern raised after that goes through
[Revoking access](#revoking-access).

Your own approval does not count toward your request. You do not
comment `/fs-code` on your own request, and you do not approve its pull
request.

A Triage request has no 48-hour wait and no objection step. Once one
maintainer has approved it on the issue, a maintainer comments
`/fs-code`, and steps 4 and 5 apply with that one approval as the only
condition.

Maintainers aim to respond to a request within one week. The `/fs-code`
comment must come within 30 days of the day you opened the request. A
request that has not been approved by then is closed as not approved.
You may apply again when you can show what has changed.

### Objections

- A maintainer objects by commenting on the request issue.
- An objection stands until the same maintainer withdraws it in a later
  comment, for example after you answer the concern. Only the maintainer
  who objected can withdraw the objection. The withdrawal counts
  whenever it is posted, including in the `/fs-code` comment or after
  it.
- A Maintainer or Admin request cannot be approved while an objection
  stands, however many approvals it has.
- A Write request with a standing objection needs approval from a
  majority of the current maintainers, in place of the usual two.
- A request that is still blocked by an objection 30 days after you
  opened it is closed as not approved, like any other request that has
  not been approved by then.

### Reasons for approvals and objections

A maintainer who approves or objects to a request, for any role, posts
the reasons with the approval or objection. A maintainer may choose not
to post reasons that are sensitive or private.

Anyone may contact a maintainer privately to ask for the reasons behind
an approval or objection that was posted without them. That maintainer
decides whether to share the reasons, based on who is asking and how
sensitive the reasons are.

## Revoking access

Maintainers decide when a role is removed, as they decide when it is
granted. A removal follows the same steps as a grant:

1. Someone opens an issue in
   [fullsend-ai/org](https://github.com/fullsend-ai/org) that names the
   person and the roles to remove.
2. Maintainers approve by commenting on the issue.
3. A maintainer comments `/fs-code`. The code agent checks the
   approvals and opens a pull request against
   [peribolos.yaml](https://github.com/fullsend-ai/org/blob/main/peribolos.yaml).
4. A maintainer or an admin confirms the approvals on the issue, then
   approves and merges the pull request.

| Case | Who opens the issue | Maintainer approvals |
|------|---------------------|----------------------|
| Stepping down | You, or a maintainer you asked | None |
| Inactivity | Any maintainer | 2 |
| Removal for cause | Any maintainer | 3 |

The maintainer who opened the issue may be one of the approvals. A
maintainer whose own role is in question does not count.

- **Stepping down.** You can give up a role at any time. Open the issue
  yourself, or ask a maintainer to open it and confirm in a comment.
  Stepping down removes only the roles you name. You keep any other
  role you are listed under in
  [peribolos.yaml](https://github.com/fullsend-ai/org/blob/main/peribolos.yaml).
  If you want a lower role that you are not listed under, request it as
  [Requesting a role](#requesting-a-role) describes.
- **Inactivity.** Any maintainer may open the issue for someone with no
  contributions or reviews for 6 months or more. The issue mentions the
  person by GitHub username, so that they are notified and can respond.
  Removal for inactivity covers every role the person holds above
  Vouched, and the Admin role if they hold it. An inactive maintainer
  gets notice and a grace period first, as described below.
- **Removal for cause.** Causes include misuse of granted permissions
  and violation of project norms or the
  [contributing guidelines](CONTRIBUTING.md). The three maintainers who
  approve also decide which of the person's roles are removed. As with
  any approval, they may choose not to post reasons that are sensitive
  or private (see
  [Reasons for approvals and objections](#reasons-for-approvals-and-objections)).
- **Emergency.** Access can be removed at once for a security reason,
  such as a compromised account. It takes two steps:
  1. An admin removes the access directly in GitHub. A maintainer who
     is not an admin asks an admin to do it, and tells the other
     maintainers straight away.
  2. A maintainer or an admin opens a pull request by hand that removes
     the person from `peribolos.yaml`. The file is applied again every
     day, so without this step the access comes back. This pull request
     does not wait for a removal issue. Another maintainer or admin
     approves and merges it.

  The maintainers then confirm or reverse the removal under the rule
  for removal for cause.

Removal for inactivity is not punitive. It reflects your current
activity level. If your role is removed for inactivity, you can request
it again through the normal process.

For maintainers, removal for inactivity follows the notification and
grace-period process in
[MAINTAINERS.md § Inactivity and removal](MAINTAINERS.md#inactivity-and-removal).
