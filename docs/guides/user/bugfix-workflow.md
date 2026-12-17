# Bugfix workflow

How fullsend handles a bug report from issue creation to merged fix, end to end. This guide is for developers working in a repo where fullsend is [installed and enrolled](../getting-started/).

## Overview

When someone files a bug, fullsend's agent pipeline processes it through four stages:

1. **Triage** — validates the issue, checks for duplicates, attempts reproduction
2. **Code** — implements a fix, writes tests, opens a PR, passes CI
3. **Review** — multiple review agents evaluate the PR independently, a coordinator decides the outcome
4. **Fix** — addresses review feedback automatically or on human command, then loops back to review

Each stage is triggered by labels and can be restarted with slash commands. The pipeline uses GitHub's native primitives (issues, PRs, labels, branch protection) as its coordination layer — there is no central orchestrator.

```
Issue filed → Triage → fs:code:ready → Code Agent → PR opened → Review → fs:review:ready-for-merge → Merge
                │                                                  │ ↑
                │                                                  │ │
                │                                           Fix ───┘ └─── Re-review
                ├── fs:triage:blocked → waiting for dependency
                ├── fs:triage:duplicate → closed
                └── fs:triage:needs-info → waiting for info
```

## What you need to know as a developer

### Writing good bug reports

The triage agent reads the issue title, body, comments, and GitHub-native attachments. This means:

- Put key information in the issue body — expected behavior, actual behavior, steps to reproduce, version/environment.
- Use GitHub's native file attachments for logs, screenshots, or reproduction scripts.
- You can add details via comments — the triage agent reads those too. Other users can also comment with additional context (e.g., confirming the bug on a different platform).
- Editing the issue title or body triggers triage automatically. You can also use `/fs-triage` to force a fresh run.

### Labels are the state machine

These labels track where an issue is in the pipeline:

| Label | Meaning | What happens next |
|-------|---------|-------------------|
| `fs:triage:blocked` | Progress depends on another issue or PR | Triage comment links to the blocker; re-triage on edit checks if blocker is resolved |
| `fs:triage:duplicate` | Same issue already tracked elsewhere | Issue closed, link to canonical issue |
| `fs:triage:needs-info` | Missing information | Triage comment explains what's needed; add a comment with the requested details and use `/fs-triage` to re-trigger triage |
| `fs:triage:category/feature` | Issue categorized as a feature request | Waits for human prioritization before coding |
| `fs:triage:triaged` | Triage passed but not auto-promoted | Waits for human review (applies to features and uncategorized issues) |
| `fs:code:ready` | Triage passed (bug, docs, performance) | Code agent picks it up |
| `fs:review:ready` | PR ready for review | Per-repo: triggers review when applied to a PR; also runs automatically via PR events |
| `fs:review:ready-for-merge` | All reviewers unanimously approved | PR can be merged per governance policy |
| `fs:review:manual-review` | Reviewers disagreed or flagged security concerns | Human must decide |

Labels are mutually exclusive where it matters — the pipeline enforces this. You generally don't need to manage labels manually. Existing installations must first follow the [label migration guide](migrating-agent-labels.md); legacy aliases remain accepted, and existing bare taxonomy labels need an explicit ownership decision before cleanup.

