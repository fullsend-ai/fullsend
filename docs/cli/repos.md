---
sidebar_label: fullsend repos
---

# fullsend repos

Manage per-repo installations across multiple orgs via a declarative `repos.yaml` manifest. Compare the manifest's desired state against actual forge state and report installation status and configuration drift.

## Global flags

These flags are inherited by all `repos` subcommands:

| Flag | Default | Description |
|------|---------|-------------|
| `--gitlab-token` | | GitLab personal or project access token (overrides `GITLAB_TOKEN` env var) |
| `--verbose` | `false` | Show the underlying API error text (for example the GitLab HTTP status and server message) instead of `(server error text withheld)`, and log each GitLab API request to stderr as `gitlab api: <METHOD> <path> -> <status>` |

### GitLab token permissions

For `repos install` on GitLab, use a project-scoped fine-grained personal
access token from a user with the Maintainer (or Owner) role on the project.
Grant it the permissions in
[Configuring GitLab § Installer token permissions](../guides/getting-started/configuring-gitlab.md#installer-token-permissions).
That set was validated end to end for an MR-based installation; it is not a
guaranteed minimum for every GitLab version, tier, or project state. Without
the optional Resource Group permissions, install warns and skips
resource-group lock healing. Without Push Rule: Read, it skips the push-rule
branch-name preflight. Add Project: Update when you ask fullsend to change
`ci_pipeline_variables_minimum_override_role`. `repos uninstall` needs more:
at least Resource Access Token: Read to list and revoke role project access
tokens. Where fine-grained tokens are not available, or a fine-grained token
lacks a permission, use a personal or group access token with the legacy
`api` scope.

### Verbose output

By default, API failures from credential-bearing calls are reported without
the server's error text (`... request failed (server error text withheld)`),
because a failure can occur before Fullsend knows which credential values to
redact. `--verbose` appends the underlying error text instead. Before it is
shown, the text is scrubbed of the token flags and environment variables
the command was given (`--gitlab-token`, `GITLAB_TOKEN`,
`--gitlab-role-token`, `--openai-api-key`, `--jira-token`,
`--jira-client-secret`), credential values Fullsend generated during the
run, GitLab, GitHub and other known token shapes (for example `glpat-`,
`glptt-` and `ghp_` tokens), `token=` URL parameters, URL user info, and hex strings
of 32 or more characters (which also hides commit SHAs). The request log
shows only the method, the API path without its query string, and the
response status (`no response` when the request did not complete); it
never includes headers or bodies. Only failed calls contribute error text,
so newly minted credentials in successful responses are never shown.

Even without `--verbose`, an error reporting that a supplied role
credential's ownership is unresolved is shown in full: it contains recovery
instructions such as "re-enroll the credential with `--gitlab-role-token`"
and no server text.

```bash
fullsend repos install acme/api --verbose
```

## Commands

| Command | Description |
|---------|-------------|
| `fullsend repos install [repos...]` | Converge repos to the desired state defined in a manifest |
| `fullsend repos uninstall <repos...>` | Tear down fullsend from repos and remove from manifest |
| `fullsend repos status` | Compare manifest against actual repo state |
| `fullsend repos set <path> <value>` | Set or remove any field in repos.yaml (replaces `repos set-default`) |
| `fullsend repos migrate-tracker` | Move legacy `tracker` settings in repos.yaml to `connections` and `entity_sources` |

The former `repos migrate <org>` command (per-org to per-repo migration) has been removed along with per-org installation.

## `repos install`

```bash
fullsend repos install [repos...] [flags]
```

Converge repos to the desired state defined in a manifest. This is the primary command for managing per-repo installations — it provisions repositories declared in the manifest, repairs component drift (workflow, thin callers, variables, secrets, pipeline schedules, GitLab poller protected-ref pipeline access — a disabled GitLab schedule is reported as drift and reactivated only when `--reactivate-schedules` is passed; typed GitLab jobs require verified `no_one_allowed` before template delivery, even with `FULLSEND_GITLAB_PIPELINE_VAR_RESTRICTION=enforced`, unless the repository entry sets `allow_insecure_pipeline_variables` — see [GitLab Role-Credential Contract](../contributing/gitlab-role-credentials.md#how-a-job-selects-its-credential)), repairs scaffold content drift (including structural rewrites of `.gitlab/ci/fullsend-pipeline.yml` at an unchanged template ref), and upgrades scaffold refs.

`repos.yaml` is the single source of persistent, non-secret install settings and of repository membership. Install reads every setting from the manifest; its flags supply only credentials, local vendoring artifacts, and controls for one run (see [Flags](#flags)). To change a setting or add a repository, edit `repos.yaml` or use [`repos set`](#repos-set), then run install. Moving from `github setup` or from the removed configuration flags is covered in [Migrating to manifest-driven `repos install`](../guides/getting-started/migrating-from-github-setup.md).

GitLab version pins fetch their matching templates from the upstream workflow
repository on GitHub, with the GitHub client when there is one and otherwise
anonymously (no token), so a GitLab-only install now reaches `api.github.com`
for explicit pins. The anonymous fetch works for fullsend-ai/fullsend and any
public fork. It reads each template file once per run, however many
repositories share the pin, which is about a dozen requests per pinned ref on
top of the ref and schema lookups. A pin whose templates cannot be fetched is
an error, not an embedded fallback. The error reports a template that is
missing, a repository that is not readable without credentials, or an
exhausted unauthenticated quota (60 requests per hour per IP address); the
quota error recommends setting `GH_TOKEN` or `GITHUB_TOKEN`, or running
`gh auth login`. Without a GitHub client or an anonymous one, a pin is refused.
GitLab vendor mode is rejected because its installer does not run a matching
vendored binary. Legacy variable-based wrappers (for example, from a
`fullsend_ref` pinned before v0.46.0) are refused. Typed activation refuses
while a managed schedule still sets a pipeline variable, including a
leftover `FULLSEND_POLL_MODE`; remove it, because fullsend no longer
migrates it automatically.

A missing manifest file is an error: install does not create one. Create it, and declare repositories, with [`repos set`](#repos-set) (the first edit writes `version: 1`):

```bash
fullsend repos set defaults.inference.auth vertex-wif
fullsend repos set 'github.repos["acme/api"]' '{}'
fullsend repos install acme/api --vertex-project "<gcp-project>"
```

Runs in two phases:

1. **Select** — the repositories to converge are chosen from the entries declared in the manifest (see [Selecting repositories](#selecting-repositories)). Positional arguments only filter declared entries; they never create, copy, or carve out entries. Every selected repository must resolve an [inference authentication selection](#inference-authentication-selection), and its [effective infrastructure values](#effective-infrastructure-values) must be consistent, or that repository fails before any write.
2. **Converge** — all selected repos are converged through a unified probe → diff → apply pipeline. Repos whose shim workflow is not yet on the default branch are freshly installed (scaffold files, variables, secrets, a declared configuration preset as `.fullsend/config.base.yaml`, and a canonical managed `.fullsend/config.yaml`) onto the initialization branch (`fullsend/scaffold-install`). That includes a re-run while the initialization PR/MR is still open: variables and secrets may already exist from the first run, but the installer still updates the same initialization PR rather than opening a competing upgrade PR. Repos whose workflow is already on the default branch are checked for drift (workflow, thin callers, variables, secrets, pipeline schedules, GitLab poller protected-ref pipeline access — repaired automatically, except a disabled GitLab schedule, which is reported as drift and reactivated only with `--reactivate-schedules`; typed GitLab dispatch's required pipeline-variable restriction; legacy variable-based wrappers are refused, and a leftover pipeline variable on a managed schedule is not repaired and must be removed manually), scaffold content drift (repaired automatically, including structural rewrites of `.gitlab/ci/fullsend-pipeline.yml` at an unchanged template ref), declared configuration-preset drift against `.fullsend/config.base.yaml` (replaced wholesale; `.fullsend/config.yaml` is preserved), managed `.fullsend/config.yaml` drift (replaced wholesale; an existing file without the ownership marker stops that repository before any writes until it is adopted, while the other selected repositories still converge), and scaffold ref drift (upgraded automatically). When no configuration preset resolves for a repo, the desired state is no `.fullsend/config.base.yaml`. An existing base file then stops that repo's fresh or repeat install, including `--dry-run`, before any writes, with an error telling you to declare a `config_base` source or remove the file. A declared preset that cannot be loaded (fetch failure, `sha256` mismatch, invalid content) fails only that repository: install reports the error in that repository's result, converges the other selected repositories, and exits non-zero. An HTTPS preset fetch that fails at the transport level (for example, a dropped connection reported as `EOF`) is retried once, and the error names the phase that failed (DNS, connect, TLS handshake, awaiting the response), the remote address, and the elapsed time.

```bash
fullsend repos install -f repos.yaml
fullsend repos install --dry-run
fullsend repos install acme/api acme/web
fullsend repos install "acme/*" --direct --concurrency 8
```

### Managed configuration

`defaults.config`, `github.config`, `gitlab.config`, and per-repository `config`
declare a sparse typed managed configuration for `.fullsend/config.yaml` ([ADR
0122](../ADRs/0122-declarative-repo-configuration.md)). Each accepts every
per-repo config field, including `runtime` and `allowed_remote_resources`,
except `trace_context`, which only a concrete repository entry accepts (see
[Config Reference — `trace_context`](../reference/config-reference.md#trace_context)).
Each field resolves through code defaults, the selected `config_base` preset,
`defaults.config`, the repository's forge section `config` (`github.config` for
GitHub repositories, `gitlab.config` for GitLab ones), and then the repository
entry's `config` (glob entries included), using that field's normal layered
merge rule: a more specific scalar wins, nested maps merge key by key,
`allowed_remote_resources` unions a non-empty list with the inherited prefixes,
and an explicit empty list (for example `allowed_remote_resources: []`) replaces
the inherited value. Because the managed file is sparse and cannot record that
reset, manifest validation rejects a non-empty `allowed_remote_resources` list
declared in a more specific layer than an explicit empty one (for example
`defaults.config` `[]` with a non-empty `github.config` or repository list)
unless the most specific declared list is itself empty, which denies every
remote resource whatever the earlier layers say; declare the full list in a
single layer instead. Validation also rejects an agent's `harness:` block that
is set in more than one of these three layers, because they render into one
`config.yaml`. Set the block in one layer (see the
[config reference](../reference/config-reference.md#agents)). Omitted values
inherit and are not written into the managed file. Every repository selected
from the manifest has a managed
`.fullsend/config.yaml`; no `config` key is required. With no `config` declared,
install renders the canonical sparse file carrying only the ownership marker
(omitted values still inherit from a declared preset and the code defaults).
When the manifest is loaded from an HTTPS URL, a `# Source manifest: <url>`
comment follows the ownership marker, naming the manifest the file was rendered
from; the line is recorded only for recognized raw-file URLs of public source
hosts (`raw.githubusercontent.com`, `github.com/<owner>/<repo>/raw/...` and
`gitlab.com/.../-/raw/...`, with no port and only plain `[A-Za-z0-9._~-]` path
segments) and only the URL's scheme, host and path are written (userinfo, query
string and fragment are removed). For any other manifest URL the line is
omitted, since a credential in the path cannot be told apart from a directory
name; do not put a credential in the path of a manifest URL on a recognized
host. A manifest loaded from a local path records no source line. The line is
informational: drift detection and convergence ignore it, so switching between a
local path and a URL for the same manifest content (or changing the manifest
URL) is not reported as drift and does not rewrite the file; the line is updated
the next time a configuration change rewrites the file. Unknown fields and
invalid values fail validation with an error naming the section (for example
`github.config` or `github.repos[acme/api].config`). This is not `config_base`,
which copies a preset to `.fullsend/config.base.yaml`. Every managed file
carries an ownership marker; a pre-existing `.fullsend/config.yaml` that lacks
the marker is reported by `repos status` as "managed configuration (adoption
required)" rather than ordinary drift, and install skips that repository, with
no manifest or forge write for it and the file left untouched, until it is
adopted (manually edited to carry the marker, or replaced with the rendered
managed body). This applies even when the repository has no `config` key.
Install prints the adoption guidance (the proposed `repos.yaml` entry and the
setting-level difference) for each skipped repository, lists it as `FAILED` in
the summary, converges the other selected repositories, and exits non-zero;
`--dry-run` does the same. Other configuration preflight problems (an
unreadable, malformed or non-per-repo `.fullsend/config.yaml`, an existing
`.fullsend/config.base.yaml` with no declared preset or with invalid content,
and a selector that matches no declared repository) still stop the whole run
before any write. Once a file carries the marker, install writes the canonical
sparse file, `repos status` reports whole-file differences as drift, and
convergence rewrites it. On a first install with no overlay yet, install records
its one install-time default in the repository's `repos.yaml` entry before
rendering, so the manifest stays the source of truth: with no `config_base`
preset and no explicit `tracker` declaration on GitHub it writes
`config.tracker.github.allowed_targets.repos: [fullsend-ai/fullsend,
fullsend-ai/agents]`; on GitLab it writes an explicit empty policy,
`config.tracker.gitlab.allowed_targets: {}` (the target repository is always
allowed and is not listed). A glob-covered repository gets its own entry copied
from the glob for this writeback; `--dry-run` shows the change without writing.
If the manifest is an HTTPS URL or cannot be written, install fails before any
manifest write or forge write and prints the exact entry or `config` edit to
make in the manifest source, for repositories with an explicit entry or covered
by a glob. See [Repo Management — Managed
configuration](../guides/getting-started/repo-management.md#managed-configuration).
Before any write of a managed file, install and converge also compare the
candidate and current effective configurations through the full runtime accessor
chain (`kill_switch`, `roles`, `allowed_remote_resources`, agent `enabled:
false` suppressions, the selected provider's
`tracker.<provider>.allowed_targets`,
`connections.<name>.allowed_targets` for an explicit connection, `inference.gateway.url`,
`inference.gateway.audience`, `artifacts.content`,
`artifacts.by_source.<source>`, `progress.verbosity`, and
`progress.by_source.<source>`; a candidate whose connections and entity sources
do not resolve is reported under the key `connections`; a current configuration
that does not resolve is treated as granting nothing, so every
`allowed_targets` grant in the candidate must then be declared in `repos.yaml`).
A less-restrictive candidate is rejected unless
the manifest explicitly declares that relaxation; a change to either
`inference.gateway` field, including a preset introducing a gateway where an
established installation has none configured, must be declared in the manifest;
status and install output identify the affected keys. Adding a `config_base`
preset to a repository that has no base file is compared the same way (an absent
base is an empty layer), even when its managed overlay is unchanged. A pristine
first install (no fullsend installation, no overlay and no base) has no current
effective configuration to relax, so it inherits permissions such as
`tracker` targets from its declared preset without a safety rejection. A
fresh install that adoption or the safety gate blocks stops before any forge
file, variable, secret or PR/MR write, in a dry run and a live run alike, and
fails with an error.

```yaml
version: 1
defaults:
  config:
    runtime: pi
    kill_switch: false
github:
  config:
    allowed_remote_resources:
      - https://example.com/agents/   # GitHub repositories only
  repos:
    - name: acme/api            # inherits defaults.config
    - name: acme/special
      config:
        kill_switch: true       # repository values win
    - name: acme/plain          # no config key: still managed (sparse, marker only)
```

The `# Source manifest:` line becomes part of the target repository's Git
history, which may be public. A file without this line still carries the
ownership marker, so it never requires adoption.

An existing zero-byte `.fullsend/config.yaml` counts as an existing file
without the marker, so it also requires adoption. When install skips a
repository for adoption, it prints the same guidance as `repos status`: the
proposed `repos.yaml` entry, the difference between the existing file and the
managed file adoption would produce, and the effective layered-configuration
change (see [`repos status` output](#output)).

The pre-write safety gate reads each compared key through the full overlay →
base → code-defaults chain. Omitted keys fall through rather than being treated
as unset, and an explicit empty `allowed_remote_resources: []` remains
deny-all. A blanket adoption acknowledgement does not satisfy the gate: each
relaxation must be declared in the manifest. Install checks
`.fullsend/config.yaml` and `.fullsend/config.base.yaml` together, before any
manifest or forge write. When the overlay needs adoption and the base needs
action, install reports both problems. The same checks run again inside
convergence. They apply to repositories with an explicit entry and to
glob-covered repositories. A malformed or non-per-repo file, or a read error,
fails with a clear error and is never replaced.

A manifest is read-only when it is an HTTPS URL, a pipe or FIFO such as
`<(cmd)`, or a local file without write permission or on a read-only file
system. From a read-only manifest, install fails before any manifest write and
prints the exact entry to add to its source. That includes a glob-covered
repository whose first-install `tracker` default needs its own entry.
`--dry-run`, a live install and `repos status` agree. Trace signing keys follow
their own rule; see [Trace signing keys](#trace-signing-keys).

### Configuration schema of a pinned ref

The managed `.fullsend/config.yaml` is read by the Fullsend runtime at the
repository's effective `fullsend_ref`, which can be older than the CLI that
renders it. For an explicitly pinned `fullsend_ref` (one that differs from the
running release), install, converge and `repos status` use the configuration
schema that ref declares in `internal/config/managed-config-schema` in
fullsend-ai/fullsend (or the repository's
[`github.fullsend_repo`](#reusable-workflow-source)). A ref without that file uses the legacy schema unless it
contains the commit that introduced the `tracker` mapping. In the legacy schema
the managed `tracker` mapping is rendered as the scalar `tracker: <provider>`
key plus `create_issues.allow_targets`. A setting that schema cannot express
(GitLab `allowed_targets.groups`, or any `tracker.jira` setting) fails that
repository with an error that names the setting. The ownership marker is the
same in every schema.

An agent entry's `harness:` block needs a ref that declares schema version 3
or later. For a ref on an older schema, install fails that repository with an
error that names the entry, and `repos status` reports a block that is already
in the installed file as `incompatible`.

Entity-source configuration needs a ref that declares schema version 4. A
managed configuration or installed file that declares `entity_sources`, an
entity connection (a `connections` entry of kind `github`, `gitlab`, `forgejo`
or `jira`, or a reserved provider name) or an agent entry's `entities:`
bindings fails that repository with an error that names the setting when the
ref declares schema version 3 or earlier. Upgrade `fullsend_ref` to a release
that reads entity-source configuration, or remove the setting. `repos status`
reports such a setting that is already in the installed file as
`incompatible`.

The pinned ref is looked up only when the managed configuration or the
installed file declares `tracker`, `create_issues`, a `harness:` block on an
agent entry, `entity_sources`, an entity connection or an agent entry's
`entities:` bindings, the only settings that known schemas read differently.
The lookup uses the upstream GitHub client. Without a GitHub token (for
example, a GitLab-only install), the CLI reads the workflow repository
anonymously, which works for fullsend-ai/fullsend and any public fork.
Unauthenticated GitHub API requests share a quota of 60 per hour per IP
address. The lookup and the template reads are cached per run, so the requests
for a pinned ref do not grow with the number of repositories that share it.
When the ref or its schema cannot be determined (the ref does not resolve, the
repository is not readable without credentials, the anonymous lookup is rate
limited, or the ref declares a schema version this CLI does not know), install
leaves `.fullsend/config.yaml` unchanged and fails that repository with the ref
and the reason, and `repos status` reports compatibility as `unknown`. Set
`GH_TOKEN` or `GITHUB_TOKEN` (or run `gh auth login`) to resolve a pin on a
private fork or to avoid the shared quota. To proceed without resolving the
pin, unset `fullsend_ref` (or, without a `github.fullsend_repo` fork, set it to
the running release's tag), or remove
the settings listed above from both the managed configuration and the
installed `.fullsend/config.yaml` overlay (install still resolves the schema
while the overlay holds one of them).

### Pinned workflow templates

For a non-vendored GitHub installation with an explicit `fullsend_ref`,
`repos install` and `repos status` need an upstream client that can read
the scaffold templates at that ref. This check is independent of the
configuration schema check. Substituting the CLI's embedded workflow could
pair a new stop label with an older dispatcher that ignores it.

If the fetch fails, status reports a rendering error. Installation or repair
can fail for that repository. During a ref upgrade, install can still update
the pin in the existing workflow and defer template repairs. Check the
reported ref and upstream permissions, restore access, then rerun
`repos install` to finish repairs and `repos status` to verify them.
See [upgrading readers before writers](../guides/user/migrating-agent-labels.md#upgrade-readers-before-writers).

### Selecting repositories

With no positional arguments, install converges every repository declared in the manifest. Positional arguments filter that set. Each one can be:

- the exact name of a declared entry (`acme/api`);
- a concrete repository name covered by a declared glob entry (`acme/web`, covered by `acme/*`);
- a glob pattern (`"acme/*"`), matched against declared entries.

Selectors never add repositories. Every selector must match at least one declared repository, and the whole run fails before any manifest or forge write if any one does not, even when other selectors match: `repos install acme/api 'other/*'` fails for `other/*` when only `acme/*` is declared. An unrelated glob is never treated as declared merely because the manifest contains another glob. For a concrete name the error lists every undeclared selector and suggests the entry to add, for example `fullsend repos set 'github.repos["owner/repo"]' '{}'` or `fullsend repos set 'gitlab.repos["group/project"]' '{}'` (a GitLab entry needs `gitlab.url` first). Declare the repository, then re-run. A glob selector is checked against the repositories the declared entries resolve to, so a glob that lists no repository fails with a "matched no manifest entries" error. Live install, `--dry-run` and `repos status` select identically.

A concrete repository named on the command line that a glob entry covers is
installed with that glob entry's settings, even when the org listing omits it
(for example a fork or an archived repository). Naming it adds no explicit
entry, but install gives it one, copied from the glob, when it writes the
first-install `tracker` default or, on GitHub, the `trace_context` block to
`repos.yaml`. Edits to the glob entry do not apply to a repository that has
its own entry. To give it different settings, declare an explicit entry.

Credentials are required only for the forges of the selected repos: a GitLab-only selection does not need `GH_TOKEN`, and a GitHub-only selection does not need `GITLAB_TOKEN`. An unfiltered run still requires credentials for every forge present in the manifest.

Install writes to `repos.yaml` itself in only four cases: the first-install
`tracker` writeback described above; the conversion of legacy issue-tracking
configuration described below; the `trace_context` block of a GitHub
repository's [trace signing keys](#trace-signing-keys); and, after a first
install, the CLI's release written to `github.fullsend_ref` or
`gitlab.fullsend_ref` when that key is unset. `--dry-run` writes none of them.
Install writes the first three together. These checks run before that write,
so a run they stop leaves `repos.yaml` unchanged:

- the command-line flags, the manifest and the repository selection;
- the existing configuration layers: an undeclared base stops the run, and a
  repository that needs adoption is skipped;
- the token's scopes;
- the [trace signing keys](#trace-signing-keys): a repository whose keys
  install refuses, or whose recovery a read-only manifest cannot record, is
  skipped, and `--rotate-trace-signing-key` with a read-only manifest stops
  the run;
- a read-only manifest that must record the `tracker` default;
- the proposed configuration, against the installed layers and against the
  effective infrastructure;
- the sign-off identity, and the check that a selected repository resolves
  `vendor: true` when `--fullsend-binary` or `--fullsend-source` is given:
  install resolves both from the edited manifest, because a new entry copied
  from a glob takes that glob's settings. A repository install skips needs no
  sign-off identity.

Install also stops before that write when the file changed after the run
loaded it, as when another install that uses the same file runs at the same
time. Run install again once that install has finished. Install still
overwrites a change that lands in the short window between that check and the
write. When the rewritten file would exceed the 1 MB limit that loading a
manifest enforces, install also stops before that write. `--dry-run` reports
the same refusal. To install a larger fleet, split it across several
manifests. Declare each repository in only one of them, including a
repository that a glob covers.

Some convergence input checks run only after that write: whether a selected
repository uses each `--openai-api-key`, `--vertex-project`,
`--vertex-wif-provider` and `--jira-*` value given, and the GCP project-number
lookup that derives a repository's WIF provider. A failure there stops the
run. A repository can also stop after that write and before its trace key
step: at one of its own convergence checks, such as missing inference
credentials or a malformed vendor manifest, at another convergence error
before that step, or when the run is interrupted. Each of these leaves the new
trace key that `repos.yaml` recorded for a repository without its seed. The
next run replaces that key when the secret cannot hold it: when
`FULLSEND_TRACE_SIGNING_KEY_ID` names a retained key and the committed
configuration does not list the active key, or when neither the variable nor
`FULLSEND_TRACE_SIGNING_KEY` exists and no block of the installation is
committed. Otherwise it keeps that key as a retained key. So while the
variable is absent and the secret exists, or after
`repos uninstall --uninstall-only` of an install whose commit landed, each
failed run adds one retained key whose seed no one holds, and install never
removes a retained key.

Legacy issue-tracking configuration in managed `config:` blocks (the scalar
`tracker: github|gitlab|jira` form and the removed `create_issues` block) is
converted to the provider-discriminated `tracker` mapping when the manifest is
loaded, so install renders every managed `.fullsend/config.yaml` in the new
shape with the same effective provider and targets. Install writes the converted
manifest with its other edits and lists each converted layer. For a read-only or
HTTPS manifest it uses the converted values for that run and prints them as
edits to apply to the source. Entries that cannot be converted without guessing,
such as repository targets under a Jira provider or organization targets on
GitLab, stop the run before any write with the exact edit to make. See
[Config Reference — `tracker`](../reference/config-reference.md#tracker).

On GitHub, a `fullsend_ref` pinned to an older release needs the CLI from that release: this CLI's shim passes `FULLSEND_GITHUB_RUNNER_SECRETS` ([ADR 0136](../ADRs/0136-runner-secrets-through-one-stored-secret.md)), and GitHub rejects the call when the older reusable workflow does not declare it.

### Selecting changed repositories

`--changed-from <older repos.yaml>` limits install to the repositories whose
configuration changed between an older version of the manifest and the
current one. It is meant for a workflow that applies `repos.yaml` after each
merge: the caller supplies the older file, and install never reads git
history.

```bash
git show HEAD~1:repos.yaml > /tmp/repos.before.yaml
fullsend repos install --changed-from /tmp/repos.before.yaml --dry-run
fullsend repos install --changed-from /tmp/repos.before.yaml
```

- **Validation.** Install loads and validates both files before any forge
  call. A missing, unparsable or invalid older file fails the run.
- **Comparison.** Install resolves each repository in both files the same
  way it resolves it for an install: an explicit entry first, then the first
  matching glob entry, layered over the forge section and `defaults`. The comparison covers the
  resolved settings (`fullsend_ref`, `fullsend_repo`, `mint_url`,
  `mint_mode`, `app_set`, `inference.auth`, `vendor`, `signoff`,
  `config_base`), the managed configuration rendered from the `config`
  layers, and the forge-section settings install reads (`url`, and on
  GitLab the runner tags and `control_runner_variables`). For a Forgejo
  repository it covers the instance URL and OAuth client ID, the repository's
  role (workflow host, vendored or consumer), and the workflow host a consumer
  calls. A change to `defaults`, a forge section, a preset reference or a glob
  entry therefore selects only the repositories whose resolved value changes.
  Reordering entries or changing the case of a name selects nothing.
- **Selection.** A repository is selected when its resolved configuration
  differs or when the older file does not declare it. A repository that only
  the older file declares is not selected; remove it with
  [`repos uninstall`](#repos-uninstall). With positional arguments, only the
  changed repositories they select are installed. Install checks the
  positional arguments against the manifest's declarations without forge
  calls (see [Selecting repositories](#selecting-repositories)).
- **Nothing changed.** When no repository is selected, install prints
  `No repository configuration changed since <file>; nothing to install` and
  exits 0 without a forge call.
- **Dry run.** `--dry-run` selects the same repositories as a live install,
  before any preflight or write.
- **Glob entries.** Repositories that a glob entry covers are compared
  without forge calls when that organization's glob entries are unchanged in
  both files (same patterns, same order, same resolved settings). A concrete
  selector can also avoid a listing when it resolves unambiguously. If
  casing could change which glob wins, install uses the repository name
  returned by the forge. To expand changed globs, install lists the
  organization's repositories and compares their settings. It also lists
  the organization when
  an explicit entry was removed and a glob now covers that repository. A
  listing error fails the run.
- **Limits.** Only the two manifests are compared. A local `config_base`
  path is compared as written, so the older file can be saved anywhere; the
  content of the preset file is not compared unless its `config_base.sha256`
  changes. Drift on the forge is not considered; use
  [`repos status`](#repos-status) to find it.

### Removed configuration flags (breaking)

`repos install` no longer accepts flags that set persistent repository state. Passing one fails immediately with an error that names the `repos.yaml` key and shows a `fullsend repos set` example; nothing is read or written. Declare the value in the manifest instead:

| Removed flag | `repos.yaml` key | Example |
|---|---|---|
| `--roles` | `config.roles` (`defaults`, forge section, or entry) | `fullsend repos set defaults.config.roles '[triage, coder, review]'` |
| `--fullsend-ref` | `fullsend_ref` (`github` / `gitlab` section or entry) | `fullsend repos set 'github.repos["acme/api"].fullsend_ref' v1.2.3` |
| `--mint-url` | `mint_url` (`github` section or GitHub entry), or `config.mint_url` | `fullsend repos set github.mint_url https://mint.example.com` |
| `--app-set` | `app_set` (`github` section or GitHub entry) | `fullsend repos set github.app_set acme` |
| `--inference-auth` | `inference.auth` (`defaults`, forge section, or entry) | `fullsend repos set defaults.inference.auth vertex-wif` |
| `--vendor`, hidden `--vendor-fullsend-binary` | `vendor` (`defaults` or entry) | `fullsend repos set defaults.vendor true` |
| `--signoff` | `signoff` (`defaults`, forge section, or entry) | `fullsend repos set defaults.signoff true` |
| `--gitlab-url` | `gitlab.url` | `fullsend repos set gitlab.url https://gitlab.example.com` |
| `--vertex-region` | `config.inference.region` (or the preset's `inference.region`) | `fullsend repos set defaults.config.inference.region us-east5` |
| `--forge`, and adding repositories with positional arguments | A repository entry | `fullsend repos set 'github.repos["acme/api"]' '{}'` |

No equivalent configuration flags were added to `github setup` or elsewhere. Declare `config.inference.region` in `repos.yaml` to make the region managed. Until you do, install keeps the existing `FULLSEND_GCP_REGION` (for example one set with the removed `--vertex-region`) and writes `global` only where the variable is missing; see [Effective infrastructure values](#effective-infrastructure-values). See [Migrating to manifest-driven `repos install`](../guides/getting-started/migrating-from-github-setup.md) for step-by-step migration.

### Upgrade workflows from a fork

Use `--scaffold-only` to propose a release upgrade for an existing,
non-vendored GitHub installation. This first version uses GitHub's fork
and pull request APIs. Other forges and vendored installs are follow-up work.

Set the effective `fullsend_ref` in
`repos.yaml` to the target release tag or commit SHA. When it is unset, use
a release build of the CLI. Check the plan before opening the pull request.

```bash
fullsend repos install acme/api --scaffold-only --dry-run
fullsend repos install acme/api --scaffold-only
fullsend repos install acme/api --scaffold-only --scaffold-fork my-team/api-fork
```

The last two commands are alternatives. By default, the command uses your
personal fork or creates one. Supply an existing fork with `--scaffold-fork`
to use a different name or an organization-owned fork. Select one target
for that option. The fork must have that target as its parent. Include
`--scaffold-fork` in the dry run to check the fork and its parent. If signoff
is enabled, the dry run also checks your GitHub name and email. The PR does
not request maintainer edits. Use a user token that can read the upstream
contents and Actions variables, write workflows to the fork and open a PR.

The command compares the target release's workflows with the default
branch and proposes only changed or missing workflow files. It checks all
selected repositories before delivery. A missing `FULLSEND_MINT_URL` stops
the upgrade. An older installation can omit `FULLSEND_APP_SET` when it uses
the default app set. A failure to inspect a variable stops the upgrade.

This mode leaves `repos.yaml`, managed configuration, poll state, variables
and credentials untouched. It cannot be combined with `--direct`,
`--require-manifest-protection`, credential inputs, rotation, schedule repair
or vendoring options. After merge, ask an administrator to run
`fullsend repos status` against the same manifest and address any remaining drift.

### Scaffold PR delivery

For regular installs without `--direct`, install delivers scaffold changes as a pull request. On
GitHub, a token that owns the repository or has write access pushes a
`fullsend/scaffold-install` branch to the repository and opens the PR there.
Any other user token delivers from a fork: install reuses an existing fork, or
creates one (interactive runs offer a choice; non-interactive runs fork by
default; fine-grained PATs push to the repository instead).

On GitLab, a token whose user has at least Developer access to the project,
including access inherited from a group, pushes the branch to the project and
opens the merge request there. Any other user token delivers from a fork as
described above, as does a token whose project access level cannot be read.

GitHub App installation tokens never fork. They push the branch and open the
PR in the target repository, so the App needs the **Contents**, **Pull
requests** and **Workflows** repository permissions set to read and write (the
scaffold includes files under `.github/workflows/`), and must be installed on
that repository. When GitHub refuses to create the branch, commit the files or
create the PR with a 403, install fails with an error that names the
permissions to grant as one possible cause. A policy restriction, such as SAML
enforcement or the repository setting that blocks Actions from creating pull
requests, can produce the same denial.

When install changes a repository that is already installed, the PR/MR body
is built from what the run computed. It does not use a model. Each file is
compared with the copy on the default branch. The body has these sections:

- **Version:** the old and new fullsend release, with a link to the release
  notes. This section is left out when the version does not change.
- **Files:** one line for each file the PR/MR adds, changes or removes. For a
  file under `.github/workflows/`, the line names the `on:` triggers and the
  `permissions:` (top-level and per job) that it adds, removes or changes.
  Files whose only change is the fullsend pin (a commit SHA or release tag) are
  counted, not listed. Vendored fullsend files are counted too.
- **Configuration:** the keys that are added, removed or changed in
  `.fullsend/config.yaml`. Entries of the `agents:` list are named by agent
  name. Values are not shown.
- **Already applied:** the names of the repository variables and secrets that
  the run wrote before it opened the PR/MR. Those settings are already in
  effect, so merging does not apply them. Values are never shown.
- **What the merge does:** the release that the workflows run after the merge.

The body is written only when the PR/MR is opened. If a later run updates the
same branch while the PR/MR is still open, the body is not rewritten.

### DCO sign-off

Repositories that enforce the [Developer Certificate of Origin](https://developercertificate.org/) reject commits without a `Signed-off-by` trailer. `repos install` can add one to every scaffold commit it creates or updates — fresh installs, re-runs of an open initialization PR/MR, drift repair, and upgrades — on GitHub and GitLab, for both direct (`--direct`) and PR/MR delivery. The trailer names the user who owns the installing token, resolved from the forge's authenticated-user API (`Signed-off-by: Name <email>`). When the profile has no name, the login is used. When it has no public email, the forge's noreply address is used.

Enable it with a boolean `signoff` in `repos.yaml`, at any of three levels:

```yaml
version: 1
defaults:
  signoff: true              # every repo
github:
  signoff: false             # overrides defaults for GitHub repos
  repos:
    - name: acme/api         # inherits github.signoff (false)
    - name: acme/dco-repo
      signoff: true          # repo entry wins over its forge section
gitlab:
  repos:
    - name: group/project    # inherits defaults.signoff (true)
      signoff: false         # explicit false disables an inherited true
```

A repo entry (or the glob entry that matches the repo) takes precedence over its forge section (`github` or `gitlab`), which takes precedence over `defaults`. Signoff is off when no level sets it. There is no command-line override: the former `--signoff` flag was removed, so set the level you want with, for example, `fullsend repos set defaults.signoff true`.

When signoff is enabled for any selected repo, the identity is resolved once per forge before anything is committed. A repo that install skips, such as one that needs adoption or whose trace signing keys it refuses, gets no commit, so its signoff setting needs no identity, unless a glob entry with signoff may also select other repos. A missing user identity, an identity without a name or email, or a failed identity lookup (for example, a network error) fails the install before any scaffold commit is made. `--dry-run` runs the same identity check and reports the trailer that would be added.

A GitHub App installation token cannot read `/user`, so it has no identity to sign off as. In that case install prints a notice and creates GitHub scaffold commits without the trailer instead of failing; `--dry-run` reports that the trailer would be skipped. The [DCO GitHub App](https://github.com/apps/dco) exempts bot-authored commits, so these commits still pass that check. A repository that enforces DCO with a different check or a ruleset may still require a `Signed-off-by` trailer on them, and install does not add one under an App token. Scheduled automation running under an App (for example with `actions/create-github-app-token`) can therefore apply the same manifest with `signoff: true` that operators use with their own tokens; no override is needed. When signoff is disabled, no trailer is added and no identity lookup is made. Uninstall commits (file deletions) do not add a trailer.

### Code owners and privileged apply

[ADR 0101](../ADRs/0101-apply-repos-yaml-on-merge-under-a-mint-installer-role.md) applies `repos.yaml` after a merge, with a privileged token. A change to `repos.yaml`, to the managed workflow files or to the code owners file then needs a code owner's approval. Declare the code owners in `repos.yaml` with a `code_owners` list, at the same three levels as `signoff`:

```yaml
defaults:
  code_owners: ["@alice", "@acme/platform"]   # every repo
github:
  repos:
    - name: acme/api
      code_owners: ["@bob", "@acme/api-admins", "ops@example.com"]   # repo entry wins
```

A repo entry (or the glob entry that matches the repo) takes precedence over its forge section, which takes precedence over `defaults`. A non-empty list replaces the inherited one; the lists are not merged. Each owner is a `@user`, `@org/team`, `@group/subgroup` (GitLab) or an email address. Install does not guess an owner: with no `code_owners`, it writes no code owners entries. Forgejo repositories ignore `code_owners`.

With `code_owners`, install and upgrades write a block of entries into the repository's code owners file. The block names the owners for `repos.yaml` in any directory, for the code owners file in every location the forge reads, so a file with higher precedence cannot take the managed entries out of review, and for each managed workflow file: every workflow path the forge supports, not only the one the freshly rendered scaffold carries — `.github/workflows/fullsend.yml` and `.github/workflows/fullsend.yaml` on GitHub, and `.gitlab-ci.yml` and the files under `.gitlab/` on GitLab, so a repository running the other supported extension keeps a managed entry for the file it actually runs. For GitHub repositories with `vendor: true`, the block also covers vendored reusable workflows, both `.defaults/` and `.fullsend/.defaults/`, the vendored Fullsend binary, and its vendor manifest. Install uses the file the forge reads (`.github/CODEOWNERS`, `CODEOWNERS`, then `docs/CODEOWNERS` on GitHub; `CODEOWNERS`, `docs/CODEOWNERS`, then `.gitlab/CODEOWNERS` on GitLab) and creates `.github/CODEOWNERS` or `.gitlab/CODEOWNERS` when there is none. It keeps the other lines of the file. On GitHub it moves its block to the end, where it takes precedence over earlier patterns. On GitLab, install puts the managed rules last in the `[fullsend]` section. When user rules follow an existing block, install keeps the original section heading for those rules and puts the managed block at the end of the file. Install rewrites the block between its `BEGIN` and `END` lines on each run; edit `code_owners` instead of the block. An incomplete or repeated block stops that repository before any write. Removing `code_owners` leaves an existing block in place. `repos status` reports a missing or out-of-date block as `code-owners` drift.

On GitHub the block also covers `.github/workflows/fullsend-repos.yml`, even before the repository has that workflow. This entry lets code owners review a later PR that adds the shared caller. If an existing block lacks the entry, run `repos install` and merge the reviewed CODEOWNERS update before enabling privileged apply.

The entries alone do not stop a merge or a push: experiment 0033 found that a GitHub App merged and pushed changes to `repos.yaml` past a code owners entry. Only an active ruleset that requires code owner review does. An admin of the repository creates the ruleset; install cannot, because the `installer` token has no Administration permission. On GitHub, for each repository that declares `code_owners`, `repos install` (also with `--dry-run`) and `repos status` read the rulesets that apply to the default branch and report whether the manifest protection requirements are met for the current caller. They are met when the active rulesets the identity that runs the check cannot bypass (each `current_user_can_bypass` is `never`) together require, on their pull request rules, code owner review, at least one approving review, dismissal of stale approvals and approval of the most recent push, and the default branch's effective code owners file already carries the current managed entries for the declared owners: a ruleset can only require a code owner's approval for paths that have owners, so a missing or out-of-date file is reported as not met, and a planned or unmerged code owners change does not count. The check also verifies that at least one declared owner is a user GitHub recognizes as eligible to approve a required code owner review (write, maintain or admin access to the repository), and reports not met when none is, because a current file whose owners cannot approve still leaves the approval requirement unenforceable. Team owners are written to the managed block but are not verified yet, because checking a team's access and visibility needs organization Members read, which the `installer` credential does not have (#10719): declare at least one user alongside any teams. GitHub accepts a code owner’s account email address. Install writes it to the file, but cannot verify the associated account’s repository permissions. Declare at least one verifiable `@user` when using email addresses or teams. GitHub composes every active ruleset that targets the branch, most restrictive winning, so the prerequisites are evaluated once on the union of the non-bypassable rulesets: two rulesets that each carry part of the prerequisites together satisfy them, while a ruleset the checking identity can bypass contributes nothing, because it could push around that ruleset's rules. The ruleset check needs no Administration permission. Classic branch protection is not read, so a repository protected only by classic branch protection is reported as unprotected: add a ruleset.

For example, if one ruleset enforces all required reviews for the current caller, a second ruleset with unknown bypass status contributes nothing and the CLI check can still pass. Passing `--require-manifest-protection` does not guarantee an `installer/write` token. The mint checks the installer App separately.

A local `config_base.source` also leaves the prerequisites unmet. Privileged apply cannot yet verify that the local preset received the required review and is still current (#10388).

The report is informational: it adds no drift and does not change the exit code. `--require-manifest-protection` makes it a gate. Install runs the check as a preflight after the repository selection, before it plans a manifest edit or writes to the forge, so each selected repository the check covers that fails it stops before any write, is reported as failed, and fails the run with an error that names each missing prerequisite. A repository the check does not cover — one that declares no `code_owners`, or one on a forge without rulesets — is skipped before any write with a report line and does not fail the run. One recovery still runs first: the GitLab trigger-account repair of an interrupted bootstrap (#8437). The check is decided for GitHub only, so every GitLab and Forgejo repository is out of scope. When the privileged apply workflow is wired in, it should run install with this flag.

### Signed commits

The DCO trailer is message text; it is independent of the cryptographic signature a repository's rules may require. On GitHub, scaffold commits are created with the `createCommitOnBranch` GraphQL mutation, which GitHub signs on behalf of the authenticated user, so every commit that `repos install`, upgrades and `repos uninstall` make shows as **Verified** and is accepted by rulesets that require verified signatures — with a `gh auth` token, a fine-grained PAT or a classic PAT alike. The author is the user who owns the token and the committer is GitHub, as for commits made in the web interface; no signing key is involved on the operator's machine. See [ADR 0140](../ADRs/0140-sign-github-scaffold-commits-via-createcommitonbranch.md).

Two cases keep the Git Data REST API, where GitHub signs commits only for App installation tokens: a vendored install (`vendor: true`; the vendored binary is streamed from disk and needs an executable mode, which the mutation cannot set) and any file with a mode other than `100644`. With a user token those commits are unsigned, so a vendored install cannot target a repository whose rules require signed commits; the install stops with "the repository requires signed commits and this commit is not signed". Because the mutation cannot change modes, the executable bit is not a managed property of GitHub installs: new files are created as `100644` and an existing file's mode is left as it is. On GitHub Enterprise Server the mutation only produces signed commits when the site administrator has enabled web commit signing.

On GitLab, scaffold commits go through the Commits API, and GitLab treats commits created through the REST API as web-based commits. They are signed with the instance's signing key only where web-based commit signing is set up: on GitLab.com, when the group or project has [Sign web-based commits](https://docs.gitlab.com/user/project/repository/signed_commits/web_commits/) turned on (available since GitLab 18.9, generally available in 18.10); on GitLab Self-Managed and GitLab Dedicated, when the instance has commit signing for GitLab UI commits configured. GitLab's "Reject unsigned commits" push rule does not apply to commits created through the API.

### Inference authentication selection

Every repo that `repos install` converges or `repos status` checks must resolve an explicit inference authentication method, `inference.auth`, unless it routes inference through the [inference gateway](#inference-gateway-route). Three values are accepted:

| Value | Meaning |
|-------|---------|
| `vertex-wif` | Vertex AI through GCP Workload Identity Federation |
| `openai-api-key` | OpenAI through an API key |
| `openai-wif` | OpenAI through Workload Identity Federation (GitHub only; see [OpenAI Workload Identity](../guides/infrastructure/openai-workload-identity.md)) |

A repo can select more than one method by listing them, for example an OpenAI API key parent with Vertex sub-agents (`auth: [openai-api-key, vertex-wif]`), or an OpenAI WIF parent that also stores an API key (`auth: [openai-wif, openai-api-key]`). In that last mix the key is not a runtime fallback: the agent job uses the WIF identifiers whenever they are set, and a failed WIF exchange does not fall back to the key, so the stored key sits unused while the identifiers are complete. Every combination is accepted on GitHub. On GitLab, a list that includes `openai-wif` is rejected like `openai-wif` alone. Each method can be listed only once, and the order of the list is ignored: the methods form a set, and the parent and sub-agent providers come from the harness and model configuration, not from list position. A list at a narrower level replaces the inherited selection; it is not merged with it. A list may not be empty or contain an empty entry. `repos set` takes a mix as a comma-separated value, for example `fullsend repos set 'github.repos["acme/api"].inference.auth' openai-api-key,vertex-wif`. Fullsend writes a mix as that comma-separated scalar (`auth: openai-api-key,vertex-wif`) whenever it writes the manifest, and still reads the list form. A mix needs a fullsend CLI at or above the release that ships mixed selections: older CLIs reject a manifest that holds one, so a pinned older CLI stops working on that manifest until it is upgraded.

`inference.auth` can be set under `defaults`, in a forge section (`github` / `gitlab`), and on repo or glob entries. Resolution goes entry → forge section → `defaults`, using the normal entry matching rules: an explicit entry wins over a glob, and among globs the first match wins. A value on one entry never affects sibling repos. Only the selection is stored in this manifest-level `inference` key. Credentials and secret references do not belong there, and unknown keys there fail validation. Non-secret GCP values (`inference.project`, `inference.region`, `inference.wif_provider`, and on GitLab `inference.wif_audience` and `inference.service_account`) are declared in the managed configuration instead, for example `defaults.config.inference.region`; see [Effective infrastructure values](#effective-infrastructure-values).

```yaml
version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  repos:
    - name: acme/api
    - name: acme/openai-svc
      inference:
        auth: openai-api-key
gitlab:
  url: https://gitlab.example.com
  inference:
    auth: openai-api-key        # every GitLab repo unless its entry says otherwise
  repos:
    - name: group/project
```

There is no implicit default. When no level selects a method and no [gateway route](#inference-gateway-route) applies, `repos install` (convergence) and `repos status` report a per-repo configuration error: `no inference authentication selected for <repo>`. The error names the levels where `inference.auth` can be set. Install reports it before any forge mutation for that repo, and other repos in the run still converge. An invalid value fails manifest validation. `repos uninstall` does not need the setting and does not validate its value, so a missing or invalid selection never blocks teardown.

#### Inference gateway route

A repo whose effective configuration declares a complete `inference.gateway` block ([ADR 0137](../ADRs/0137-inference-gateway-credential-route.md); see the [hosted gateway route guide](../guides/user/inference-gateway.md)) does not need `inference.auth`. The effective configuration is the managed configuration (for example `defaults.config.inference.gateway`) layered over the `config_base` preset, so the block can come from either. The gateway authenticates the job itself, so a gateway-only repo (with a gateway block but no `inference.auth`) gets no provider credentials. Install writes no `FULLSEND_GCP_*` secrets, `FULLSEND_GCP_REGION`, or `FULLSEND_OPENAI_API_KEY`, and leaves existing ones in place. It also rejects `--vertex-project`, `--vertex-wif-provider`, and `--openai-api-key` when no selected repo consumes them. A complete block needs `url`, plus `audience` in the default `oidc` mode. In the `api-key` mode, install does not write the gateway key: set `FULLSEND_INFERENCE_GATEWAY_API_KEY` as a repository secret (a masked CI/CD variable on GitLab) first. On GitLab it must be a masked, protected variable available to all environments and not a file-type variable, the same usability check as `FULLSEND_OPENAI_API_KEY`. Install reports a gateway-only `api-key` repo without a usable key as a per-repo error before any write, and `repos status` reports its absence or defect as drift; the `oidc` mode needs no secret. The `oidc` mode is GitHub only (the runtime fetches its assertion from the GitHub Actions OIDC endpoint), so a gateway-only GitLab repo must use `auth: api-key` or set `inference.auth`. A partial or invalid block is reported as the same per-repo configuration error, naming what is missing. Set `inference.auth` as well when agents also use models outside the gateway: an explicit selection keeps its usual credentials and validation.

There is no command-line selection: the former `--inference-auth` flag was removed. Set the method with [`repos set`](#repos-set) at the level you want, for example `defaults.inference.auth`, `github.inference.auth`, `gitlab.inference.auth`, or `'github.repos["acme/api"].inference.auth'`.

This readiness rule is deliberately stricter than `github setup`, which can scaffold a repository without any inference credentials. Install converges many repositories unattended, so it requires an explicit method for each one: it then provisions exactly that method's credentials, removes the other method's leftover fullsend-managed secrets, and fails early instead of leaving agents that cannot reach a model. Every selected repository must resolve `inference.auth` (or route inference through the gateway), and that method's credentials must already exist on the repository or be supplied (by flags or by declared configuration; see [Inference credentials](#inference-credentials)).

#### Upgrading existing manifests

Older manifests have no `inference.auth`, and they are **not** treated as Vertex. Until a selection is added, `repos install` and `repos status` report every affected repo as misconfigured. Before upgrading, add the method each repo actually uses. For example, to keep the previous Vertex WIF behaviour for every repo:

```bash
fullsend repos set defaults.inference.auth vertex-wif
```

Or scope it to one forge or one repo:

```bash
fullsend repos set gitlab.inference.auth openai-api-key
fullsend repos set 'github.repos["acme/api"].inference.auth' openai-api-key
```

You can also edit `repos.yaml` by hand and add `inference: {auth: ...}` at the level you want.

### Effective infrastructure values

Install, `--dry-run`, and `repos status` derive each repository's infrastructure variables and secrets from the same values, so the committed configuration and the repository variables never silently disagree. The source is the repository's **effective configuration**: the managed configuration (repository entry `config` → forge section `config` → `defaults.config`) layered over the declared preset (`config_base`). An existing markerless `.fullsend/config.yaml` is not part of it; adopt its values into `repos.yaml` first.

| Value | Applies to | Source |
|-------|-----------|--------|
| `FULLSEND_MINT_URL` (variable) | GitHub repositories | The effective configuration's `mint_url`, when declared in the managed configuration or the preset. Otherwise the manifest `mint_url` / `mint_mode` resolution (public mode defaults to `https://mint.fullsend.sh`) |
| `FULLSEND_GCP_REGION` (variable) | `vertex-wif` and `openai-wif` repositories | The effective configuration's `inference.region` when declared (managed configuration or preset); a missing variable is then drift that install repairs, even on a repeat install without credential inputs. With none declared, an existing variable is kept as is, and `global` is written only where the variable is missing and Vertex credentials are being written |
| `FULLSEND_GCP_PROJECT_ID` (secret) | `vertex-wif`, and `openai-wif` when supplied | `--vertex-project`, else the effective configuration's `inference.project` |
| `FULLSEND_GCP_WIF_PROVIDER` (secret) | `vertex-wif`, and `openai-wif` when supplied | `--vertex-wif-provider`, else the effective configuration's `inference.wif_provider`, else derived from the project |
| `FULLSEND_GCP_SERVICE_ACCOUNT` (variable) | GitLab `vertex-wif` repositories | The effective configuration's `inference.service_account`. Written only when declared; the agent job then impersonates that service account. A missing or different variable is drift that install repairs. When not declared, an existing variable is obsolete and install deletes it |
| Agent job token audience (`.gitlab/ci/fullsend-agent.yml`) | GitLab `vertex-wif` repositories | The effective configuration's `inference.wif_audience`, rendered into the agent job's `id_tokens` `aud`. Unset keeps `aud: "fullsend"` |
| OpenAI WIF identifiers | `openai-wif` repositories | `FULLSEND_OPENAI_AUDIENCE` / `_IDENTITY_PROVIDER_ID` / `_SERVICE_ACCOUNT_ID` repository variables when set, else `inference.openai` from the managed configuration, the preset, or the existing configuration (see [Inference credentials](#inference-credentials)) |

- **Private mode.** `mint_mode: private` has no built-in mint URL. Declare it as `mint_url` (in the `github` section or on the entry), as `config.mint_url`, or in a `config_base` preset. A `config.mint_url` alone is enough; you do not have to repeat it as `github.mint_url`. Manifest validation does not load presets, so a repository whose URL comes only from a preset is checked when install, dry run, and status resolve its effective configuration, and a repository that still has no URL fails there.
- **Mint URL conflicts.** When the manifest's explicit `mint_url` (in the `github` section or on the entry) and a `mint_url` declared in the managed configuration or preset differ, install, dry run, and status report a conflict for that repository before any write. Make the values match or unset one, for example `fullsend repos set --unset github.mint_url`. A `mint_url` that only a remote `config_base` preset supplies (none in the managed configuration) and that differs from the manifest-resolved value is accepted only when the preset is pinned with `config_base.sha256`; otherwise the preset's owner could redirect the mint endpoint without a `repos.yaml` change. Pin the preset or declare `mint_url` in `repos.yaml`.
- **Region.** When the effective configuration declares `inference.region` (in `defaults.config`, a forge section's `config`, the entry's `config`, or the preset), the region is managed: `FULLSEND_GCP_REGION` is checked against the declared value whether or not it exists, so a changed value and a missing variable are both drift. Install repairs the drift, `--dry-run` previews the change, and `repos status` reports it. This holds on a repeat install that supplies no credential inputs, as well as on fresh installs and whenever Vertex credentials are written. When no region is declared, an existing `FULLSEND_GCP_REGION` is preserved as is, with no drift reported, the same way an undeclared `app_set` keeps an existing `FULLSEND_APP_SET`; `global` is written only where the variable is missing and Vertex credentials are being written (a fresh install or a credential write). Repositories whose `inference.auth` includes neither `vertex-wif` nor `openai-wif` (`openai-api-key` alone) never get it, and an existing one is removed once the OpenAI key is established. A mix such as `openai-wif,openai-api-key` includes `openai-wif`, so it keeps the region. Make the region managed with, for example, `fullsend repos set defaults.config.inference.region us-east5`.
- **Dry run shows variable values.** On an installed repository, `--dry-run` prints each managed variable that would change with its current and new value, for example `Would update variable FULLSEND_APP_SET: <current> → <new>`, or `Would add variable FULLSEND_GCP_REGION: <new>` for a missing one. This applies on GitHub and GitLab. The managed variables hold configuration that is readable on the forge, not credentials. `FULLSEND_GCP_SERVICE_ACCOUNT` is the exception: it names a cloud identity, so the dry run lists it by name only, like secrets. When the forge reports the stored value as masked or file-delivered, both the current and the new value are shown as `(redacted)`. A live install likewise reports `FULLSEND_GCP_SERVICE_ACCOUNT` and masked variables by name only. Secrets are still listed by name only.
- **Project and WIF provider.** A flag that disagrees with a declared `inference.project` or `inference.wif_provider` fails that repository before any write. Declared values count as supplied credentials: secret values cannot be read back to compare, so every install rewrites `FULLSEND_GCP_PROJECT_ID` and `FULLSEND_GCP_WIF_PROVIDER` from them. That lets a `github setup` installation whose project and provider lived only in layered configuration migrate without flags. A WIF provider (flag or declared) without a project is an error, and a declared `inference.wif_provider` requires a declared `inference.project` (`--vertex-project` alone does not satisfy it), so `repos status` and install agree. A project without a WIF provider derives the project number through the GCP Resource Manager API, which needs Application Default Credentials; declare `inference.wif_provider` or pass `--vertex-wif-provider` to skip the lookup. Existing secrets are reused only when neither a flag nor the effective configuration supplies a project.
- **Existing WIF provider (GitLab).** `inference.wif_audience` and
  `inference.service_account` let a GitLab `vertex-wif` repository use a
  WIF provider the installer does not own, such as one a platform team runs
  for a whole GitLab instance. Both require an explicitly supplied WIF
  provider (`--vertex-wif-provider` or `inference.wif_provider`); combining
  them with the derived per-project `gitlab-oidc` provider fails before any
  write. Declare `inference.wif_provider` so `repos status` can check them
  without the flag. `inference.service_account` must be a full
  `<name>@<project>.iam.gserviceaccount.com` email whose `<name>` is 6-30
  lowercase letters, digits, and hyphens, starting with a letter and not
  ending with a hyphen, and `inference.wif_audience` a single line
  without `$`, which GitLab would expand as a variable. Set them under
  `gitlab.config` or on `gitlab.repos` entries; either key in `github.config`
  or on a `github.repos` entry fails validation. Values a GitHub repository
  inherits from `defaults.config`, or that reach a GitLab repository whose
  `inference.auth` does not include `vertex-wif`, are ignored there (format
  is still checked). A GitLab repository whose `inference.auth` is a mix
  that includes `vertex-wif`, such as `openai-api-key,vertex-wif`, applies
  them and so needs an explicit WIF provider like any other `vertex-wif`
  repository. Install makes no GCP calls to check them. When
  `inference.service_account` is not declared (or does not apply), an
  existing `FULLSEND_GCP_SERVICE_ACCOUNT` variable is obsolete: `repos status`
  reports it as drift (`--json` shows `expected absent`) and install deletes
  it, so removing the key returns the agent
  job to direct federation. See
  [Using an existing WIF provider](../guides/getting-started/configuring-gitlab.md#using-an-existing-wif-provider)
  for a walkthrough.
- **OpenAI WIF identifiers are not secrets.** They are never written as secrets or treated as credentials. The optional GCP pair for Vertex sub-agents on an `openai-wif` repository follows the project and WIF provider rules above.

Declared `inference.project` and `inference.wif_provider` values are committed to `repos.yaml` and to the repository's `.fullsend/config.yaml`. Pass `--vertex-project` / `--vertex-wif-provider` instead if you prefer to keep them out of committed files.

### Inference credentials

Each repo's effective `inference.auth` decides which credentials `repos install` provisions and converges for it:

| `inference.auth` | Secrets / CI/CD variables | Inputs |
|------------------|---------------------------|--------|
| `vertex-wif` | `FULLSEND_GCP_PROJECT_ID`, `FULLSEND_GCP_WIF_PROVIDER` (secrets) and `FULLSEND_GCP_REGION` (variable) | `--vertex-project` or a declared `inference.project`, plus `--vertex-wif-provider` or a declared `inference.wif_provider` when the project number cannot be derived. The region follows the [region rules](#effective-infrastructure-values) |
| `openai-api-key` | `FULLSEND_OPENAI_API_KEY` (GitHub secret or masked GitLab CI/CD variable) | `--openai-api-key` |
| `openai-wif` | None required. `FULLSEND_GCP_PROJECT_ID` and `FULLSEND_GCP_WIF_PROVIDER` are written only when Vertex inputs are supplied, for Vertex sub-agents; `FULLSEND_GCP_REGION` follows the [region rules](#effective-infrastructure-values) | Optional `--vertex-project` / `--vertex-wif-provider`, or the declared equivalents |

- **A mix of methods.** A repo that lists several methods gets the credentials of each one, as in the table. Each method is validated on its own: a method's secrets must exist or be supplied, and supplying another method's inputs does not make up for them. A run can supply inputs for one method and reuse the existing secrets of the other. The GCP pair is required when the list includes `vertex-wif`. With only `openai-wif` and `openai-api-key` it stays optional. Only the fullsend-managed secrets that no listed method uses count as obsolete. For example, `[openai-api-key, vertex-wif]` keeps `FULLSEND_OPENAI_API_KEY` and the GCP pair, and `[vertex-wif, openai-wif]` makes only `FULLSEND_OPENAI_API_KEY` obsolete. A list with `openai-api-key` but not `openai-wif` is still rejected while OpenAI WIF identifiers remain (see below). With `openai-wif` also listed, the identifiers are expected, and the API key is stored but not used while they are set. On GitLab, a mix that includes `vertex-wif` applies the existing-provider options (`inference.wif_audience`, `inference.service_account`) and so needs an explicit WIF provider.

- **Per repo, before any write.** Every selected repo is validated against its own method before anything is written. A repo whose method's secrets are missing, with no inputs supplied for that method (by flags or declared configuration), fails with an error that names the repo and the parameters to supply. Inputs for one method are accepted when any selected repo uses it; repos with another method ignore them, so a mixed fleet can be installed in one run.
- **Reuse and replacement.** When no inputs are supplied for a method, existing secrets are reused unchanged, and re-running is a no-op (including while an initialization PR/MR is open). Supplied inputs, including a declared `inference.project`, replace the existing values on every run. On GitLab, an existing `FULLSEND_OPENAI_API_KEY` is reused only when it is a masked, protected environment variable (not a file-type variable) with the wildcard `*` environment scope; otherwise the repo fails without echoing the value, so repair the variable or supply `--openai-api-key` to replace it.
- **Shared organization secrets on GitHub.** `repos install` (including `--dry-run`) and `repos status` check each required credential's repository secret first. If it is absent, they check whether GitHub shares the organization Actions secret of the same name with this repository: `FULLSEND_OPENAI_API_KEY` for `openai-api-key`, `FULLSEND_GCP_PROJECT_ID` and `FULLSEND_GCP_WIF_PROVIDER` for `vertex-wif`, and `FULLSEND_INFERENCE_GATEWAY_API_KEY` for a gateway-only repo in the `api-key` mode. Grant access to the intended repositories and omit `--openai-api-key` (or, for `vertex-wif`, `--vertex-project` and a declared `inference.project`) to reuse the shared secrets without copying them. Supplying those inputs writes repository overrides. The optional GCP pair of an `openai-wif` repo without `vertex-wif` is checked at the repository level only. Shared secrets alone do not mark a repo as installed. Changing methods or uninstalling only removes repository secrets. Revoke shared access in GitHub.
- **GitHub secret access.** The [shared secret lookup](https://docs.github.com/en/rest/actions/secrets#list-repository-organization-secrets) reads names without values. It requires repository `Secrets: read` permission (`repo` scope for a classic token). If the lookup fails, Fullsend reports the error. If GitHub shares more than 100 organization secrets, only the [first 100 alphabetically](https://docs.github.com/en/actions/reference/security/secrets#limits-for-secrets) are usable by workflows.
- **No GCP lookups for OpenAI-only repos.** `openai-api-key` repos get no GCP secrets or region variable. The GCP project number is looked up only when a repo's project has no WIF provider from `--vertex-wif-provider` or a declared `inference.wif_provider`. The per-repo WIF provider derivation is unchanged.
- **Changing `inference.auth`.** Install writes the new credentials first. Only after every convergence step for the repo has succeeded does it delete the fullsend-managed secrets that no selected method uses (`FULLSEND_GCP_PROJECT_ID`/`FULLSEND_GCP_WIF_PROVIDER` or `FULLSEND_OPENAI_API_KEY`). If any write fails, the old credentials are kept. The cleanup is attempted on every run once the selected method is established, so a deletion that failed earlier is retried by the next run. GitLab's unprefixed `OPENAI_API_KEY` variable is never deleted.
- **`--openai-api-key` value.** Surrounding whitespace is trimmed. On GitLab the key must be storable as a masked CI/CD variable (at least 8 characters from `A-Z a-z 0-9 _ + = / @ : . ~ -`, no whitespace); otherwise the repo fails instead of the key being stored unmasked.
- **Dry run.** `--dry-run` lists the secrets that would be written or deleted, by name only. It reports credentials that would be kept when the replacement is not yet live or inherited-variable scopes cannot be verified. Values are never printed.
- **`openai-wif` identifiers.** An `openai-wif` repo needs a complete set of OpenAI WIF identifiers, resolved like the runtime: when any of the `FULLSEND_OPENAI_AUDIENCE`, `FULLSEND_OPENAI_IDENTITY_PROVIDER_ID` or `FULLSEND_OPENAI_SERVICE_ACCOUNT_ID` Actions variables is set (a repository variable wins over an organization variable of the same name, as in the workflow `vars` context), those three variables are the only source and must all be set. Otherwise `inference.openai` (`audience`, `identity_provider_id`, `service_account_id`) in `.fullsend/config.yaml` is used, each identifier falling back to `.fullsend/config.base.yaml`. The two sources are never mixed. Install accounts for the managed configuration and configuration preset it is about to deliver. A repo with no identifiers or a partial set fails before anything is written, with an error that names the missing identifiers (never their values). The reusable workflows must also forward these variables and must not require GCP secrets the repo will not have (`FULLSEND_GCP_PROJECT_ID` and `FULLSEND_GCP_WIF_PROVIDER`, unless the repo already has them or the install supplies them with `--vertex-project` or a declared `inference.project`). Non-vendored reusable workflows are read from the pinned `fullsend_ref`, or from the release-default ref when none is pinned; rendered shim and thin callers must grant `id-token: write` before installation can change variables, secrets, or scaffold files. Vendored reusable workflows are checked from the actual vendor source. An established installation with no ref or planned scaffold delivery must have compatible installed workflows. An unpinned OpenAI WIF installation converges its callers to the running release’s upstream ref, including migration from an existing `github setup` installation. Otherwise the install is rejected and an existing `FULLSEND_OPENAI_API_KEY` is kept.
- **`openai-api-key` and leftover identifiers.** An `openai-api-key` repo is rejected while OpenAI WIF identifiers are still configured for it (repository or organization variables, or an `inference.openai` block in `.fullsend/config.yaml` or `config.base.yaml`), because the runtime prefers WIF over the static key. Remove those user-owned variables or the configuration block before installing; install never deletes them. On GitLab, group and instance variables the caller cannot read (no group Owner or administrator access, or a personal namespace) cannot be verified and are not treated as errors, and a configuration block is ignored.
- **Switching to `openai-wif`.** `FULLSEND_OPENAI_API_KEY` is deleted only once a complete identifier set is live on the default branch. While the identifiers are still in an unmerged initialization PR, the key is kept, and a later run removes it. `FULLSEND_GCP_PROJECT_ID`, `FULLSEND_GCP_WIF_PROVIDER` and `FULLSEND_GCP_REGION` are never removed from an `openai-wif` repo, so Vertex sub-agents keep working.
- **`openai-wif` is GitHub only.** The token exchange needs a GitHub Actions OIDC token. Selecting `openai-wif` for a GitLab repo (on its entry, in the `gitlab` section, or inherited from `defaults`) is rejected before anything is written.
- **`--openai-api-key` is command-line only.** It is never written to `repos.yaml` and never logged.

#### GitLab: `FULLSEND_OPENAI_API_KEY` replaces `OPENAI_API_KEY` (breaking)

GitLab CI now reads the OpenAI key only from the `FULLSEND_OPENAI_API_KEY` CI/CD variable. The fullsend job maps it to `OPENAI_API_KEY` for `fullsend run`. There is no fallback: an unprefixed `OPENAI_API_KEY` CI/CD variable on its own no longer works and does not satisfy the install check or `repos status`, which reports `FULLSEND_OPENAI_API_KEY` as missing. Fullsend never deletes the unprefixed variable, not even on `repos uninstall`, because other jobs may use it. Running `fullsend run` locally still reads `OPENAI_API_KEY`.

To upgrade an `openai-api-key` GitLab project that used `OPENAI_API_KEY`:

1. Provision the prefixed variable. Either run `fullsend repos install group/project --openai-api-key "$KEY"`, or add a masked, protected `FULLSEND_OPENAI_API_KEY` CI/CD variable of type Variable (not File) in Settings → CI/CD → Variables.
2. Re-run `fullsend repos install` so the project gets the updated `.gitlab/ci/scripts/run-agent-job.sh`.
3. If no other job uses it, delete the old `OPENAI_API_KEY` variable yourself.

#### GitLab: comment body moved to `_normalized_event.transition.comment.body` (breaking)

The GitLab dispatch payload built by the poller and the webhook dispatcher no longer carries a top-level `note_body` field. The comment body now travels only at `_normalized_event.transition.comment.body`, and the scaffolded `.gitlab/ci/scripts/run-agent-job.sh` reads only that path for `/fs-fix` instructions and the retro comment. The old script and the new payload do not interoperate: `/fs-fix` runs dispatch successfully but start with no human instruction, and the retro agent receives an empty comment. Nothing reports an error, because the payload carries no version marker.

Upgrade the scaffold and the poller or webhook dispatcher CLI together:

1. Upgrade the `fullsend` CLI that runs the poller or webhook dispatcher. A pipeline that installs a floating version such as `FULLSEND_VERSION="latest"` picks up the new payload on its next run.
2. Re-run `fullsend repos install` for every GitLab project so each gets the updated `.gitlab/ci/scripts/run-agent-job.sh`.

The reverse skew behaves the same way: a new scaffold paired with an old poller finds no body at the canonical path and drops the instruction.

The payload's top-level `labels` key is form-dependent: the complete
`_normalized_event` form drops it (labels travel only at
`_normalized_event.state.labels`), while the comment-only fallback carries
the bounded top-level `labels` list.

A `/fs-*` command body is also no longer truncated to 800 characters in
transport. The dispatcher refuses to dispatch a command whose payload exceeds
the chunk budget instead of running the agent on a shortened instruction. Other
bodies, such as bot review notes, are now bounded to 270 characters (down from
the 800 of earlier releases), so less of a long review note reaches the agent;
the `[…truncated]` marker is appended when it is cut (see the normalized event
spec).

#### `runtime` and `allowed_remote_resources` moved into `config` (breaking)

`runtime` and `allowed_remote_resources` are no longer sibling keys under `defaults` or a repository entry. Loading a manifest that still uses `defaults.runtime`, `defaults.allowed_remote_resources`, or the repository-entry equivalents fails with an error naming the replacement path (for example `defaults.runtime is no longer supported; move it to defaults.config.runtime`). The old spellings are not migrated automatically and are not accepted as aliases. `repos install` no longer accepts `--runtime` or `--allowed-remote-resources`, and `repos set` rejects `defaults.runtime` and `defaults.allowed_remote_resources` with the replacement path; set `defaults.config.runtime` or `defaults.config.allowed_remote_resources` instead.

To upgrade, move each value under the matching `config` section, then re-run `fullsend repos install`:

```yaml
# Before (rejected)
defaults:
  runtime: pi
  allowed_remote_resources: []
github:
  repos:
    - name: acme/api
      runtime: claude

# After
defaults:
  config:
    runtime: pi
    allowed_remote_resources: []
github:
  repos:
    - name: acme/api
      config:
        runtime: claude
```

A repository-level `allowed_remote_resources` value now follows the per-repo config merge rule: a non-empty list is unioned with the prefixes inherited from `github.config` / `gitlab.config` and `defaults.config` (previously it replaced the defaults list). Because a repository can only add to inherited prefixes, it can no longer narrow them to a subset; only an explicit empty list (`allowed_remote_resources: []`) denies every remote resource.

#### Vertex flags renamed (breaking)

The Vertex AI credential inputs of `repos install` now carry a `vertex-` prefix. The old names were removed with no aliases, so passing them fails with `unknown flag`. Update scripts and CI jobs that invoke `repos install`:

| Removed | Replacement |
|---------|-------------|
| `--inference-project` | `--vertex-project` (or a declared `config.inference.project`) |
| `--inference-wif-provider` | `--vertex-wif-provider` (or a declared `config.inference.wif_provider`) |
| `--inference-region` | `config.inference.region` in `repos.yaml`. The interim `--vertex-region` flag was also removed; see [Removed configuration flags](#removed-configuration-flags-breaking) |

The validation, WIF provider derivation, and the `FULLSEND_GCP_*` secret and variable names are unchanged. `--openai-api-key` keeps its name; `--inference-auth` was removed in favor of the `inference.auth` manifest key. Other command groups (`github setup`, `admin install`, `inference`) keep their `--inference-*` flags.

### Jira polling

`repos install` converges Jira polling from each repo's effective Jira
discovery setting: the managed config from `repos.yaml` layered over its
`config_base` preset, resolved the same way the `jira-poll` driver resolves it
(see
[Config Reference](../reference/config-reference.md#trackerjira-connection-and-polling-settings)).
Discovery is enabled by `tracker.jira.poll.enabled: true`, which is
normalized in memory to the `jira` entity source, or by a Jira entity source
with `discovery` enabled (the default). Agent `entities` bindings do not
affect it: the `jira-poll` driver is an event poller that forwards each event,
except a comment, which starts no agent on Jira
([ADR 0096](../ADRs/0096-request-agents-on-jira-by-label-only.md)), to the
agents whose triggers accept it. The Jira site, project, and query are
read only from that configuration. No flag or environment variable supplies
them. Install does not rewrite the configuration: migrating `tracker` is a
separate, explicit step.

The default Jira credential flags and secret names below belong to the
default Jira connection, named `jira`. That is either an explicit
`connections.jira` or the connection translated from `tracker.jira`. A repo
whose enabled discovery uses any other Jira connection fails before any write.
Install does not provision credentials for that connection, and the
`jira-poll` driver does not yet select credentials for it.

- **Enabled (`poll.enabled: true`, or a Jira entity source with
  discovery enabled).** Install writes `--jira-token` as
  `FULLSEND_JIRA_TOKEN` and, when supplied, `--jira-email` as
  `FULLSEND_JIRA_EMAIL` (GitHub secrets or GitLab CI/CD variables). After that
  it ensures the Fullsend-owned Jira poll resources for the repo's forge.
  `--jira-token` or both client credentials are required when the repo has no
  Jira credentials yet. A repo missing credentials fails before anything is
  written. If you omit a flag on a later install, the existing secret is
  kept. If you supply it, the secret is replaced.
- **OAuth 2.0 client credentials.** An Atlassian service
  account's OAuth 2.0 credential can replace the token. Install writes
  `--jira-client-id` as `FULLSEND_JIRA_CLIENT_ID` and `--jira-client-secret`
  as `FULLSEND_JIRA_CLIENT_SECRET`. The two credential sets are mutually
  exclusive:
  - Supplying either client-credential flag removes an existing
    `FULLSEND_JIRA_TOKEN` and `FULLSEND_JIRA_EMAIL`.
  - Supplying `--jira-token` or `--jira-email` removes existing client
    credentials. The removal runs after the new secrets are written.
  - Flags from both sets in one run fail the repo before any write.
  - If both sets already exist and no flag selects one, the repo fails.
  - Both client credentials must exist or be supplied. An omitted flag keeps
    the existing secret, so `--jira-client-secret` alone rotates the secret.
  - GitHub stores both values as repository secrets. GitLab stores the
    client secret as a masked, protected CI/CD variable and requires it to
    meet GitLab's masking rules.
- **Upgrade behavior change (breaking).** Earlier releases ignored
  `tracker.jira.poll.enabled` at install time. A repo whose effective
  configuration (including one inherited from a `config_base` preset) already
  has `poll.enabled: true` now makes `repos install` fail for that repo, before
  any write, until `--jira-token` is supplied or `FULLSEND_JIRA_TOKEN` already
  exists. Re-runs, CI jobs, and scripted installs that previously succeeded
  need the flag added, for example
  `fullsend repos install --jira-token "$FULLSEND_JIRA_TOKEN"`. Setting
  `poll.enabled: false` also avoids the requirement.
- **Disabled (`poll.enabled: false`, or `poll`/`poll.enabled` omitted; or
  every Jira entity source sets `discovery: false`).** Install removes the Fullsend-owned Jira poll resources. `FULLSEND_JIRA_TOKEN`
  and `FULLSEND_JIRA_EMAIL` (or the client credentials) are left in place
  because other Jira consumers may still need them. `repos uninstall` deletes
  all four. On GitHub, disabling polling keeps `FULLSEND_DISPATCH_SECRET`.
  Uninstall deletes the GitHub signing key when it can verify that install
  created it and its timestamps still match.
- **GitLab job exposure.** GitLab injects project-wide CI/CD variables into
  every protected-branch job. The scaffolded webhook dispatcher job, and the
  poll job in slash and event mode, clear the Jira variables (token, email,
  and OAuth client credentials) before running other code. Only the Jira poll job and agent jobs keep them. Neither
  variable is added to the runner-secret bundle.
- **GitLab resources.** The poll job in the managed
  `.gitlab/ci/fullsend-poll.yml` runs the Jira poller
  (`fullsend poll --input-driver jira-poll --target-forge gitlab`) only in a
  pipeline started by the Fullsend-owned `fullsend jira poll` pipeline
  schedule. Install creates that schedule on the default branch when polling
  is enabled, runs it every five minutes (offset by one minute from the slash
  poll), and gives it no pipeline variables. A schedule with the wrong ref,
  cron, or timezone, or with pipeline variables, is replaced. Duplicates are
  deleted. A schedule you disabled stays disabled. Disabling or omitting
  polling deletes the schedule. Install never touches the slash and event
  poll schedules, other schedules, or your CI configuration for Jira polling.
  `repos uninstall` deletes the schedule with the other `fullsend` schedules.
- **GitLab schedule timing.** Install creates the schedule only after the
  default branch has a poll template and job script that run the Jira poller,
  and after `ci_pipeline_variables_minimum_override_role` is
  `no_one_allowed`. Until both hold, it reports that the schedule is
  deferred. On a first install or upgrade, merge the scaffold MR, then run
  `repos install` again to create the schedule.
- **GitHub poll workflow.** On GitHub the managed resource is the scheduled
  caller `.github/workflows/fullsend-poll-jira.yml`. It runs every five
  minutes and on manual dispatch. It calls `reusable-poll-jira-direct.yml`,
  which sends each record back to the caller as a signed `workflow_dispatch`
  event. The run checks it with `reusable-poll-jira.yml` and hands it to
  `reusable-dispatch.yml`. All three are pinned to the scaffold ref. If
  that ref lacks the direct poll workflow or the record check, install
  writes the matrix caller, which hands one dispatch matrix per cycle to
  `reusable-dispatch.yml`. For the direct caller,
  install writes the `FULLSEND_DISPATCH_SECRET` repository secret when the
  repository has none (32 random bytes as hex) and keeps an existing one;
  `--dry-run` reports it as `would add`. Uninstall keeps a pre-existing or
  manually rotated key. The poll job receives the selected token or OAuth
  credentials. For a direct caller you maintain, supply the signing secret
  to the poll and record-check jobs yourself.
  Install adds, updates, or removes the caller in the scaffold commit, so
  `--direct` and pull-request delivery apply to it as they do to the shim.
  When install manages the caller, it checks that its upstream ref contains
  `reusable-poll-jira.yml`. An older pin fails with no credential or workflow
  changes; upgrade the pin to a ref that includes the workflow.
  When the `jira` authorization entry reads a list with `groups_from` or
  `accounts_from`, the poll job also receives the
  `FULLSEND_JIRA_WRITE_GROUPS`, `FULLSEND_JIRA_WRITE_ACCOUNTS`,
  `FULLSEND_JIRA_TRIAGE_GROUPS`, or `FULLSEND_JIRA_TRIAGE_ACCOUNTS` secret it
  names. Install warns about any other name, which the caller cannot pass.
  It also warns when a poll workflow you maintain calls a reusable Jira poll
  workflow without passing a secret the entry names.
  You set these secrets
  yourself; install and uninstall never write or delete them. See
  [Keeping the lists out of the repository](../guides/user/jira-integration.md#keeping-the-lists-out-of-the-repository).
  Install changes the file only when it carries the
  `# fullsend-component: jira-poll` marker line. A workflow at that path
  without the marker, such as one copied from the Jira guide, is reported and
  left untouched, and so are other workflow files. `repos uninstall` removes
  the managed caller. See
  [Scheduled workflow](../guides/user/jira-integration.md#scheduled-workflow).
- **Validation.** When polling is enabled, `tracker.jira.base_url` and
  `tracker.jira.project` (or the Jira connection's `base_url` and the
  source's `projects`) must be set, or the repo fails before any write.
  Surrounding whitespace is trimmed from both flags. On GitLab the token must
  be storable as a masked CI/CD variable (at least 8 characters from
  `A-Z a-z 0-9 _ + = / @ : . ~ -`, no whitespace). An existing GitLab
  `FULLSEND_JIRA_TOKEN` is reused only when it is a masked, protected
  environment variable available to all environments. The same rules apply
  to `--jira-client-secret` and an existing `FULLSEND_JIRA_CLIENT_SECRET`.
  Supplying any Jira credential flag when no selected repo enables polling
  fails the run. When the `jira` authorization entry uses `groups_from` or
  `accounts_from` and `fullsend_ref` pins a release that predates them, the
  repo fails before any write, on GitHub and GitLab, with polling enabled or
  not. On GitHub with polling enabled, it also fails when a poll workflow you
  maintain calls a `reusable-poll-jira.yml` that predates them, unless the
  install is vendored. `repos status` reports the same errors.
- **Dry run.** `--dry-run` lists Jira secrets by name only and reports the
  poll-resource changes it would make.
- **Command-line only.** `--jira-token`, `--jira-email`, `--jira-client-id`,
  and `--jira-client-secret` are never written to `repos.yaml`, and the
  secret values are never logged.

### Trace signing keys

On GitHub, `repos install` provisions an Ed25519 key pair for signing
trace-context envelopes
([ADR 0154](../ADRs/0154-correlate-work-item-and-behaviour-scenario-traces.md)).
No fullsend code reads the signing key yet. For the whole lifecycle, see
[Trace Context Reference — Key lifecycle](../reference/trace-context.md#key-lifecycle).

- **What install writes.** The installation ID and the public key go in the
  repository's `repos.yaml` entry as
  [`config.trace_context`](../reference/config-reference.md#trace_context),
  and install renders them into the managed `.fullsend/config.yaml`. A
  repository covered only by a glob gets its own entry, copied from the glob,
  and install's output names the new entry and the glob. Later edits to the
  glob entry no longer apply to it, including a glob-level `fullsend_ref` pin,
  `kill_switch`, and role or resource restrictions: set such fleet-wide
  controls in `github.config`, `defaults.config` or `github.fullsend_ref`
  instead of on the glob. A copied entry keeps the values it copied, and they
  override those levels, so also delete a copied `fullsend_ref`, `kill_switch`,
  `roles` or `allowed_remote_resources` from each copied entry. The private
  key, a 32-byte seed in standard base64, goes in the
  `FULLSEND_TRACE_SIGNING_KEY` repository secret. Its key ID goes
  in the `FULLSEND_TRACE_SIGNING_KEY_ID` repository variable: GitHub never
  returns a secret's value, so the variable records which key the secret
  holds. Install writes `repos.yaml` before the secret and the variable, and
  writes them before it commits the managed configuration. On an existing
  install, the default branch trusts the new key only once that commit lands,
  by default when the install pull request merges.
- **When install writes a key.** A fresh install, one whose fullsend workflow
  is not on the default branch yet, gets an installation ID and a key pair. An
  existing install whose entry has no `trace_context` gets none from a plain
  run: its first run with `--rotate-trace-signing-key` provisions them. On
  later runs, install writes no key while the secret exists and the variable
  names the active key. When the secret is missing, or the variable is missing
  or names a retained key, install writes a new key pair, keeps the
  installation ID and moves the previous active key to `retained`. When the
  secret cannot hold the previous active key, install replaces that key
  instead and prints its key ID: when the variable names a retained key and
  the committed configuration does not list the active key, or when neither
  the variable nor the secret exists and no block of the installation is
  committed. This recovers an interrupted run, retried with the `repos.yaml`
  that run wrote, and a reinstall after `repos uninstall --uninstall-only`. A
  repository that install skips, such as one whose `.fullsend/config.yaml`
  needs adoption, gets no key.
- **Rotation.** `--rotate-trace-signing-key` writes a new key pair even when
  the install is healthy. The previous active key moves to `retained` unless,
  as above, the secret cannot hold it. Within an installation, install never
  removes a retained key. Enrolling a fully uninstalled repository again
  replaces the ended installation's block, keys included (see
  [`repos uninstall`](#repos-uninstall)).
- **Checks before any write.** Before it writes `repos.yaml` or any key,
  install compares each entry with the committed `.fullsend/config.yaml` and
  with `FULLSEND_TRACE_SIGNING_KEY_ID`. When they contradict it, install
  writes nothing for that repository, lists it as failed and converges the
  others (see
  [When install refuses an entry](../reference/trace-context.md#when-install-refuses-an-entry)).
  A `FULLSEND_TRACE_SIGNING_KEY_ID` value that is not 16 lowercase hex
  characters also fails the repository: delete the variable, then run install
  again. A failed read of either still stops the run, as in the other
  preflights, and so does `--rotate-trace-signing-key` with a read-only
  manifest, which cannot record the rotation the run asks for.
  Install cannot tell an older copy of `repos.yaml` from the one a run wrote
  when that run failed after deleting the variable, at the seed or variable
  write (a seed write that failed may still have landed), so keep and commit
  the `repos.yaml` such a run wrote, and retry with it.
- **Read-only manifest.** A manifest loaded from an HTTPS URL, read from a
  pipe or FIFO, or a local file without write permission or on a read-only
  file system cannot record a key. From such a manifest, a fresh install
  without `--rotate-trace-signing-key` goes ahead without keys and says so. A
  later run with the flag and a writable manifest provisions them. Any other
  key write fails that repository, and with `--rotate-trace-signing-key` the
  run stops before it writes any key.
- **Concurrent installs.** Just before it writes a key, install reads
  `FULLSEND_TRACE_SIGNING_KEY_ID` again. If that read fails, or the variable
  appeared, disappeared or changed since the run first read it, install writes
  no key and makes no commit for that repository, and fails it. GitHub
  installs take no lease, so this check misses an install or uninstall that
  writes after it. Overlapping runs can then leave the secret holding a key
  that the variable does not name, which install cannot see. Run one install
  of a repository at a time. `--rotate-trace-signing-key` writes a matching
  key.
- **Output.** Install and `--dry-run` name `FULLSEND_TRACE_SIGNING_KEY` and
  `FULLSEND_TRACE_SIGNING_KEY_ID`, and show the installation ID, the new key ID
  and the reason (fresh install, recovery or rotation) for each new key, and
  the key ID of an active key that a recovery replaces. They never show the
  seed. `--dry-run` writes nothing, and the IDs it shows belong to keys that
  it discards.
- **Uninstall and status.** On GitHub, `repos uninstall` deletes
  `FULLSEND_TRACE_SIGNING_KEY` and `FULLSEND_TRACE_SIGNING_KEY_ID` (see
  [`repos uninstall`](#repos-uninstall)), and `repos status` counts the
  variable as managed, not as an orphan. Status does not report a missing
  secret or variable.
- **GitLab.** Install writes no key and no `FULLSEND_TRACE_SIGNING_KEY_ID` on
  GitLab, even with `--rotate-trace-signing-key`, and prints that it does not
  provision them on GitLab yet.
- **Compatibility (breaking).** Fullsend v0.37.0 through v0.55.0 refuse a
  `repos.yaml` that contains `trace_context`, and earlier releases cannot read
  this manifest format. Releases from v0.56.0 without this change
  accept it but do not manage `FULLSEND_TRACE_SIGNING_KEY_ID`: their
  `repos status` reports the variable as orphan drift, and their
  `repos uninstall` leaves it, after which this release refuses the
  repository when you declare it again without keys, until you
  delete the variable or restore the entry's `trace_context`. Use a release
  with this change for every `repos` command on that manifest. Keep and commit
  the `repos.yaml` edits install makes: a later install from a copy without
  them fails that repository, except after a run that failed writing the
  seed or `FULLSEND_TRACE_SIGNING_KEY_ID`, when it replaces the key that run
  may have written without retaining it. If the copy with those edits is lost,
  rebuild the entry's `trace_context` from the block in the
  `.fullsend/config.yaml` that the last install committed (in its pull request
  until that merges). An entry that already declares `trace_context` by hand
  gets a new key pair on its first install with this release, as a recovery:
  install replaces `FULLSEND_TRACE_SIGNING_KEY` and moves the declared active
  key to `retained`, or replaces that key when neither the secret nor the
  variable exists and no block of this installation is committed. From a
  read-only manifest, that repository fails.

```bash
fullsend repos install acme/api --rotate-trace-signing-key
```

### GitLab runner tag overlap

In short: if the control runner tags would also let a job run on the agent
(sandbox) runners, `repos install` warns.

`repos install` warns when every entry in `gitlab.control_runner_tags` is also
in `gitlab.agent_runner_tags`. GitLab runs a job only on a runner that has all
of the job's tags, so when the control tags are a subset of the agent tags,
control-plane jobs (the polls and the dispatcher) can land on the sandbox runner
fleet. Every control job then pays the full sandbox setup, and agent jobs queue
behind polls. Point `control_runner_tags` at general-purpose runners or a
separate control fleet.

The check is a conservative heuristic. It compares only the configured tags and
cannot see the tags each runner is registered with. It assumes the sandbox
runners carry no tags beyond `agent_runner_tags`. A sandbox runner with extra
tags (for example `[shared, sandbox, general]`) could also take control jobs
when the control tags only partly overlap the agent tags, and no warning is
printed in that case.

A partial overlap does not warn. With control tags `[shared, general]` and agent
tags `[shared, sandbox]`, a control job needs a runner tagged both `shared` and
`general`, and the agent runners lack `general`. The warning names the control
tags.

The check is a warning, not an error, because some instances have no other
runner pool. Install continues either way. No overlap warning is printed when
either list is empty. An unset `control_runner_tags` renders `tags: []`
(untagged) and never inherits the agent tags. [`repos status`](#repos-status)
reports the same condition.

The overlap also decides the control jobs' image. Control jobs normally run the
slim `fullsend-control` image. When every `control_runner_tags` entry is also
in `agent_runner_tags`, `repos install` renders the full `fullsend-runner`
image for control jobs instead, because the sandbox runners accept only that
image. An unset
`control_runner_tags` does not count as an overlap, so those control jobs run
`fullsend-control`. See
[Runner image version](../guides/getting-started/configuring-gitlab.md#runner-image-version).

### GitLab control runner tags unset

`repos install` also warns when `gitlab.agent_runner_tags` is set but
`gitlab.control_runner_tags` is not. In that case the agent job keeps its tags,
but control-plane jobs (the polls and the dispatcher) render with `tags: []`
(untagged). On a runner fleet that is entirely tag-restricted with no untagged
pool, those jobs never start, or they land on a shared runner without fullsend
tooling. The agent job keeps working, so the failure is easy to miss. Set
`control_runner_tags` to the tag of the runners that should run control jobs:

```bash
fullsend repos set gitlab.control_runner_tags '[<control-runner-tag>]'
```

The check looks for a runner that can take untagged jobs, once per selected
GitLab project, and warns only when there is none:

1. It reads the project's `shared_runners_enabled` and `group_runners_enabled`
   settings (`GET /projects/:id`).
2. It lists the runners available to the project (`GET /projects/:id/runners`).
   It skips runners that are offline or paused, instance runners while shared
   runners are disabled, and group runners while group runners are disabled.
3. It reads each remaining runner (`GET /runners/:id`) until one has
   `run_untagged` set, and stops at the first.

If such a runner exists, nothing is printed for the project. If none exists,
the warning says that no runner available to that project accepts untagged
jobs, so the poll and dispatcher jobs will never start. If the lookup fails
(an API error or a 403), the warning falls back to the conditional text above,
printed once. The calls need only project Maintainer access. When no GitLab
project is selected, the conditional warning is printed without a lookup.

The check is a warning, not an error, because untagged control jobs are the
intended default on instances with a general-purpose untagged runner pool.
Install continues either way. [`repos status`](#repos-status) runs the same
check.

### Flags

Install flags supply only secrets and sensitive provisioning inputs, local vendoring artifacts, and controls for one run. None of their values is written to `repos.yaml`. Persistent settings live in the manifest; the flags that used to set them were removed (see [Removed configuration flags](#removed-configuration-flags-breaking)).

| Flag | Default | Description |
|------|---------|-------------|
| `-f`, `--manifest` | `repos.yaml` | Path or URL to repos.yaml manifest. The file must exist |
| `--changed-from` | | Path to an older version of `repos.yaml`. Selects only the repositories whose resolved configuration differs from that file, or that it does not declare; with positional arguments, only those in both. See [Selecting changed repositories](#selecting-changed-repositories) |
| `--dry-run` | `false` | Preview what would change without making modifications |
| `--json` | `false` | Write one JSON document with the outcome per repository to stdout, with or without `--dry-run`; progress goes to stderr. See [JSON output](#json-output) |
| `--scaffold-only` | `false` | [Propose a workflow upgrade from a fork](#upgrade-workflows-from-a-fork) for an existing GitHub installation. Incompatible with `--direct`, `--require-manifest-protection`, credentials (including `--gitlab-token`), rotation, schedule repair and vendoring flags |
| `--scaffold-fork` | | Existing GitHub fork (`owner/repo`) for one `--scaffold-only` target |
| `--direct` | `false` | Push scaffold directly to default branch (skip PR) |
| `--concurrency` | `4` | Max parallel operations (1-32) |
| `--force` | `false` | Allow scaffold ref downgrades |
| `--require-manifest-protection` | `false` | Refuse, before install's first write, a repository whose default branch rulesets the caller cannot bypass do not together protect with a required code owner review, at least one approving review, dismissal of stale approvals and approval of the most recent push, or whose default branch carries no current fullsend managed code owners entries (ADR 0101 privileged apply; GitHub only). A repository out of scope for the check — one that declares no `code_owners` or lives on a forge without rulesets — is skipped with a report line instead of failing the run; the GitLab trigger-account recovery of an interrupted bootstrap still runs first. See [Code owners and privileged apply](#code-owners-and-privileged-apply) |
| `--reactivate-schedules` | `false` | Reactivate required GitLab pipeline schedules that exist but are disabled (leave disabled by default so off-system polling setups are not silently reverted). A schedule the GitLab trigger account owns can be edited only by that account, so the trigger-account stage reactivates it by replacing it |
| `--vertex-project` | | GCP project ID for Vertex inference, written as the `FULLSEND_GCP_PROJECT_ID` secret. Optional when the effective configuration declares `inference.project`; a different value from the declared one fails that repo. See [Effective infrastructure values](#effective-infrastructure-values) |
| `--vertex-wif-provider` | | Full WIF provider resource name (`projects/{number}/locations/global/workloadIdentityPools/{pool}/providers/{id}`), written as the `FULLSEND_GCP_WIF_PROVIDER` secret instead of deriving per-repo providers. The project number is embedded in the path, so no lookup is needed. Optional when the effective configuration declares `inference.wif_provider`; a different value from the declared one fails that repo. Requires a project |
| `--openai-api-key` | | OpenAI API key written as `FULLSEND_OPENAI_API_KEY` to selected repos whose `inference.auth` is or includes `openai-api-key` (GitHub and GitLab). Command-line only: never written to `repos.yaml` and never logged. See [Inference credentials](#inference-credentials). |
| `--jira-token` | | Jira API token written as `FULLSEND_JIRA_TOKEN` to selected repos whose effective Jira discovery is enabled (`tracker.jira.poll.enabled: true`, or a Jira entity source with discovery enabled). Required when such a repo has neither token nor client credentials; if omitted, the existing secret is kept. Command-line only: never written to `repos.yaml` and never logged. See [Jira polling](#jira-polling). |
| `--jira-email` | | Optional Jira account email written as `FULLSEND_JIRA_EMAIL` to selected repos whose effective Jira discovery is enabled (`tracker.jira.poll.enabled: true`, or a Jira entity source with discovery enabled). If omitted, the existing secret is kept. Command-line only. See [Jira polling](#jira-polling). |
| `--jira-client-id` | | Atlassian service account OAuth 2.0 client ID written as `FULLSEND_JIRA_CLIENT_ID`, instead of `--jira-token`, to selected repos whose effective Jira discovery is enabled (`tracker.jira.poll.enabled: true`, or a Jira entity source with discovery enabled). If omitted, the existing secret is kept. Command-line only. See [Jira polling](#jira-polling). |
| `--jira-client-secret` | | Atlassian service account OAuth 2.0 client secret written as `FULLSEND_JIRA_CLIENT_SECRET`, instead of `--jira-token`. If omitted, the existing secret is kept. Command-line only: never written to `repos.yaml` and never logged. See [Jira polling](#jira-polling). |
| `--rotate-trace-signing-key` | `false` | Generate a new trace signing key pair for each selected GitHub repo: write the private key as `FULLSEND_TRACE_SIGNING_KEY`, record the public key as active in `repos.yaml`, and keep the previous key as retained unless the secret cannot hold it. On an existing install without `trace_context`, the first rotation provisions the keys. Needs a writable `repos.yaml`. GitLab repos get no key. See [Trace signing keys](#trace-signing-keys). |
| `--fullsend-binary` | | Path to a pre-built Linux fullsend binary to upload when vendoring instead of auto-resolving it from the resolved `fullsend_ref`. Valid only when at least one selected repo resolves `vendor: true`; otherwise install fails and points at `fullsend repos set defaults.vendor true` |
| `--fullsend-source` | | Path to a fullsend source checkout for vendored content and cross-compilation instead of auto-detecting or fetching from GitHub. Same `vendor: true` requirement as `--fullsend-binary` |
| `--gitlab-role-registry` | | Path to administrator GitLab role registry JSON (custom roles: credential references and policy, never secret values). Written as the protected unmasked `FULLSEND_GITLAB_ROLE_REGISTRY` variable. |
| `--gitlab-role-token` | | Administrator-provided GitLab role PAT (`role=token`, repeatable) for free-tier enrollment or a custom `own` credential. Values are never logged. |
| `--rotate-gitlab-roles` | `false` | Force-rotate GitLab role credentials even if they are not near expiry. Auto-rotation of expiring, expired, revoked, or unverified own-credential roles runs during every `repos install`. |
| `--rotate-gitlab-role` | | Rotate a specific GitLab role (repeatable). Default is all own-credential roles that are due. A `reuse` role follows its target. |
| `--rotate-gitlab-trigger-token` | `false` | Force-rotate the GitLab webhook fast-path pipeline trigger token (`FULLSEND_TRIGGER_TOKEN`). The webhook is updated to the new token first; the previous token is revoked afterwards. While the Poller is a managed project service account, the new token is created by a fresh Poller generation; rotation defers and keeps the existing compliant token while a superseded Poller generation has not finished retiring, or when the project is ineligible (see [Poller-owned trigger token](#poller-owned-trigger-token)). While the webhook uses the trigger account's token, this flag rotates nothing; use `--rotate-gitlab-trigger-account`. |
| `--rotate-gitlab-trigger-account` | `false` | Replace the GitLab trigger-only service account. Rotation creates a fresh generation (new account, deploy key, protected-branch push entry, and trigger token published to `FULLSEND_GITLAB_TRIGGER_ACCOUNT_TOKEN`) and retires the previous generation only after the replacement is published and the managed webhook cutover is verified. Needs a ready trigger account; otherwise install finishes it (see [Trigger-only service account](#trigger-only-service-account)). |

The `--gitlab-token` persistent flag (or `GITLAB_TOKEN`) supplies the GitLab credential; see [Global flags](#global-flags).

### JSON output

`--json` writes one JSON document to stdout, with or without `--dry-run`.
Every progress line that text output writes to stdout goes to stderr
instead, including the GitLab post-install stages and the Forgejo results
table, so `jq` and other parsers can read stdout as a single document. The
document is written also when the run fails; `success` is then `false` and
`error` holds the command's error. Exit codes and what install does are
unchanged. Without `--json`, the output is unchanged.

Here is a dry-run preview of a new installation with a shortened action list
and shortened key values.

```json
{
  "schema_version": 1,
  "dry_run": true,
  "success": true,
  "summary": {
    "installed": 1,
    "updated": 0,
    "already_current": 0,
    "skipped": 0,
    "failed": 0
  },
  "repos": [
    {
      "forge": "github",
      "owner": "acme",
      "name": "api",
      "outcome": "installed",
      "actions": [
        {
          "component": "all",
          "action": "add",
          "detail": "Would install (new)"
        },
        {
          "component": ".fullsend/config.yaml",
          "action": "add",
          "detail": "would write managed configuration as .fullsend/config.yaml"
        }
      ],
      "manifest_edits": [
        {
          "path": "github.repos[\"acme/api\"].config.trace_context",
          "value": {
            "installation_id": "0f1e2d3c4b5a69788796a5b4c3d2e1f0",
            "signing_key": {
              "secret": "FULLSEND_TRACE_SIGNING_KEY"
            },
            "verification_keys": {
              "active": "n56WnfOwn6kx..."
            }
          }
        },
        {
          "path": "github.repos[\"acme/api\"].config.tracker",
          "value": {
            "github": {
              "allowed_targets": {
                "repos": ["fullsend-ai/fullsend", "fullsend-ai/agents"]
              }
            }
          }
        }
      ]
    }
  ]
}
```

Without `--dry-run`, the same installation also reports
`"pull_request_url": "https://github.com/acme/api/pull/12"` for the pull
request that carries the scaffold commit.

| Field | Meaning |
|-------|---------|
| `schema_version` | Document version. `1` is the current schema |
| `dry_run` | `true` for a `--dry-run` preview. Outcomes and actions then describe what install would do |
| `success` | `true` when the process exits 0 |
| `error` | The command's error. Present only when `success` is `false` |
| `summary` | Count of `repos` entries per outcome |
| `repos` | One entry per repository the run reached. `[]` when the run stops before reaching any, for example on a manifest or selection error |
| `repos[].forge` | `github`, `gitlab`, or `forgejo`. Omitted if the manifest no longer resolves the repository |
| `repos[].instance` | The Forgejo instance alias. Present only for Forgejo. The same owner and name can exist on two instances, and this tells the entries apart |
| `repos[].owner`, `repos[].name` | The repository |
| `repos[].outcome` | `installed`, `updated` (drift repaired or refs upgraded), `already-current`, `skipped` (left out before convergence, for example when `.fullsend/config.yaml` needs adoption or install refused its trace signing keys), or `failed`. A repository that a later stage fails, such as GitLab post-install setup or role provisioning, is `failed` |
| `repos[].error` | Why the repository was skipped or failed |
| `repos[].actions[]` | Per-component actions: `component`, `action`, `detail`, and `current` and `new` where the run knows them. Omitted when there are none |
| `repos[].actions[].component` | For example `workflow`, `ref`, `var:<name>`, `secret:<name>`, `schedule:<name>`, or a file path. Not an enum |
| `repos[].actions[].detail` | Human-readable text. Its wording may change; do not parse it |
| `repos[].actions[].current`, `.new` | The value before and after the action. Only visible repository variables (`var:<name>`) include values. Both fields are omitted for masked or file-delivered variables and `FULLSEND_GCP_SERVICE_ACCOUNT`. New variables omit `current` |
| `repos[].pull_request_url` | The pull or merge request that carries the scaffold commit: the one install opened, or the open one it updated or found up to date. Omitted for a dry run, a direct commit (`--direct`), a repository with nothing to commit, and an existing request install cannot identify, for example when its listing fails |
| `repos[].manifest_edits[]` | The edits to this repository's `repos.yaml` entry that install made, or with `--dry-run` would make, in order: `path`, in the syntax [`repos set`](#repos-set) accepts, and the `value` set there. Install records a new installation's `trace_context` and a first install's tracker default. A repository that only a glob entry covered gets its own entry, reported as one edit of the whole entry. Omitted when there are none, and when the run stopped before it wrote `repos.yaml` |

For example, a change to a visible variable can include
`"component": "var:FULLSEND_APP_SET"`, `"action": "update"`,
`"current": "fullsend"` and `"new": "custom-set"`.

`action` takes one of these stable values:

| `action` | Meaning |
|----------|---------|
| `none` | The component matches; nothing to do |
| `add` | The component is created |
| `update` | The component is changed or rewritten |
| `upgrade` | The scaffold ref is upgraded |
| `delete` | An obsolete Fullsend-managed component, such as a retired secret, poll schedule or stale vendored asset, is deleted |
| `remove` | A credential secret of the other Jira credential set is removed, because the run writes the configured set |
| `orphan` | A file or variable on the forge is no longer in the managed set; reported, not deleted |
| `pending` | Outstanding work that a later run finishes, such as removing stale vendored assets |
| `error` | The action failed or could not be planned; `detail` says why |
| `adoption-required` | `.fullsend/config.yaml` lacks the ownership marker and was left untouched (ADR-0122) |
| `safety-rejected` | The managed configuration would relax a safety setting and was not written |

These component names let a dry-run consumer report prerequisites without
parsing an error message.

- **`missing-secret:NAME`** with action `error` means the probe confirmed
  a required inference secret was absent and the run had no input for it.
  A failed lookup does not establish absence.
- **`prerequisite:cli-version`** with action `pending` means the CLI release
  is older than the repository's effective `fullsend_ref`.
- **`prerequisite:cli-version-unknown`** with action `pending` means
  `fullsend_ref` is a semantic version but the CLI has no comparable
  version, as can happen with a development build. Repeat the dry run
  with a released CLI to check the requirement.

A branch or commit SHA in `fullsend_ref` gives no version ordering, so
neither version prerequisite applies. The outcome describes repository
changes. A successful plan can report `already-current` and still list a
pending CLI check or upgrade. Check prerequisites before applying the plan.

Install reports secrets by name and never prints the trace signing seed.
A `trace_context` edit holds the installation ID, the public verification
keys and the name of the signing key secret.
It masks known credentials from `--openai-api-key`, `--jira-token`,
`--jira-client-secret`, `--gitlab-role-token` and `--gitlab-token`. It also
masks `GH_TOKEN`, `GITHUB_TOKEN`, `FORGEJO_TOKEN`, `GITLAB_TOKEN`,
`OPENAI_API_KEY`, `JIRA_TOKEN`, `FULLSEND_JIRA_TOKEN`, `JIRA_CLIENT_SECRET`
and `FULLSEND_JIRA_CLIENT_SECRET`. When install authenticates through
`gh auth token` or a Forgejo instance's environment variable or OAuth
login, it masks the token used by that client too. Free-form fields
use `[REDACTED]` for these values, including literal,
query-escaped and path-escaped forms. A remote error can contain sensitive
data that install does not know about. Review errors before sharing a report.

GitHub, GitLab and Forgejo entries have the same shape. Some fields are not
filled yet:

- Forgejo install does not report per-component actions, pull requests or
  manifest edits, so Forgejo entries have no `actions`, `pull_request_url`
  or `manifest_edits`.
- `manifest_edits` lists only edits to a repository's own entry. Edits to
  the whole manifest appear only on stderr: converting the legacy tracker
  configuration, and writing `fullsend_ref` to the `github` or `gitlab`
  section after a first install.

The document matches [`repos-install.schema.json`](repos-install.schema.json).
Consumers can validate stdout against that file. The schema sets
`additionalProperties` to `false`, so unknown fields are errors. Adding,
removing, or renaming a field, adding an `action` or `outcome` value, or
changing a type is an incompatible change: bump `schema_version` and update
the schema in the same change. New `component` values may appear without a
bump.

### Vendoring

`vendor: true` (under `defaults` or on a repository entry) copies the fullsend binary, reusable workflows, actions, and agent content into each repository for offline CI. By default the binary is auto-resolved from the repository's resolved `fullsend_ref`; `--fullsend-binary` and `--fullsend-source` provide it from local files for that run only. GitLab vendor mode is rejected. Enable vendoring with `fullsend repos set defaults.vendor true`, or per repository with `fullsend repos set 'github.repos["acme/api"].vendor' true`.

#### Turning vendoring off

To stop vendoring, set `vendor: false` in `repos.yaml`, under `defaults` or on a repository entry. The usual precedence applies: an explicit entry overrides a glob that covers the same repository. For example, run `fullsend repos set 'github.repos["acme/api"].vendor' false`, then run `repos install`. Install has no flag that overrides this setting.

When a GitHub repository resolves `vendor: false`, install removes the assets an earlier vendored install left behind. Those deletions go into the same scaffold commit as the other changes, whether that commit lands directly or through a pull request. Install deletes only files that fullsend is known to have shipped. The vendor manifest is repository content that anyone can edit, so listing a path in it never makes the path deletable on its own:

- **Vendor manifest present.** If `.fullsend/vendor-manifest.yaml` exists, install removes only the entries it lists that are also on fullsend's list of shipped files: files of the `.defaults/` mirror (also under `.fullsend/.defaults/`) from the current embedded layout or from an explicit list of paths earlier fullsend versions shipped, fullsend's reusable workflow files (`.github/workflows/reusable-dispatch.yml` and similar), the binary at `.fullsend/bin/fullsend`, and the manifest itself. Any other entry the manifest lists is kept and counted in the output, without its name. This covers a file you created under `.defaults/` or `.fullsend/.defaults/`, even in a directory fullsend uses, as well as `.fullsend/config.yaml`, `.fullsend/config.base.yaml`, custom actions or workflows, and a root `action.yml`.
- **Binary only.** If there is no manifest but `.fullsend/bin/fullsend` exists, install removes only the binary, the files of the current embedded `.defaults/` layout, and fullsend's reusable workflow files. It never removes a root `action.yml` or files under `.github/actions/` or `.github/scripts/`.
- **Neither present.** If there is no manifest and no binary, install removes nothing.
- **Errors.** A malformed or untrusted vendor manifest, a failed read, or a repository tree too large to list fails the repository before anything is written.

Vendored callers run fullsend's reusable workflows from local `./.github/workflows/reusable-*.yml` targets. Before deleting those files, install rewrites fullsend's own callers (the shim and the thin callers) in the same commit so they reference `<fullsend_repo>/.github/workflows/<name>@<ref>` (`fullsend-ai/fullsend` unless [`github.fullsend_repo`](#reusable-workflow-source) is set). Install then checks every resulting workflow in `.github/workflows/`, including workflows you wrote. If any of them still calls a local reusable workflow that would be removed, install keeps all the stale assets and reports a `pending` action that names the workflow. This happens with a custom caller. It also happens when neither the manifest's `fullsend_ref` nor a release build supplies a ref to render fullsend's callers. To clear it, set `fullsend_ref`, use a release build, or point the custom caller at the upstream reusable workflow, then re-run install.

On an established installation, install reads the stale assets, reads the workflows that might call the local targets, renders fullsend's callers and plans the cleanup before it writes any variable or secret. If any of those steps fails, the repository fails with no variable, secret, or scaffold writes. The same plan is then used for the scaffold commit, so a live install, `--dry-run` and `repos status` reach the same decision. This ordering applies to repositories with stale vendored assets. Install still stops a repository before any write to it when it needs adoption of a managed configuration or rejects a configuration for safety.

`--dry-run` previews the exact files to remove and rewrite without writing anything. [`repos status`](#repos-status) reports the same pending cleanup as drift on `vendored-assets`, including for partial installations. After the cleanup lands, a repeat install and `repos status` report nothing for vendored assets. GitLab repositories are not affected.

### Reusable workflow source

`github.fullsend_repo` (in the `github` section, or on a GitHub entry, where `none` resets it) names the `owner/repo` that hosts the reusable workflows non-vendored GitHub callers reference. It defaults to `fullsend-ai/fullsend`. Set it with, for example, `fullsend repos set github.fullsend_repo myorg/fullsend-fork`. It is GitHub-only and must be a GitHub `owner/repo`.

- Install writes the shim, the thin callers and the Jira poll caller as `<fullsend_repo>/.github/workflows/<name>@<ref>`. Vendored callers keep their local targets.
- `fullsend_ref` is resolved against `fullsend_repo`, and a pinned ref's scaffold templates (and the [configuration schema](#configuration-schema-of-a-pinned-ref) it declares) are read from it. The ref must exist there.
- Install, `--dry-run` and `repos status` read the installed callers' ref whether they name `fullsend-ai/fullsend` or `fullsend_repo`. A caller that names a different repository is content drift, and install rewrites it to `fullsend_repo`.
- The mint accepts token requests from workflows outside `fullsend-ai/fullsend` only when their repository is in its workflow-host allow-list, which `repos.yaml` does not manage. Add a custom source with [`fullsend mint workflow-host add`](mint.md#mint-workflow-host) when its workflows request mint-issued credentials.

See [Reusable workflow source](../guides/getting-started/repo-management.md#reusable-workflow-source) in the repository management guide.

### GitLab role credentials

For GitLab repos, `repos install` provisions the built-in Poller, Analyst, and Coder role credentials (`FULLSEND_GITLAB_*_TOKEN`) and any registered custom roles. Runtime and CI routing always select the registered role credential and fail closed if it is missing; the legacy `FULLSEND_FORGE_TOKEN` is never used, and there is no migration gate. Install does not remove a leftover legacy shared secret or revoke the `fullsend-bot` project token — a repository installed before the role-only rollout requires manual cleanup of those. Custom roles are registered with `--gitlab-role-registry`; a custom role may reuse another registered credential or enroll its own token via `--gitlab-role-token`. The same `repos install` run rotates any own-credential role whose project access token is expiring, expired, revoked, or unverified. `--rotate-gitlab-roles` force-rotates every own-credential role; `--rotate-gitlab-role=poller` limits the run to one role. A failed rotation leaves the previous secret in place. `repos install` exits non-zero when any role credential rotation fails (reporting `GitLab role rotation incomplete: N role credential(s) pending`), when the project-token inventory is unavailable for a forced or role-filtered rotation or when `--gitlab-role-token` replacements are supplied, and when reconciling the Poller's elevated access fails; rerun the install after resolving the reported cause. There is no public rollback to the shared token. See [gitlab-role-credentials.md](../contributing/gitlab-role-credentials.md) and [Configuring GitLab § Role identity model and credential lifecycle](../guides/getting-started/configuring-gitlab.md#role-identity-model-and-credential-lifecycle). Developer is sufficient because poller state lives on dedicated unprotected branches rather than Maintainer-only CI/CD variables. Creating project access tokens requires GitLab Premium or Ultimate on gitlab.com; self-managed instances, including Community Edition, can create them without a paid tier. The token expiry is computed in UTC so a local-timezone date cannot produce a token that GitLab already considers expired (`active: false`).

For GitLab repos, `repos install` also provisions the
[ADR 0125](../ADRs/0125-gitlab-hybrid-webhook-poller-dispatch.md) webhook fast
path: a pipeline trigger token (`FULLSEND_TRIGGER_TOKEN`) and webhook secret
(`FULLSEND_WEBHOOK_SECRET`), both stored as protected, masked CI/CD variables,
plus a project webhook for merge request and comment events, and for issue
events unless both triage and code are explicitly disabled
([Which events the webhook subscribes to](../guides/getting-started/configuring-gitlab.md#which-events-the-webhook-subscribes-to)),
that triggers a pipeline on the protected default branch. Install also writes
the Poller and Analyst user IDs to the protected `FULLSEND_GITLAB_BOT_USER_IDS`
variable on every run, which lets the dispatcher job end early for comments
those accounts wrote. The step is deferred (and
reported) until the dispatcher is on the default branch, that branch is
protected, and `ci_pipeline_variables_minimum_override_role=no_one_allowed` is
verified. The polling schedules stay in place as the backstop: they keep
dispatching while the fast path is deferred or disabled, and they recover events
whose webhook delivery is missed. See
[Least-privilege dispatch contract](../guides/getting-started/configuring-gitlab.md#least-privilege-dispatch-contract)
for how both paths dispatch at Developer level with typed inputs. The step is
also deferred when a project, group, or instance-level CI/CD variable redefines
a predefined variable the trigger-pipeline checks rely on (such as
`CI_PIPELINE_SOURCE` or `CI_COMMIT_REF_PROTECTED`). Listing instance-level
variables needs administrator access and listing group variables needs group
Owner access. Every scope the installing credential can read is checked. A scope
that answers forbidden is unverified, not unsafe: it neither defers a new fast
path nor revokes an existing one, so a project Maintainer can enable the fast
path without administrator or group Owner access. Other listing errors still
fail the step. Fullsend does not verify unreadable scopes, so it trusts instance
administrators and group Owners not to override those variables, either at
install time or later. See
[Inherited CI/CD variable trust](../guides/getting-started/configuring-gitlab.md#inherited-cicd-variable-trust)
for this assumption and its failure mode. Re-runs are no-ops when everything is
in place and repair a missing or drifted webhook or token.
`--rotate-gitlab-trigger-token` mints a new token, updates the webhook, and then
revokes the old token. While the trigger account's dispatch activation is
recorded (the account route), the webhook instead embeds
`FULLSEND_GITLAB_TRIGGER_ACCOUNT_TOKEN`, `FULLSEND_TRIGGER_TOKEN` and the
Poller-owned webhook trigger are retired, `--rotate-gitlab-trigger-token`
rotates nothing, and `--rotate-gitlab-trigger-account` rotates the credential
the webhook uses. Token, secret, and webhook URL values are never printed. The
fast-path provisioning and safety-reconciliation steps run under the
`FULLSEND_GITLAB_INSTALL_LEASE` project lease; when it cannot be taken they
change nothing and report the step as deferred together with an error (see
[Upgrade compatibility](#upgrade-compatibility)).

Project-wide trigger safety failures remove the published account token and
revoke its owned triggers through the ledger. This applies to any existing
trigger account that has published a credential, whether or not dispatch
activation is recorded, and on both the early containment and the install and
rotation paths, not only to an account on the webhook route. When containment
succeeds, `repos install` continues and the later stages defer, with the
account route inactive. When any removal or revocation fails, `repos install`
reports `GitLab trigger account recovery failed` with every error joined,
marks the repository as failed, skips its later stages, and exits non-zero.
`repos status` does not evaluate the project-wide safety invariants itself; it
reports the result of a containment as drift (the published trigger token was
removed or revoked) until `repos install` publishes a replacement. The
account lifecycle does not publish a replacement until those checks pass. If a
Poller role stage fails, a requested trigger-account rotation waits so the
existing webhook is not left pointing at a revoked token. When the account
route is active, the installer still provisions or converges the account's
webhook in that same run: it creates a missing webhook and its secret from
scratch, and repairs a stale one, on the trigger account's token. It never
creates a webhook or trigger on the Poller route while the Poller stage has
failed. The poller,
dispatcher, and agent job scripts unset both trigger-token variables before
running, and `fullsend run` excludes them from harness expansion.

Install-time administration and runtime access are separate. Creating webhooks and trigger tokens requires a Maintainer (or Owner) credential, which `repos install` uses only transiently to provision and revoke resources; it never becomes a runtime identity. A pipeline trigger token runs pipelines with the permissions of the user who owns it, so the token is a persistent runtime credential and must not be owned above Developer. After minting a token, and whenever an existing managed token is reused or converged, `repos install` looks up the owner's effective project role (including group-inherited membership). A token whose owner is a Maintainer or Owner, or whose owner cannot be identified or looked up, is rejected: the token is revoked, the managed webhook is removed, the reason is reported, and the fast path stays disabled while the polling schedules continue. When the owner is only rejected (not unverifiable) and cleanup succeeds, this is a nonfatal deferral rather than a failed repository; owner-lookup and cleanup failures are still reported as errors. On the Poller-owned route, an owner at Developer level must also hold user-level push or merge access to the protected default branch, or the fast path is deferred. The trigger-only account route instead uses its recorded deploy-key push grant. Webhook teardown and revocation attempt every cleanup whose ownership can be established, even when variable, token-scope, or webhook discovery fails, and report all failures together. GitLab binds a trigger token to the user who creates it and only Maintainers can create one, so a fast path whose token would be owned by the installing Maintainer is blocked by this runtime privilege requirement rather than worked around by raising the poller, dispatcher, or agent credentials. The runtime role credentials stay Developer-level, `ci_pipeline_variables_minimum_override_role` stays `no_one_allowed`, and dispatch continues to use typed inputs.

Developer (30) access also depends on the default branch's protection settings: the poller creates pipelines via the API (`CreatePipeline`), which requires merge or push access to the protected default branch (see [ADR 0067](../ADRs/0067-gitlab-cron-polling-event-dispatch.md)). GitLab's default "Protected" preset grants Developers merge access, so this works out of the box. When a repo restricts both merge and push to Maintainers (or otherwise excludes Developer), `repos install` grants the Poller's identity — its project service account or project-access-token user (`fullsend-poller`), or the owner of a supplied Poller credential — merge access, not push, on the protected default branch so the poller can create pipelines without widening Developer-class merge policy. If that grant is not possible (no poller token user id, or the GitLab API rejects the protection update), install fails closed with a remediation error instead of leaving dispatch silently broken. `repos status` reports `protected-ref-pipeline` drift when that access is later removed or tightened. If the permission gap reappears anyway, a `CreatePipeline` 403 now fails the poll cycle after persisting retry state (the event is retried, then dropped after three failures) rather than reporting a healthy cycle with nothing dispatched.

Install and converge also provision `FULLSEND_DISPATCH_SECRET` (a masked, protected CI/CD variable used to HMAC-sign dispatch variables and poller state) and create two unprotected poll-state branches (`fullsend-poll-state-slash` and `fullsend-poll-state-events`) holding an initial signed `state.json`. Each missing branch is seeded with an empty signed baseline (the events branch also records an initial issue-open recovery cutoff timestamp). Already-written branch state is left untouched. The retired `FULLSEND_LAST_POLL_AT_*` / `FULLSEND_LABEL_STATE` / `FULLSEND_DISPATCHED_KEYS_*` / `FULLSEND_FAILED_KEYS_*` CI/CD variables are no longer migrated: install and converge neither read nor delete them, the orphan detector treats them as known-retired (no warnings), and uninstall deletes any leftovers. Before any write, `repos install` (including `--dry-run`) reads the project's push rule branch name regex (**Settings > Repository > Push rules > Branch name**) and refuses the installation when it rejects `fullsend-poll-state-slash` or `fullsend-poll-state-events` and that branch does not already hold `state.json`; the error names the regex and the branches to allow. The check is skipped when the push rule cannot be read (for example on editions without push rules, or without permission to read it) or when the regex does not compile.

On free-tier or Community Edition instances where project access tokens are not available, enroll each required role with a personal access token using `--gitlab-role-token`. Declare the project in `repos.yaml` first (`fullsend repos set gitlab.url <url>`, then `fullsend repos set 'gitlab.repos["group/project"]' '{}'`):

```bash
fullsend repos install group/project --gitlab-role-token poller=glpat-xxxxxxxxxxxx --gitlab-role-token analyst=glpat-yyyyyyyyyyyy --gitlab-role-token coder=glpat-zzzzzzzzzzzz
```

Project paths can include nested groups (e.g., `group/subgroup/project`):

```bash
fullsend repos install group/subgroup/project --gitlab-role-token poller=glpat-xxxxxxxxxxxx --gitlab-role-token analyst=glpat-yyyyyyyyyyyy --gitlab-role-token coder=glpat-zzzzzzzzzzzz
```

### GitLab project service-account lifecycle

> **Status: active.** `repos install`, rotation, `repos status` and
> `repos uninstall` manage GitLab role identities as project service accounts
> ([#8242](https://github.com/fullsend-ai/fullsend/issues/8242)), and write
> rotation state in the versioned format described in
> [Upgrade compatibility](#upgrade-compatibility). Every operator who runs
> install or converge against a project must use a CLI with this change. The
> live fresh-identity Poller handoff
> ([#8243](https://github.com/fullsend-ai/fullsend/issues/8243)) activates the
> webhook fast path where the project is eligible. Ineligible or ambiguous
> projects defer, and cron polling stays the dispatch path.

#### Install and reconciliation

On supported GitLab instances, normal install replaces positively identified
fullsend-managed legacy role tokens with project service-account credentials.
It verifies each replacement before publishing it and retains outgoing tokens
for the normal rotation grace period. Administrator-supplied credentials are
preserved; no separate migration command is required.

A supplied token must satisfy the same policy as a credential fullsend mints
for the role, checked by authenticating with it before anything is recorded or
published: it must be active and unrevoked, carry the role's token name (for
example `fullsend-coder`) and exactly the `api` scope, and have an expiry that
has not passed and is no later than one year from today (UTC). Its owner must
also hold exactly effective Developer access on the target project, including
inherited group membership, as the owner of a minted replacement does. A token
that fails the policy or the access check, or that cannot be authenticated or
verified (for example a revoked token, a 401 response or a GitLab outage), is
rejected with a per-role failure before any enrollment is recorded or secret is
published, and the installed credential and its recorded provenance are left in
place. A supplied credential the project inventory cannot
list (a personal access token) is authenticated with its installed value on
every unforced install or rotation: one that still authenticates and has not
expired, and whose owner still holds exactly Developer access, is retained; one
that is revoked, expired or empty is replaced as described above; and one that
cannot be verified (for example a GitLab outage, or an owner whose access has
since been elevated or cannot be read) is left untouched and reported as a role
failure or status drift to retry. A supplied Poller credential must also let its
owner create pipelines on the protected default branch: enrollment establishes
and rereads that access before publishing, and install and status include the
supplied Poller's owner in their protected-branch pipeline-access checks.

Passing `--gitlab-role-token <role>=<token>` for a role that has a recorded
managed credential takes priority over automatic service-account convergence.
Install skips the managed replacement for that role and enrolls the supplied
token over the managed credential, even when the managed credential is still
fresh. You do not need to delete the variable or force a rotation first. This
applies only to roles inside the `--rotate-gitlab-role` filter (expanded through
credential reuse); a supplied token for a role the filter excludes is not
processed. The unknown-provenance case below differs: there the supplied token
alone does not re-adopt the installed credential.

Enrolling a supplied token does not retire the role's earlier managed
credentials. Tokens that rotation state still tracks stay recorded, and they
remain usable until they expire or you revoke them; no later install revokes
them automatically while the supplied credential stays enrolled. Revoke any you
no longer want by hand. Enrollment also recovers a role whose recorded managed
service account no longer exists (for example, someone deleted it): when the
complete account inventory positively shows the account is absent, install
enrolls the supplied token instead of failing, and later installs and forced
rotations are not blocked by the missing account. An account inventory that
cannot be read still fails closed.

Install provisions project service-account PATs where supported; legacy project
access tokens are a fallback and require GitLab Premium or Ultimate on
gitlab.com; self-managed instances, including Community Edition, can create them
without a paid tier. The same
`repos install` run rotates any own-credential role whose service-account PAT or
legacy project access token is expiring, expired, revoked, or unverified. A
failed replacement validation leaves the previous secret in place. If a managed
account cannot be restored to verified Developer access, its managed PATs are
contained and only a secret attributed to that account is removed. When neither
project service-account PATs nor legacy project access tokens are available,
enroll each required role with a personal access token using
`--gitlab-role-token`, as shown above.

Reinstall reconciles each positively owned, non-supplied role account to direct
Developer membership and verifies effective Developer access before retaining
its credential. Inherited higher access or failed verification fails
provisioning. For positively owned, non-supplied accounts, failed membership
verification also revokes and verifies managed role PATs on a bounded cleanup
context independent of cancellation. The installed secret is removed only after
attributing it to that account; ownership records remain for retry. Unmanaged
credentials and incomplete containment require administrator recovery.

When the default branch excludes Developer from merge and push, the
protected-branch merge grant described above goes to the Poller service-account
user, or to the project-access-token user on the fallback path. An enrolled
supplied Poller's owner receives the same grant after its enrollment is
recorded and before its credential is published. If enrollment then fails (the
access reread or the publication fails), the install rolls back the grant it
added. GitLab identifies each protected-branch entry by its own ID, so only the
entry that did not exist before enrollment is removed, by that ID; the owner's
user ID is never used to remove access and an entry that existed before
enrollment (such as an administrator's grant) is never touched. Removal runs on a
bounded context that survives a cancelled run. A grant is kept, and reported in
the run diagnostics, when it cannot be safely removed: the access could not be
read before or after the failure, the entry carries no ID, removal fails, or the
credential write may have been committed and the installed credential still needs
the access. Remove a reported grant in **Settings → Repository → Protected
branches** if the credential will not be enrolled. A grant that existed before
enrollment is never reported.

Legacy GitLab role tokens without explicit creation records are preserved during
service-account convergence, grace cleanup, and uninstall. A matching token name
or a historical distribution record does not prove ownership. Install reports
manual recovery or explicit supplied-credential enrollment when creation
provenance is unverified. Version 2 rotation state stores positively created
token IDs in `created_token_ids`; older state without those records does not
authorize destructive legacy-token cleanup.

#### Re-adopting a role credential of unknown provenance

Install is fail-static for an installed role credential that rotation state
does not record (for example, one installed before rotation state existed). It
leaves every credential untouched and reports that supplied credential
ownership is unresolved, or that the credential should be re-enrolled with
`--gitlab-role-token`. While such a credential is installed, project-wide
account exclusions cannot be resolved, so service-account convergence and
rotation stop for the whole project, not only for that role. Install never
duplicates, revokes or adopts the credential on its own.

To re-adopt it, for **every** role reported in the same run:

1. In **Settings → CI/CD → Variables**, remove the role's credential variable
   (`FULLSEND_GITLAB_POLLER_TOKEN`, `FULLSEND_GITLAB_ANALYST_TOKEN`,
   `FULLSEND_GITLAB_CODER_TOKEN`, or `FULLSEND_GITLAB_ROLE_<NAME>_TOKEN`).
   Running jobs keep the copy they already hold.
2. Re-run `fullsend repos install`:
   - to keep the same credential, pass it once with
     `--gitlab-role-token <role>=<token>`. Install records it as
     administrator-supplied, and rotation manages its lifecycle from then on.
   - or, to let fullsend take over, omit it. Install provisions a managed
     service-account credential. The previous token is not recorded as
     fullsend-created, so it is never revoked automatically: revoke it
     manually once in-flight jobs have finished.

Passing `--gitlab-role-token` while the old variable is still installed does
not re-adopt it, because provisioning keeps present credentials and rotation
stops at the unresolved exclusions first.

#### Recovering a supplied credential recorded without an owner

Enrolling or rotating to an administrator-supplied credential records its owner
by authenticating with it. When that lookup fails, the role is recorded as
supplied without an owner, and the same state is kept when storing a replacement
fails after GitLab may already have accepted it. While the installed credential
authenticates, the next install or rotation attributes and records the owner
itself. If it expires, is revoked, or its variable is removed first, install and
rotation stop for the whole project with a failure that says so, and passing
`--gitlab-role-token` again does **not** recover: the project-wide exclusions
are resolved before any provided credential is processed. To recover:

1. In **Settings → CI/CD → Variables**, set the role's credential variable
   (`FULLSEND_GITLAB_POLLER_TOKEN`, `FULLSEND_GITLAB_ANALYST_TOKEN`,
   `FULLSEND_GITLAB_CODER_TOKEN`, or `FULLSEND_GITLAB_ROLE_<NAME>_TOKEN`) by
   hand to a working credential of the account that should own it.
2. Re-run `fullsend repos install`. Attribution authenticates with the
   installed credential and records its owner.
3. If the failed write was an ambiguous replacement, attribution proves
   ownership, not that publication completed, so automatic replacement stays
   held. Re-enroll with `--gitlab-role-token` or force a rotation with
   `--rotate-gitlab-roles`; either runs even though install reports the hold,
   and the normal lifecycle resumes afterwards.

<a id="poller-owned-trigger-token-deferred"></a>

#### Poller-owned trigger token

> **Poller elevation safety:** Re-elevating a Poller identity that ever held a
> distributed runtime credential requires a verified server-side guarantee
> that requests accepted before credential revocation, including asynchronous
> credential and job creation, have finished. The current GitLab adapter
> cannot establish that guarantee, so it never re-elevates the current Poller
> and creates new triggers through a fresh Poller generation instead. Polling
> continues with Developer credentials; compliant existing triggers can still
> be reused. Revocation and empty resource inventories alone do not prove that
> requests have drained.

GitLab binds a trigger token to the user who creates it and only Maintainers
can create one. Install therefore creates the token as a fresh
replacement Poller service account that has never held a distributed runtime
credential, rather than the installing Maintainer or the current Poller
([#8243](https://github.com/fullsend-ai/fullsend/issues/8243)).
Neither of those owns the token, and the current Poller is never elevated.
Install records the replacement account in
`FULLSEND_GITLAB_POLLER_GENERATIONS`, creates an installer-only bootstrap
credential for it, grants it Maintainer only for the create call, restores
Developer and verifies it, and revokes the bootstrap credential. It then
records that the trigger may be distributed, stores the trigger secret, and
creates or updates the webhook. Only after both succeed does it publish the
replacement runtime credential and cut over. The previous Poller stays at
Developer as the retiring generation. A later install retires it once the
24-hour rotation grace after the cutover has elapsed and no unfinished job runs
as it ([#8244](https://github.com/fullsend-ai/fullsend/issues/8244)).
Retirement revokes the triggers that account owns, revokes its credentials,
deletes the account, confirms the deletion by listing again, and clears
`retiring_user_id`. It leaves any merge grant on the protected default branch
in place and reports it for operator review, because fullsend does not record
who created a per-user grant. A step that fails leaves the record for the next install to
retry, and never stops install from repairing the webhook. A trigger whose owner
GitLab omits is revoked only when it is a managed webhook trigger no webhook
uses; otherwise install names it so an operator can revoke it. Until retirement completes, a forced trigger rotation defers and keeps
the existing fast path, so at most one old/new Poller pair exists. A drifted
fast path that needs a replacement trigger (for example, a webhook whose URL no
longer carries the stored token) cannot be repaired until then. Install removes
it, because retirement cannot run while a managed webhook's trigger is
unidentifiable. It reports reconciliation as pending and names the blocker.
Once retirement completes, install recreates it. The current Poller
keeps polling throughout, so polling and in-flight jobs that authenticate as it
are not interrupted. If the trigger request, its verification, or the final
checks fail, install publishes nothing and quarantines the generation, which
blocks any new generation until an administrator reconciles it. If the trigger
secret store (including a write whose outcome is unknown) or the webhook
publication fails, the generation is not quarantined and no cutover is
recorded: the current Poller stays in service, and the next install revokes the
trigger, confirms by listing again that it is gone, never raises that account
again, records it as abandoned (it stays at Developer without credentials and
is deleted by uninstall), and finishes with a fresh account. If the cutover
itself is interrupted, the next install finishes it without minting another
trigger. Every install also reconciles the recorded current, retiring, and
abandoned Poller accounts: one that drifted above Developer is restored and
verified, and its credentials are contained when that cannot be verified. A
replacement account whose project role or branch policy cannot be established
before elevation is deferred, not raised; fullsend never writes a merge grant
for it. A Poller that is still a project access token bot leaves the fast path
deferred. See
[Poller identity generations](../contributing/gitlab-role-credentials.md#poller-identity-generations).

An absent `FULLSEND_GITLAB_POLLER_GENERATIONS` variable is an empty state. A
variable that exists but is blank fails closed, because recorded generation
state may have been lost. Re-runs reuse compliant existing credentials and
reconcile webhook configuration. Any project that is ineligible (no project
service accounts, an unsafe or unverifiable trigger policy, or a protected
default branch the replacement Poller cannot start pipelines on), or whose
generation state is ambiguous, defers the fast path and keeps polling. For a
replacement Poller that cannot start pipelines, install names the account's
username and the protected-branch setting to change; see
[Letting the Poller start pipelines on the default branch](../guides/getting-started/configuring-gitlab.md#letting-the-poller-start-pipelines-on-the-default-branch).
The runtime role credentials stay Developer-level,
`ci_pipeline_variables_minimum_override_role` stays `no_one_allowed`, and
dispatch continues to use typed inputs.

#### Service-account status

`repos status` adds a `gitlab_service_accounts` JSON array with each account's
`id`, `name`, effective `access_level`, and whether ownership is `managed`,
without credential values. A managed account whose effective access differs
from Developer (30) adds `gitlab-service-account:<id>` drift and clears
`gitlab_roles_ready`. Missing recorded managed accounts also clear readiness.
Unreadable account inventories or ownership state produce diagnostics rather
than an apparently empty inventory.

Managed-account name drift or an inventory, ownership, or effective-access
verification failure adds service-account drift and marks role readiness
unverified. An unsupported service-account capability preserves legacy
readiness only when the rotation state records no managed accounts requiring
verification. Recorded managed accounts with an inaccessible inventory remain
unverified and add drift.

#### Service-account uninstall

For GitLab, uninstall removes fullsend-owned webhook/trigger resources, their
wildcard-scoped secrets, poll-state branches and retired variables, role
credentials, and durably identified fullsend-managed project service accounts.
It preserves contributions, administrator-supplied accounts and their tokens,
and accounts without ownership proof. Remaining credentials, SSH authentication
keys, unfinished jobs or owned schedules/triggers prevent account deletion.
Failed inventory, revocation or deletion retains the manifest entry and
ownership state for retry. Supplied-account exclusions survive successful
uninstall.

Matching account names alone never authorize reuse, membership changes or
credential cleanup. Install and rotation require durable managed ownership;
unverified same-named accounts are preserved rather than adopted.

Uninstall does **not** remove a leftover `FULLSEND_FORGE_TOKEN` secret or its
`fullsend-bot` project token; those require manual cleanup. It also retains the
`FULLSEND_GITLAB_POLLER_GENERATIONS` variable, which records quarantine and
retirement obligations for replacement Poller accounts and triggers, until an
administrator has reconciled them. Reinstall reconciles
managed legacy role identities to service accounts using ordinary rotation and
the existing in-flight-job grace period. It preserves administrator-supplied
identities and never introduces a fourth role identity.

#### Trigger-only service account

For GitLab repos, `repos install` also converges a separate trigger-only
project service account, under the project lease, after the Poller and its
generations are settled. It creates `fullsend-trigger-<nonce>`, temporarily
raises it to Maintainer so it can own a push-capable deploy key and a pipeline
trigger token, revokes its bootstrap token and returns it to Developer, grants
the key push on the exact-name protected default branch, and publishes the
trigger token to the masked, protected `FULLSEND_GITLAB_TRIGGER_ACCOUNT_TOKEN`
variable. Scheduled polling uses the account's job token, not this variable.
While the dispatch activation is recorded, the managed webhook embeds this
token, and install retires the Poller-owned webhook trigger and
`FULLSEND_TRIGGER_TOKEN`
([#8509](https://github.com/fullsend-ai/fullsend/issues/8509)). The account
is never one of the Poller identities (managed Poller generations and owners
of supplied credentials are checked first). Account, deploy-key, and
trigger-token obligations are recorded in the `FULLSEND_GITLAB_TRIGGER_ACCOUNT`
ledger before creation, so a re-run finishes an interrupted install. Managed
pipeline schedules are recognized by their exact descriptions and verified
owner, rather than stored schedule IDs. In the settled state, the account owns
managed polling schedules only while dispatch is activated (see below). An
interrupted install can temporarily leave account-owned schedules after
activation is withdrawn; the next install hands them back. Any other schedule
the account owns makes install fail.

Install and rotation (`--rotate-gitlab-trigger-account`) defer (reported, not
an error; polling stays in place) when the default branch has only a wildcard
protected-branch rule, project service accounts are unavailable,
`ci_pipeline_variables_minimum_override_role` is not `no_one_allowed`, or the
default branch differs from the recorded one (run `repos uninstall`, then
install). The service-account deferral names the minimum version: the
trigger-account route needs GitLab 18.11 or later, where project service
accounts (generally available on Free in 18.11) and protected-branch
deploy-key push access (on Free since 18.10) exist on every tier. Upgrade an
older self-managed instance; install does not promote an account or widen
branch access in their place. GitLab offers no read-only probe for the
deploy-key push capability, so install detects a missing capability when it
adds the account's exact-branch deploy-key push entry: a refusal that says the
feature is absent or gated by tier or license, or a request GitLab accepts but
does not record, defers with the same upgrade message. The account then never
becomes ready, so no route is activated and no other access is granted. The
account, its key and its trigger stay recorded in the ledger for the next run
or `repos uninstall`. A deferral for the override role that is weakened or cannot be
read also removes an already published token variable and revokes the
account's triggers; `repos status` reports the live role. Install fails, before the account is raised
to Maintainer, when the account owns an SSH key, a pipeline schedule, or a
trigger token that fullsend did not create. It also fails, naming the IDs and
deleting nothing, when a pipeline trigger token has no reported owner
(`owner: null`) or a pipeline schedule has no reported owner: whether either
acts as the trigger account is unknown, so ownerless schedules are reported as
unknown ownership and never attributed to the account. A schedule is the
account's only when GitLab reports its exact owner ID. A recorded deploy key
that cannot push is never reported ready, and the account's effective access
(including inherited group access) must be exactly Developer even when its
direct membership already says Developer.

Whenever install leaves the trigger account ready, including after GitLab
refuses the Poller protected-ref grant, it also rechecks the dispatch
activation gate (`CheckGitLabTriggerDispatchGate`) and reports either
`GitLab trigger dispatch activation deferred`, followed by one line per
unmet prerequisite, or `GitLab trigger dispatch prerequisites verified`.
When the trigger account defers instead, the gate is not reached, but install
still warns, one line per finding, about every committed CI job or include that
a trigger, agent child (`source=pipeline`), API-dispatched agent
(`source=api`) or scheduled (`source=schedule`) pipeline would run besides
fullsend's own: the managed polling schedules run on the protected default
branch whichever route dispatches, and polling dispatches each agent as a
`source=api` pipeline there. `repos status` reports the same findings whatever
the trigger account's state (see `gitlab_unrelated_ci_work` below). The
recheck lists every
unmet prerequisite: managed scheduled polling no longer uses
pipeline variables (the canonical schedule specs and every live managed
schedule; a failed schedule read defers), the live
`ci_pipeline_variables_minimum_override_role` is exactly `no_one_allowed`
(weaker, unreadable, and unsupported all defer, even when a trigger token is
already published), CI job-token repository push
(`ci_push_repository_for_job_token_allowed`) is disabled (enabled, unreadable,
and unreported all defer), and the trigger account is ready on the default branch,
verified against live GitLab state. A legacy install, whose schedules still set
`FULLSEND_POLL_MODE`, defers, and so does a committed CI job that a trigger,
agent child (`source=pipeline`), API-dispatched agent (`source=api`) or
scheduled (`source=schedule`) pipeline would run besides fullsend's own. Activation also defers until the committed
dispatch scripts and their pre-authorization helpers match the shipped
compatible scripts. The managed poll, agent, and dispatcher jobs must keep
their shipped job configuration, including image, cache, automatic admission,
and scripts. The committed root and wrapper must admit scheduled polls and
include the `poll` stage. The committed files that
consume an agent child (`source=pipeline`) pipeline (the root workflow, the root
and wrapper includes, the agent job rules and input bridges, the shipped input
schemas that constrain values before job-name expansion, and `run-agent-job.sh`) must admit
it. Customized or older versions need a merged scaffold repair; a selector name in a comment or unexecuted code does not establish
readiness. Activation also defers when the project selects a custom CI
configuration path, when a project, group, or instance CI/CD variable
overrides a dispatch or pre-authorization value such as `CI_PIPELINE_SOURCE`,
`CI_API_V4_URL`, `CI_PROJECT_DIR`, `CI_JOB_TOKEN`,
`CI_PIPELINE_SCHEDULE_DESCRIPTION`, `FULLSEND_POLL_MODE`, or an agent input
bridge, or when either
inventory cannot be read (group and instance scopes the installing credential
may not read are skipped). Schedule ownership is evaluated separately from
activation ([#9343](https://github.com/fullsend-ai/fullsend/issues/9343)).
GitLab requires a protected-branch schedule owner to have merge permission,
but a pipeline the trigger account starts through its trigger token needs only
push or merge access, which its recorded deploy-key push grant gives it. If
the Developer trigger account lacks merge permission (or it cannot be
verified), the schedules stay installer-owned on the Poller route, and
install reports that without deferring activation or the webhook route.
GitLab Free cannot grant merge access to just that account; a project whose
protected branch allows only Maintainers to merge therefore uses the fallback
without widening merge access. When the gate passes, install reports the
trigger account's name and user ID, the protected branch, and the deploy key
in that branch's push-access list. That grant also permits direct pushes to
the branch through the key, and it grants no merge permission. While
activation is recorded and the account lacks merge permission, `repos status`
does not report the installer-owned schedules as drift. An exact-name managed schedule left by a previous installer
credential remains eligible for adoption or hand-back when its reported owner
still has project Maintainer access. An unknown or lower-privilege owner
requires manual reconciliation.
Every converge, rotate, containment or uninstall run first deletes the
`FULLSEND_GITLAB_DISPATCH_ACTIVATION` variable, before it rechecks the gate.
When the gate passes, `repos install` records that variable, bound to the exact
`FULLSEND_GITLAB_TRIGGER_ACCOUNT` ledger generation, which activates the
CI_JOB_TOKEN child-pipeline (`source=pipeline`) dispatch route; install fails
if recording the activation fails. When the account also has merge permission
on the protected default branch, install then recreates the managed polling
schedules (`fullsend slash poll`, `fullsend event poll`) under the trigger
account, so scheduled polls run as the account and use that route; otherwise
they stay installer-owned and poll through the Poller `api` route. After this
ownership move, use this release or newer for `repos install`,
`repos status`, and `repos uninstall`. Once this release writes the
`trigger_token_digest` or `publication_pending` ledger key, older strict CLI
decoders reject the ledger even if schedules remain installer-owned. Older
CLIs also treat account-owned schedules as foreign and refuse cleanup. Upgrade the CLI before retrying; do not delete those
schedules by hand. The account creates them with a short-lived token while it
stays at Developer. Each uses the managed spec's UTC cron and recorded branch,
and keeps the enabled or disabled state of the schedule it replaces,
and the installer-owned originals are deleted only after the replacements are
confirmed. A spec with no schedule at all is left to schedule convergence and
moved on the next install
([#8508](https://github.com/fullsend-ai/fullsend/issues/8508)).
An account-owned managed schedule that carries pipeline variables is handed
back to the installer after the containment-only recovery, the repository
selection check and the configuration preflights, before convergence reaches typed activation, which only reads managed schedules, refuses
while one still sets a pipeline variable, and cannot edit a schedule the account owns. The repair inspects the current and every retired
generation whether or not the current one is ready or published, and the
ownership stage after the install adopts the schedules again once the
activation is recorded. A failure of that early repair is reported and the
install continues.
With `--reactivate-schedules`, the ownership stage reactivates a disabled
account-owned schedule only when the committed-template prerequisites schedule
convergence requires also hold (the typed wrapper, the root pipeline-input
contract, the agent and poll templates, and the verified override restriction);
otherwise it reports `Not reactivating disabled GitLab polling schedules` and
keeps the schedule disabled.
A deferral leaves the activation cleared and hands any account-owned managed
schedule back to the installer, so polling stays the dispatch path through the
Poller credential. When rotation or repair records the activation for the
replacement generation, the ownership stage moves the managed schedules the
retired account still owns straight to the replacement account in the same run,
before the retirement that follows the webhook cutover
([#8602](https://github.com/fullsend-ai/fullsend/issues/8602)). Otherwise
retirement hands a retired account's schedules back to the installer before
deleting it, and uninstall deletes them. The ledger carries no
activation field. This version adds the `trigger_token_digest` and
`publication_pending` fields, so older strict CLI decoders reject a ledger
written by this version before they read its version; see the
[older-CLI behavior and rollback](../contributing/gitlab-role-credentials.md#trigger-only-service-account)
note.

As soon as the manifest and forge clients are available, before the
configuration preflights or any convergence, `repos install` runs a
containment-only recovery for every targeted GitLab repository that has a
ledger. Under the
project lease it revokes recorded bootstrap tokens and restores Developer
access for the current and any retired generation, and it creates nothing. It
also removes an already published token variable and revokes every owned
trigger, across all generations, when the live override role is weakened or
cannot be read or the variable is unsafe. Each removal and revocation is
attempted independently and failures are reported together. It
does not read the Poller inventory, so a malformed or unreadable inventory, or
a failure in the convergence, scaffold, Poller, role, protected-ref, override
or webhook stages, cannot leave the account elevated or a published credential
usable while overrides are allowed. It leaves the webhook
fast path untouched. A repository whose containment failed is reported as
failed and skips the later stages. `--dry-run` only reports that it would run.

A published trigger credential is never re-elevated. Repair and
`--rotate-gitlab-trigger-account` create a fresh generation (new nonce,
account, deploy key, and trigger token), publish it, verify that the managed
webhook no longer carries the retired token, and only then retire the
previous one (revoke its trigger and push entry, delete its deploy key and
account). Only a managed webhook that still names or embeds a retired
generation's credential blocks the retirement, so it proceeds when the webhook
fast path is deferred and no managed webhook exists. The previous account stays at Developer until retirement, which is
recorded in the ledger and retried by install and uninstall. Install and status
also verify the `FULLSEND_GITLAB_TRIGGER_ACCOUNT_TOKEN` variable is present,
masked, protected, not file-typed, and not environment-scoped; install repairs
drift by removing the variable fullsend owns and revoking its
ownership-verified trigger, then publishing a replacement from a fresh
generation. Variable deletion and trigger revocation are attempted
independently, so a failed deletion still revokes the owned trigger. Either
failure stops the replacement, the errors are reported together, and the
unresolved obligations stay in the ledger. The secret never falls back to an
unmasked variable: if GitLab refuses to mask the value, create and update both
fail.

`repos status` re-diagnoses the account against GitLab and adjusts the
drifted-repository count in both directions: live drift is counted, and
ledger-only drift that GitLab disproves is not. If the live repository read
fails, a ledger-only `ready` is reported as `unreadable` drift instead.

`repos status` adds a `gitlab_trigger_account` object with a `state`
(`not-installed`, `ready`, `drifted`, `deferred`, `in-progress`,
`cleanup-pending`, or `unreadable`) and exact `reasons`, including token
variable drift and an unfinished retirement of a previous generation. While
the dispatch activation is recorded, a managed polling schedule that the
trigger account does not own (it runs with its owner's permissions) is
reported as drift until `repos install` moves it. When its owner is not a
retired generation or a verified installer Maintainer, install refuses to adopt
it, and an administrator must remove or reassign it first. States
other than `not-installed`, `deferred`, and `ready` add `gitlab-trigger-account`
drift.

`repos status` also adds a `gitlab_webhook` object for the webhook fast path
([ADR 0125](../ADRs/0125-gitlab-hybrid-webhook-poller-dispatch.md)). It has a
`state`, the booleans `webhook_present`, `webhook_configured`,
`trigger_token_ready` and `webhook_secret_ready`, and exact `reasons`. Like the
rest of status output, it names variables and IDs only and never shows the
trigger token, the webhook secret or the webhook URL. The states are:

- `ready`: one managed webhook carries the active trigger credential with the
  desired configuration.
- `missing`: every gate holds but no managed webhook exists yet.
- `drifted`: something is misconfigured or an unmet contract blocks the fast
  path. Misconfiguration includes the webhook's trigger ref, events or SSL
  verification, a disabled or duplicate webhook, a missing or unsafe
  `FULLSEND_TRIGGER_TOKEN` or `FULLSEND_WEBHOOK_SECRET`, superseded trigger
  tokens, or leftover Poller-owned trigger credentials on the trigger-account
  route. Unmet contracts include the trigger-token safety invariants (such as
  `ci_pipeline_variables_minimum_override_role` not being `no_one_allowed`)
  and readiness gates (such as a wrapper or root `.gitlab-ci.yml` without the
  typed pipeline-input contract). Unlike the trigger account, the webhook
  status does evaluate these project-wide safety invariants.
- `deferred`: nothing is provisioned (no managed webhook, trigger token or
  published trigger-account credential) and the pipeline wrapper on the default
  branch does not include the dispatcher yet. A published trigger-account
  credential, including one from an interrupted rotation or an unreadable
  ledger, counts as provisioned, so the safety invariants are still evaluated.
  This covers a fresh install
  whose initialization MR has not merged and a scaffold version that predates
  the fast path.
- `unreadable`: the fast path could not be verified.

States other than `ready` and `deferred` add `gitlab-webhook` drift. The table
output lists the reasons for every state except `ready`. `repos install`
creates a missing webhook and repairs a misconfigured one. When the repair
needs a replacement trigger token and the Poller generation state blocks it
(for example, a superseded Poller generation has not finished retiring), the
reasons include `reconciliation pending:` followed by the blocker.

For an installed GitLab repository, `repos status` also adds a
`gitlab_unrelated_ci_work` list. Each entry is a committed CI job or include
on the default branch that a trigger, agent child (`source=pipeline`),
API-dispatched agent (`source=api`) or scheduled (`source=schedule`) pipeline
would run besides fullsend's own. This
is the same scan the dispatch activation gate runs, and status runs it whatever
the trigger account's state. If the scan cannot complete, the list holds one
`could not verify ...` entry instead. The list is informational and adds no
drift: polling keeps working, but the managed polling schedules run these jobs
on the protected default branch with its protected variables. The table output
prints a warning section with one line per entry. To clear an entry, add rules
to the named job that reject the named `$CI_PIPELINE_SOURCE`.

`repos uninstall` removes the published token, trigger token, push entry,
deploy key, the managed polling schedules the account owns (deleted without an
installer-owned copy), and the account under the project lease, after the webhook fast path
and before role-identity cleanup, and then deletes the ledger (generic
role-variable cleanup never deletes the ledger or the token variable). A failure, or an
unverified Poller inventory, stops uninstall, keeps the ledger and the manifest
entry, and a retried uninstall resumes. Resources that no longer match what was
recorded are left in place for an administrator to inspect.

#### Upgrade compatibility

`FULLSEND_GITLAB_INSTALL_LEASE` serializes project lifecycle operations and is
removed when the operation finishes. Older CLIs do not honor it and can report
it as orphan drift; do not run them concurrently. If an installer dies, stop
all project installers, restore and verify effective Developer access for the
Poller, then remove the lease in **Settings → CI/CD → Variables** and rerun
install. Never delete a live installer's lease.

> **Operators must upgrade.** Every write to `FULLSEND_GITLAB_ROLE_ROTATION`
> now carries `"version": 2`. Upgrade every CLI that runs `repos install` or
> converge against a project before running this version against it.
> Dispatch is unaffected: the polling path never reads rotation state.

The current CLI reads and writes only version 2. Version 1 is never written.
CLIs built with the tolerant reader ([#8233](https://github.com/fullsend-ai/fullsend/issues/8233))
accept version 1 but ignore the ownership fields (`created_token_ids`,
`supplied_token_id`, `supplied`, `excluded_user_ids`) when they select outgoing
tokens or run grace cleanup, so a version 1 document could let them revoke an
administrator-supplied credential. They reject version 2 before touching any
credential, and older CLIs reject the unknown `version` key, so a
mixed-version rotation or status run, which reads rotation state before it
mutates anything, is rejected before it touches a credential. That guarantee
does not cover every older code path: older provisioning can publish missing
supplied or minted secrets before it records distribution state, and older
uninstall cleanup never reads rotation state, so it deletes identity variables
and revokes active role-named project tokens, supplied ones included. Never run
an older CLI for install or uninstall against a project this version manages.
No CLI refuses state silently and then rewrites it: an unsupported version is
never rewritten.

> **BREAKING CHANGE ([#8246](https://github.com/fullsend-ai/fullsend/issues/8246)):**
> the current CLI no longer reads the legacy unversioned format or version 1,
> and rejects documents with unknown fields. It refuses such state before
> touching any credential and does not rewrite it. A project whose state was
> never converged by a CLI that writes version 2 must first be converged once
> by a CLI that includes
> [#8313](https://github.com/fullsend-ai/fullsend/pull/8313) but predates the
> #8246 change, which rewrites the state as version 2. Do not edit the
> `version` field by hand.

The upgrade is one-way. After the first install, converge or uninstall with a
CLI that includes this change ([#8313](https://github.com/fullsend-ai/fullsend/pull/8313)),
the project's state is version 2 and the rewrite is not reverted by running an
older CLI.

**Minimum compatible CLI.** Any build that reads rotation state version 2 is
compatible: the first release whose notes list
[#8313](https://github.com/fullsend-ai/fullsend/pull/8313), or a source build
whose checkout contains the commit that merged it. This page does not name a
release number because none has shipped with the change yet. The
unsupported-version error reports the state version a CLI must read, and names
this section.

> **Release gate (pending maintainer verification).** The operator-upgrade
> notice above and the release announcement for this one-way migration have
> not yet been verified by maintainers. The release that first ships #8313 must
> not be announced, and this requirement must not be treated as communicated,
> until a maintainer has confirmed both. This note is removed once that
> verification is recorded.

Downgrading is not supported, so upgrade the CLI instead. If a rollback is
unavoidable, preserve the ownership exclusions:

1. Stop all project installers and every CLI that targets the project.
2. Copy the current value of `FULLSEND_GITLAB_ROLE_ROTATION` from **Settings →
   CI/CD → Variables** to a safe place, and note every administrator-supplied
   service account and token on the project (the `supplied`, `supplied_user_id`,
   `supplied_token_id` and `excluded_user_ids` entries).
3. Do not run an older CLI for install, converge or uninstall against the
   project, and do not edit the `version` field down: a CLI that accepts the
   edited document ignores the ownership fields and can revoke a supplied
   credential.
4. If any exclusion is recorded, keep the variable in place and recover forward
   by running a CLI that reads version 2. Deleting the variable discards the
   exclusion records.
5. Only when no supplied account or exclusion is recorded, follow the
   uninstall-then-reinstall procedure below. Remove the variable by hand only
   as a last resort for damaged state, and never while any installer is
   running.
6. If the variable was lost or deleted with exclusions recorded, re-enroll each
   noted supplied credential with `--gitlab-role-token` using a CLI that reads
   version 2 before running any other lifecycle operation.

Use the upgraded CLI consistently for install, rotation, status and uninstall
after service-account convergence. Mixed-version lifecycle operations and
downgrading the CLI after convergence are unsupported: older versions cannot
interpret the managed-account ownership and supplied-account exclusions.
Downgrading is unavailable while any administrator-supplied account exclusion
remains. Successful uninstall preserves that exclusion in the rotation document,
and the older CLI rejects the document because it does not recognize the
version or exclusion fields. Do not delete the ownership protections to work
around this. Where no supplied-account exclusions exist, stop lifecycle
operations, uninstall using the upgraded CLI, confirm managed cleanup
succeeded, then reinstall with the older version. Administrator-supplied
accounts remain untouched.

Upgrade notes: Convergence replaces managed
project-access-token bot identities with project service-account identities;
consumers must not rely on the previous bot user ID. Status JSON adds
`gitlab_service_accounts`; managed accounts not exactly Developer produce
drift. Successful uninstall preserves supplied account exclusions, and
incomplete managed-account cleanup retains ownership. With the live handoff
([#8243](https://github.com/fullsend-ai/fullsend/issues/8243)),
trigger creation uses a fresh replacement Poller service account that is
temporarily raised to Maintainer with an installer-only bootstrap credential,
creates the trigger, and is verified back at Developer before any cutover; the
current Poller is never elevated or modified and keeps polling throughout.
Polling provides catch-up until the replacement runtime credential is
published.

### Common workflows

Converge all repos from a manifest (provision new, repair component drift, repair scaffold content drift, refresh a declared configuration preset, rewrite a drifted managed configuration file, upgrade refs):

```bash
fullsend repos install -f repos.yaml
```

Preview changes without modifying infrastructure:

```bash
fullsend repos install -f repos.yaml --dry-run
```

Declare a new repo, then install it:

```bash
fullsend repos set 'github.repos["acme/new-repo"]' '{"inference": {"auth": "vertex-wif"}}'
fullsend repos install acme/new-repo --direct --vertex-project "<gcp-project>"
```

Switch one existing repo to OpenAI API key authentication:

```bash
fullsend repos set 'github.repos["acme/api"].inference.auth' openai-api-key
fullsend repos install acme/api --openai-api-key "$OPENAI_API_KEY"
```

Change a persistent setting, such as the agent roles or a Vertex region, for every repo:

```bash
fullsend repos set defaults.config.roles '[triage, coder, review]'
fullsend repos set defaults.config.inference.region us-east5
fullsend repos install --dry-run
fullsend repos install
```

Install specific repos:

```bash
fullsend repos install acme/api acme/web
```

Install only the repos that the last change to `repos.yaml` affects (see [Selecting changed repositories](#selecting-changed-repositories)):

```bash
git show HEAD~1:repos.yaml > /tmp/repos.before.yaml
fullsend repos install --changed-from /tmp/repos.before.yaml
```

Declare a GitLab repo and install it:

```bash
fullsend repos set gitlab.url https://gitlab.example.com
fullsend repos set 'gitlab.repos["group/project"]' '{"inference": {"auth": "vertex-wif"}}'
fullsend repos install group/project --direct --vertex-project "<gcp-project>"
```

In `fullsend repos status --json`, `gitlab_roles_ready` is true only when the
base role diagnosis, built-in role readiness, and every registered-role mapping
are ready. GitLab status always evaluates role credentials; missing role
secrets are unconditionally reported as drift.

## `repos status`

Read-only comparison of the `repos.yaml` manifest against actual forge state. Reports installation status and configuration drift for each repo, including declared configuration-preset drift against `.fullsend/config.base.yaml` and managed configuration drift against `.fullsend/config.yaml`. An existing `.fullsend/config.base.yaml` with no resolved preset is reported as drift. Both configuration files are checked even for a repo with no fullsend components yet: an undeclared base, a differing preset base, or a managed `.fullsend/config.yaml` that lacks the ownership marker is reported before first install. Files that install would simply add are not reported as missing until the repo is installed. An existing zero-byte `.fullsend/config.yaml` counts as an existing markerless file, so it also requires adoption. For every markerless overlay, the table and the JSON `detail` field show the proposed `repos.yaml` entry that carries each existing setting (all under the entry's `config`, including `runtime`, `allowed_remote_resources`, and values equal to the code defaults) the setting-level difference between the existing file and the managed file adoption would produce, and the effective layered-configuration change (the existing overlay over the installed base compared with the managed overlay over the base layer the run would leave in place), so the operator can see which settings would be lost, or would change only through the base layer, before adopting. A markerless overlay that is malformed or not a per-repo configuration is reported as a status error rather than adoption guidance.

```bash
fullsend repos status
fullsend repos status -f path/to/repos.yaml
fullsend repos status --repo acme/api --repo acme/web
fullsend repos status --repo "acme/*" --json
```

### Flags

| Flag | Short | Default | Description |
|------|-------|---------|-------------|
| `--manifest` | `-f` | `repos.yaml` | Path or HTTPS URL to manifest file |
| `--repo` | | | Filter to specific repos (repeatable, supports globs) |
| `--json` | | `false` | Emit JSON output instead of table |
| `--concurrency` | | `8` | Max parallel API calls |

### Output

**Table output** (default) shows per-repo status with columns:

- **REPO** — `owner/repo` name (GitLab repos with nested groups display as `group/subgroup/project`)
- **REF** — Current workflow ref. Named refs (tags, branches) display as-is (e.g., `v2.3.0`, `main`). When the ref is a commit SHA, shows a truncated 7-character SHA with the expected ref in parentheses (e.g., `6f8b968 (main)`).
- **STATUS** — `installed`, `not installed`, or `error`. A repo with no resolved [inference authentication selection](#inference-authentication-selection) is reported as `error` with a configuration message, and its forge state is not inspected.
- **DRIFT** — Fields that differ from the manifest, scaffold files whose template content has changed, orphan files or variables no longer in the managed set, stale assets from an earlier vendored install (`vendored-assets`, see [Turning vendoring off](#turning-vendoring-off)), or `none`

Inference credentials are checked against each repo's own effective `inference.auth`, so a mixed fleet is evaluated repo by repo (see [Inference credentials](#inference-credentials)):

- A missing secret or CI/CD variable of the selected method is reported as drift on that name (for example `FULLSEND_OPENAI_API_KEY` reported as `missing`). The other method's credentials are not required.
- An `openai-wif` repo reports drift on `identifiers` when no complete OpenAI WIF identifier set is live on the default branch (missing, or partially configured). Only identifier names are reported. The GCP secrets are optional and `FULLSEND_OPENAI_API_KEY` is reported as obsolete. Drift on `workflows` means an installed caller or its actual reusable-workflow target cannot forward WIF identifiers, obtain an OIDC token, or run with the available secrets. Status checks live targets, including vendored workflows, rather than assuming the manifest pin has landed.
- An `openai-api-key` repo on GitHub reports drift on `residual-identifiers` when OpenAI WIF identifiers (complete or partial) stay active in an organization variable it inherits or in `inference.openai` configuration on the default branch, since the runtime prefers them over the API key. Repository-scoped identifier variables are reported as orphans. Only names are reported. `repos install` rejects such a repo until the residual variables or `inference.openai` blocks are removed.
- A fullsend-managed secret of the method that is **not** selected (`FULLSEND_GCP_PROJECT_ID` / `FULLSEND_GCP_WIF_PROVIDER` on an `openai-api-key` repo, or `FULLSEND_OPENAI_API_KEY` on a `vertex-wif` or `openai-wif` repo) is reported as obsolete drift (`expected absent`). So is a leftover `FULLSEND_GCP_REGION` variable on an `openai-api-key` repo, and a `FULLSEND_GCP_SERVICE_ACCOUNT` variable on a GitLab repo that does not declare `inference.service_account` or does not use `vertex-wif`. This drift is reported even when the repo is otherwise not installed. `repos install` removes these once the replacement configuration is on the default branch. Only presence is checked, so values are never read or printed.
- `FULLSEND_MINT_URL`, `FULLSEND_GCP_REGION`, and `FULLSEND_GCP_SERVICE_ACCOUNT` are compared with the same [effective infrastructure values](#effective-infrastructure-values) install would write, so status, `--dry-run`, and install agree. `FULLSEND_GCP_SERVICE_ACCOUNT` is compared only when `inference.service_account` is declared; a missing or different variable is then drift. A declared `inference.wif_audience` is rendered into the expected `.gitlab/ci/fullsend-agent.yml`, so an agent job still requesting `aud: "fullsend"` is reported as scaffold drift. `FULLSEND_GCP_REGION` is compared only when a region is declared, and then a missing variable is reported as drift just like a changed value; an undeclared region is never reported as drift. A mint URL conflict between the manifest and the effective configuration is reported as a configuration error for that repo, as is a declared Vertex configuration install would reject (an invalid `inference.project` or `inference.wif_provider`, or a `wif_provider` without a declared `project`; install rejects the latter even when `--vertex-project` is passed).
- On GitLab, only `FULLSEND_OPENAI_API_KEY` satisfies the `openai-api-key` requirement. An unprefixed `OPENAI_API_KEY` CI/CD variable does not, and is neither reported nor touched. `FULLSEND_OPENAI_API_KEY` is always classified as fullsend-managed, never as an orphan.

On self-managed GitLab, a non-admin token generally cannot inspect instance CI/CD variables. Inaccessible group or instance scopes are reported as unverified rather than blocking an otherwise valid static-key install. After switching to `openai-api-key`, obsolete inference credentials remain until all inherited scopes can be verified. Confirm no inherited `FULLSEND_OPENAI_*` identifiers override the key, then remove credentials that are no longer needed manually. Confirmed residual identifiers still block convergence. Status reports inherited identifier conflicts and unread scopes as readiness drift. File-type OpenAI identifier variables also block the static-key route, even with blank stored contents: GitLab exports a nonblank temporary file path.

GitLab variable lookups use the wildcard environment scope (`*`), which is visible to fullsend jobs without a deployment environment. Fullsend-managed variables, including `FULLSEND_MINT_URL`, are already created at wildcard scope, so fullsend installations require no migration. A variable visible in GitLab settings but absent to the CLI may have only a named environment scope: check `environment_scope` before treating it as deleted. Optional GitLab variables can be absent without status drift; fullsend currently has no required GitLab repository variables. Reads, updates, and deletion all target `*`, preserving definitions of the same name in named environments. Readable inherited OpenAI identifiers with blank values do not block a static-key installation; the nearest group overrides ancestor and instance values, while unreadable scopes remain unverified.

Status is read-only and reports secret and variable names only, never their values.

For GitLab repos, table and JSON output also include per-role credential
lifecycle diagnostic lines for roles needing attention (`expiring`,
`expired`, `revoked`, `unverified`, or `overlapping`); roles that are
`ok` or `unconfigured` do not get a diagnostic line. Missing, expired, or
revoked role credentials are reported as `gitlab-role:<name>` drift.
Status also appends built-in
Poller/Analyst/Coder and registered-role readiness checks (secret presence,
capability contract, and job-to-identity mapping). These checks run in two
stages. The initial status check reads only the role credential state and
does not list the project access token inventory, so it cannot see credential
lifecycle. A later lifecycle check then lists the project access token
inventory for each GitLab repo. When the inventory is listed, expired,
revoked, or unverified role credentials downgrade readiness. An enrolled
administrator-supplied credential is also authenticated, and its owner's
effective Developer access is rechecked, whether or not the inventory lists
it; a revoked or expired one is reported as unhealthy rather than checked for
owner access. The lifecycle check fails closed: when token inventory cannot be
listed, status clears role readiness and reports `gitlab-token-inventory`
drift instead of leaving roles ready on an unverified inventory. A present shared
`FULLSEND_FORGE_TOKEN` is not treated as a substitute for a missing
built-in role. Registered roles with no agent mapping are also reported as
not ready. These checks do not retire the shared
token. Status also reports `protected-ref-pipeline` drift when the poller
cannot create pipelines on the protected default branch. Every active Poller
identity needs pipeline access on that branch: the project service account,
the project access token user (`fullsend-poller`), and the owner of an
administrator-supplied Poller credential. When Developer merge/push is absent,
each of those identities must be listed individually in `allowed_to_merge` /
`allowed_to_push`. A grant for one identity does not cover another, so drift
is reported when any active Poller identity is missing.
For the service-account diagnostics, see
[GitLab project service-account lifecycle § Service-account status](#service-account-status).

Managed `.fullsend/config.yaml` is checked against the configuration schema of
the repo's pinned `fullsend_ref` (see
[Configuration schema of a pinned ref](#configuration-schema-of-a-pinned-ref)).
A repo whose installed file that ref cannot read is listed with
`config compatibility (fullsend_ref <ref>): incompatible` and the reason. A
repo whose schema cannot be determined is listed as `unknown` with the ref and
reason, and its `.fullsend/config.yaml` is reported as drift rather than
current. JSON output carries the same result in `config_compatibility`
(`compatible`, `incompatible`, or `unknown`), `config_compatibility_reason`,
and `config_schema_ref`.

When every `gitlab.control_runner_tags` entry is also in `gitlab.agent_runner_tags`,
status prints a `WARNING:` line naming the control tags (see
[GitLab runner tag overlap](#gitlab-runner-tag-overlap)). JSON output carries
it in `warnings`. The warning does not count as drift and does not change the
exit code.

When `gitlab.agent_runner_tags` is set but `gitlab.control_runner_tags` is not,
status looks for a runner that accepts untagged jobs for each selected GitLab
project and prints a `WARNING:` line for each project that has none, or the
conditional warning once when the lookup fails (see
[GitLab control runner tags unset](#gitlab-control-runner-tags-unset)). It is
reported in `warnings` the same way and does not count as drift.

For each GitHub repository that declares `code_owners`, status prints the privileged apply prerequisites (`met` or `not met`) and the ruleset that meets them or each missing prerequisite (see [Code owners and privileged apply](#code-owners-and-privileged-apply)). The JSON output has them in `manifest_protection`. They add no drift and do not change the exit code.
Before the first install, a repository can show `not installed` alongside `code-owners` drift and an unmet protection requirement.

**JSON output** (`--json`) returns the full `StatusResult` object with per-repo details and aggregate summary counts.

### Exit codes

The command returns a non-zero exit code when any repo has drift, is not installed, or encountered an error. This makes it suitable for CI checks.

### Authentication

Requires a GitHub token via `GH_TOKEN`, `GITHUB_TOKEN`, or `gh auth token`. For GitLab repos, set the `GITLAB_TOKEN` environment variable or pass `--gitlab-token` to the `repos` command group. For Forgejo repos, set the per-instance variable or use the OAuth login described in [Forgejo credentials](#forgejo-credentials).

## `repos uninstall`

Tear down fullsend from the specified repos and remove them from the manifest. By default, the command tears down first (opening a PR to remove workflow files, then deleting variables and secrets via the API), then removes successfully-torn-down repos from the manifest. Partial failures leave the manifest entry intact so the user can retry.

A manifest loaded from an HTTPS URL, read from a pipe or FIFO (as `-f <(cmd)`
gives), or a local file without write permission or on a read-only file
system, is read-only, so uninstall cannot remove entries from it. Uninstall
refuses such a manifest before it tears anything down, `--manifest-only`
refuses it too, and `--dry-run` reports the same refusal. To uninstall from
one, run with `--uninstall-only`, which tears down without editing the
manifest, then remove each torn-down entry from its source.

Uninstall rewrites the whole `repos.yaml` with its own formatting. When the
rewritten file would exceed the 1 MB limit that loading a manifest enforces,
uninstall fails after teardown and leaves the file unchanged. `--dry-run`
reports the same refusal. A retry or `--manifest-only` fails the same way.
Remove each torn-down entry with `repos set` instead, which changes only that
entry's lines, for example:

```bash
fullsend repos set --unset 'github.repos["acme/api"]'
```

File deletions (workflow YAML, and on GitLab `.fullsend/config.yaml` and the `.gitlab-ci.yml` unmerge) are delivered as a pull request unless `--direct` is set, matching `repos install`. Variable and secret deletions are API-only operations and always happen immediately. For GitLab repos, uninstall also deletes the `fullsend-poll-state-slash` and `fullsend-poll-state-events` branches (a missing branch is ignored so older installs still uninstall cleanly) after deleting the fullsend-owned webhook fast-path project webhook (hooks fullsend does not own are left untouched) and revoking its managed Poller-owned pipeline trigger token before any scaffold file is removed, and deleting the wildcard-scoped `FULLSEND_TRIGGER_TOKEN` and `FULLSEND_WEBHOOK_SECRET` variables (a failure there fails uninstall and leaves the manifest entry in place for retry). On the trigger-account route, `FULLSEND_TRIGGER_TOKEN` was already deleted during install and the webhook's trigger is revoked during the trigger-account removal described below. Uninstall also deletes the retired poll-state CI/CD variables, registry/rotation-state variables (`FULLSEND_GITLAB_POLLER_GENERATIONS` is deleted last, only after every Poller account it records was verified and deleted; uninstall retains it when cleanup is incomplete or ambiguous, so the quarantine and retirement obligations it records survive until an administrator has reconciled them), built-in and custom `FULLSEND_GITLAB_*_TOKEN` secrets, and the corresponding `fullsend-poller` / `fullsend-analyst` / `fullsend-coder` / `fullsend-role-*` project access tokens. Uninstall does **not** delete a leftover `FULLSEND_FORGE_TOKEN` secret or revoke a matching `fullsend-bot` project access token — a repository installed before the role-only rollout requires manual cleanup of those. Token revocation is part of uninstall success: if listing or revoking the role project access tokens fails, uninstall fails and the manifest entry is left in place for retry. Reinstall and converge do not revoke credentials that are already distributed. Before deleting anything, uninstall reads the rotation-state variable and fails closed, leaving every variable, secret, and token in place, if it is unreadable or malformed. The rotation-state variable is deleted last, after every other cleanup step succeeds; when it records administrator-supplied service-account exclusions, an exclusions-only document is retained so a later install or uninstall does not treat those accounts as fullsend-managed. When the rotation state records an administrator-supplied credential whose owner was never recorded and the CLI's token client cannot attribute it, uninstall does not guess: it leaves the supplied role's project access token and the whole rotation-state variable in place (reporting this in the cleanup diagnostics) and still removes everything else.

GitLab uninstall holds the `FULLSEND_GITLAB_INSTALL_LEASE` project lease for the whole teardown, from webhook removal through the final variable, secret, branch, and token deletions, so no concurrent installer can publish a replacement hook, trigger token, or role credential mid-teardown. It fails closed: if another installer holds the lease or the client cannot take it, uninstall stops before removing anything and the manifest entry is left in place for retry. See [Upgrade compatibility](#upgrade-compatibility) for stranded-lease recovery.

The GitLab file removal, whether by pull request or `--direct`, also deletes
the webhook dispatcher scaffold (`.gitlab/ci/fullsend-dispatcher.yml` and
`.gitlab/ci/scripts/run-dispatcher-job.sh`). The `.gitlab-ci.yml` unmerge
removes fullsend's `trigger` and child-pipeline workflow rules along with its
include, stages and other rules, and keeps the user's own entries. A repository
whose fast path was never provisioned (installed before it shipped, or never
converged) uninstalls cleanly: an absent webhook, trigger token, credential
variable or dispatcher file is skipped. Uninstall leaves the project's
`ci_pipeline_variables_minimum_override_role` setting unchanged. The restrictive
`no_one_allowed` value is safe to keep; relax it yourself in the GitLab project
settings if other pipelines need pipeline-variable overrides.

For the service-account cleanup, see
[GitLab project service-account lifecycle § Service-account uninstall](#service-account-uninstall).

For GitLab, uninstall first contains an interrupted trigger-account bootstrap under the project lease, before the Poller is reconciled and without reading the Poller inventory: it revokes recorded bootstrap tokens and restores Developer access, and a containment failure stops the uninstall. Uninstall then also removes the trigger-only service account after the webhook fast path and before role-identity cleanup: the published `FULLSEND_GITLAB_TRIGGER_ACCOUNT_TOKEN` variable, the trigger token, the protected-branch push entry, the deploy key, the managed polling schedules the account owns (deleted without an installer-owned copy), the account, and finally the `FULLSEND_GITLAB_TRIGGER_ACCOUNT` ledger. Before deleting the account, uninstall and rotation retirement check that it owns no active personal access token, SSH key, pipeline schedule or trigger token that fullsend did not create, and that each of those inventories can be read; otherwise the account is kept. The ledger is kept until cleanup succeeds, so a retried uninstall resumes. See [Trigger-only service account](#trigger-only-service-account).

Uninstall PR delivery intentionally reuses the same branch as `repos install`/`converge` (`fullsend/scaffold-install`), since already-deployed per-repo shims only exclude that branch name from dispatch. **Known limitation:** if an install PR is still open on that branch when uninstall runs (or an uninstall PR is open when install/converge runs), the existing PR is updated with the new commit but its title and body are left unchanged — the PR may show an install-oriented title while its diff now removes files, or vice versa. Check the PR's diff, not just its title, before merging when install and uninstall run close together against the same repo.

GCP WIF pool/provider cleanup for GitHub repos is handled separately via `inference deprovision`. This does not cover GitLab's shared `gitlab-oidc` WIF provider — for GitLab repos, see [Operations § Per-repo teardown](../guides/getting-started/operations.md#per-repo-teardown) step 6 to revoke that repo's WIF trust.

When multiple repos are targeted (via globs or explicit bulk lists), the command prompts for confirmation unless `--yes` is set. Credentials are required only for the forges of the targeted repos. Uninstall does not require an `inference.auth` selection, so manifests without one can still be torn down.

Uninstall leaves shared GitHub organization secrets and their access policies intact. It removes every fullsend-managed repository inference credential, whatever the repo's `inference.auth` is (or whether it is set or valid at all): `FULLSEND_GCP_PROJECT_ID`, `FULLSEND_GCP_WIF_PROVIDER`, and `FULLSEND_OPENAI_API_KEY`, plus the `FULLSEND_GCP_REGION` variable (and, on GitLab, `FULLSEND_GCP_SERVICE_ACCOUNT`). Leftovers from an earlier method and partially installed repos are cleaned up the same way. A credential that is already absent is skipped, so re-running uninstall is safe. Uninstall never deletes an unprefixed `OPENAI_API_KEY` secret or CI/CD variable, or any other credential fullsend does not manage. It also leaves the user-managed `FULLSEND_OPENAI_AUDIENCE`, `FULLSEND_OPENAI_IDENTITY_PROVIDER_ID` and `FULLSEND_OPENAI_SERVICE_ACCOUNT_ID` identifier variables in place. Remove `OPENAI_API_KEY` yourself if nothing else uses it.

**Upgrade behavior change.** Uninstall also deletes `FULLSEND_JIRA_TOKEN`, `FULLSEND_JIRA_EMAIL`, `FULLSEND_JIRA_CLIENT_ID`, and `FULLSEND_JIRA_CLIENT_SECRET` on both forges, mirroring [Jira polling](#jira-polling) install. Earlier releases never touched these credentials, so a repo that provisioned them by hand for another Jira consumer loses them when you uninstall with this release. Back them up or re-provision them afterward if something else depends on them.

Uninstall also deletes `FULLSEND_TRACE_SIGNING_KEY`, the trace signing key
secret, on both forges
([ADR 0154](../ADRs/0154-correlate-work-item-and-behaviour-scenario-traces.md)),
and on GitHub its `FULLSEND_TRACE_SIGNING_KEY_ID` variable. A repository
without them still uninstalls. On GitHub, uninstall leaves the committed
`.fullsend/config.yaml`, `trace_context` block included, in place. With
`--uninstall-only`, the `repos.yaml` entry keeps its block too, so the next
install keeps the installation ID and writes a new key pair. Once a commit of
the installation's block has landed, it moves the old active key to
`retained`; before that, it replaces the old active key and prints its key ID.
A fully uninstalled GitHub repository that you declare and install again is
enrolled as a new installation: from a writable manifest, install generates a
new installation ID and key pair. The uninstall counts as
finished once the repository has no fullsend workflow,
`FULLSEND_TRACE_SIGNING_KEY` or `FULLSEND_TRACE_SIGNING_KEY_ID` left, so merge
the uninstall pull request first. Until then, install refuses the entry.
`--manifest-only` removes the entry and leaves the variable, the secret, the
workflow and the committed block in place. When you declare the repository
again without keys, install refuses the entry until you restore its
`trace_context` or a full uninstall finishes. A repository that a glob covers
stays selected after uninstall removes its own entry, so while these
refusals hold, any install that selects it, such as an unfiltered run or the
glob, skips it and lists it as failed, and once a full uninstall finishes,
the next such install enrolls it again. Narrow the glob to keep it out. See
[Trace Context Reference — Uninstall](../reference/trace-context.md#uninstall).

```bash
fullsend repos uninstall acme/old-api
fullsend repos uninstall "acme/*" --yes
fullsend repos uninstall acme/old-api --dry-run
fullsend repos uninstall acme/old-api --manifest-only
fullsend repos uninstall acme/old-api --uninstall-only
fullsend repos uninstall acme/old-api --direct
```

For GitLab repos with nested group paths, use the full path:

```bash
fullsend repos uninstall group/subgroup/project
```

### Modes

| Flag | Teardown | Manifest removal |
|------|----------|------------------|
| *(default)* | Yes | Yes (only if teardown succeeds) |
| `--manifest-only` | No | Yes |
| `--uninstall-only` | Yes | No |

- **Default:** tear down + remove from manifest. Only repos whose teardown succeeds are removed from the manifest.
- **`--manifest-only`:** remove the manifest entry without tearing down the installation. Use when the repo is already deleted/transferred or was never successfully installed.
- **`--uninstall-only`:** tear down the installation but keep the manifest entry. Use for temporary teardown with intent to reinstall later.

### Flags

| Flag | Default | Description |
|------|---------|-------------|
| `-f`, `--manifest` | `repos.yaml` | Path or URL to repos.yaml manifest |
| `--dry-run` | `false` | Preview what would be uninstalled without making changes |
| `--yes` | `false` | Skip confirmation prompt when multiple repos are targeted |
| `--direct` | `false` | Push file deletions to the default branch instead of opening a PR |
| `--concurrency` | `4` | Max parallel operations (1-32) |
| `--manifest-only` | `false` | Remove from manifest without tearing down |
| `--uninstall-only` | `false` | Tear down without removing from manifest |

## `repos set`

Set or remove any writable field in `repos.yaml`: `defaults`, the `github` and `gitlab` sections, and individual repository entries (concrete or glob), including nested `config` fields and structured values such as lists, objects, and whole entries.

```bash
fullsend repos set <path> <value>
fullsend repos set --unset <path>
```

Paths are resolved against the manifest schema, so every field the manifest accepts can be set and there is no separate list of keys. After each edit the whole resulting manifest is validated with the same checks `repos install` uses. A rejected edit leaves the file byte-identical. A successful edit changes only the edited lines and keeps unrelated values, comments, blank lines, and ordering. If the manifest does not exist, `repos set` creates it with `version: 1`. Missing optional parent mappings (for example `defaults.config`) are created as needed.

A manifest loaded from an HTTPS URL, read from a pipe or FIFO (as `-f <(cmd)` gives), or a local file without write permission or on a read-only file system, is read-only: `repos set` reports `manifest <path> is read-only; apply the equivalent edit to its source, then re-run` and writes nothing.

### Path syntax

| Form | Example | Meaning |
|------|---------|---------|
| Dot-separated field names | `defaults.config.runtime`, `github.mint_url`, `gitlab.agent_runner_tags` | A field at `defaults`, forge-section, or nested scope |
| Repository selector | `github.repos["acme/api"]` | The repository entry named exactly `acme/api` |
| Field under an entry | `github.repos["acme/api"].config.runtime` | A field of an existing repository entry |
| Glob entry | `github.repos["acme/*"].inference.auth` | The glob entry whose `name` is literally `acme/*` |
| Map key selector | `defaults.config.models.aliases["opus"]` | A key of a map-valued field (a plain `.opus` also works) |

The selector is a double-quoted string with Go/JSON escapes, so entry names may contain dots, `*`, `?`, brackets, and other path characters without ambiguity. Selectors match entry names exactly, including case; a case-only mismatch is reported with the existing spelling. Quote the whole path in your shell, for example `'github.repos["acme/api"].config.runtime'`.

The path identifies the forge, so there is no `--forge` flag. Platform-specific fields are checked against the forge: `gitlab.mint_url`, `gitlab.app_set`, `gitlab.fullsend_repo`, and `github.agent_runner_tags` are rejected with an error that names the field.

### Repository entries

- **Nested paths require the entry to exist.** `github.repos["acme/api"].config.runtime` fails without writing if there is no entry named exactly `acme/api`, so a typo cannot enroll a repository.
- **Whole-entry paths create or replace.** Setting `github.repos["acme/api"]` to an object creates the entry (appending it to the list) or replaces an existing entry in place. The selector supplies `name`; a `name` in the value must match it.
- **Whole lists.** `github.repos` and `gitlab.repos` can be set to a list of entries or removed with `--unset`.
- Duplicate entries (including the same repository in both forge sections), a mismatched name, and removing `name` are rejected.

### Values

Values are parsed according to the type of the target field:

| Field type | Accepted value | Notes |
|------------|----------------|-------|
| String | Any text, taken literally | `none` and `""` are stored as strings. `none` keeps its meaning as the explicit inheritance stop where the field supports it. |
| Boolean | `true` or `false` | `false` is stored explicitly and is distinct from an absent key |
| Number | A number | |
| List | YAML or JSON list, e.g. `'[gpu, linux]'` or `'["gpu"]'` | `[]` stores an explicit empty list |
| Object | YAML or JSON mapping, e.g. `'{"runtime": "claude"}'` | `{}` stores an explicit empty mapping. Unknown keys, YAML aliases, and YAML merge keys (`<<`) are rejected. |

An empty argument never deletes a key. Use `--unset <path>` to remove a key; removing a key that is already absent is not an error and leaves the file unchanged. Removing the last key of a mapping leaves an explicit empty mapping (for example `config: {}`).

Unknown, misspelled, or wrong-scope paths fail with an error that names the path, lists the valid fields at that scope, and points to the scope where the field is valid when there is one (for example `defaults.mint_url` points to `github.mint_url`). `defaults.runtime`, `defaults.allowed_remote_resources`, and the repository-entry equivalents point to the matching `config` path. `version` cannot be changed, and `gitlab.runner_tags` (the deprecated alias of `gitlab.agent_runner_tags`) can only be removed.

### Flags

| Flag | Default | Description |
|------|---------|-------------|
| `-f`, `--manifest` | `repos.yaml` | Path to repos.yaml |
| `--unset` | `false` | Remove the key at `<path>` instead of setting it |

### Examples

Select Vertex WIF inference authentication for every repo, and OpenAI API key authentication for GitLab repos:

```bash
fullsend repos set defaults.inference.auth vertex-wif
fullsend repos set gitlab.inference.auth openai-api-key
```

Set a per-repo config field for every repo, for one forge, or for one repo:

```bash
fullsend repos set defaults.config.runtime claude
fullsend repos set github.config.allowed_remote_resources '["https://github.com/acme/"]'
fullsend repos set 'github.repos["acme/api"].config.runtime' pi
```

Add a repository entry, or replace an existing one:

```bash
fullsend repos set 'github.repos["acme/api"]' '{"inference": {"auth": "vertex-wif"}}'
fullsend repos set 'gitlab.repos["group/sub/project"]' '{}'
```

Set GitLab runner tags. `gitlab.control_runner_tags` is independent of `gitlab.agent_runner_tags`; left unset, control-plane jobs render `tags: []` (untagged):

```bash
fullsend repos set gitlab.agent_runner_tags '[fullsend-agent, gpu-runner]'
fullsend repos set gitlab.control_runner_tags '[fullsend-api]'
```

`gitlab.control_runner_tags` must **not** include `fullsend-gitlab-runner`
or any other `gitlab.agent_runner_tags` value that targets the sandbox
executor. Control jobs (the poll jobs and the webhook dispatcher) only call
APIs. On sandbox runners, each one pays the full per-job sandbox setup and
makes GitHub API lookups, and agent jobs queue behind them. Use the tag of
the instance's general-purpose shared runners, or of a separate lightweight
control fleet such as `fullsend-api` above. See
[Runner Configuration](../guides/getting-started/configuring-gitlab.md#runner-configuration).

Set CI/CD variables on the GitLab control jobs (the poll jobs and the webhook
dispatcher), for example Kubernetes executor resource requests and limits.
Values are written as quoted strings, and names the control job templates
already set can't be overridden:

```bash
fullsend repos set gitlab.control_runner_variables '{"KUBERNETES_CPU_REQUEST": "0.5", "KUBERNETES_MEMORY_LIMIT": "1Gi"}'
fullsend repos set 'gitlab.control_runner_variables["KUBERNETES_CPU_LIMIT"]' 1
```

See
[Control job variables and sizing](../guides/getting-started/configuring-gitlab.md#control-job-variables-and-sizing).

Opt one GitLab project in to a "Minimum role to use pipeline variables"
weaker than "No one allowed". The field is accepted only on a concrete GitLab
repository entry. Install and status then accept the weaker setting on every
run, and `repos install` warns each time. Read
[Opting in to a relaxed setting](../guides/getting-started/configuring-gitlab.md#opting-in-to-a-relaxed-setting)
for what it exposes before you set it:

```bash
fullsend repos set 'gitlab.repos["group/project"].allow_insecure_pipeline_variables' true
```

Set the GitLab instance URL and pin a ref:

```bash
fullsend repos set gitlab.url https://gitlab.example.com
fullsend repos set github.fullsend_ref v2.5.0
```

Delete keys:

```bash
fullsend repos set --unset github.mint_url
fullsend repos set --unset gitlab.agent_runner_tags
fullsend repos set --unset 'github.repos["acme/old"]'
```

### Migrating from `repos set-default` (breaking)

`repos set-default` has been removed and has no alias. Use `repos set` with the same key as the path:

| Before | After |
|--------|-------|
| `fullsend repos set-default github.fullsend_ref v2.5.0` | `fullsend repos set github.fullsend_ref v2.5.0` |
| `fullsend repos set-default github.mint_url ""` | `fullsend repos set --unset github.mint_url` |
| `fullsend repos set-default gitlab.agent_runner_tags "a,b"` | `fullsend repos set gitlab.agent_runner_tags '[a, b]'` |
| `fullsend repos set-default gitlab.runner_tags a` | `fullsend repos set gitlab.agent_runner_tags '[a]'` |
| `fullsend repos set-default defaults.vendor true` | `fullsend repos set defaults.vendor true` |

Differences to watch for in scripts:

- An empty value no longer deletes a key. It stores an empty string, or is rejected for non-string fields. Use `--unset`.
- Runner tags take a YAML or JSON list instead of a comma-separated string.
- `gitlab.runner_tags` can no longer be set; set `gitlab.agent_runner_tags` instead.
- Keys outside the old list, including `defaults.config.*`, `github.config.*`, `gitlab.config.*`, and repository entries, can now be set directly.
- `repos set` edits the file in place and validates the whole result, so it rejects an edit that leaves the manifest invalid (for example adding a GitLab entry before `gitlab.url` is set).

## `repos migrate-tracker`

Move the legacy `tracker` settings in `repos.yaml` to
[entity-source configuration v1](../normative/entity-source-configuration/v1/).
The command reads the managed `config:` layers: `defaults.config`,
`github.config`, `gitlab.config`, and the `config` of every concrete or glob
repository entry.

Until the manifest is migrated, every `fullsend repos` command that loads it
warns on stderr about each layer that sets `tracker` and points to this
command. A `config_base` preset that sets `tracker` is reported with its
source. The command cannot rewrite a preset, so edit the preset source. See
[Deprecation warnings](../reference/config-reference.md#legacy-tracker-translation).

### Prerequisites

Deploy compatible Fullsend and agent versions **before** you run
`migrate-tracker --write`. The migrated configuration depends on consumers
that read the canonical model, and the command does not check which versions a
repository runs. No released version is named here, because
v0.59.0 does not contain all of the changes below. Confirm that the Fullsend build and the
agent pins your repositories use include each merged change, or use a release
that does.

- **Fullsend CLI.** The build must include
  [#10133](https://github.com/fullsend-ai/fullsend/pull/10133) (the CLI
  enforces effective issue-creation permissions, so `allowed_targets` on a
  connection apply),
  [#10134](https://github.com/fullsend-ai/fullsend/pull/10134) (Jira polling
  does not require `agents[].entities.source` bindings), and
  [#10135](https://github.com/fullsend-ai/fullsend/pull/10135) (tracker-agnostic
  issue label commands).
- **Agent definitions.** The pinned agents must include
  [fullsend-ai/agents#2324](https://github.com/fullsend-ai/agents/pull/2324),
  [#2426](https://github.com/fullsend-ai/agents/pull/2426), and
  [#2459](https://github.com/fullsend-ai/agents/pull/2459). With them, the
  prioritize and retro agents delegate their Jira operations to the Fullsend
  CLI, and the triage and retro agents create issues and change labels through
  the CLI instead of reading `tracker.allowed_targets` themselves, so no agent
  needs its own reader of the migrated configuration. An installation pinned
  to older agents is not upgraded because those changes merged, so update the
  pin first.

Enabled Jira polling and a nonempty `allowed_targets` do not block the
migration; both move to the migrated configuration unchanged.

```bash
fullsend repos migrate-tracker [-f repos.yaml] [--write]
```

Each layer that declares a `tracker` block is converted in place, using the
same translation that runtime loading applies to `tracker`
([Legacy `tracker` translation](../reference/config-reference.md#legacy-tracker-translation)):

| Before | After |
|--------|-------|
| `tracker.github` or `tracker.gitlab` | `connections.github` or `connections.gitlab` with the same `allowed_targets`. No entity source is created. |
| `tracker.jira` | `connections.jira` (`kind: jira`) with the same `base_url` and `api_url`. Its `allowed_targets.projects` also lists the primary `project`. `run_label` becomes `jira_agent_start_label`. |
| `tracker.jira.project` and `poll` | `entity_sources.jira` with `projects: [<project>]`, the poll query (or the default query, written out), and `discovery` set from `poll.enabled` |

Layer precedence, unrelated values, comments, and ordering are kept. Jira
credentials keep their existing `FULLSEND_JIRA_*` secret names, because they
stay bound to the connection named `jira`. Secret values are never read or
written. The command creates no agent `entities` bindings, does not enable
entity-based dispatch, and does not change workflow files or poll checkpoints.

By default the command only previews the migration. It prints each layer's
`tracker` block and the entries that replace it, and leaves the file
byte-identical. `--write` applies the migration by writing a temporary file
and renaming it over the manifest, which keeps the file's permission bits and
replaces a symlinked manifest at its target. A manifest without `tracker`
settings is left unchanged, so running the command again does nothing. The
manifest must be a local file; for a manifest served over HTTPS, run the
command on a local copy of its source (a rejected URL is shown without its
userinfo, query, or fragment). If another process changes the manifest while
the migration runs, `--write` stops with an error and keeps that change.

### What is preserved

- **Creation permissions.** `allowed_targets` and Jira's implicit
  primary-project grant move to the connection without dropping or widening
  any grant.
- **Jira polling.** Enabled polling stays enabled and creates no agent
  bindings. Omitted or `false` `poll.enabled` stays disabled, written as
  `discovery: false`.
- **Endpoints and defaults.** Endpoint resolution, credential scope, the
  existing Jira secret names, `fullsend issues` defaults, project and query
  semantics, and the run-label mapping are unchanged.

### Refusals

The migration is all or nothing. If any check below fails, the command lists
every problem with the change that resolves it, exits non-zero, and does not
write the manifest:

- **Harness overlays.** An overlay `when` condition in an agent `harness:`
  block of an affected layer or `config_base` preset could change. That is the
  case when it references `config.tracker` (only the raw legacy block, absent
  once `tracker` is migrated; the command does not recreate it), reads the
  `origin` of a connection or entity source (`translated` before the
  migration, `explicit` after it), or reaches `config` in a way the command
  cannot check statically, such as `config['tracker']`, a computed key, or the
  whole map. The condition is parsed with the same CEL environment the
  runtime uses, and only `overlays[].when` is examined, so other harness text,
  a string literal such as `"config.tracker"`, or an unrelated event field
  such as `event.origin` does not block the migration. (A condition that does
  not compile is judged on its raw text.) Rewrite the
  condition first. To identify a Jira event, use
  `event.source.system == "jira"`; to condition on configuration, use
  `config.connections` or `config.entity_sources` without their `origin`. The
  command does not rewrite expressions.
- **Forgejo repositories.** `repos install` configures a Forgejo repository
  from `defaults.config` only; it does not use a `config_base` preset. Each
  repository declared under `forgejo.instances` is checked like a GitHub or
  GitLab entry, except that no preset is loaded for it: an unreadable preset or
  one that declares `tracker` does not block the migration of a Forgejo
  repository. Its overlays must pass the check above, and its effective
  behavior must be unchanged.
- **Multiple YAML documents.** The manifest file contains more than one YAML
  document. Only the first is the manifest, and a rewrite could lose the
  rest. Move the other documents out of the file.
- **`config_base` presets.** An affected repository's `config_base` preset
  declares `tracker`, or cannot be read. The repository would inherit the
  preset's `tracker` next to the migrated connections. Migrate the preset at
  its source first. The blocker prints the source without its credentials
  and only a fixed reason (for example the HTTP status or a line number),
  never the loader's or parser's error text, which can echo secrets.
- **Changed effective configuration.** A repository's effective connections,
  entity sources, `fullsend issues` default tracker or Jira project, or Jira
  polling would differ after the migration. For example, `tracker` blocks
  replace each other across layers, but `connections` entries merge by name.
  So `tracker.github` in `defaults.config` and `tracker.gitlab` in
  `gitlab.config` would leave GitLab repositories with both connections.
- **Conflicts and unsupported values.** A layer already declares
  `connections.<provider>` or `entity_sources.jira` next to `tracker`. Or a
  `tracker` block has no explicit equivalent, for example a Jira block without
  `base_url` and `project`. Or a layer uses YAML aliases or merge keys that
  cannot be edited in place, or still uses the removed scalar `tracker` or
  `create_issues` form. Or the migrated manifest would fail validation.

The command does not read harness files outside `repos.yaml`, such as the
harnesses of custom agent sources. Check those for `config.tracker` before
you run `--write`. Repositories that inherit no migrated layer are not
checked, because their configuration does not change.

`entity_sources` and entity connection kinds need a Fullsend release that
reads managed configuration schema 4. After the migration, `repos install`
refuses to render the configuration of a repository whose `fullsend_ref` reads
an older schema, so upgrade those repositories first.

### Flags

| Flag | Default | Description |
|------|---------|-------------|
| `-f`, `--manifest` | `repos.yaml` | Path to repos.yaml |
| `--write` | `false` | Apply the migration instead of previewing it |

### Examples

```bash
# Preview the migration
fullsend repos migrate-tracker

# Apply it
fullsend repos migrate-tracker -f path/to/repos.yaml --write
```

## Forgejo instances

`repos install`, `repos status` and `repos uninstall` also manage repositories declared on named Forgejo instances. Declare each instance under `forgejo.instances` with an alias, its base URL, and its repositories as `owner/repo` paths relative to that URL:

```yaml
version: 1
forgejo:
  instances:
    - alias: home
      url: https://git.example.com/forgejo   # a path prefix is preserved
      oauth:                                 # optional: enables browser login
        client_id: 7d2b0c1e-5f3a-4c8e-9b1d-2a6f0e4c3b9a
      repos:
        - name: org/app
    - alias: codeberg
      url: https://codeberg.org
      repos:
        - name: org/app
        - name: team/tool
```

The `forgejo:` key needs a `fullsend` CLI version that includes Forgejo support; an older binary rejects a manifest that declares it as an unknown field. A repository's identity is its alias plus its path, so the same path can be declared on more than one instance. The base URL must use `https`. Plain `http` is accepted only for loopback hosts, such as a local development stack. The URL must not contain credentials, a query, or a fragment. Aliases are case-insensitively unique.

### Selecting Forgejo repositories

- `forgejo:<alias>/<owner>/<repo>` always selects that instance's repository. The `<owner>/<repo>` part may be a glob, for example `forgejo:home/org/*`.
- A bare `owner/repo` selector or glob selects a Forgejo repository only when every path it matches is declared on exactly one instance. Otherwise the command fails before any credential lookup or write, and lists the qualified choices. With the manifest above, `team/tool` selects `forgejo:codeberg/team/tool`, while `org/app` fails and lists `forgejo:codeberg/org/app` and `forgejo:home/org/app`.
- An unknown alias, or a repository the selected instance does not declare, is an error. The selector never falls through to another instance.
- A bare selector that matches both a Forgejo repository and a `github`/`gitlab` declaration is ambiguous. Qualify the Forgejo repository instead. A bare glob that matches only Forgejo repositories (such as `fj/*` next to an unrelated `github` entry) is not ambiguous. Two globs are ambiguous only when some path matches both, so `org/[ab]` next to a declared `org/[cd]` is not.
- `repos install` validates the whole selection, including every selector left for `github`/`gitlab`, before it writes to any forge. `repos uninstall` asks for one confirmation covering every selected repository, Forgejo and `github`/`gitlab` together, before it tears anything down.
- With no selector, `repos install` and `repos status` act on every declared repository. `repos uninstall` always needs explicit selectors.

### Forgejo credentials

Each instance reads its API token from `FULLSEND_FORGEJO_<NORMALIZED_ALIAS>_TOKEN`. To normalize the alias, uppercase it and replace each run of non-alphanumeric characters with one underscore. For example, alias `home` reads `FULLSEND_FORGEJO_HOME_TOKEN` and alias `code-berg` reads `FULLSEND_FORGEJO_CODE_BERG_TOKEN`. Two aliases that normalize to the same variable are rejected. Tokens are never read from or written to `repos.yaml`.

The command resolves selectors first. It then gets a credential for every
selected instance, and only then makes its first Forgejo write. Each selected
instance tries these sources in order:

1. Its `FULLSEND_FORGEJO_<NORMALIZED_ALIAS>_TOKEN` variable. When the variable
   is set, the CLI uses it and skips the keyring and OAuth.
2. An OAuth token cached in the operating-system keyring (macOS Keychain,
   Windows Credential Manager, or the Secret Service on Linux). This source
   needs `oauth.client_id` on the instance. The CLI refreshes an expired
   token, then checks the token against the instance. When the instance
   rejects it, for example because you revoked it, the CLI removes it from
   the keyring.
3. An interactive browser login. This source also needs `oauth.client_id`,
   and runs only when the command runs in a terminal.

A selected instance that still has no credential fails the command. The error
names each alias and variable, and the command changes nothing. The CLI
reports every such instance before any login starts, so it asks you to log in
only when the command can succeed. A non-interactive command (CI, or stdin not
a terminal) never opens a browser: it uses a usable cached token or fails. The
CLI never contacts or prompts for an unselected instance, and never uses one
alias's token for another. The CLI sends the API token only to the configured
URL. The Forgejo client refuses to follow any redirect, so a redirect cannot
carry the token to another origin or over plain HTTP.

#### OAuth login

To turn on browser login for an instance, register a public OAuth2
application on it:

1. In Forgejo, open **Settings → Applications → Manage OAuth2 applications**.
2. Clear **Confidential client**.
3. Set the redirect URI to `http://127.0.0.1/callback`. Forgejo accepts any
   port on a loopback redirect URI, so the CLI can listen on a random local
   port.
4. Put the application's client ID in `forgejo.instances[].oauth.client_id`.

The client ID is not secret. The login uses no client secret, and
`repos.yaml` rejects a `client_secret` field. Older `fullsend` CLIs reject a
manifest that sets `oauth.client_id`, so use a CLI version with OAuth support.

The login uses the Authorization Code flow with PKCE (`S256`). Forgejo
redirects the browser to a listener on `127.0.0.1`, and the CLI rejects a
callback whose `state` value does not match. The authorize and token endpoints
(`/login/oauth/authorize` and `/login/oauth/access_token`) keep the base URL's
path prefix. The CLI waits up to five minutes for the browser callback. It
writes prompts and progress to stderr, so `--json` output stays parseable.

::: warning OAuth tokens carry your full Forgejo permissions
Forgejo does not implement OAuth scopes, so an OAuth token can act with your
full Forgejo user permissions on that instance. That covers every repository,
organization, and setting your account can reach, not only the selected
repositories. Before each login the CLI explains this and asks you to confirm
(`[y/N]`). If you decline, the CLI opens no browser and the command fails.
Prefer a scoped access token in `FULLSEND_FORGEJO_<NORMALIZED_ALIAS>_TOKEN`;
it always takes precedence. Only the local CLI uses the OAuth token. Agent
workflows never use it.
:::

The CLI stores the access and refresh tokens only in the operating-system
keyring, under the service name `fullsend-forgejo-oauth`, keyed to the alias,
base URL, and client ID. It never writes them to `repos.yaml` or prints them.
If the CLI cannot read or write the keyring, for example on a headless Linux
host without a Secret Service, it warns. It then uses the token for the
current command only, and asks you to log in again next time. To sign out,
delete the `fullsend-forgejo-oauth` entry from your keyring, or revoke the
application under **Settings → Applications** on the instance.

### Forgejo workflow hosts

Fullsend's Forgejo workflows run on the same Forgejo instance as the repositories that use them; no generated workflow reference points at GitHub or at another instance. Each instance either declares one workflow-host repository, or its repositories vendor their own copy of the workflows:

```yaml
forgejo:
  instances:
    - alias: home
      url: https://git.example.com/forgejo
      repos:
        - name: fullsend/workflows
          workflow_host: true    # receives the published workflow bundle
        - name: org/app          # pins its shim to the bundle on fullsend/workflows
        - name: org/standalone
          vendor: true           # carries its own copy; needs no host
```

- **Workflow bundle.** The bundle holds Fullsend's reusable Forgejo workflows and their helpers. Its version is derived from its content, so a new `fullsend` release that changes the bundle produces a new version. `repos install` publishes the bundle to the workflow host in a single commit on its default branch and tags that commit `fullsend-bundle-<version>`. Running install again makes no changes until the bundle changes.
- **Consumer shims.** Every non-host repository receives `.forgejo/workflows/fullsend.yml`. In a non-vendored repository the shim calls the host's `.forgejo/workflows/fullsend-dispatch.yml` by the instance's full URL, including any path prefix, pinned to the tagged commit SHA. That reference is immutable. Before pinning, install checks that every bundle file at the tagged commit matches the bundle, so a moved or hand-made tag is refused. A vendored repository receives the bundle files and a shim that calls its local copy.
- **Missing host.** When a selected non-vendored repository's instance declares no workflow host, `repos install` fails before any credential lookup or write and names the instance. Declare a host with `workflow_host: true`, or set `vendor: true` on the repository (or `defaults.vendor: true`). An instance has at most one workflow host, and a workflow host cannot set `vendor: true`.
- **Install order.** A host selected in the same run is published before its consumers, so the consumers pin the new version. When the host is not selected, install only reads its tag. If the current bundle version has not been published, the consumer fails and names the `repos install` command for the host.
- **Uninstall protection.** `repos uninstall` refuses to remove a workflow host's bundle while any non-vendored repository on the same instance is still declared in `repos.yaml`. It lists those consumers and keeps the host's manifest entry. Uninstalling the consumers in the same run, or removing them from the manifest first, releases the host. A consumer whose workflow files are left in place (for example because its index lost the ownership marker) does not release the host. Only consumers declared in `repos.yaml` can be checked; repositories outside the manifest that call the host are not detected. Version tags are kept on uninstall, so a pinned commit stays reachable.

### Forgejo lifecycle

The Fullsend-managed resources on Forgejo are the managed `.fullsend/config.yaml`, which carries the ownership marker and `defaults.config`, and the workflow files above. A workflow host receives only the bundle. `.fullsend/forgejo-workflows.yaml` lists the workflow files Fullsend owns in each repository; only files it lists are updated or removed, and it can claim only paths under `.forgejo/workflows/fullsend` or `.fullsend/forgejo` (which includes the index itself). It can never claim `.fullsend/config.yaml`, which keeps its own ownership marker check. The index carries a `version` field (currently `1`); a newer version makes install and uninstall stop with an upgrade hint. A workflow update is committed together with a conditional rewrite of the index revision that authorized it, so ownership withdrawn concurrently rejects the commit. Install verifies every bundle file at a newly created tag before any consumer is pinned to it, and a shim's workflow reference is pinned to a full commit SHA.

- `repos install` creates missing files and rewrites drifted ones. Running it again makes no changes. A `.fullsend/config.yaml` without the ownership marker, or a workflow file that exists but is not listed in `.fullsend/forgejo-workflows.yaml`, is never overwritten: install reports an error for that repository before writing anything to it. Updates and deletes are conditional on the revision that was checked, so a file replaced in between causes a conflict error instead of an overwrite or delete. The workflow files of a repository change together in one commit. `--dry-run` reports what would change without writing.
- `repos status` is read-only. Each selected repository is reported as `up-to-date`, `drift`, `not-installed`, `unmanaged` (a file Fullsend does not own), or `error`, in a `FORGEJO REPO` table or in the `forgejo` array of `--json` output. A workflow host also reports drift when the current bundle version is not tagged, and a consumer when its shim is not pinned to the current version. Each `--json` result carries a `role` of `workflow-host` or `vendored` (omitted for a consumer). A non-vendored repository whose instance declares no workflow host is reported as `error` by `repos status`, not only by `repos install`; this includes repositories installed before workflow hosts existed. To migrate, declare the instance's host with `workflow_host: true`, or set `vendor: true` on the repository (or `defaults.vendor: true`). Any state other than `up-to-date` gives a non-zero exit code. In `--json` output, `summary` covers only the `github`/`gitlab` repositories; Forgejo results appear only in the separate `forgejo` array, so a run that selects only Forgejo repositories has an empty `repos` array and a zeroed `summary` even when a Forgejo repository errored. Check the `forgejo` array or the exit code.
- `repos uninstall` deletes the managed files and then removes the repository's entry from `repos.yaml`. A file Fullsend does not own is never deleted. The entry is removed only when teardown succeeded. A repository whose `.fullsend/forgejo-workflows.yaml` is missing has no ownership record: if a shim or dispatch workflow file remains at `.forgejo/workflows/fullsend*`, uninstall reports the repository as `unmanaged`, keeps the file, and keeps the `repos.yaml` entry, where earlier versions reported `not-installed`. Delete the file by hand to finish the removal. `--uninstall-only`, `--manifest-only`, `--dry-run` and `--yes` behave as they do for other forges. Forgejo file changes are committed directly to the default branch, whether or not `--direct` is set.

Forgejo agent stages are tracked separately under [#9642](https://github.com/fullsend-ai/fullsend/issues/9642).

## See also

- [Getting Started](../guides/getting-started/) — Standard per-repo installation
- [Configuring GitLab](../guides/getting-started/configuring-gitlab.md) — GitLab getting-started guide
- [Operations](../guides/getting-started/operations.md) — Day-2 administration
- [CLI Internals](../guides/dev/cli-internals.md) — Command structure and implementation details
