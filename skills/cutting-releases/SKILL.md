---
name: cutting-releases
description: >
  Use when the user wants to tag a release, cut a release candidate, or ship a
  new version. Also use when asking about release process, versioning, or how
  GoReleaser is configured.
allowed-tools: Read, Grep, Glob, AskUserQuestion, Agent, Bash(command -v:*), Bash(git tag:*), Bash(git log:*), Bash(git diff:*), Bash(git pull:*), Bash(git push:*), Bash(git rev-parse:*), Bash(gh release:*), Bash(gh run:*), Bash(gh api:*), Bash(gh pr:*), Bash(gh issue:*), Bash(git checkout:*), Bash(git fetch:*), Bash(git merge-base:*), Bash(skopeo inspect:*), Bash(bash scripts/verify-published-images.sh:*), Bash(grep:*), Bash(curl:*), Bash(bash skills/cutting-releases/scripts/install-binary.sh:*), Bash(bash skills/cutting-releases/scripts/prepend-release-highlights.sh:*), Bash(bash skills/merge-queue/scripts/enqueue-pr.sh:*)
---

# Cutting Releases

Releases are driven by annotated git tags. When a tag matching `v*` is pushed,
`.github/workflows/release.yml` runs GoReleaser to build binaries, generate a
changelog, and create the GitHub release.

## Process

Follow these steps in order. Step 0 comes first, before pre-flight.

### 0. Check the required tools

Check that every tool the release needs is installed before anything
else, including pre-flight, which itself runs `git` and `gh`. A tool
found missing later can stop the release after the RC is already
published: `skopeo` once turned up missing only at step 8.

| Tool | Used by |
|---|---|
| `git` | pre-flight, steps 1, 2, 5, 6, 7 and 9 |
| `gh` | pre-flight, steps 7, 8, 11 and 12, post-flight |
| `bash` | steps 8, 11 and 12 (release scripts) |
| `skopeo` | step 8, post-flight B4 |
| `jq` | step 8 (merge-queue script), post-flight B4 |
| `curl` | step 13, post-flight D2 |
| `tar` | step 12 (install script) |
| `sha256sum` or `shasum` | step 12 (install script); either one is enough |
| `cmp` | step 11 (prepend-release-highlights.sh) |

Base POSIX/coreutils tools (`mktemp`, `cat`, `head`, `sed` and the
like) are assumed present on any machine that runs `git` and `gh`.

Check them all with one command:

```
command -v git gh bash skopeo jq curl tar sha256sum shasum cmp
```

`command -v` prints a path for each tool it finds and nothing for a
missing one. Report every tool in the table to the user as found or
missing. Report `sha256sum`/`shasum` as missing only if both are.

If every tool is found, say so and go on to pre-flight. If any is
missing, stop and use `AskUserQuestion` for each missing tool, with
these three options:

1. **The agent installs it.** Put the exact install command for this
   machine in the option, so choosing it approves that command; for
   example `brew install skopeo` on macOS or `sudo dnf install skopeo`
   on Fedora. Package names can differ from the tool name (for example
   `sha256sum` is in `coreutils`). Install commands are not in this
   skill's `allowed-tools`, so the harness may also ask before running
   it.
2. **The user installs it.** Show the same command and wait until the
   user says it is installed.
3. **Continue without it.** Put the workaround in the option: what you
   will run instead and which steps it replaces. At each of those
   steps, say before running it that you are using the agreed
   workaround instead of the written command.

After option 1 or 2, run the `command -v` check again and confirm the
tool is found; if it is still missing, ask again. Never switch to a
workaround the user has not chosen with option 3. That leaves the user
unsure whether a written step was followed.

When a step starts using a new tool, add it to the table, the
`command -v` line and `allowed-tools`.

Once every tool is found or has an agreed workaround, read
[pre-flight.md](pre-flight.md) in this skill's directory and complete
the pre-flight audit. Do not start step 1 until the user confirms GO.

### 1. Confirm the branch

Releases should be cut from `main`. Verify you are on `main` and up to
date. Record the current commit as `<old-head>` first, then compare the
skill's files after updating:

