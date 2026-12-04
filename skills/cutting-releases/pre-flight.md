# Pre-Flight Release Check

Part of the [cutting-releases](SKILL.md) skill.

Run this audit **before** tagging. The goal is to verify that moving
the `v0` reusable-workflow tag will not break downstream consumers,
and to identify what needs post-flight verification.

Start by fetching the latest remote state:

```
git fetch origin --tags --force
```

## A. Audit reusable workflow changes

```
git diff v0..origin/main -- .github/workflows/reusable-*.yml
```

For each changed workflow, read the full diff and check:

- **Inputs:** Were any inputs removed or renamed? Were required inputs
  added without defaults? These are breaking — callers will fail.
- **Outputs:** Were any job outputs removed or renamed? Callers that
  reference them will break.
- **Secrets:** Were new secrets added to `secrets:` blocks? Callers
  must already have those secrets or the workflow will fail silently.
- **Environment variables:** New env vars passed to steps are additive
  and safe. Changed env var names used in conditionals may alter
  behavior.
- **Job/step IDs:** Renamed job IDs break `needs:` references in
  caller workflows.
- **Permissions:** Changes to `permissions:` blocks may fail if the
  calling workflow's token doesn't grant the new scopes.

As a mechanical backstop, grep for removed or renamed identifiers:

```
git diff v0..origin/main -- .github/workflows/reusable-*.yml | grep -E '^\-\s+(\w+:)' | grep -v '^\-\s*#'
```

Cross-reference any removed lines against caller workflows to confirm
they are unused before classifying as safe.

Classify each change as:
- **Additive** (new optional inputs, new env vars) — safe.
- **Default change** (different default values) — note for migration.
- **Breaking** (removed/renamed inputs, outputs, jobs, new required
  secrets) — block the release until resolved.

## A2. Check agents repo state

Agents is not just tagged by the release workflow — it gates it. Agents'
functional tests run against the release tag *before* GoReleaser
publishes anything, so an unhealthy agents `main` blocks the whole
release, not only the agents tag. Verify agents is in a healthy state:

```
gh run list --repo fullsend-ai/agents --limit=5
```

Check for open PRs that should be merged before releasing:

```
gh pr list --repo fullsend-ai/agents --state=open --limit=5
```

If there are critical open PRs, resolve them before proceeding.

## A3. Check the functional-tests gate pin

`.github/workflows/release.yml` pins `validate-agents` to a commit of
agents' `functional-tests.yml`, and pull requests never run that pin, so
a stale one only fails at tag time (as on `v0.44.0-rc.1`). Show what
changed in the file since the pin:

```
grep -oE 'functional-tests\.yml@[a-f0-9]{40}' .github/workflows/release.yml
gh api "repos/fullsend-ai/agents/compare/<pin-sha>...main" \
  --jq '.files[] | select(.filename == ".github/workflows/functional-tests.yml") | .patch'
```

`<pin-sha>` is the 40-character SHA after the `@`.

Bump the pin before `rc.1` only if the pinned copy lacks something the
gate needs: tool versions, schema, secrets or permissions. Additive
changes, such as a new optional input or a longer timeout, do not need a
bump.

## B. Audit scaffold and template changes

```
git diff v0..origin/main -- internal/scaffold/fullsend-repo/
```

Scaffold files are deployed at `github setup` time, not consumed live
via `@v0`. Changes here affect **new installs and re-scaffolds only**.
Review for:

- **Infrastructure scripts** (`scripts/`): Changed scripts that run
  inside agent sandboxes or during setup.
- **Workflow templates** (`.github/workflows/`): Templates that get
  copied into target repos at scaffold time.

These do not require post-flight verification against running systems,
but note significant behavior changes for the release summary.

## C. Audit CLI and function changes

```
git log --oneline v0..origin/main -- cmd/ internal/
```

For commits touching `cmd/` or `internal/cli/`, read the diffs and
check:

- **Renamed flags or sub-commands:** Deprecated aliases must be
  preserved via `MarkDeprecated` + `MarkHidden`. If a flag was
  removed without an alias, this is breaking.
- **Changed defaults:** Pool names, regions, WIF provider names, or
  project ID defaults that differ from the previous release require
  a migration note in the release summary.
- **New sub-commands or flags:** Additive, safe. Note for changelog.
- **Behavioral changes in `internal/`:** Read the changed functions
  to understand if existing workflows (mint enroll/unenroll, inference
  provision, app setup) behave differently. Check backward compat by
  verifying the old invocation still works.

## C2. Check for hosted mint changes

This step and post-flight step B4 are interim: maintainers have not yet
settled hosted mint deploy ownership or the deploy model (ADR 0068 expects
GitOps, [#1263](https://github.com/fullsend-ai/fullsend/issues/1263)).

Merged mint fixes do not reach the hosted mint until someone redeploys
it, and nothing else triggers that redeploy. List the mint code changes
in this release:

```
git log --oneline v0..origin/main -- internal/mintcore/ internal/mint/ internal/dispatch/gcf/
```

These paths hold the Cloud Function source that `fullsend mint deploy`
ships to the hosted mint (see
[When to redeploy](../../docs/guides/infrastructure/mint-administration.md#when-to-redeploy)).
Empty output means no redeploy is needed. Otherwise, the hosted mint
needs a redeploy in post-flight step B4. The person cutting the release
performs it (provisional). If that person has no access to the hosted mint project,
identify now which maintainer will run the redeploy.

## D. Check CI on main

```
gh run list --branch=main --limit=5
```

All recent runs should be passing. If E2E tests are failing, investigate
before releasing.

## E. Check fullsend-ai runs as a main-branch signal

The `fullsend-ai/.fullsend` repo references reusable workflows via
`@main` (not `@v0`). This means its recent runs already exercise the
exact commit we are about to tag. Use this as a pre-flight signal:

```
gh run list --repo fullsend-ai/.fullsend --limit=5
gh run list --repo fullsend-ai/fullsend --limit=5
```

If recent runs are passing, that is evidence the reusable workflows on
`main` work correctly and moving `v0` to this commit is low-risk.

If recent runs are failing, investigate whether the failures are related
to reusable workflow changes. Workflow-resolution errors or permission
failures are blockers. Unrelated agent runtime errors are not.

## F. Identify post-flight check areas

Based on the changes found in steps A–C, determine what needs
post-flight verification after the `v0` tag moves:

- **Reusable workflow changes** → verify workflow runs in downstream
  `@v0` consumers (outside fullsend-ai) resolve correctly and pass.
- **New secrets or permissions** → verify affected workflows don't
  fail on missing secrets.
- **CLI default changes** → note migration steps for existing
  installs in the release summary.
- **Mint code changes (step C2)** → redeploy and verify the hosted mint
  in post-flight step B4.
- **No reusable workflow changes** → post-flight can be limited to
  confirming the release artifacts built correctly.

Note: `fullsend-ai/.fullsend` uses `@main`, not `@v0`, so its runs
are not useful for post-flight `v0` verification. Post-flight checks
should focus on other downstream consumers that reference `@v0`.

## G. Present summary

Summarize findings to the user in a table:

| Area | Changes | Breaking? |
|------|---------|-----------|
| Reusable workflows | ... | No/Yes |
| Functional-tests gate pin | current / needs bump | — |
| Scaffold templates | ... | No/Yes |
| CLI / internal | ... | No/Yes |
| Hosted mint | redeploy needed (owner) / none | — |

List the post-flight check areas identified in step F.

Give a **GO / NO-GO** verdict. Do not proceed until the user confirms.
