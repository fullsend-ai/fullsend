# Pre-Flight Release Check

Part of the [cutting-releases](SKILL.md) skill.

Run this audit **before** tagging. The goal is to verify that moving
the `v0` reusable-workflow tag will not break downstream consumers,
and to identify what needs post-flight verification.

Complete the tool check (SKILL.md step 0) first: this audit runs `git`
and `gh`.

Start by fetching the latest remote state:

```
git fetch origin --tags --force
```

You loaded this skill from the local checkout, which may be behind
`main`. Compare the skill's files with `origin/main`:

```
git diff --stat HEAD origin/main -- skills/cutting-releases/
```

If the output is not empty, your copy of the skill is stale. Update the
checkout as in step 1 of [SKILL.md](SKILL.md)
(`git checkout main && git pull --tags --force`). Then stop, re-read
SKILL.md, this file and [post-flight.md](post-flight.md), and start
the skill again from the top. Do nothing else first. If the output is
empty, continue.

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

## A4. Check the image builds

Sandbox Images and Runner Image run on `main` pushes as well as tags,
and neither is part of the release gate. A broken build on `main` is
usually broken on the tag too: v0.57.0 shipped with no runner image,
and every GitLab job failed to pull it. Check the latest runs:

```
gh run list --workflow=sandbox-images.yml --branch main --limit=3
gh run list --workflow=runner-image.yml --branch main --limit=3
```

A failure on the latest `main` run is a NO-GO until it is fixed or
shown to be a flake. List the image changes since the last final; the
repin issue (SKILL.md step 8) quotes them:

```
git log --oneline --no-merges v0..origin/main -- images/ .github/workflows/sandbox-images.yml .github/workflows/runner-image.yml .github/scripts/openshell-version.sh
```

## A5. List PRs the hold window will block

From the RC push until the final tag, PRs touching the images must not
merge (SKILL.md step 7). List the open ones so their owners can be told:

```
gh pr list --state open --limit 100 --json number,title,files \
  --jq '.[] | select([.files[].path] | any(startswith("images/") or . == ".github/workflows/sandbox-images.yml" or . == ".github/workflows/runner-image.yml" or . == ".github/scripts/openshell-version.sh")) | "#\(.number) \(.title)"'
```

## A6. Confirm carry-in items

Ask the user whether anyone asked for specific changes to ship in this
release, for example a fix for a security advisory that is still a
draft, or a sandbox tool bump with a note for the release text. For
each one, confirm its merge commit is on `main`:

```
git merge-base --is-ancestor <merge-sha> origin/main && echo included
```

An ancestor check stays true after a revert, so also confirm the
change is still in the tree, for example by reading the changed lines
at `origin/main` or running the fix's regression test.

Record how each item must be described. A fix for a draft advisory gets
neutral wording everywhere the release is public: the tag message
(SKILL.md step 6), the repin issue (step 8), the highlights (step 11)
and the announcement (step 13). Its owner is told the version at step
14. Commit subjects on `main` are already public and land in the
generated changelog as they are; if one names the advisory, raise it
with the advisory owner before tagging.

## A7. Write the migration note

Each release whose changes need action from administrators gets an entry
in [Upgrading fullsend § Migration notes](../../docs/guides/getting-started/upgrading.md#migration-notes).
List the breaking commits since the last final:

```
git log --no-merges --format='%h %s' v0..origin/main | grep -E '^[0-9a-f]+ [a-z]+(\([^)]*\))?!:'
```

Read each commit's `BREAKING CHANGE:` trailer and the findings of steps A
to C. Draft the entry for the target final version, following
[Adding a migration note](../../docs/guides/getting-started/upgrading.md#adding-a-migration-note).
Leave out changes that need no action from an administrator. A fix for a
draft advisory (step A6) gets neutral wording here too.

Show the draft to the user with `AskUserQuestion`, then open a `docs:` PR
with it. Merge it before the RC tag (SKILL.md step 6), so the tag and its
versioned docs include the entry. If the release has no change that needs
action, write no entry. A missing entry is not a NO-GO, but report it in
step G.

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
| Image builds on `main` (sandbox, runner) | ... | — |
| PRs held during the release | ... | — |
| Carry-in items | ... | No/Yes |
| Migration note | merged / PR open / not needed | — |
| Scaffold templates | ... | No/Yes |
| CLI / internal | ... | No/Yes |

List the post-flight check areas identified in step F.

Give a **GO / NO-GO** verdict. Do not proceed until the user confirms.
