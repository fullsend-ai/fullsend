---
description: Upgrade fullsend from one release to the next — check compatibility, preview, apply, validate and roll back, with migration notes for each release that needs action.
---

# Upgrading fullsend

This guide is for administrators who upgrade fullsend installations. That
includes repositories with custom configuration: harness overrides, custom
skills, and custom agents (bring your own agent). It has two parts:

- [Upgrade procedure](#upgrade-procedure) — the same steps for every
  release.
- [Migration notes](#migration-notes) — what each release changes that can
  need action from you, newest release first.

Other guides already cover parts of an upgrade in detail. This guide links to
them instead of repeating them:

- [Operations § Syncing workflow templates](operations.md#syncing-workflow-templates)
  — the commands for one repository and for manifest-managed repositories.
- [Repo Management § Rolling out a new fullsend version](repo-management.md#rolling-out-a-new-fullsend-version)
  — `fullsend_ref` pins, SHA pinning and the downgrade guard.
- [Jira Integration § Upgrading the Jira poller](../user/jira-integration.md#upgrading-the-jira-poller)
  — Jira poller changes, with "before you upgrade" and "after you upgrade"
  notes.
- [`fullsend repos`](../../cli/repos.md) — per-change upgrade sections marked
  `(breaking)`.
- [Migrating default-agent labels](../user/migrating-agent-labels.md) — label
  renames, upgrade order and rollback.

## Prerequisites

- **The version you run now.** Run `fullsend --version` for the CLI. For the
  workflows, read the ref after `@` in the `uses:` lines of
  `.github/workflows/fullsend.yaml`, or the `REF` column of
  [`fullsend repos status`](../../cli/repos.md#repos-status). On GitLab there
  is no `uses:` line: the ref is `gitlab.fullsend_ref` in `repos.yaml`. In the
  project, it is the `FULLSEND_VERSION` value in
  `.gitlab/ci/scripts/install-fullsend-cli.sh` (the CLI that the jobs install)
  and the tag of the `fullsend-runner` and `fullsend-control` images in
  `.gitlab/ci/fullsend-agent.yml`, `.gitlab/ci/fullsend-poll.yml` and
  `.gitlab/ci/fullsend-dispatcher.yml`. See
  [Configuring GitLab § Runner image version](configuring-gitlab.md#runner-image-version).
- **The route.** GitLab projects always use the manifest route:
  `fullsend repos install -f repos.yaml`. There is no `fullsend gitlab setup`
  command. A GitHub repository can use either route (step 4).
- **The target release.** Pick it on
  [GitHub Releases](https://github.com/fullsend-ai/fullsend/releases).
- **Access.** Use the same access you used to install: see
  [Operations § Prerequisites](operations.md#prerequisites).

## Upgrade procedure

### 1. Read the migration notes

Read the [migration notes](#migration-notes) of every release after the one
you run, up to and including the target release. Skipping releases is safe
only when you also apply the notes of each release you skip. Then read the
**Breaking Changes** section of each release's notes on
[GitHub Releases](https://github.com/fullsend-ai/fullsend/releases). The
migration notes cover the changes that most often need action. The release
notes list every breaking commit.

Each fullsend release has a matching release of
[fullsend-ai/agents](https://github.com/fullsend-ai/agents/releases) with the
same tag. If you customize the built-in agents, read its notes too.

### 2. Check version compatibility

Fullsend has three versioned parts: the CLI on your machine, the workflow ref
that repositories run (`fullsend_ref`), and the fullsend-ai/agents commits
that custom harnesses pin. Unless a migration note gives a different order,
upgrade them in this order:

1. **The CLI first.** A newer CLI can render configuration for an older
   pinned workflow ref (see
   [Configuration schema of a pinned ref](../../cli/repos.md#configuration-schema-of-a-pinned-ref)).
   An older CLI can leave a newer repository's configuration unchanged or
   refuse a manifest that a newer CLI wrote.
2. **The workflow ref**, in every repository.
3. **Pinned custom agents and harnesses** (step 6).
4. **New configuration keys last.** An older release can reject a key that a
   newer release added. The migration notes name such keys. Set a new key
   only after every repository that reads the configuration runs a release
   that knows it.

**GitHub trigger modes.** Before enabling
[`trigger_modes`](../user/customizing-agents.md#turning-routes-on-or-off),
upgrade the reusable dispatch workflow and any vendored CLI together. The
workflow requires a [schema 5 or newer](../../cli/repos.md#configuration-schema-of-a-pinned-ref)
route decision when it detects modes. With an older binary it skips the
stage, including Code or Fix, and reports an error. For custom agents, the
workflow checks `fullsend dispatch --print-config-schema` before publishing
the matrix. If either layer sets modes and the CLI cannot confirm schema 5
or newer, the job fails without starting any custom agent. Reinstall the
vendored CLI from the same release as the workflow before retrying.

**Exception: Jira label consumption.** A release that removes the label that
started a Jira run, before the run (see
[Jira Integration § The label that asks for a run comes off](../user/jira-integration.md#the-label-that-asks-for-a-run-comes-off)),
reverses the order of steps 2 and 3 for a pinned code agent. A pinned code
agent must already accept a label-started Jira run without the trigger label
on the issue. Otherwise a code run can stop without changes. To coordinate
the upgrade:

1. Pause polling in every repository that polls the same Jira issues, before
   you change any workflow ref. Upgrading several repositories is not atomic:
   once one repository runs the new version, its scheduled poll can remove a
   label that another repository, still on the old version, needs.
2. Re-pin each pinned code agent to a fullsend-ai/agents version that
   supports the label being removed (step 6). Check the Jira guide's upgrade
   note for the minimum version.
3. Upgrade the workflow ref in every repository that polls the same Jira
   issues.
4. Resume polling only after every workflow-ref and agent-pin change has
   landed in all of those repositories.

The migration notes say which release has this change. Releases up to
v0.59.0 do not remove the label, so the default order applies to them.

### 3. Upgrade the CLI

```bash
fullsend self-update --dry-run
fullsend self-update --version vX.Y.Z
```

Replace `vX.Y.Z` with the target release. `fullsend self-update` exists from
v0.55.0. On an older CLI, download the release from
[GitHub Releases](https://github.com/fullsend-ai/fullsend/releases). See
[`fullsend self-update`](../../cli/self-update.md).

### 4. Preview the change

For an existing non-vendored GitHub install, you can
[propose just the workflow upgrade](../../cli/repos.md#upgrade-workflows-from-a-fork).
Use a user token that can read the target's contents and Actions variables,
write workflows to your fork and open a pull request.

1. Set `fullsend_ref` for the target in `repos.yaml` to a release tag or commit SHA.
2. Preview the changes with `fullsend repos install acme/api --scaffold-only --dry-run`.
   To use an existing team fork, add `--scaffold-fork my-team/api-fork` to this command.
3. Review the list of workflow files. Repeat the same command without
   `--dry-run` to open the PR. By default the CLI reuses or creates your personal fork.
4. After merge, ask an administrator to run `fullsend repos status --repo acme/api`
   with the same manifest to check credentials, variables and settings.

Use the regular procedure below for changes to settings or credentials.

Choose the route first. On GitLab, use the manifest route
(`fullsend repos install`); there is no `gitlab setup` command. On GitHub,
`fullsend github setup` updates the main GitHub
scaffold, such as the shim and the workflow pins. It does not update an
existing `.github/workflows/fullsend-poll-jira.yml`, so a successful run does
not show that the Jira polling workflow was upgraded. For a coordinated
upgrade of managed Jira polling and agent workflows, use the manifest-managed
`repos install` route. A manifest can declare a single repository. A
repository that a manifest already manages keeps using that route. To move a
repository that you set up with `github setup` onto it, follow
[Migrating to manifest-driven `repos install`](migrating-from-github-setup.md).

Preview before you change anything. Both commands below write nothing.

For a repository declared in a `repos.yaml` manifest, check
`github.fullsend_ref` (or `gitlab.fullsend_ref`) in the manifest. If it is
set, change it to the target release. If it is not set, the workflows pin the
release of the CLI that runs `repos install`.

A `fullsend_ref` on a repository entry, including a glob entry, takes
precedence over the forge-level value. A repository with such an override
stays on its old ref when you change only the forge-level pin, and
`repos status` reports no drift because it compares against the manifest.
Search `repos.yaml` for entry-level `fullsend_ref` keys. Change each one to
the target release, or remove it so the repository inherits the forge-level
pin. A value of `none` also stops inheritance, so that repository uses the
release of the CLI that runs `repos install`. Then run:

```bash
fullsend repos install -f repos.yaml --dry-run
```

For a single repository set up with `fullsend github setup` and no manifest:

```bash
fullsend github setup "$OWNER/$REPO" --dry-run
```

This route does not upgrade `.github/workflows/fullsend-poll-jira.yml`. If the
repository polls Jira, the preview and the setup pull request leave that file
as it is. Upgrade the Jira polling workflow through the manifest route, or
check the file yourself. `repos install` changes the file only when it
carries the `# fullsend-component: jira-poll` marker. It reports a file
without the marker and leaves it untouched, and it does not adopt or
overwrite a Jira workflow that you own or customized. See
[Jira Integration](../user/jira-integration.md).

Check the files, variables and secrets that the preview lists. The re-run of
`github setup` writes repository variables and secrets as soon as it runs,
before you merge its pull request. Read
[Upgrading a single repository](operations.md#upgrading-a-single-repository)
before step 5.

### 5. Apply the upgrade

Manifest-managed repositories (every GitLab project, and GitHub repositories
that use the manifest route):

```bash
fullsend repos install -f repos.yaml
```

Add `--reactivate-schedules` for GitLab only when you want disabled polling
schedules turned back on (see [step 7](#7-validate)).

Single GitHub repository, without a manifest:

```bash
fullsend github setup "$OWNER/$REPO"
```

If the installation is vendored (the repository has `.fullsend/bin/`), add
`--vendor` to this command. Without it, `github setup` deletes the vendored
files from the default branch at once, before anyone merges the pull request.
For a manifest-managed repository, keep `vendor: true` in its `repos.yaml`
entry.

A successful `github setup` does not establish that an existing
`.github/workflows/fullsend-poll-jira.yml` was upgraded. Check that file's
`uses:` refs yourself, or move the repository to a manifest and use
`repos install`.

Both commands open a pull request (a merge request on GitLab) in each
repository. The repository keeps the old workflows until you merge it (except
a vendored install set up without `--vendor`, as described above). Review and merge each one. Commit any edits that `repos install` makes to
`repos.yaml`: some releases record state there, such as trace signing keys
in v0.57.0.

### 6. Update custom agents and harnesses

A custom harness with a `base:` URL, or an agent registered with a URL
`source:`, pins a commit in the repository that the URL names. Check which
repository each URL points to.

For a URL that points to fullsend-ai/agents, move the pin to the agents
release tag that matches your target. The command resolves the tag to its
commit and records it in the entry's `ref`:

```bash
fullsend agent update <agent-name> vX.Y.Z
```

When every pinned agent points to fullsend-ai/agents, update them all in
one run with `fullsend agent update --all vX.Y.Z`. An agent whose repository
has no such tag fails and keeps its old pin; the others are still updated.

For a URL that points to another repository, such as an agent you maintain
or take from a third party, do not use a fullsend-ai/agents tag or commit:
it does not exist in that repository, so the update fails. Choose a release
or commit of that repository that is compatible with your target fullsend
release, and pass that repository's tag or SHA to `fullsend agent update`.

`fullsend agent update` re-pins the agent and recomputes its integrity hash.
It keeps the repository in the URL and replaces only the commit.
See [`fullsend agent update`](../../cli/agent.md#agent-update).

Where the command writes depends on how the agent is registered:

- **Agent registered with a URL `source:`.** The command writes only to the
  `.fullsend/config.yaml` of the checkout where you run it. If `repos.yaml`
  declares the registration in a managed `config:` block (the owning `agents`
  entry), `repos install` rewrites that file from the manifest, so the old pin
  comes back and `repos status` reports drift. For such a registration, run
  `agent update` in a scratch checkout and copy the updated source URL,
  including its recomputed `#sha256=...` integrity hash, into the owning
  `config.agents` entry in `repos.yaml`. Then run
  `fullsend repos install -f repos.yaml` to deploy it.
- **Local-path agent with a harness `base:` URL.** The command rewrites the
  `base:` URL in the repository's harness YAML file. With a SHA argument it
  leaves `.fullsend/config.yaml` unchanged, so there is nothing to copy into
  `repos.yaml`, even when the manifest manages the registration. With a
  branch or tag it also records the entry's `ref` in `.fullsend/config.yaml`;
  the pin itself stays in the harness file. Run
  `fullsend agent update` in a checkout of the repository that holds the
  harness file, then commit the modified harness YAML and merge it.
  `repos install` does not deploy the harness file, so the old `base:` pin
  stays until that change is merged.

Run `fullsend agent update` directly in the checkout only for registrations
and harness files that you maintain locally and that the manifest does not
manage.

Then apply the migration notes that name harness fields, skills or trigger
(CEL) fields to your own files.

### 7. Validate

1. Check the configuration of each repository you customize, from its
   checkout:

   ```bash
   fullsend lint
   ```

   `fullsend lint` loads the configuration and composes every enabled agent's
   harness as a run does. It reports errors and deprecations. See
   [`fullsend lint`](../../cli/lint.md).

2. For manifest-managed repositories, compare the manifest with the forge:

   ```bash
   fullsend repos status -f repos.yaml
   ```

   The command exits non-zero when a repository has drift, is not installed,
   or has an error. The `REF` column shows the new workflow ref.

   On GitLab, a required polling schedule that is disabled is reported as
   drift, and `repos install` leaves it disabled by default, so that a
   deliberate off-system polling setup is not reverted. After an upgrade, a
   GitLab administrator who wants those schedules running again adds
   `--reactivate-schedules` to the install command in
   [step 5](#5-apply-the-upgrade). Leave the flag off if you disabled a
   schedule on purpose. Preview the effect first:

   ```bash
   fullsend repos install -f repos.yaml --dry-run --reactivate-schedules
   ```

   If the installer refuses to reactivate a schedule because the scaffold
   prerequisites are not in place, merge the scaffold merge request first and
   run the command again. See
   [`fullsend repos install`](../../cli/repos.md#repos-install).

3. Ask for an agent on a test issue or pull request, and check that the run
   starts and finishes. How you ask depends on the forge and on the release:

   - **GitHub and GitLab:** comment `/fs-triage` on a test issue.
   - **Jira, up to v0.59.0:** a typed command in a Jira comment, such as
     `/fs-triage`, starts the run.
   - **Jira, releases where a label alone starts an agent** (after v0.59.0;
     see the migration notes of your target release): a comment starts
     nothing. Have a person who may ask for that agent add its trigger
     label to a test issue, for example `fs:triage:ready` for triage. A
     label that a person without that permission adds starts no run. If the
     label is still on the issue, remove it first, then add it. The run takes
     the label off. See
     [Jira Integration § Ask for an agent with a label](../user/jira-integration.md#ask-for-an-agent-with-a-label).

## Rolling back

Roll back the workflow ref with the CLI you upgraded to. Some releases write
manifest state that older CLIs refuse to read, so keep the newer CLI.

1. Remove each configuration key that the older release cannot load. The
   migration notes name them.
2. Move the workflow ref back:

   - **Manifest-managed repositories:** set `fullsend_ref` in `repos.yaml`
     to the previous release, at the forge level and in every repository or
     glob entry that overrides it (an entry-level value takes precedence).
     `repos install` blocks downgrades unless you pass `--force`:

     ```bash
     fullsend repos install -f repos.yaml --dry-run --force
     fullsend repos install -f repos.yaml --force
     ```

   - **Single GitHub repository (GitHub only):** revert the merge commit of
     the setup pull request on the default branch. That restores the previous
     workflow files. Variables and secrets that the re-run wrote stay as they
     are. To rewrite them as an older release would, install that release's
     CLI (`fullsend self-update --version <previous>`) and re-run
     `fullsend github setup` with `--dry-run` first.
   - **GitLab:** `fullsend gitlab setup` does not exist, so the GitHub setup
     rollback above does not apply. Use the manifest route: set
     `gitlab.fullsend_ref` (and any entry-level `fullsend_ref`) to the previous
     release and run `fullsend repos install -f repos.yaml --force`. That
     rewrites `.gitlab/ci/scripts/install-fullsend-cli.sh`, the image tags in
     the `.gitlab/ci/fullsend-*.yml` files and the other scaffold files at the
     older ref, in a merge request that you merge. Reverting the merge request
     of the upgrade also restores those files, but leaves `repos.yaml` pinned
     to the new ref, so `repos status` reports drift until you set the older
     ref there too.

3. Move pinned custom agents back with `fullsend agent update <agent-name>
   <sha>`, using the commit of the older release in the repository that the
   agent's URL names (for fullsend-ai/agents, the agents commit of the older
   fullsend release). For an agent with a URL `source:` that `repos.yaml`
   manages in a `config:` block, copy the resulting source URL and integrity
   hash into the owning `config.agents` entry and run `repos install` instead.
   For a local harness with a `base:` URL, commit and merge the modified
   harness YAML, even when the manifest manages the registration. See
   [step 6](#6-update-custom-agents-and-harnesses).
4. Run the checks in [step 7](#7-validate).

Keep public GitHub repositories on v0.57.0 or later. Older releases install a
`pull_request_target` shim. GitHub blocks that trigger by default in public
repositories from December 2, 2026, so automatic review and retro stop (see
[Required upgrade](repo-management.md#required-upgrade-shim-moves-from-pull_request_target-to-pull_request)).

## Migration notes

Each entry lists the changes in that release that can need action from an
administrator, and links to the detailed steps. Each change listed is in the
release's tag. Releases with no entry, such as v0.56.1 and v0.57.1, need no
action beyond the [upgrade procedure](#upgrade-procedure).

### v0.60.0

Released 2026-12-22.

- **Agent labels.** The default agents and `/fs-fix-stop` now write labels
  named `fs:<agent>:<purpose>`, for example `fs:code:ready` instead of
  `ready-to-code` and `fs:fix:no-fix` instead of `fullsend-no-fix`. Fullsend
  still reads the old names. v0.60.0 is the first release of fullsend and
  fullsend-ai/agents that reads the new ones. Before you upgrade, make your
  custom triggers, scripts, dashboards and Jira filters accept both names,
  and create the new label definitions in each repository. Upgrade every
  workflow, poller and pinned agent before you add a new label by hand. See
  [Migrating default-agent labels](../user/migrating-agent-labels.md).
- **Labels in CEL triggers.** A custom trigger that checks for a stop label
  must check both `fullsend-no-fix` and `fs:fix:no-fix`. On GitLab and Jira,
  an event carries at most 1024 bytes of labels. When the list is longer,
  fullsend now keeps the stop, opt-in and fix budget labels first, so do not
  rely on other labels in a long list. See
  [CEL triggers reference](../user/cel-triggers-reference.md).
- **Jira comments.** A comment on a Jira issue no longer starts an agent.
  This includes typed commands such as `/fs-code` and custom triggers that
  read comment text. Before you upgrade, give each such agent a label
  trigger. See
  [Ask for an agent with a label](../user/jira-integration.md#ask-for-an-agent-with-a-label).
- **Jira request labels.** Fullsend removes the label that asked for a run
  when the run starts or when it refuses the request. This release needs the
  upgrade order in the
  [Jira exception of step 2](#2-check-version-compatibility): pause polling,
  re-pin code agents to fullsend-ai/agents v0.60.0 or later, upgrade every
  repository that polls the same issues, then resume. Change poll queries
  and filters that find worked issues by the request label to use the run
  label. See
  [The label that asks for a run comes off](../user/jira-integration.md#the-label-that-asks-for-a-run-comes-off).
- **Jira labels that bots add.** A label that the poller's own Jira account
  adds can now start an agent, so triage can start the code agent. Check each
  trigger that matches a Jira label: an agent that adds a label its own
  trigger matches starts itself again and again. To accept only a person's
  label, add `&& event.actor.kind == "human"` to the label clause. See
  [Labels that bots add](../user/jira-integration.md#labels-that-bots-add).
- **Jira poll workflow on GitHub.** `repos install` moves a managed Jira poll
  workflow to `reusable-poll-jira-direct.yml`. The poll job needs
  `actions: write`, and install creates the `FULLSEND_DISPATCH_SECRET`
  repository secret when it is missing. If your Actions policy allows only
  listed workflows, allow the new workflow before you upgrade. See
  [Scheduled workflow](../user/jira-integration.md#scheduled-workflow).
- **`poll` under a connection.** Fullsend used to ignore a `poll` key under an
  entry of `connections` in `.fullsend/config.yaml` and
  `.fullsend/config.base.yaml`. It now accepts the key only on a
  `kind: jira` connection, with only `max_dispatches_per_cycle` and
  `backfill_window_hours` in it. Any other use fails validation and stops
  agent runs and polling. Before you upgrade, remove or correct the key in
  every repository and `config_base` preset. See
  [Upgrading the Jira poller](../user/jira-integration.md#upgrading-the-jira-poller).
- **Jira URL and credentials in harnesses.** The workflows no longer export
  an empty `JIRA_BASE_URL`, and they reject a value that contains a line
  break. If a harness references `${JIRA_BASE_URL}`, set the `jira_base_url`
  input or the `JIRA_BASE_URL` repository variable to a single-line value. A
  harness that sets `FULLSEND_TRACKER: jira` must map
  `JIRA_TOKEN: "${FULLSEND_JIRA_TOKEN}"`, or both `FULLSEND_JIRA_CLIENT_ID`
  and `FULLSEND_JIRA_CLIENT_SECRET`, in `env.runner`. See
  [Jira repository secrets in agent runs](../user/jira-integration.md#jira-repository-secrets-in-agent-runs).
- **Draft pull requests.** On GitHub, opening or pushing to a draft pull
  request no longer starts a review. Mark it ready for review, add
  `fs:review:ready` (same-repository pull requests only) or comment
  `/fs-review`. See [Review agent](../../agents/review.md).
- **Kill switch.** `fullsend run` now stops when `kill_switch` is `true`. On
  GitHub, agent jobs also read the switch from the default branch, and stop
  when they cannot read it. Before you upgrade, check that the job token has
  `contents: read` and that `.fullsend` on the default branch is a real
  directory with valid YAML. The CLI in the job must be v0.60.0 or later:
  update a `fullsend_version` pin or a vendored binary together with the
  workflow ref. See [Kill switch](../../cli/run.md#kill-switch).
- **GitLab control image.** The poll and dispatcher jobs now run
  `ghcr.io/fullsend-ai/fullsend-control`. If your runners restrict images or
  use a registry mirror, allow the image before you upgrade. Use CLI v0.60.0
  or later to install this release: an older CLI writes an invalid tag for
  the image. See
  [Runner image version](configuring-gitlab.md#runner-image-version).
- **GitLab git settings.** Agent, poll and dispatcher jobs clear variables
  that change git's TLS checks, config files, helper programs or tracing, for
  example `GIT_SSL_NO_VERIFY` and `GIT_CONFIG_GLOBAL`. If a runner needs one
  to reach a self-signed GitLab, set `tls-ca-file` on the runner before you
  upgrade. See
  [Git settings every job clears](operations.md#git-settings-every-job-clears).
- **Pinned GitHub installs.** `repos install` and `repos status` can now fail
  when they cannot fetch the workflow template at the pinned `fullsend_ref`.
  Restore read access to that ref and run the command again. See
  [Pinned workflow templates](../../cli/repos.md#pinned-workflow-templates).
- **Self-hosted runners.** The action no longer installs `jsonschema` for one
  user only. A non-root runner that cannot write to the system
  `site-packages` and has no passwordless `sudo` fails the "Install
  validation dependencies" step. Install `jsonschema` 4.18.0 or later in the
  runner image as root. See
  [Advanced setup](../infrastructure/advanced-setup.md#runners-that-use-a-remote-openshell-gateway).
- **Stricter command checks.** These commands now exit non-zero where they
  used to pass, so a CI job that runs them can start to fail:
  - `fullsend lint`, when a harness field that takes a path holds a command.
    Move the command into a script file. See
    [Diagnostics](../../cli/lint.md#diagnostics).
  - `fullsend lock --all`, when an `agents:` entry cannot be resolved. It
    leaves `lock.yaml` unchanged. See
    [Lock files](../user/running-agents-locally.md#lock-files).
  - `fullsend scan context`, when a context file that you name, such as
    `AGENTS.md`, cannot be read.
- **`api_servers` scripts.** When a harness `base:` URL declares
  `api_servers[].script`, list each script in `allowed_remote_resources`.
  Otherwise `fullsend run` and `fullsend lock` fail. See
  [`allowed_remote_resources`](../../reference/config-reference.md#allowed_remote_resources).
- **Pi tool names.** An unknown name in an agent's `tools:` now fails setup
  unless a vetted extension registers that exact name. An extension tool name
  with arguments, such as `WebFetch(domain:example.com)`, also fails. Remove
  names that no extension supplies. An empty list (`tools: []`) now also
  excludes extension tools. See
  [Extension tools and `tools:`](../../runtimes/pi.md#extension-tools-and-tools).
- **OpenCode.** The runtime now requires OpenCode 1.19.1 and
  `security.enabled: true`. Remove a `security.enabled: false` workaround and
  any extra `plugin` entries in `OPENCODE_CONFIG_CONTENT`. Move `host_files`
  destinations out of `/sandbox/opencode-config`. In Bash allowlists, use
  bare program names such as `Bash(gh,jq)`: entries with arguments, patterns
  or paths, and most shell builtins, are rejected. `OPENCODE_EXPERIMENTAL*`
  variables have no effect. See
  [OpenCode troubleshooting](../../runtimes/opencode.md#troubleshooting).
- **Redacted output.** Fullsend masks more credential formats in agent
  output. When it cannot locate a secret inside a JSON record, it replaces
  the whole record with `{"error":"output removed because …"}`. Update
  tooling that parses these files to accept the marker.
- **Before you roll back.** v0.59.0 cannot load `backfill_window_hours` under
  `tracker.jira.poll`, a `poll` block under `connections` in `repos.yaml`, or
  `gitlab.control_runner_variables` in `repos.yaml`. Remove these keys before
  you use a v0.59.0 CLI or workflow ref.

### v0.59.0

Released 2026-12-09.

- **Issue creation targets.** `fullsend issues create --tracker github` or
  `--tracker gitlab` refuses a destination other than the source repository
  unless the selected connection's `allowed_targets` lists it. Add the repos,
  orgs or groups to `connections.<name>.allowed_targets` (or
  `tracker.<provider>.allowed_targets`). A refusal exits with code 12. See
  [Allowed destinations](../user/issues-commands.md#allowed-destinations).
- **`keep_history` removed.** Managed `config:` blocks in `repos.yaml` reject
  `keep_history`. Delete the key. It has had no effect since sticky comments
  were removed.
- **Jira polling.** The poller serves every issue with new activity, oldest
  change first, up to 100 dispatch records per cycle. It dispatches every
  built-in agent that is not disabled, with no `agents:` registration: add
  `- name: <agent>` with `enabled: false` to opt an agent out. An explicit
  Jira entity source is polled even when no agent binds it: set
  `discovery: false` on lookup-only sources. Read
  [Upgrading the Jira poller](../user/jira-integration.md#upgrading-the-jira-poller)
  before you upgrade.
- **Jira connection names.** Validation rejects two Jira connections whose
  names differ only in case or in `-`, `.` and `_`, for example `site-b` and
  `site_b`. Rename one of them.
- **Forgejo.** Forge detection on Forgejo and Gitea runners selects `forgejo`
  instead of `github`. To keep `github`, pass `--forge github` or set
  `forge: github`. Alternatively, to run on Forgejo, add a `forgejo:` entry to
  the harness `forge:` block. A harness without one gets a hint to pin
  `forge: github`.
- **Custom fetch services.** `fullsend fetch-skill` now fails when the
  response has no `local_path`. A custom runtime fetch service must return a
  nonempty `local_path`, the sandbox directory path of the fetched resource.
  Before, such a response printed a blank line and counted as success.
- **Usage span attributes.** Agent spans of a mixed-model iteration (more than
  one `per_model_usage` entry) no longer carry the `gen_ai.usage.input_tokens`,
  `gen_ai.usage.output_tokens`, `gen_ai.usage.cache_creation.input_tokens` and
  `gen_ai.usage.cache_read.input_tokens` attributes, or
  `fullsend.usage.input_includes_cache`. Those values move to
  one `usage <model>` child span per entry, marked
  `fullsend.usage.component=true`, and the agent span is marked
  `fullsend.usage.rollup=true`. A dashboard or cost query that reads those
  token attributes off the agent span must sum the children instead, and must
  not add the agent span on top. The reasoning-token breakdown does not move:
  `gen_ai.usage.reasoning.output_tokens` and the deprecated
  `gen_ai.usage.reasoning_tokens` stay on the agent span, and a query for them
  must still read them there. Single-model iterations do not change. See
  [Per-model usage components](../infrastructure/distributed-tracing.md#per-model-usage-components).
- **Custom sandbox images.** With sandbox hooks on, a run stops when the
  sandbox agent user is root. A custom image that switches to `USER root` to
  install packages must switch back, for example to `USER sandbox`.

### v0.58.0

Released 2026-11-30.

- **Jira connection named `jira`.** `tracker.jira` is now translated to a
  connection named `jira`. A configuration that sets `tracker.jira` and also
  declares a different kind of connection named `jira`, for example
  `kind: vault`, fails validation. Rename that connection. See
  [Legacy `tracker` translation](../../reference/config-reference.md#legacy-tracker-translation).
- **Forgejo workflow hosts.** `repos install` for a Forgejo repository that
  is not vendored needs a workflow host on its instance. Declare one
  repository per instance with `workflow_host: true`, or set `vendor: true`.
  See [Forgejo workflow hosts](../../cli/repos.md#forgejo-workflow-hosts).

### v0.57.0

Released 2026-11-19.

- **Shim trigger.** The repository shim moves from `pull_request_target` to
  `pull_request`. Fork pull requests and events that Dependabot triggers are
  no longer reviewed automatically: someone with triage access or higher
  comments `/fs-review`. See
  [Required upgrade](repo-management.md#required-upgrade-shim-moves-from-pull_request_target-to-pull_request).
- **`harness:` under `agents:` entries.** Fullsend used to ignore a
  `harness:` key under an `agents:` entry. It now reads it as a harness
  block, and an invalid block fails validation. Remove or correct any such
  key before you upgrade. Upgrade the CLI first: an older `fullsend repos`
  leaves the managed configuration of a repository pinned to v0.57.0
  unchanged when that configuration sets `tracker`. See
  [`agents`](../../reference/config-reference.md#agents).
- **Durable credentials in `host_files`.** A harness whose `host_files`
  mount a service-account key, an `authorized_user` or
  `impersonated_service_account` file, or a PEM private key fails before the
  sandbox starts. To keep mounting it, add `allow_durable: true` to that
  entry. See [Harness reference](../../reference/harness-reference.md#field-details).
- **Harness `input_source`.** Fullsend used to ignore an `input_source` key
  in a harness. It now accepts only `external` or `maintainer`, and any other
  value fails validation. Remove the key or correct it. With `external`, a
  run defaults to a dry run and refuses to start with a `fullsend-github` or
  `fullsend-gitlab-forge` provider unless the harness sets
  `allow_forge_write: true`. The same refusal applies to a `fullsend-gitlab-rw`
  provider. See
  [Harness reference](../../reference/harness-reference.md#field-details).
- **Trace token counts.** `gen_ai.usage.input_tokens` on agent spans now
  includes the cache-read and cache-creation tokens, and on the Codex and
  OpenCode runtimes `gen_ai.usage.output_tokens` now includes reasoning
  tokens. A trace consumer or cost query that added the cache attributes (or
  the reasoning count) on top must stop doing so, or it counts them twice.
  Apply the new rule only to spans that carry
  `fullsend.usage.input_includes_cache`, and not to spans from v0.56.1 and
  earlier. Do not use `service.version` to tell them apart. See
  [Persisted token fields](../infrastructure/distributed-tracing.md#persisted-token-fields).
- **Trace signing keys.** On GitHub, `repos install` records each
  repository's trace signing keys as `config.trace_context` in its
  `repos.yaml` entry. Commit those edits. Fullsend v0.55.0 and older refuse a
  `repos.yaml` that contains `trace_context`, so run every `repos` command on
  that manifest with v0.57.0 or later. See
  [Trace signing keys](../../cli/repos.md#trace-signing-keys).

### v0.56.0

Released 2026-11-13.

- **Jira secrets.** Jira-sourced runs no longer receive the `JIRA_TOKEN` and
  `JIRA_USER_EMAIL` repository secrets. Store the token as
  `FULLSEND_JIRA_TOKEN`, and a bot user's email as `FULLSEND_JIRA_EMAIL`. A
  harness that maps `${JIRA_TOKEN}` or `${JIRA_USER_EMAIL}` in `env.runner`
  must map `${FULLSEND_JIRA_TOKEN}` and `${FULLSEND_JIRA_EMAIL}` instead. Use
  a fullsend-ai/agents version whose `jira-ro` provider reads
  `FULLSEND_JIRA_TOKEN`. See
  [Jira repository secrets in agent runs](../user/jira-integration.md#jira-repository-secrets-in-agent-runs).
- **Pinned `fullsend_ref` and `tracker`.** For a pinned `fullsend_ref`,
  `repos install` renders the managed configuration in the schema of that
  ref. It rejects a `tracker` setting that the ref cannot express. Upgrade
  `fullsend_ref` to use the newer settings. See
  [Configuration schema of a pinned ref](../../cli/repos.md#configuration-schema-of-a-pinned-ref).
- **Base harnesses that set `readonly_repo`.** A harness now inherits
  `readonly_repo: true` from its `base:`, for example from the fleet review
  harness, and gets a read-only checkout. Add `readonly_repo: false` to the
  child harness if its agent writes in the checkout or its image has no
  `sandbox` user.
- **Harnesses that fetch remote resources.** A harness that can fetch remote
  resources has `allow_runtime_fetch: true`, a URL-sourced skill or plugin
  directory, or any `allowed_remote_resources` declaration. In a repository
  with no `config.yaml`, such a harness now stops instead of falling back to
  the built-in allowlist, even when its list is empty or covered by the
  defaults. Add a `config.yaml` whose `allowed_remote_resources` covers the
  harness list. A harness whose `allowed_remote_resources` exceeds the
  config-level allowlist also fails `run`, `lint` and `lock`, naming the
  entry that is not covered: align the two lists or extend the organization
  allowlist. See
  [Harness reference](../../reference/harness-reference.md#field-details).
- **GitLab artifacts.** After a scaffold re-sync, GitLab job artifacts move
  from `output/` to `fullsend-artifact/`. Update anything that downloads the
  old path. Mind the upgrade order: the new scaffold calls a CLI command
  (`fullsend prepare-artifacts`) that older CLIs do not have, and a CLI that
  does not know it uploads no run artifact. Move `gitlab.fullsend_ref` to
  v0.56.0 or later in the same `repos install` run that re-syncs the scaffold,
  and do not re-sync the scaffold while the jobs still install an older CLI.
- **Enterprise tokens.** The mint now replaces `GH_ENTERPRISE_TOKEN` and
  `GITHUB_ENTERPRISE_TOKEN` along with `GH_TOKEN` and `GITHUB_TOKEN`, so `gh`
  works against GitHub Enterprise Server hosts. A caller workflow that exports
  either variable for its own pre- or post-script gets the minted App token
  there instead of its own. Pass your token under another name if a script
  needs it.
- **GitLab event payloads.** The poller bounds the fields it transports in
  `_normalized_event`. GitLab non-command comment bodies are cut at 270 runes
  (was 800), `state.labels` past a 1024-byte JSON prefix and other
  attacker-shaped single strings past a 258-byte JSON prefix are cut, and an
  oversized `/fs-*` command is refused instead of dispatched truncated. The
  complete form no longer carries the flat top-level `labels` key: read labels
  from `_normalized_event.state.labels` (the comment-only fallback keeps the
  flat key). Update any consumer of the payload that depends on the old
  limits or on the flat key.

### v0.55.0

Released 2026-11-10.

- **`tracker` mapping.** `tracker` is a single mapping with one provider
  block. The scalar form (`tracker: jira`) is rejected: replace it with
  `tracker: {jira: {}}`. The `create_issues` key is removed: move
  `create_issues.allow_targets` to `tracker.<provider>.allowed_targets`.
  `repos install` converts both in managed `config:` blocks of `repos.yaml`.
  Edit a repository's own `.fullsend/config.yaml` by hand. See
  [`tracker`](../../reference/config-reference.md#tracker).
- **Jira polling and Jira commands.** A repository that uses Jira now
  configures it only in `tracker.jira`; the settings that the commands took
  from flags and legacy environment variables are gone. `tracker: {jira: {}}`
  is not enough for a repository that polls or runs Jira commands: set
  `tracker.jira.base_url` and `tracker.jira.project`.
  - **Poller.** `fullsend poll --input-driver jira-poll` rejects `--jira-url`,
    `--jira-project` and `--jql`, and no longer reads `JIRA_BASE_URL`,
    `JIRA_TOKEN` or `JIRA_USER_EMAIL`. A poll workflow copied from the v0.54.0
    [custom poller example](../user/custom-poller-example.md) passes all
    three flags and stops polling: remove them. Set
    `tracker.jira.poll.enabled: true`, because the poller skips every cycle
    otherwise. Set `tracker.jira.poll.query` to change the default query.
    Store a scoped Jira API token as the `FULLSEND_JIRA_TOKEN` secret, and a
    bot user's email as `FULLSEND_JIRA_EMAIL`.
  - **Issue and status commands.** `fullsend issues`, Jira run-status
    updates and `fullsend reconcile-status` read the same `tracker.jira`
    settings and the same `FULLSEND_JIRA_*` credentials, and no longer read
    `--jira-url`, `--jira-email`, a Jira `--token` argument or the legacy
    `JIRA_*` variables. Pass `--fullsend-dir` to the `fullsend issues`
    commands so that they find `config.yaml`.

  See [Jira Integration](../user/jira-integration.md).
- **Jira credentials in harnesses.** In `env.sandbox`, expanded `host_files`
  content, `FULLSEND_OUTPUT_FILE`, and provider configuration or credential
  values, a reference to `FULLSEND_JIRA_TOKEN` or `FULLSEND_JIRA_EMAIL` now
  resolves to an empty string without an error. Remove those references. A
  trusted host-side script that needs Jira access declares the value under
  `env.runner`.
- **Harness `schema_version`.** A harness with a malformed, zero, negative or
  unsupported `schema_version` fails to load. Fullsend used to ignore the
  field. See [Harness reference](../../reference/harness-reference.md#field-details).
- **Retro access.** On GitHub, `/fs-retro` needs write access, whatever the
  retro role allows. On GitHub and GitLab, closing or merging a pull request
  starts retro only when the person who closed or merged it has write
  access.
- **`fullsend lint --format json`.** Reports use `schema_version` 2 and
  include `diagnostics[].code`. Re-validate tools that parse them against
  [`lint.schema.json`](../../cli/lint.schema.json).

## Adding a migration note

This section is for release maintainers and for authors of breaking changes.

The release maintainer writes the entry for a release while preparing it, as
part of the pre-flight audit in the `cutting-releases` skill
(`skills/cutting-releases/pre-flight.md`). Merge the entry before the release
candidate is tagged, so the release's versioned docs include it. The release
highlights then link to the entry.

1. List the breaking commits since the last final release:

   ```bash
   git log --no-merges --format='%h %s' <previous-final>..origin/main \
     | grep -E '^[0-9a-f]+ [a-z]+(\([^)]*\))?!:'
   ```

2. Read the `BREAKING CHANGE:` trailer of each commit
   (`git log -1 --format=%b <sha>`). Keep the changes that need action from an
   administrator: a renamed or removed configuration key, secret or variable;
   a changed default; new validation; changed harness, skill or CEL trigger
   fields; changed trace or span attribute semantics that dashboards and cost
   queries read; or a required upgrade order.
3. Add a heading for the release above the previous entry and fill it in
   with this template. Leave out lines that do not apply.

   ```markdown
   ### vX.Y.Z

   Released YYYY-MM-DD.

   - **<Area>.** <What changed: the key, field, secret or default, with its
     old and new form.> <Who is affected.> <What to do, and whether to do it
     before or after the upgrade.> <The minimum CLI, workflow or
     fullsend-ai/agents version, if it matters.> See [<detailed
     guide>](<link>).
   ```

   Add a before and after example when a key moves or changes shape:

   ```yaml
   # before
   tracker: jira
   # after
   tracker:
     jira: {}
   ```

4. Check that each change is in the release, in two stages. The entry merges
   before the tag exists, so the check cannot wait for the tag.
   - **Before you tag**, check against the commit that you intend to tag,
     usually the tip of the release candidate: `git merge-base --is-ancestor
     <sha> <release-commit>` must exit 0. Remove any change that is not an
     ancestor, or wait until it is.
   - **After you tag**, check the tag itself: `git tag --contains <sha>` must
     list the release tag. If it does not, correct the entry in a follow-up
     `docs:` PR.

The `BREAKING CHANGE:` trailer that [COMMITS.md](https://github.com/fullsend-ai/fullsend/blob/main/COMMITS.md#breaking-changes)
requires is the source of the entry. Write the migration step in the trailer,
so the entry can quote it.
