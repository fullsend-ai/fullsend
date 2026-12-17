---
description: How the fullsend retro agent runs retrospectives on agent workflows and proposes improvements as structured GitHub issues.
---

# Retro Agent

![Retro agent icon](icons/retro.png)

Performs retrospectives on agent workflows — analyzes what happened, identifies improvement opportunities, and proposes changes as structured GitHub issues.

## How the agent works

The retro agent is triggered after a workflow completes when the event actor
has write access and closes or merges a same-repository PR. Users with write
access can also start it with `/fs-retro`. It reconstructs the full workflow graph — [triage](triage.md),
[code](code.md), [review](review.md), [fix](fix.md), and human interactions —
by fetching issue and PR timelines, agent run logs, and review threads.
GitLab merge requests use the same write-level requirement: the actor who
merges or closes the MR must have Developer access.

1. **Pre-script** gathers metadata about the originating PR or issue.
2. **Sandbox** — the agent reads the full workflow history, identifies patterns (wasted cycles, missed context, repeated failures), and writes structured proposals. It uses the retro-analysis and finding-agent-runs skills. The agent cannot write files or edit code in the target repo.
3. **Validation loop** — output is checked against a schema, with up to 2 retries.
4. **Post-script** creates GitHub issues from the agent's proposals.

When triggered via `/fs-retro`, the human's comment is passed to the agent as high-signal direction about what to focus on.

## How it helps

- Every workflow gets a post-mortem, not just the ones that failed badly enough for someone to notice.
- Improvement proposals are filed as issues with context, so they enter the normal triage/prioritize pipeline.
- Patterns across multiple retros surface systemic issues (e.g., a skill that consistently underperforms).

## Commands

| Command | Where | Effect |
|---------|-------|--------|
| `/fs-retro` | PR or issue comment | Triggers a retrospective analysis |

Requires write-level repository permission (admin, maintain, or write).

The `/fs-retro` command accepts optional free-text instructions after the
command. The text is passed to the agent as high-signal direction about what
to focus on:

- `/fs-retro` — general retrospective on the workflow
- `/fs-retro figure out why the review agent approved this and make sure it never happens again`
- `/fs-retro the code agent spent 30 minutes on a 2-line fix, what went wrong`

The retro agent also runs automatically when a same-repository PR is closed
(merged or not) by an actor with write access. On GitHub, a fork PR closed
by such an actor gets the same automatic retro, through the managed
`fullsend-fork-pr.yaml` workflow (see
[Fork pull requests](../guides/getting-started/repo-management.md#fork-pull-requests)); a user with
write access can also run `/fs-retro` on a closed or merged fork PR.
Merge-queue events follow the same rule: the event
sender must have write access. Other automated senders without repository
write access do not start retro; a write-authorized user can run `/fs-retro`
afterward. On GitLab, merged or closed MRs also start retro only when the actor
has Developer access. A custom retro harness role cannot lower the write
threshold for a GitHub `/fs-retro` command.

## Control labels

| Label | Meaning |
|-------|---------|
| `fs:retro:skip` | GitLab only. Add it to an MR before closing or merging to skip automatic Retro through the native GitLab webhook or event poller. Leave it in place until the event is processed. It does not cancel a queued run or prevent an authorized `/fs-retro` comment. |
| `fs:triage:ready` | Applied by the post-script to proposal issues so they enter the [triage](triage.md) pipeline automatically. |

## Configuration and extension

See [Configuring with AGENTS.md](../guides/user/customizing-with-agents-md.md) and
[Configuring with Skills](../guides/user/customizing-with-skills.md).

### Variables

Set these in the retro harness `env.runner`, typically through a `base:`
overlay in `config.yaml`. The Jira-filing overlay and its required repository
secrets and variables are documented in
[Retro proposals in Jira](../guides/user/jira-integration.md#retro-proposals-in-jira).

| Variable | Description | Default | Valid values |
|----------|-------------|---------|--------------|
| `FULLSEND_TRACKER` | Destination for retro proposals. Set to `jira` to file them in Jira instead of the forge; that opt-in makes `fullsend run` require a Jira credential and refuse a run without one before the pre-script starts. | Matches `FULLSEND_FORGE` | `jira`, or the forge value |
| `RETRO_MODE` | Output mode. `summary_only` files no issue and skips every Jira requirement on a run that originates from the forge (a PR, MR or issue), so it needs no Jira credential or configured `JIRA_BASE_URL` there — an overlay reference to either resolves empty. The exemption follows the harness `role:` — the same field dispatch keys its Jira credential forwarding on — so a custom retro harness under `role: retro` gets it whatever its name, and an agent named `retro` registered under another role does not. A run that started from a Jira issue — a Jira-originated run, or a manually dispatched one whose `ORIGINATING_URL` is a Jira issue URL — still posts its summary back to that issue, so the credential stays required even in `summary_only`. | `all` | `all`, `summary_only`, `issues_only` |
| `RETRO_JIRA_PROJECT` | Jira project where proposals are filed when `FULLSEND_TRACKER=jira`. It must match `tracker.jira.project` or an allowed target. | None (required for Jira filing) | Jira project key |
| `JIRA_BASE_URL` | Jira Cloud site the retro scripts read. On GitHub, dispatch exports it when the repository variable or the `jira_base_url` input is set; otherwise set it literally. Required by the scripts outside `summary_only`; on a forge-originated `summary_only` run `fullsend run` resolves an unset reference empty. | None | `https://<site>.atlassian.net` |
| `JIRA_TOKEN` | Jira API token the scripts authenticate with. Map it from `FULLSEND_JIRA_TOKEN`; a `FULLSEND_JIRA_TOKEN` entry on its own does not authenticate the pre-script. | None (required for Jira filing, and for a run that started from a Jira issue) | Secret string |
| `JIRA_USER_EMAIL` | Bot user's email for Basic auth. Map it from `FULLSEND_JIRA_EMAIL`; the scripts inherit no `FULLSEND_` email, and without it they use Bearer auth. | None (optional; omit for a service account) | Email address |
| `FULLSEND_DIR` | `.fullsend` directory the scripts read `tracker.jira` from. `fullsend run` expands `${FULLSEND_DIR}` but does not pass it to the scripts unless the overlay maps it. | None (required for Jira filing) | Directory path |
| `FULLSEND_JIRA_CLIENT_ID`, `FULLSEND_JIRA_CLIENT_SECRET` | OAuth client credentials mapped as an alternative to `JIRA_TOKEN`. Set both under these `FULLSEND_` names, not as `JIRA_CLIENT_ID`/`JIRA_CLIENT_SECRET`. | None | Secret credentials |

The full variable table, including the `RETRO_INFLIGHT_*`, `RETRO_ARCH_DOC_*`
and Jira context-tuning knobs, lives in
[`fullsend-ai/agents` — `docs/retro.md`](https://github.com/fullsend-ai/agents/blob/main/docs/retro.md#variables).

## Source

[`fullsend-ai/agents` — `harness/retro.yaml`](https://github.com/fullsend-ai/agents/blob/main/harness/retro.yaml)
