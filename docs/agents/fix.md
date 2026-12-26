---
description: How the fullsend fix agent reads PR review feedback, implements targeted fixes, runs tests and linters, and commits the result.
---

# Fix Agent

![Fix agent icon](icons/coder.png)

Review-feedback specialist that reads review comments on open PRs, implements targeted fixes, runs tests and linters, and commits the result.

## How the agent works

The fix agent is triggered when the [review agent](review.md) requests changes or when a human issues a `/fs-fix` command on a PR. It follows the same sandboxed pipeline as the [code agent](code.md).

1. **Pre-script** validates inputs and checks the iteration cap (preventing infinite fix loops).
2. **Sandbox** — the agent reads each review finding, implements targeted fixes, and verifies them against tests and linters.
3. **Validation loop** — the output is checked against a schema, with up to 2 retry iterations if the output is malformed.
4. **Post-script** pushes the commit and posts a summary comment on the PR.

### What the agent reads

The fix agent has two operating modes with different primary inputs:

**Bot-triggered** (review agent requests changes):

| Input | Source | How it gets there |
|-------|--------|-------------------|
| Review body | Latest `CHANGES_REQUESTED` review from a review bot | Pre-fetched on the runner before the sandbox starts, injected as `review-body.txt` |
| PR diff | `gh pr diff` inside the sandbox | Agent calls this to understand what code changed |
| Repository checkout | Full repo at PR/MR HEAD | Checked out on the runner, mounted into the sandbox |
| Repo conventions | `AGENTS.md`, `CLAUDE.md`, `CONTRIBUTING.md` | Read from the checkout inside the sandbox |

**Human-triggered** (`/fs-fix [instruction]`):

| Input | Source | How it gets there |
|-------|--------|-------------------|
| Human instruction | Free text after `/fs-fix` in the comment | Extracted by the workflow, passed as `HUMAN_INSTRUCTION` env var (up to 10,000 bytes) |
| PR diff | `gh pr diff` inside the sandbox | Same as bot-triggered |
| Repository checkout | Full repo at PR HEAD | Same as bot-triggered |
| Repo conventions | `AGENTS.md`, `CLAUDE.md`, `CONTRIBUTING.md` | Same as bot-triggered |
| Review body (if any) | Prior `CHANGES_REQUESTED` review from a review bot | Still injected as `review-body.txt`, but human instruction takes precedence |

When a human instruction is present, it supersedes the review body as the
primary directive.

On GitLab, dispatch pipelines run from the repository default branch, so
the fix job fetches the MR source SHA into `target-repo/` and points
`--target-repo` there before `fullsend run`. Trusted `.fullsend/` config
continues to be read from the default-branch working tree. Fetching the
source branch without checking it out is not sufficient: the sandbox
inherits the runner checkout, and the agent cannot recover the reviewed
revision from inside the sandbox.

