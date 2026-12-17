---
description: How the fullsend review agent evaluates pull requests for correctness, security, intent alignment, style, and documentation currency.
---

# Review Agent

![Review agent icon](icons/review.png)

Code review specialist that evaluates pull requests for correctness, security, intent alignment, style, and documentation currency.

## How the agent works

The review agent runs when a PR is opened or updated, subject to the [review pause](#control-labels) and the synchronize diff guard below. It follows the same pre-script / sandbox / post-script pipeline as the other agents.

1. **Pre-script** validates inputs and fetches PR metadata.
2. **Sandbox** — the agent runs the `pr-review` orchestrator skill. The orchestrator triages the change, then dispatches specialized sub-agents in parallel — each covering a distinct review dimension (correctness, security, intent & coherence, style & conventions, docs currency, and optionally cross-repo contracts). Sub-agents run concurrently and return structured findings. The orchestrator collects, deduplicates, and synthesizes findings across dimensions, runs PR-level checks (scope authorization, protected paths), and produces a structured JSON review result. The agent cannot push files, edit code, or push — it is strictly read-only.
3. **Validation loop** — the output is checked against a schema, with up to 2 retry iterations if the output is malformed.
4. **Post-script** posts the review on the PR.
   - **Inline findings.** Findings that include a file path and a line in the change diff are also posted as inline comments on that line (GitHub review comments; GitLab merge-request discussions). Findings that cannot be positioned — file-level notes, lines outside the diff, or a GitLab diff version whose `head_sha` no longer matches the reviewed commit — stay in the review comment, and on GitLab as general MR notes.
   - **Re-runs.** Every run posts a new review comment at the end of the thread. On GitHub, the bot's own earlier review comments are then minimized as outdated: they collapse, and a reader can still expand them. A new risk-assessment comment does the same to the earlier risk-assessment comments. A request-changes review stays visible until a later review replaces it; stale-head and failure notices minimize nothing. Minimizing is best effort: if it fails, the run logs a warning and the earlier comments stay visible. GitLab cannot minimize comments, so earlier results stay visible there.
   - **Native review.** Once the review comment is posted, a failure to submit the forge's native review (GitHub PR review or GitLab approval) is logged as a warning and does not fail the run — the review comment is the authoritative record of the verdict.

If a prior review exists (e.g., re-review after fixes), it is injected into the sandbox so the agent can assess whether previous findings were addressed.

## How it helps

- Every PR gets a thorough review within minutes, regardless of team availability.
- Reviews cover security, correctness, intent & coherence, style, and docs currency — dimensions humans sometimes skip under time pressure.
- The structured output format makes it easy to see what was flagged and why.

## Commands

| Command | Where | Effect |
|---------|-------|--------|
| `/fs-review` | PR comment | Triggers a review on the PR (per-repo installs only; standalone issues are ignored) |

Requires triage-level repository permission or higher (triage, write,
maintain, or admin). Mutation stages such as `/fs-fix` still require
write or higher.

The `/fs-review` command does not accept arguments and always forces a review. The review agent also runs automatically on a same-repository PR when it is opened,
when its effective diff changes on a synchronize event, or when it is moved out of draft by a user with triage-level repository permission or higher.
On GitHub, a fork PR is reviewed automatically under the same rules (a bot author is checked like any other author), through the managed `fullsend-fork-pr.yaml` workflow (see [Fork pull requests](../guides/getting-started/repo-management.md#fork-pull-requests)); the `fs:review:ready` label does not start a fork PR review. Dependabot PRs are not reviewed automatically. On either, someone with triage access or higher (or an OWNERS approver or reviewer) can comment `/fs-review`.
For GitHub `pull_request` synchronize events (and `pull_request_target` from shims that have not been upgraded), the review is skipped when the complete effective diff matches the previous app-verified approved review. For each skip, the guard posts a new PR-visible `fullsend:review-skip` status comment that links the previous approved review, and minimizes the bot's earlier skip notes as outdated. A later full review edits each skip note once, in place, to name the commit that superseded it. GitLab diff metadata uses the same normalized model, but the GitLab poller does not consume this marker yet and continues to review synchronized merge requests.
The deduplication check runs before final Bash/CEL stage selection, so CEL-selected review routes participate as well. File modes are part of the compared effective diff identity, so executable-bit changes cannot be hidden by an otherwise identical textual patch.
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
branch, which dispatches review without waiting for a poll. Provisioning is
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
agent command that dispatches on a fork MR. The human controls below can
also pause and resume those reviews. Commands such as `/fs-fix` and
`/fs-code` and the `fs:review:ready` label do not dispatch on fork MRs.
When the poller skips an event, its log names the reason.

## Control labels

The human PR or MR author and people with write access can post either
control command as the entire text of a new comment. Bot comments are
ignored. Review requests still require the usual review permissions.

| Comment | Effect |
|---------|--------|
| `/fs-review-stop` | Apply `fs:review:pause` to this PR or MR. Future automatic reviews pause. An in-flight run can finish. |
| `/fs-review` | Request one review. The pause stays in place. |
| `/fs-review-resume` | Remove the pause and request a review of the current head. If the author lacks triage access, ask a reviewer with that access to run `/fs-review`. |

For example, pause each draft in a stack before pushing several updates.
When a draft is ready, use `/fs-review-resume` on that PR. This works for a
GitHub fork too. If the review fails or the head changes, request a new
review on the latest commit.

People who can manage labels can also apply the pause directly. Removing
the label by hand restores automatic review on the next eligible event.
Use the resume command for an immediate review. Explicit queue requests
(`fs:review:ready` and `ready-for-review`) still work where supported.

- **GitHub** checks the exact label on open, push and draft promotion before
  the reusable workflow selects a Bash or CEL review route. The workflow
  checks the event and, on open or draft promotion, also looks up current
  labels if the event has no pause. This catches labels added just after
  creation by `gh pr create --label` if they arrive before the lookup.
  A failed lookup falls back to the event. If a successful lookup produces
  an invalid pause flag, the workflow skips automatic review.
  Fork reviews use the current PR
  fetched by the fork workflow. A label added after routing can miss that run.
- **GitLab** checks the label on MR open and push. Before retrying an
  automatic review that failed to start, the poller checks current labels
  again. Retries of `/fs-review` still work. Retries already in backoff
  when upgrading from a version without the `automatic_review` marker
  keep their previous behavior until the record completes or expires.
  The pause cannot suppress those older retries.

### Requiring a current review on GitHub

Pausing by itself does not change branch protection. To require a completed
review before merging in a per-repository GitHub installation, follow these
steps.

1. [Upgrade dispatch, the CLI and both managed workflows](../guides/getting-started/operations.md#upgrading-the-github-review-gate).
   Then set the repository Actions variable `FULLSEND_REVIEW_GATE` to
   `true`. This disables the unchanged-diff shortcut for new commits.
2. Run `/fs-review` on an unpaused PR. Verify that the commit status
   `fullsend / review-gate` appears on its head. The gate recognizes the
   shared `fullsend-ai-review[bot]`, the repository owner's review bot
   and the review bot named by `FULLSEND_APP_SET`.
3. In the target branch ruleset require that **commit status** from GitHub
   Actions. The workflow job for a slash command runs on the default branch.
   Only the commit status is explicitly posted to the reviewed head.
   Remove the rule before turning off the variable.

The check requires a successful run, a submitted review by the configured
bot on that exact commit and no pause. With the gate on, `fullsend post-review`
submits a commit-bound COMMENT even without inline findings. A plain PR
comment cannot satisfy the check. A one-off review during a pause cannot
clear it. A new head needs its own review. A review requesting changes
counts as a completed review. Keep existing approval and change-request
rules to enforce the verdict. A PR ineligible for automatic review needs
an authorized person to request it manually.

For a merge queue, the workflow looks up the synthetic commit in the first
100 entries and checks each preceding PR and the matching PR against their
live heads, pause labels, reviews and latest gate statuses. An unknown group
cannot pass. This step runs no agent. The check evaluates state when it runs.
For a [fork PR](../guides/getting-started/repo-management.md#fork-pull-requests),
applying the pause label signals the default-branch workflow to check
the live pause without running an agent. Use `/fs-review-stop` if the
fork workflow is missing or awaiting approval. GitLab uses its existing
merge rules.

### Review labels

The pause belongs to the operator. The code agent requests reviews and the
review post-script maintains outcome labels.

| Label | Meaning |
|-------|---------|
| `fs:review:pause` | Pauses automatic review on this PR or MR until removed. |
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
author is the Poller bot user, so with distinct Analyst and Poller identities
it does not dispatch automatically and `/fs-fix` is needed. Fork merge requests
are blocked from automatic fix runs, matching GitHub. Comment-only reviews do
not carry the marker and do not dispatch fix.

Stale outcome labels from prior review runs are removed before the new one is
applied.

The `issue-labels` skill may also apply contextual labels (e.g., `area/api`,
`priority/high`) but these are informational -- they do not control agent
behavior.

## Configuration and extension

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