```
git rev-parse HEAD
git checkout main && git pull --tags --force
git diff --stat <old-head> HEAD -- skills/cutting-releases/
```

If the diff is not empty, updating the checkout changed this skill, and
the copy you are following is stale. Stop, re-read this file,
[pre-flight.md](pre-flight.md) and [post-flight.md](post-flight.md),
and start the skill again from the top, including the pre-flight
audit. Do nothing else first. If the diff is empty, continue.

### 2. Determine the version

Check the latest **final** tags (the first lines of the output) —
RC/alpha/beta tags sort above their final, so exclude anything with a
`-` suffix:

```
git tag --sort=-v:refname | grep -v -e '-'
```

Decide the next **target final version** by applying the
[version-bump rules in COMMITS.md](../../COMMITS.md#version-bumps) to the
commit subjects since the last final. They are the single source of truth;
do not apply a different mapping here. Every release is cut as a release
candidate first (step 6) and promoted to this final version only after the
RC gate passes and the fleet images are repinned (step 8) — so what you pick
here is the version the release will end up as, not the first tag you push.

While the major version is 0, those rules give these results from `v0.X.Y`:

| Commits since the last final | Target version |
|---|---|
| Any breaking (`!`) or `feat` commit | `v0.(X+1).0` |
| `fix`, `refactor` or `perf`, with no `feat` and no `!` | `v0.X.(Y+1)` |
| Only `docs`, `test`, `chore`, `ci`, `build` or `style` | No release needed; tell the user |

Moving to `v1.0.0` is a maintainer decision, not a commit-driven bump.

### 3. Confirm the version with the user

Use `AskUserQuestion` to present your proposed version tag and the rationale
for your choice. For example:

> I'd suggest `v0.2.0` (cut first as `v0.2.0-rc.1`) — there are 5 new `feat:`
> commits since `v0.1.0` and no breaking changes. Does that look right, or
> would you prefer a different version?

Do not proceed until the user confirms.

### 4. Ask for a tag subject

Use `AskUserQuestion` to ask:

> Any special title for this release? (e.g. "MVP Release Candidate 1")
> Leave blank to use just the version tag.

The answer becomes the tag subject line. If blank, use the tag name itself as
the subject so that GoReleaser's `name_template` guard (`ne .TagSubject .Tag`)
suppresses it, producing a clean release title without duplication.

### 5. Gather changes since the last final

```
git log --oneline <previous-final>..HEAD
```

Summarize changes into categories (features, fixes, refactors). Exclude
`docs:`, `test:`, `chore:`, `ci:`, `build:`, `style:` commits — GoReleaser filters these anyway.

### 6. Create the RC tag

Every release starts as a release candidate. Record the commit you are
tagging as `<rc-sha>` (`git rev-parse HEAD`).

Build the tag message:

- **Line 1 (subject):** The custom title from step 4, if one was given.
  If no custom title, **use the tag name itself** (e.g. `v0.9.0-rc.1`) —
  git's `%(contents:subject)` skips leading blank lines, so a blank first
  line still picks up the first category header as `.TagSubject`. Using the
  tag name as subject ensures `.TagSubject == .Tag`, which the goreleaser
  guard suppresses, producing a clean release title with no suffix.
- **Line 2:** Blank.
- **Lines 3+:** Summary of highlights organized by category.

```
git tag -a vX.Y.Z-rc.N <rc-sha> -m "<message>"
git rev-parse vX.Y.Z-rc.N^{commit}
```

The second command must print `<rc-sha>`.

The first line of the annotation becomes the release title suffix via
GoReleaser's `name_template` (see `.goreleaser.yml`).

### 7. Push the RC tag

```
git push origin vX.Y.Z-rc.N
gh run list --workflow=release.yml --branch vX.Y.Z-rc.N --limit=1
gh run list --workflow=sandbox-images.yml --branch vX.Y.Z-rc.N --limit=1
gh run list --workflow=runner-image.yml --branch vX.Y.Z-rc.N --limit=1
```

Expect about 15 minutes before anything is published: the gate runs
agents' release tier, one functional-test case per agent (the full
suite takes about 45; see Notes).
When it passes, GoReleaser publishes the `vX.Y.Z-rc.N` binaries as a
prerelease. `v0` does not move, but `tag-agents` tags
`fullsend-ai/agents` at `vX.Y.Z-rc.N`. The images come from the
separate Sandbox Images and Runner Image runs for the same tag push.
Neither is part of the release gate, so watch all three runs. The
final tag (step 9) needs a successful Runner Image run for this RC;
a failed, cancelled or missing run is a blocker: fix it on `main` and
cut `rc.N+1`.