**GitLab fork and cross-project MRs:** the job-level fork gate (`IS_FORK`)
still denies both the **code** and **fix** agents outright on a
fork/cross-project dispatch. Code opens a new MR against the target
project and has no analogous validated source revision to check out.
Fix is denied for a different reason: although the pre-script
(`checkout-mr-source.sh`) already resolves the MR's source project,
branch, and head SHA through `fullsend resolve-mr-source` (never
trusting the job's `IS_FORK` pipeline variable or any other unverified
CI variable), fetches and checks out that exact revision — fetching
from the source project even when it differs from the target project —
and runs a pre-push safety gate, `fullsend check-protected-branch`,
against the resolved source project and branch before the fix agent
ever runs, the runner-side post-script that actually pushes the
resulting fix commit still targets this job's own project and branch
rather than the validated source project. A validated checkout alone is
not enough to make a fork/cross-project fix dispatch safe to publish, so
the `IS_FORK` gate stays in place for `fix` until a source-targeted
publish path ships in a follow-up PR (#7814).

### What the agent does not read

This is worth being explicit about, because the fix agent's scope is narrower
than you might expect:

- **Inline PR review comments.** The agent reads the consolidated review body,
  not individual line-level comments. If you need the agent to act on a
  specific inline comment, copy the relevant text into a `/fs-fix` instruction.
- **Other PR comments.** General discussion comments on the PR are not part of
  the agent's context. Only the review body and the `/fs-fix` instruction are
  read.
- **CI logs and check status.** The fix agent does not read GitHub Actions logs,
  check run output, or merge readiness indicators. It addresses review
  feedback, not CI failures. (The [code agent](code.md) handles CI failures
  during implementation.)
- **Issue body.** Jira-originated PRs/MRs can use the built-in Jira provider
  to read their originating ticket. This requires a compatible fix harness;
  see [Jira origin in fix runs](../cli/run.md#jira-origin-in-fix-runs).
  Other linked issues are outside the fix agent's context.

### Links and URLs in instructions

The `/fs-fix` instruction text can contain URLs. Whether the agent can use them
depends on where the URL points:

| URL type | Works? | Why |
|----------|--------|-----|
| Same-repo issue or PR (`#123` or full GitHub URL) | Yes | Agent resolves via `gh` CLI through the GitHub API |
| Same-repo file or commit | Yes | Same mechanism — GitHub API via minted token |
| Cross-repo GitHub URL | No | Minted token is scoped to the target repo only |
| GitHub Gist | No | `gist.github.com` is not routable through the sandbox proxy |
| External URL (docs, pastebins, etc.) | No | Sandbox proxy blocks all non-API HTTP egress (403 Forbidden) |

GitHub may auto-shorten same-repo URLs in rendered comments (e.g.,
`https://github.com/org/repo/issues/2` becomes `#2`), but the dispatch
pipeline reads the raw comment body, so the full URL is preserved in the
instruction text either way.

**If you need the agent to act on external context**, paste the relevant
content directly into the `/fs-fix` comment rather than linking to it. The
instruction supports multi-line text (up to 10,000 bytes).

### Iteration limits

The fix agent enforces iteration caps to prevent infinite review-fix loops:

- **Bot-triggered:** up to 5 iterations per PR (configurable).
- **Human-triggered:** up to 10 total iterations per PR (configurable), shared
  across bot and human triggers.
- When a bot-triggered run is approaching the bot cap, the agent applies the
  `fs:fix:needs-human` label.
- When the cap is exceeded, the run fails before the sandbox starts and the
  status comment shows the escalation message (a human can still `/fs-fix`).
- On GitLab, the poller checks the bot cap before it dispatches a
  bot-triggered fix pipeline. It counts the merge request's commits by the
  `fullsend-fix` author, as the fix job does. It applies the default cap of 5,
  or a lower `fullsend-fix-budget/N` label. When the next run would exceed the
  cap, the poller starts no pipeline and records the review as handled. It
  posts one note on the merge request saying a human needs to take over.
  The poller treats a note as bot-authored when the API's `author.bot` flag
  is set, or when the author is the poller itself, the registered Analyst, or
  a project access token bot. The GitLab Notes API can omit `author.bot`, so
  the poller sets `is_bot` in the dispatch payload from this same
  classification. The fix job reads `is_bot` to choose the bot or human cap,
  so the gate and the job agree.
  Human `/fs-fix` commands are not gated by the poller. If the commit lookup
  fails, the poller dispatches anyway. The in-job check stays the final guard.
  The poller skips this check when the repository customizes the fix harness
  (a local `harness/fix.yaml`, or a `config.yaml` fix entry with `source:` or
  `harness:`), because the cap may differ from the default.
- Each `/fs-fix` comment cancels any in-flight fix run for the same PR and
  starts a new one.

## How it helps

- Review feedback is addressed quickly — often before the reviewer checks back.
- Fixes are scoped to exactly what the review requested, reducing churn.
- The iteration cap prevents the fix and [review](review.md) agents from looping indefinitely.

## Commands

| Command | Where | Effect |
|---------|-------|--------|
| `/fs-fix` | PR comment | Triggers the fix agent on the PR |
| `/fs-fix-stop` | PR comment | Disables the fix agent for this PR |

`/fs-fix` requires write-level repository permission (admin, maintain, or
write). The PR/MR author may always run `/fs-fix-stop` on their own PR/MR;
anyone else needs write-level permission or higher, and bot-authored
comments cannot use it.

The `/fs-fix-stop` comment must contain only the command — no other text and
no trailing punctuation — and it applies to PRs/MRs only.

The `/fs-fix` command accepts optional free-text instructions after the
command. The text is passed to the agent as a human instruction, giving you
direct control over what to fix:

- `/fs-fix` — fix whatever the [review agent](review.md) flagged
- `/fs-fix you forgot to update the docs here`
- `/fs-fix the error handling in processItem needs to distinguish between retryable and fatal errors`
- `/fs-fix address the concern raised in #42` — same-repo references work
  ([details](#links-and-urls-in-instructions))

The fix agent also triggers automatically when the [review agent](review.md) submits a
"changes requested" review on a same-repo PR (fork PRs are blocked). On GitHub
this is the native `pull_request_review` event; on GitLab it is an MR note that
contains `<!-- fullsend:changes-requested -->`, dispatched through the webhook
fast path with the poller as backstop. Both paths keep the note only when its
author is the registered Analyst identity (the Poller bot user in
single-identity installs), so with distinct Analyst and Poller identities the
Analyst-authored changes-requested note does dispatch fix automatically;
markers from the Poller or any other bot stay filtered.

For **PRs authored by the fullsend code agent** (`fullsend-ai-coder[bot]`), or
by the configured app-set coder (`${FULLSEND_APP_SET}-coder[bot]`), automatic
fixing happens with no extra setup — the fix agent responds to review feedback
out of the box. In `gh pr view --json author` output, the configured coder is
identified as `app/${FULLSEND_APP_SET}-coder` and must also have
`.author.is_bot == true`. PRs from other bots (e.g., Renovate) require the
`fs:fix:opt-in` label; without it, the bot-triggered fix run is dispatched but
the eligibility check exits early with a warning. See
[Bot identities](../contributing/bot-identities.md) for how the eligibility
script identifies the coder bot across different API surfaces.

For **human-authored PRs**, the fix agent will not auto-fix review feedback
unless you opt in by adding the `fs:fix:opt-in` label. This prevents the agent
from pushing commits to your branch without your consent. You can still use
`/fs-fix` at any time regardless of the label — the label only controls
automatic (bot-triggered) runs.

`/fs-fix-stop` adds the `fs:fix:no-fix` label to the PR, preventing any
further bot-triggered fix runs. It does not cancel a fix run that is already
in flight. Human-triggered `/fs-fix` commands still work. Remove both
`fs:fix:no-fix` and any leftover `fullsend-no-fix` to re-enable automatic
fixes. `/fs-fix` requests a human-triggered run without removing stops.

**GitLab scope note:** on GitLab, the dispatch router enforces the same
gates as GitHub's changes-requested dispatch path for the MR-note path
described above: the `fs:fix:no-fix` stop valve (older pollers apply
`fullsend-no-fix`; either spelling blocks), and the `fs:fix:opt-in`
opt-in gate for human-authored and non-coder-bot MRs (readers still
accept the legacy `fullsend-fix` spelling) —
the label check
[`check-fix-eligibility.sh`](../../.github/scripts/check-fix-eligibility.sh)
enforces on GitHub, plus the author write-access check
[`reusable-dispatch.yml`](../../.github/workflows/reusable-dispatch.yml)
adds on top of it for human authors (GitHub's `[bot]`-suffixed PR
authors dispatch label-free with no permission check; GitLab applies
the write check to every non-coder author): a labeled marker dispatches fix only while the MR
author still holds at least Developer access to the project, so an
author removed from the project or dropped below Developer cannot start
a write-capable run just by carrying the label. The poller carries the
MR author's identity and project membership role in the normalized
event (`state.change_proposal.author_kind` and
`state.change_proposal.author_role`), the role resolved the way actor
roles are. Identity resolution works the way fork detection does: the
registered Coder identity — whose GitLab user ID
the poll and dispatcher jobs export after resolving it with the Coder
credential — classifies as `coder` and re-enters fix label-free; every
other author the poller's bot detection classifies as a bot — the MR
author's GitLab bot flag, the registered Poller or Analyst identity, or
the project access token username pattern — classifies as `bot` (a
third-party bot on an instance that omits the nested bot flag and whose
username defeats the pattern classifies as `human`, erring toward the
side the gate already restricts), a human as `human`, and an
author that cannot be resolved is unknown and fails closed. Role
resolution follows the same fail-closed rule: a confirmed non-member
resolves as `none` and the gate refuses the labeled marker, and a
lookup failure fails the event rather than dispatching on an unresolved
role. Human
`/fs-fix` commands are not gated: the label only controls automatic
(bot-triggered) runs. The label is read when the marker is evaluated —
a label present on the MR at that evaluation counts, even when it was
added after the note arrived and a later poll collects it. Once the
poller's discovery watermark has moved past the note — later activity
the poller observes moves it, and a merge-request label change does
not itself trigger a run — adding the label no longer re-evaluates
that review, so use `/fs-fix` for a review that has already aged out.
Repos installed before this release must re-run
`fullsend repos install` so the poll and dispatcher job scripts export
the Coder ID; until then the coder exemption is inert and bot-triggered
fix on coder-authored MRs stays label-gated (the poll job warns).

## Control labels

| Label | Meaning |
|-------|---------|
| `fs:fix:opt-in` | Enables automatic bot-triggered fix runs on human-authored PRs and PRs from bots other than the fullsend code agent. Without this label, the fix agent only runs when explicitly invoked via `/fs-fix`. PRs authored by `fullsend-ai-coder[bot]` are always eligible without this label. **GitLab:** enforced — MRs authored by the registered Coder identity are eligible without this label; every other author (human, other bot, or unresolvable — which fails closed) requires it. See the scope note above. Readers still accept the legacy `fullsend-fix` spelling. |
| `fs:fix:no-fix` | Prevents bot-triggered fix runs on this PR. Applied by `/fs-fix-stop`. Human `/fs-fix` commands are unaffected. Takes priority over `fs:fix:opt-in`. Enforced on both GitHub and GitLab. Readers still honor leftover `fullsend-no-fix`; remove both to re-enable automatic fixes. |
| `fs:fix:budget/<N>` | Lowers the automatic fix iteration cap for this PR to `N`. `N` must be a positive integer of at most nine digits with no leading zeros, and it only ever tightens the bot cap. With several budget labels the smallest valid value wins, across both this spelling and leftover `fullsend-fix-budget/<N>`. |
| `fs:fix:needs-human` | The fix agent is approaching its iteration cap and needs human direction. Applied automatically when a bot-triggered fix iteration reaches the warning threshold. This is operator-facing state, not a dispatch stop or opt-in, so bounded event transport does not reserve it. |

Labels follow the `fs:<agent>:<purpose>` convention in
[ADR 0103](../ADRs/0103-default-agent-label-naming-convention.md). Readers
still accept the legacy spellings during migration. See
[Migrating agent labels](../guides/user/migrating-agent-labels.md).
`skip-triage` / `fs:triage:skip` is read the same way.

## Configuration and extension

See [Configuring with AGENTS.md](../guides/user/customizing-with-agents-md.md) and
[Configuring with Skills](../guides/user/customizing-with-skills.md).

### Image and network policy synchronization

By default, the fix and [code agent](code.md) use the same upstream container
image and overlapping sandbox policies (`policies/code.yaml` and
`policies/fix.yaml` in [fullsend-ai/agents](https://github.com/fullsend-ai/agents)).
They are separate harnesses, though — you can override each independently when
their needs diverge. For example, you might keep Jira endpoints out of the code
agent's policy while allowing them on the fix agent when reviewers ask you to
verify something against a ticket during PR feedback.

> **Warning:** If you customize image, `policy:`, or `providers:` on only one
> agent by mistake, the other may fail with no obvious reason (for example, a
> package manager or registry endpoint allowed in code but not fix).

**Recommended configuration**

If you want both agents to share one behavior set — one place to edit image,
policy, providers, and runner scripts — put the same overrides in both harness
files in your repo's `.fullsend/` directory:

```yaml
# .fullsend/harness/code.yaml  (register as source: harness/code.yaml in config.yaml)
base: https://raw.githubusercontent.com/fullsend-ai/agents/<tag>/harness/code.yaml#sha256=…
image: ghcr.io/your-org/your-fullsend-image@sha256:…
policy: policies/base.yaml
providers:
  - vertex-ai
  - github
  - package-registries

# .fullsend/harness/fix.yaml  (register as source: harness/fix.yaml in config.yaml)
base: https://raw.githubusercontent.com/fullsend-ai/agents/<tag>/harness/fix.yaml#sha256=…
image: ghcr.io/your-org/your-fullsend-image@sha256:…
policy: policies/base.yaml   # same file — edit once, both agents use it
providers:
  - vertex-ai
  - github
  - package-registries
```

Keep the shared policy at `.fullsend/policies/base.yaml`. The policy file
defines non-network sandbox restrictions only — filesystem access, landlock, and
process identity. Network access is controlled through `providers:` profiles
listed in the harness (see [Architecture](../architecture.md#agent-sandbox) for details on
provider-backed policy composition) — when
unifying configuration, keep the `providers:` list the same on both harnesses
too. The same pattern applies to `pre_script` and `post_script` when you want a
single place to maintain runner-side behavior.

See [Customizing Agents](../guides/user/customizing-agents.md) for harness
composition.

### Variables

None.

## Source

[`fullsend-ai/agents` — `harness/fix.yaml`](https://github.com/fullsend-ai/agents/blob/main/harness/fix.yaml)
