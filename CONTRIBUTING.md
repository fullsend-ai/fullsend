# Contributing to Fullsend

Thank you for your interest in contributing! This document covers the social norms and processes we follow.

## First-Time Contributors

This project uses a **vouch system**. AI tools make it trivial to generate plausible-looking but low-quality contributions, so we require first-time contributors to be vouched by a writer or a maintainer before submitting pull requests.

1. Open a [Vouch Request](https://github.com/fullsend-ai/fullsend/discussions/new?category=vouch-request) discussion.
2. Describe what you want to change and why.
3. Write in your own words — do not have an AI generate the request. Requests that read like LLM output will be denied.
4. A writer or a maintainer will comment `/vouch` if approved.
5. Once vouched, you can submit pull requests.

**If you are not vouched, any pull request you open will be automatically closed.** Org members and collaborators with write access bypass this check.

## Commit messages

This project uses [Conventional Commits](https://www.conventionalcommits.org/). See [COMMITS.md](COMMITS.md) for the full specification, type selection rules, and examples.

## DCO (Developer Certificate of Origin)

This project uses the [Probot DCO app](https://github.com/apps/dco) to enforce sign-off on commits. Add `Signed-off-by` to your commits with `git commit -s`.

**Human-driven agent sessions** (e.g., using Claude Code locally) should sign off — the human directing the session is the one certifying the DCO, just as they would for any other commit.

**Autonomous agent commits are exempt** and must never supply the DCO with
`-s` or with `Signed-off-by`. The fullsend code and fix agents run without a
human in the loop at commit time. The DCO is a human attestation — it certifies
personhood and legal authority to contribute. No one is present to make that
certification in an autonomous session. These agents commit using the GitHub
App's bot identity (`<id>+<slug>[bot]@users.noreply.github.com`), which GitHub
recognizes as `author.type: "Bot"`. The Probot DCO app auto-skips bot-authored
commits. The human who merges an agent PR accepts responsibility for the
contribution.

## Pull request workflow

### Opening a PR

- Stage your changes, then run `make lint` before pushing and fix any failures.
- For Go changes, run `make go-test` and add tests for new or modified logic. CI uploads coverage to Codecov and enforces the thresholds in [`.codecov.yml`](.codecov.yml): **80% patch coverage target** on changed lines (**75% enforced floor**, 5% threshold) and **no more than 1% drop** in overall project coverage relative to the base branch.
- On macOS or a Linux distribution other than Ubuntu, `make ci-local` runs the
  same checks in a container that matches the CI runner, so local results
  predict CI (see [`hack/ci-local`](hack/ci-local/README.md)).
- **If your PR introduces a breaking change**, the PR title and every breaking
  commit's subject must carry the `!` suffix (e.g., `feat(harness)!: require
  role field`). GoReleaser builds release notes from commit subjects, not the
  PR title — a missing `!` on a breaking commit means users get no warning
  before upgrading. See [COMMITS.md](COMMITS.md#breaking-changes) for how to
  identify breaking changes and what to include in the commit body.
- Wrap prose in Markdown files at about 80 columns, so diffs show only the
  lines you changed. Tables, code blocks, headings, and long URLs are
  exceptions. See
  [Documentation § Line wrapping](docs/contributing/documentation.md#line-wrapping).
- Every PR must pass the required `behaviour-github-emulator` check. To find
  why it failed and re-run it, see
  [Behaviour testing § On a pull request](docs/guides/dev/behaviour-testing.md#on-a-pull-request).
- Keep PRs focused. One problem area or decision per PR is easier to review than a grab-bag.
- If your change touches a problem doc, make sure the "Open questions" section still makes sense after your edit.

### Review etiquette

- **The person driving a pull request gets it merged**, once requested
  reviewers have responded, review threads are resolved and the PR has all
  required approvals. ADRs require two maintainer approvals; see
  [Working with ADRs](#working-with-adrs).
  - If you can merge (you hold the Write or Maintainer role), add the PR to
    the merge queue yourself. It still needs an approval from someone else
    first.
  - If you cannot merge, ask the person who approved it to merge it. If you do
    not know who to ask, mention `@fullsend-ai/maintainers` on the pull
    request.
  - For an agent-authored PR, the person who triggered or steered the agent is
    driving it. An agent-authored PR that nobody is driving is merged by its
    approver.
- **The PR author resolves review comments.** The author can address feedback
  and resolve the conversation themselves.
- **If you need to block a PR on your feedback, use "Request changes."** A
  comment alone is advisory; the author may resolve it at their discretion.
  The "Request changes" review status signals that the PR should not merge
  until the reviewer clears it by submitting an approving review. If the
  reviewer is unavailable, only a maintainer may dismiss the review, with a
  reason in the dismissal comment. Keep the reviewer's threads open while the
  review blocks the PR; do not resolve them to bypass the block. Once the
  reviewer clears the block by approving, or a maintainer dismisses the review
  because the reviewer is unavailable, the PR author resolves those threads as
  usual. This is only applicable to project members with Write access or
  higher.
- **Be constructive.** Disagreement is expected and valuable. Critique ideas, not people. When you push back on a proposal, suggest an alternative or explain what concern drives your objection.

### Conducting a manual review

Every PR gets automated review for correctness, security, style, and docs.
Human review is not for repeating that work. It validates what agents cannot:
intent and product alignment, architecture fit, future complexity, shared
ownership, tribal knowledge, and risk calibration.

#### Finding a PR to review

There are several ways to find a PR that needs a human-driven review:

- **Work on a team:** Join a team collaborating on a common feature. You can
  review PRs from the other members of your team.
- **Check the manual review queue:** Filter the pull request list with
  `label:fs:review:manual-review` to show only PRs that the automated review
  escalated for a human decision. The legacy `requires-manual-review` label
  might also appear on some PRs.
- **Review what interests you:** If there is a specific feature in Fullsend
  that you find interesting, reviewing a PR associated with that feature is
  a great way to learn more.
- **Ask a maintainer:** Reach out to one of the maintainers and ask whether
  any priority features could benefit from a human-driven review.

#### Start with intent

Read the PR description, linked issue, and any ADR, plan, or spec
before you look at code. Understand what the PR is trying to achieve, then
judge how it achieves it. For agent-authored PRs, validate the agent's
interpretation of the issue, not just the implementation.

Before commenting, confirm you can answer:

1. What problem does this solve and for whom?
2. What would you expect it to touch, and not touch?
3. How would you test it, and does the PR match that?

If you cannot, ask the author for context first.

#### Agents may assist, humans must drive

You may use an agent to summarize a diff, trace call sites, or suggest edge
cases. Avoid posting raw agent output as your review.

A human-driven review means you understood the PR, formed your own judgment,
and can explain every finding. Approving means you believe the change fits
the project's direction and conventions, not just that no tool complained.
See [LADDER.md § Substantive reviews](LADDER.md#substantive-reviews) for
what counts. Do not submit agent text as your own if you did not perform an
examination of the output. Treat agent output as a private triage list and
verify findings yourself, ideally by running the change.

#### Leave feedback that is valuable, not burdensome

Review has a cost. Keep signal high:

- **Curate:** Filter agent suggestions. Drop false positives, duplicates of
  automated findings, and non-consequential nits.
- **Prioritize:** Separate must-fix from suggestion. Make clear what blocks
  merge when you use "Request changes."
- **Explain why:** Link to the relevant ADR or doc, state the concern, and
  suggest an alternative. "Fix this" without context is not a review.
- **Match scope:** Do not turn a focused fix into a redesign. Note
  follow-ups separately.
- **Follow through:** Recheck updates and confirm fixes. An approval that
  says what you checked is more useful than a silent checkmark.

### Reworking a PR

When a PR needs a significant change in approach — not just addressing review feedback, but rethinking the implementation or design — close the existing PR with a comment explaining why, and open a new one. Link the new PR to the old one for historical continuity. This is preferred over force-pushing because:

- Reviewers see a fresh PR in their queue instead of missing that the content changed completely.
- The closed PR preserves the original discussion and the reasoning behind the pivot.
- Metrics can track rework cycles accurately.

Small adjustments in response to review feedback are normal iteration — this guideline applies when the underlying approach changes.

### Merging

- PRs require approval from a [CODEOWNERS](CODEOWNERS) member before
  merging. ADRs also need approval from two maintainers; see
  [Working with ADRs](#working-with-adrs).

## Working with ADRs

ADRs require approval from two maintainers before merging.

ADRs (Architecture Decision Records) are **point-in-time records**. Once accepted, do not substantially rewrite their Context, Decision, or Consequences sections — if a decision needs to change, write a new ADR that supersedes the old one. Minor annotations are welcome: cross-references to related ADRs, short notes linking to newer decisions, and typo fixes. See the [ADR template](docs/ADRs/0000-adr-template.md) and [ADR 0001](docs/ADRs/0001-use-adrs-for-decision-making.md) for full details.

ADRs establish durable rules - they document new invariants. Use the [ADR filing test](skills/writing-adrs/SKILL.md#decide-whether-to-write-a-new-adr) to figure out if you need a new ADR.

### ADRs and implementation code

Human contributors may include an ADR and its implementation in the same PR when it makes sense. Bundling helps reviewers see what a decision actually means in code and avoids an extra review cycle. Use your judgment based on two factors:

- **PR size.** If adding the implementation would make the PR excessively large, submit the ADR first and follow up with implementation.
- **Rewrite risk.** If the ADR discussion is likely to change direction — causing significant implementation rework — submit the ADR on its own. Get alignment on the decision before writing the code.

**Autonomous agents should always submit ADRs and implementation as separate PRs.** The ADR should be merged first, then a separate issue drives the implementation. This keeps agent-produced PRs focused and independently reviewable.

### ADR numbering

ADR filenames use a four-digit number (`NNNN-short-description.md`). When multiple PRs add ADRs concurrently, number collisions can happen. Before merging, use the `/renumber-adr` skill to check whether your ADR number is still available on the target branch and renumber if needed.

## Deprecation notices in documentation

When a feature, field, command, or workflow is deprecated, label it clearly in
the user-facing documentation so readers can distinguish current functionality
from deprecated functionality. Use the following conventions consistently.

### Blockquote notice (preferred for sections)

Place a blockquote at the top of the section that describes the deprecated
feature. Use this format:

```markdown
> **Deprecated:** `<feature>` is deprecated. Use `<replacement>` instead.
> <Migration guidance — one or two sentences explaining how to migrate.>
```

Key elements:
- Start with **`> **Deprecated:**`** (bold, followed by a colon).
- Name the deprecated feature explicitly.
- Describe the replacement and how to migrate.

### Inline annotation (for field references and tables)

When a deprecated item appears in a table, code block, or field reference,
add a short inline annotation:

```yaml
runner_env:    # ⚠ Deprecated: use env.runner instead
```

```markdown
| `env`, `runner_env` (deprecated) | Merged; child keys win |
```

### Sidebar or guide index entry

When an entire guide page is deprecated, annotate the link in the index:

```markdown
- [Building custom agents](path) — _(deprecated — see [Replacement](path))_
```

### What to include

Every deprecation notice should answer three questions:
1. **What** is deprecated?
2. **What replaces it?** (link to the replacement feature or guide)
3. **How do I migrate?** (command, config change, or link to migration docs)

If there is no replacement yet, say so explicitly (e.g., "removal is planned
for a future release; no migration is needed").

### When to add notices

- When a feature is deprecated, update the affected user-facing docs in the
  same PR or a follow-up.
- When touching a doc page that references a deprecated feature without a
  notice, add one.
- Do not remove deprecated content from docs — label it so users on older
  versions can still find the reference material.

## Building from source

```bash
make go-build
```

The binary is written to `./bin/fullsend`. To run agents locally with the built binary, see [Running agents locally](docs/guides/user/running-agents-locally.md).

When working from this checkout (especially mint-mutating commands), prefer
`go run ./cmd/fullsend …` over a preinstalled binary so the CLI matches the
branch under edit. See [Running the fullsend CLI](docs/contributing/go-code.md#running-the-fullsend-cli). End-user and operator guides continue to document the released `fullsend` binary.

## Issues

When in doubt about whether something warrants a PR, start with an issue. Issues are low-friction and can graduate into PRs, problem docs, or ADRs later.

To find open issues for human contribution, use the [contributor issue search](https://github.com/fullsend-ai/fullsend/issues?q=is%3Aissue%20is%3Aopen%20-author%3Aapp%2Ffullsend-ai-fullsend%20-author%3Aapp%2Ffullsend-ai-triage%20-author%3Aapp%2Ffullsend-ai-review%20-author%3Aapp%2Ffullsend-ai-prioritize%20-author%3Aapp%2Ffullsend-ai-coder%20-author%3Aapp%2Ffullsend-ai-retro%20-label%3Aready-to-code%20-label%3Afs%3Acode%3Aready). This search excludes issues reserved for agents.

### Where to file experiments-related issues

> **Status: proposed, pending maintainer confirmation.** The split below documents the de facto filing pattern observed since `fullsend-ai/experiments` became a submodule of this repository. A maintainer has not yet confirmed it as the intended policy — see [#588](https://github.com/fullsend-ai/fullsend/issues/588). Treat this section as a proposal until that confirmation lands.

[`fullsend-ai/experiments`](https://github.com/fullsend-ai/experiments) is a separate repository, vendored here as the `experiments/` git submodule and published on the docs site. File issues in the repository that owns the code or configuration being changed:

| File in | When the work is |
|---------|------------------|
| [`fullsend-ai/experiments`](https://github.com/fullsend-ai/experiments/issues) | Experiment source, conventions, lint scripts, CI, or config **inside** the experiments repository (the `experiments/` tree), including new spikes and prototypes. |
| [`fullsend-ai/fullsend`](https://github.com/fullsend-ai/fullsend/issues) | How this repository consumes the submodule: `.gitmodules`, CODEOWNERS entries, Renovate bump/auto-merge policy, the `docs/experiments` symlink, ignore rules, and docs-site wiring. Also file here for fullsend product or platform work that cites an experiment as evidence. |

When the right tracker is unclear, file in this repository and link the [experiments issue tracker](https://github.com/fullsend-ai/experiments/issues) in the body. Search both repositories before filing — the same topic may already exist in the other tracker.

The [`filing-issues`](skills/filing-issues/SKILL.md) skill encodes this split for automated filing.

## Contributor ladder

This project defines five contributor roles. Vouched, Triage, Write,
and Maintainer form a ladder, and each one grants additional
capabilities. Admin is a separate role for administrative work. See
[LADDER.md](LADDER.md) for the criteria for every role and how to
request each one.

[MAINTAINERS.md](MAINTAINERS.md) describes what maintainers do and the
time commitment.

## License

All contributions to this project are made under the [Apache License, Version 2.0](LICENSE). By submitting a pull request, you agree that your contributions will be licensed under this license.
