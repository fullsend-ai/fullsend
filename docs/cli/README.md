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
| [`fullsend jira`](jira.md) | Configure Jira projects for the Jira gateway — add, show, and remove repositories' grants in the `fullsend.grants` project property, and manage the gateway service account's Developers role membership |
| [`fullsend mint`](mint.md) | Deploy and manage the OIDC token mint service |
| [`fullsend repos`](repos.md) | Manage per-repo installations at scale via declarative manifest |

## Additional commands

| Command | Description |
|---------|-------------|
| [`fullsend run`](run.md) | Execute an agent locally in a sandbox. See [running agents locally](../guides/user/running-agents-locally.md). |
| `fullsend review-dedup` | Decide whether an unchanged synchronize event can skip review, publish the skip note, or supersede an earlier skip note. |
| [`fullsend prepare`](prepare.md) | Resolve an agent's sandbox image as `fullsend run` does, pre-pull a private image with the CI job's registry credential (`ghcr.io` on GitHub Actions, `CI_REGISTRY` on GitLab CI) as `run` does, or any other image without one, and create and delete a restrictive preflight sandbox, which makes the gateway pull the image. Run it once before many parallel runs. `--json` prints the resolved image, architecture, and result. |
| [`fullsend poll`](poll.md) | Discover forge events and dispatch agent pipelines — GitLab cron polling, Jira polling, and the GitLab webhook fast path. |
| [`fullsend dispatch`](dispatch.md) | Evaluate harness CEL triggers for one forge event and print the dispatch matrix, or decide routing for one built-in agent with `--route`. |
| [`fullsend journal`](journal.md) | Explicit protected-host recovery journal operations; no automatic agent dispatch or external-effect replay. |
| `fullsend bot-role` | Resolve the registered Fullsend role ([ADR 0107](../ADRs/0107-bot-identity-resolution-for-dispatch-authorization.md)) of the actor that produced a comment on the entity the run handles (`--entity <entity.id> --comment <action id>`) — a harness pre-/post-script helper: `fullsend run` starts the loopback bot-role helper and hands the scripts `FULLSEND_BOT_ROLE_URL`/`FULLSEND_BOT_ROLE_TOKEN` and the entity's canonical ID as `FULLSEND_ENTITY_ID`, so scripts learn a comment's bot role without touching the OIDC token. The answer is for the comment's current-revision actor (the last editor of an edited comment). Prints the registered role or `no_match` and exits 0; a lookup that cannot be completed, a comment on another entity, or a run with no trusted lookup (GitLab and Jira today, and any run with no mint URL, no Actions OIDC environment, or no resolvable GitHub entity) exits non-zero with empty stdout, so callers fail closed. See [Bring your own agent](../guides/user/bring-your-own-agent.md#resolving-a-comments-bot-role). |
| [`fullsend lock`](lock.md) | Pin remote dependencies to `lock.yaml`. |
| `fullsend lint` | Lint `config.yaml` and agent harness definitions — deprecations, misconfigurations, and file checks, with diagnostics for each enabled agent, or for one agent with `fullsend lint <agent-name>`. See [`fullsend lint`](lint.md), and [Checking a trigger before you merge](../guides/user/cel-triggers-reference.md#checking-a-trigger-before-you-merge) for a walkthrough. |
| `fullsend scan` | Run security scanners on agent input/output |
| [`fullsend self-update`](self-update.md) | Update the local `fullsend` binary to the latest release, or to `--version`, after verifying the release's Sigstore signature and checksum. |
| `fullsend eval-measure` | Score wild-run traces into `eval-measurements.jsonl`. See [Eval measurements](../guides/infrastructure/eval-measurements.md). |
| `fullsend prepare-artifacts` | Build, in `--artifact-dir`, the filtered copy of a run's `--output-dir` that CI uploads as the run artifact. The level (`all`, `metadata` or `none`) comes from `config.yaml`'s [`artifacts`](../reference/config-reference.md#artifacts) setting and the run's source; a run whose source is unknown gets the strictest configured level. Prints the level on stdout and the rule it applied on stderr. If the level cannot be resolved, it leaves `--artifact-dir` empty and exits non-zero. `action.yml` and the GitLab agent job run it after `eval-measure`. See [Run artifacts and private data](../guides/user/run-artifacts-and-private-data.md). |
| `fullsend issues create` | Create an issue on GitHub, GitLab, or Jira and print its number, key, and URL as JSON. `--connection NAME` selects the connection whose `base_url` and `allowed_targets` apply (default: the connection named after `--tracker`). The destination must be the source repository or listed in that connection's `allowed_targets`. A destination refused by `allowed_targets`, or by a tracker 403, exits with code 12. See [`issues create`](../guides/user/issues-commands.md#fullsend-issues-create) for allowed destinations and exit codes. `--from-url` is not accepted: an originating URL never redirects where a new issue is filed. |
| `fullsend issues find-duplicates` | Look in one GitHub, GitLab, or Jira project for issues whose title exactly matches `--title` (white space collapsed, otherwise case- and punctuation-exact) and print the matches, their canonical URLs, and whether the search was complete as JSON. Callers never pass JQL or provider search syntax. Takes `--state` (`open`, `closed`, or `all`, default `all`), `--max-candidates` (default 1000), `--connection`, `--tracker`, `--project`, `--token`, and `--fullsend-dir`. Exits 0 when a match was found or a complete search found none, 15 when the search was incomplete and found no match (the JSON is still printed), and 1 when the search failed. Search indexes lag writes, so callers must also remember titles they created in the same run. See [`issues find-duplicates`](../guides/user/issues-commands.md#fullsend-issues-find-duplicates). |
| `fullsend issues move` | Move an issue between GitHub repositories, between GitLab repositories, or between Jira projects by close-and-recreate (`--source owner/repo#N --target owner/repo`, or `--source PROJECT-123 --target OTHER` on Jira). Native transfers are not implemented. The destination must be listed in the selected connection's `allowed_targets` (or be the source repository on GitHub/GitLab). A denied destination, or a tracker 403 while creating the destination, exits with code 12. Comments and labels are not copied. `--token` is rejected for Jira. See [`issues move`](../guides/user/issues-commands.md#fullsend-issues-move). |
| `fullsend issues transition` | Transition an issue: exactly one of `--state closed`, `--state started` (Jira), `--transition NAME` (Jira), or `--status NAME` (Jira). Jira `--state` selects by status category and prints a skip listing the candidates and exits with code 11 when no single transition fits. A Jira project outside `allowed_targets.projects` exits with code 12. Accepts `--resolution ID_OR_NAME` and `--if-issue-type NAME_OR_ID,...` (Jira), `--reason REASON` (GitHub close reason `completed`, `not-planned`, or `duplicate`, with `--state closed` only; rejected before any write otherwise), and `--comment TEXT`, plus the existing `--tracker`, `--project`, `--number`, `--fullsend-dir`, and `--token` flags. See [Issue transitions](../guides/user/issues-commands.md#fullsend-issues-transition) for permissions, ambiguity handling, and partial failures. `--from-url URL` can replace `--tracker`, `--project`, and `--number`; the URL must be on the configured instance (otherwise exit code 12), and a pull or merge request URL exits with code 14. See [`--from-url`](../guides/user/issues-commands.md#addressing-an-issue-by-url). |
| `fullsend issues list-components` | Print the components defined in a Jira project as a JSON array of `id`, `name`, and `description`. Takes `--tracker`, `--project`, `--token`, and `--fullsend-dir`. An issue's current components appear as `components` in the Jira output of `fullsend issues get`. Only Jira has components: `--tracker github` or `gitlab` sends no request and exits with code 14. A Jira HTTP 403 exits with code 12; other failures exit with code 1. See [`issues list-components`](../guides/user/issues-commands.md#fullsend-issues-list-components). |
| `fullsend issues add-component` / `fullsend issues remove-component` | Add a Jira project component to an issue or remove one from it, keeping the other components. Both are idempotent: adding a component the issue has, or removing one it lacks, sends no update. Adding a component the project does not define fails. Takes `--tracker`, `--project`, `--number`, `--component`, `--token`, and `--fullsend-dir`. The issue's project, and the project it currently lives in after a move, must be allowed by the Jira connection's `allowed_targets`; a denied project, or a Jira 403, exits with code 12. `--tracker github` or `gitlab` sends no request and exits with code 14. See [`issues add-component` and `remove-component`](../guides/user/issues-commands.md#fullsend-issues-add-component-and-remove-component). `--from-url URL` can replace `--tracker`, `--project`, and `--number`; the URL must be on the configured instance (otherwise exit code 12), and a pull or merge request URL exits with code 14. See [`--from-url`](../guides/user/issues-commands.md#addressing-an-issue-by-url). |
| `fullsend issues get-fields` / `fullsend issues set-fields` | Read or write several typed fields of an issue in one call (types `string`, `number`, or `date`; a single select is read and written as a string, and the type `string/select` requires a single-select field, even one named by ID). Each field is a repeated `--field`: `NAME` or `NAME:TYPE` for `get-fields`, `NAME:TYPE=VALUE` for `set-fields`. Prints a JSON object whose `fields` array has, per field, `name`, `type`, `hidden`, `storage`, `field_id`, `value`, `valid`, and, for `set-fields`, `changed`. The CLI resolves the field IDs, the tracker's encoding, the connection, and the credentials. A visible field is a Jira native or custom field matched by display name or ID (the native field wins; among same-named custom fields, an explicit `NAME:TYPE` selects the one that holds that type, and `string/select` the one single select), or, on GitHub, a field of the GitHub Project named by `--github-project OWNER/NUMBER` (on the issue's item in it) or, without it, a native issue field of the repository, matched by name or node ID, or, on GitLab, a work item custom field matched by name or global ID. `--hidden` stores every field of the call in the Jira issue entity property `fullsend.field.<name>`, or on GitHub or GitLab in a JSON block inside an HTML comment (`<!-- fullsend:fields {...} -->`) in the issue body or description; a call is all visible or all hidden. `set-fields` validates everything first and writes only the named fields, and repeating it sends no update. Takes `--tracker`, `--project` (GitHub `owner/repo`), `--number`, `--field`, `--hidden`, `--github-project`, `--token`, and `--fullsend-dir`. `set-fields` needs the project or repository, and the one the issue lives in now, in `allowed_targets` (and, on GitHub, the `--github-project` owner must own the repository or be in `allowed_targets.orgs`); a denied target, a tracker 403, or a GitLab permission refusal exits with code 12. A field an administrator must define exits with code 15. A validation error (malformed `--field` or value, disallowed value, wrong type, a field that is not a single select under `string/select`, ambiguous or repeated name) exits with code 16. Jira, GitHub, and GitLab are implemented (GitLab `--project` is the full project path and is required); a GitLab issue without custom fields exits with code 14. Requires the first release after v0.59.0. See [`issues get-fields` and `set-fields`](../guides/user/issues-commands.md#fullsend-issues-get-fields-and-set-fields). `--from-url URL` can replace `--tracker`, `--project`, and `--number`; the URL must be on the configured instance (otherwise exit code 12), and a pull or merge request URL exits with code 14. See [`--from-url`](../guides/user/issues-commands.md#addressing-an-issue-by-url). |
| `fullsend issues add-label` / `fullsend issues remove-label` | Add a label to an issue or remove one from it, keeping the other labels, on GitHub, GitLab, or Jira. Both are idempotent: adding a label the issue has, or removing one it lacks, sends no update. Takes `--tracker`, `--project`, `--number`, `--label`, `--connection`, `--token`, and `--fullsend-dir`. `add-label` also takes `--only-if-exists` (add only a label the tracker already knows; otherwise leave the issue unchanged and exit with code 13) and `--color` / `--description` (metadata for a GitHub or GitLab label definition it creates; an existing label is not changed). The issue's project must be allowed by the connection's `allowed_targets` (the location the issue currently lives in too, after a Jira project move or a GitHub/GitLab rename or transfer); a denied project, or a tracker 403, exits with code 12. See [`issues add-label` and `remove-label`](../guides/user/issues-commands.md#fullsend-issues-add-label-and-remove-label) for label matching rules and exit codes. `--from-url URL` can replace `--tracker`, `--project`, and `--number`; the URL must be on the configured instance (otherwise exit code 12), and a pull or merge request URL exits with code 14. See [`--from-url`](../guides/user/issues-commands.md#addressing-an-issue-by-url). |

For the managed fix workflow, `fullsend resolve-fix-jira-origin` reads the
live PR/MR and returns its validated Jira origin as JSON before Jira secrets
are forwarded. See [Jira origin in fix runs](run.md#jira-origin-in-fix-runs)
for flags, statuses, and configuration requirements.

Managed CI also passes a fresh host-only `run --artifact-policy-file` to
`prepare-artifacts --run-policy-file`. This preserves the actual run's
Jira restrictions when preparing artifacts. A missing, empty, or invalid
policy file leaves the artifact directory empty and exits non-zero.

### Direct Jira polling

See [Direct Jira polling in the `fullsend poll` reference](poll.md#direct-jira-polling)
for signed dispatches, record size limits and expiration.

## Global flags

All commands that interact with GitHub resolve authentication via `GH_TOKEN`, `GITHUB_TOKEN`, or `gh auth token` (in that order). Explicit token flags such as `--token` and `--forge-token` override the chain. For GitLab, set `GITLAB_TOKEN` or pass `--gitlab-token` to `repos` subcommands. The CLI runs preflight checks and tells you exactly which OAuth scopes are missing before making any changes.

For built-in agent lookup during Jira polling, the shipped GitHub workflow
passes its read-only job token as `GH_TOKEN`. On GitLab, configure a masked,
protected `GITHUB_TOKEN` CI/CD variable. Without a GitHub token, the lookup
tries git's smart-HTTP protocol first, which is not subject to the anonymous
API rate limit shared with other jobs using the same public IP address; the
REST API is only the fallback. A token is still recommended. See [GitLab Jira polling requirements](../guides/user/jira-integration.md#requirements).

For the complete command tree with implementation details, see [CLI internals](../guides/dev/cli-internals.md).

The run-policy handoff uses `policy.json` in a mode-0700
`fullsend-artifact-policy.*` directory under `RUNNER_TEMP` (the OS temporary
directory locally). The file must have mode 0600; symlinks are rejected.
See [Run artifacts and private data](../guides/user/run-artifacts-and-private-data.md).
