# Commit Messages

This project uses [Conventional Commits](https://www.conventionalcommits.org/). Every commit on `main` feeds the auto-generated release notes (via GoReleaser), so getting the prefix right matters. You **must** consult this file when writing or reviewing commit messages.

## Format

```
<type>(<scope>): <short description>

<optional body>

<optional trailers>
```

## Types

| Type | Purpose | Appears in release notes? |
|---|---|---|
| `feat` | New user-facing functionality | Yes — under **Features** |
| `fix` | Bug fix visible to users | Yes — under **Bug Fixes** |
| `refactor` | Code restructuring (no behavior change) | Yes — under **Refactoring** |
| `docs` | Documentation only | No |
| `test` | Adding or updating tests | No |
| `chore` | Maintenance (CI, deps, tooling) | No |
| `ci` | CI/CD pipeline changes | No |
| `perf` | Performance improvement | Yes — under **Others** |
| `build` | Build system or dependency changes | No |
| `style` | Formatting only, no logic change | No |

## `feat` is for end users

The `feat` prefix populates the **Features** section of our release notes. End users read that list to decide whether to upgrade. Reserve `feat` for changes an end user would recognize as new capability:

- A new CLI command or flag they can invoke
- A new behavior they interact with (e.g., the agent now comments on their PR with a new kind of analysis)
- A new integration or platform they can target

**`feat` is wrong for:**

- Restructuring internals (extracting a sub-agent, splitting a package) → `refactor`
- Adding internal packages, helpers, or abstractions that don't change user-visible behavior → `refactor`
- Upgrading a dependency or vendored tool version → `chore`
- Tightening internal heuristics, adjusting prompts, or tuning agent behavior that users don't directly control → `refactor` or `fix` depending on whether it corrects a defect
- Addressing review feedback on an existing PR → `fix` or `refactor`, not `feat`

Apply the same discipline to `fix` — bumping a dependency version is `chore`, not `fix`, unless it corrects a user-visible bug. Removing a trailing blank line is `style`, not `fix`.

**When in doubt, prefer `refactor` or `chore` over `feat` or `fix`.** A change miscategorized as `refactor` is harmless — it shows up in a lower section of the release notes. A change miscategorized as `feat` erodes the signal of the Features list.

## Scope

The parenthesized scope is optional but encouraged. Use it to identify the subsystem: `feat(appsetup)`, `fix(mint)`, `docs(adr)`, `chore(ci)`. When fixing a specific issue, prefer the issue number as scope: `fix(#123): ...`.

### Forbidden type + scope combinations

Some type/scope pairs are **enforced as errors** by gitlint (rule `UC1`). These combinations mislead users by putting infrastructure changes in user-facing release-note sections.

| Forbidden | Why | Use instead |
|---|---|---|
| `fix(ci)` | CI changes are not user-visible bug fixes | `ci(<subsystem>)` |
| `feat(ci)` | CI changes are not user-visible features | `ci(<subsystem>)` |
| `fix(e2e)` | E2E test changes are not user-visible bug fixes | `ci(e2e)` |
| `feat(e2e)` | E2E test changes are not user-visible features | `ci(e2e)` |

## Breaking changes

Breaking changes **must** be marked in both commit messages and PR titles.
GoReleaser builds release notes from the subject line of every commit in the
release range (`use: github` in `.goreleaser.yml`). PRs land through the merge
queue as merge commits, whose `Merge pull request …` subjects are excluded, so
the PR title does not appear in the release notes: each breaking commit's own
subject must carry the `!`. A breaking commit whose subject lacks `!` is filed
under Features, Bug Fixes, or Refactoring instead of **Breaking Changes**, so
users reading the release notes get no warning. This has caused
real incidents — users upgraded with no warning that their agents would stop
working (#8366).

**How to mark a breaking change:**

1. Append `!` after the type/scope: `feat(harness)!: require role field`
2. Include a `BREAKING CHANGE:` trailer in the commit body explaining what breaks and how to migrate

Both the `!` suffix and the trailer are required. The `!` suffix signals the
breaking change to human reviewers and puts the commit under **Breaking
Changes** in the release notes; GoReleaser only reads subjects, so a trailer
alone does not. The trailer tells users what to do about it.

The trailer is also the source of the release's entry in
[Upgrading fullsend § Migration notes](docs/guides/getting-started/upgrading.md#migration-notes).
The release maintainer writes that entry from the trailers before tagging
(see
[Adding a migration note](docs/guides/getting-started/upgrading.md#adding-a-migration-note)).
Write the trailer so an administrator can act on it: name the key, field,
secret or default that changed, who is affected, and the step to take before
or after upgrading.

**How to tell if your change is breaking:**

- A previously optional field, flag, or input is now required
- A field, flag, command, or API endpoint is removed or renamed
- Default values change in ways that alter existing behavior
- Validation is added that rejects previously accepted input
- Output format changes that downstream consumers parse

If you are unsure whether a change is breaking, mark it. A false positive in the release notes is far less costly than a silent break.

**Example** (full commit message):

```
feat(harness)!: require role field in Validate()

Harness files without a role: field now fail validation. This was
previously a lint warning (added in v0.17.0). All scaffold templates
and generated wrappers already include the field.

BREAKING CHANGE: Add `role: <rolename>` to any harness file that
lacks it. The lint warning has been active since v0.17.0.
```

## Version bumps

Commit prefixes also decide the version number of the next release. This
section is the single source of truth for that mapping; the `cutting-releases`
skill applies it. It says which version a release gets, not when a release is
cut.

To pick the next version, read the subject of every non-merge commit since the
last final tag (one without a `-rc.N`, `-alpha.N` or `-beta.N` suffix). Each
subject calls for one of the bumps below, and the highest bump wins.

| Commit subjects in the release range | While the major version is 0 (current) | From `v1.0.0` on |
|---|---|---|
| Any type with the `!` marker (`feat!:`, `fix(scaffold)!:`, `docs(jira)!:`) | minor | major |
| `feat` (without `!`) | minor | minor |
| `fix`, `refactor`, `perf` | patch | patch |
| Only `docs`, `test`, `chore`, `ci`, `build`, `style` | no release | no release |

- **Breaking changes bump the minor version while the major version is 0.**
  [Semantic Versioning](https://semver.org/#spec-item-4) treats `0.y.z` as
  initial development, so `v0.12.3` with a breaking change becomes `v0.13.0`,
  not `v1.0.0`. The `!` marker still matters: it puts the commit under
  **Breaking Changes** in the release notes.
- **Moving to `v1.0.0` is a maintainer decision**, not something a commit
  triggers. After `v1.0.0`, any `!` commit bumps the major version.
- **`!` overrides the type.** A breaking commit calls for a release even when
  its type would not, such as `docs(jira)!:`.
- **No-release types are the ones left out of the release notes** (see
  [Types](#types)). On their own, they do not call for a release.

### What the policy covers

The rules apply to the **fullsend CLI binary**, released by pushing a `vX.Y.Z`
tag on this repository. Artifacts that the release workflow builds or tags with
the same version, such as the container images and the `fullsend-ai/agents`
tag, follow the CLI version and get no bump of their own.

**Scaffold templates** (`internal/scaffold/`) have no release or version of
their own. They ship inside the CLI binary, and `fullsend repos install`
commits them to each repository it installs into, so each copy is versioned by
the history of the repository it is pushed to. A repository picks up template
changes when its `fullsend_ref` moves to a newer CLI release. Classify a
scaffold change like any other commit: a template change that breaks installed
repositories carries `!`.

## Examples

```
feat(review-agent): add outcome labels to post-review.sh

fix(#933): use .yaml extension for shim workflow path

refactor(#1797): extract challenger pass into dedicated sub-agent

chore(sandbox): bump gopls from 0.18.1 to 0.22.0

docs: add mint URL stability note to installation guide
```

## Reviewing commit messages and PR titles

When reviewing PRs, check that commit messages and PR titles use the correct type prefix. Flag violations as a required change — they are not cosmetic. Pay particular attention to:

- **`feat` misuse** — challenge it if the change is not user-facing.
- **Missing `!` on breaking changes** — if the diff removes a field, renames a
  flag, adds a required input, tightens validation, or otherwise breaks
  existing usage, the PR title and commit messages **must** carry the `!`
  suffix. Flag a missing `!` as an important-severity finding. Every commit
  subject matters because GoReleaser lists each one in the user-facing release
  notes. The PR title is not one of them, because PRs land as merge commits.
- **A `BREAKING CHANGE:` trailer without a migration step** — the trailer
  must say what an administrator does about the change, because the
  release's [migration note](docs/guides/getting-started/upgrading.md#migration-notes)
  is written from it.
