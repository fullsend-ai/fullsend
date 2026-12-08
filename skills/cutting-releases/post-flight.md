# Post-Flight Verification

Part of the [cutting-releases](SKILL.md) skill.

Run after the version tag is pushed and the CI workflows complete.
The release workflow automatically moves the `v0` floating tag after
GoReleaser succeeds (skipped for pre-release tags). Focus on the areas identified during pre-flight
step F.

## A. Wait for CI workflows

Wait for the Release workflow and the Sandbox Images workflow, both
triggered by the `v*` tag push, to complete. Sandbox Images also runs
on `main` pushes, so scope both lists to the tag:

```
gh run list --workflow=release.yml --branch <tag> --limit=1
gh run list --workflow=sandbox-images.yml --branch <tag> --limit=1
```

Both must pass before proceeding. If either fails, investigate and
resolve before continuing — a broken release or sandbox image affects
all downstream consumers.

## B. Verify the release artifacts

```
gh release view <tag>
```

Check that the title, changelog, and binary assets look correct. Breaking
commits (`!` in the subject) should be listed first under **Breaking
Changes**.
Verify the release is not marked as a draft.

## B2. Verify agents validation and tag

The release workflow gates **publication itself** on functional test
validation. `resolve-agents` verifies the tag and checks the gate
secrets, `validate-agents` runs agents' functional tests against the
release tag, and only then does `release` run GoReleaser. `tag-agents`
pushes the version tag to agents last. Every failure path sends a Slack
notification.

Verify the release jobs succeeded:

```
gh run view <run-id> --repo fullsend-ai/fullsend --json jobs \
  --jq '.jobs[] | select(.name | test("^(resolve-agents|validate-agents|recheck-tag|release|tag-agents)")) | {name, conclusion}'
```

`validate-agents / gate` is skipped on tag pushes; that is expected.
If `resolve-agents`, `validate-agents` or `recheck-tag` failed (the
last means the tag moved during the gate), the release was
blocked before publishing: no binaries, no GitHub Release, no moved
`v0` tag, and no agents tag. Step B above will show nothing to verify.
Pick the recovery from "When a release run fails" in the SKILL.md
Notes: a flake, an agents-only fix and a fullsend fix each need a
different action.

If only `tag-agents` failed, the fullsend release shipped but agents
was not tagged; fix that job's cause and re-run it.

If all jobs succeeded, verify the tag and release exist on agents:

```
gh release view <tag> --repo fullsend-ai/agents
```

Verify the agents tag includes the repin (SKILL.md step 8). The tag
is the agents `main` commit the gate validated, which can be later than
the repin merge:

```
gh api repos/fullsend-ai/agents/compare/<repin-merge-sha>...<tag> --jq .status
```

`<repin-merge-sha>` was recorded in SKILL.md step 8.4.

`identical` or `ahead` passes; anything else means the release shipped
without the repinned images.

For non-prerelease tags, verify `v0` moved on both repos. Each pair
must print the same SHA (`commits/` resolves the annotated fullsend
tag to its commit; agents tags are lightweight):

```
gh api repos/fullsend-ai/fullsend/commits/<tag> --jq .sha
gh api repos/fullsend-ai/fullsend/git/ref/tags/v0 --jq '.object.sha'
gh api repos/fullsend-ai/agents/git/ref/tags/<tag> --jq '.object.sha'
gh api repos/fullsend-ai/agents/git/ref/tags/v0 --jq '.object.sha'
```

If the agents release workflow failed, investigate before continuing —
downstream consumers may reference agents by tag.

## B3. Verify the harness image pins

The released agents harness files must pin the RC's digests from
SKILL.md step 8, not a fresh `skopeo inspect` of `X.Y.Z` — the final's
images are a separate, non-reproducible build with different digests:

```
for f in $(gh api "repos/fullsend-ai/agents/contents/harness?ref=<tag>" --jq '.[].name'); do gh api "repos/fullsend-ai/agents/contents/harness/$f?ref=<tag>" --jq ".content|@base64d|split(\"\n\")[]|select(test(\"image:.*fullsend-(sandbox|code)\"))|\"$f: \"+."; done
```

Expect one line per harness that pins an image, each with an RC digest.
Empty output or an error means the check did not run — treat it as a
failure, not a pass.

## B4. Redeploy the hosted mint

