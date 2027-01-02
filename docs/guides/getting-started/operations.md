# Operations

Day-2 administration for fullsend per-repo installations: configuration updates, workflow syncing, uninstall, and standalone commands for split-responsibility workflows.

## Prerequisites

- **fullsend CLI** installed (see [Getting Started](../getting-started/))

The remaining prerequisites are forge-specific:

**GitHub:**

- **GitHub access** — repository admin for the target repository
- **`gh` CLI** authenticated with the required OAuth scopes (see [OAuth scope reference](../infrastructure/advanced-setup.md#oauth-scope-reference))

**GitLab:** none of the GitHub-specific prerequisites above apply — GitLab
does not use `gh`. See [Configuring GitLab § Prerequisites](configuring-gitlab.md#prerequisites)
for the GitLab access token and permissions needed for the day-2 tasks
documented below.

## Updating configuration values

### GitHub

Update individual secrets or variables without re-running full setup:

```bash
fullsend github set "$OWNER/$REPO" FULLSEND_GCP_PROJECT_ID new-gcp-project
fullsend github set "$OWNER/$REPO" FULLSEND_GCP_REGION global
```

| Key | Storage Type | Description | Example value |
|-----|-------------|-------------|---------------|
| `FULLSEND_GCP_REGION` | Repo variable | GCP region for Agent Platform inference | `global` |
| `FULLSEND_OPENAI_AUDIENCE` | Repo variable | OpenAI WIF audience; use with the two identifiers below | `openai` |
| `FULLSEND_OPENAI_IDENTITY_PROVIDER_ID` | Repo variable | OpenAI WIF identity-provider ID | `idp-example` |
| `FULLSEND_OPENAI_SERVICE_ACCOUNT_ID` | Repo variable | OpenAI WIF service-account ID | `sa-example` |
| `FULLSEND_REVIEW_CLIENT_ID` | Repo variable | OAuth client ID of the review agent's GitHub App (best-effort, auto-set by installer) | `Iv23li1nIorNLIQy6NWK` |
| `FULLSEND_TRACE_SIGNING_KEY_ID` | Repo variable | Key ID of the last seed `repos install` confirmed writing to `FULLSEND_TRACE_SIGNING_KEY`: 16 lowercase hex characters. `repos install` deletes it before it writes a new key and sets it once the write succeeds. Not secret; do not set it by hand. `repos uninstall` deletes it | `0123456789abcdef` |
| `FULLSEND_GCP_PROJECT_ID` | Repo or org secret | GCP project ID where Agent Platform is enabled | `my-gcp-project` |
| `FULLSEND_GCP_WIF_PROVIDER` | Repo or org secret | Full WIF provider resource name for OIDC authentication | `projects/123456789/locations/global/...` |
| `FULLSEND_OPENAI_API_KEY` | Repo or org secret | OpenAI API key for repos whose `inference.auth` is or includes `openai-api-key`, written by `repos install --openai-api-key` (exported as `OPENAI_API_KEY`; unused when the WIF trio is set) | `sk-...` |
| `FULLSEND_INFERENCE_GATEWAY_API_KEY` | Repo or org secret | Inference gateway API key for repos whose `inference.gateway.auth` is `api-key`; set by the repository admin (`fullsend github set`), not by setup. `repos install` checks that it exists (as a repository secret, or an organization secret shared with the repository) before any write and `repos status` reports drift when it is missing. A long-lived secret: prefer `auth: oidc` | — |
| `FULLSEND_JIRA_TOKEN` | Repo secret | Jira API token for polling and Jira-originated agent status updates when effective Jira discovery is enabled (`tracker.jira.poll.enabled` is `true`, or a Jira entity source has `discovery` enabled), and forwarded to the retro stage so it can file proposals when the repo opts in with `FULLSEND_TRACKER=jira`; written by `repos install --jira-token` (required on the first install unless client credentials are supplied; an omitted flag keeps the existing secret; `repos uninstall` deletes it) | (Jira API token) |
| `FULLSEND_JIRA_EMAIL` | Repo secret | Optional Jira account email for the same poller, agent status, and retro filing calls, written by `repos install --jira-email`; an omitted flag keeps the existing secret; `repos uninstall` deletes it | `poller@example.com` |
| `FULLSEND_JIRA_CLIENT_ID` / `FULLSEND_JIRA_CLIENT_SECRET` | Repo secret | A service account's OAuth 2.0 credential, used instead of `FULLSEND_JIRA_TOKEN` (never both). GitHub poll, Jira-originated dispatch, and retro workflows forward them to the Jira client; `repos install` writes them on GitHub and GitLab. `repos uninstall` deletes them | (OAuth client credentials) |
| `FULLSEND_JIRA_WRITE_GROUPS` / `FULLSEND_JIRA_WRITE_ACCOUNTS` / `FULLSEND_JIRA_TRIAGE_GROUPS` / `FULLSEND_JIRA_TRIAGE_ACCOUNTS` | Repo secret (optional) | Comma-separated Jira group IDs or account IDs that the `jira` authorization entry reads with `groups_from` or `accounts_from`, so the lists stay out of the repository. The managed poll workflow passes the ones the entry names to the poll job only. Set with `gh secret set`; `repos install` and `repos uninstall` never write or delete them. See [Keeping the lists out of the repository](../user/jira-integration.md#keeping-the-lists-out-of-the-repository) | `<group-id-1>,<group-id-2>` |
| `FULLSEND_DISPATCH_SECRET` | Repo secret | Key that signs and checks the dispatch records the managed Jira poll workflow sends as `workflow_dispatch` events ([Scheduled workflow](../user/jira-integration.md#scheduled-workflow)). For that workflow, `repos install` writes it (32 random bytes as hex) when the repository has none, and never replaces an existing key. The workflow passes it to its poll and check jobs only. `repos uninstall` deletes it when install recorded its creation and the timestamps still match | (generated) |
| `FULLSEND_TRACE_SIGNING_KEY` | Repo secret | Trace-context signing key ([ADR 0154](../../ADRs/0154-correlate-work-item-and-behaviour-scenario-traces.md)): standard base64 of a 32-byte Ed25519 seed, generated by `repos install`, which records its public key in `repos.yaml` as `config.trace_context`. [Trace signing keys](../../cli/repos.md#trace-signing-keys) lists when install writes it. Nothing reads it yet. `fullsend run` keeps it from harnesses. `repos uninstall` deletes it | (generated) |
| `FULLSEND_GITHUB_RUNNER_SECRETS` | Repo or org secret (optional) | JSON object of name → value for host-side scripts, read through each harness's `env.runner`. Set with `gh secret set`, not `fullsend github set`; see [Pass secrets to host-side scripts](../user/bring-your-own-agent.md#pass-secrets-to-host-side-scripts-github) | `{"JIRA_API_TOKEN":"..."}` |

> **Planned:** delivery of `FULLSEND_TRACE_SIGNING_KEY` to runs
> ([#9060](https://github.com/fullsend-ai/fullsend/issues/9060)).

Gateway-only repositories (a complete `inference.gateway` block and no `inference.auth`) need no provider secrets or GCP credentials; in the `api-key` mode they need only `FULLSEND_INFERENCE_GATEWAY_API_KEY`.

Repositories selecting `inference.auth: openai-wif` need no inference secrets unless
Vertex sub-agents require GCP credentials. See [OpenAI Workload Identity](../infrastructure/openai-workload-identity.md)
for identifier sources and precedence. These three WIF variables are user-owned;
edit them in GitHub's repository Actions variables settings rather than using `fullsend github set`.

`FULLSEND_APP_SET` (GitHub App set prefix; apps named `{app-set}-{role}`,
defaulting to `fullsend-ai`) is not one of the keys `fullsend github set`
accepts. It is set by `fullsend github setup --app-set` or, for manifest-managed
repositories, from `app_set` in `repos.yaml`, and reruns preserve a custom value
and repair drift or absence. To change it after the fact, run
`fullsend repos set github.app_set <prefix>` (or set it on the repository entry)
and then `fullsend repos install`, or use `fullsend github setup --app-set`.

### GitLab

For initial GitLab setup, see [Configuring GitLab](configuring-gitlab.md). Secrets are checked for presence only: converge cannot read secret values back to compare them, so it never reports drift in `FULLSEND_GCP_PROJECT_ID` or `FULLSEND_GCP_WIF_PROVIDER`. Instead, whenever a project is supplied, by `--vertex-project` or by an `inference.project` declared in the managed configuration, every install rewrites both secrets from the supplied values. To change the project or WIF provider, update the declared `inference.project` / `inference.wif_provider` in `repos.yaml` (or pass the new value with `--vertex-project` / `--vertex-wif-provider` when nothing is declared) and run `fullsend repos install`. When neither supplies a project, existing secrets are reused unchanged.

`FULLSEND_GCP_REGION` is a plain variable. To change the region through
converge, declare it in `repos.yaml`, for example
`fullsend repos set 'gitlab.repos["<group/project>"].config.inference.region' us-east5`,
then run `fullsend repos install`. A declared region is managed: install
repairs a value that differs and `repos status` reports the drift. Without
a declared region, install keeps the existing variable as it is (so a
region edited by hand in Settings → CI/CD → Variables stays) and writes
`global` only where the variable is missing and Vertex credentials are
being written. See
[Effective infrastructure values](../../cli/repos.md#effective-infrastructure-values).

| Key | Storage Type | Description | Example value |
|-----|-------------|-------------|---------------|
| `FULLSEND_FORGE_TOKEN` | CI/CD secret | Legacy shared token from a repository installed before the role-only rollout; no runtime path uses it, and no automated path removes it — clean it up manually | (masked) |
| `FULLSEND_GCP_REGION` | CI/CD variable | GCP region for Agent Platform inference | `us-central1` |
| `FULLSEND_GCP_PROJECT_ID` | CI/CD secret | GCP project ID for inference | `my-gcp-project` |
| `FULLSEND_GCP_WIF_PROVIDER` | CI/CD secret | WIF provider resource name for inference | `projects/123456789/locations/global/...` |
| `FULLSEND_GCP_SERVICE_ACCOUNT` | CI/CD variable | Service account the agent job impersonates with an [existing WIF provider](configuring-gitlab.md#using-an-existing-wif-provider), from `inference.service_account`. Written by `repos install` when declared and deleted by it when not | `fullsend-agent@my-gcp-project.iam.gserviceaccount.com` |
| `FULLSEND_DISPATCH_SECRET` | CI/CD secret | HMAC secret for dispatch variables and poll-state documents; auto-provisioned by `repos install` | (generated) |
| `FULLSEND_TRIGGER_TOKEN` | CI/CD secret | GitLab pipeline trigger token for the webhook fast-path dispatcher. Masked and protected; never logged. Provisioned when the fast-path is enabled, and deleted once the webhook uses the trigger-only account's `FULLSEND_GITLAB_TRIGGER_ACCOUNT_TOKEN`. | (masked) |
| `FULLSEND_WEBHOOK_SECRET` | CI/CD secret | GitLab project-webhook secret (`X-Gitlab-Token`) for the webhook fast-path. Masked and protected; never logged. Provisioned when the fast-path is enabled. | (masked) |
| `FULLSEND_GITLAB_ROLE_REGISTRY` | CI/CD variable (protected, unmasked) | Administrator role registry (JSON references and policy, not secret values); empty means built-in roles only. Written by `repos install --gitlab-role-registry`. | `{"roles":[]}` |
| `FULLSEND_GITLAB_ROLE_ROTATION` | CI/CD variable (protected, unmasked) | Per-role rotation state (lock, token IDs, expiry dates, phase). Never stores token values. Written by `repos install` during rotation. | `{"version":2,"roles":{}}` |
| `FULLSEND_GITLAB_BOT_USER_IDS` | CI/CD variable (protected, unmasked) | Comma-separated numeric user IDs of the managed Poller and Analyst accounts. The webhook dispatcher job reads it to end early, before the CLI install, for a new comment those accounts wrote (unless it carries the changes-requested marker). A drop-only hint: missing, empty or malformed means no early exit. Written on every `repos install`, deleted on uninstall. | `11,12` |
| `FULLSEND_GITLAB_POLLER_GENERATIONS` | CI/CD variable (protected, unmasked) | Poller identity-generation state (account IDs and handoff phase; never token values). Written by `repos install` when it creates or rotates the webhook trigger through a fresh Poller generation, and when it retires the superseded generation (clearing `retiring_user_id` after the account is deleted). An absent variable is an empty state; a present but blank one fails closed because recorded state may have been lost. After the manual cleanup a quarantine message describes, an administrator removes only the `pending` generation and keeps `version`, `current_user_id`, `retiring_user_id` and `abandoned_user_ids`. | `{"version":1}` |
| `FULLSEND_GITLAB_TRIGGER_ACCOUNT` | CI/CD variable (protected, unmasked) | Ledger for the trigger-only GitLab service account (lifecycle phase, nonce, branch, and resource IDs; never token values or private keys). Written by `repos install` and removed by `repos uninstall` only after every resource it records is gone. Do not edit or blank it by hand: a blank or malformed ledger fails closed. | `{"version":1}` |
| `FULLSEND_GITLAB_TRIGGER_ACCOUNT_TOKEN` | CI/CD secret (protected, masked) | Pipeline trigger token owned by the trigger-only service account. Written by `repos install` only after GitLab confirms the variable is masked and protected; scheduled polling uses the account's job token, not this variable. While the dispatch activation is recorded, the managed webhook embeds it (#8509). The poller, dispatcher, and agent scripts unset it before running, and the harness cannot expand it. Failed project-wide trigger safety checks remove the variable and revoke its owned trigger; install does not republish it until the checks pass. Also removed by `repos uninstall`. | (masked) |
| `FULLSEND_GITLAB_DISPATCH_ACTIVATION` | CI/CD variable (protected, unmasked) | Activation record for the trigger-account dispatch route (the ledger generation it was recorded for; no secrets). Written by `repos install` only after the activation gate passes and deleted first by every install, repair, rotation, containment pass and uninstall. Do not edit it by hand: a record that no longer matches the ledger is ignored. | — |
| `FULLSEND_GITLAB_POLLER_TOKEN` / `FULLSEND_GITLAB_ANALYST_TOKEN` / `FULLSEND_GITLAB_CODER_TOKEN` | CI/CD secret | Built-in role PATs provisioned by `repos install`; the selected role secret is required for every runtime job | (masked) |
| `FULLSEND_OPENAI_API_KEY` | CI/CD variable (masked) | OpenAI API key for projects whose `inference.auth` is or includes `openai-api-key`, written by `repos install --openai-api-key`. The job maps it to `OPENAI_API_KEY`; an unprefixed `OPENAI_API_KEY` CI/CD variable is no longer used (see [upgrade steps](../../cli/repos.md#gitlab-fullsend_openai_api_key-replaces-openai_api_key-breaking)) | `sk-...` |
| `FULLSEND_INFERENCE_GATEWAY_API_KEY` | CI/CD variable (masked) | Inference gateway API key for projects whose `inference.gateway.auth` is `api-key`; the job passes it to the runner under its own name. Set by the project admin, not by setup. `repos install` checks that it exists and is a masked, protected, non-file-type variable before any write, and `repos status` reports drift otherwise | — |
| `FULLSEND_JIRA_TOKEN` | CI/CD secret (protected, masked) | Jira API token for polling and Jira-originated agent status updates for projects whose effective Jira discovery is enabled (`tracker.jira.poll.enabled` is `true`, or a Jira entity source has `discovery` enabled), written by `repos install --jira-token` (required on the first install unless client credentials are supplied; an omitted flag keeps the existing variable). The dispatcher job, and the poll job in slash and event mode, clear it; only the Jira poll job started by the `fullsend jira poll` schedule keeps it. `repos uninstall` deletes it | (masked) |
| `FULLSEND_JIRA_EMAIL` | CI/CD secret (protected, masked) | Optional Jira account email for those poller and agent status calls, written by `repos install --jira-email`; an omitted flag keeps the existing variable. The dispatcher job, and the poll job in slash and event mode, clear it; only the Jira poll job started by the `fullsend jira poll` schedule keeps it. `repos uninstall` deletes it | (masked) |
| `FULLSEND_JIRA_CLIENT_ID` / `FULLSEND_JIRA_CLIENT_SECRET` | CI/CD secret (protected; the secret is masked) | A service account's OAuth 2.0 credential, used instead of `FULLSEND_JIRA_TOKEN` and `FULLSEND_JIRA_EMAIL`, written by `repos install --jira-client-id --jira-client-secret`. Supplying them removes an existing token and email, and supplying `--jira-token` removes them. Cleared like the token outside the Jira poll job. `repos uninstall` deletes them | (masked) |
| `FULLSEND_TRACE_SIGNING_KEY` | CI/CD secret | Reserved for the trace-context signing key ([ADR 0154](../../ADRs/0154-correlate-work-item-and-behaviour-scenario-traces.md)). Fullsend does not provision it yet. The poll, dispatcher, and agent jobs unset it on the first line of their `before_script`. `fullsend run` keeps it from harnesses. `repos uninstall` deletes it | — |

`repos install` provisions and rotates the registered role credentials directly. There is no migration gate and no shared-token runtime path. Neither install nor uninstall removes a leftover `FULLSEND_FORGE_TOKEN` from a repository installed before the role-only rollout — clean that up manually.

### Per-repo configuration in `repos.yaml`

For repositories managed through `repos.yaml` (every GitLab install, and GitHub fleets), `.fullsend/config.yaml` is managed: change per-repo config values — including `runtime` and `allowed_remote_resources` — in `defaults.config`, `github.config`, `gitlab.config`, or the repository entry's `config`, then run `fullsend repos install`. `repos install` has no configuration flags (no `--runtime`, `--allowed-remote-resources`, `--roles`, `--vertex-region`, or the other removed flags listed in [`fullsend repos`](../../cli/repos.md#removed-configuration-flags-breaking)); edit the manifest by hand or with `fullsend repos set` (for example `fullsend repos set defaults.config.runtime claude`). The former sibling keys (`defaults.runtime`, `defaults.allowed_remote_resources`, and their repository-entry equivalents) are rejected with the replacement path. See [Repo Management — Managed configuration](repo-management.md#managed-configuration).

## Syncing workflow templates

To upgrade the fullsend CLI, download the latest release from
[GitHub Releases](https://github.com/fullsend-ai/fullsend/releases), or run
[`fullsend self-update`](../../cli/self-update.md) on v0.55.0 or later.

Before you upgrade, read [Upgrading fullsend](upgrading.md). It lists what
each release changes that can need action, and how to check and roll back
an upgrade.

### Upgrading a single repository

Use this route for a repository set up with `fullsend github setup` and not declared in a `repos.yaml` manifest. `fullsend repos install` needs a manifest; manifest repositories follow [Upgrading manifest-managed repositories](#upgrading-manifest-managed-repositories) below.

`github setup` updates the main GitHub scaffold, but it does not update an existing `.github/workflows/fullsend-poll-jira.yml`. A successful run does not show that the Jira polling workflow was upgraded. For a coordinated upgrade of managed Jira polling and agent workflows, use [Upgrading manifest-managed repositories](#upgrading-manifest-managed-repositories): a manifest can declare a single repository, and a repository that a manifest already manages keeps using that route. To move a standalone installation onto a manifest, follow [Migrating to manifest-driven `repos install`](migrating-from-github-setup.md). `repos install` does not adopt or overwrite a Jira workflow that you own or customized: it changes the file only when it carries the `# fullsend-component: jira-poll` marker, and it reports and skips a file without one.

**You need:** admin access to the repository, and GitHub CLI authentication (`gh auth login`, or `GH_TOKEN` set) with the `repo` and `workflow` scopes.

1. Upgrade the CLI:

   ```bash
   fullsend self-update        # or download the release
   ```

2. Preview the re-run. It changes nothing:

   ```bash
   fullsend github setup "$OWNER/$REPO" --dry-run
   ```

   Check the repository variables it lists. Variables and secrets are written as soon as step 3 runs, before you merge anything. A `FULLSEND_MINT_URL` or `FULLSEND_GCP_REGION` that you set only as a repository variable goes back to the configuration value or the default; put it in `.fullsend/config.yaml` first. If the install is vendored (the repository has `.fullsend/bin/`), add `--vendor` in step 3; without it the vendored assets are deleted from the default branch right away.

3. Re-run setup with no flags (add `--vendor` for a vendored install):

   ```bash
   fullsend github setup "$OWNER/$REPO"
   ```

4. Review and merge the setup PR it prints. The default branch keeps the old shim until you merge.

   If the repository polls Jira, this PR does not change `.github/workflows/fullsend-poll-jira.yml`; see the note above this list.

**What success looks like.** Output from upgrading a v0.56.1 install (shortened, repository name replaced):

```
→ Setting up per-repo fullsend for owner/repo

    Keeping existing .fullsend/config.yaml unchanged (pass --runtime, --agents, --mint-url or --inference-* to change a key)
  • Checking token permissions
  ✓ Token permissions verified

  • Creating scaffold PR for owner/repo (target: main)
  ✓ Created PR #2: https://github.com/owner/repo/pull/2
    Merge the PR to apply these changes
  • Configuring repository variables
  ✓ Set 5 repository variables
  • Configuring repository secrets
  ✓ Set 2 repository secrets

  ✓ Per-repo setup complete for owner/repo
```

The PR has one commit. It moves the shim trigger and the workflow pins, and leaves `.fullsend/config.yaml` alone:

```diff
-  pull_request_target:
+  pull_request:
-    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@27c1d6ce1d384fa8b85b6789653fb3505d93c9d3  # v0.56.1
+    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@f24e7d3bb03c44371e58653f0fd051ed9c445b0f  # v0.57.0
```

Add other flags only if the install used `--config` or `--fullsend-ref`, or to change a configuration key; see [Re-running per-repo setup](../../cli/github.md#re-running-per-repo-setup).

### Upgrading manifest-managed repositories

For manifest-managed installations (including GitLab repos), use `repos install` to converge all repos (including workflow ref upgrades):

```bash
fullsend repos install -f repos.yaml
```

This is idempotent — it provisions new repos, repairs missing or drifted
components (workflow, thin callers, variables, secrets, pipeline schedules,
GitLab poller protected-ref pipeline access — a disabled GitLab schedule is
reported as drift and reactivated only when `--reactivate-schedules` is
passed; the GitLab webhook fast path — a trigger token, webhook secret, and
project webhook, provisioned only once the dispatcher template defines a
runnable dispatcher job that admits trigger pipelines and its scripts are on
the default branch, the default branch is protected, no other
protected-branch rule may admit the trigger token's owner (the trigger token
is project-wide, so other protected refs are not isolated), no other root
job or include is admitted to trigger pipelines (user-owned jobs are never
rewritten: add rules that reject `$CI_PIPELINE_SOURCE == "trigger"` to them),
and `no_one_allowed` is verified — if default-branch protection disappears,
or any of the last three stops holding or cannot be verified, converge
revokes the fullsend-managed trigger tokens and deletes the fullsend-owned
webhook instead of leaving the credential live, with credential-variable
protection drift and pending superseded-token revocations repaired and
hooks fullsend does not own left untouched; GitLab pipeline-variable
override-role inspection — typed pipeline-input dispatch activation fails
closed unless the project already has
`ci_pipeline_variables_minimum_override_role=no_one_allowed`; runnable typed
templates are never delivered before that setting is verified, even with
`FULLSEND_GITLAB_PIPELINE_VAR_RESTRICTION=enforced`; a legacy variable-based
wrapper (for example, from a `fullsend_ref` pinned before v0.46.0) is
refused, and a leftover `FULLSEND_POLL_MODE` schedule variable must be removed
manually — see
[GitLab Role-Credential Contract](../../contributing/gitlab-role-credentials.md#how-a-job-selects-its-credential)),
repairs scaffold content drift (including structural rewrites of
`.gitlab/ci/fullsend-pipeline.yml` at an unchanged template ref), refreshes a
declared configuration preset (`.fullsend/config.base.yaml`, after checking
the replacement does not implicitly relax the effective configuration; with no
preset an existing base file stops that repo before any write), rewrites a
drifted managed `.fullsend/config.yaml`, removes the fullsend-owned assets an
earlier vendored install left behind once a GitHub repo resolves
`vendor: false` (reported as `vendored-assets` drift; see
[Turning vendoring off](../../cli/repos.md#turning-vendoring-off)), and
upgrades workflow refs. Variables with manifest-specified values (e.g. mint
URL, GCP region, review app client ID) are checked for value drift; secrets
and runtime-mutated variables are checked for presence only. Converge also
backfills a missing `CI_DEBUG_TRACE` deny-before-admit workflow rule into the
root `.gitlab-ci.yml` `workflow:rules` for repos where fullsend owns the
`workflow:` block (fresh installs, identified by the fullsend-generated
`workflow.name`); repos enrolled by merging fullsend rules into a pre-existing
`workflow:` block have no such ownership marker, so converge leaves them
untouched — add that deny rule to those repos manually. Every repository's
`.fullsend/config.yaml` is managed; an existing one without the ownership
marker needs adoption and is left untouched (install skips that repository
before any write, reports it as failed and exits non-zero, and converges the
others).

## Opt in to a recovery journal

A recovery journal is a protected, conditionally updated record of operations
that lets a workflow resume after interruption.

### Prerequisites

Provision a private control repository with a protected journal branch, a
trusted `FULLSEND_JOURNAL_PROFILE` with `experimental_gitlab` set to `true`,
and a separately registered GitLab role with its own `write_repository`
credential and a GitLab user distinct from the other registered roles. The
journal refuses a repository whose GitLab visibility is internal or public. It
also rejects matching token values or user identities for other role
credentials present on the host, and stops if their users cannot be verified.
Restrict every matching branch rule's push and merge grants to the
journal writer's user ID (or no access), and grant unprotect permission only
to that user. Role-level, group and deploy-key grants are refused. A
Maintainer or Owner of the control repository, direct or inherited, and any
custom role that manages protected branches can still add a more permissive
rule for the same branch. Give those roles only to people and tokens you trust
with the journal. Limit use to
a controlled trial and serialize all mutations with a shared lock per journal. Follow the
[journal command reference](../../cli/journal.md#protected-host-profile) to
configure these prerequisites.

### Initialize and inspect

1. Initialize a new journal:

   ```sh
   fullsend journal initialize
   ```

   Initialize only a new journal; never recreate or reset missing state to
   release budgets or unresolved effects.

2. Read an admitted operation:

   ```sh
   fullsend journal read --id OPERATION_ID
   ```

Workflow integration is explicit. The command neither adds a schedule nor
changes normal poll/webhook dispatch. Keep writer credentials outside assessment
runs, including their pre/post scripts. Trusted adapters remain responsible for
fresh authorization, source binding, evidence retention and reconciliation.
[ADR 0165](../../ADRs/0165-recover-work-through-repository-owned-operation-journals.md)
defines that boundary.

## Uninstalling

### Per-repo teardown

To remove fullsend from a single repository:

**GitHub repos:**

1. Delete `.github/workflows/fullsend.yaml`, `.github/workflows/fullsend-fork-pr.yaml`, `.github/workflows/prioritize.yml`, and repo-level secrets/variables
2. Run `fullsend inference deprovision "$OWNER/$REPO"` to remove WIF access
3. Remove the `FULLSEND_MINT_URL` repository variable (if set) — no separate unenrollment is needed for the hosted community mint

**GitLab repos:**

1. Run `fullsend repos uninstall "$PROJECT_PATH"` (the full `group/subgroup/project` path) to open a PR that removes fullsend entries from `.gitlab-ci.yml` and deletes `.gitlab/ci/fullsend-pipeline.yml`, `.gitlab/ci/fullsend-agent.yml`, `.gitlab/ci/fullsend-poll.yml`, `.gitlab/ci/fullsend-dispatcher.yml`, leftover `.gitlab/ci/fullsend-dispatch.yml` from installs predating #7707, `.gitlab/ci/scripts/trust-ci-server-ca.sh`, `.gitlab/ci/scripts/pin-ci-job-identity.sh`, `.gitlab/ci/scripts/select-gitlab-role-token.sh`, `.gitlab/ci/scripts/install-fullsend-cli.sh`, `.gitlab/ci/scripts/run-poll-job.sh`, `.gitlab/ci/scripts/run-dispatcher-job.sh`, `.gitlab/ci/scripts/run-agent-job.sh`, `.gitlab/ci/scripts/checkout-mr-source.sh`, and `.fullsend/config.yaml` (pass `--direct` to push those file changes to the default branch). Before the scaffold is removed, the fullsend-owned webhook fast-path project webhook is deleted and its managed Poller-owned pipeline trigger token is revoked (hooks fullsend does not own are left untouched; on the trigger-account route the account's trigger is revoked by the account-removal step below, and `FULLSEND_TRIGGER_TOKEN` was already deleted at install); if that fails, nothing else is removed and uninstall can be retried. After the webhook fast path is removed and before role cleanup, uninstall removes the trigger-only service account (its published token variable, trigger token, protected-branch push entry, deploy key, the managed polling schedules it owns, and the account), under the project lease; if that fails, or the Poller identity cannot be verified, nothing else is removed, `FULLSEND_GITLAB_TRIGGER_ACCOUNT` is kept as the cleanup record, and uninstall can be retried (see [Trigger-only service account recovery](configuring-gitlab.md#trigger-only-service-account)). Before any of that, uninstall verifies the `FULLSEND_GITLAB_ROLE_ROTATION` ownership state and stops before deleting anything if it is unreadable or malformed. That variable is removed last, after every other cleanup step succeeds; if it records administrator-supplied service accounts, it is kept as an exclusions-only document so a later install does not treat them as fullsend's. Variables, secrets (including `FULLSEND_TRIGGER_TOKEN` and `FULLSEND_WEBHOOK_SECRET`), and the `fullsend-poll-state-slash` / `fullsend-poll-state-events` branches are deleted immediately via the API, except `FULLSEND_GITLAB_POLLER_GENERATIONS`, which is deleted only after every Poller account it records was verified and deleted, once all other cleanup steps succeed. Uninstall keeps it when cleanup is incomplete or ambiguous (a failed account deletion, a recorded account that is administrator-owned, a pending account creation with no recorded account ID, or an unreadable document), so the quarantine and retirement obligations it records survive until an administrator has reconciled them (see the variable table above). If you prefer manual removal: delete `.gitlab/ci/fullsend-*.yml`, `.gitlab/ci/scripts/*.sh`, and `.fullsend/config.yaml`, then edit `.gitlab-ci.yml` to remove the fullsend pipeline include entry, the fullsend stages (`dispatch`, `poll`, `agent`), the fullsend workflow rules (the `CI_DEBUG_TRACE` deny-before-admit rule, `schedule`, `api`, `pipeline` (the protected-default-branch rule that admits agent pipelines started by a poll or dispatcher job's `CI_JOB_TOKEN`), `trigger`, and `merge_request_event` on installs from before native MR dispatch was removed), and the `auto_cancel` block if fullsend added it. Only delete `.gitlab-ci.yml` entirely if it contains no non-fullsend configuration. Also delete the two poll-state branches if they are still present.

> **Note:** During install, fullsend sets `workflow.auto_cancel.on_new_commit: none` when an existing, non-empty `.gitlab-ci.yml` already has a `workflow:` block and that key is missing; it does not overwrite an existing value. If that existing block has no `rules:` key, fullsend also adds a `CI_DEBUG_TRACE` deny-before-admit rule (`when: never`) followed by the protected-ref `schedule`/`api`/`trigger`/`pipeline` rules, which can stop ordinary push pipelines unless the block already has a matching rule; add a catch-all/push rule (or an explicit `when: always` rule) before installing, or remove the name-only block so fullsend can leave `workflow:` absent. If an existing, non-empty file has no `workflow:` block, fullsend leaves it absent so push-triggered pipelines are not disrupted. For a missing or empty `.gitlab-ci.yml`, fullsend writes a fullsend-owned `workflow:` block with the `CI_DEBUG_TRACE` deny rule and protected-ref `schedule`/`api`/`trigger`/`pipeline` rules; later push jobs added to that file likewise need additional `workflow.rules` or an explicit `when: always` rule, or GitLab will skip them. Repos with `on_new_commit: interruptible` (or other non-`none` values) may experience agent pipeline cancellations because fullsend requires `on_new_commit: none` for reliable agent runs. If you see unexpected pipeline cancellations, set `on_new_commit: none` in your `.gitlab-ci.yml` workflow block.

2. Delete all CI/CD variables prefixed with `FULLSEND_` (including `FULLSEND_OPENAI_API_KEY`). `repos uninstall` already removes every fullsend-managed inference variable (`FULLSEND_GCP_PROJECT_ID`, `FULLSEND_GCP_WIF_PROVIDER`, `FULLSEND_GCP_REGION`, `FULLSEND_GCP_SERVICE_ACCOUNT`, and `FULLSEND_OPENAI_API_KEY`) whatever the project's `inference.auth` is, including leftovers from an earlier method, so this step only matters for manual teardown or variables it did not manage. If you still have a legacy unprefixed `OPENAI_API_KEY` from the old static-key route, delete it yourself too if you want it gone — fullsend never created it (it is a plain CI/CD variable, not `FULLSEND_`-prefixed) and does not delete it as part of uninstall
3. Confirm that this repo's role project access tokens — `fullsend-poller`, `fullsend-analyst`, `fullsend-coder`, and any `fullsend-role-*` tokens — were revoked. `repos uninstall` revokes them automatically when it can list project access tokens, and it also deletes the verified fullsend-managed project service accounts that issued them (administrator-supplied accounts and their tokens are left in place); if uninstall failed on token revocation, retry it, then delete any leftover project service accounts from Project information → Members (their personal access tokens do not appear under Settings → Access Tokens) and revoke any remaining project access tokens from Settings → Access Tokens. A 403 from the token-list API fails uninstall closed rather than being treated as "nothing to revoke" — GitLab returns the identical error for plan-tier feature gating, group-level PAT disablement, and insufficient token permissions, so silently continuing risks leaving tokens live after a reported-successful uninstall. Only a confirmed-gone project (404) is treated as an empty inventory. If the project access token API is genuinely and permanently unavailable for this project (for example, a plan tier that doesn't offer it), retrying will not converge — finish the teardown by revoking any remaining tokens by hand from Settings → Access Tokens and deleting any leftover project service accounts from Project information → Members, then run `fullsend repos uninstall "$PROJECT_PATH" --manifest-only` to drop the manifest entry once cleanup is confirmed. If this repo was installed before the role-only rollout and still has a `fullsend-bot` token, `repos uninstall` does **not** revoke it — revoke it by hand from Settings → Access Tokens
4. If you enrolled role credentials with personal PATs (`--gitlab-role-token` — see [Configuring GitLab § Free-tier role-token enrollment](configuring-gitlab.md#free-tier-role-token-enrollment) and [Role identities and GitLab Free](configuring-gitlab.md#role-identities-and-gitlab-free)), also revoke those PATs on the accounts that issued them. Deleting the CI/CD variables in step 2 does not revoke the underlying PATs.
5. Delete fullsend pipeline schedules (`fullsend slash poll` and `fullsend event poll`, plus `fullsend jira poll` when Jira polling was enabled). `repos uninstall` already removes the managed schedules (step 1), so this is only needed for manual teardown or after a failed uninstall
6. If you provisioned the shared `gitlab-oidc` WIF provider or a per-project `gl-<project-path>` provider (see [Configuring GitLab § Inference Setup](configuring-gitlab.md#inference-setup)), revoke this repo's trust — `fullsend inference deprovision` does **not** cover GitLab providers; it only removes GitHub-style per-repo providers. Deleting the `FULLSEND_GCP_WIF_PROVIDER` CI/CD variable in step 2 does not revoke the underlying GCP IAM trust. What to do next depends on which install recipe you used:
   * **Per-project provider from `fullsend inference provision --forge gitlab`**: remove this repo's `attribute.project_path` IAM binding with the `gcloud projects remove-iam-policy-binding` command in the next bullet. Then delete the repo's dedicated provider: `gcloud iam workload-identity-pools providers delete "gl-<project-path>" --location=global --workload-identity-pool=fullsend-inference --project="$GCP_PROJECT"`. No other repo uses that provider.
   * **Default single-repo, or [multiple specific projects](configuring-gitlab.md#authorizing-multiple-specific-projects-alternative)** (a per-repo `attribute.project_path` principalSet): remove this repo's IAM binding — `gcloud projects remove-iam-policy-binding "$GCP_PROJECT" --role="roles/aiplatform.user" --member="principalSet://iam.googleapis.com/projects/$PROJECT_NUMBER/locations/global/workloadIdentityPools/fullsend-inference/attribute.project_path/$PROJECT_PATH"`. This alone fully revokes `roles/aiplatform.user` for the repo. For hygiene, also drop this repo's clause from the shared `--attribute-condition` (`assertion.project_path == '...'`, and `assertion.project_id == '...'` if present) — or narrow/delete the condition and provider entirely if no other GitLab repo shares them — so a stale CI job elsewhere can't even request a token against the provider.
   * **[Group or group tree](configuring-gitlab.md#authorizing-a-group-or-group-tree-alternative)** (a shared `attribute.namespace_path` principalSet): there is no per-repo IAM member to remove. A single repo cannot be carved out of group-wide trust while sibling repos in the namespace still need it — removing the `attribute.namespace_path/$GROUP_PATH` principalSet or narrowing the `--attribute-condition` revokes Vertex AI access for every project in the namespace, not just the one being uninstalled. To retire trust for just this repo, first migrate the namespace to the [multiple specific projects recipe](configuring-gitlab.md#authorizing-multiple-specific-projects-alternative) (one principalSet per remaining repo), then remove this repo's binding as described above.
   * **Direct `principal://.../subject/<value>` IAM member** (not the documented principalSet path): remove the binding matching whichever value the provider's `google.subject` mapping currently uses — the GitLab numeric project ID if you've migrated to the mapping in [Configuring GitLab § Inference Setup](configuring-gitlab.md#inference-setup), or the OIDC `sub` claim if you haven't migrated yet. If you're not sure which mapping is live, remove both. The documented `principalSet://.../attribute.project_path/...` and `principalSet://.../attribute.namespace_path/...` bindings do not change.
7. Decide whether to keep the project's pipeline-variable restriction.
   `repos uninstall` leaves `ci_pipeline_variables_minimum_override_role`
   unchanged at `no_one_allowed`, so no one can override pipeline variables
   after uninstall. The restrictive value is safe to keep. If other pipelines
   need pipeline-variable overrides, relax the setting yourself in the GitLab
   project settings (see
   [`repos uninstall`](../../cli/repos.md#repos-uninstall)).

If you manage your own self-hosted mint, run `fullsend mint unenroll "$OWNER/$REPO"` to remove the repo from the mint's allowlist. See the [standalone commands](#standalone-commands) table for details.

## Standalone commands

For organizations that separate GCP and GitHub responsibilities across teams, fullsend provides standalone commands that let each team run only the steps they own:

| Role | Command | What it does |
|------|---------|-------------|
| GCP Admin (Inference) | `fullsend inference provision <org\|owner/repo>` | Create WIF pool/provider and grant Agent Platform access (idempotent — safe to re-run for new orgs) |
| GCP Admin (Inference) | `fullsend inference deprovision <org\|owner/repo>` | Remove org or repo from WIF |
| GCP Admin (Inference) | `fullsend inference status <org\|owner/repo>` | Check WIF health, print config values |
| Repo Maintainer (OpenAI) | `fullsend inference openai request <owner/repo>[,...]` | Generate the provider/mapping request for an OpenAI organization admin (GPT on pi or codex) |
| Repo Maintainer (OpenAI) | `fullsend inference openai import [reply.json]` | Record the admin's reply in `config.yaml`, or set the repository variables |
| Repo Maintainer (OpenAI) | `fullsend inference openai status <owner/repo>` | Check the OpenAI WIF identifiers, and the exchange when run inside Actions |
| Repo Maintainer (Gateway) | `fullsend inference gateway status <owner/repo>` | Check the `inference.gateway` block, its source and its auth mode. In the default `oidc` mode it also checks the gateway's response to the job's OIDC token when run inside Actions. In the `api-key` mode it warns about the long-lived secret, reports whether `FULLSEND_INFERENCE_GATEWAY_API_KEY` is set, and stops at the config checks |
| GitHub Maintainer | `fullsend github setup <owner/repo>` | Configure a GitHub repo (no GCP needed) |
| GitHub Maintainer | `fullsend github set <owner/repo> <key> <value>` | Update a single config value (secret or variable) |
| GCP Admin (Mint) | `fullsend mint deploy` | Deploy the token mint Cloud Function |
| GCP Admin (Mint) | `fullsend mint delete` | Tear down mint infrastructure (inverse of deploy) |
| GCP Admin (Mint) | `fullsend mint add-role <role>` | Register a role PEM and app ID on the mint |
| GCP Admin (Mint) | `fullsend mint remove-role <role>` | Remove a role from the mint (deletes PEM secret by default) |
| GCP Admin (Mint) | `fullsend mint enroll <owner/repo>` | Register a repo in the mint (does not grant Agent Platform access — use `inference provision`) |
| GCP Admin (Mint) | `fullsend mint unenroll <owner/repo>` | Remove a repo from the mint |
| GCP Admin (Mint) | `fullsend mint status` | Inspect mint state and PEM health |

| Platform Admin | `fullsend repos install [repos...]` | Converge repos to desired state: provision new, repair component drift (workflow, thin callers, variables, secrets, pipeline schedules, GitLab poller protected-ref pipeline access, GitLab pipeline-variable override-role inspection — typed jobs require verified `no_one_allowed` before template delivery; legacy variable-based wrappers are refused), repair scaffold content drift, refresh a declared configuration preset, rewrite a drifted managed `.fullsend/config.yaml`, remove stale vendored assets when a GitHub repo resolves `vendor: false` ([details](../../cli/repos.md#turning-vendoring-off)), upgrade refs |
| Platform Admin | `fullsend repos uninstall <repos...>` | Tear down fullsend from repos and remove from manifest |
| Fleet Admin | `fullsend repos status` | Compare manifest against actual per-repo state: detect missing or drifted components, ref drift, scaffold content drift, declared configuration-preset drift, an existing `.fullsend/config.base.yaml` with no resolved preset, managed `.fullsend/config.yaml` drift and markerless-overlay adoption (both layers are checked before first install too), `vendored-assets` drift (stale assets from an earlier vendored install, see [Turning vendoring off](../../cli/repos.md#turning-vendoring-off)), GitLab `protected-ref-pipeline` drift, and GitLab `gitlab-webhook` drift (webhook fast-path readiness) |
| Fleet Admin | `fullsend repos set <path> <value>` | Set or remove (`--unset <path>`) any field in the manifest: defaults, forge sections, repository entries, and nested `config` fields. Replaces the removed `repos set-default` |
| Fleet Admin | `fullsend repos migrate-tracker` | Preview, or with `--write` apply, the move of legacy `tracker` settings in the manifest to `connections` and `entity_sources` (see [`repos migrate-tracker`](../../cli/repos.md#repos-migrate-tracker)) |

| Developer | `fullsend agent new <name>` | Generate a complete custom agent and register it |
| Developer | `fullsend agent add <url-or-path>` | Register an agent in config (URL auto-pinned to commit SHA) |
| Developer | `fullsend agent list` | List registered agents and their sources |
| Developer | `fullsend agent set <name>` | Set an agent's runtime, model or effort |
| Developer | `fullsend agent update <name> [sha-or-ref]` | Re-pin a URL agent or a local harness `base:` URL to a commit SHA, branch or tag |
| Developer | `fullsend agent update --all [sha-or-ref]` | Re-pin every agent that has something to pin |
| Developer | `fullsend agent remove <name>` | Unregister an agent from config |

The typical handoff for self-managed mints: a GCP admin runs `mint deploy` + `mint enroll` + `inference provision`, then passes the mint URL and WIF provider resource name to a GitHub maintainer who runs `github setup --mint-url=... --inference-wif-provider=...`. For the hosted community mint, enrollment is automatic — install the shared Apps and use the CLI defaults.

### Per-command IAM role breakdown

When using the split-responsibility workflow, each standalone command requires a subset of IAM roles. Use this table to request only what you need.

| IAM Role | `inference provision` | `inference deprovision` | `inference status` | `mint deploy` | `mint delete` | `mint add-role` | `mint remove-role` | `mint enroll` | `mint unenroll` | `mint status` |
|----------|:---:|:---:|:---:|:---:|:---:|:---:|:---:|:---:|:---:|:---:|
| `roles/iam.workloadIdentityPoolAdmin` | x | x | | x | x | | | x | x | |
| `roles/resourcemanager.projectIamAdmin` | x | | | \* | | | | | | |
| `roles/iam.serviceAccountAdmin` | | | | x | x | | | | | |
| `roles/secretmanager.admin` | | | | \* | x | \*\* | \*\*\* | | | |
| `roles/cloudfunctions.developer` | | | | x | x | | | | | |
| `roles/cloudfunctions.viewer` | | | | | | x | x | x | x | x‡ |
| `roles/run.admin` | | | | x | | x | x | x | x | |
| `roles/iam.workloadIdentityPoolViewer` | | | x† | | | | | | | |
| `roles/secretmanager.viewer` | | | | | | § | | | | x‡ |
| `roles/serviceusage.serviceUsageAdmin` | ¶ | | | | | | | | | |

\* `roles/resourcemanager.projectIamAdmin` is required for `mint deploy` only when using `--pem-dir` (first-time bootstrap). `roles/secretmanager.admin` is required for `mint deploy` only when using `--pem-dir` or `--otlp-headers-file` (which creates a collector headers secret and grants access to it). Standard deploys without these flags do not need these roles.

\*\* `roles/secretmanager.admin` is required for `mint add-role` when uploading a new PEM (`--pem` or browser mode). When using `--use-existing-pem-secret`, only `roles/secretmanager.viewer` is required (see §).

\*\*\* `roles/secretmanager.admin` is required for `mint remove-role` unless `--keep-pem` is passed (default deletes the PEM secret).

§ `roles/secretmanager.viewer` is required for `mint add-role` when using `--use-existing-pem-secret` (checks that the PEM secret exists).

† All commands that call GCP APIs also require `resourcemanager.projects.get` (typically available via `roles/browser` or any project-level viewer role). This is only notable for `inference status` where it is not covered by the other listed roles.

¶ `roles/serviceusage.serviceUsageAdmin` is optional for `inference provision`. Without it, the command prints the `gcloud services enable` command for a GCP admin to run instead of enabling missing APIs itself.

‡ GCP viewer roles for `mint status` are only required when using `--project` (GCP-based) mode. The API-based mode (`--mint-url` / `FULLSEND_MINT_URL`) requires only valid GitHub credentials and no GCP IAM roles.

Enrollment (org- or repo-scoped) does not grant IAM bindings — Vertex AI access is provisioned separately via `inference provision`.

Required GCP APIs also differ by command group:

```bash
# Inference commands (inference provision/deprovision/status).
# inference provision enables any that are missing when the caller
# holds roles/serviceusage.serviceUsageAdmin.
gcloud services enable \
  iam.googleapis.com \
  cloudresourcemanager.googleapis.com \
  aiplatform.googleapis.com \
  --project="$GCP_PROJECT"

# Mint commands (mint deploy/enroll/unenroll/status):
gcloud services enable \
  iam.googleapis.com \
  cloudresourcemanager.googleapis.com \
  cloudfunctions.googleapis.com \
  run.googleapis.com \
  secretmanager.googleapis.com \
  iamcredentials.googleapis.com \
  --project="$GCP_PROJECT"
```

> **Note:** `iamcredentials.googleapis.com` is a runtime dependency — the deployed mint Cloud Function uses it for WIF token exchange, not the CLI itself. It must be enabled before `mint deploy`.

## Status notifications

See [`status_notifications`](../../reference/config-reference.md#status_notifications) for configuring start/completion comments and reactions.

If an agent cannot start because workflow setup fails, the GitHub fallback posts or
updates a separate startup-failure comment with the failure category and workflow
run link. Retries of the same workflow run update that comment, while a later
workflow run posts a new historical comment. Harness-dispatch failures are the
exception: repeated pre-dispatch failures update one stable comment per issue
or PR to avoid comment spam. A later successful run does not remove the
historical failure comment. This fallback applies only to GitHub-originated events; pre-agent
failures from Jira- and GitLab-originated events are currently not reported by
this path. It is independent of `status_notifications`; after it posts
successfully, orphaned status reconciliation is skipped to avoid a duplicate
notification.

The composite action accepts optional inputs for status notifications,
review reconciliation and the default-branch kill switch:

| Input | Description |
|-------|-------------|
| `run-url` | URL of the CI/CD run shown in the status comment |
| `status-repo` | Repository (`owner/repo`) to post status comments on |
| `status-number` | Issue or PR number for status comments |
| `failure-repo` | Repository (`owner/repo`) for startup-failure comments; falls back to `status-repo` when unset |
| `failure-number` | Issue or PR number for startup-failure comments; falls back to `status-number` when unset |
| `failure-trusted-bots` | Comma-separated GitHub App set names (as in `FULLSEND_APP_SET`); each is expanded to the `<set>-<role>` bot identity for startup-failure comment deduplication (optional) |
| `failure-token` | Optional token used only for startup-failure reporting; the normal `github_token` remains the workflow token |
| `source-system` | Originating tracker (`github`, `gitlab`, or `jira`); startup-failure comments are GitHub-only (default: `github`) |
| `status-comment-id` | ID of the comment that triggered a slash-command run; when set, reactions target that comment instead of the issue/PR |
| `mint-url` | URL of the token mint service used to obtain fresh tokens for posting comments |
| `role` | Mint role selected by dispatch, used to reconcile an interrupted run before the agent reports its resolved role (default: empty) |
| `check-default-branch-kill-switch` | `'true'` passes `--check-default-branch-kill-switch` to `fullsend run`, which then also reads `kill_switch` at the head of the default branch and stops when it is on or cannot be read; fullsend's reusable workflows set it on every agent job (default: `'false'`). Any value other than `'true'`, `'false'` or empty fails the step. With `'true'`, the CLI must have the flag, which first ships in the release after v0.59.0. See [Kill switch](../../cli/run.md#kill-switch) |
| `pr-head-sha` | PR head commit SHA for per-repo workflows whose event payload does not include it; takes precedence over native PR and workflow dispatch event extraction (default: empty) |
| `jira-token` | Scoped Jira API token for status notifications on Jira-originated runs, and for the retro stage so it can file proposals in Jira when the repository opts in; forwarded only when the secret is set |
| `jira-email` | Optional account email for a scoped user token; leave empty for a service-account token. Forwarded to the same runs as `jira-token` |
| `jira-client-id` / `jira-client-secret` | Optional OAuth 2.0 client credentials of an Atlassian service account, used instead of `jira-token`; reusable workflows pass them to Fullsend for Jira-originated and retro runs, and only when set |

Reusable workflows pass the inputs they need to each action invocation.

### GitLab CI

On GitLab CI, the agent reads status notification context from standard CI/CD environment variables:

| Variable | Description |
|----------|-------------|
| `FULLSEND_FORGE_TOKEN` | Legacy shared credential; no longer selected by runtime or CI routing. Neither `repos install` nor `repos uninstall` removes a leftover copy from a repository installed before the role-only rollout — clean it up manually. The agent job exports `GITLAB_TOKEN` from `FULLSEND_JOB_TOKEN`, resolved by `.gitlab/ci/scripts/select-gitlab-role-token.sh`, which always resolves the registered role credential and fails closed if that secret is missing. See [gitlab-role-credentials.md](../../contributing/gitlab-role-credentials.md). |
| `CI_SERVER_URL` | GitLab instance URL (set automatically by GitLab CI). Fallback when `FULLSEND_GITLAB_URL` and `GITLAB_API_URL` are unset. On agent jobs, `CI_SERVER_URL` and `CI_SERVER_HOST` must agree with the pinned instance URL derived from `CI_API_V4_URL`; a mismatch stops the job before the agent runs. |
| `CI_COMMIT_SHA` | Commit SHA shown in the status comment. |
| `CI_MERGE_REQUEST_SOURCE_BRANCH_SHA` | Preferred over `CI_COMMIT_SHA` in merge request pipelines. |
| `CI_PIPELINE_ID` | Used as the run ID for status comment markers. |
| `CI_MERGE_REQUEST_IID` | When set, status comments target the merge request notes API instead of issues. |
| `FULLSEND_GITLAB_URL` | Instance URL for local runs and custom CI jobs, for example `https://gitlab.example.com`. Wins over `GITLAB_API_URL` and `CI_SERVER_URL`. Scaffolded GitLab CI agent jobs set it for you from `CI_API_V4_URL`, so a value you set there is ignored. |
| `FULLSEND_NOTE_TARGET` | Set to `merge_requests` to force MR note targeting when `CI_MERGE_REQUEST_IID` is unavailable (e.g., child pipelines, scheduled jobs). |
| `CI_SERVER_TLS_CA_FILE` | GitLab Runner predefined path to a job-local PEM CA bundle when `tls-ca-file` is set. Consumed by poll/agent jobs and the GitLab Go client. See [Private CA](#private-ca-self-hosted-gitlab). |

A *provider profile* is an OpenShell file that names a credential and
the hosts it may be sent to. `fullsend run` limits every provider
profile that issues `GITLAB_TOKEN` to the host and port of the GitLab
URL. It stops before setup if that URL is invalid, or missing while
such a profile is imported. For a local run, set the URL:

```bash
export FULLSEND_GITLAB_URL=https://gitlab.example.com
```

For each stop and its fix, see [Self-Hosted GitLab Instances](configuring-gitlab.md#self-hosted-gitlab-instances).

For a generated scaffold, `repos install` provisions the protected
role-credential secrets (`FULLSEND_GITLAB_POLLER_TOKEN`,
`FULLSEND_GITLAB_ANALYST_TOKEN`, `FULLSEND_GITLAB_CODER_TOKEN`, or a
registered custom role's secret); the agent job exports `GITLAB_TOKEN`
from `FULLSEND_JOB_TOKEN`, resolved by `select-gitlab-role-token.sh` from
the registered role credential — failing closed if that secret is
missing. There is unconditionally no shared-token fallback for status
notifications. If wiring fullsend into GitLab CI manually, provision the
matching role-credential secret instead. See
[Configuring GitLab](configuring-gitlab.md#verifying-the-installation).

## Private CA (self-hosted GitLab)

Self-hosted GitLab instances that terminate TLS with a corporate or private CA need that CA in two **separate** places. A path that exists in the CI job container is not automatically present on a sandbox host.

Fullsend never disables TLS verification (`GIT_SSL_NO_VERIFY`, `curl -k`, or Go `InsecureSkipVerify`). Untrusted certificates are rejected. Installations that do not set a custom CA continue to use the public trust store.

### Job containers (poll and agent)

GitLab Runner injects `CI_SERVER_TLS_CA_FILE` when `tls-ca-file` is set in the runner `config.toml`. That file is a job-local PEM bundle. Generated poll and agent jobs source `.gitlab/ci/scripts/install-fullsend-cli.sh`, which in turn sources `.gitlab/ci/scripts/trust-ci-server-ca.sh` before their first GitLab network operation, and the GitLab Go client also loads the same variable, so curl, git, and `fullsend` all trust the CA without per-tool configuration. Public CAs stay in the pool: the extra PEM is appended, not used as a replacement.

Administrator contract:

1. Install the corporate CA on the **runner** (the process that talks to GitLab and starts jobs), not only on nodes that happen to run other workloads.
2. Point the runner at that bundle with [`tls-ca-file`](https://docs.gitlab.com/runner/configuration/tls-self-signed/) so GitLab Runner both verifies the GitLab server and sets `CI_SERVER_TLS_CA_FILE` in the job.
3. Keep the generated `.gitlab/ci/fullsend-*.yml` templates (re-run `repos install` to converge). Do not unset or override `CI_SERVER_TLS_CA_FILE` as a pipeline variable.

On the Kubernetes executor, `tls-ca-file` is still the contract. How the PEM gets onto the runner (host bind, ConfigMap volume, cluster-wide proxy CA) is an infrastructure choice; OpenShift-specific injection notes live with [#7406](https://github.com/fullsend-ai/fullsend/issues/7406). A volume mount of the CA into the job pod is not a substitute for `tls-ca-file` unless GitLab Runner also sets `CI_SERVER_TLS_CA_FILE`.

If `CI_SERVER_TLS_CA_FILE` is set but the file is missing, unreadable, or not a PEM certificate bundle, the job and the Go client fail with a diagnostic naming that variable. Leave it unset on public-CA instances (including gitlab.com).

Local `fullsend poll` / `fullsend run --forge gitlab` against a private-CA instance can set `CI_SERVER_TLS_CA_FILE` to a readable PEM path; the GitLab client will append it to the system pool.

### Git settings every job clears

GitLab exports every project, group, instance and trigger CI/CD variable
into each job, so a job script cannot assume git's environment is clean.
Every agent, poll and dispatcher job therefore clears, when it pins its job
identity, the Git settings that can turn off TLS verification or admit
another CA, point git at an askpass program or helper directory that
receives the job token, or print the token or the fetched pack. The
clearing applies from the job identity pin onward: the pin clears those
settings in the job shell from that point on, so the job's scripts inherit
a cleared environment (what each later git call reads, the file-config
isolation the job's own git calls do not get from the pin, and the
per-invocation settings a script applies to its own git calls, are the
subject of the "What post-pin git calls read" paragraph below). GitLab
Runner's own project checkout runs before any job script, so it is
unaffected. Every job Git call uses HTTPS, so the SSH transport settings
(`GIT_SSH`, `GIT_SSH_COMMAND`) are not on the list. A release-pinned project
gets this change only once `gitlab.fullsend_ref` points at a release that
contains it; the upgrade steps are in [Runner image
version](configuring-gitlab.md#runner-image-version).
[`pin-ci-job-identity.sh`](https://github.com/fullsend-ai/fullsend/blob/main/internal/scaffold/fullsend-repo-gitlab/.gitlab/ci/scripts/pin-ci-job-identity.sh)
holds the list, and the job log names (never the values of) any of them the
runner had set, except CA values fullsend's own trust step had already replaced.

A runner that reached a self-signed GitLab through `GIT_SSL_NO_VERIFY`, a
CA directory in `GIT_SSL_CAPATH`, or an `http.sslCAInfo` in a config file
named by `GIT_CONFIG_GLOBAL` or `GIT_CONFIG_SYSTEM` should trust its CA
through `tls-ca-file` and `CI_SERVER_TLS_CA_FILE`, as described above, or
the runner image's system trust store instead. A CA in the system trust
store, or a private CA through `tls-ca-file`, keeps working everywhere.
`http.sslCAInfo` in `~/.gitconfig` or `/etc/gitconfig` applies to the
trusted-config fetch but not to the fix stage's merge request source fetch,
which reads neither `~/.gitconfig` nor `/etc/gitconfig` (only the minimal
working-copy repository config the script writes).

What post-pin git calls read: the pin clears `GIT_CONFIG_GLOBAL`,
`GIT_CONFIG_SYSTEM` and the env-config layer (`GIT_CONFIG_COUNT`,
`GIT_CONFIG_PARAMETERS`) from the runner's environment, and clears neither
a runner-set `GIT_CONFIG_NOSYSTEM` nor the deprecated `GIT_CONFIG` file
override. Git calls the job makes outside `checkout-mr-source.sh` therefore
run against git's usual config sources: the repository's own `.git/config`
for calls inside the project repository, which takes precedence as it
always did, plus git's global and system config files —
`$XDG_CONFIG_HOME/git/config` (or `$HOME/.config/git/config` when
`XDG_CONFIG_HOME` is unset or empty, the usual case in a job container) and
`~/.gitconfig`, whichever exist, and `/etc/gitconfig` unless the runner had
set `GIT_CONFIG_NOSYSTEM` to a true value — because the pin discards the
runner-set `GIT_CONFIG_GLOBAL` value while leaving the file it named in
place. The merge-request source fetch keeps its per-invocation isolation:
every git invocation `checkout-mr-source.sh` makes against the
merge-request working copy runs with `GIT_CONFIG_NOSYSTEM=1` and
`GIT_CONFIG_GLOBAL=/dev/null` (clearing `GIT_CONFIG` for its own invocations
too), so the only config file those invocations read is the minimal
repository config the script itself writes into the working copy. A
runner-set deprecated `GIT_CONFIG`, which the pin also leaves in place,
changes nothing about what the job's git calls read: git ignores it for
every command except `git config`, where it acts like `--file`.

**Known limitation:** because the job clears `GIT_CONFIG_GLOBAL`, a runner
that sets it to a config file it relies on, such as one that defines a
credential helper or `safe.directory`, makes the trusted-config fetch fail
(for example with an authentication or "dubious ownership" error); the job
stops and nothing leaks. With `FF_GIT_URLS_WITHOUT_TOKENS=true` (opt-in),
GitLab Runner 19.2+ exports `GIT_CONFIG_GLOBAL` pointing at a per-job seed
file under the job's `.tmp` directory; the pin clears the variable here
too, and post-pin git calls do not read that seed config. A runner that
points `GIT_CONFIG_GLOBAL` at a config file of its own, not at the Runner's
seed file, has to move that setting into the default config files.

### Sandbox hosts

OpenShell sandboxes do **not** inherit `CI_SERVER_TLS_CA_FILE`. That path is
job-local and must not be treated as available inside the sandbox or on a
remote gateway host. Agent-controlled TLS environment overrides
(`SSL_CERT_FILE`, `SSL_CERT_DIR`, `CURL_CA_BUNDLE`, `NODE_EXTRA_CA_CERTS`) stay
blocked; see [Migrating proxy and certificate
settings](../../reference/harness-reference.md#migrating-proxy-and-certificate-settings)
for where those settings go instead.

The OpenShell supervisor reads a fixed list of system CA paths in the sandbox container to build upstream trust (GitLab, registries, inference) and the bundle handed to sandboxed processes. Administrators provision that trust on the **sandbox host**, independently of the job container:

- **fullsend GitLab Runner VMs** (`hack/gitlab-runner-vm/`): `setup.sh` installs the host CA (`install_ca_certs`) and an OCI `createRuntime` hook (`install_ca_hook`) that copies the host trust bundle into every container rootfs before PID 1 starts. That hook is specific to the Podman custom executor on those VMs. The Kubernetes job executor does not use it.
- **Other sandbox hosts** (including a gateway used by the Kubernetes executor): install the corporate CA in the host trust store (and any equivalent OCI hook or image) so the supervisor can verify GitLab. Do not copy a job-container path into the sandbox configuration.

A successful sandboxed agent run against the private-CA GitLab instance is the end-to-end check: poll jobs reach `/user`, agent jobs reach the GitLab API, and git/curl inside the sandbox reach GitLab through the supervisor's upstream trust.

## GitLab Runner VM disk reclamation

GitLab Runner VMs provisioned via `hack/gitlab-runner-vm/` run rootless Podman to execute job containers and OpenShell agent sandboxes. Storage is periodically reclaimed by `podman-prune.sh` (via systemd user timer `fullsend-podman-prune.timer` and custom executor hooks in `prepare.sh` and `cleanup.sh`). In-flight jobs (`runner-*`, `openshell-*`, and `openshell.managed` agent sandboxes `fs-*`) are preserved and never stopped.

Each run also removes abandoned image-pull staging directories
(`container_images*` under Podman's image copy tmp dir, `/var/tmp` by
default). A pull that is killed part-way, for example when a job is cancelled
or its pull times out, leaves about 2 GiB behind, and Fedora removes these
directories only at boot. Only the runner user's directories in which no file
changed for `FULLSEND_PODMAN_PULL_TMP_MAX_AGE_MIN` minutes (at least 30) are
removed, so a pull still downloading or stalled is kept.

Storage reclamation can be customized via the following environment variables.
`podman-prune.sh` runs both from the hourly `fullsend-podman-prune.service`
user unit and from `prepare.sh` and `cleanup.sh` under the `gitlab-runner`
service, so set an override in both environments for it to apply to every
run (see the runner VM README's configuration section).

| Variable | Default | Description |
|---|---|---|
| `FULLSEND_PODMAN_LOW_DISK_KIB` | `10485760` (10 GiB) | Available disk space threshold on the root filesystem (`/`) in KiB. When free disk space drops below this threshold, container pruning bypasses the normal grace window (`until=0s`) to aggressively reclaim stopped containers and unreferenced images immediately. Set to `0` or empty string (`""`) to disable low-disk bypass; non-numeric values fall back safely to disabled. |
| `FULLSEND_PODMAN_PRUNE_UNTIL` | `30m` | Grace window for stopped containers (`until` filter in `podman container prune`). Stopped containers younger than this duration are preserved during normal runs to allow post-mortem log retrieval. |
| `FULLSEND_PODMAN_KEEP_IMAGES` | `~/.config/fullsend-gitlab-runner/keep-images` | Path to the keep-images file listing warm cache container images and supervisor digests that must never be removed. |
| `FULLSEND_PODMAN_PRUNE_EXTRA_KEEP` | (empty) | Space- or newline-separated list of additional container image references or digests protected from deletion during prune runs (e.g. passed dynamically by `prepare.sh`). |
| `FULLSEND_PODMAN_RETAIN_HOURS` | `24` | Keep official runner images (`ghcr.io/fullsend-ai/fullsend-runner`) and sandbox images (`ghcr.io/fullsend-ai/fullsend-sandbox`, `ghcr.io/fullsend-ai/fullsend-code`) that a job used within this many hours, so the next job does not pull them again. `0` or a non-numeric value disables retention. |
| `FULLSEND_PODMAN_RETAIN_MAX` | `4` | Keep at most this many recently used runner and sandbox images, counted together. When free space stays below `FULLSEND_PODMAN_LOW_DISK_KIB`, kept images are removed least recently used first. `0` or a non-numeric value disables retention. |
| `FULLSEND_PODMAN_RETAIN_EXTRA_REPOS` | (empty) | Whitespace- or comma-separated list of exact image repositories (for example `registry.example.com/team/image`, a project's own sandbox image) whose recently used images are also recorded and kept. They share `FULLSEND_PODMAN_RETAIN_MAX` and `FULLSEND_PODMAN_RETAIN_HOURS` with the Fullsend images. A malformed entry makes the whole setting ignored, with a warning. This is an operator trust decision: the executor does not check these images' provenance, so list only repositories you control or trust. Set it for both the timer and the `gitlab-runner` service. |
| `FULLSEND_PODMAN_IMAGE_LAST_USED_DIR` | `~/.local/state/fullsend-gitlab-runner/image-last-used` | Directory where `prepare.sh` records each runner image's last use and `cleanup.sh` records the job's sandbox images' last use. |
| `FULLSEND_PODMAN_PULL_TMP_MAX_AGE_MIN` | `60` | Minutes without a change to any file in a `container_images*` pull staging directory before the prune removes it as abandoned. Values below 30 are raised to 30. Must be a positive integer; any other value skips abandoned-pull removal for that run. |
| `FULLSEND_PODMAN_PULL_TMP_DIR` | (from `podman info`) | Directory that holds the pull staging directories. Defaults to Podman's `ImageCopyTmpDir`, then `/var/tmp`. Resolved with `realpath` before it is scanned. |
| `FULLSEND_PODMAN_PULL_TIMEOUT_SECONDS` | `900` (15 minutes) | Time limit for the job image pull in `prepare.sh`. A pull that does not finish in time fails the job with GitLab's system-failure code. `0` disables the limit. |

`setup.sh` sets the runner's `prepare_exec_timeout` to 1200 seconds (20 minutes) so GitLab Runner does not kill `prepare.sh` before the 900 s pull timeout can fire. Keep `prepare_exec_timeout` above `FULLSEND_PODMAN_PULL_TIMEOUT_SECONDS` if you raise the pull limit.

See [Disk / image prune](https://github.com/fullsend-ai/fullsend/blob/main/hack/gitlab-runner-vm/README.md#disk--image-prune) in the runner VM README for the retention rule and advice for hubs serving many releases.

## See Also

- [Getting Started](../getting-started/) — Standard per-repo installation
- [Upgrading fullsend](upgrading.md) — Upgrade procedure, rollback, and migration notes for each release
- [Advanced setup](../infrastructure/advanced-setup.md) — Alternative installation paths, setup flags, custom app sets
- [Mint service administration](../infrastructure/mint-administration.md) — Deploying and managing the token mint
- [Infrastructure Reference](../infrastructure/infrastructure-reference.md) — Token mint, WIF, and secrets deployment details
- [CLI Internals](../dev/cli-internals.md) — Command structure and implementation details
