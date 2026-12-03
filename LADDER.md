# Contributor Ladder

This document defines the path from first-time contributor to admin.
Each role grants additional capabilities and carries additional
expectations. Advancement is not automatic — it requires a request, a
track record, and maintainer approval.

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

For the Maintainer role specifically — including eligibility, the
nomination process, and what maintainers do — see
[MAINTAINERS.md](MAINTAINERS.md).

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
discussion. A maintainer will review and comment `/vouch` if approved.
The `vouch-command` workflow then adds you to
[`VOUCHED.td`](https://github.com/fullsend-ai/fullsend/blob/vouched/.github/VOUCHED.td)
and closes the request discussion automatically.

**Who approves:** Any single maintainer.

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

**How to check:** Your GitHub username is listed under `triagers`
in the `teams:` section of
[peribolos.yaml](https://github.com/fullsend-ai/org/blob/main/peribolos.yaml)
in the [fullsend-ai/org](https://github.com/fullsend-ai/org) repository.

**How to request:** Open a
[Triage Request](https://github.com/fullsend-ai/org/issues/new?template=triage-request.yml)
issue in [fullsend-ai/org](https://github.com/fullsend-ai/org). A maintainer
approves by adding your username to the `triagers` team in `peribolos.yaml`.

You do not need to be an expert in the codebase or community conventions
to request Triage. If you think your contributions demonstrate
readiness, open a request and describe what you did. Maintainers will
assess the evidence and explain any additional experience needed.

**Who approves:** Any single maintainer.

### Write

**What it means:** You have GitHub `write` collaborator access on the
repository.

**What it unlocks:**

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
- Sustained contribution history: multiple merged PRs across different
  areas of the codebase, or
  [deep expertise in a specific subsystem](#subsystem-expertise)
- Demonstrated understanding of project conventions (commit messages,
  PR workflow, review etiquette)
- Trusted not to push directly to protected branches or bypass review

**How to check:** Your GitHub username is listed under `writers`
in the `teams:` section of
[peribolos.yaml](https://github.com/fullsend-ai/org/blob/main/peribolos.yaml)
in the [fullsend-ai/org](https://github.com/fullsend-ai/org) repository.

**How to request:** Open a
[Write Request](https://github.com/fullsend-ai/org/issues/new?template=write-request.yml)
issue in [fullsend-ai/org](https://github.com/fullsend-ai/org). Two maintainers
must approve by commenting on that issue; only after both approvals should
a `peribolos.yaml` PR be opened. The maintainer opening the PR links the
approved issue in the PR description, and adds your username to the `writers`
team in `peribolos.yaml`.

**Who approves:** Two maintainers must approve on the request issue before
the `peribolos.yaml` PR is opened. A single maintainer
can request more discussion but cannot unilaterally grant write access.

### Maintainer

**What it means:** You have merge and approval rights and are a member
of the [@fullsend-ai/maintainers](https://github.com/orgs/fullsend-ai/teams/maintainers)
team. You are expected to be an active regular participant in the
project and to help review contributions you are not driving.

**What it unlocks:**

- CODEOWNERS approval required to merge PRs
- Issue triage and backlog management
- All capabilities from previous roles

**Criteria and process:** See [MAINTAINERS.md](MAINTAINERS.md) for the
full eligibility criteria, nomination process, and time commitment.

**How to check:** Your GitHub username is listed in the `maintainers`
team in
[peribolos.yaml](https://github.com/fullsend-ai/org/blob/main/peribolos.yaml)
in the [fullsend-ai/org](https://github.com/fullsend-ai/org) repository.

**How to request:** Open a
[Maintainer Nomination](https://github.com/fullsend-ai/org/issues/new?template=maintainer-request.yml)
issue in [fullsend-ai/org](https://github.com/fullsend-ai/org). Existing
maintainers discuss and reach consensus; if approved, your username is
added to the `maintainers` team in `peribolos.yaml`.

### Admin

**What it means:** You have repository administration rights and are a
member of the
[@fullsend-ai/admins](https://github.com/orgs/fullsend-ai/teams/admins)
team. Admins are typically also owners of the fullsend-ai GitHub
organization. You are expected to perform all of the activities of the
Maintainer role and also to perform repository-level administrative
tasks as needed.

**What it unlocks:**

- GitHub `admin` access on the fullsend-ai repositories
- Approving and merging the `peribolos.yaml` pull requests in
  [fullsend-ai/org](https://github.com/fullsend-ai/org) that grant or
  revoke roles (see [Requesting a role](#requesting-a-role) and
  [Revoking access](#revoking-access))
- All capabilities from previous roles

**Criteria and process:** This role has no formal request process
yet. The project does not anticipate needing to add admins anytime
soon. If and when someone needs this role, the admins will define the
request process, the track record expected, and the approval
threshold, and document them here. Until then, if you believe you need
administrator access, reach out to one or more admins and explain why.

**How to check:** Your GitHub username is listed in the `admins` team
in
[peribolos.yaml](https://github.com/fullsend-ai/org/blob/main/peribolos.yaml)
in the [fullsend-ai/org](https://github.com/fullsend-ai/org) repository.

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

### Subsystem expertise

Deep expertise in a specific subsystem means understanding its
responsibilities, design, interactions with other parts of the system,
tradeoffs, and security boundaries — well enough to evaluate changes to
it and explain why it works the way it does. Evidence can include:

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

Role changes use the following request mechanisms:

| Role | Request mechanism | Approval |
|------|-------------------|----------|
| Vouched | [Vouch Request](https://github.com/fullsend-ai/fullsend/discussions/new?category=vouch-request) | 1 Maintainer |
| Triage | [Triage Request](https://github.com/fullsend-ai/org/issues/new?template=triage-request.yml) issue in [fullsend-ai/org](https://github.com/fullsend-ai/org) | 1 Maintainer |
| Write | [Write Request](https://github.com/fullsend-ai/org/issues/new?template=write-request.yml) issue in [fullsend-ai/org](https://github.com/fullsend-ai/org) | 2 Maintainers |
| Maintainer | [Maintainer Nomination](https://github.com/fullsend-ai/org/issues/new?template=maintainer-request.yml) issue in [fullsend-ai/org](https://github.com/fullsend-ai/org) (see [MAINTAINERS.md](MAINTAINERS.md)) | Maintainer consensus |
| Admin | None yet; ask a member of the [@fullsend-ai/admins](https://github.com/orgs/fullsend-ai/teams/admins) team (see [Admin](#admin)) | Admins; formal process to be defined when needed |

Approving a request and merging it are separate steps. Maintainers
approve Triage, Write, and Maintainer requests as the table shows, but
each of those roles is granted by a pull request against
[peribolos.yaml](https://github.com/fullsend-ai/org/blob/main/peribolos.yaml)
in [fullsend-ai/org](https://github.com/fullsend-ai/org), and merging
there needs an admin's review. A maintainer can open that pull request
once the request is approved; an admin then approves and merges it.

## Revoking access

Any admin may revoke a collaborator's access at any role level. Common
reasons include:

- Extended inactivity (no contributions or reviews for 6+ months)
- Misuse of granted permissions
- Violation of project norms or [contributing guidelines](CONTRIBUTING.md)

Revocation is not punitive — it reflects current activity level. A
contributor whose access is revoked for inactivity can re-request it
through the normal process.

For maintainers, removal for inactivity follows the notification and
grace-period process in
[MAINTAINERS.md § Inactivity and removal](MAINTAINERS.md#inactivity-and-removal).