On PRs, a separate set of control labels governs the [fix agent](../../agents/fix.md#control-labels). These are not pipeline state — you apply `fs:fix:opt-in` or `fs:fix:no-fix` to steer fix runs, and the fix agent applies `fs:fix:needs-human` when it needs you:

| Label | Meaning | What happens next |
|-------|---------|-------------------|
| `fs:fix:opt-in` | Opts a PR in to automatic fix runs (manual `/fs-fix` works without it) | Bot-triggered fixes run on review feedback; code-agent PRs are always eligible without it |
| `fs:fix:no-fix` | Stops bot-triggered fix runs; applied by `/fs-fix-stop` | Takes priority over `fs:fix:opt-in`; human `/fs-fix` still works. Remove both this label and legacy `fullsend-no-fix`, if present, to re-enable automatic fixes |
| `fs:fix:needs-human` | The fix loop is approaching its iteration cap | A human should give direction, e.g. `/fs-fix <instruction>` or push commits |

### Slash commands

You can control the pipeline from issue or PR comments:

| Command | Where | Effect |
|---------|-------|--------|
| `/fs-triage` | Issue comment | Re-runs triage from scratch (clears managed workflow labels, preserves repository taxonomy, and reopens if closed) |
| `/fs-code` | Issue comment | Hands off to the code agent (expects `fs:code:ready` or forces with human ack) |
| `/fs-review` | PR comment | Enqueues a new review round for the current PR head |
| `/fs-fix` | PR comment | Triggers the [fix agent](../../agents/fix.md) on the PR; accepts optional free-text instruction |
| `/fs-fix-stop` | PR comment | Disables bot-triggered fix runs for this PR (human `/fs-fix` still works) |
| `/fs-retro` | Issue or PR comment | Triggers a retrospective analysis of the workflow |

Authorization is verified via the collaborator permission API and is
stage-dependent: `/fs-triage` and `/fs-review` accept triage-level
permission or higher; `/fs-code`, `/fs-fix`, and `/fs-retro` require
write-level permission or higher (admin, maintain, or write). The PR
author may always run `/fs-fix-stop` on their own PR; everyone else
needs write-level permission or higher, and bot-authored comments
cannot use it. The `/fs-fix-stop` comment must contain only the
command — no other text and no trailing punctuation — and it works on
PRs only. In a repo that enables `owners_file`
[authorization](../../reference/config-reference.md#authorization),
`OWNERS` approvers can run every command and reviewers can run
`/fs-triage` and `/fs-review`. Bot-to-bot agent handoffs are not affected because
they use label-based triggers, not slash commands.

### What to expect from agent PRs

When the code agent opens a PR:

- The PR links back to the originating issue.
- The PR description summarizes what was changed and why.
- The code agent has already run the test suite in its sandbox and iterated until tests pass.
- After pushing, GitHub's required checks run. If checks fail, the code agent fetches logs, fixes the issue, and pushes again (up to a configurable retry cap).
- Once checks are green, the review agents take over automatically (triggered by the PR creation or push event).

### Reviewing agent output

Agent PRs go through the same review process as human PRs:

- **CODEOWNERS still applies.** If your repo has CODEOWNERS rules, the required human reviewers must still approve — agents cannot bypass this.
- **Branch protection still applies.** Required checks, review counts, and merge restrictions are unchanged.
- **Read the diff.** Agent code is functional but may not match your team's style preferences. Treat it like any other PR.

### Review outcomes

The review stage runs N independent review agents in parallel. One is randomly selected as coordinator. The coordinator collects verdicts and applies one of three outcomes:

- **Unanimous approve:** All reviewers agree the PR is good. Label `fs:review:ready-for-merge` is applied. The PR can be merged per your org's governance policy.
- **Unanimous rework:** All reviewers agree changes are needed. The [fix agent](../../agents/fix.md) triggers automatically, reads the consolidated review body, and pushes fixes to the existing PR. After the fix, a new review round begins.
- **Split or conflicting:** Reviewers disagree, or there are conflicting security assessments. Label `fs:review:manual-review` is applied. A human must decide.

Every push that changes the effective diff of a GitHub PR in the review
stage triggers a new review round, unless the PR is a draft and the push is
not the fix agent's — a fix loop that a forced review started on a draft
runs to completion. A GitHub synchronize event whose complete effective
diff is unchanged from the previous approved review is skipped; use
`/fs-review` to force a review.
Reviews run normally when the prior hash or review cannot be verified, the
file listing or tree metadata is incomplete/truncated, or a file has no
representable patch. The `fs:review:ready-for-merge` label is scoped to the
PR head SHA at the time of review — it is cleared and re-evaluated on each
new round.

## The stages in detail

### Stage 1: Triage

**Triggered by:** issue creation, issue title/body edit, or `/fs-triage` command.

The triage agent:

1. **Checks for duplicates.** Searches existing issues by title, body, and metadata. If it finds a match with high confidence, it labels `fs:triage:duplicate`, posts a comment linking the canonical issue, and closes this one.
2. **Checks for blocking dependencies.** Searches for open issues or PRs (in this repo or upstream) that must be resolved before work can start. If a prerequisite is found, it labels `fs:triage:blocked` and posts a comment linking to it. When no upstream tracking issue exists, the triage agent can also create one in the upstream repo (controlled by `tracker.<provider>.allowed_targets` in config). On re-triage, it checks whether existing prerequisites have been resolved.
3. **Checks information sufficiency.** If the issue body is missing steps to reproduce, expected behavior, or other critical details, it labels `fs:triage:needs-info` and posts a comment explaining what's missing.
4. **Produces a test artifact.** When possible, writes a failing test case aligned with the repo's test framework.
5. **Hands off.** Labels `fs:code:ready` with a summary comment.

**If triage gets it wrong:** Add a comment with the missing information, or edit the issue body. Edits to the title or body trigger triage automatically. You can also use `/fs-triage` to force a fresh run — this clears previous triage labels and re-evaluates, building on any prior triage analysis rather than discarding it. For `fs:triage:needs-info` issues, use `/fs-triage` after providing the requested clarification to re-trigger triage.

### Stage 2: Code

**Triggered by:** `fs:code:ready` label or `/fs-code` command.

The code agent:

1. **Reads the handoff.** Issue title, body, attachments, and triage output comments.
2. **Branches and implements.** Creates a branch, writes the fix following repo conventions.
3. **Tests iteratively.** Runs the test suite, incorporates triage-provided tests if present, writes new tests if needed. Iterates until tests pass.
4. **Opens a PR.** Links the issue, describes the changes.
5. **Handles CI failures.** Fetches failing check logs, fixes issues, pushes again. Repeats until all required checks pass (up to a fixed retry cap).
6. **Hands off to review.** The PR creation or push triggers review dispatch automatically via `pull_request`.

### Stage 3: Review

**Triggered by:** `pull_request` events on same-repo PRs (PR opened or
pushed to — not while it is a draft, except the fix agent's pushes —
marked ready for review, or labeled `fs:review:ready`), or `/fs-review` on
a PR comment. On GitHub, PRs from forks get the same automatic review
through the managed `fullsend-fork-pr.yaml` workflow, which hands the event
to the shim from the default branch (see
[Fork pull requests](../getting-started/repo-management.md#fork-pull-requests));
the author of an outside contributor's fork PR is not authorized, and the
`fs:review:ready` label does not start a fork PR review, so someone with
triage access or higher comments `/fs-review`.

The review swarm:

1. **N independent reviewers** evaluate the PR in parallel (configurable count).
2. **One coordinator** (randomly selected) collects verdicts and posts a consolidated comment.
3. **Outcome** is applied as a label (`fs:review:ready-for-merge` or `fs:review:manual-review`) or triggers the [fix agent](../../agents/fix.md) (rework).

Re-review happens automatically when a push changes the effective GitHub
PR diff, except while the PR is a draft and the push comes from someone
other than the fix agent. Unchanged, complete synchronize diffs are skipped;
`/fs-review` forces a fresh review. GitLab synchronized merge requests
continue to use the poller’s existing review behavior. The
`fs:review:ready-for-merge` label is scoped to the PR head SHA at the time of
review — it is cleared and re-evaluated on each new round.

### Stage 4: Fix

**Triggered by:** review agent submitting a "changes requested" review, or human `/fs-fix` command.

The [fix agent](../../agents/fix.md):

1. **Reads the review feedback.** For bot-triggered runs, the consolidated review body is the primary input. For human-triggered runs, the `/fs-fix` instruction text takes precedence.
2. **Implements targeted fixes.** Addresses each actionable finding from the review, following repo conventions from `AGENTS.md`.
3. **Verifies.** Runs the test suite and linters before committing.
4. **Pushes a fix commit.** Posts a summary comment on the PR detailing what was fixed, what was disagreed with, and test results.

After the fix commit, the review agents automatically re-review. This loop repeats until the reviewers approve, the iteration cap is reached, or a human intervenes with `/fs-fix-stop`.

For details on what the fix agent reads, what it ignores, and how URLs in instructions behave, see the [fix agent reference](../../agents/fix.md).

### After merge

Once the PR is merged (by human, merge queue, or automation per org governance), the automated pipeline for this issue is complete.

The **retro agent** ([#131](https://github.com/fullsend-ai/fullsend/issues/131))
runs automatically when a PR is closed (merged or rejected) by someone with
write access, and can also be triggered on-demand via `/fs-retro` by a user with
write access. A merge-queue merge follows the same rule: its event sender must
have write access.
The `/fs-retro` command also requires write access, regardless of a lower role
declared by a custom retro harness.
It analyzes the full workflow graph — triage, code, review, and fix agent
interactions plus any human interventions — to identify improvement
opportunities. Proposals are filed as GitHub issues in the appropriate repo,
and a summary comment is posted on the originating PR or issue linking to all
proposals. Other automated merge or close events without a write-authorized
actor skip automatic retro; a write-authorized user can run `/fs-retro`.
On GitLab, merged or closed merge requests also start retro only when the
actor has Developer access.

## Intervening in the pipeline

### Stopping automation

- Remove the triggering label (`fs:code:ready`) to prevent the next stage
  from starting. Note: review is triggered automatically by PR events
  (`pull_request`), so closing the PR is the way to stop review dispatch.
  On GitHub, converting the PR to a draft stops only the default open/push
  reviews: the `fs:review:ready` label (same-repo PRs), an authorized
  `/fs-review` comment, or a custom review `trigger` can still start one,
  and a fix loop that a forced review started keeps running through the
  draft (the fix agent's pushes are exempt). On GitLab there is no draft
  skip: merge requests are reviewed on open and push whether or not they
  are drafts.
- Close the issue. Agents don't act on closed issues (except `/fs-triage` which explicitly reopens).

### Restarting a stage

- `/fs-triage` — wipes all labels, reopens the issue, runs triage fresh.
- `/fs-code` — restarts the code agent from the current issue state.
- `/fs-review` — enqueues a new review round.
- `/fs-fix [instruction]` — triggers the fix agent with an optional human directive.

### Taking over manually

At any point you can:

1. Push commits to the agent's PR branch — the review agents will re-review.
2. Close the agent's PR and open your own — the issue labels are your entry point.
3. Remove the `fs:code:ready` label to prevent the code agent from starting, then implement the fix yourself.

Fullsend does not lock you out. The labels are the state machine, and you have full control over them.

## Reference

- [Architecture overview](../../architecture.md) — component vocabulary and execution stack
- [Installing fullsend](../getting-started/) — prerequisite: setup guide
- [Security threat model](../../problems/security-threat-model.md) — how fullsend thinks about security
