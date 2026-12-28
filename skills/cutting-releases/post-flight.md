# Post-Flight Verification

Part of the [cutting-releases](SKILL.md) skill.

Run after the version tag is pushed and the CI workflows complete.
The release workflow automatically moves the `v0` floating tag after
GoReleaser succeeds (skipped for pre-release tags). Focus on the areas identified during pre-flight
step F.

## A. Wait for CI workflows

Wait for the Release, Sandbox Images and Runner Image workflows, all
triggered by the `v*` tag push, to complete. The image workflows also
run on `main` pushes, so scope each list to the tag:

```
gh run list --workflow=release.yml --branch <tag> --limit=1
gh run list --workflow=sandbox-images.yml --branch <tag> --limit=1
gh run list --workflow=runner-image.yml --branch <tag> --limit=1
```

All three must pass before proceeding. If one fails, investigate and
resolve before continuing — a broken release or image affects all
downstream consumers. A Release failure follows B2 and "When a release
run fails" in the SKILL.md Notes. For an image workflow, re-run a
flake with `gh run rerun <run-id> --failed`; if a re-run cannot fix a
published release's image, cut a new patch release. Never push a
locally built image to the registry by hand.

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

`<repin-merge-sha>` was recorded in SKILL.md step 8.5.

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
for f in $(gh api "repos/fullsend-ai/agents/contents/harness?ref=<tag>" --jq '.[] | select(.type == "file") | .name'); do gh api "repos/fullsend-ai/agents/contents/harness/$f?ref=<tag>" --jq ".content|@base64d|split(\"\n\")[]|select(test(\"image:.*fullsend-(sandbox|code)\"))|\"$f: \"+."; done
```

Expect one line per harness that pins an image, each with an RC digest.
Empty output or an error means the check did not run — treat it as a
failure, not a pass.

## B4. Verify the runner and control images

GitLab installs render `ghcr.io/fullsend-ai/fullsend-runner:<version>`
into their agent jobs and `ghcr.io/fullsend-ai/fullsend-control:<version>`
into their dispatcher and poll jobs, so a release without either image
breaks the GitLab jobs that run it. Check the final's version tag and
`latest` on both architectures for both images with
`scripts/verify-published-images.sh`. It pulls anonymously
(`skopeo inspect --no-creds`), as GitLab runners do, so it also fails when
a package is private. Set `V` to the version without the `v` (for
`v0.58.0`, `V=0.58.0`):

```
V=X.Y.Z
bash scripts/verify-published-images.sh --revision "$(git rev-parse "v$V^{commit}")" \
  ghcr.io/fullsend-ai/fullsend-runner:$V ghcr.io/fullsend-ai/fullsend-runner:latest \
  ghcr.io/fullsend-ai/fullsend-control:$V ghcr.io/fullsend-ai/fullsend-control:latest
```

Expect eight `ok` lines and exit 0. The script checks that each tag
exists for `amd64` and `arm64` and that its
`org.opencontainers.image.revision` label is the tag's commit. Any
`FAIL` line (missing or private, wrong architecture or wrong revision)
is a blocker. A private package needs a visibility change, below. A
missing or wrong image needs a new patch release, not a hand-pushed
image.

"the tag does not exist" means the package is public but has no such
tag. "the registry refused an anonymous pull" (`403 Forbidden`) means
the package is private or does not exist. To tell those two apart, log
in to `ghcr.io` and run the same check with credentials, for example
`skopeo inspect --override-os linux --no-tags
docker://ghcr.io/fullsend-ai/fullsend-control:$V`. If it succeeds, the
package is private: ask a `fullsend-ai` org owner to make it public (in
the package settings, select **Change visibility**). A new package, such
as `fullsend-control` after its first push, starts private.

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

## D2. Rebuild the versioned docs

The docs site builds a copy for the latest patch of each of the newest
`MVB_MAX_MINORS` minors (`docs/.vitepress/config.ts`). It lists the git
tags at build time, but a tag push does not trigger Build Site, so a
final's docs appear only after the next site build. Build Site has no
manual trigger: re-run its latest `main` run, which builds that
commit's site and fetches the tags again. Its success triggers Deploy
Site.

```sh
gh run list --workflow=site-build.yml --branch main --limit=1
gh run rerun <build-run-id>
gh run watch <build-run-id>
```

Re-run only the newest run. If it is still in progress, wait for it
instead if it started after the tag push, since it already lists the new
tag. If it failed, fix that first, since re-running an older run would
deploy an older site.

Deploy Site starts only after the build finishes, so look for it after
the watch returns. PR preview deploys show up in the same list, because
every `workflow_run` run is listed under `main`. Take the run that
started just after your re-run finished, and watch it:

```sh
gh run list --workflow=site-deploy.yml --branch main --event workflow_run --limit=3
gh run watch <deploy-run-id>
```

When Deploy Site succeeds, check the new version's docs:

```
curl -s -o /dev/null -w '%{http_code}\n' https://fullsend.sh/docs/v/vX.Y.Z/
```

Expect `200`. A new minor pushes the oldest minor out, so its
`/docs/v/` URL starts returning `404`. That is expected, and it keeps
the site under Cloudflare's per-deploy file limit.

## E. Present post-flight summary

Summarize results to the user:

| Org/Repo | `@v0` Refs | Status |
|----------|-----------|--------|
| ... | ... | ... |

Note: `fullsend-ai` repos are excluded from this table — they use
`@main` and were checked during pre-flight.

Also report B2 (repin included, `v0` moved on both repos), B3
(harness pins match the RC digests) and B4 (runner and control image
tags, both architectures, revision, anonymous pull). A failure in any of them is a blocker. Report
D2 (versioned docs return 200).

Distinguish between:
- **Release-related failures** — workflow resolution errors, missing
  secrets, or permission failures caused by the tag move.
- **Unrelated failures** — agent runtime errors, external API issues,
  or pre-existing test failures.