**Hold window:** from this push until the final tag is pushed, do not
merge PRs touching the image paths: `images/`,
`.github/workflows/sandbox-images.yml`,
`.github/workflows/runner-image.yml` or
`.github/scripts/openshell-version.sh` (the runner image copies it to
pin the OpenShell CLI). Any such merge forces `rc.N+1`
at step 9. Pre-flight A4 and A5 and step 9 use the same list. Tell the
owners of the open PRs that pre-flight step A5 listed, and tell them
again when step 14 lifts the hold.

If the run fails, see "When a release run fails" in Notes.

### 8. Repin the fleet harness images

Once the RC run is green, repin the agents harness images to this RC's
digests. The final tag waits until this repin PR is merged.

1. **Check the image build.** The Sandbox Images run for the tag must
   be green; if it failed, re-run it (`gh run rerun <run-id> --failed`)
   and wait before resolving digests:

   ```
   gh run list --workflow=sandbox-images.yml --branch vX.Y.Z-rc.N --limit=1
   ```

2. **Resolve the digests.** Needs `skopeo`; on macOS pass
   `--override-os linux`. Image tags have no `v` prefix:

   ```
   skopeo inspect --override-os linux --no-tags docker://ghcr.io/fullsend-ai/fullsend-sandbox:X.Y.Z-rc.N
   skopeo inspect --override-os linux --no-tags docker://ghcr.io/fullsend-ai/fullsend-code:X.Y.Z-rc.N
   ```

   Record each result's `Digest` (the multi-arch index digest) as the
   sandbox and code RC digests; B3 in post-flight checks against them.
   Its `org.opencontainers.image.revision` label must equal `<rc-sha>`;
   if not, the tag was rebuilt from another commit — stop and
   investigate.

