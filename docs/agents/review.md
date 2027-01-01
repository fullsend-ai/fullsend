---
description: How the fullsend review agent evaluates pull requests for correctness, security, intent alignment, style, and documentation currency.
---

# Review Agent

![Review agent icon](icons/review.png)

Code review specialist that evaluates pull requests for correctness, security, intent alignment, style, and documentation currency.

## How the agent works

On GitHub, the review agent is triggered by default when a PR is opened or
updated while not in draft state, subject to the synchronize diff guard
described below; a `trigger` on the `review` entry replaces these default
rules. On GitLab there is no draft skip: merge requests are reviewed on
open and push whether or not they are drafts. It
follows the same pre-script / sandbox / post-script pipeline as the other
agents.

1. **Pre-script** validates inputs and fetches PR metadata.
2. **Sandbox** — the agent runs the `pr-review` orchestrator skill. The
   orchestrator triages the change. For a large PR, a security triage pre-pass
   first picks out the security-critical files for closer review. The
   orchestrator then dispatches specialized sub-agents in parallel. Each
   sub-agent covers a distinct review dimension: correctness, security, intent &
   coherence, style & conventions, docs currency, user experience (when the diff
   has UI changes), and optionally cross-repo contracts. A risk assessment
   sub-agent, enabled by default, runs alongside them and scores the PR's
   overall risk. Sub-agents run concurrently and return structured findings. The
   orchestrator collects, deduplicates, and synthesizes findings across
   dimensions. A challenger pass then removes false positives. The orchestrator
   runs PR-level checks (scope authorization, protected paths) and produces a
   structured JSON review result. The agent cannot push files, edit code, or
   push — it is strictly read-only.