Skip this step for RC tags, and when pre-flight step C2 found no mint
code changes. Otherwise, the hosted mint still runs the previous code
until someone redeploys it. Until maintainers confirm hosted mint deploy
ownership, the person cutting the release performs this step (provisional).
It is also an interim exception to
[ADR 0068](../../docs/ADRs/0068-public-community-mint-architecture.md), which
says production deploys go only through GitOps, not the tenant CLI
provisioner. It stays until the GitOps deploy in
[#1263](https://github.com/fullsend-ai/fullsend/issues/1263) lands.

Redeploy with the binary from this release. SKILL.md step 12 comes after
post-flight, so install the binary now, from the repository root:

```
bash skills/cutting-releases/scripts/install-binary.sh <tag> [install-dir]
```

The script prints `Installed: <path>`. Record that absolute path and use it
as `<installed-binary>` below. The default install directory is
`~/.local/bin`, but you can choose another. Take the project, region, and mode from
[Hosted mint](../../docs/guides/infrastructure/mint-administration.md#hosted-mint).

Run the version-qualified binary from a directory outside the repository
checkout, so that `internal/mint` does not exist in the working directory.
When that directory exists, `mint deploy` bundles it instead of the source
embedded in the release binary, and the deploy can ship a stale checkout,
newer `main`, or local edits while still reporting the release version:

```
cd "$(mktemp -d)"
<installed-binary> mint deploy --project=<hosted-mint-project> --region=<hosted-mint-region> --public [<retained-flags>]
```

`mint deploy` does not inherit settings from the existing deployment: an
omitted `--status-auth` resets to `oidc`, and omitted OTLP flags build the
mint with no tracing endpoint. Replace `[<retained-flags>]` with the flags the
existing hosted mint uses: `--status-auth` and `--status-github-group` when it
uses GitHub status authentication, and `--otlp-traces-endpoint` or
`--otlp-endpoint` plus `--otlp-headers-file` or `--otlp-no-headers` when it
exports traces. Look them up before you deploy (see
[When to redeploy](../../docs/guides/infrastructure/mint-administration.md#when-to-redeploy)).
Leaving one out silently turns that feature off.

The deploy output must not print `Using local mint source`. If it does,
stop and rerun from a different directory.

The hosted mint is a public mint, so `--public` is required (see
[Public mint deployment](../../docs/guides/infrastructure/mint-administration.md#public-mint-deployment)).
Running the deploy needs the GCP roles listed for `mint deploy` in that
guide.

Then verify that the mint serves the new code, using the checks in
[Verifying a redeploy](../../docs/guides/infrastructure/mint-administration.md#verifying-a-redeploy).
When the release changes a role's permissions, check the
`Granted scope:` line in the next agent run for that role.

If the person cutting the release has no access to the hosted mint
project, they hand the redeploy to a maintainer who has access. Before
step E, open an issue for the redeploy. Link this release and the mint
commits from pre-flight step C2. Keep the issue open until the redeploy
is verified.

## C. Skip fullsend-ai repos

The `fullsend-ai/.fullsend` repo references reusable workflows via
`@main`, not `@v0`. Its runs do **not** exercise the `v0` tag and
cannot confirm that the tag move worked. (Those runs are checked
during pre-flight instead, as a signal that `main` is healthy.)

Skip fullsend-ai for post-flight `v0` verification. Focus on other
downstream consumers in step D.

## D. Check additional downstream repos (optional)

Use `AskUserQuestion` to ask if the user has access to additional
downstream orgs:

> Do you have access to any other downstream orgs/repos to verify?
> (e.g. "konflux-ci, redhat-developer/rhdh-agentic")
> Leave blank to skip.

For each repo provided, check recent workflow runs that started
**after** the `v0` tag move:

```
gh run list --repo <org/repo> --limit=5
```

Confirm they completed without workflow-resolution errors (e.g.
"could not find reusable workflow"). If no runs occurred naturally,
check for recent failed runs that can be retriggered:

```
gh run list --repo <org/repo> --status=failure --limit=3
```

Present any candidate to the user for confirmation before retriggering:

> I found run `<run-id>` (failed) in `<org/repo>`.
> Retrigger it to verify `@v0` resolves?

Once confirmed:

```
gh run rerun <run-id> --failed --repo <org/repo>
```

If blank, skip this step — not all admins have access to every
enrolled org.

## E. Present post-flight summary

Summarize results to the user:

| Org/Repo | `@v0` Refs | Status |
|----------|-----------|--------|
| ... | ... | ... |

Note: `fullsend-ai` repos are excluded from this table — they use
`@main` and were checked during pre-flight.

Also report B2 (repin included, `v0` moved on both repos) and B3
(harness pins match the RC digests). A failure in either is a blocker.
Report B4 as one of: not needed, redeployed and verified, or handed off
with the tracking issue link.

Distinguish between:
- **Release-related failures** — workflow resolution errors, missing
  secrets, or permission failures caused by the tag move.
- **Unrelated failures** — agent runtime errors, external API issues,
  or pre-existing test failures.