3. **Hand off the repin PR against `fullsend-ai/agents`.** List the
   harness files that pin these images on agents `main`:

   ```
   for f in $(gh api "repos/fullsend-ai/agents/contents/harness?ref=main" --jq '.[] | select(.type == "file") | .name'); do gh api "repos/fullsend-ai/agents/contents/harness/$f?ref=main" --jq ".content|@base64d|split(\"\n\")[]|select(test(\"image:.*fullsend-(sandbox|code)\"))|\"$f: \"+."; done
   ```

   Expect one line per harness that pins an image; empty output or an
   error means discovery failed — stop. Each `image:` gets the matching
   index digest (`@sha256:...`), never a tag or a per-platform digest.

   File the repin as an issue on `fullsend-ai/agents` and let the code
   agent open the PR. The issue body needs:

   - **What:** repin the fleet harness images to the `vX.Y.Z-rc.N`
     builds; the final tag waits on it. List the image source changes
     since the last final (pre-flight step A4).
   - **Exact change:** a table with one row per image: the harness
     files, the old digest and the new digest. Say "change the digest
     only; change no other files".
   - **Verified digests:** say that you checked the digests and the
     `org.opencontainers.image.revision` label (`<rc-sha>`) with the
     `skopeo inspect` commands above. The code agent's sandbox cannot
     reach the registry, so it only edits the harness files to match
     the table.
   - **Done when:** `grep -rn 'image:.*fullsend-\(sandbox\|code\)'
     harness/` prints exactly the discovered lines with the new
     digests, and the PR title is `chore(harness): pin fleet images to
     the vX.Y.Z-rc.N release builds`.
   - Links to the previous repin PRs, for example
     [fullsend-ai/agents#2222](https://github.com/fullsend-ai/agents/pull/2222).

   Keep draft-advisory details out of the issue (pre-flight step A6).
   Unless the user has handed you the whole release, show them the
   issue text with `AskUserQuestion` before filing it.

   ```sh
   gh issue create --repo fullsend-ai/agents --title "Repin fleet harness images to the vX.Y.Z-rc.N release builds" --body-file <issue.md>
   ```

   Then start the code agent with a comment of exactly two lines. Keep
   the scope in the issue body, not in the comment. The second line
   matters: agents' `post-code.sh` discards a run whose commits carry a
   `Signed-off-by` trailer.

   ```sh
   gh issue comment <issue> --repo fullsend-ai/agents --body $'/fs-code\nno `git commit -s`'
   ```

   `/fs-code` starts a run only when the commenter has write access to
   agents. Check that an agent status comment appears on the issue
   within a few minutes; if none does, or you lack write access, use
   `AskUserQuestion` to hand the issue URL to the user, who posts the
   comment.

4. **Review, approve and enqueue the repin PR.** The code agent opens
   its PR from a branch named `agent/<issue>-...`, usually within 15
   minutes. Find its number `<n>` and record its head commit:

   ```sh
   gh pr list --repo fullsend-ai/agents --state open --json number,headRefName,headRefOid \
     --jq '.[] | select(.headRefName | startswith("agent/<issue>-")) | "\(.number) \(.headRefOid)"'
   ```

   Before approving, check `gh pr diff <n> --repo fullsend-ai/agents`
   against the discovered lines: every discovered `image:` line changes
   to its new digest, and nothing else changes. A missing line is as
   much a failure as an extra one. Once the checks pass, confirm the
   head commit is still the one you reviewed, then approve the PR and
   add it to the merge queue. If the head moved, review the new diff
   first.

   ```sh
   gh pr view <n> --repo fullsend-ai/agents --json headRefOid --jq .headRefOid
   gh pr review <n> --repo fullsend-ai/agents --approve
   bash skills/merge-queue/scripts/enqueue-pr.sh https://github.com/fullsend-ai/agents/pull/<n>
   ```

   The queue refuses a PR whose required checks failed. For a flake
   (for example a tool download that returns an HTTP error), re-run the
   failed jobs with `gh run rerun <run-id> --failed --repo
   fullsend-ai/agents`, then enqueue again.

5. **Wait for the repin PR to merge,** and record its merge commit as
   `<repin-merge-sha>` (`gh pr view <n> --repo fullsend-ai/agents
   --json mergeCommit --jq .mergeCommit.oid`); post-flight B2 needs it.

### 9. Tag and push the final release

Tag the final at `<final-sha>`, normally `<rc-sha>` itself: the
release workflow pins GoReleaser's current tag to the pushed ref, so a
final can share the RC's commit. If you move the final to a later
commit instead, first check that the images have not changed since the
RC:

```
git log --oneline <rc-sha>..<final-sha> -- images/ .github/workflows/sandbox-images.yml .github/workflows/runner-image.yml .github/scripts/openshell-version.sh
```

If it prints anything, do not tag the final: cut `rc.N+1` at
`<final-sha>` (step 6) and repin again. Tag with the step 6 message
minus `-rc.N`:

```
git tag -a vX.Y.Z <final-sha> -m "<message>"
git rev-parse vX.Y.Z^{commit}
git push origin vX.Y.Z
```

The second command must print `<final-sha>`. This run is the first
gate against the repinned images. On success it publishes the binaries
and GitHub Release, moves `v0`, and tags agents `vX.Y.Z`. If it fails,
see "When a release run fails" in Notes.

### 10. Run post-flight verification

Read [post-flight.md](post-flight.md) in this skill's directory and
follow the post-flight verification procedure.

### 11. Write release highlights

After post-flight confirms the release is published, write a short user-facing
summary highlighting the changes that matter most to end users.

1. **Gather the raw changelog.** Run `gh release view <tag> --json body -q .body`
   to get the auto-generated release body. For a final it is expected to
   span the previous final to this one, not just the RC.

2. **Research the actual changes.** Do not rely on PR titles or one-line
   summaries — they often undersell or misrepresent user impact. Launch an
   `Agent` sub-agent to read the full body, diff, and comments of every merged
   PR in the release (`gh pr view <number>`, `gh pr diff <number>`). The agent
   should identify which changes affect user-visible behavior, CLI flags,
   configuration, error messages, performance, or compatibility — and flag
   anything that looks like a breaking change or notable upgrade, even if the
   PR title doesn't say so.
3. **Draft highlights.** Write one or more paragraphs of prose (not
   bullet lists — use only one paragraph if only one is necessary)
   focusing on *what changed for the user*, not internal refactors.
   Bold the names of features or areas being discussed (e.g. **token mint**,
   **`fullsend init`**). Use code fences where showing a command or config
   snippet helps illustrate a change. Skip items that have no user-visible
   effect. Full coverage of every change is a non-goal — clarity and impact
   are the goals. A fix for a security advisory that is still a draft
   (pre-flight step A6) is described by its user-visible effect only:
   no advisory id and no security or vulnerability wording until the
   advisory is published. If it is breaking, still list it as breaking.
   When the release has a migration note (pre-flight step A7), end the
   highlights with a link to it:
   `https://fullsend.sh/docs/guides/getting-started/upgrading#vxyz` for
   `vX.Y.Z` (the heading's anchor drops the dots). If the research finds a
   change that needs action and the note lacks it, add it to the note in a
   `docs:` PR.
4. **Present the draft to the user.** Use `AskUserQuestion` to show the
   proposed highlights text and ask:

   > Here are the draft release highlights I'd prepend to the release body.
   > Edit freely or say "looks good" to proceed.

5. **Prepend to the release.** Once confirmed (with any edits applied), run
   the script with its repo-root-relative path, passing the confirmed
   highlights text in place of `<highlights>`:

   ```bash
   bash skills/cutting-releases/scripts/prepend-release-highlights.sh <tag> <<'HIGHLIGHTS_EOF'
   <highlights>
   HIGHLIGHTS_EOF
   ```

   Pass the highlights only, never the existing body or a command that
   produces it. Keep the quotes around `'HIGHLIGHTS_EOF'` so the shell expands
   nothing. The script fetches the current body itself, prepends the
   highlights and a horizontal rule (`---`), and writes the release once. It
   re-reads the notes just before and after that write; if they changed or
   do not match, it stops without overwriting anything and says which case it
   hit, so check the release by hand before re-running. It also rejects
   placeholders: a line that is only `$(...)` or `${...}`, or the template's
   `<highlights>` or `<existing body>`. Never compose the body by hand with
   `gh release edit --notes`: v0.33.0 shipped a literal `$(cat ...)` line in
   place of its changelog that way (#8366).

   If the script refuses highlights you believe are correct, stop and show
   the user its error. The user can reword the highlights and you re-run the
   script, or the user can paste them above the changelog in the GitHub web
   UI's release editor, where no shell is involved.

### 12. Install the binary locally

Use `AskUserQuestion` to ask where to install (default: `~/.local/bin/`),
then run the install script using its repo-root-relative path:

```bash
bash skills/cutting-releases/scripts/install-binary.sh <tag> [install-dir]
```

The script downloads the archive, verifies its SHA-256 checksum, and
installs the binary as `fullsend-<tag>` so multiple versions can coexist.

### 13. Draft the announcement

If the user posts releases to a chat channel, draft the post from the
confirmed highlights. Lead with what users must do: upgrade steps,
then breaking changes under a "Check before upgrading" heading, then
the other changes as short bullets. Under "Check before upgrading",
link to the release's migration note when it has one. Link to the
release and to the versioned docs
(`https://fullsend.sh/docs/v/vX.Y.Z/...`), which exist only after
post-flight step D2.

Check every link before handing the draft over. Each must return 200.
For a link with a `#<anchor>`, fetch the page without the anchor and
check that the `id` exists (a count of 1 or more):

```sh
curl -s -L -o /dev/null -w '%{http_code}\n' <url-without-anchor>
curl -s -L <url-without-anchor> | grep -c 'id="<anchor>"'
```

Show the draft with `AskUserQuestion`; the user posts it.

### 14. Close out

- **Lift the hold window.** Tell the owners of the held image PRs
  (step 7) that they can merge.
- **Report shipped security fixes.** For each draft advisory fix from
  pre-flight step A6, tell the advisory owner the first version that
  contains it, so they can set the patched version and publish.

## Notes

- **Pre-releases:** Tags with `-rc.N`, `-alpha.N`, or `-beta.N` suffixes are
  automatically marked as pre-releases by GoReleaser.
- **Never delete a tag that published binaries or a GitHub Release.** If
  a shipped release is bad, cut a new patch or RC. Only a blocked final
  may be deleted (see "When a release run fails").
- **The changelog** is auto-generated from commit subjects (which must follow
  conventional commit format). GoReleaser uses `changelog.use: github` in
  `.goreleaser.yml`, which lists every commit in the release range, so
  individual commit subjects — not PR titles — are the source of release-note
  entries. PRs land as merge commits, which are excluded, so PR titles never
  appear. Subjects with `!` are grouped first under **Breaking Changes**.
- **The `v0` tag** is a moving tag consumed by downstream orgs for reusable
  workflows. It is automatically moved by the release workflow after
  GoReleaser completes (skipped for pre-release tags).
- **Agents validation runs before anything is published.** On a `v*` tag
  push the workflow first runs `resolve-agents` (verifies the tag still
  points at the commit that triggered the run, checks the gate secrets
  are configured, and records agents' `main` SHA), then `validate-agents`,
  which runs agents' functional tests (via a cross-repo reusable workflow
  call) against the release tag. A cross-repo call runs agents' release
  tier: one case per agent, blocking on case exits and deterministic
  checks only. Only if those pass does `recheck-tag` re-verify that the
  tag still points at the triggering commit, and `release` run
  GoReleaser. A failure at any of these steps means no binaries or
  GitHub Release are published and `v0` does not move; a Slack
  notification reports the release as blocked.
- **Images are built per tag push, not per release.** Sandbox Images
  runs for every `v*` tag regardless of the gate, and the build is not
  reproducible: two builds of one commit give different digests. That is
  why the fleet pins the RC's digests (step 8), never a final's.
- **When a release run fails** (step 7 or 9):
  - *Flake or infrastructure problem:* `gh run rerun <run-id> --failed`.
    The tag stays.
  - *Fix merged in `fullsend-ai/agents` only:* `gh run rerun <run-id>`
    (the whole run), so `resolve-agents` and `validate-agents` resolve
    agents `main` again; `--failed` keeps the agents SHA from the first
    attempt. (This follows from `release.yml`; v0.44.0 was re-tagged
    instead.)
  - *Fix needs a commit in this repo:* for an RC, cut `rc.N+1` (step 6).
    For a final, confirm `gh release view vX.Y.Z` reports no release,
    delete the tag (`git tag -d vX.Y.Z && git push origin
    :refs/tags/vX.Y.Z`), then cut `rc.N+1`.

  Re-pushing a final tag rebuilds its `:X.Y.Z` images; that is harmless,
  since the fleet pins RC digests.
- **Same-commit finals:** before fullsend#7955 (v0.44.0), a final on the
  same commit as its RC failed in `release` with `422 already_exists`,
  because GoReleaser picked the RC tag. The workflow now pins the
  current tag to the pushed ref and, for a final, the previous tag to
  the last final; no release has exercised this yet.
- **The `fullsend-ai/agents` repo** is tagged with the same version last,
  by the `tag-agents` job, using an org-owned GitHub App token
  (`RELEASE_APP_ID` / `RELEASE_APP_PRIVATE_KEY`). It tags the agents
  `main` commit the gate validated, for RC tags as well as finals. This
  is the only step that can fail after the binary has shipped; when it
  does, a Slack notification is sent and only the agents tag is missing.
  That tag push triggers agents' own `release.yml`, which creates a
  GitHub Release and, for non-prerelease tags, moves its `v0` floating
  tag.