3. **Validation loop** — the output is checked against a schema. The review
   harness runs a single iteration, so a result that fails validation is not
   retried. This is an interim setting, pending
   [#7042](https://github.com/fullsend-ai/fullsend/issues/7042).
4. **Post-script** posts the review on the PR.
   - **Inline findings.** Findings that include a file path and a line in the change diff are also posted as inline comments on that line (GitHub review comments; GitLab merge-request discussions). Findings that cannot be positioned — file-level notes, lines outside the diff, or a GitLab diff version whose `head_sha` no longer matches the reviewed commit — stay in the review comment, and on GitLab as general MR notes.
   - **Re-runs.** Every run posts a new review comment at the end of the thread. On GitHub, the bot's own earlier review comments are then minimized as outdated: they collapse, and a reader can still expand them. A new risk-assessment comment does the same to the earlier risk-assessment comments. A request-changes review stays visible until a later review replaces it; stale-head and failure notices minimize nothing. Minimizing is best effort: if it fails, the run logs a warning and the earlier comments stay visible. GitLab cannot minimize comments, so earlier results stay visible there.
   - **Native review.** Once the review comment is posted, a failure to submit the forge's native review (GitHub PR review or GitLab approval) is logged as a warning and does not fail the run — the review comment is the authoritative record of the verdict.

On a re-review (for example, after fixes), the agent receives a list of its
earlier findings: id, severity, category, file, line, and status. It does not
receive the text of those findings or the review-thread comments. The agent uses
this list and the diff since the last review to assess whether previous findings
were addressed.

## What the review agent reads

When it reviews a PR, the review agent reads:

- The PR diff. The agent refuses to review a very large PR.
- The repository at the base branch, read-only, and each changed file as it is
  at the PR head.
- The PR title, description, author, labels, draft status, and commit messages.
  The agent treats these as untrusted.
- Issues in the same repository that the PR links to, with their comments.
- `CLAUDE.md`, `AGENTS.md`, and ADRs that the changed files reference, for
  non-trivial changes.
- The git history of the changed files, for the correctness and risk checks.
- On a re-review, the list of earlier findings described above and the diff
  since the last review.

The agent does not read what people or other bots comment on the PR. The only PR
comment it reads is its own earlier risk score.

For detail, see the
[`pr-review` skill](https://github.com/fullsend-ai/agents/blob/main/skills/pr-review/SKILL.md)
and the
[review agent documentation](https://github.com/fullsend-ai/agents/blob/main/docs/review.md)
in the `fullsend-ai/agents` repository.

## How it helps

- Every non-draft GitHub PR gets a thorough review within minutes, regardless of team availability.
- Reviews cover security, correctness, intent & coherence, style, and docs currency — dimensions humans sometimes skip under time pressure.
- The structured output format makes it easy to see what was flagged and why.

## Commands

| Command | Where | Effect |
|---------|-------|--------|
| `/fs-review` | PR comment | Triggers a review on the PR (per-repo installs only; standalone issues are ignored) |

Requires triage-level repository permission or higher (triage, write,
maintain, or admin). Mutation stages such as `/fs-fix` still require
write or higher.

The `/fs-review` command does not accept arguments and always forces a
review. By default, the review agent also runs automatically on a
same-repository PR when it is opened, when its effective diff changes on a
synchronize event, or when it is moved out of draft by a user with
triage-level repository permission or higher — but not when a draft PR is
opened or pushed to, because its author has not asked for a review yet. On
a draft, the `fs:review:ready` label (on a same-repo PR) or a
`/fs-review` comment still starts one.

The fix agent shares the coder App. Its pushes to a same-repo draft can
start another review round when the pusher is `{org}-coder[bot]` for the
repository owner, `fullsend-ai-coder[bot]`, or `{app-set}-coder[bot]` for
the configured `FULLSEND_APP_SET`. If your standalone mint uses a coder
App with a different login, mark the PR ready or comment `/fs-review`
after a fix push to start the next review.

A repository that opts in with a CEL `trigger` on the `review` entry
replaces these default rules. A trigger does not inherit the draft gate:
it reviews only the events its expression matches, but it sees no draft
field, so a trigger matching `opened` or `synchronize` cannot exclude
drafts.
On GitHub, a fork PR is reviewed automatically under the same default
rules — except that its draft state is read when the dispatch run resolves,
not when the push happened (a bot author is checked like any other author),
through the managed `fullsend-fork-pr.yaml` workflow (see
[Fork pull requests](../guides/getting-started/repo-management.md#fork-pull-requests));
the `fs:review:ready` label does not start a fork PR review. Dependabot
PRs are not reviewed automatically. On either, someone with triage access
or higher (or an OWNERS approver or reviewer) can comment `/fs-review`.
For GitHub `pull_request` synchronize events (and `pull_request_target` from shims that have not been upgraded), the review is skipped when the complete effective diff matches the previous app-verified approved review. For each skip, the guard posts a new PR-visible `fullsend:review-skip` status comment that links the previous approved review, and minimizes the bot's earlier skip notes as outdated. A later full review edits each skip note once, in place, to name the commit that superseded it. GitLab diff metadata uses the same normalized model, but the GitLab poller does not consume this marker yet and continues to review synchronized merge requests.
The deduplication check runs only after the default rules or a CEL trigger
select review. File modes are part of the compared effective diff, so an
otherwise identical textual patch cannot hide executable-bit changes.
The guard fails open and runs the review when there is no prior diff hash, the prior review cannot be verified, a required hash/head or base/head tree-mode API call fails,
the file listing is incomplete or truncated, or any file has no representable patch (for example, a binary or rename-only change).
If a built-in GitHub review run is cancelled while its commit is still the
pull request HEAD, its GitHub status comment identifies that commit and directs
maintainers to review or retry with `/fs-review` before merging. If a newer
commit superseded the cancelled review, the comment directs maintainers to
check the new HEAD's review status without suggesting `/fs-review`, which could
cancel an in-progress review for that HEAD. If the current HEAD cannot be
verified, the comment omits retry guidance. Status comments routed to Jira omit
this GitHub-only guidance.

The reviewed commit comes from the explicit workflow input or the PR event's
`pull_request.head.sha`; GitHub's generic `GITHUB_SHA` can identify a merge or
base commit and is not used to decide whether a cancelled review was superseded.

GitHub review submissions, including `commented` reviews with an empty summary,
continue through normal routing. An empty summary can still accompany
substantive inline review comments, so custom triggers receive the complete
review event.

On GitLab, opening an MR triggers automatic review through the
[ADR 0125](../ADRs/0125-gitlab-hybrid-webhook-poller-dispatch.md) webhook fast
path. `fullsend repos install` provisions a project webhook with merge-request
events enabled. Each event starts a dispatcher pipeline on the protected default
branch, which dispatches review without waiting for a poll. Draft MRs are not
skipped: the draft gate is GitHub-only, so a GitLab merge request is reviewed
on every open and push whether or not it is a draft. Provisioning is
deferred until the dispatcher and its scripts are on the default branch, the
default branch is protected, and `no_one_allowed` is verified. A repository
whose scaffold merge request is still open therefore relies on the poller alone
once the scaffold is merged to a protected default branch. Until then neither
path dispatches, because the poll jobs also require a protected ref. The
[ADR 0067](../ADRs/0067-gitlab-cron-polling-event-dispatch.md) cron poller stays
in place as the reconciliation backstop. When a webhook delivery is missed or
the fast path is not provisioned, review fires once the poller sees an MR whose
`created_at` is newer than the watermark (up to one poll interval of delay).
Native `merge_request_event` pipeline dispatch was removed.
A push to an open MR (GitHub `synchronize`) also triggers automatic review,
through the poller only, so expect up to one poll interval of delay. The
webhook dispatcher ignores merge request updates as non-routable events: the
job succeeds and nothing is dispatched. GitLab records a new diff
version on each push. When the newest version moves the MR head and was created
after the watermark, the poller dispatches review for that head. This includes
fix-agent pushes to bot-authored MRs, and the fix stage's iteration cap bounds
the loop. Dispatch is keyed on the head SHA, so later polls that see the same
head do not review it again. Diff versions do not record who pushed, so the
poller cannot authorize the pusher. It therefore reviews pushes only to
same-project MRs, where any pusher already has project push access. A push to
a fork MR is not reviewed automatically. To review a fork MR after a push, or
an existing fork MR that predates the installation, someone with Developer
access or higher comments `/fs-review` on it (the router accepts Reporter, but
the agent job requires Developer). `/fs-review` is the only slash
command that dispatches on a fork MR: write-capable commands such as `/fs-fix`
and `/fs-code`, and the `fs:review:ready` label, do not dispatch on fork MRs.
When the poller skips an event, its log names the reason.

## Control labels

These labels are applied by the review post-script based on the review outcome.

| Label | Meaning |
|-------|---------|
| `fs:review:ready` | Workflow state marker on the PR. Applied by the [code agent](code.md) post-script after pushing. In per-repo installs, triggers review when applied to a PR. |
| `fs:review:ready-for-merge` | The review agent approved the PR. No blocking findings. |
| `fs:review:manual-review` | The review agent found issues that require human judgment — it could not confidently approve or reject. |
| `fs:review:rejected` | The review agent rejected the PR and the post-script closed it. |

When the review agent requests changes (without rejecting), no outcome label is
applied. On GitHub, the native `pull_request_review` event triggers the
[fix agent](fix.md) directly. On GitLab, which has no equivalent native review
event, the review bot posts an MR note with the hidden
`<!-- fullsend:changes-requested -->` marker; the webhook fast path, with the
scheduled poller as reconciliation backstop, retains that bot-authored note and
the dispatch router routes it to fix. Both paths retain the note only when its
author is the registered Analyst identity (the Poller bot user in
single-identity installs), so with distinct Analyst and Poller identities the
Analyst-authored changes-requested note does dispatch fix automatically; the
router enforces the `fullsend-fix` opt-in label per the MR author (see the
GitLab scope note in the [fix agent](fix.md) docs). Fork merge requests
are blocked from automatic fix runs, matching GitHub. Comment-only reviews do
not carry the marker and do not dispatch fix.

Stale outcome labels from prior review runs are removed before the new one is
applied.

The `issue-labels` skill may also apply contextual labels (e.g., `area/api`,
`priority/high`) but these are informational -- they do not control agent
behavior.

## Configuration and extension

### Repository review skills

From the agents release that follows v0.60.0, the review agent can use
review skills that your repository ships under
`.agents/skills/<name>/SKILL.md` or `.claude/skills/<name>/SKILL.md`, even
when the review harness does not list them. Earlier releases offer these
skills in the session's skill catalog, but the `pr-review` procedure never
tells the agent to use them, so the review usually ignores them.

For each PR, the `pr-review` orchestrator reads the `description` of every
such skill and picks the ones that review what the PR changes, up to three.
It decides from each skill's name and description alone. Mentioning a skill
in `AGENTS.md` does not make the review use it. Each picked skill goes to the
review persona that owns its area: `security` for a security checklist,
`correctness` when no persona fits. If the review would otherwise skip that
persona, for example on a re-review that changed only documentation, it runs
the persona so the skill still takes effect. Other skills, such as
release-note or deploy skills, stay unused. Findings from a skill start with
`Repository skill <name>:`. The review body ends with a
`Repository review skills (base <sha>): ...` line that names the skills the
review used.

Write a description that says what the skill reviews and which files it
covers, so the agent can tell when it applies.

The review loads skills only from the base branch commit it runs against.
It checks out the repository's default branch, so a PR that targets any
other branch uses no repository skills. A PR that adds or edits a skill
cannot change the review's instructions: the review treats its version as
code to review.

These rules decide which skills the review can load:

- `.agents/skills` and `.claude/skills` must be covered by the active
  `REVIEW_PROTECTED_PATHS`. The default list covers `.agents/` and
  `.claude/`. A skills directory outside a custom list is ignored.
- Either skills directory can be a tracked symlink to a directory inside the
  repository, such as `.claude/skills -> ../.agents/skills`. The review
  follows the link only when both the link and its target are covered by
  `REVIEW_PROTECTED_PATHS`, so a change to the link or under the target
  needs human approval. It ignores a link to an unprotected directory, a
  link that is itself unprotected, and a link that points outside the
  repository.
- When the protected-path list is missing, unreadable, malformed or
  disabled, the review loads no repository skills.
- A skill with the same name as a skill the review harness stages beside
  `pr-review` (for example `code-review`, `docs-review`,
  `pr-risk-assessment` or `finding-ids`) is never listed. Those names are
  reserved, so pick a different name for your own checklist.
- Symlinked skills inside a skills directory, nested skills, and skills
  with no `description` are skipped.

The upstream
[review agent docs](https://github.com/fullsend-ai/agents/blob/main/docs/review.md#repository-review-skills)
describe the same behavior.

### Skill: `issue-labels`

The review agent includes the `issue-labels` skill to discover your repo's
labels and apply them to PRs during review. This is the same built-in skill
used by the [triage agent](triage.md). Unique-named repo skills extend both
agents; overriding the built-in skill is per-agent via `base:` composition.

To **extend**, add a uniquely named skill in `.agents/skills/` and symlink
`.claude/skills` to `.agents/skills` so it is discoverable by both fullsend
and local agent tooling. A same-named `issue-labels` skill in that directory
is shadowed by the built-in version and is ignored.

To **override** the built-in skill, register the review agent with a harness
that uses `base:` composition and include your replacement `issue-labels`
skill in the `skills:` list -- see
[Configuring with Skills](../guides/user/customizing-with-skills.md#overriding-built-in-skills)
and [Bring Your Own Agent](../guides/user/bring-your-own-agent.md).

See [Configuring with AGENTS.md](../guides/user/customizing-with-agents-md.md).

### Variables

| Variable | Description | Default | Valid values |
|----------|-------------|---------|--------------|
| `REVIEW_FINDING_SEVERITY_THRESHOLD` | Minimum severity for findings to include in the review. Findings below this level are omitted from both the narrative body and the posted inline comments. | `low` | `info`, `low`, `medium`, `high`, `critical` |

The upstream default lives in `harness/review.yaml`, in both `env.runner`
and `env.sandbox`. To override it per repo or org, set it in the review
entry's `harness:` block in `config.yaml` (or `config.base.yaml`), which
keeps the agent on upstream updates
([ADR 0162](../ADRs/0162-agent-entries-may-carry-harness-overrides.md)):

```yaml
agents:
  - name: review
    harness:
      env:
        runner: { REVIEW_FINDING_SEVERITY_THRESHOLD: medium }
        sandbox: { REVIEW_FINDING_SEVERITY_THRESHOLD: medium }
```

`base:` composition also works. Do not use the CI workflow `env:` block —
workflow `env:` is reserved for infrastructure plumbing (see
[Architecture](../architecture.md#agent-harness) for details on harness
composition and workflow-env conventions).
The post-script reads the value from the runner environment directly —
no separate configuration is needed.

The review agent omits findings below the threshold from its output. The
post-script also filters the structured `findings` array as
defense-in-depth. When filtering removes all findings from a
`request-changes` or `reject` verdict, the post-script downgrades the
verdict to `comment` (applying the `fs:review:manual-review` label).

## Source

[`fullsend-ai/agents` — `harness/review.yaml`](https://github.com/fullsend-ai/agents/blob/main/harness/review.yaml)
