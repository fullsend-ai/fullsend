# Workflow Contracts

## Daily installation drift

The managed GitHub caller schedules `reusable-repos-drift.yml` once a day
on the default branch. The caller supplies no token or report. Pin the
workflow to the reviewed fullsend commit for the repository's `fullsend_ref`.
The following example shows the schedule and permissions for that job.
Replace `<reviewed-sha>` with the full commit SHA.

```yaml
on:
  schedule:
    - cron: '23 5 * * *'

permissions: {}

jobs:
  drift:
    if: github.event_name == 'schedule' && github.event.repository.fork == false
    permissions:
      contents: read
      id-token: write
      issues: write
    uses: fullsend-ai/fullsend/.github/workflows/reusable-repos-drift.yml@<reviewed-sha>
```

This is the caller contract. Install does not generate the schedule yet.
Enable it only after the mint supports `installer/read` for the scheduled
workflow on the calling repository. The repository needs Issues enabled,
`FULLSEND_MINT_URL` and a root `repos.yaml` that selects the repository.

The vendor collector copies all `reusable-*.yml` files. That copy of
the drift workflow has no CLI source. Even a vendored installation
must call the pinned upstream workflow. The scan checks the workflow
repository and commit before checkout and refuses a local copy.

The daily build is intentional. The shared CLI installer can find a
release tag for a commit, but it cannot yet verify that the release
binary was built from that commit. The scan instead checks that the
checkout matches `job.workflow_sha` and builds from those sources.
If that check fails, it stops before requesting an installer token.

The scan reads the scheduled commit in a separate checkout, requests a short-lived
read token for this repository and runs `repos status --json` with
`--repo`. A nonzero exit can mean drift, a missing installation or a
failed read. A failed read or incomplete report fails the check and
leaves any existing issue alone. This includes an unknown managed
configuration schema, even when status counts it as drift.

Only the publisher can write issues. It uses `GITHUB_TOKEN` to check
the current branch tip and maintain one **Fullsend installation drift**
issue. It publishes counts by category and a local command to inspect the
differences. Values, diagnostics and the installer token stay out of the
issue. A missing or outdated managed block counts as CODEOWNERS drift.
The manifest protection verdict alone does not count as drift.
A clean check closes the issue. If drift returns, the publisher
reopens it. Runs are serialized per repository.

## Dispatch and credentials

