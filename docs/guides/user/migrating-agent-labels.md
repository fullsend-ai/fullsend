# Migrating default-agent labels

[ADR 0103](../../ADRs/0103-default-agent-label-naming-convention.md) names
default-agent labels `fs:<agent>:<purpose>`, optionally followed by `/<value>`.
This is an output contract change: custom triggers, dashboards, allowlists,
and overlays that match only old names must be updated before writers switch.
Trigger modes and per-entity override policy are separate work; this migration
does not introduce new controls or change existing authorization rules.

## Upgrade readers before writers

There are two implementation stages, each with a change in both
`fullsend-ai/fullsend` and `fullsend-ai/agents`:

1. **Compatibility readers:** accept old and canonical labels, including
   mixed lists, while keeping legacy output. Reserve `fs:*` from discretionary
   model label actions, and preserve a finite set of controls in bounded events.
2. **Canonical writers:** emit canonical labels, keep dual-name readers, and
   clean up obsolete state at the existing agent transition points.

The writer changes must not merge into a floating `main`, or ship in a release,
until compatible readers are available to the supported installation paths.
There is no automatic capability handshake that makes an old consumer safe.

### Before merging either writer

Keep the legacy writers in place until the release and deployment owners
have verified the following steps for both repositories.

- [ ] Publish the first compatible tags and identify them in the
  [fullsend release notes](https://github.com/fullsend-ai/fullsend/releases)
  and [agents release notes](https://github.com/fullsend-ai/agents/releases).
  In each checkout with the tags fetched, run
  `git merge-base --is-ancestor <reader-commit> <tag>` with
  [fullsend `547713fb`](https://github.com/fullsend-ai/fullsend/commit/547713fb9bd1b7aff7de53e9f7c7254631895fab)
  or [agents `b6e6acb7`](https://github.com/fullsend-ai/agents/commit/b6e6acb7fae0e4396b2a0fce0a31c9578efd6c87)
  respectively. Exit status zero confirms ancestry. For a backport, verify
  equivalent reader behavior with the matrix below.
- [ ] Verify the deployed workflow, poller and agents pins, including overlays.
  Test both stop spellings against both opt-in spellings. Confirm automatic
  fixes can resume after removing both stops.
- [ ] Verify the downstream checks from [agents #2504](https://github.com/fullsend-ai/agents/pull/2504).
  The `autonomy-analysis` collector and dashboards must recognize both sets of
  verdicts and risk tiers. Code and Fix alerts must match both failure names.
  Test old, new and mixed records and count each result once.
- [ ] Provision the target repository labels and test the queue routes
  described below before enabling the writers.

| Consumer | Legacy output | Canonical output |
|---|---|---|
| Before compatibility readers | Supported | Unsupported: routing or controls can be missed |
| Compatibility readers | Supported | Supported within the existing forge routes |
| Canonical writers with compatibility readers | Supported | Supported |

For each installation, record and upgrade all of the following before changing
any writer or applying canonical controls:

- The reusable dispatch workflow ref, GitLab/Jira poller binary, and any
  vendored workflows or binaries.
- The actual agents ref resolved at runtime. Release binaries normally select
  a matching agents version; development builds can select `main`. Explicit
  `source:` entries and `.fullsend/lock.yaml` can keep an older agents revision
  even when the fullsend binary has upgraded. Inspect those pins and custom
  overlays; do not assume the two repositories advance together.
- The GitHub repository shim and GitLab poller handle `/fs-fix-stop`.
  Older versions apply `fullsend-no-fix`. Updated versions apply
  `fs:fix:no-fix`. Keep both spellings effective during the rollout.
  If Fullsend cannot fetch the GitHub workflow template for a pinned
  `fullsend_ref`, it does not substitute the CLI's embedded template.
  A ref-only upgrade can keep the installed workflow body. Restore access
  to the pinned ref and rerun the install to pick up template changes.
  See [pinned workflow templates](../../cli/repos.md#pinned-workflow-templates)
  for status errors and recovery.
- Configured CEL expressions, custom scripts, label allowlists, and tools
  such as `nextwork`. Updating the default harness does not replace a custom
  trigger or a copied post-script.
- Commit-pinned `source:` / `base:` harness overlays. A pin at an older
  agents SHA still writes and matches only the labels that SHA knew. Re-pin
  those overlays (`fullsend agent update <name>`) before expecting canonical
  names to dispatch. The notify-agent-sync digest covers `.fullsend` only
  and is manual; it does not refresh every consumer pin.

Validate old, canonical, and mixed names on a test repository before promoting
the release. Check each existing queue route; all four old/new stop and opt-in
combinations; the minimum of multiple valid budget labels; existing human
command exceptions; and authorization/fork denials. Confirm a large event
cannot lose its stop controls or exceed the label transport limit.

Before enabling writers on GitHub, provision the canonical repository label
definitions in the inventory below, including triage outcomes and categories.
Do not rely on an issue-label mutation to create a missing definition. Create
only the numeric budget labels that operators intend to use, not a literal
`<N>` placeholder. Creating a repository label definition is separate from
applying that label to an issue or PR; do not apply queue labels as part of
this preparation. On other forges, verify how label definitions are provisioned
and that the tracker accepts the canonical names.

Only after these checks should both writer changes be enabled and new shims
installed. New installations need the same label definitions. Preparing or
reviewing the writer branches is safe before this gate;
merging them into a runtime `main` ref is already a rollout.

## Label inventory and ownership

The owner defines meaning and cleanup, even when another agent produces the
label. Operators can explicitly request work or set controls, subject to the
existing forge authorization checks. Readers below include host scripts and
dispatch paths where that route already exists; they do not imply new GitLab
or Forgejo route support.

| Legacy name | Canonical name | Owner | Writers | Readers |
|---|---|---|---|---|
| `ready-for-triage` | `fs:triage:ready` | triage | triage splits, retro, operators | triage dispatch and harness, nextwork |
| `skip-triage` | `fs:triage:skip` | triage | operators | triage scripts and harness, bounded event transport |
| `needs-info` | `fs:triage:needs-info` | triage | triage | triage, nextwork |
| `triaged` | `fs:triage:triaged` | triage | triage | triage, nextwork |
| `duplicate` | `fs:triage:duplicate` | triage | triage | triage, nextwork |
| `blocked` | `fs:triage:blocked` | triage | triage | triage, nextwork |
| `question` | `fs:triage:question` | triage | triage | triage, nextwork |
| `not-planned` | `fs:triage:not-planned` | triage | triage | triage |
| `completed` | `fs:triage:completed` | triage | triage | triage |
| `bug` | `fs:triage:category/bug` | triage | triage | triage |
| `documentation` | `fs:triage:category/documentation` | triage | triage | triage |
| `feature` | `fs:triage:category/feature` | triage | triage | triage |
| `ready-to-code` | `fs:code:ready` | code | triage, operators | code dispatch and harness, triage cleanup, nextwork |
| `pr-open` | `fs:code:pr-open` | code | code, triage | triage cleanup, operators |
| `code-agent-failed` | `fs:code:failed` | code | code | operators (failure visibility; no dispatch effect) |
| `ready-for-review` | `fs:review:ready` | review | code, operators | review dispatch and harness, nextwork |
| `ready-for-merge` | `fs:review:ready-for-merge` | review | review | review, nextwork |
| `requires-manual-review` | `fs:review:manual-review` | review | review | review, nextwork |
| `rejected` | `fs:review:rejected` | review | review | review |
| `risk/{low,moderate,elevated,high,critical}` | `fs:review:risk/{low,moderate,elevated,high,critical}` | review | review | review |
| `fullsend-no-fix` | `fs:fix:no-fix` | fix | `/fs-fix-stop`, operators | dispatch, fix, nextwork |
| `fullsend-fix` | `fs:fix:opt-in` | fix | operators | GitHub and GitLab dispatch and fix eligibility, fix harness, bounded event transport |
| `fullsend-fix-budget/<N>` | `fs:fix:budget/<N>` | fix | operators | fix scripts and bounded event transport |
| `needs-human` | `fs:fix:needs-human` | fix | fix | nextwork, operators |
| `fix-agent-failed` | `fs:fix:failed` | fix | fix | operators (failure visibility; no dispatch effect) |
| `meeting-notes` | `fs:scribe:meeting-notes` | scribe | scribe | scribe provenance and configured allowlists |

`N` is a positive decimal integer of one to nine digits without leading zeroes. The smallest valid
budget across both spellings wins, bounded by the bot's configured cap; human
runs retain their existing treatment. Stop labels beat opt-in labels regardless
of spelling. Human command exceptions remain as implemented for each forge.

The strings `fullsend-fix` in a git author identity or concurrency group are
not labels and must not be renamed. Platform-owned labels and custom tracker
start labels are outside this inventory. Custom agents may use a non-built-in
owner slug under `fs:`; the default agents' model-proposed label actions still
cannot edit any `fs:` label.

## Migrate existing items explicitly

First export the label inventory and affected issue/PR IDs, note the effective
refs, and decide who owns every shared bare name. Retain that record for review
and rollback. Do not bulk-replace every occurrence of a string in a repository.

### Controls

For `skip-triage`, `fullsend-no-fix`, opt-in, and budget labels, add the
canonical counterpart only after all readers are compatible. Verify the
effective behavior before removing the legacy counterpart. Stop precedence
and minimum-budget selection make mixed names conservative. When re-enabling
an item, remove both stop spellings if both are present; removing just the
canonical label does not cancel a legacy stop.

Legacy stop aliases remain active in both implementation stages. Their removal
requires a separate breaking change with an inventory proving no active old
labels, stale shims, or pinned writers remain; this migration does not retire
them on a timer or at the end of the writer rollout.

### Queue labels

Do not bulk add a canonical queue label and remove the old one. Adding
`fs:triage:ready`, `fs:code:ready`, or `fs:review:ready` is a work request and can
start another run. An in-place rename is also not a universally event-free
operation: assess the actual forge events and poller state before using one.

Let active items reach their normal cleanup transitions under dual-read
consumers. Inventory old queue labels that remain afterward, and reconcile
each intentionally: confirm whether work is pending, completed, or should be
requested again before removing or reapplying a label. Natural cleanup does
not guarantee every inactive item will be visited.

- **GitHub:** inspect emitted events in a test repository before any bulk
  rename. Do not assume the lack of a webhook makes every custom consumer safe.
- **GitLab:** poller checkpoints include label names. A renamed label can look
  like a new addition and replay a historical request. A checkpoint reset or
  blind re-seed is not a migration procedure; preserve real pending events.
- **Jira:** labels are values on issues, so plan a reviewed bulk edit if needed.
  Adding a canonical queue name creates a changelog addition that can request
  work. Do not advance `lastCheck` to hide migration events: this can discard
  unrelated genuine updates. Quote `:` and `/` label values in JQL.
- **Forgejo:** inspect label IDs and downstream consumers before a rename.
  This change does not add end-to-end Forgejo dispatch or authorization.

### Outcomes, categories, and other state

The writers remove old and canonical managed state at existing transitions.
They do not automatically remove the five ambiguous bare labels `bug`,
`documentation`, `feature`, `question`, and `duplicate`. Keep those as repository
taxonomy, or explicitly remove/rename them after establishing ownership on the
affected items. The same ownership review is advisable where other bare state
names such as `blocked` are shared with human workflows.

Check open issues carrying `duplicate` before relying on `nextwork`. During
the transition, `nextwork` omits issues with either `duplicate` or
`fs:triage:duplicate`, even after triage marks them ready for Code. If an
issue is actionable, confirm who owns the bare label and remove it if stale.
If you use it for another purpose, choose a distinct repository label so
`nextwork` can surface the issue.

Triage still applies categories deterministically, including mutual exclusion,
and still uses structured category values to decide Code promotion. A question
stays open; a duplicate closes. A model cannot add or remove `fs:*` or reserved
legacy labels through `label_actions`; leading/trailing whitespace and `::`
are rejected, not repaired into privileged names. Arbitrary repository labels
are not forced into the canonical grammar.

When a review keeps the same risk level, the writer checks that the new
label is present before removing its legacy equivalent. For example, if
the forge cannot confirm `fs:review:risk/high`, the writer leaves
`risk/high` in place.

Scribe applies its trusted provenance separately from model-proposed extra
labels. Missing/null labels use the canonical default; an explicit empty list
still means no labels. Create `fs:scribe:meeting-notes` in the target GitHub
repository before switching writers: Scribe retains its existing fallback to
creating an issue without labels when the requested label does not exist.
On Jira, either `meeting-notes` or `fs:scribe:meeting-notes` in
`SCRIBE_JIRA_LABELS` permits the canonical provenance label. Scribe writes
only `fs:scribe:meeting-notes`, even with a legacy-only allowlist. Update
JQL filters and automation to match both names while older issues still
carry `meeting-notes`.

Retro now defaults to `fs:triage:ready` on Jira. An explicit
`RETRO_JIRA_LABELS` value still takes precedence. If you pinned
`ready-for-triage`, update your consumers before changing that setting.

## Rollback and completion

After any canonical control or queue is present, compatibility readers are the
minimum rollback target. Rolling back to older consumers can silently ignore
a stop or strand work. Roll writers back first, retain dual readers, and inspect
pending events and current labels before resuming. A pre-writer triage version
may clean up bare taxonomy under its old rules, so writer rollback is not a
lossless taxonomy migration; use the saved inventory to plan it explicitly.

The migration work is complete when the naming contract is implemented across both
repositories, supported deployment paths have passed the compatibility gate,
and operators have a documented procedure to account for stale or conflicting
labels. Existing installations still need their own inventory and migration.
Deleting all legacy aliases is optional future work, with its own breaking
release and retirement evidence.
