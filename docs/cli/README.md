---
sidebar_label: Overview
---

# Fullsend CLI

The `fullsend` CLI manages the complete fullsend lifecycle: provisioning GCP infrastructure, configuring GitHub, enrolling repositories, and running agents locally.

## Installation

Download the latest binary from [GitHub Releases](https://github.com/fullsend-ai/fullsend/releases). For detailed setup instructions, see [Getting Started](../guides/getting-started/).

To update an installed binary later, run [`fullsend self-update`](self-update.md).

## Command groups

| Command group | Description |
|--------------|-------------|
| [`fullsend agent`](agent.md) | Generate a custom agent and manage agent registrations — new, add, list, set, update, remove |
| [`fullsend github`](github.md) | Configure GitHub repos — setup and single-value config updates |
| [`fullsend inference`](inference.md) | Manage inference credentials — GCP Workload Identity Federation for Agent Platform, OpenAI WIF enrolment for GPT on pi or codex, and `gateway status` to check an inference gateway block and its authentication |
| [`fullsend mint`](mint.md) | Deploy and manage the OIDC token mint service |
| [`fullsend repos`](repos.md) | Manage per-repo installations at scale via declarative manifest |

## Additional commands

| Command | Description |
|---------|-------------|
| [`fullsend run`](run.md) | Execute an agent locally in a sandbox. See [running agents locally](../guides/user/running-agents-locally.md). |
| `fullsend review-dedup` | Decide whether an unchanged synchronize event can skip review, publish the skip note, or supersede an earlier skip note. |
| [`fullsend prepare`](prepare.md) | Resolve an agent's sandbox image as `fullsend run` does, pre-pull a private image with the CI job's registry credential (`ghcr.io` on GitHub Actions, `CI_REGISTRY` on GitLab CI) as `run` does, and create and delete a restrictive preflight sandbox, which makes the gateway pull the image. Run it once before many parallel runs. `--json` prints the resolved image, architecture, and result. |
| [`fullsend poll`](poll.md) | Discover forge events and dispatch agent pipelines — GitLab cron polling, Jira polling, and the GitLab webhook fast path. |
| [`fullsend dispatch`](dispatch.md) | Evaluate harness CEL triggers for one forge event and print the dispatch matrix, or decide routing for one built-in agent with `--route`. |
| `fullsend bot-role` | Resolve the registered Fullsend role ([ADR 0107](../ADRs/0107-bot-identity-resolution-for-dispatch-authorization.md)) of the actor that produced a comment on the entity the run handles (`--entity <entity.id> --comment <action id>`) — a harness pre-/post-script helper: `fullsend run` starts the loopback bot-role helper and hands the scripts `FULLSEND_BOT_ROLE_URL`/`FULLSEND_BOT_ROLE_TOKEN` and the entity's canonical ID as `FULLSEND_ENTITY_ID`, so scripts learn a comment's bot role without touching the OIDC token. The answer is for the comment's current-revision actor (the last editor of an edited comment). Prints the registered role or `no_match` and exits 0; a lookup that cannot be completed, a comment on another entity, or a run with no trusted lookup (GitLab and Jira today, and any run with no mint URL, no Actions OIDC environment, or no resolvable GitHub entity) exits non-zero with empty stdout, so callers fail closed. See [Bring your own agent](../guides/user/bring-your-own-agent.md#resolving-a-comments-bot-role). |
| [`fullsend lock`](lock.md) | Pin remote dependencies to `lock.yaml`. |
| [`fullsend lint`](lint.md) | Lint `config.yaml` and agent harness definitions — deprecations, misconfigurations, and file checks, with diagnostics for each enabled agent, or for one agent with `fullsend lint <agent-name>`. See [Checking a trigger before you merge](../guides/user/cel-triggers-reference.md#checking-a-trigger-before-you-merge) for a walkthrough. |
| `fullsend scan` | Run security scanners on agent input/output |
| [`fullsend self-update`](self-update.md) | Update the local `fullsend` binary to the latest release, or to `--version`, after verifying the release's Sigstore signature and checksum. |
| `fullsend eval-measure` | Score wild-run traces into `eval-measurements.jsonl`. See [Eval measurements](../guides/infrastructure/eval-measurements.md). |
| `fullsend prepare-artifacts` | Build, in `--artifact-dir`, the filtered copy of a run's `--output-dir` that CI uploads as the run artifact. The level (`all`, `metadata` or `none`) comes from `config.yaml`'s [`artifacts`](../reference/config-reference.md#artifacts) setting and the run's source; a run whose source is unknown gets the strictest configured level. Prints the level on stdout and the rule it applied on stderr. If the level cannot be resolved, it leaves `--artifact-dir` empty and exits non-zero. `action.yml` and the GitLab agent job run it after `eval-measure`. See [Run artifacts and private data](../guides/user/run-artifacts-and-private-data.md). |
| `fullsend issues transition` | Transition an issue: exactly one of `--state closed`, `--state started` (Jira), `--transition NAME` (Jira), or `--status NAME` (Jira). Jira `--state` selects by status category and prints a skip listing the candidates and exits with code 11 when no single transition fits. Accepts `--resolution ID_OR_NAME` (Jira) and `--comment TEXT`, plus the existing `--tracker`, `--project`, `--number`, `--fullsend-dir`, and `--token` flags. See [Issue transitions](../guides/user/issues-commands.md#fullsend-issues-transition) for permissions, ambiguity handling, and partial failures. |

## Global flags

All commands that interact with GitHub resolve authentication via `GH_TOKEN`, `GITHUB_TOKEN`, or `gh auth token` (in that order). Explicit token flags such as `--token` and `--forge-token` override the chain. For GitLab, set `GITLAB_TOKEN` or pass `--gitlab-token` to `repos` subcommands. The CLI runs preflight checks and tells you exactly which OAuth scopes are missing before making any changes.

For built-in agent lookup during Jira polling, the shipped GitHub workflow
passes its read-only job token as `GH_TOKEN`. On GitLab, configure a masked,
protected `GITHUB_TOKEN` CI/CD variable. Without a GitHub token, the lookup
shares the anonymous API rate limit with other jobs using the same public IP
address. See [GitLab Jira polling requirements](../guides/user/jira-integration.md#requirements).

For the complete command tree with implementation details, see [CLI internals](../guides/dev/cli-internals.md).