**Dispatch routing:** GitHub stage routing lives in the repo's `reusable-dispatch.yml` (at `.github/workflows/reusable-dispatch.yml`), which per-repo shims call. The per-org scaffold `dispatch.yml` was removed with per-org mode ([#8067](https://github.com/fullsend-ai/fullsend/issues/8067)), so there is no second copy to keep in sync. The GitLab scaffold no longer uses a native `merge_request_event` dispatch path (see [#7322](https://github.com/fullsend-ai/fullsend/issues/7322)); the leftover `fullsend-dispatch.yml` stub was dropped in [#7707](https://github.com/fullsend-ai/fullsend/issues/7707) and the version marker now lives in `fullsend-pipeline.yml`. GitLab events use a hybrid dispatch model. Where the webhook fast path is provisioned, a project webhook delivers issue, merge-request, and note events conditionally through a pipeline-trigger URL to `fullsend-dispatcher.yml`; the cron poller (`fullsend-poll.yml`) remains the backstop for every event, including MR open, merge, and closed-unmerged. Provisioning is deferred, and polling is the active path, whenever a readiness gate is unmet (for example the dispatcher, wrapper, or default-branch protection is not ready, or the project has other jobs or dispatcher execution configuration a trigger pipeline would run) or the trigger token's owner would hold more than Developer access. Either way the agent pipelines run on the protected default branch: as API-triggered pipelines (`source=api`) when the Poller credential dispatches them, or as `source=pipeline` pipelines when a poll or dispatcher job running as the trigger-only account starts them with its `CI_JOB_TOKEN` (only after the install-recorded dispatch activation, [#8438](https://github.com/fullsend-ai/fullsend/issues/8438)). Protected CI/CD variables are unavailable on unprotected MR refs, which is why native MR pipelines cannot run agent stages. When built-in harness triggers land (#2896-2901), poller routing can be replaced by `fullsend dispatch --input-driver json`.

**Secret threading:** GHA reusable workflows do not inherit secrets — they must be explicitly forwarded by every caller. (Repository and organization-level `vars` are automatically visible inside called reusable workflows and do not need forwarding.) When any reusable workflow (`.github/workflows/reusable-*.yml`) adds a new `secrets:` or `inputs:` (`workflow_call`) entry, trace the caller chains and ensure every hop forwards the new entry:

- **Per-repo chain:** shim template → `reusable-dispatch.yml` (stage logic for triage/code/review/fix/retro/prioritize is inlined directly as jobs per [ADR 62](../ADRs/0062-dispatch-version-skew.md) — there is no separate `reusable-<agent>.yml` hop for the dispatch path; thread new secrets/inputs into the relevant inline job). Exception: `prioritize.yml` is installed per-repo as a thin caller that receives `workflow_dispatch` from the scheduler and calls the remaining standalone `reusable-prioritize.yml` directly, bypassing the dispatch shim. The per-org scaffold thin callers and standalone stage workflows were removed ([ADR 44](../ADRs/0044-deprecate-per-org-installation-mode.md)).

**Silent failures and required-flag consistency:** Omitting a secret that is `required: true` at every hop in the chain fails loudly at workflow-call validation time and self-enforces. However, a secret whose `required` flag is `false` at any upstream hop can still arrive as an empty string at a downstream `required: true` consumer — GitHub Actions' required-secret validation only checks key presence, not that the resolved value is non-empty. The standalone prioritize workflow also passes optional GCP inputs to the fullsend action and leaves credential preparation to `fullsend run`, matching dispatch. An explicit `fullsend_version` override with both GCP credentials supplied also runs the compatibility GCP preparation step. Every shipped agent job passes `--check-default-branch-kill-switch`, so the override must name a CLI that has that flag, which first ships in the release after v0.59.0; an older CLI stops on it. Per-repo GCP inputs are optional because an OpenAI-only repository does not use them; for the fleet harnesses' optional GCP mount, `fullsend run` rejects missing credentials before the pre-script on Vertex. Treat a missing forwarding hop as a correctness bug, not a cosmetic issue.

**OWNERS-file authorization:** `has_repo_permission` in `reusable-dispatch.yml` supports an opt-in OWNERS-file path gated by `owners_file` in the `authorization` providers list in `.fullsend/config.yaml`. When enabled, the function checks the repo-root `OWNERS` (and `OWNERS_ALIASES` if present) before falling back to the collaborator API. Approvers get write-equivalent access; reviewers get triage-equivalent. `TestDispatchPerStageAuthorization` checks `has_repo_permission` including OWNERS role-mapping invariants. The Go harness-dispatch path (`AuthCheckEvent` in `internal/harnessdispatch/authorize.go`, shared by `fullsend dispatch` and its `--route` mode) has equivalent OWNERS resolution via `internal/owners`; changes to the OWNERS schema or role mapping must be kept in sync across both implementations.

**Security — consuming threaded inputs:** When a newly-threaded entry carries user- or event-controlled data, consume it via `env:` in the final `run:` step — never interpolate `${{ ... }}` directly into a shell block (see the Security note atop `reusable-dispatch.yml`). This prevents the GHA script-injection class of bugs the project defends against elsewhere.

**Release signing identity:** `fullsend self-update` only installs a release whose `checksums.txt` was signed by `.github/workflows/release.yml`, for the release tag, on a GitHub-hosted runner (`internal/selfupdate/verify.go`). Installed CLIs have this built in, so renaming that file or moving its GoReleaser step to another workflow breaks their updates. If the identity has to change, also update `docs/cli/self-update.md`, which shows it.

**When reviewing PRs:** If a diff adds or renames a `secrets:` or `inputs:` entry in a reusable workflow, check that all callers have been updated. Flag a missing forwarding hop as a medium-severity or higher finding. New secrets/inputs must be forwarded only to the hop(s)/stage(s) that need them — do not use `secrets: inherit` as a substitute for explicit forwarding (`OTEL_EXPORTER_OTLP_TRACES_HEADERS`, for example, is explicitly forwarded to every inline stage job in `reusable-dispatch.yml` because each stage runs an agent that emits traces). `workflow_call_alignment_test.go` already automates much of this verification — see `TestWorkflowCallInputAlignment` (validates required inputs/secrets are threaded through the scaffold thin callers) and `TestOTELHeadersSecretThreading` (bespoke test for optional secrets). For new optional secrets/inputs, extend those tests or add a similar one rather than relying solely on manual tracing.

## Vendored reusable workflows

When adding or removing a `.github/workflows/reusable-*.yml` file, update
`vendoredReusableWorkflows` in `internal/scaffold/vendormanifest.go`.
The checkout collector discovers these files by name. The embedded path
list and cleanup use the manifest. Run
`go test ./internal/scaffold -run 'TestVendoredReusableWorkflowsMatchRepo|TestEnumerateVendoredPathsMatchesCollectInCheckout'`
to check that they agree.

## Repository apply preflight

The managed `.github/workflows/fullsend-repos.yml` caller invokes
`reusable-repos-apply.yml` without inputs or secrets. Only a push to the
default branch of a non-fork repository qualifies. The job checks the
caller path and commit, compares the root trees of the push, and reads
only the new `repos.yaml` blob. It skips a removed or unchanged file.
A push may replace a directory or symlink with a regular manifest. The
pushed and current versions must both be regular files.
Creating the default branch has no base commit to compare, so the job
skips that push without preparing a token request. Add the first manifest
in a bootstrap PR against an existing branch.

This first stage handles a single GitHub repository with a `fullsend_ref`
pinned to the exact upstream workflow commit. The GitHub hostname and
upstream repository name are case-insensitive. As in `repos install`, the
repository must select `inference.auth` or configure a complete inference
gateway. Preflight rejects presets and unresolved refs. It builds the CLI
from that commit and checks the current manifest
again after the build. A later push to other files can leave the run valid.

The job has only `contents: read`. Only a qualifying push reaches request
preparation. No token is requested and nothing is installed. Before
enabling writes, verify the caller claims on a real push and rerun
([ADR 0184](../ADRs/0184-bind-installer-write-to-the-caller-and-the-manifest-push.md)),
connect the installer policy, and recheck freshness before the first write.
Run `go test -v ./hack/check-repos-apply` with Node.js, Bash and jq to
exercise the workflow and mint action with simulated responses.

## Repository preview comments

`reusable-repos-preview.yml` publishes the result of a separate read-only
planning job. It has no checkout, installer token or identity token. The
caller must skip both jobs on fork pull requests and select only changes
to the root `repos.yaml`. The publisher also checks the event, changed
files and current PR head.

The installer vendors the workflow only. The planning job must reference
the action in fullsend. Pin both references to the same reviewed release
commit, replacing `<reviewed-sha>` with its full SHA.

- Planning step: `fullsend-ai/fullsend/.github/actions/repos-preview@<reviewed-sha>`
- Comment job: `fullsend-ai/fullsend/.github/workflows/reusable-repos-preview.yml@<reviewed-sha>`

Install the released CLI for that commit. If the manifest pins a semantic
version and the CLI cannot identify its version, the preview reports that
it could not verify the CLI version.

Supply the short-lived installer read token as `GH_TOKEN` for the planning
step only and make the proposed `repos.yaml` available as a regular file
at the workspace root.
Keep the action and CLI outside the pull request's control. The job needs
no permission to write comments. The action runs only a dry run for
`GITHUB_REPOSITORY`. It preserves the command's exit status and exposes its
`report` output even when a prerequisite is missing. Forward this output
to the publisher. It contains outcomes, component names and action kinds.
Keep raw errors, variable values and manifest edits out of job outputs.

The report must describe only the calling GitHub repository. Send
`installer_access` as `available` or `missing` only when the planning job
can establish that result. Use `unknown` for a failed access check.
If a missing App prevents the dry run, leave `report` empty and set
`installer_access` to `missing`. Allow the comment job to run on a failed
plan so the reviewer sees the prerequisites. A failed or unusable report
also fails the comment job after posting. The comment distinguishes an
empty input, a failure before any repository result and an unusable
report. It shows the local dry-run command for troubleshooting and omits
raw diagnostics.

The publisher updates its own comment with the calling repository's
`GITHUB_TOKEN` and needs only `pull-requests: write`. It runs only when
called. Installing fullsend does not yet add a caller for it.

## Shared repos caller

Use `scaffold.ReposCallerPath` (`.github/workflows/fullsend-repos.yml`)
for the bootstrap PR, upgrades, the managed CODEOWNERS entry and the
caller checks in the reusable workflows. `RenderReposCaller` takes the
reviewed upstream commit SHA and the workflow paths from that commit. It refuses
to render until the plan, preview publisher, apply and drift workflows
are all present. The installer does not yet emit this file.

| Event | Route | Access |
| --- | --- | --- |
| Same-repository PR changing the root `repos.yaml` | Preview | Installer read, separate PR comment |
| Default-branch push changing the root `repos.yaml` | Apply | Installer write after verification |
| Daily schedule at 05:23 UTC | Drift | Installer read, separate issue publisher |

Before reading the manifest or requesting installer access, the upstream
plan workflow checks that `github.workflow_ref` names the managed caller
in the event repository at the PR merge ref and that `github.workflow_sha`
matches the event SHA. Only the owner and repository names ignore case.
The separate `job.workflow_sha` pins the trusted Fullsend code.

The plan reads the regular `repos.yaml` blob at the PR head, which can
differ from the merge commit. It checks the 1 MiB limit before downloading the blob
and verifies its byte count. It does not check out PR code or load files
from the PR alongside the manifest. A manifest that needs a local preset can fail
the preview. The job builds the CLI and loads the actions from the same
upstream commit. Before requesting a token, the plan uses the CLI's manifest
parser to check that `github.url` matches the runner's `GITHUB_SERVER_URL`.
An omitted URL defaults to `https://github.com`. A mismatch stops the plan
before any authenticated dry-run reads. The plan then checks that the PR
is still open at the same head in the same repository. A stale run skips
the token request and the comment. Only the preview step receives the installer read token.
The publisher receives a filtered report and an access status.

### Apply on merge

The caller's event filters select jobs. A scheduled run can only select
drift. The mint authenticates the trusted reusable apply workflow at its
reviewed, immutable revision and enforces the repository, push event and
default-branch restrictions. It needs no list of allowed caller files.

Before requesting `installer/write`, the reusable apply workflow must
verify both conditions using GitHub's run and push data. Caller inputs
cannot establish either condition.

1. `github.workflow_ref` names the managed caller in the event repository
   at the full default-branch ref. Only the owner and repository names
   ignore case. The full workflow path and ref must match exactly.
   Require `github.workflow_sha` to equal `github.sha`.
2. Comparing the push event's `before` and `after` commits shows a change
   to the root `repos.yaml`.

If either check fails or cannot be completed, stop before the token
request. Apply only the triggering commit. Repeat
the checks on a re-run of the original merge. In a sandbox, verify that a
different caller on the same qualifying push makes no `installer/write`
request.
